package metering

import (
	"context"
	"math/big"
	"sort"
	"time"
)

// UsageReadQuery 是内部读请求，由已认证主体和查询条件共同约束，不直接接受租户自报。
// 当前历史库只持有逻辑模型引用，没有可信组织和实际渠道快照，不能用猜测值过滤。
type UsageReadQuery struct {
	// Principal 由服务受众及员工委托校验产生；筛选条件不能修改它。
	Principal
	// UTC 左闭右开窗口，限制单次报表涉及的历史范围。
	From, To time.Time
	// Employee 仅为稳定内部 ID，不等同于当前操作人 Subject。
	Employee string
	// ProjectRef 只能缩小 Principal.Project 已确定的范围。
	ProjectRef string
	// LogicalModel 是锁定的逻辑模型；没有实际模型证据时不得映射成实际模型。
	LogicalModel string
	// 两者均为独立精确匹配的已知引用，不提供模糊匹配或通配权限。
	Provider, Task string
}

// UsageFact 保存一次调用的最小可信读模型，不包含供应商响应正文、凭据或账本分录。
// 该类型是领域内部读模型，不作为外部 HTTP 协议直接序列化。
type UsageFact struct {
	// 数据库 UUID 是去重键，调用入口的逻辑 ID 是关联引用，二者不可混用。
	InvocationID, InvocationRef string
	// 资源版本来自预占快照，用于历史授权及审计，不使用当前目录最新版本替换。
	Resource, ResourceVersion string
	// 供应商和价格版本是锁定的计费上下文，不能据此推断币种。
	Provider, PriceVersion string
	// Employee 可空，例如应用独立执行；ExecutionSubject 不是员工归因的替代值。
	Employee, ExecutionSubject string
	// Project、Task 是历史调用上下文，不证明当前访问者仍然具有权限。
	Project, Task string
	// Unit 只代表额度计量单位，LogicalModel 只代表原逻辑模型。
	LogicalModel, Unit string
	// ContextKind 是内部执行上下文类型，不等同于外部协议的渠道枚举。
	ContextKind string
	// State 是计量状态，不代表执行成功或失败；结果状态另在 Measurement 中。
	State string
	// OccurredAt 优先取回执发生时间，未确认调用暂用预占时间。
	OccurredAt time.Time
	// PhysicalEvidence 必须来自可信终态出站证据，单纯预占或发送准入不计入。
	PhysicalEvidence bool
	// Measurement 为 nil 表示历史证据缺失，不能以默认结构体零值代替。
	Measurement *UsageMeasurement
	// Quota 只在已授权明细提供，表示每次调用的额度，而非币种金额或账户明细。
	Quota *UsageQuota
}

// UsageReadAuthority 必须来自当前授权权威，而不是由计量库推断管理员角色。
// 查询级授权和逐对象授权独立；逐对象校验包含当前组织、项目与资源权限。
// 实现不可用时返回错误，不能降级为仅凭租户或员工 ID 放行。
type UsageReadAuthority interface {
	// 验证报表动作、管理范围及指定员工/项目是否允许查询。
	// 即使查询预期没有数据，也不能省略该校验或用空表代替拒绝。
	AuthorizeUsageQuery(context.Context, UsageReadQuery, string) error
	// 在同一动作下重新核验实际调用对象及历史归因的可见性。
	// false 表示明确不可见；error 表示权威无法完成核验，不能视为 false。
	AuthorizeUsageFact(context.Context, Principal, string, UsageFact) (bool, error)
}

// TokenTotals 使用任意精度整数累加，线上仍为十进制字符串，避免 int64 汇总溢出。
// nil 表示没有可用证据，而不是零；缓存和推理分项不参与总量推算。
type TokenTotals struct {
	Input     *string `json:"input_tokens"`
	Output    *string `json:"output_tokens"`
	Total     *string `json:"total_tokens"`
	Cached    *string `json:"cached_input_tokens"`
	Reasoning *string `json:"reasoning_tokens"`
}

// CostAmount 独立表达金额及币种；当前仅有额度单位的历史记录无法确认货币成本。
type CostAmount struct {
	Currency  string  `json:"currency"`
	Confirmed *string `json:"confirmed_amount"`
	Estimated *string `json:"estimated_amount"`
}

