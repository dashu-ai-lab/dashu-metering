package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

const admissionKey = "abcdefghijklmnop"

func admissionCaller() application.Caller {
	return application.Caller{Service: "gateway", Audience: specconst.AudienceRuntime,
		Tenant: "tenant-1", Environment: "prod"}
}

func admissionFixture(op string) string {
	switch op {
	case mergedAdmissionOp:
		digest := "sha256:" + strings.Repeat("a", specconst.DigestHexLength)
		return `{"dispatch_id":"dispatch-1","request_digest":"` + digest + `",` +
			`"binding":{"task_id":"task-1","attempt_id":"attempt-1","claim_id":"claim-1","epoch":1},` +
			`"runtime_config_ref":{"id":"cfg-1","version_id":"v1","digest":"` + digest + `"},` +
			`"model_ref":{"id":"model-1","version_id":"v2","digest":"` + digest + `"},` +
			`"profile_digest":"` + digest + `","price_version":"price-1","input_tokens":10,` +
			`"max_output_tokens":20,"accept_before":"2027-01-01T00:00:00Z"}`
	case "reserveInvocation":
		return `{"resource_id":"res-1","version_id":"v1","resource_digest":"sha256:` +
			strings.Repeat("b", specconst.DigestHexLength) + `","binding_id":"binding-1",` +
			`"binding_generation":1,"tool_key":null,"effective_runtime_config_ref":{},` +
			`"task_id":"task-1","attempt_id":"attempt-1","claim_id":"claim-1","epoch":1,` +
			`"project_ref":null,"model_ref":"model-1","bound":{},"channel":"HARNESS",` +
			`"non_task_context":null}`
	case "admitInvocation":
		return `{"reservation_id":"res-1","dispatch_id":"dispatch-1"}`
	case "settleInvocation":
		return `{"receipt_ref":"receipt-1","actual_units":"10.00","unit":"TOKEN",` +
			`"price_version":"price-1","occurred_at":"2026-12-20T04:02:00Z"}`
	case releaseOp:
		return `{"evidence_ref":"evidence-1"}`
	case "reconcileInvocation":
		return `{"reason":"供应端迟到回执核对"}`
	default:
		return ""
	}
}

func admissionOp(t *testing.T, op string) Operation {
	t.Helper()
	found, ok := Lookup(op)
	if !ok {
		t.Fatalf("unknown operation %s", op)
	}
	return found
}

func admissionRequest(op, body string, mutate func(*http.Request)) *http.Request {
	target := specconst.PrefixInternalV1 + "/usage/invocations/inv-1"
	suffix := map[string]string{
		mergedAdmissionOp: "/reservation-admissions", "reserveInvocation": "/reservations",
		readReservationOp: "/reservation", "admitInvocation": "/admissions",
		"reconcileInvocation": "/reconciliations", "settleInvocation": "/settlements",
		releaseOp: "/releases",
	}[op]
	r := httptest.NewRequest(admissionOpMethod(op), target+suffix, strings.NewReader(body))
	r.SetPathValue("invocation_id", "inv-1")
	if op != readReservationOp {
		r.Header.Set(specconst.HeaderIdempotency, admissionKey)
	}
	if op == mergedAdmissionOp {
		r.Header.Set(specconst.HeaderTaskDelegation, "delegated")
	}
	if mutate != nil {
		mutate(r)
	}
	return withCaller(r, admissionCaller())
}

func admissionOpMethod(op string) string {
	if op == readReservationOp {
		return http.MethodGet
	}
	return http.MethodPost
}

func runAdmission(h *AdmissionHandlers, op, body string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	r := admissionRequest(op, body, mutate)
	w := httptest.NewRecorder()
	Begin(w, r)
	h.Handler(op)(w, r)
	return w
}

func TestAdmissionContractsAcceptValidInputAndFailClosed(t *testing.T) {
	for _, op := range runtimeOperationsList() {
		t.Run(op, func(t *testing.T) {
			w := runAdmission(&AdmissionHandlers{}, op, admissionFixture(op), nil)
			got := decodeEnvelope(t, w)
			if got.Code != specconst.CodeDependency || got.Data != nil ||
				w.Code != specconst.StatusOf(specconst.CodeDependency) {
				t.Fatalf("code=%d status=%d body=%s", got.Code, w.Code, w.Body.String())
			}
			if w.Header().Get(specconst.HeaderCacheControl) != specconst.CacheNoStore ||
				w.Header().Get(specconst.HeaderRequestID) == "" {
				t.Fatal("缺少公共响应头")
			}
		})
	}
}

