package transport

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

const candidateProbe = specconst.PrefixInternalV1 + "/handoff-probe"

func candidateRouter(t *testing.T, branches []CandidateBranch) *Router {
	t.Helper()
	handlers := make(map[string]http.HandlerFunc, len(Operations))
	for _, op := range Operations {
		handlers[op.ID] = func(http.ResponseWriter, *http.Request) {}
	}
	guard := func(Operation, http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			WriteData(w, r, specconst.StatusOK, nil)
		}
	}
	router, err := NewRouter(handlers, guard)
	if err != nil {
		t.Fatal(err)
	}
	if err = router.RegisterCandidates(branches); err != nil {
		t.Fatal(err)
	}
	return router
}

func candidateRequest(router *Router, target string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
	return w
}

func TestCandidatesDefaultClosedAndBaselineReachable(t *testing.T) {
	router := candidateRouter(t, []CandidateBranch{
		{Name: "handoff", Enabled: false, Paths: []string{candidateProbe}},
	})
	for _, tc := range []struct {
		name, target string
		want         int
	}{
		{"candidate not registered", candidateProbe, specconst.StatusOf(specconst.CodeNotFound)},
		{"public route not added", "/api/v2/quota-accounts", specconst.StatusOf(specconst.CodeNotFound)},
		{"baseline route reachable", specconst.PrefixInternalV1 + "/task-tariffs/current",
			specconst.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := candidateRequest(router, tc.target)
			if w.Code != tc.want {
				t.Fatalf("status=%d want=%d", w.Code, tc.want)
			}
		})
	}
}

func TestCandidatesExplicitlyEnabledOnlyReturnsDependencyError(t *testing.T) {
	router := candidateRouter(t, []CandidateBranch{
		{Name: "handoff", Enabled: true, Paths: []string{candidateProbe}},
	})
	w := candidateRequest(router, candidateProbe)
	got := decodeEnvelope(t, w)
	if got.Code != specconst.CodeDependency || got.Data != nil ||
		w.Code != specconst.StatusOf(specconst.CodeDependency) {
		t.Fatalf("code=%d status=%d body=%s", got.Code, w.Code, w.Body.String())
	}
	if w.Header().Get(specconst.HeaderRequestID) == "" ||
		w.Header().Get(specconst.HeaderCacheControl) != specconst.CacheNoStore {
		t.Fatal("缺少公共响应头")
	}
}

func TestCandidateRegistrationRejectsUnsafePaths(t *testing.T) {
	for _, tc := range []struct {
		name   string
		branch CandidateBranch
	}{
		{"public api", CandidateBranch{Name: "handoff", Enabled: true,
			Paths: []string{"/api/v2/quota-accounts"}}},
		{"baseline duplicate", CandidateBranch{Name: "handoff", Enabled: true,
			Paths: []string{specconst.PrefixInternalV1 + "/task-tariffs/current"}}},
		{"unknown branch", CandidateBranch{Name: "unknown", Enabled: true,
			Paths: []string{candidateProbe}}},
		{"traversal", CandidateBranch{Name: "handoff", Enabled: true,
			Paths: []string{specconst.PrefixInternalV1 + "/../probe"}}},
		{"duplicate candidate", CandidateBranch{Name: "handoff", Enabled: true,
			Paths: []string{candidateProbe, candidateProbe}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := candidateRouter(t, nil)
			if err := router.RegisterCandidates([]CandidateBranch{tc.branch}); err == nil {
				t.Fatal("unsafe candidate registration must be rejected")
			}
		})
	}
}
