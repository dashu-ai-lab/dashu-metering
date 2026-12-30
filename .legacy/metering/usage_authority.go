package metering

import (
	"context"
	"time"
)

const (
	usageQueryDecision  = "QUERY"
	usageDetailDecision = "DETAIL"
	usageObjectDecision = "OBJECT"
)

// UsageDecisionRequest 只向授权域传递判权所需的引用，不包含用量、金额或原始回执。
// 主体来自已验证的服务身份和员工委托；目标员工不是当前操作者。
// 对象检查必须在给定修订下判断实际资源、历史归因和当前组织/项目可见性。
// 若授权源不能解析历史组织或完整范围，应明确拒绝或报错，不可按同租户放行。
type UsageDecisionRequest struct {
	Principal        `json:"principal"`
	Action           string    `json:"action"`
	Kind             string    `json:"kind"`
	ExpectedRevision string    `json:"expected_revision"`
	From             time.Time `json:"from"`
	To               time.Time `json:"to"`
	Employee         string    `json:"employee_ref"`
	ProjectRef       string    `json:"project_ref"`
	LogicalModel     string    `json:"logical_model_ref"`
	Provider         string    `json:"provider_ref"`
	Task             string    `json:"task_id"`
	InvocationID     string    `json:"invocation_id"`
	Resource         string    `json:"resource_ref"`
	ResourceVersion  string    `json:"resource_version_id"`
}

// UsageDecision 由授权权威返回，须回显确切请求以隔离错误路由和关联错位。
// 允许和拒绝均须携带实时修订。身份会话版本或服务启动版本不是授权修订。
type UsageDecision struct {
	Request  UsageDecisionRequest `json:"request"`
	Revision string               `json:"revision"`
	Allowed  bool                 `json:"allowed"`
}

// UsageDecisionSource 由部署端接入实时授权服务。每次调用独立判权，禁止缓存正向结果。
// 权威须使用不会复用的修订标识，覆盖组织、项目、资源及委托可见性的变更。
type UsageDecisionSource interface {
	DecideUsage(context.Context, UsageDecisionRequest) (UsageDecision, error)
}

// LiveUsageAuthority 是报表和下钻共用的权威接入适配器。它不定义角色规则，也不读取身份数据库。
// 客户端匹配仅用于收紧服务入口；不能替代底层服务凭据、委托验证或业务权限。
type LiveUsageAuthority struct {
	source UsageDecisionSource
	client string
}

func NewLiveUsageAuthority(source UsageDecisionSource, client string) (*LiveUsageAuthority, error) {
	if source == nil || !validID(client) {
		return nil, PolicyDown
	}
	return &LiveUsageAuthority{source: source, client: client}, nil
}

var (
	_ EmployeeUsageAuthority = (*LiveUsageAuthority)(nil)
	_ UsageDetailAuthority   = (*LiveUsageAuthority)(nil)
)

// 请求级授权和逐对象授权复用相同修订，但修订只在内部调用上下文传递，不接受请求头自报。
type usageRevisionKey struct{}

func withUsageRevision(ctx context.Context, revision string) context.Context {
	return context.WithValue(ctx, usageRevisionKey{}, revision)
}

func usageRevision(ctx context.Context) string {
	v, _ := ctx.Value(usageRevisionKey{}).(string)
	return v
}

// 查询过滤须整体进入权威决策；授权一个项目不等于允许查看该项目下所有员工。
func usageQueryRequest(q UsageReadQuery, action string) UsageDecisionRequest {
	return UsageDecisionRequest{Principal: q.Principal, Action: action, Kind: usageQueryDecision,
		From: q.From.UTC(), To: q.To.UTC(), Employee: q.Employee, ProjectRef: q.ProjectRef,
		LogicalModel: q.LogicalModel, Provider: q.Provider, Task: q.Task}
}

func (a *LiveUsageAuthority) UsageScopeRevision(ctx context.Context, q UsageReadQuery,
	action string) (string, error) {
	if action != employeeUsageAction && action != "usage.list" {
		return "", Forbidden
	}
	return a.allowedRevision(ctx, usageQueryRequest(q, action))
}

func (a *LiveUsageAuthority) AuthorizeUsageQuery(ctx context.Context, q UsageReadQuery, action string) error {
	_, err := a.UsageScopeRevision(ctx, q, action)
	return err
}

func (a *LiveUsageAuthority) AuthorizeUsageDetail(ctx context.Context, t UsageDetailTarget,
	action string) (string, error) {
	if action != usageDetailAction {
		return "", Forbidden
	}
	return a.allowedRevision(ctx, UsageDecisionRequest{Principal: t.Principal, Action: action,
		Kind: usageDetailDecision, InvocationID: t.InvocationID, ProjectRef: t.Project})
}

func (a *LiveUsageAuthority) AuthorizeUsageFact(ctx context.Context, p Principal, action string,
	f UsageFact) (bool, error) {
	switch action {
	case employeeUsageAction, "usage.list", usageDetailAction:
	default:
		return false, Forbidden
	}
	if usageRevision(ctx) == "" {
		return false, PolicyDown
	}
	out, err := a.decide(ctx, UsageDecisionRequest{Principal: p, Action: action, Kind: usageObjectDecision,
		InvocationID: f.InvocationID, Resource: f.Resource, ResourceVersion: f.ResourceVersion,
		Employee: f.Employee, ProjectRef: f.Project, Task: f.Task})
	return out.Allowed, err
}

func (a *LiveUsageAuthority) allowedRevision(ctx context.Context, request UsageDecisionRequest) (string, error) {
	out, err := a.decide(ctx, request)
	if err != nil {
		return "", err
	}
	if !out.Allowed {
		return "", Forbidden
	}
	return out.Revision, nil
}

// 不把上游故障、关联错误或不同修订下的允许当成有效判权，整次拒绝返回部分报表。
// 回显的时间字段按相同瞬间比较，避免序列化后的时区表示造成误判。
func (a *LiveUsageAuthority) decide(ctx context.Context, req UsageDecisionRequest) (UsageDecision, error) {
	if a == nil || a.source == nil {
		return UsageDecision{}, PolicyDown
	}
	if req.Client != a.client {
		return UsageDecision{}, Forbidden
	}
	req.ExpectedRevision = usageRevision(ctx)
	out, err := a.source.DecideUsage(ctx, req)
	if err != nil {
		return UsageDecision{}, PolicyDown
	}
	out.Request.From, out.Request.To = out.Request.From.UTC(), out.Request.To.UTC()
	if out.Request != req || out.Revision == "" {
		return UsageDecision{}, PolicyDown
	}
	if req.ExpectedRevision != "" && req.ExpectedRevision != out.Revision {
		return UsageDecision{}, Forbidden
	}
	return out, nil
}
