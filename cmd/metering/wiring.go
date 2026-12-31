package main

import (
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

// errUnassembled 表示仍有能力组未落地：宿主拒绝以半装配或 Mock 处理器启动。
var errUnassembled = specconst.Fail(specconst.CodeMisconfigured, "宿主处理器未完整装配", nil)

// dependencies 只传组合根已构造好的窄端口；transport 不接收数据库连接或驱动。
type dependencies struct {
	cfg       Config
	budget    application.BudgetProjection
	tariff    application.TariffProjection
	admission *transport.AdmissionHandlers
	quota     *transport.QuotaHandlers
	usage     *transport.UsageHandlers
}

// assemble 逐项核对 18 项 operationId 是否都有真实处理器。
// 未装配时精确列出缺项，不返回占位成功响应、不注册候选路径。
func assemble(deps dependencies) (map[string]http.HandlerFunc, error) {
	handlers := make(map[string]http.HandlerFunc)
	registerRuntime(handlers, deps)
	registerQuota(handlers, deps)
	registerReporting(handlers, deps)
	registerPreflight(handlers, deps)
	missing := make([]string, 0)
	for _, op := range transport.Operations {
		if handlers[op.ID] == nil {
			missing = append(missing, op.ID)
		}
	}
	if len(missing) != 0 {
		sort.Strings(missing)
		return nil, fmt.Errorf("%w: %s", errUnassembled, strings.Join(missing, ","))
	}
	return handlers, nil
}

// 任务预检与当前费率读取由 taskPeer 受众分发；缺任一端口即不注册，保持 fail-closed。
func registerPreflight(handlers map[string]http.HandlerFunc, deps dependencies) {
	if deps.budget == nil || deps.tariff == nil {
		return
	}
	preflight := &transport.PreflightHandlers{Budget: deps.budget, Tariff: deps.tariff}
	handlers["checkTaskBudget"] = preflight.CheckTaskBudget
	handlers["getCurrentTaskTariff"] = preflight.CurrentTariff
}

// 候选探测路径只用于隔离环境验证开关与失败关闭，不代表待会签线规或签发值。
const (
	candidateQuotaProbe     = specconst.PrefixInternalV1 + "/candidates/quota-recovery-probe"
	candidateReportingProbe = specconst.PrefixInternalV1 + "/candidates/enhanced-reporting-probe"
	candidateFinalizeProbe  = specconst.PrefixInternalV1 + "/candidates/admission-finalization-probe"
	candidateHandoffProbe   = specconst.PrefixInternalV1 + "/candidates/handoff-probe"
)

// candidateBranches 把四个开关接到隔离探测路径；16 项矩阵仍为 default: DENY 登记。
func candidateBranches(cfg Config) []transport.CandidateBranch {
	return []transport.CandidateBranch{
		{Name: "quota-recovery", Enabled: cfg.Candidates.QuotaRecovery,
			Paths: []string{candidateQuotaProbe}},
		{Name: "enhanced-reporting", Enabled: cfg.Candidates.EnhancedReporting,
			Paths: []string{candidateReportingProbe}},
		{Name: "admission-finalization", Enabled: cfg.Candidates.AdmissionFinalization,
			Paths: []string{candidateFinalizeProbe}},
		{Name: "handoff", Enabled: cfg.Candidates.Handoff,
			Paths: []string{candidateHandoffProbe}},
		{Name: "authorization-matrix", Enabled: false},
	}
}

// 7 项调用生命周期路由共用同一契约校验与信封映射；业务端口由账务闭环能力组注入。
var runtimeOperations = []string{
	"reserveAndAdmitBackgroundInvocation", "reserveInvocation", "readReservation",
	"admitInvocation", "reconcileInvocation", "settleInvocation", "releaseInvocation",
}

func registerRuntime(handlers map[string]http.HandlerFunc, deps dependencies) {
	if deps.admission == nil {
		return
	}
	for _, op := range runtimeOperations {
		handlers[op] = deps.admission.Handler(op)
	}
}

// 5 项额度路由共用同一契约校验与信封映射；余额只读端口由计量库适配，其余业务端口逐项注入。
var quotaOperations = []string{
	"listQuotaAccounts", "getQuotaBalance", "requestQuotaChange",
	"fulfillQuotaChange", "readQuotaChangeReceipt",
}

func registerQuota(handlers map[string]http.HandlerFunc, deps dependencies) {
	if deps.quota == nil {
		return
	}
	for _, op := range quotaOperations {
		handlers[op] = deps.quota.Handler(op)
	}
}

// 4 项用量读取共用同一契约校验与信封映射；投影与逐对象授权由后续能力组注入。
var usageOperations = []string{
	"getUsageSummary", "listUsage", "getUsage", "listEmployeeUsage",
}

func registerReporting(handlers map[string]http.HandlerFunc, deps dependencies) {
	if deps.usage == nil {
		return
	}
	for _, op := range usageOperations {
		handlers[op] = deps.usage.Handler(op)
	}
}
