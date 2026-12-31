package usageaccess

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/metering"
)

func TestUsageReportIdentityHTTPS(t *testing.T) {
	for _, tc := range []struct {
		name, audience, response string
		status                   int
		want                     error
	}{
		{"verified employee", metering.ReportAudience,
			`{"code":0,"message":"success","data":{"tenant_id":"tenant","environment_ref":"test",` +
				`"employee_id":"employee","audience":"meteringRead"}}`, 200, nil},
		{"wrong environment", metering.ReportAudience,
			`{"code":0,"message":"success","data":{"tenant_id":"tenant","environment_ref":"other",` +
				`"employee_id":"employee","audience":"meteringRead"}}`, 200, metering.Forbidden},
		{"revoked", metering.ReportAudience, `{"code":403001,"message":"denied","data":null}`,
			403, metering.Forbidden},
		{"write audience", metering.Audience, "", 0, metering.Unauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := testUsageIdentityPeer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.status == 0 {
					t.Error("wrong audience reached the identity endpoint")
					return
				}
				var body map[string]string
				if json.NewDecoder(r.Body).Decode(&body) != nil || r.URL.Path != usageVerificationPath ||
					body["audience"] != metering.ReportAudience || body["delegation"] != "delegated" {
					t.Error("invalid verification request")
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.response))
			}))
			a, err := NewUsageReportIdentity(cfg, "tenant", "test", "control-bff")
			if err != nil {
				t.Fatal(err)
			}
			c := metering.Credentials{Bearer: "signed", Delegation: "delegated", Audience: tc.audience}
			p, err := a.Authenticate(context.Background(), c)
			if !errors.Is(err, tc.want) {
				t.Fatalf("error=%v want=%v", err, tc.want)
			}
			if tc.want == nil && (p.Subject != "employee" || p.Client != "control-bff" || p.Project != "") {
				t.Fatalf("unexpected scope: %+v", p)
			}
			if tc.want != nil && p != (metering.Principal{}) {
				t.Fatal("rejected verification must not return a partial identity")
			}
		})
	}
}

func testUsageIdentityPeer(t *testing.T, h http.Handler) UsageAuthorityHTTPS {
	t.Helper()
	issuer, key := taskTestIssuer(t)
	peer := taskTestClientCert(t, issuer, key, 121)
	roots := x509.NewCertPool()
	roots.AddCert(issuer)
	s := httptest.NewUnstartedServer(h)
	s.TLS = &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots}
	s.StartTLS()
	t.Cleanup(s.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: s.Certificate().Raw})
	return UsageAuthorityHTTPS{Origin: s.URL, CA: ca, Peer: peer}
}
