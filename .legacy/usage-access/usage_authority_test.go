package usageaccess

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/metering"
)

type testUsageDecision func(context.Context, metering.UsageDecisionRequest) (metering.UsageDecision, error)

func (f testUsageDecision) DecideUsage(ctx context.Context,
	in metering.UsageDecisionRequest) (metering.UsageDecision, error) {
	return f(ctx, in)
}

// 和生产使用相同的 TLS 配置及路由，授权目录由测试端提供两条人工决策。
// 另发同一 CA 签发的非计量证书，验证仅通过 CA 链还不足以调用判权端点。
func TestUsageAuthorityMutualTLS(t *testing.T) {
	issuer, key := taskTestIssuer(t)
	peer := taskTestClientCert(t, issuer, key, 109)
	unlisted := taskTestClientCert(t, issuer, key, 110)
	leaf, err := x509.ParseCertificate(peer.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	calls := atomic.Int32{}
	fixture := func(_ context.Context, in metering.UsageDecisionRequest) (metering.UsageDecision, error) {
		calls.Add(1)
		allow := in.Subject == "visible-employee" && in.Action == "usage.read" && in.Kind == "DETAIL"
		return metering.UsageDecision{Request: in, Revision: "test-authority-revision", Allowed: allow}, nil
	}
	mux := http.NewServeMux()
	if err = MountUsageDecisionEndpoint(mux, testUsageDecision(fixture), leaf); err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(issuer)
	server := httptest.NewUnstartedServer(mux)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, ClientAuth: tls.RequireAndVerifyClientCert,
		ClientCAs: roots}
	server.StartTLS()
	t.Cleanup(server.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	for _, tc := range []struct {
		name, subject string
		cert          tls.Certificate
		want          error
		callsDelta    int32
	}{
		{"allowed", "visible-employee", peer, nil, 1},
		{"denied", "invisible-employee", peer, metering.Forbidden, 1},
		{"unlisted mTLS peer", "visible-employee", unlisted, metering.PolicyDown, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			s, err := NewUsageHTTPSAuthority(UsageAuthorityHTTPS{Origin: server.URL, CA: ca, Peer: tc.cert})
			if err != nil {
				t.Fatal(err)
			}
			a, err := metering.NewLiveUsageAuthority(s, "control-bff")
			if err != nil {
				t.Fatal(err)
			}
			p := metering.Principal{Scope: metering.Scope{Tenant: "tenant", Environment: "test"},
				Client: "control-bff", Subject: tc.subject}
			target := metering.UsageDetailTarget{Principal: p, InvocationID: "test-object"}
			rev, err := a.AuthorizeUsageDetail(context.Background(), target, "usage.read")
			if !errors.Is(err, tc.want) || (rev == "test-authority-revision") != (tc.want == nil) ||
				calls.Load()-before != tc.callsDelta {
				t.Fatalf("revision=%q error=%v owner calls=%d", rev, err, calls.Load()-before)
			}
		})
	}
}

func TestUsageAuthorityRejectsInvalidReplies(t *testing.T) {
	for _, tc := range []struct {
		name, typ, body string
		status          int
	}{
		{"redirect", "application/json", "{}", 302},
		{"upstream denies transport", "application/json", "{}", 403},
		{"wrong MIME", "text/plain", "{}", 200},
		{"missing decision", "application/json", `{"request":{},"revision":"r"}`, 200},
		{"extra document", "application/json", `{"request":{},"revision":"r","allowed":false} {}`, 200},
		{"oversize", "application/json", strings.Repeat(" ", usageDecisionLimit+1), 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &http.Response{StatusCode: tc.status, Header: http.Header{"Content-Type": {tc.typ}},
				Body: io.NopCloser(strings.NewReader(tc.body))}
			if _, err := decodeUsageAuthorityResponse(r); !errors.Is(err, metering.PolicyDown) {
				t.Fatalf("expected authority unavailable, got %v", err)
			}
		})
	}
}