func runtimeOperationsList() []string {
	return []string{mergedAdmissionOp, "reserveInvocation", readReservationOp,
		"admitInvocation", "reconcileInvocation", "settleInvocation", releaseOp}
}

func TestAdmissionRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct {
		name, op, body string
		mutate         func(*http.Request)
		want           int
	}{
		{"unknown field", "admitInvocation", `{"reservation_id":"r","dispatch_id":"d","spent":1}`,
			nil, specconst.CodeBadFormat},
		{"old alias marker", "settleInvocation", `{"receipt_ref":"r","period_start":"x"}`,
			nil, specconst.CodeBadFormat},
		{"concatenated JSON", "admitInvocation",
			admissionFixture("admitInvocation") + admissionFixture("admitInvocation"), nil, specconst.CodeBadValue},
		{"oversize body", "admitInvocation", `{"pad":"` +
			strings.Repeat("x", specconst.MaxAdmissionBody+1) + `"}`, nil, specconst.CodeBadFormat},
		{"missing idempotency key", "admitInvocation", admissionFixture("admitInvocation"),
			func(r *http.Request) { r.Header.Del(specconst.HeaderIdempotency) }, specconst.CodeMissingInput},
		{"duplicate idempotency key", "admitInvocation", admissionFixture("admitInvocation"),
			func(r *http.Request) { r.Header.Add(specconst.HeaderIdempotency, admissionKey) },
			specconst.CodeBadFormat},
		{"short idempotency key", "admitInvocation", admissionFixture("admitInvocation"),
			func(r *http.Request) { r.Header.Set(specconst.HeaderIdempotency, "short") },
			specconst.CodeBadValue},
		{"missing delegation", mergedAdmissionOp, admissionFixture(mergedAdmissionOp),
			func(r *http.Request) { r.Header.Del(specconst.HeaderTaskDelegation) },
			specconst.CodeMissingInput},
		{"bad invocation id", "admitInvocation", admissionFixture("admitInvocation"),
			func(r *http.Request) { r.SetPathValue("invocation_id", "bad/id") }, specconst.CodeBadValue},
		{"bad digest", mergedAdmissionOp, strings.Replace(admissionFixture(mergedAdmissionOp),
			`"profile_digest":"sha256:`, `"profile_digest":"sha256:Z`, 1), nil, specconst.CodeBadValue},
		{"bad utc", mergedAdmissionOp, strings.Replace(admissionFixture(mergedAdmissionOp),
			`"accept_before":"2027-01-01T00:00:00Z"`, `"accept_before":"2027-01-01T00:00:00+08:00"`, 1),
			nil, specconst.CodeBadValue},
		{"missing required field", mergedAdmissionOp, strings.Replace(admissionFixture(mergedAdmissionOp),
			`"price_version":"price-1",`, "", 1), nil, specconst.CodeBadValue},
		{"get body rejected", readReservationOp, "",
			func(r *http.Request) { r.Body = http.NoBody }, specconst.CodeSuccess},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := runAdmission(&AdmissionHandlers{}, tc.op, tc.body, tc.mutate)
			got := decodeEnvelope(t, w)
			want := tc.want
			if want == specconst.CodeSuccess {
				want = specconst.CodeDependency
			}
			if got.Code != want || w.Code != specconst.StatusOf(want) {
				t.Fatalf("code=%d status=%d want=%d body=%s", got.Code, w.Code, want, w.Body.String())
			}
		})
	}
}

