package transport

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 四项用量读取均为 meteringRead 受众；分页与不分页接口的参数集合互不相通。
const (
	usageSummaryOp  = "getUsageSummary"
	usageListOp     = "listUsage"
	usageDetailOp   = "getUsage"
	usageEmployeeOp = "listEmployeeUsage"
)

var usagePagedOps = map[string]bool{usageListOp: true, usageEmployeeOp: true}

// UsageResult 是窄端口返回的当前页投影或已登记六位错误码。
type UsageResult struct {
	Data   any
	Status int
	Code   int
}

// UsageService 是应用用例注入的窄端口；查询参数只用于边界校验与游标绑定。
type UsageService func(context.Context, application.Caller, string, url.Values) UsageResult

// UsageHandlers 逐操作注册端口；缺端口即显式依赖错误，不返回空列表或全零指标。
type UsageHandlers struct {
	Services map[string]UsageService
}

// Handler 只做受众复核、契约校验、验权上下文取值与统一信封映射。
func (h *UsageHandlers) Handler(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, ok := TrustedCaller(r)
		if !ok || caller.Audience != specconst.AudienceRead {
			WriteError(w, r, specconst.CodeForbidden)
			return
		}
		if code := validateUsageRequest(op, r); code != specconst.CodeSuccess {
			WriteError(w, r, code)
			return
		}
		service := h.Services[op]
		if service == nil {
			WriteError(w, r, specconst.CodeDependency)
			return
		}
		result := service(r.Context(), caller, r.PathValue("invocation_id"), r.URL.Query())
		h.writeServiceResult(w, r, op, result)
	}
}

// validateUsageRequest 拒绝正文、非法调用号、越界查询参数与缺失的具名委托。
func validateUsageRequest(op string, r *http.Request) int {
	if r.ContentLength > 0 || (r.Body != nil && !emptyBody(r)) {
		return specconst.CodeBadFormat
	}
	if code := usageDelegation(op, r); code != specconst.CodeSuccess {
		return code
	}
	if op == usageDetailOp && !application.ValidInvocationID(r.PathValue("invocation_id")) {
		return specconst.CodeBadValue
	}
	if !usagePagedOps[op] && (r.URL.Query().Has("limit") || r.URL.Query().Has("cursor")) {
		return specconst.CodeBadValue
	}
	if _, err := application.ParseUsageQuery(op, r.URL.Query()); err != nil {
		code, _ := application.Describe(err)
		return code
	}
	return specconst.CodeSuccess
}

// usageDelegation 只核验员工聚合要求的具名委托，不把身份头当授权结论。
func usageDelegation(op string, r *http.Request) int {
	if op != usageEmployeeOp {
		return specconst.CodeSuccess
	}
	values := r.Header.Values(specconst.HeaderTaskDelegation)
	if len(values) == 0 {
		return specconst.CodeMissingInput
	}
	if len(values) != 1 || values[0] == "" ||
		len(values[0]) > specconst.MaxDelegationHeader {
		return specconst.CodeBadValue
	}
	return specconst.CodeSuccess
}

// writeServiceResult 逐操作绑定响应 Schema；非法状态或畸形游标失败关闭。
func (h *UsageHandlers) writeServiceResult(
	w http.ResponseWriter, r *http.Request, op string, result UsageResult,
) {
	if result.Code != specconst.CodeSuccess {
		WriteError(w, r, result.Code)
		return
	}
	if result.Status != specconst.StatusOK || !usageDataValid(op, result.Data) {
		WriteError(w, r, specconst.CodeInternal)
		return
	}
	WriteData(w, r, result.Status, result.Data)
}

// usageDataValid 要求列表项非 nil 且下一页游标落在登记边界内。
func usageDataValid(op string, data any) bool {
	switch op {
	case usageSummaryOp:
		_, ok := data.(UsageSummary)
		return ok
	case usageListOp:
		list, ok := data.(UsageList)
		return ok && list.Items != nil && usageCursorValid(list.NextCursor)
	case usageDetailOp:
		detail, ok := data.(UsageDetail)
		return ok && usageDetailMeasurementValid(detail.Measurement)
	case usageEmployeeOp:
		list, ok := data.(EmployeeUsageList)
		return ok && list.Items != nil && usageCursorValid(list.NextCursor) &&
			usageEmployeeItemsValid(list.Items)
	default:
		return false
	}
}

var (
	usageDetailTokenStates = map[string]bool{"CONFIRMED": true, "PARTIAL": true,
		"UNKNOWN": true, "NOT_APPLICABLE": true}
	usageDetailCostStates = map[string]bool{"CONFIRMED": true, "ESTIMATED": true,
		"UNKNOWN": true, "NOT_APPLICABLE": true}
	usageDetailResultStates = map[string]bool{"SUCCESS": true, "FAILED": true,
		"CANCELED": true, "UNKNOWN": true}
)

// usageDetailMeasurementValid 只放行现行四值状态；未启用 M-07 不得输出 PARTIAL。
func usageDetailMeasurementValid(measurement *InvocationMeasurement) bool {
	if measurement == nil {
		return true
	}
	if measurement.Costs == nil || !usageDetailCostStates[measurement.CostState] ||
		!usageDetailTokenStates[measurement.TokenState] ||
		!usageDetailResultStates[measurement.ResultStatus] {
		return false
	}
	if measurement.CostState == "NOT_APPLICABLE" && len(measurement.Costs) != 0 {
		return false
	}
	return measurement.TokenState != "NOT_APPLICABLE" || usageNilTokens(measurement.Tokens)
}

// usageNilTokens 把全 null 分项视作无 Token 分项。
func usageNilTokens(tokens *UsageTokens) bool {
	return tokens == nil || (tokens.InputTokens == nil && tokens.OutputTokens == nil &&
		tokens.TotalTokens == nil && tokens.CachedInputTokens == nil &&
		tokens.ReasoningTokens == nil)
}

// usageEmployeeItemsValid 要求员工 ID 升序唯一且非空；costs 必须是数组不是 null。
func usageEmployeeItemsValid(items []EmployeeUsage) bool {
	previous := ""
	for index, item := range items {
		if item.EmployeeID == "" || item.Metrics.Costs == nil {
			return false
		}
		if index > 0 && item.EmployeeID <= previous {
			return false
		}
		previous = item.EmployeeID
	}
	return true
}

// usageCursorValid 检查验签摘要、首读水位与偏移形状；末页必须为 null。
func usageCursorValid(cursor *string) bool {
	if cursor == nil {
		return true
	}
	if len(*cursor) < 1 || len(*cursor) > specconst.MaxCursor {
		return false
	}
	parts := strings.Split(*cursor, "|")
	return len(parts) == 3 && application.ValidQuotaDigest(parts[0]) &&
		parts[1] != "" && parts[2] != ""
}
