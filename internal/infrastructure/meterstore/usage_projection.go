package meterstore

import (
	"context"
	"database/sql"
	"errors"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

var errUsageProjectionDown = specconst.Fail(specconst.CodeDependency, "用量投影不可用", nil)

// 只读投影按 invocation_id 唯一分组；账本差额由 LATERAL 汇总，不返回账项正文。
const usageFactsSQL = `SELECT i.invocation_id::text, i.employee_ref, s.identity_ref,
    s.root_task_ref, i.project_ref, i.resource_version_ref, i.model_ref,
    i.environment_ref, COALESCE(l.unit, ''), COALESCE(l.reserved, 0)::text,
    l.settled::text, i.reservation_state,
    to_char(i.occurred_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
    to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
    EXISTS (SELECT 1 FROM meter.invocation_resolution r
      WHERE r.environment_ref=i.environment_ref AND r.tenant_id=i.tenant_id
        AND r.invocation_id=i.invocation_id AND r.terminal_state='SETTLED'
        AND r.billing_certainty='CONFIRMED'), s.context_kind
    FROM meter.invocations i
    JOIN meter.invocation_scope s ON s.environment_ref=i.environment_ref
      AND s.tenant_id=i.tenant_id AND s.invocation_id=i.invocation_id
    LEFT JOIN LATERAL (
      SELECT min(l.unit) AS unit,
        COALESCE(sum(l.delta) FILTER (WHERE l.entry_kind='HOLD'), 0) AS reserved,
        sum(l.delta) FILTER (WHERE l.entry_kind='SETTLEMENT') AS settled
      FROM meter.ledger l
      WHERE l.environment_ref=i.environment_ref AND l.tenant_id=i.tenant_id
        AND l.invocation_id=i.invocation_id
    ) l ON true
    WHERE i.environment_ref=$1 AND i.tenant_id=$2
      AND i.occurred_at >= $3::timestamptz AND i.occurred_at < $4::timestamptz
      AND ($5='' OR i.project_ref=$5) AND ($6='' OR i.employee_ref=$6)
      AND ($7='' OR i.model_ref=$7)
    ORDER BY i.invocation_id LIMIT $8 OFFSET $9`

const usageDetailSQL = `SELECT i.invocation_id::text, i.employee_ref, s.identity_ref,
    s.root_task_ref, i.project_ref, i.resource_version_ref, i.model_ref,
    i.environment_ref, COALESCE(l.unit, ''), COALESCE(l.reserved, 0)::text,
    l.settled::text, i.reservation_state,
    to_char(i.occurred_at AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
    to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.US"Z"'),
    EXISTS (SELECT 1 FROM meter.invocation_resolution r
      WHERE r.environment_ref=i.environment_ref AND r.tenant_id=i.tenant_id
        AND r.invocation_id=i.invocation_id AND r.terminal_state='SETTLED'
        AND r.billing_certainty='CONFIRMED'), s.context_kind
    FROM meter.invocations i
    JOIN meter.invocation_scope s ON s.environment_ref=i.environment_ref
      AND s.tenant_id=i.tenant_id AND s.invocation_id=i.invocation_id
    LEFT JOIN LATERAL (
      SELECT min(l.unit) AS unit,
        COALESCE(sum(l.delta) FILTER (WHERE l.entry_kind='HOLD'), 0) AS reserved,
        sum(l.delta) FILTER (WHERE l.entry_kind='SETTLEMENT') AS settled
      FROM meter.ledger l
      WHERE l.environment_ref=i.environment_ref AND l.tenant_id=i.tenant_id
        AND l.invocation_id=i.invocation_id
    ) l ON true
    WHERE i.environment_ref=$1 AND i.tenant_id=$2 AND i.invocation_id=$3::uuid`

// UsageProjection 是 meter 单库只读用量事实投影，不读写额度账户或跨域目录。
type UsageProjection struct{ db *sql.DB }

func NewUsageProjection(db *sql.DB) (*UsageProjection, error) {
	if db == nil {
		return nil, errUsageProjectionDown
	}
	return &UsageProjection{db: db}, nil
}

// Read 只返回 UTC 左闭右开窗口内的唯一调用行；LIMIT+1 用于判定下一页。
func (p *UsageProjection) Read(ctx context.Context, scope application.Scope,
	query application.UsageQuery, offset int) ([]application.UsageFact, bool, error) {
	if p == nil || p.db == nil || scope.Tenant == "" || scope.Environment == "" ||
		offset < 0 {
		return nil, false, errUsageProjectionDown
	}
	rows, err := p.db.QueryContext(ctx, usageFactsSQL, scope.Environment, scope.Tenant,
		query.FromUTC, query.ToUTC, query.ProjectRef, query.SubjectRef, query.ModelRef,
		query.Limit+1, offset)
	if err != nil {
		return nil, false, infraError(err)
	}
	defer rows.Close()
	items, err := scanUsageFacts(rows)
	if err != nil {
		return nil, false, err
	}
	more := len(items) > query.Limit
	if more {
		items = items[:query.Limit]
	}
	return items, more, nil
}

// Detail 只按原调用标识读取唯一行；查无一行由调用方统一按 404001 拒绝。
func (p *UsageProjection) Detail(ctx context.Context, scope application.Scope,
	id string) (application.UsageFact, bool, error) {
	if p == nil || p.db == nil || scope.Tenant == "" || scope.Environment == "" ||
		!application.ValidInvocationID(id) {
		return application.UsageFact{}, false, errUsageProjectionDown
	}
	rows, err := p.db.QueryContext(ctx, usageDetailSQL, scope.Environment, scope.Tenant, id)
	if err != nil {
		return application.UsageFact{}, false, infraError(err)
	}
	defer rows.Close()
	items, err := scanUsageFacts(rows)
	if err != nil {
		return application.UsageFact{}, false, err
	}
	if len(items) == 0 {
		return application.UsageFact{}, false, nil
	}
	return items[0], true, nil
}

func scanUsageFacts(rows *sql.Rows) ([]application.UsageFact, error) {
	items := make([]application.UsageFact, 0)
	for rows.Next() {
		var fact application.UsageFact
		var settled sql.NullString
		if err := rows.Scan(&fact.InvocationID, &fact.EmployeeRef,
			&fact.ExecutionSubjectRef, &fact.TaskID, &fact.ProjectRef, &fact.ResourceID,
			&fact.ModelRef, &fact.EnvironmentRef, &fact.Unit, &fact.Reserved, &settled,
			&fact.ReservationState, &fact.OccurredAtUTC, &fact.AsOfUTC,
			&fact.TerminalEvidence, &fact.Channel); err != nil {
			return nil, errUsageProjectionDown
		}
		if settled.Valid {
			fact.Settled = &settled.String
		}
		items = append(items, fact)
	}
	if err := rows.Err(); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return items, nil
		}
		return nil, infraError(err)
	}
	return items, nil
}
