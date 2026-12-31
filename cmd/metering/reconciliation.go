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

// 依赖故障按持久下次查证时点退避，不由请求体自报查证时间。
const reconcileBackoff = 30 * time.Second

// reconciliationService 装配只读恢复扫描；网关证据入口未装配时按 503003 失败关闭。
func reconciliationService(store application.MeterStore,
	scanner application.RecoveryScanner) transport.AdmissionService {
	return func(ctx context.Context, caller application.Caller, invocation string,
		body []byte, headers http.Header) transport.AdmissionResult {
		scope, key, digest, ok := finalizationContext(caller, invocation, body, headers)
		if !ok {
			return admissionFailure(specconst.CodeBadValue)
		}
		var req transport.ReconciliationInput
		if err := json.Unmarshal(body, &req); err != nil || req.Reason == "" {
			return admissionFailure(specconst.CodeBadFormat)
		}
		now := time.Now().UTC()
		facts := application.ReconciliationFacts{Invocation: invocation, Digest: digest,
			NowUTC:       now.Format(time.RFC3339Nano),
			NextCheckUTC: now.Add(reconcileBackoff).Format(time.RFC3339Nano)}
		out, err := application.ReconcileInvocation(ctx, store, scope, key, facts,
			nil, scanner)
		if err != nil {
			return admissionFailure(admissionErrorCode(err))
		}
		var data any
		if err = json.Unmarshal(out.Body, &data); err != nil {
			return admissionFailure(specconst.CodeInternal)
		}
		return transport.AdmissionResult{Data: data, Status: out.StatusCode}
	}
}
