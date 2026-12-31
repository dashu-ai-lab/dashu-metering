// Package transport 只负责 HTTP 语义与路由分发，不直接操作数据库或账本。
package transport

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// Envelope 是正式协议规定的三字段响应信封；失败时 data 必须为 null。
type Envelope struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data"`
}

// Trace 是可信入口重建或接续的诊断上下文，不参与身份、授权或额度判定。
type Trace struct {
	RequestID string
	TraceID   string
	SpanID    string
}

const retryAfterSeconds = "1"

var (
	requestIDPattern   = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)
	traceparentPattern = regexp.MustCompile(`^00-([0-9a-f]{32})-([0-9a-f]{16})-([0-9a-f]{2})$`)
	hexLower           = regexp.MustCompile(`^[0-9a-f]+$`)
)

func randomHex(bytes int) (string, error) {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// Begin 在可信入口分配请求号并接续或重建 W3C 追踪上下文，同时写公共响应头。
// 上游 tracestate 只在 traceparent 有效且未采样标记不冲突时保留，绝不用于授权。
func Begin(w http.ResponseWriter, r *http.Request) Trace {
	values := r.Header.Values(specconst.HeaderRequestID)
	id := ""
	if len(values) == 1 && requestIDPattern.MatchString(values[0]) {
		id = values[0]
	}
	if id == "" {
		id, _ = randomHex(16)
	}
	trace := Trace{RequestID: id}
	m := traceparentPattern.FindStringSubmatch(r.Header.Get(specconst.HeaderTraceparent))
	if m != nil && m[1] != strings.Repeat("0", 32) && m[2] != strings.Repeat("0", 16) {
		trace.TraceID, trace.SpanID = m[1], m[2]
		w.Header().Set(specconst.HeaderTraceparent, "00-"+m[1]+"-"+newSpanID()+"-"+m[3])
		state := r.Header.Get(specconst.HeaderTracestate)
		if len(state) <= specconst.MaxTracestateBytes && !strings.ContainsAny(state, "\r\n") {
			w.Header().Set(specconst.HeaderTracestate, state)
		}
	} else {
		trace.TraceID, _ = randomHex(16)
		trace.SpanID = newSpanID()
		w.Header().Set(specconst.HeaderTraceparent, "00-"+trace.TraceID+"-"+trace.SpanID+"-01")
	}
	w.Header().Set(specconst.HeaderRequestID, id)
	w.Header().Set(specconst.HeaderCacheControl, specconst.CacheNoStore)
	return trace
}

func newSpanID() string {
	id, err := randomHex(8)
	if err != nil {
		return specconst.ZeroSpanID
	}
	return id
}

// WriteData 输出成功信封；HEAD、204 与 304 不写正文。
func WriteData(w http.ResponseWriter, r *http.Request, status int, data any) {
	if noBody(r.Method, status) {
		w.WriteHeader(status)
		return
	}
	body, err := json.Marshal(Envelope{Code: specconst.CodeSuccess,
		Message: specconst.SuccessMessage, Data: data})
	if err != nil {
		WriteError(w, r, specconst.CodeInternal)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteError 按六位码与 HTTP 状态同步等式输出失败信封；未登记编号落到 500001。
func WriteError(w http.ResponseWriter, r *http.Request, code int) {
	status := specconst.StatusOf(code)
	if code != specconst.CodeInternal && (code < specconst.MinErrorCode || status*specconst.CodeScale > code ||
		status*specconst.CodeScale+specconst.MaxErrorInStatus < code) {
		code, status = specconst.CodeInternal, specconst.StatusInternal
	}
	if status == specconst.StatusUnauthorized {
		w.Header().Set(specconst.HeaderAuthenticate, "Bearer")
	}
	if status == specconst.StatusTooMany || status == specconst.StatusUnavailable {
		w.Header().Set(specconst.HeaderRetryAfter, retryAfterSeconds)
	}
	if noBody(r.Method, status) {
		w.WriteHeader(status)
		return
	}
	body, err := json.Marshal(Envelope{Code: code, Message: errorText(code), Data: nil})
	if err != nil {
		w.WriteHeader(status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteMethodNotAllowed 输出无正文 405，并带 Allow 与公共响应头。
func WriteMethodNotAllowed(w http.ResponseWriter, r *http.Request, allow string) {
	w.Header().Set(specconst.HeaderAllow, allow)
	w.WriteHeader(http.StatusMethodNotAllowed)
}

func noBody(method string, status int) bool {
	return method == http.MethodHead || status == http.StatusNoContent || status == http.StatusNotModified
}

// errorText 只给安全文案，不透传上游错误原文、凭据或栈信息。
func errorText(code int) string {
	switch code {
	case specconst.CodeUnauthorized, specconst.CodeExpired:
		return "credentials required"
	case specconst.CodeForbidden:
		return "action not allowed"
	case specconst.CodeNotFound, specconst.CodeTypeMismatch:
		return "object not found"
	case specconst.CodeConflict, specconst.CodeReplayClash, specconst.CodePrecondition:
		return "state conflict"
	case specconst.CodeProjectQuota, specconst.CodeSubjectQuota,
		specconst.CodeRateLimited, specconst.CodeBackpressure:
		return "quota exhausted"
	default:
		return "request cannot be completed"
	}
}

// ValidDigest 校验 sha256: 加 64 位小写十六进制的摘要格式。
func ValidDigest(digest string) bool {
	if !strings.HasPrefix(digest, "sha256:") {
		return false
	}
	body := strings.TrimPrefix(digest, "sha256:")
	return len(body) == specconst.DigestHexLength && hexLower.MatchString(body)
}
