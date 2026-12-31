package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

// 合并准入的具名边界；单位与币种由正式协议的计价口径固定，不从请求头自报。
const (
	admissionUnit        = "TOKEN"
	admissionCurrency    = "CNY"
	admissionDigestField = "request_digest"
	maxBoundTokens       = 9007199254740991
	admissionCheckDelay  = 10 * time.Second
)

// priceSnapshot 只登记本次准入的不可变计价引用与定点上界，不读取当前费率库。
// 分项费率与舍入由后续能力组沿原快照结算，费率换代不触发计量库写事务。
type priceSnapshot struct {
	PriceVersion     string `json:"price_version"`
	Unit             string `json:"unit"`
	CurrencyCode     string `json:"currency_code"`
	BoundUnits       string `json:"bound_units"`
	ModelRef         string `json:"model_ref"`
	RuntimeConfigRef string `json:"runtime_config_ref"`
	ProfileDigest    string `json:"profile_digest"`
}

func admissionService(store application.MeterStore) transport.AdmissionService {
	return func(ctx context.Context, caller application.Caller, invocation string,
		body []byte, headers http.Header) transport.AdmissionResult {
		return mergeAdmission(ctx, store, caller, invocation, body, headers)
	}
}

// mergeAdmission 把已校验报文映射为不可变事实，由应用用例在 meter 本地事务内裁决。
func mergeAdmission(ctx context.Context, store application.MeterStore, caller application.Caller,
	invocation string, body []byte, headers http.Header) transport.AdmissionResult {
	var req transport.AdmissionRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return admissionFailure(specconst.CodeBadValue)
	}
	canonical, err := canonicalAdmissionBody(body)
	if err != nil {
		return admissionFailure(specconst.CodeBadFormat)
	}
	digest := application.CanonicalDigest(caller.Action, invocation, canonical)
	if req.RequestDigest != digest {
		return admissionFailure(specconst.CodeConflict)
	}
	bound, err := boundUnits(req)
	if err != nil || caller.Subject == "" {
		return admissionFailure(specconst.CodeBadValue)
	}
	snapshot, err := json.Marshal(priceSnapshot{PriceVersion: req.PriceVersion,
		Unit: admissionUnit, CurrencyCode: admissionCurrency, BoundUnits: bound,
		ModelRef: req.ModelRef.ID, RuntimeConfigRef: req.RuntimeConfigRef.ID,
		ProfileDigest: req.ProfileDigest})
	if err != nil {
		return admissionFailure(specconst.CodeInternal)
	}
	now := time.Now().UTC()
	scope := application.Scope{Tenant: caller.Tenant, Environment: caller.Environment}
	key := application.CommandKey{Scope: scope, Service: caller.Service,
		Action: caller.Action, Original: headers.Get(specconst.HeaderIdempotency)}
	facts := application.AdmissionFacts{
		Invocation: invocation, Dispatch: req.DispatchID, Digest: digest,
		ScopeKey: req.Binding.TaskID, PriceVersion: req.PriceVersion,
		PriceSnapshot: string(snapshot), BoundUnits: bound,
		GrantExpiresAtUTC: req.AcceptBefore,
		NextCheckAtUTC:    now.Add(admissionCheckDelay).Format(time.RFC3339Nano),
		OccurredAtUTC:     now.Format(time.RFC3339Nano),
		IdentityRef:       caller.Subject, ExecutionBindingRef: req.DispatchID,
		RootTaskRef: req.Binding.TaskID, ApplicablePolicyRef: req.RuntimeConfigRef.ID,
		ModelRef: req.ModelRef.ID, ResourceVersionRef: req.ModelRef.VersionID,
	}
	outcome, err := application.MergeAdmission(ctx, store, scope, key, facts)
	if err != nil {
		return admissionFailure(admissionErrorCode(err))
	}
	return admissionSuccess(outcome)
}

func admissionSuccess(outcome application.AdmissionOutcome) transport.AdmissionResult {
	var data any
	if err := json.Unmarshal(outcome.Body, &data); err != nil {
		return admissionFailure(specconst.CodeInternal)
	}
	headers := http.Header{}
	if outcome.Grant != "" {
		headers.Set(specconst.HeaderSendGrant, outcome.Grant)
	}
	return transport.AdmissionResult{Data: data, Status: outcome.StatusCode, Headers: headers}
}

func admissionFailure(code int) transport.AdmissionResult {
	return transport.AdmissionResult{Code: code}
}

// canonicalAdmissionBody 按键序规范化正文并排除摘要字段自身；凭据与诊断头不入摘要。
func canonicalAdmissionBody(body []byte) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return nil, err
	}
	delete(fields, admissionDigestField)
	return json.Marshal(fields)
}

func boundUnits(req transport.AdmissionRequest) (string, error) {
	if req.InputTokens > maxBoundTokens-req.MaxOutputTokens {
		return "", specconst.Fail(specconst.CodeBadValue, "令牌上界溢出", nil)
	}
	return strconv.FormatInt(req.InputTokens+req.MaxOutputTokens, 10), nil
}

// admissionErrorCode 直接取层间错误自带的已登记码，不在适配层重建映射表。
func admissionErrorCode(err error) int {
	code, _ := application.Describe(err)
	return code
}
