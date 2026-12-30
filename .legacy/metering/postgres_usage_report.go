package metering

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// 当前逐对象授权读路径设置硬上限，避免查询遍历无限历史或返回截断后的错误合计。
// 正式高容量查询需由治理权威提供可下推的授权范围及相应索引。
const usageFactLimit = 10000

// 只读取计量自身的调用及不可变归因快照，不与其他领域数据库关联。
// 账本一调用多账户，不能直接 JOIN 账本产生重复行。已知回执时间优先于预占时间。
// 历史缺失归因时不能把发起主体或执行主体替代成员 ID。
const usageFactProjection = `SELECT i.id::text AS invocation_id,coalesce(r.invocation_ref,i.id::text) AS invocation_ref,
 i.resource_ref,i.version_ref,i.provider_ref,coalesce(s.price_version,'') AS price_version,
 coalesce(s.employee_ref,'') AS employee_ref,coalesce(s.execution_subject_ref,i.actor_ref) AS execution_subject,
 coalesce(s.project_ref,'') AS project_ref,coalesce(s.task_id,'') AS task_id,
 coalesce(s.logical_model_ref,'') AS logical_model_ref,coalesce(s.unit,'') AS unit,
 coalesce(s.context_kind,'') AS context_kind,i.status,
 coalesce((i.usage->>'occurred_at')::timestamptz,i.created_at) AS occurred_at,
 (i.external_call_id IS NOT NULL AND i.status IN ('SETTLED','RELEASED')) AS physical_evidence,
 i.usage->'measurement' AS measurement
 FROM meter.invocations i
 LEFT JOIN meter.invocation_scope s ON (s.tenant_id,s.invocation_id)=(i.tenant_id,i.id)
 LEFT JOIN meter.reservation_commands r ON (r.tenant_id,r.invocation_id)=(i.tenant_id,i.id)
 WHERE i.tenant_id=$1 AND i.environment_ref=$2`

const usageFactsSQL = `WITH facts AS (` + usageFactProjection + `)
SELECT * FROM facts WHERE occurred_at >= $3 AND occurred_at < $4
 AND ($5='' OR employee_ref=$5) AND ($6='' OR project_ref=$6)
 AND ($7='' OR logical_model_ref=$7) AND ($8='' OR provider_ref=$8) AND ($9='' OR task_id=$9)
 ORDER BY occurred_at DESC,invocation_id DESC LIMIT $10`

// 使用同一个只读快照获取数据和水位；显式租户条件与 RLS 同时生效。
// DB 查询异常和容量超限均为失败，不返回部分结果或伪造零用量。
func (s PostgresReservations) readUsageFacts(ctx context.Context, q UsageReadQuery) ([]UsageFact, time.Time, error) {
	if s.DB == nil {
		return nil, time.Time{}, DependencyDown
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, time.Time{}, DependencyDown
	}
	defer tx.Rollback()
	var asOf time.Time
	if err = tx.QueryRowContext(ctx, `SELECT set_config('control_plane.tenant_id',$1,true),transaction_timestamp()`,
		q.Tenant).Scan(new(string), &asOf); err != nil {
		return nil, time.Time{}, DependencyDown
	}
	facts, err := queryUsageFacts(ctx, tx, q)
	if err != nil {
		return nil, time.Time{}, err
	}
	if err = tx.Commit(); err != nil {
		return nil, time.Time{}, DependencyDown
	}
	return facts, asOf.UTC(), nil
}

// 参数化查询，不拼接用户筛选条件；只读取计量分项并检查持久化结构。
func queryUsageFacts(ctx context.Context, tx *sql.Tx, q UsageReadQuery) ([]UsageFact, error) {
	rows, err := tx.QueryContext(ctx, usageFactsSQL, q.Tenant, q.Environment, q.From.UTC(), q.To.UTC(),
		q.Employee, q.ProjectRef, q.LogicalModel, q.Provider, q.Task, usageFactLimit+1)
	if err != nil {
		return nil, DependencyDown
	}
	defer rows.Close()
	facts := make([]UsageFact, 0)
	for rows.Next() {
		if len(facts) == usageFactLimit {
			return nil, DependencyDown
		}
		fact, err := scanUsageFact(rows)
		if err != nil {
			return nil, err
		}
		facts = append(facts, fact)
	}
	if err = rows.Err(); err != nil {
		return nil, DependencyDown
	}
	return facts, nil
}

// 列表与明细共享列投影。明细可先根据归因字段验权，再解析分项。
func scanUsageProjection(row interface{ Scan(...any) error }) (UsageFact, []byte, error) {
	var f UsageFact
	var raw []byte
	err := row.Scan(&f.InvocationID, &f.InvocationRef, &f.Resource, &f.ResourceVersion, &f.Provider,
		&f.PriceVersion, &f.Employee, &f.ExecutionSubject, &f.Project, &f.Task, &f.LogicalModel, &f.Unit,
		&f.ContextKind, &f.State, &f.OccurredAt, &f.PhysicalEvidence, &raw)
	f.OccurredAt = f.OccurredAt.UTC()
	return f, raw, err
}

func scanUsageFact(rows *sql.Rows) (UsageFact, error) {
	f, raw, err := scanUsageProjection(rows)
	if err != nil {
		return UsageFact{}, DependencyDown
	}
	return decodeUsageMeasurement(f, raw)
}

// 历史缺失分项为未知；非法分项不能进入统计。投影不包含外部回执 ID 或原始正文。
func decodeUsageMeasurement(f UsageFact, raw []byte) (UsageFact, error) {
	if len(raw) != 0 && string(raw) != "null" {
		var m UsageMeasurement
		if json.Unmarshal(raw, &m) != nil || m.validate(f.State == "RELEASED") != nil {
			return UsageFact{}, Internal
		}
		f.Measurement = &m
	}
	return f, nil
}
