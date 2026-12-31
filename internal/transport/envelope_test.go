package transport

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

func TestBeginRequestIDAndTrace(t *testing.T) {
	for _, tc := range []struct {
		name, requestID, traceparent string
		wantEcho, wantIDRebuild      bool
	}{
		{"valid context", "req-01", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01", true, false},
		{"missing request id", "", "", false, true},
		{"duplicate header", "dup", "", false, true},
		{"invalid request id", "bad id\n", "", false, true},
		{"zero trace id", "req-02", "00-00000000000000000000000000000000-0000000000000000-01", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/internal/v1/usage/summary", nil)
			if tc.requestID != "" {
				r.Header.Add(specconst.HeaderRequestID, tc.requestID)
			}
			if tc.name == "duplicate header" {
				r.Header.Add(specconst.HeaderRequestID, tc.requestID)
			}
			if tc.traceparent != "" {
				r.Header.Set(specconst.HeaderTraceparent, tc.traceparent)
			}
			w := httptest.NewRecorder()
			trace := Begin(w, r)
			got := w.Header().Get(specconst.HeaderRequestID)
			if got == "" || (tc.wantEcho && got != tc.requestID) || (tc.wantIDRebuild && got == tc.requestID) {
				t.Fatalf("request id echo/rebuild: %q", got)
			}
			if trace.RequestID != got || trace.TraceID == "" || trace.SpanID == "" {
				t.Fatalf("incomplete trace context: %+v", trace)
			}
			if w.Header().Get(specconst.HeaderCacheControl) != specconst.CacheNoStore {
				t.Fatal("missing no-store header")
			}
			parent := w.Header().Get(specconst.HeaderTraceparent)
			if !strings.HasPrefix(parent, "00-") {
				t.Fatal("missing or invalid traceparent")
			}
			if tc.name == "zero trace id" && parent == tc.traceparent {
				t.Fatal("all-zero trace context must be rebuilt")
			}
			if tc.name == "valid context" && parent == tc.traceparent {
				t.Fatal("span must be recreated for the current hop")
			}
		})
	}
}

func TestWriteErrorStatusEquality(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{"bad format", specconst.CodeBadFormat}, {"unauthorized", specconst.CodeUnauthorized},
		{"forbidden", specconst.CodeForbidden}, {"not found", specconst.CodeNotFound},
		{"conflict", specconst.CodeConflict}, {"replay clash", specconst.CodeReplayClash},
		{"precondition", specconst.CodePrecondition}, {"project quota", specconst.CodeProjectQuota},
		{"subject quota", specconst.CodeSubjectQuota}, {"rate limited", specconst.CodeRateLimited},
		{"internal", specconst.CodeInternal}, {"bad upstream", specconst.CodeBadUpstream},
		{"database", specconst.CodeDatabase}, {"policy", specconst.CodePolicy},
		{"dependency", specconst.CodeDependency}, {"pool exhausted", specconst.CodePoolExhausted},
		{"upstream timeout", specconst.CodeUpstreamTime}, {"unregistered", 700123},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/internal/v1/usage/invocations/x/settlements", nil)
			w := httptest.NewRecorder()
			Begin(w, r)
			WriteError(w, r, tc.code)
			var body Envelope
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode envelope: %v", err)
			}
			want := specconst.StatusOf(body.Code)
			if w.Code != want || body.Code/specconst.CodeScale != w.Code {
				t.Fatalf("code/status mismatch: code=%d status=%d", body.Code, w.Code)
			}
			if body.Data != nil || body.Message == "" {
				t.Fatalf("unsafe error envelope: %+v", body)
			}
			if w.Code == specconst.StatusUnauthorized &&
				w.Header().Get(specconst.HeaderAuthenticate) != "Bearer" {
				t.Fatal("missing WWW-Authenticate")
			}
			if (w.Code == specconst.StatusTooMany || w.Code == specconst.StatusUnavailable) &&
				w.Header().Get(specconst.HeaderRetryAfter) == "" {
				t.Fatal("missing Retry-After")
			}
			if tc.name == "unregistered" && body.Code != specconst.CodeInternal {
				t.Fatalf("unregistered code not mapped to internal: %d", body.Code)
			}
		})
	}
}

func TestMethodNotAllowedAndNoBody(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/internal/v1/task-budget-checks", nil)
	w := httptest.NewRecorder()
	Begin(w, r)
	WriteMethodNotAllowed(w, r, http.MethodPost)
	if w.Code != http.StatusMethodNotAllowed || w.Body.Len() != 0 ||
		w.Header().Get(specconst.HeaderAllow) != http.MethodPost {
		t.Fatalf("405 shape: status=%d allow=%s body=%q", w.Code,
			w.Header().Get(specconst.HeaderAllow), w.Body.String())
	}
	head := httptest.NewRequest(http.MethodHead, "/internal/v1/usage/summary", nil)
	hw := httptest.NewRecorder()
	WriteData(hw, head, specconst.StatusOK, map[string]any{"items": []any{}})
	if hw.Body.Len() != 0 {
		t.Fatal("HEAD response must not carry a body")
	}
}

func TestWriteDataEnvelope(t *testing.T) {
	r := httptest.NewRequest(http.MethodGet, "/internal/v1/usage/summary", nil)
	w := httptest.NewRecorder()
	WriteData(w, r, specconst.StatusOK, map[string]any{"items": []any{}})
	var body Envelope
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || body.Code != specconst.CodeSuccess ||
		body.Message != specconst.SuccessMessage || body.Data == nil {
		t.Fatalf("success envelope: %q err=%v", w.Body.String(), err)
	}
}
