package metering

import (
	"context"
	"net/http"
	"time"
)

// UsageDetailReader 提供已经对象验权的计量事实，HTTP 层只做稳定且最小化的投影。
type UsageDetailReader interface {
	ReadUsageDetail(context.Context, UsageDetailTarget, UsageDetailAuthority) (UsageFact, error)
}

// MountUsageReportDetail 只注册到独立报表 mux。它与恢复接口使用同一 URI，
// 但调用 ID、用途、响应类型不同，禁止注册到已经承接恢复接口的 mux。
func (s *Service) MountUsageReportDetail(mux *http.ServeMux, reader UsageDetailReader,
	authority UsageDetailAuthority) error {
	if !s.hasReportAuthentication() || mux == nil || reader == nil || authority == nil {
		return DependencyDown
	}
	fn := func(w http.ResponseWriter, r *http.Request, p Principal) error {
		if r.URL.RawQuery != "" || r.ContentLength != 0 || len(r.TransferEncoding) != 0 {
			return InvalidFormat
		}
		id := r.PathValue("invocation_id")
		if !usageInvocationID.MatchString(id) {
			return Invalid
		}
		target := UsageDetailTarget{Principal: p, InvocationID: id}
		fact, err := reader.ReadUsageDetail(r.Context(), target, authority)
		if err != nil {
			return err
		}
		out, err := projectUsageDetail(fact, id, p.Environment)
		if err != nil {
			return err
		}
		send(w, http.StatusOK, 0, "success", out)
		return nil
	}
	// 启用报表身份模式，仅接受带员工委托的可信服务请求。
	mux.HandleFunc("GET "+invocations+"{invocation_id}", s.authenticatedEndpoint(fn, true))
	return nil
}

// 不序列化内部事实结构，避免将回执、外部调用引用、执行上下文或额度账户意外暴露。
// 缺可信来源的渠道、模型和历史额度保留 null；不能从逻辑模型、上下文类型猜测。
type usageDetailResponse struct {
	InvocationID     string                 `json:"invocation_id"`
	Employee         *string                `json:"employee_id"`
	ExecutionSubject string                 `json:"execution_subject_ref"`
	Task             *string                `json:"task_id"`
	Project          *string                `json:"project_ref"`
	Resource         string                 `json:"resource_id"`
	Model            *string                `json:"model_ref"`
	Channel          *string                `json:"channel"`
	Environment      string                 `json:"environment_ref"`
	Unit             *string                `json:"unit"`
	Reserved         *string                `json:"reserved"`
	Settled          *string                `json:"settled"`
	State            string                 `json:"state"`
	OccurredAt       time.Time              `json:"occurred_at"`
	Measurement      usageDetailMeasurement `json:"measurement"`
}

type usageDetailMeasurement struct {
	ResourceVersion *string           `json:"resource_version_id"`
	Provider        *string           `json:"provider_ref"`
	PriceVersion    *string           `json:"price_version"`
	Organization    *string           `json:"org_ref"`
	Session         *string           `json:"session_id"`
	WorkflowRun     *string           `json:"workflow_run_id"`
	Node            *string           `json:"node_id"`
	Receipt         *string           `json:"receipt_ref"`
	Ledger          *string           `json:"ledger_ref"`
	LatencyMS       *int64            `json:"latency_ms"`
	ResultStatus    string            `json:"result_status"`
	TokenState      string            `json:"token_state"`
	Tokens          *TokenMeasurement `json:"tokens"`
	CostState       string            `json:"cost_state"`
	Costs           []CostAmount      `json:"costs"`
}

func projectUsageDetail(f UsageFact, id, environment string) (usageDetailResponse, error) {
	if f.InvocationID != id || f.OccurredAt.IsZero() || f.Resource == "" || f.ExecutionSubject == "" {
		return usageDetailResponse{}, Internal
	}
	state := f.State
	switch state {
	case "PENDING":
		state = "RESERVED"
	case "SETTLED", "RELEASED", "UNKNOWN":
	default:
		return usageDetailResponse{}, Internal
	}
	out := usageDetailResponse{InvocationID: id, Employee: detailRef(f.Employee),
		ExecutionSubject: f.ExecutionSubject, Task: detailRef(f.Task), Project: detailRef(f.Project),
		Resource: f.Resource, Environment: environment, Unit: detailRef(f.Unit),
		State: state, OccurredAt: f.OccurredAt.UTC(), Measurement: detailMeasurement(f)}
	if f.Quota != nil && f.Unit != "" {
		out.Reserved, out.Settled = f.Quota.Reserved, f.Quota.Settled
	}
	return out, nil
}

// 历史缺失状态保持 UNKNOWN；有可信分项时原样投影，额度单位不能推导币种或成本。
func detailMeasurement(f UsageFact) usageDetailMeasurement {
	m := usageDetailMeasurement{ResourceVersion: detailRef(f.ResourceVersion), Provider: detailRef(f.Provider),
		PriceVersion: detailRef(f.PriceVersion), ResultStatus: "UNKNOWN", TokenState: "UNKNOWN",
		CostState: "UNKNOWN", Costs: []CostAmount{}}
	if f.Measurement != nil {
		m.TokenState, m.Tokens = f.Measurement.TokenState, f.Measurement.Tokens
		m.ResultStatus, m.LatencyMS = f.Measurement.ResultStatus, f.Measurement.LatencyMS
	}
	return m
}

func detailRef(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