// UsageMetrics 区分调用记录数、可信出站数、未决计量及部分已知分项。
type UsageMetrics struct {
	// 记录总数包含未出站预占；不能将它用于供应商实发次数对账。
	InvocationCount int `json:"invocation_count"`
	// 仅计入有可信出站证据的调用，包括已确认零使用的实际调用。
	PhysicalCallCount int `json:"physical_call_count"`
	// 未决调用数含 PENDING 和 UNKNOWN，与 Token 分项未知数量独立。
	UnknownCount int `json:"unknown_count"`
	// 各项已确认部分分别累计，不从输入、输出或缓存重建未知总量。
	Tokens *TokenTotals `json:"tokens"`
	// 缺少核心 Token 分项的模型调用数，非模型调用不计入。
	TokenUnknownCount int `json:"token_unknown_count"`
	// 金额按币种分列；没有货币证据时保持 []，而不是填充零金额。
	Costs []CostAmount `json:"costs"`
	// 仍未确认最终货币成本的条数，不能从结算状态判断减少。
	CostUnknownCount int `json:"cost_unknown_count"`
}

// EmployeeUsage 仅归因到稳定内部员工 ID；显示名等待已授权目录补充。
type EmployeeUsage struct {
	EmployeeID  string       `json:"employee_id"`
	DisplayName *string      `json:"display_name"`
	Metrics     UsageMetrics `json:"metrics"`
}

// 校验有效时间窗口和筛选条件；带项目约束的主体不能扩大查询项目范围。
func (q UsageReadQuery) validate() error {
	if err := ids(q.Tenant, q.Environment, q.Subject, q.Client); err != nil {
		return err
	}
	if q.From.IsZero() || q.To.IsZero() || !q.From.Before(q.To) || q.To.Sub(q.From) > 31*24*time.Hour {
		return Invalid
	}
	for _, ref := range []string{q.Project, q.Employee, q.ProjectRef, q.LogicalModel, q.Provider, q.Task} {
		if ref != "" && !validID(ref) {
			return Invalid
		}
	}
	if q.Project != "" && q.ProjectRef != "" && q.ProjectRef != q.Project {
		return Forbidden
	}
	return nil
}

// readAuthorizedUsage 在查询权威批准后读取事实，并逐对象过滤，再允许聚合。
// 输入范围不完整、权限源异常或读取容量超限时整次失败，不返回部分数据冒充完整统计。
func (s PostgresReservations) readAuthorizedUsage(ctx context.Context, q UsageReadQuery,
	authority UsageReadAuthority, action string) ([]UsageFact, time.Time, error) {
	if err := q.validate(); err != nil {
		return nil, time.Time{}, err
	}
	if authority == nil {
		return nil, time.Time{}, PolicyDown
	}
	if q.ProjectRef == "" {
		q.ProjectRef = q.Project
	}
	if action != employeeUsageAction && q.Employee == "" {
		q.Employee = q.Subject
	}
	// HTTP 分页已绑定首读修订。直接读领域接口时，也向实时权威取得并绑定修订。
	if source, ok := authority.(usageScopeReader); ok && usageRevision(ctx) == "" {
		return s.readUsageAtRevision(ctx, q, authority, source, action)
	}
	return s.readUsageWithAuthority(ctx, q, authority, action)
}

type usageScopeReader interface {
	UsageScopeRevision(context.Context, UsageReadQuery, string) (string, error)
}

func (s PostgresReservations) readUsageAtRevision(ctx context.Context, q UsageReadQuery,
	authority UsageReadAuthority, source usageScopeReader, action string) ([]UsageFact, time.Time, error) {
	rev, err := source.UsageScopeRevision(ctx, q, action)
	if err != nil || rev == "" {
		return nil, time.Time{}, classify(err, PolicyDown)
	}
	facts, asOf, err := s.readUsageWithAuthority(withUsageRevision(ctx, rev), q, authority, action)
	if err != nil {
		return nil, time.Time{}, err
	}
	// 返回前再次确认当前修订；查询期间权限变更不得以部分成功响应。
	current, err := source.UsageScopeRevision(ctx, q, action)
	if err != nil || current == "" {
		return nil, time.Time{}, classify(err, PolicyDown)
	}
	if current != rev {
		return nil, time.Time{}, Forbidden
	}
	return facts, asOf, nil
}

