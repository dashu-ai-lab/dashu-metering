package main

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

// 结算与释放由获权服务身份提交；请求头只用于取原幂等键，不参与授权。
func settlementService(store application.MeterStore) transport.AdmissionService {
	return func(ctx context.Context, caller application.Caller, invocation string,
		body []byte, headers http.Header) transport.AdmissionResult {
		return runFinalization(ctx, store, caller, invocation, body, headers, true)
	}
}

func releaseService(store application.MeterStore) transport.AdmissionService {
	return func(ctx context.Context, caller application.Caller, invocation string,
		body []byte, headers http.Header) transport.AdmissionResult {
		return runFinalization(ctx, store, caller, invocation, body, headers, false)
	}
}

// runFinalization 把已校验报文映射为不可变事实，由应用用例在 meter 本地事务内裁决。
func runFinalization(ctx context.Context, store application.MeterStore,
	caller application.Caller, invocation string, body []byte,
	headers http.Header, settle bool) transport.AdmissionResult {
	scope, key, digest, ok := finalizationContext(caller, invocation, body, headers)
	if !ok {
		return admissionFailure(specconst.CodeBadValue)
	}
	if settle {
		var req transport.SettlementInput
		if err := json.Unmarshal(body, &req); err != nil {
			return admissionFailure(specconst.CodeBadFormat)
		}
		facts := application.SettlementFacts{Invocation: invocation, Digest: digest,
			Evidence: req.ReceiptRef, ActualUnits: req.ActualUnits, Unit: req.Unit,
			PriceVersion: req.PriceVersion, OccurredAtUTC: req.OccurredAt}
		out, err := application.SettleInvocation(ctx, store, scope, key, facts)
		return finalizationResult(out, err)
	}
	var req transport.ReleaseInput
	if err := json.Unmarshal(body, &req); err != nil {
		return admissionFailure(specconst.CodeBadFormat)
	}
	facts := application.ReleaseFacts{Invocation: invocation, Digest: digest,
		Evidence:      req.EvidenceRef,
		OccurredAtUTC: time.Now().UTC().Format(time.RFC3339Nano)}
	out, err := application.ReleaseInvocation(ctx, store, scope, key, facts)
	return finalizationResult(out, err)
}

// finalizationContext 固定键域与规范化摘要；凭据与诊断头一律排除。
func finalizationContext(caller application.Caller, invocation string, body []byte,
	headers http.Header) (application.Scope, application.CommandKey, string, bool) {
	canonical, err := canonicalAdmissionBody(body)
	if err != nil || caller.Service == "" || caller.Action == "" ||
		caller.Tenant == "" || caller.Environment == "" || invocation == "" {
		return application.Scope{}, application.CommandKey{}, "", false
	}
	scope := application.Scope{Tenant: caller.Tenant, Environment: caller.Environment}
	key := application.CommandKey{Scope: scope, Service: caller.Service,
		Action: caller.Action, Original: headers.Get(specconst.HeaderIdempotency)}
	return scope, key, application.CanonicalDigest(caller.Action, invocation, canonical), true
}

// finalizationResult 只放行稳定回执；冲突升级与层间带码错误统一映射到三字段信封。
func finalizationResult(out application.FinalizationOutcome,
	err error) transport.AdmissionResult {
	if err != nil {
		return admissionFailure(admissionErrorCode(err))
	}
	if out.Conflict {
		return admissionFailure(specconst.CodeConflict)
	}
	var data any
	if err = json.Unmarshal(out.Body, &data); err != nil {
		return admissionFailure(specconst.CodeInternal)
	}
	return transport.AdmissionResult{Data: data, Status: out.StatusCode}
}
