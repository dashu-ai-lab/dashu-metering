package meterstore

import (
	"context"
	"database/sql"
	"errors"
	"regexp"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

var (
	errQuotaBalanceDown = specconst.Fail(specconst.CodeDependency, "余额只读投影不可用", nil)
	quotaAccountPattern = regexp.MustCompile(`^[0-9a-fA-F-]{36}$`)
)

// 单账户余额只由目标 accounts 与 append-only 账本汇总；HOLD 正、RELEASE／REVERSAL 负。
// as_of 取语句级 UTC 水位，config_revision 直接读账户配置修订，不用 HTTP ETag 或缓存快照。
const quotaBalanceSQL = `SELECT a.account_id::text, a.unit, a.absolute_limit::text,
    a.config_revision::text, COALESCE(l.settled, 0)::text,
    (COALESCE(l.held, 0) + COALESCE(l.released, 0))::text,
    to_char(statement_timestamp() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"')
    FROM meter.accounts a
    LEFT JOIN LATERAL (
        SELECT COALESCE(sum(delta) FILTER (WHERE entry_kind='SETTLEMENT'), 0) AS settled,
               COALESCE(sum(delta) FILTER (WHERE entry_kind='HOLD'), 0) AS held,
               COALESCE(sum(delta) FILTER (WHERE entry_kind IN ('RELEASE','REVERSAL')), 0) AS released
        FROM meter.ledger l
        WHERE l.environment_ref=a.environment_ref AND l.tenant_id=a.tenant_id
          AND l.account_id=a.account_id
    ) l ON true
    WHERE a.environment_ref=$1 AND a.tenant_id=$2 AND a.account_id=$3::uuid`

// QuotaBalance 是 meter 库只读端口，不接受请求体自报租户、环境或账户归属。
type QuotaBalance struct{ db *sql.DB }

// NewQuotaBalance 只校验连接句柄；正式空库初始化与角色重授不在此执行。
func NewQuotaBalance(db *sql.DB) (*QuotaBalance, error) {
	if db == nil {
		return nil, errQuotaBalanceDown
	}
	return &QuotaBalance{db: db}, nil
}

// Balance 按作用域组合键读取单账户事实；查无记录只表示对象不可见，不填零余额。
func (p *QuotaBalance) Balance(ctx context.Context, scope application.Scope,
	account string) (application.BalanceFacts, bool, error) {
	var out application.BalanceFacts
	if p == nil || p.db == nil || scope.Tenant == "" || scope.Environment == "" {
		return out, false, errQuotaBalanceDown
	}
	if !quotaAccountPattern.MatchString(account) {
		return out, false, nil
	}
	err := p.db.QueryRowContext(ctx, quotaBalanceSQL, scope.Environment,
		scope.Tenant, account).Scan(&out.AccountID, &out.Unit, &out.Limit,
		&out.ConfigRevision, &out.Settled, &out.Reserved, &out.AsOfUTC)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, errQuotaBalanceDown
	}
	return out, true, nil
}
