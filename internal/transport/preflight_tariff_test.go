package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

const tariffQuery = specconst.PrefixInternalV1 + "/task-tariffs/current" +
	"?tenant_id=tenant-a&environment_ref=env-a"

func tariffPreviewFixture() application.TariffPreview {
	digest := "sha256:" + strings.Repeat("c", specconst.DigestHexLength)
	return application.TariffPreview{
		VersionID: "price-v1", ResourceScope: "tenant-a|env-a|model-a", Unit: "amount",
		EffectiveAtUTC: "2026-01-01T00:00:00Z", EndsAtUTC: "2027-01-01T00:00:00Z",
		ReadAtUTC: "2026-12-30T00:00:00Z",
		RateItems: `{"model-1":{"fence":{"resource_ref":{"id":"model-1","version_id":"v1",` +
			`"digest":"` + digest + `"},"binding_id":"b-1","generation":1},` +
			`"call":{"units":"1","quantity":1}}}`,
	}
}

func TestCurrentTariffSuccessAndEnvelope(t *testing.T) {
	h := &PreflightHandlers{Tariff: fakeTariffProjection{preview: tariffPreviewFixture()}}
	w := runPreflight(h.CurrentTariff, http.MethodGet, tariffQuery, "", taskCaller(), true)
	if w.Code != specconst.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	body := decodeEnvelope(t, w)
	raw, err := json.Marshal(body.Data)
	if err != nil {
		t.Fatal(err)
	}
	var data TariffResponse
	if err = json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	if body.Code != specconst.CodeSuccess || body.Message != specconst.SuccessMessage ||
		data.Scope.TenantID != "tenant-a" || data.Scope.EnvironmentRef != "env-a" ||
		data.PriceVersion != "price-v1" || data.Unit != "amount" ||
		len(data.Resources) != 1 || !strings.HasPrefix(data.EffectiveAt, "2026-01-01T") ||
		!strings.HasPrefix(data.EndsAt, "2027-01-01T") {
		t.Fatalf("tariff=%+v body=%+v", data, body)
	}
	if w.Header().Get(specconst.HeaderRequestID) == "" ||
		w.Header().Get(specconst.HeaderCacheControl) != specconst.CacheNoStore {
		t.Fatal("缺少公共响应头")
	}
}

func TestCurrentTariffRejectsInvalidQueryAndConflicts(t *testing.T) {
	valid := fakeTariffProjection{preview: tariffPreviewFixture()}
	for _, tc := range []struct {
		name, target, body string
		withTrust          bool
		projection         fakeTariffProjection
		want               int
	}{
		{"missing environment", specconst.PrefixInternalV1 + "/task-tariffs/current" +
			"?tenant_id=tenant-a", "", true, valid, specconst.CodeMissingInput},
		{"duplicate tenant", tariffQuery + "&tenant_id=tenant-a", "", true, valid,
			specconst.CodeBadValue},
		{"unknown parameter", tariffQuery + "&extra=1", "", true, valid, specconst.CodeBadValue},
		{"bad identifier", specconst.PrefixInternalV1 + "/task-tariffs/current" +
			"?tenant_id=bad/id&environment_ref=env-a", "", true, valid, specconst.CodeBadValue},
		{"request body", tariffQuery, `{}`, true, valid, specconst.CodeBadFormat},
		{"wrong binding", specconst.PrefixInternalV1 + "/task-tariffs/current" +
			"?tenant_id=tenant-b&environment_ref=env-a", "", true, valid, specconst.CodeForbidden},
		{"missing trusted caller", tariffQuery, "", false, valid, specconst.CodeForbidden},
		{"window or fence conflict", tariffQuery, "", true,
			fakeTariffProjection{err: application.ErrTariffConflict}, specconst.CodeInternal},
		{"tariff unavailable", tariffQuery, "", true,
			fakeTariffProjection{err: application.ErrTariffUnavailable}, specconst.CodeDependency},
		{"partial fence rejected", tariffQuery, "", true,
			fakeTariffProjection{preview: application.TariffPreview{
				VersionID: "price-v1", Unit: "amount", EffectiveAtUTC: "2026-01-01T00:00:00Z",
				EndsAtUTC: "2027-01-01T00:00:00Z", RateItems: `{"model-1":{}}`}},
			specconst.CodeDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &PreflightHandlers{Tariff: tc.projection}
			w := runPreflight(h.CurrentTariff, http.MethodGet, tc.target, tc.body,
				taskCaller(), tc.withTrust)
			got := decodeEnvelope(t, w)
			if got.Code != tc.want || got.Data != nil || w.Code != specconst.StatusOf(tc.want) {
				t.Fatalf("code=%d status=%d want=%d body=%s", got.Code, w.Code, tc.want, w.Body.String())
			}
		})
	}
}

