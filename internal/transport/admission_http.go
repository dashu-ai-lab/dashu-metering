package transport

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 准入契约的具名边界；数值来自合并准入与恢复评审稿，不新编编号或字段。
const (
	mergedAdmissionOp   = "reserveAndAdmitBackgroundInvocation"
	readReservationOp   = "readReservation"
	releaseOp           = "releaseInvocation"
	sendGrantGranted    = "granted"
	sendGrantReplay     = "not-granted"
	admissionCreated    = 201
	admissionAccepted   = 202
	maxReconcileReason  = 512
	maxAdmissionInteger = 9007199254740991
)

var (
	admissionID            = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	admissionDigest        = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	admissionUnits         = regexp.MustCompile(`^(0|[1-9][0-9]*)(\.[0-9]+)?$`)
	admissionKeySafe       = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	admissionKeyPrintable  = regexp.MustCompile(`^[!-~]{16,128}$`)
	admissionLegacyMarkers = []string{`"spent"`, `"period_start"`, `"Reserve"`, `"Settlement"`}
	reserveInputFields     = map[string]bool{
		"resource_id": true, "version_id": true, "resource_digest": true,
		"binding_id": true, "binding_generation": true, "tool_key": true,
		"effective_runtime_config_ref": true, "task_id": true, "attempt_id": true,
		"claim_id": true, "epoch": true, "project_ref": true, "model_ref": true,
		"bound": true, "channel": true, "non_task_context": true,
	}
)

// AdmissionResult 是窄端口返回的稳定回执或已登记六位错误码。
type AdmissionResult struct {
	Data    any
	Status  int
	Code    int
	Headers http.Header
}

// AdmissionService 是应用用例注入的窄端口；请求头只用于取幂等键，不参与授权。
type AdmissionService func(context.Context, application.Caller, string, []byte, http.Header) AdmissionResult

// AdmissionHandlers 逐操作注册端口；缺端口即显式依赖错误，不返回占位成功。
type AdmissionHandlers struct {
	Services map[string]AdmissionService
}

// Handler 只做契约校验、验权上下文取值与统一信封映射。
func (h *AdmissionHandlers) Handler(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, ok := TrustedCaller(r)
		if !ok {
			WriteError(w, r, specconst.CodeForbidden)
			return
		}
		if code := validateAdmissionRequest(op, r); code != specconst.CodeSuccess {
			WriteError(w, r, code)
			return
		}
		body, code := admissionBody(op, r)
		if code != specconst.CodeSuccess {
			WriteError(w, r, code)
			return
		}
		if code = validateAdmissionBody(op, body); code != specconst.CodeSuccess {
			WriteError(w, r, code)
			return
		}
		service := h.Services[op]
		if service == nil {
			WriteError(w, r, specconst.CodeDependency)
			return
		}
		result := service(r.Context(), caller, r.PathValue("invocation_id"), body, r.Header)
		h.writeServiceResult(w, r, op, result)
	}
}

// writeServiceResult 只允许已登记成功状态与合法发送许可头，余者失败关闭。
func (h *AdmissionHandlers) writeServiceResult(
	w http.ResponseWriter, r *http.Request, op string, result AdmissionResult,
) {
	if result.Code != specconst.CodeSuccess {
		WriteError(w, r, result.Code)
		return
	}
	if result.Status != specconst.StatusOK && result.Status != admissionCreated &&
		result.Status != admissionAccepted {
		WriteError(w, r, specconst.CodeInternal)
		return
	}
	grant := result.Headers.Get(specconst.HeaderSendGrant)
	if grant != "" && (op != mergedAdmissionOp ||
		(grant != sendGrantGranted && grant != sendGrantReplay)) {
		WriteError(w, r, specconst.CodeInternal)
		return
	}
	if grant != "" {
		w.Header().Set(specconst.HeaderSendGrant, grant)
	}
	WriteData(w, r, result.Status, result.Data)
}

// validateAdmissionRequest 校验路径标识、必填幂等键与合并准入委托头。
func validateAdmissionRequest(op string, r *http.Request) int {
	id := r.PathValue("invocation_id")
	if !admissionID.MatchString(id) || id == "." || id == ".." {
		return specconst.CodeBadValue
	}
	if op == readReservationOp {
		if r.ContentLength > 0 || (r.Body != nil && !emptyBody(r)) {
			return specconst.CodeBadFormat
		}
		return specconst.CodeSuccess
	}
	values := r.Header.Values(specconst.HeaderIdempotency)
	if len(values) == 0 {
		return specconst.CodeMissingInput
	}
	if len(values) != 1 {
		return specconst.CodeBadFormat
	}
	if op == mergedAdmissionOp {
		if !admissionKeySafe.MatchString(values[0]) {
			return specconst.CodeBadValue
		}
		delegation := r.Header.Values(specconst.HeaderTaskDelegation)
		if len(delegation) != 1 || delegation[0] == "" {
			return specconst.CodeMissingInput
		}
	} else if !admissionKeyPrintable.MatchString(values[0]) {
		return specconst.CodeBadValue
	}
	return specconst.CodeSuccess
}

// admissionBody 限长 8192 字节；未准入本域围栏释放允许空正文。
func admissionBody(op string, r *http.Request) ([]byte, int) {
	if op == readReservationOp {
		return nil, specconst.CodeSuccess
	}
	if r.Body == nil {
		return releaseEmptyBody(op)
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, specconst.MaxAdmissionBody+1))
	if err != nil || len(body) > specconst.MaxAdmissionBody {
		return nil, specconst.CodeBadFormat
	}
	if len(body) == 0 {
		return releaseEmptyBody(op)
	}
	return body, specconst.CodeSuccess
}

func releaseEmptyBody(op string) ([]byte, int) {
	if op == releaseOp {
		return []byte("{}"), specconst.CodeSuccess
	}
	return nil, specconst.CodeMissingInput
}

// validateAdmissionBody 严格解码并拒绝未知字段、拼接 JSON 与旧 Governance 报文。
func validateAdmissionBody(op string, body []byte) int {
	if op == readReservationOp {
		return specconst.CodeSuccess
	}
	for _, marker := range admissionLegacyMarkers {
		if bytes.Contains(body, []byte(marker)) {
			return specconst.CodeBadFormat
		}
	}
	fields, ok := admissionFields(body)
	if !ok {
		return specconst.CodeBadValue
	}
	return validateAdmissionFields(op, fields)
}

// admissionFields 同时保证未知字段被拒、必需字段可逐项核对。
func admissionFields(body []byte) (map[string]json.RawMessage, bool) {
	var target any
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	switch {
	case len(body) > 0 && body[0] == '{':
		target = &map[string]json.RawMessage{}
	default:
		return nil, false
	}
	if err := dec.Decode(target); err != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		return nil, false
	}
	return *(target.(*map[string]json.RawMessage)), true
}
