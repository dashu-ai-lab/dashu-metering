package transport

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

type fakeBudgetProjection struct {
	status string
	err    error
	seen   *application.BudgetCheck
}

func (f *fakeBudgetProjection) Coverage(
	_ context.Context, _ application.Scope, req application.BudgetCheck,
) (string, error) {
	if f.seen != nil {
		*f.seen = req
	}
	return f.status, f.err
}

type fakeTariffProjection struct {
	preview application.TariffPreview
	err     error
}

func (f fakeTariffProjection) Current(
	context.Context, application.Scope,
) (application.TariffPreview, error) {
	return f.preview, f.err
}

func taskCaller() application.Caller {
	return application.Caller{Service: "task-host", Audience: specconst.AudienceTask,
		Tenant: "tenant-a", Environment: "env-a"}
}

func withCaller(r *http.Request, caller application.Caller) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), callerContextKey{}, caller))
}

func budgetBody() string {
	return `{"tenant_id":"tenant-a","environment_ref":"env-a","employee_id":"emp-1",` +
		`"unit":"amount","groups":[],"estimates":[{"resource":"model-1","units":"1.00"}]}`
}

func runPreflight(h http.HandlerFunc, method, target, body string, caller application.Caller,
	withTrust bool) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if withTrust {
		r = withCaller(r, caller)
	}
	w := httptest.NewRecorder()
	Begin(w, r)
	h(w, r)
	return w
}

func decodeEnvelope(t *testing.T, w *httptest.ResponseRecorder) Envelope {
	t.Helper()
	var out Envelope
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode envelope: %v", err)
	}
	return out
}

func TestCheckTaskBudgetStatesAndEnvelope(t *testing.T) {
	for _, status := range []string{application.BudgetAvailable,
		application.BudgetInsufficient, application.BudgetUnknown} {
		t.Run(status, func(t *testing.T) {
			h := &PreflightHandlers{Budget: &fakeBudgetProjection{status: status}}
			w := runPreflight(h.CheckTaskBudget, http.MethodPost,
				specconst.PrefixInternalV1+"/task-budget-checks", budgetBody(), taskCaller(), true)
			if w.Code != specconst.StatusOK {
				t.Fatalf("status=%d", w.Code)
			}
			body := decodeEnvelope(t, w)
			data, ok := body.Data.(map[string]any)
			if !ok || data["status"] != status || body.Code != specconst.CodeSuccess ||
				body.Message != specconst.SuccessMessage {
				t.Fatalf("envelope=%+v", body)
			}
			for _, forbidden := range []string{"account_id", "balance", "reserved", "settled"} {
				if strings.Contains(w.Body.String(), forbidden) {
					t.Fatalf("响应泄露 %s", forbidden)
				}
			}
			if w.Header().Get(specconst.HeaderRequestID) == "" ||
				w.Header().Get(specconst.HeaderCacheControl) != specconst.CacheNoStore {
				t.Fatal("缺少公共响应头")
			}
		})
	}
}

func TestCheckTaskBudgetRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name, body string
		want       int
	}{
		{"unknown field", strings.Replace(budgetBody(), `"unit":"amount"`,
			`"unit":"amount","extra":1`, 1), specconst.CodeBadValue},
		{"concatenated JSON", budgetBody() + budgetBody(), specconst.CodeBadValue},
		{"oversize body", `{"pad":"` + strings.Repeat("x", specconst.MaxRequestBody+1) + `"}`,
			specconst.CodeBadFormat},
		{"duplicate groups", strings.Replace(budgetBody(), `"groups":[]`,
			`"groups":["g-1","g-1"]`, 1), specconst.CodeBadValue},
		{"duplicate resource", strings.Replace(budgetBody(),
			`"estimates":[{"resource":"model-1","units":"1.00"}]`,
			`"estimates":[{"resource":"model-1","units":"1.00"},`+
				`{"resource":"model-1","units":"2.00"}]`, 1), specconst.CodeBadValue},
		{"zero units", strings.Replace(budgetBody(), `"units":"1.00"`, `"units":"0.00"`, 1),
			specconst.CodeBadValue},
		{"bad identifier", strings.Replace(budgetBody(), `"tenant_id":"tenant-a"`,
			`"tenant_id":"bad/id"`, 1), specconst.CodeBadValue},
		{"missing body", "", specconst.CodeMissingInput},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &PreflightHandlers{Budget: &fakeBudgetProjection{status: application.BudgetAvailable}}
			w := runPreflight(h.CheckTaskBudget, http.MethodPost,
				specconst.PrefixInternalV1+"/task-budget-checks", tc.body, taskCaller(), true)
			got := decodeEnvelope(t, w)
			if got.Code != tc.want || got.Data != nil || w.Code != specconst.StatusOf(tc.want) {
				t.Fatalf("code=%d status=%d body=%+v", got.Code, w.Code, got)
			}
		})
	}
}

func TestCheckTaskBudgetTrustsOnlyVerifiedCaller(t *testing.T) {
	h := &PreflightHandlers{Budget: &fakeBudgetProjection{status: application.BudgetAvailable}}
	for _, tc := range []struct {
		name, body string
		caller     application.Caller
		withTrust  bool
		mutate     func(*http.Request)
		want       int
	}{
		{"wrong tenant binding", strings.Replace(budgetBody(), `"tenant_id":"tenant-a"`,
			`"tenant_id":"tenant-b"`, 1), taskCaller(), true, nil, specconst.CodeForbidden},
		{"wrong environment binding", strings.Replace(budgetBody(), `"environment_ref":"env-a"`,
			`"environment_ref":"env-b"`, 1), taskCaller(), true, nil, specconst.CodeForbidden},
		{"proxy identity headers ignored", budgetBody(), taskCaller(), true,
			func(r *http.Request) { r.Header.Set("tenant_id", "tenant-b") }, specconst.CodeSuccess},
		{"missing trusted caller", budgetBody(), taskCaller(), false, nil, specconst.CodeForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost,
				specconst.PrefixInternalV1+"/task-budget-checks", strings.NewReader(tc.body))
			if tc.withTrust {
				r = withCaller(r, tc.caller)
			}
			if tc.mutate != nil {
				tc.mutate(r)
			}
			w := httptest.NewRecorder()
			Begin(w, r)
			h.CheckTaskBudget(w, r)
			got := decodeEnvelope(t, w)
			if tc.want == specconst.CodeSuccess {
				if w.Code != specconst.StatusOK || got.Code != specconst.CodeSuccess {
					t.Fatalf("code=%d status=%d", got.Code, w.Code)
				}
			} else if got.Code != tc.want || w.Code != specconst.StatusOf(tc.want) {
				t.Fatalf("code=%d status=%d want=%d", got.Code, w.Code, tc.want)
			}
		})
	}
}

func TestCheckTaskBudgetProjectionFailureIsNotUnknown(t *testing.T) {
	h := &PreflightHandlers{Budget: &fakeBudgetProjection{err: errors.New("down")}}
	w := runPreflight(h.CheckTaskBudget, http.MethodPost,
		specconst.PrefixInternalV1+"/task-budget-checks", budgetBody(), taskCaller(), true)
	got := decodeEnvelope(t, w)
	if got.Code != specconst.CodeDatabase || w.Code != specconst.StatusOf(specconst.CodeDatabase) {
		t.Fatalf("code=%d status=%d", got.Code, w.Code)
	}
}