func TestPreflightMethodNotAllowedAndRouteInventory(t *testing.T) {
	handlers := make(map[string]http.HandlerFunc, len(Operations))
	seen := make(map[string]bool)
	for _, op := range Operations {
		id := op.ID
		handlers[id] = func(http.ResponseWriter, *http.Request) {}
		key := op.Method + " " + op.Path
		if seen[key] {
			t.Fatalf("duplicate route %s", key)
		}
		seen[key] = true
	}
	if len(seen) != len(Operations) {
		t.Fatalf("routes=%d want=%d", len(seen), len(Operations))
	}
	guard := func(Operation, http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { WriteData(w, r, specconst.StatusOK, nil) }
	}
	router, err := NewRouter(handlers, guard)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, method, target string
		want                 int
	}{
		{"method not allowed", http.MethodGet,
			specconst.PrefixInternalV1 + "/task-budget-checks", http.StatusMethodNotAllowed},
		{"candidate not registered", http.MethodPost,
			specconst.PrefixInternalV1 + "/admission-finalizations", specconst.StatusOf(specconst.CodeNotFound)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(tc.method, tc.target, nil)
			router.ServeHTTP(w, r)
			if w.Code != tc.want || w.Body.Len() != 0 &&
				tc.want == http.StatusMethodNotAllowed {
				t.Fatalf("status=%d body=%q", w.Code, w.Body.String())
			}
			if tc.want == http.StatusMethodNotAllowed &&
				w.Header().Get(specconst.HeaderAllow) != http.MethodPost {
				t.Fatalf("Allow=%q", w.Header().Get(specconst.HeaderAllow))
			}
			if w.Header().Get(specconst.HeaderRequestID) == "" ||
				w.Header().Get(specconst.HeaderCacheControl) != specconst.CacheNoStore {
				t.Fatal("缺少公共响应头")
			}
		})
	}
}

// 权威读取时点必须落在左闭右开窗口内；上界相等、未来版本与缺时点均失败关闭。
func TestCurrentTariffAuthorityWindow(t *testing.T) {
	for _, tc := range []struct {
		name, readAt string
		want         int
	}{
		{"left boundary inclusive", "2026-01-01T00:00:00Z", specconst.CodeSuccess},
		{"inside window", "2026-12-30T00:00:00Z", specconst.CodeSuccess},
		{"right boundary exclusive", "2027-01-01T00:00:00Z", specconst.CodeDependency},
		{"before effective", "2025-12-31T23:59:59Z", specconst.CodeDependency},
		{"missing read time", "", specconst.CodeDependency},
		{"bad read time", "not-a-time", specconst.CodeDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			preview := tariffPreviewFixture()
			preview.ReadAtUTC = tc.readAt
			h := &PreflightHandlers{Tariff: fakeTariffProjection{preview: preview}}
			w := runPreflight(h.CurrentTariff, http.MethodGet, tariffQuery, "", taskCaller(), true)
			got := decodeEnvelope(t, w)
			if got.Code != tc.want || w.Code != specconst.StatusOf(tc.want) {
				t.Fatalf("code=%d status=%d want=%d", got.Code, w.Code, tc.want)
			}
			if tc.want != specconst.CodeSuccess && got.Data != nil {
				t.Fatalf("failure must not return tariff: %v", got.Data)
			}
		})
	}
}

// 围栏键流式去重，重复项不静默合并或挑最便宜项。
func TestTariffRateItemsUnique(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      bool
	}{
		{"single fence", `{"model-1":{"fence":{}}}`, true},
		{"two fences", `{"model-1":{"fence":{}},"model-2":{"fence":{}}}`, true},
		{"duplicate fence", `{"model-1":{"fence":{}},"model-1":{"fence":{}}}`, false},
		{"empty key", `{"":{"fence":{}}}`, false},
		{"array instead of object", `[{"fence":{}}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tariffRateItemsUnique(tc.raw); got != tc.want {
				t.Fatalf("unique=%v want=%v", got, tc.want)
			}
		})
	}
}

type tariffDownAfterFirst struct {
	calls int
	first application.TariffPreview
}

func (f *tariffDownAfterFirst) Current(context.Context,
	application.Scope) (application.TariffPreview, error) {
	f.calls++
	if f.calls > 1 {
		return application.TariffPreview{}, application.ErrTariffUnavailable
	}
	return f.first, nil
}

// 费率库不可用时不使用上一次预览缓存回退；每次都按权威读取重新裁决。
func TestCurrentTariffNoCachedFallback(t *testing.T) {
	projection := &tariffDownAfterFirst{first: tariffPreviewFixture()}
	h := &PreflightHandlers{Tariff: projection}
	for _, want := range []int{specconst.CodeSuccess, specconst.CodeDependency} {
		w := runPreflight(h.CurrentTariff, http.MethodGet, tariffQuery, "", taskCaller(), true)
		got := decodeEnvelope(t, w)
		if got.Code != want || w.Code != specconst.StatusOf(want) {
			t.Fatalf("code=%d want=%d", got.Code, want)
		}
		if want != specconst.CodeSuccess && got.Data != nil {
			t.Fatalf("fallback returned cached tariff: %v", got.Data)
		}
	}
	if projection.calls != 2 {
		t.Fatalf("calls=%d want=2", projection.calls)
	}
}
