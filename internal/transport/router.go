package transport

import (
	"net/http"
	"sort"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// Operation 是 18 项私有目录的静态登记项；allowed_callers 与受众值由启动配置签发，
// 静态登记本身是 default: DENY 的输入，不是已签发权限。
type Operation struct {
	ID       string
	Method   string
	Path     string
	Audience string
	Action   string
	Mode     string
}

// Operations 按正式协议与六份评审 OpenAPI 逐项登记，路径与 operationId 一一对应。
var Operations = []Operation{
	{"reserveAndAdmitBackgroundInvocation", http.MethodPost,
		specconst.PrefixInternalV1 + "/usage/invocations/{invocation_id}/reservation-admissions",
		specconst.AudienceRuntime, "meter:reserve-and-admit", specconst.ModeLiveTask},
	{"reserveInvocation", http.MethodPost,
		specconst.PrefixInternalV1 + "/usage/invocations/{invocation_id}/reservations",
		specconst.AudienceRuntime, "meter:reserve", specconst.ModeLiveTask},
	{"readReservation", http.MethodGet,
		specconst.PrefixInternalV1 + "/usage/invocations/{invocation_id}/reservation",
		specconst.AudienceBearer, "meter:read-reservation", specconst.ModeCurrentFact},
	{"admitInvocation", http.MethodPost,
		specconst.PrefixInternalV1 + "/usage/invocations/{invocation_id}/admissions",
		specconst.AudienceRuntime, "meter:admit", specconst.ModeLiveTask},
	{"reconcileInvocation", http.MethodPost,
		specconst.PrefixInternalV1 + "/usage/invocations/{invocation_id}/reconciliations",
		specconst.AudienceBearer, "meter:reconcile", specconst.ModeHistorical},
	{"settleInvocation", http.MethodPost,
		specconst.PrefixInternalV1 + "/usage/invocations/{invocation_id}/settlements",
		specconst.AudienceBearer, "meter:settle", specconst.ModeHistorical},
	{"releaseInvocation", http.MethodPost,
		specconst.PrefixInternalV1 + "/usage/invocations/{invocation_id}/releases",
		specconst.AudienceBearer, "meter:release", specconst.ModeHistorical},
	{"getQuotaBalance", http.MethodGet,
		specconst.PrefixInternalV1 + "/quota-accounts/{account_id}/balance",
		specconst.AudienceRead, "meter:read-balance", specconst.ModeCurrentFact},
	{"getUsageSummary", http.MethodGet, specconst.PrefixInternalV1 + "/usage/summary",
		specconst.AudienceRead, "meter:usage-summary", specconst.ModeCurrentFact},
	{"listUsage", http.MethodGet, specconst.PrefixInternalV1 + "/usage/invocations",
		specconst.AudienceRead, "meter:usage-list", specconst.ModeCurrentFact},
	{"getUsage", http.MethodGet, specconst.PrefixInternalV1 + "/usage/invocations/{invocation_id}",
		specconst.AudienceRead, "meter:usage-detail", specconst.ModeCurrentFact},
	{"listQuotaAccounts", http.MethodGet, specconst.PrefixInternalV1 + "/quota-accounts",
		specconst.AudienceQuota, "meter:quota-list", specconst.ModeCurrentFact},
	{"requestQuotaChange", http.MethodPost, specconst.PrefixInternalV1 + "/quota-change-requests",
		specconst.AudienceQuota, "meter:quota-request", specconst.ModeCurrentFact},
	{"fulfillQuotaChange", http.MethodPost,
		specconst.PrefixInternalV1 + "/quota-change-requests/{approval_id}/fulfillments",
		specconst.AudienceQuota, "meter:quota-fulfill", specconst.ModeCurrentFact},
	{"readQuotaChangeReceipt", http.MethodGet,
		specconst.PrefixInternalV1 + "/quota-change-requests/{approval_id}",
		specconst.AudienceQuota, "meter:quota-receipt", specconst.ModeCurrentFact},
	{"listEmployeeUsage", http.MethodGet, specconst.PrefixInternalV1 + "/usage/employees",
		specconst.AudienceRead, "meter:employee-usage", specconst.ModeCurrentFact},
	{"checkTaskBudget", http.MethodPost, specconst.PrefixInternalV1 + "/task-budget-checks",
		specconst.AudienceTask, "meter:budget-check", specconst.ModeCurrentFact},
	{"getCurrentTaskTariff", http.MethodGet, specconst.PrefixInternalV1 + "/task-tariffs/current",
		specconst.AudienceTask, "meter:tariff-current", specconst.ModeCurrentFact},
}

var errRouter = specconst.Fail(specconst.CodeMisconfigured, "路由装配不完整", nil)

// Router 是单一 /internal/v1 监听的唯一分发器，不为模块另开监听或公开 /api/v2 路由。
type Router struct {
	mux      *http.ServeMux
	handlers map[string]http.HandlerFunc
}

// Guard 是组合根注入的逐操作验权包装器；nil 表示尚未装配，由调用方保证启动前注入。
type Guard func(Operation, http.HandlerFunc) http.HandlerFunc

// NewRouter 要求 18 项操作各有处理器；同 method+path 或同 operationId 重复即拒绝装配。
func NewRouter(handlers map[string]http.HandlerFunc, guard Guard) (*Router, error) {
	if guard == nil {
		return nil, errRouter
	}
	if len(handlers) != len(Operations) {
		return nil, errRouter
	}
	seenID := make(map[string]bool, len(Operations))
	allow := make(map[string][]string)
	rt := &Router{mux: http.NewServeMux(), handlers: handlers}
	for _, op := range Operations {
		if seenID[op.ID] || handlers[op.ID] == nil ||
			!strings.HasPrefix(op.Path, specconst.PrefixInternalV1) {
			return nil, errRouter
		}
		seenID[op.ID] = true
		allow[op.Path] = append(allow[op.Path], op.Method)
		id := op.ID
		entry := op
		rt.mux.HandleFunc(op.Method+" "+op.Path, func(w http.ResponseWriter, r *http.Request) {
			Begin(w, r)
			guard(entry, rt.handlers[id])(w, r)
		})
	}
	for path, methods := range allow {
		sort.Strings(methods)
		joined := strings.Join(methods, ", ")
		rt.mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			Begin(w, r)
			WriteMethodNotAllowed(w, r, joined)
		})
	}
	rt.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		Begin(w, r)
		WriteError(w, r, specconst.CodeNotFound)
	})
	return rt, nil
}

func (rt *Router) ServeHTTP(w http.ResponseWriter, r *http.Request) { rt.mux.ServeHTTP(w, r) }

// Lookup 按 operationId 返回静态授权元数据；调用方不得用请求头覆盖这些值。
func Lookup(id string) (Operation, bool) {
	for _, op := range Operations {
		if op.ID == id {
			return op, true
		}
	}
	return Operation{}, false
}