func (s PostgresReservations) readUsageWithAuthority(ctx context.Context, q UsageReadQuery,
	authority UsageReadAuthority, action string) ([]UsageFact, time.Time, error) {
	if err := authority.AuthorizeUsageQuery(ctx, q, action); err != nil {
		return nil, time.Time{}, classify(err, PolicyDown)
	}
	facts, asOf, err := s.readUsageFacts(ctx, q)
	if err != nil {
		return nil, time.Time{}, err
	}
	visible := make([]UsageFact, 0, len(facts))
	for _, fact := range facts {
		ok, err := authority.AuthorizeUsageFact(ctx, q.Principal, action, fact)
		if err != nil {
			return nil, time.Time{}, classify(err, PolicyDown)
		}
		if ok {
			visible = append(visible, fact)
		}
	}
	return visible, asOf, nil
}

// ReadUsageFacts 返回完整授权范围内的调用事实，默认本人，不返回原始回执正文。
// 它是领域读取能力，不包含 HTTP 游标或外部接口的表示层转换。
func (s PostgresReservations) ReadUsageFacts(ctx context.Context, q UsageReadQuery,
	authority UsageReadAuthority) ([]UsageFact, time.Time, error) {
	return s.readAuthorizedUsage(ctx, q, authority, "usage.list")
}

// ReadEmployeeUsage 仅在领域内部返回完整的已授权员工汇总。
// HTTP 分页游标及权限修订绑定由上层契约接入前补齐，不把此方法直接挂到公开路由。
func (s PostgresReservations) ReadEmployeeUsage(ctx context.Context, q UsageReadQuery,
	authority UsageReadAuthority) ([]EmployeeUsage, time.Time, error) {
	facts, asOf, err := s.readAuthorizedUsage(ctx, q, authority, employeeUsageAction)
	if err != nil {
		return nil, time.Time{}, err
	}
	return aggregateEmployees(facts), asOf, nil
}

// 聚合前按调用 ID 去重，多账户预占和结算均不能增加调用次数。
// 系统/应用归因没有员工 ID，不构造虚假员工分组。
func aggregateEmployees(facts []UsageFact) []EmployeeUsage {
	groups := map[string]*UsageMetrics{}
	seen := map[string]bool{}
	for _, f := range facts {
		if f.Employee == "" || seen[f.InvocationID] {
			continue
		}
		seen[f.InvocationID] = true
		m := groups[f.Employee]
		if m == nil {
			m = &UsageMetrics{Costs: []CostAmount{}}
			groups[f.Employee] = m
		}
		m.add(f)
	}
	out := make([]EmployeeUsage, 0, len(groups))
	for employee, metrics := range groups {
		out = append(out, EmployeeUsage{EmployeeID: employee, Metrics: *metrics})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].EmployeeID < out[j].EmployeeID })
	return out
}

// 仅累计可信分项，不以额度终态推断 Token 或金额；缺失核心分项单独计数。
func (m *UsageMetrics) add(f UsageFact) {
	m.InvocationCount++
	if f.PhysicalEvidence {
		m.PhysicalCallCount++
	}
	if f.State == "PENDING" || f.State == "UNKNOWN" {
		m.UnknownCount++
	}
	// 在独立货币费率及对账证据接入前，所有成本事实保持未知。
	m.CostUnknownCount++
	if f.LogicalModel == "" {
		return
	}
	if f.Measurement == nil || f.Measurement.TokenState != "CONFIRMED" {
		m.TokenUnknownCount++
	}
	if f.Measurement == nil || f.Measurement.Tokens == nil {
		return
	}
	if m.Tokens == nil {
		m.Tokens = &TokenTotals{}
	}
	t := f.Measurement.Tokens
	addToken(&m.Tokens.Input, t.Input)
	addToken(&m.Tokens.Output, t.Output)
	addToken(&m.Tokens.Total, t.Total)
	addToken(&m.Tokens.Cached, t.Cached)
	addToken(&m.Tokens.Reasoning, t.Reasoning)
}

// 输入来自持久化校验通过的非负 int64，累计结果可超出单次调用的计数上限。
func addToken(dst **string, value *int64) {
	if value == nil {
		return
	}
	n := big.NewInt(*value)
	if *dst != nil {
		previous, _ := new(big.Int).SetString(**dst, 10)
		n.Add(n, previous)
	}
	text := n.String()
	*dst = &text
}
