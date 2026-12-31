package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

func TestCandidateBranchesFollowConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Candidates)
		want   int
	}{
		{"default closed", func(*Candidates) {}, specconst.CodeNotFound},
		{"explicitly enabled", func(c *Candidates) { c.Handoff = true }, specconst.CodeDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg Config
			tc.mutate(&cfg.Candidates)
			handlers := make(map[string]http.HandlerFunc, len(transport.Operations))
			for _, op := range transport.Operations {
				handlers[op.ID] = func(http.ResponseWriter, *http.Request) {}
			}
			guard := func(transport.Operation, http.HandlerFunc) http.HandlerFunc {
				return func(w http.ResponseWriter, r *http.Request) {
					transport.WriteData(w, r, specconst.StatusOK, nil)
				}
			}
			router, err := transport.NewRouter(handlers, guard)
			if err != nil {
				t.Fatal(err)
			}
			if err = router.RegisterCandidates(candidateBranches(cfg)); err != nil {
				t.Fatal(err)
			}
			for _, target := range []string{candidateHandoffProbe, "/api/v2/quota-accounts"} {
				w := httptest.NewRecorder()
				router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
				want := tc.want
				if target != candidateHandoffProbe {
					want = specconst.CodeNotFound
				}
				var body transport.Envelope
				if err = json.Unmarshal(w.Body.Bytes(), &body); err != nil {
					t.Fatalf("decode envelope: %v", err)
				}
				if body.Code != want || w.Code != specconst.StatusOf(want) {
					t.Fatalf("target=%s code=%d status=%d", target, body.Code, w.Code)
				}
			}
		})
	}
}
