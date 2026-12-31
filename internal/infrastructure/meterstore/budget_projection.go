package meterstore

import (
	"context"
	"database/sql"
	"math/big"
	"regexp"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

var errBudgetProjectionDown = specconst.Fail(specconst.CodeDependency, "只读投影不可用", nil)

var decimalPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

// 只读账户快照按作用域、主体、单位与 UTC 左闭右开周期投影；不写任何账表。
const budgetAccountsSQL = `SELECT a.subject_kind, a.subject_ref, a.absolute_limit::text,
    COALESCE(l.reserved, 0)::text, COALESCE(l.settled, 0)::text
    FROM meter.accounts a
    LEFT JOIN LATERAL (
        SELECT COALESCE(sum(delta) FILTER (WHERE entry_kind='HOLD'), 0)
                 + COALESCE(sum(delta) FILTER (WHERE entry_kind IN
                     ('RELEASE','REVERSAL')), 0) AS reserved,
               COALESCE(sum(delta) FILTER (WHERE entry_kind='SETTLEMENT'), 0) AS settled
        FROM meter.ledger l
        WHERE l.environment_ref=a.environment_ref AND l.tenant_id=a.tenant_id
          AND l.account_id=a.account_id
    ) l ON true
    WHERE a.environment_ref=$1 AND a.tenant_id=$2 AND a.unit=$3 AND a.enabled
      AND tstzrange(a.period_starts_at, a.period_ends_at, '[)') @> statement_timestamp()
      AND ((a.subject_kind='personal' AND a.subject_ref=$4)
        OR (a.subject_kind='project' AND $5<>'' AND a.subject_ref=$5)
        OR (a.subject_kind='organization' AND a.subject_ref = ANY($6::text[])))`

// 一致性与非负性被破坏时只判 UNKNOWN，不自动修复账本、不归类数据库不可用。
const budgetConsistencySQL = `SELECT COALESCE(bool_and(delta <> 0), true)
    FROM meter.ledger WHERE environment_ref=$1 AND tenant_id=$2`

// BudgetProjection 是 meter 单库只读投影，不预占、不授许可、不返回内部账户 ID。
type BudgetProjection struct{ db *sql.DB }

func NewBudgetProjection(db *sql.DB) (*BudgetProjection, error) {
	if db == nil {
		return nil, errBudgetProjectionDown
	}
	return &BudgetProjection{db: db}, nil
}

// Coverage 按「覆盖、一致性、可用」三段判定，缺权威账户只返回 UNKNOWN。
func (p *BudgetProjection) Coverage(
	ctx context.Context, scope application.Scope, req application.BudgetCheck,
) (string, error) {
	if p == nil || p.db == nil || scope.Tenant == "" || scope.Environment == "" {
		return "", errBudgetProjectionDown
	}
	var consistent bool
	err := p.db.QueryRowContext(ctx, budgetConsistencySQL,
		scope.Environment, scope.Tenant).Scan(&consistent)
	if err != nil {
		return "", errBudgetProjectionDown
	}
	if !consistent {
		return application.BudgetUnknown, nil
	}
	available, err := p.readAccounts(ctx, scope, req)
	if err != nil {
		return "", err
	}
	return judgeCoverage(available, req)
}

// readAccounts 把绝对限额减去持有额与已结算额，按定点十进制保留任意精度。
// 冲减差额与硬额度读回共用同一 delta 符号口径：HOLD 正、RELEASE／REVERSAL 负。
func (p *BudgetProjection) readAccounts(
	ctx context.Context, scope application.Scope, req application.BudgetCheck,
) (map[string]*big.Rat, error) {
	rows, err := p.db.QueryContext(ctx, budgetAccountsSQL, scope.Environment, scope.Tenant,
		req.Unit, req.EmployeeID, req.ProjectID, req.Groups)
	if err != nil {
		return nil, errBudgetProjectionDown
	}
	defer rows.Close()
	out := make(map[string]*big.Rat)
	for rows.Next() {
		var kind, ref, limit, reserved, settled string
		if err = rows.Scan(&kind, &ref, &limit, &reserved, &settled); err != nil {
			return nil, errBudgetProjectionDown
		}
		value, ok := decimal(limit)
		if !ok {
			return nil, errBudgetProjectionDown
		}
		held, ok := decimal(reserved)
		if !ok {
			return nil, errBudgetProjectionDown
		}
		spent, ok := decimal(settled)
		if !ok {
			return nil, errBudgetProjectionDown
		}
		key := kind + "|" + ref
		if out[key] != nil {
			return nil, errBudgetProjectionDown
		}
		remaining := new(big.Rat).Sub(value, held)
		out[key] = remaining.Sub(remaining, spent)
	}
	if err = rows.Err(); err != nil {
		return nil, errBudgetProjectionDown
	}
	return out, nil
}

// judgeCoverage 每段估算都按全命中账户重验；任一账户不足即 INSUFFICIENT。
func judgeCoverage(available map[string]*big.Rat, req application.BudgetCheck) (string, error) {
	keys := []string{"personal|" + req.EmployeeID}
	if req.ProjectID != "" {
		keys = append(keys, "project|"+req.ProjectID)
	}
	for _, group := range req.Groups {
		keys = append(keys, "organization|"+group)
	}
	accounts := make([]*big.Rat, 0, len(keys))
	for _, key := range keys {
		value := available[key]
		if value == nil {
			return application.BudgetUnknown, nil
		}
		accounts = append(accounts, value)
	}
	insufficient := false
	for _, item := range req.Estimates {
		units, ok := decimal(item.Units)
		if !ok {
			return "", errBudgetProjectionDown
		}
		for _, value := range accounts {
			if value.Cmp(units) < 0 {
				insufficient = true
			}
		}
	}
	if insufficient {
		return application.BudgetInsufficient, nil
	}
	return application.BudgetAvailable, nil
}

func decimal(raw string) (*big.Rat, bool) {
	if !decimalPattern.MatchString(raw) {
		return nil, false
	}
	value, ok := new(big.Rat).SetString(raw)
	return value, ok
}