func TestAdmissionServiceResultAndSendGrant(t *testing.T) {
	for _, tc := range []struct {
		name, op, grant string
		status, code    int
		want            int
	}{
		{"first grant", mergedAdmissionOp, sendGrantGranted, specconst.StatusOK, 0,
			specconst.CodeSuccess},
		{"replay", mergedAdmissionOp, sendGrantReplay, specconst.StatusOK, 0, specconst.CodeSuccess},
		{"created", mergedAdmissionOp, "", admissionCreated, 0, specconst.CodeSuccess},
		{"accepted", mergedAdmissionOp, "", admissionAccepted, 0, specconst.CodeSuccess},
		{"illegal grant value", mergedAdmissionOp, "unknown", specconst.StatusOK, 0,
			specconst.CodeInternal},
		{"grant on other operation", "admitInvocation", sendGrantGranted, specconst.StatusOK, 0,
			specconst.CodeInternal},
		{"illegal status", mergedAdmissionOp, "", http.StatusNoContent, 0, specconst.CodeInternal},
		{"service error code", mergedAdmissionOp, "", specconst.StatusOK,
			specconst.CodeDependency, specconst.CodeDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := func(context.Context, application.Caller, string, []byte,
				http.Header) AdmissionResult {
				headers := http.Header{}
				if tc.grant != "" {
					headers.Set(specconst.HeaderSendGrant, tc.grant)
				}
				return AdmissionResult{Data: map[string]string{"state": "ADMITTED"},
					Status: tc.status, Code: tc.code, Headers: headers}
			}
			h := &AdmissionHandlers{Services: map[string]AdmissionService{tc.op: service}}
			w := runAdmission(h, tc.op, admissionFixture(tc.op), nil)
			got := decodeEnvelope(t, w)
			if got.Code != tc.want {
				t.Fatalf("code=%d want=%d", got.Code, tc.want)
			}
			if tc.want == specconst.CodeSuccess && tc.grant != "" &&
				w.Header().Get(specconst.HeaderSendGrant) != tc.grant {
				t.Fatalf("grant header=%q", w.Header().Get(specconst.HeaderSendGrant))
			}
		})
	}
}

func admissionTestRouter(t *testing.T, audience string) *Router {
	t.Helper()
	admission := &AdmissionHandlers{}
	ops := make(map[string]bool, len(runtimeOperationsList()))
	for _, id := range runtimeOperationsList() {
		ops[id] = true
	}
	handlers := make(map[string]http.HandlerFunc, len(Operations))
	for _, op := range Operations {
		if ops[op.ID] {
			handlers[op.ID] = admission.Handler(op.ID)
		} else {
			handlers[op.ID] = func(http.ResponseWriter, *http.Request) {}
		}
	}
	guard := func(op Operation, next http.HandlerFunc) http.HandlerFunc {
		caller := admissionCaller()
		if audience != "" {
			caller.Audience = audience
		} else {
			caller.Audience = op.Audience
		}
		caller.Action, caller.Mode = op.Action, op.Mode
		return testAuthorizer(fakeIdentity{caller: caller}, fakeAuthority{ok: true}).Guard(op, next)
	}
	router, err := NewRouter(handlers, guard)
	if err != nil {
		t.Fatal(err)
	}
	return router
}

func TestOldGovernanceContractRejected(t *testing.T) {
	for _, tc := range []struct {
		name, method, target, body, audience string
		mutate                               func(*http.Request)
		want                                 int
	}{
		{"old quota-changes path", http.MethodPost, specconst.PrefixInternalV1 + "/quota-changes",
			`{}`, "", nil, specconst.CodeNotFound},
		{"old governance fields", http.MethodPost,
			specconst.PrefixInternalV1 + "/usage/invocations/inv-1/settlements",
			`{"receipt_ref":"r","spent":1}`, "", nil, specconst.CodeBadFormat},
		{"missing credentials", http.MethodPost,
			specconst.PrefixInternalV1 + "/usage/invocations/inv-1/admissions",
			admissionFixture("admitInvocation"), "",
			func(r *http.Request) { r.TLS = nil }, specconst.CodeUnauthorized},
		{"old governance audience", http.MethodPost,
			specconst.PrefixInternalV1 + "/usage/invocations/inv-1/admissions",
			admissionFixture("admitInvocation"), "governance-metering", nil, specconst.CodeForbidden},
		{"self reported old audience ignored", http.MethodPost,
			specconst.PrefixInternalV1 + "/usage/invocations/inv-1/admissions",
			admissionFixture("admitInvocation"), "", func(r *http.Request) {
				r.Header.Set("audience_host", "governance-metering")
			}, specconst.CodeDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := admissionTestRouter(t, tc.audience)
			r := httptest.NewRequest(tc.method, tc.target, strings.NewReader(tc.body))
			r.SetPathValue("invocation_id", "inv-1")
			r.Header.Set(specconst.HeaderIdempotency, admissionKey)
			r.Header.Set("Authorization", "Bearer signed")
			r.Header.Set(specconst.HeaderTaskDelegation, "delegated")
			r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{Raw: []byte("leaf")}}}}
			if tc.mutate != nil {
				tc.mutate(r)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			var body Envelope
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("decode envelope: %v body=%s", err, w.Body.String())
			}
			if body.Code != tc.want || w.Code != specconst.StatusOf(tc.want) {
				t.Fatalf("code=%d status=%d want=%d", body.Code, w.Code, tc.want)
			}
		})
	}
}
