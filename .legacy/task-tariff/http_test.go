package tasktariff

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type readTariffFunc func(context.Context, TariffScope) (TariffVersion, error)

func (f readTariffFunc) CurrentTariff(ctx context.Context, scope TariffScope) (TariffVersion, error) {
	return f(ctx, scope)
}

func activeBook(now time.Time) TariffVersion {
	return TariffVersion{Scope: TariffScope{"test-tenant", "test-env"}, Unit: "credits", Version: "v1",
		EffectiveAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour), Resources: []ResourceTariff{{
			Fence: Fence{Ref{"model", "model-v1", "sha256:" + strings.Repeat("a", 64)}, "binding", 1}, Free: true,
		}}}
}

func TestCurrentHandler(t *testing.T) {
	const wanted = "?tenant_id=test-tenant&environment_ref=test-env"
	peer := &x509.Certificate{Raw: []byte("configured peer")}
	for _, tc := range []struct {
		name, peer, method, query string
		failure                   bool
		status, calls             int
	}{
		{"allowed", string(peer.Raw), "GET", wanted, false, 200, 1},
		{"not verified", "", "GET", wanted, false, 403, 0},
		{"other verified peer", "other", "GET", wanted, false, 403, 0},
		{"wrong tenant", string(peer.Raw), "GET", "?tenant_id=other&environment_ref=test-env", false, 403, 0},
		{"duplicate", string(peer.Raw), "GET", wanted + "&tenant_id=test-tenant", false, 400, 0},
		{"wrong method", string(peer.Raw), "POST", wanted, false, 405, 0},
		{"unavailable", string(peer.Raw), "GET", wanted, true, 503, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book, calls := activeBook(time.Now()), 0
			read := func(_ context.Context, scope TariffScope) (TariffVersion, error) {
				calls++
				if scope != book.Scope || tc.failure {
					return TariffVersion{}, ErrUnavailable
				}
				return book, nil
			}
			h, err := NewCurrentHandler(readTariffFunc(read), peer, book.Scope)
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest(tc.method, currentPath+tc.query, nil)
			if tc.peer != "" {
				req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{Raw: []byte(tc.peer)}}}}
			}
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != tc.status || calls != tc.calls || res.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d reads=%d", res.Code, calls)
			}
			if res.Code == http.StatusOK && !strings.Contains(res.Body.String(), `"price_version":"v1"`) {
				t.Fatal("missing price version")
			}
		})
	}
}
