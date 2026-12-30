package metering

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
)

const usageDetailAction = "usage.read"

// 按计量库主键读取，不用可能被重试链路复用的关联引用，也不扫描窗口内的调用。
// 项目约束是已认证的委托范围，空值不授予任何额外权限，仍须逐对象在线核验。
const usageDetailSQL = usageFactProjection + `
 AND i.id=$3::uuid AND ($4='' OR s.project_ref=$4)`

// 同一调用可能扣多个账户。先按账户计算净额，再核对各账户一致，只返回一次额度。
// 额度差异须对账，不以最大值、最小值或部分账户猜测消费。
const detailQuotaSQL = `WITH account_amounts AS (
 SELECT account_id,SUM(delta_reserved) AS held,SUM(delta_settled) AS spent
 FROM meter.ledger WHERE tenant_id=$1 AND invocation_id=$2::uuid GROUP BY account_id
)
SELECT trim_scale(min(held))::text,trim_scale(min(spent))::text,coalesce(
 min(held)<0 OR min(spent)<0 OR min(held)<>max(held) OR min(spent)<>max(spent),false)
FROM account_amounts`

// UsageQuota 的两个字段是十进制字符串。没有账本证据或尚未确认分别保留 null。
type UsageQuota struct {
	Reserved *string
	Settled  *string
}

type detailQuota struct {
	reserved, settled sql.NullString
	conflict          bool
}

func (q detailQuota) value(state string) *UsageQuota {
	if !q.reserved.Valid {
		return nil
	}
	out := &UsageQuota{Reserved: &q.reserved.String}
	// 仅已结算状态确认计费额度；释放不等同于供应商已确认无消耗。
	if state == "SETTLED" && q.settled.Valid {
		out.Settled = &q.settled.String
	}
	return out
}

func readDetailQuota(ctx context.Context, tx *sql.Tx, t UsageDetailTarget) (detailQuota, error) {
	var q detailQuota
	err := tx.QueryRowContext(ctx, detailQuotaSQL, t.Tenant, t.InvocationID).
		Scan(&q.reserved, &q.settled, &q.conflict)
	return q, err
}

var usageInvocationID = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

// UsageDetailTarget 只接受成功授权后交付的内部调用 UUID，操作者身份来自上游委托。
// 调用归属不从 URL 或客户端上传的员工 ID 推导。
type UsageDetailTarget struct {
	Principal
	InvocationID string
}

// UsageDetailAuthority 是单次调用的独立读权限，不复用员工列表授权。
// 请求决策必须返回当前授权修订，覆盖委托、对象、项目和组织可见性；找不到对象与
// 对象不可见对外统一为 NotFound，无法计算当前授权时返回错误而不是不可见。
type UsageDetailAuthority interface {
	AuthorizeUsageDetail(context.Context, UsageDetailTarget, string) (revision string, err error)
	AuthorizeUsageFact(context.Context, Principal, string, UsageFact) (bool, error)
}

// ReadUsageDetail 只返回已授权的领域事实，不替换现有回执恢复 HTTP 接口。
// 查询权限在访问数据库前校验，返回数据前再校验修订，避免权限变化中泄露读结果。
// 对象身份权限判定不读取 Token 分项；分项只在成功判权后反序列化。
func (s PostgresReservations) ReadUsageDetail(ctx context.Context, target UsageDetailTarget,
	authority UsageDetailAuthority) (UsageFact, error) {
	var empty UsageFact
	if ids(target.Tenant, target.Environment, target.Subject, target.Client) != nil ||
		(target.Project != "" && !validID(target.Project)) ||
		!usageInvocationID.MatchString(target.InvocationID) {
		return empty, Invalid
	}
	if authority == nil {
		return empty, PolicyDown
	}
	revision, err := detailRevision(ctx, authority, target)
	if err != nil {
		return empty, err
	}
	fact, raw, quota, err := s.readUsageDetailFact(ctx, target)
	if err != nil {
		return empty, err
	}
	visible, err := authority.AuthorizeUsageFact(
		withUsageRevision(ctx, revision), target.Principal, usageDetailAction, fact,
	)
	if err != nil {
		return empty, classify(err, PolicyDown)
	}
	if !visible {
		return empty, NotFound
	}
	current, err := detailRevision(ctx, authority, target)
	if err != nil {
		return empty, err
	}
	if current != revision {
		return empty, NotFound
	}
	if quota.conflict {
		return empty, Internal
	}
	fact.Quota = quota.value(fact.State)
	return decodeUsageMeasurement(fact, raw)
}

// 不缓存允许结论；空修订无法判定是否发生过权限变更，视作授权依赖异常。
func detailRevision(ctx context.Context, a UsageDetailAuthority, t UsageDetailTarget) (string, error) {
	rev, err := a.AuthorizeUsageDetail(ctx, t, usageDetailAction)
	if err != nil {
		return "", classify(err, PolicyDown)
	}
	if rev == "" {
		return "", PolicyDown
	}
	return rev, nil
}

// 显式租户、环境、项目条件和只读事务 RLS 同时生效；提前释放数据库事务，
// 不持有连接等待远程对象授权。原始分项字节仅留在计量域供授权后解码。
func (s PostgresReservations) readUsageDetailFact(ctx context.Context,
	t UsageDetailTarget) (UsageFact, []byte, detailQuota, error) {
	if s.DB == nil {
		return UsageFact{}, nil, detailQuota{}, DependencyDown
	}
	// 调用状态和账本余额使用同一快照，避免恰逢结算时读到不一致的分项。
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return UsageFact{}, nil, detailQuota{}, DependencyDown
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT set_config('control_plane.tenant_id',$1,true)`, t.Tenant); err != nil {
		return UsageFact{}, nil, detailQuota{}, DependencyDown
	}
	row := tx.QueryRowContext(ctx, usageDetailSQL, t.Tenant, t.Environment, t.InvocationID, t.Project)
	f, raw, err := scanUsageProjection(row)
	if errors.Is(err, sql.ErrNoRows) {
		return UsageFact{}, nil, detailQuota{}, NotFound
	}
	if err != nil {
		return UsageFact{}, nil, detailQuota{}, DependencyDown
	}
	quota, err := readDetailQuota(ctx, tx, t)
	if err != nil || tx.Commit() != nil {
		return UsageFact{}, nil, detailQuota{}, DependencyDown
	}
	return f, raw, quota, nil
}
