package application

import (
	"context"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 预算预检三态只表达覆盖、一致性与可用性，不等于数据库故障或准入许可。
const (
	BudgetAvailable    = "AVAILABLE"
	BudgetInsufficient = "INSUFFICIENT"
	BudgetUnknown      = "UNKNOWN"
)

var (
	// ErrBindingMismatch 表示请求绑定与可信上下文不符，不通过代理身份头修补。
	ErrBindingMismatch = specconst.Fail(specconst.CodeForbidden, "绑定关系不一致", nil)
	// ErrProjectionDown 表示只读投影不可信或不完整，失败关闭为 UNKNOWN。
	ErrProjectionDown = specconst.Fail(specconst.CodeDependency, "只读投影不可用", nil)
	// ErrTariffConflict 表示窗口或围栏冲突，不挑最新、不挑最便宜、不返回部分围栏。
	ErrTariffConflict = specconst.Fail(specconst.CodeConflict, "费率窗口冲突", nil)
	// ErrTariffUnavailable 表示费率库不可用，不以缓存回退代替权威读取。
	ErrTariffUnavailable = specconst.Fail(specconst.CodeDependency, "费率库不可用", nil)
)

// Estimate 是单一资源的非零定点估算，resource 在请求内唯一。
type Estimate struct {
	Resource string
	Units    string
}

// BudgetCheck 是只读覆盖判定的规范化输入；租户与环境仍需与可信上下文比对。
type BudgetCheck struct {
	Tenant, Environment, EmployeeID, ProjectID, Unit string
	Groups                                           []string
	Estimates                                        []Estimate
}

// BudgetProjection 只读账户与账本快照，不写 HOLD、不授许可、不返回内部账户 ID。
type BudgetProjection interface {
	Coverage(context.Context, Scope, BudgetCheck) (string, error)
}

// TariffPreview 是当前费率的预览投影，不含历史结算所需的新版本回退。
// ReadAtUTC 是费率库给出的权威读取时点，窗口必须满足 effective_at ≤ 读取时点 < ends_at。
type TariffPreview struct {
	VersionID, ResourceScope, Unit                  string
	EffectiveAtUTC, EndsAtUTC, ReadAtUTC, RateItems string
}

// TariffProjection 只按权威读取时点返回唯一有效版本；不缓存、不回退。
type TariffProjection interface {
	Current(context.Context, Scope) (TariffPreview, error)
}

// CheckTaskBudget 比对可信上下文后只读三段判定；权威事实不足按 UNKNOWN 收口。
func CheckTaskBudget(
	ctx context.Context, caller Caller, req BudgetCheck, projection BudgetProjection,
) (string, error) {
	if caller.Tenant == "" || caller.Environment == "" ||
		caller.Tenant != req.Tenant || caller.Environment != req.Environment {
		return "", Coded(ErrBindingMismatch)
	}
	if projection == nil {
		return "", Coded(ErrProjectionDown)
	}
	status, err := projection.Coverage(ctx, Scope{Tenant: caller.Tenant,
		Environment: caller.Environment}, req)
	if err != nil {
		return "", Coded(err)
	}
	switch status {
	case BudgetAvailable, BudgetInsufficient, BudgetUnknown:
		return status, nil
	default:
		return "", Coded(ErrProjectionDown)
	}
}
