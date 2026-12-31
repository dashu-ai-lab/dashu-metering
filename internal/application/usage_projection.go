package application

import (
	"context"
	"math/big"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 用量投影状态的登记取值；RECONCILING 只映射为 UNKNOWN。
const (
	UsageStateReserved = "RESERVED"
	UsageStateSettled  = "SETTLED"
	UsageStateReleased = "RELEASED"
	UsageStateUnknown  = "UNKNOWN"
	usageScale         = 12
)

var (
	// ErrUsageObjectInvisible 把对象不可见与不存在统一收敛，不返回分项。
	ErrUsageObjectInvisible = specconst.Fail(specconst.CodeNotFound, "对象不存在或不可见", nil)
	// ErrUsageRevisionChanged 表示读取期间权限修订变化，整次拒绝并要求重查。
	ErrUsageRevisionChanged = specconst.Fail(specconst.CodeConflict, "权限修订已变化", nil)
	// ErrUsageFactInconsistent 表示状态与必填字段矛盾，不按零值补齐或改判终态。
	ErrUsageFactInconsistent = specconst.Fail(specconst.CodeInternal, "用量事实不自洽", nil)
)

// UsageFact 是唯一调用的本域事实；原始分项只在对象验权通过后反序列化。
type UsageFact struct {
	InvocationID, EmployeeRef, ExecutionSubjectRef, TaskID    string
	ProjectRef, ResourceID, ModelRef, Channel, EnvironmentRef string
	Unit, Reserved, ReservationState, OccurredAtUTC, AsOfUTC  string
	Settled                                                   *string
	TerminalEvidence                                          bool
	TokenState, CostState, ResultStatus                       string
	MeasurementRaw                                            []byte
	Measurement                                               *UsageMeasurement
}

// UsageMetricsFacts 按唯一调用计一次，不因多账户分录或分项缺失放大计数。
type UsageMetricsFacts struct {
	InvocationCount   int
	PhysicalCallCount int
	UnknownCount      int
	TokenUnknownCount int
	CostUnknownCount  int
	ReservedTotal     string
	SettledTotal      string
	Tokens            *UsageTokenFacts
	Costs             []UsageCostFacts
}

// UsageFacts 是前后验权一致后的整次投影；修订变化时不返回任何部分对象。
type UsageFacts struct {
	Items    []UsageFact
	Metrics  UsageMetricsFacts
	More     bool
	Revision string
	AsOfUTC  string
}

// UsageVisibility 是逐对象在线判权；不可见与不存在统一由调用方映射为 404001。
type UsageVisibility interface {
	Visible(context.Context, Caller, Scope, string) (bool, error)
}

// UsageFactReader 只读当前可见范围内的唯一调用事实，不返回账本或供应商正文。
type UsageFactReader interface {
	Read(context.Context, Scope, UsageQuery, int) ([]UsageFact, bool, error)
	Detail(context.Context, Scope, string) (UsageFact, bool, error)
}

// CollectUsage 先验受众、独立动作、作用域与查询级修订，逐对象验权后才聚合。
func CollectUsage(ctx context.Context, authority AuthorityRevisionReader,
	visibility UsageVisibility, reader UsageFactReader, caller Caller,
	query UsageQuery, invocationID string, offset int) (UsageFacts, error) {
	revision, err := usageAccess(ctx, authority, visibility, reader, caller)
	if err != nil {
		return UsageFacts{}, err
	}
	scope := Scope{Tenant: caller.Tenant, Environment: caller.Environment}
	items, more, err := usageRead(ctx, reader, scope, query, invocationID, offset)
	if err != nil {
		return UsageFacts{}, err
	}
	verified, err := usageVerify(ctx, visibility, caller, scope, items)
	if err != nil {
		return UsageFacts{}, err
	}
	last, err := usageCurrentRevision(ctx, authority, caller, scope)
	if err != nil {
		return UsageFacts{}, err
	}
	if last != revision {
		return UsageFacts{}, ErrUsageRevisionChanged
	}
	return usageFactsResult(verified, more, revision)
}

// usageAccess 在访问数据源前完成受众、动作、作用域与查询级修订核验。
func usageAccess(ctx context.Context, authority AuthorityRevisionReader,
	visibility UsageVisibility, reader UsageFactReader, caller Caller) (string, error) {
	if caller.Audience != specconst.AudienceRead || caller.Action == "" ||
		caller.Tenant == "" || caller.Environment == "" {
		return "", ErrUsageAuthorityDown
	}
	if authority == nil || visibility == nil {
		return "", ErrUsageAuthorityDown
	}
	if reader == nil {
		return "", ErrUsageProjectionDown
	}
	return usageCurrentRevision(ctx, authority, caller,
		Scope{Tenant: caller.Tenant, Environment: caller.Environment})
}

func usageCurrentRevision(ctx context.Context, authority AuthorityRevisionReader,
	caller Caller, scope Scope) (string, error) {
	revision, err := authority.Revision(ctx, caller, scope)
	if err != nil {
		return "", specconst.Fail(specconst.CodePolicy, "授权权威不可用", err)
	}
	if revision == "" {
		return "", ErrUsageAuthorityDown
	}
	return revision, nil
}

// usageRead 只取本域事实；不存在统一由逐对象验权口径拒绝。
func usageRead(ctx context.Context, reader UsageFactReader, scope Scope,
	query UsageQuery, invocationID string, offset int) ([]UsageFact, bool, error) {
	if invocationID != "" {
		fact, found, err := reader.Detail(ctx, scope, invocationID)
		if err != nil {
			return nil, false, Coded(err)
		}
		if !found {
			return nil, false, ErrUsageObjectInvisible
		}
		return []UsageFact{fact}, false, nil
	}
	items, more, err := reader.Read(ctx, scope, query, offset)
	if err != nil {
		return nil, false, Coded(err)
	}
	return items, more, nil
}

// usageVerify 先核对事实自洽与对象可见性，通过后才反序列化 Token／成本分项。
func usageVerify(ctx context.Context, visibility UsageVisibility, caller Caller,
	scope Scope, items []UsageFact) ([]UsageFact, error) {
	out := make([]UsageFact, 0, len(items))
	seen := make(map[string]bool, len(items))
	for _, fact := range items {
		if !ValidUsageFact(fact) {
			return nil, ErrUsageFactInconsistent
		}
		// 同一调用多账户分录只保留一行，逐对象验权与分项解码也只做一次。
		if seen[fact.InvocationID] {
			continue
		}
		seen[fact.InvocationID] = true
		ok, err := visibility.Visible(ctx, caller, scope, fact.InvocationID)
		if err != nil {
			return nil, specconst.Fail(specconst.CodePolicy, "授权权威不可用", err)
		}
		if !ok {
			return nil, ErrUsageObjectInvisible
		}
		decoded, err := DecodeUsageMeasurement(fact.MeasurementRaw)
		if err != nil {
			return nil, err
		}
		fact.TokenState, fact.CostState, fact.ResultStatus =
			decoded.TokenState, decoded.CostState, decoded.ResultStatus
		fact.Measurement = &decoded
		out = append(out, fact)
	}
	return out, nil
}

// MapUsageState 把 RECONCILING 只映射为 UNKNOWN，保留原占额不改判终态。
func MapUsageState(state string) (string, bool) {
	switch state {
	case domain.StateReserved:
		return UsageStateReserved, true
	case domain.StateReconciling:
		return UsageStateUnknown, true
	case domain.StateSettled:
		return UsageStateSettled, true
	case domain.StateReleased:
		return UsageStateReleased, true
	default:
		return "", false
	}
}

// ValidUsageFact 拒绝 RESERVED/UNKNOWN 带非空 settled 或缺失 occurred_at 的报文。
func ValidUsageFact(fact UsageFact) bool {
	state, ok := MapUsageState(fact.ReservationState)
	if !ok || !ValidInvocationID(fact.InvocationID) || fact.OccurredAtUTC == "" ||
		fact.Unit == "" {
		return false
	}
	if _, err := domain.FixedDecimal(fact.Reserved); err != nil {
		return false
	}
	if (state == UsageStateReserved || state == UsageStateUnknown) && fact.Settled != nil {
		return false
	}
	if state == UsageStateSettled && fact.Settled == nil {
		return false
	}
	return true
}

func usageFactsResult(items []UsageFact, more bool, revision string) (UsageFacts, error) {
	asOf := ""
	if len(items) != 0 {
		asOf = items[0].AsOfUTC
	}
	metrics, err := usageMetrics(items)
	if err != nil {
		return UsageFacts{}, err
	}
	return UsageFacts{Items: items, More: more, Revision: revision,
		AsOfUTC: asOf, Metrics: metrics}, nil
}

// usageMetrics 以 invocation_id 去重；可信终态出站证据才计入物理调用数。
func usageMetrics(items []UsageFact) (UsageMetricsFacts, error) {
	var out UsageMetricsFacts
	out.Costs = []UsageCostFacts{}
	seen := make(map[string]bool, len(items))
	reserved, settled := new(big.Rat), new(big.Rat)
	var tokens usageTokenSums
	costs := make(map[string]*usageCostSums)
	for _, fact := range items {
		if seen[fact.InvocationID] {
			continue
		}
		seen[fact.InvocationID] = true
		out.InvocationCount++
		if fact.TerminalEvidence {
			out.PhysicalCallCount++
		}
		state, _ := MapUsageState(fact.ReservationState)
		if state == UsageStateUnknown {
			out.UnknownCount++
		}
		if fact.TokenState == UsageTokenUnknown || fact.TokenState == UsageTokenPartial {
			out.TokenUnknownCount++
		}
		if fact.CostState == UsageCostUnknown || fact.CostState == UsageCostEstimated {
			out.CostUnknownCount++
		}
		if fact.Measurement != nil {
			usageAccumulateTokens(&tokens, fact.Measurement.Tokens)
			usageAccumulateCosts(costs, fact.Measurement.Costs)
		}
		if value, err := domain.FixedDecimal(fact.Reserved); err == nil {
			reserved.Add(reserved, value)
		}
		if fact.Settled != nil {
			if value, err := domain.FixedDecimal(*fact.Settled); err == nil {
				settled.Add(settled, value)
			}
		}
	}
	var err error
	if out.Tokens, err = usageTokenResult(&tokens); err != nil {
		return UsageMetricsFacts{}, err
	}
	if out.Costs, err = usageCostResult(costs); err != nil {
		return UsageMetricsFacts{}, err
	}
	out.ReservedTotal, out.SettledTotal = reserved.FloatString(usageScale),
		settled.FloatString(usageScale)
	return out, nil
}
