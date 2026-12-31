package infrastructure

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

func testPeer(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert := &x509.Certificate{SerialNumber: big.NewInt(7), Subject: pkix.Name{CommonName: "adapter"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestNewOutboundClientRejectsBadConfig(t *testing.T) {
	peer := testPeer(t)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: peer.Certificate[0]})
	for _, tc := range []struct {
		name string
		cfg  OutboundConfig
	}{
		{"http origin", OutboundConfig{Origin: "http://identity.internal", CA: ca, Peer: peer}},
		{"origin with path", OutboundConfig{Origin: "https://identity.internal/api", CA: ca, Peer: peer}},
		{"origin with userinfo", OutboundConfig{Origin: "https://user@identity.internal", CA: ca, Peer: peer}},
		{"missing CA", OutboundConfig{Origin: "https://identity.internal", Peer: peer}},
		{"missing peer", OutboundConfig{Origin: "https://identity.internal", CA: ca}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NewOutboundClient(tc.cfg, nil); err == nil {
				t.Fatal("invalid outbound config must be rejected")
			}
		})
	}
}

func TestCallMapsFailuresAndKeepsDiagnosticsSafe(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/other", http.StatusFound)
		case "/slow":
			time.Sleep(60 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/bad":
			_, _ = w.Write([]byte("<html>upstream error with Bearer secret-token</html>"))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	}))
	defer server.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	logs := &bytes.Buffer{}
	client, err := NewOutboundClient(OutboundConfig{Origin: server.URL, CA: ca,
		Peer: testPeer(t), Headers: 20 * time.Millisecond}, NewDiagnostics(logs))
	if err != nil {
		t.Fatal(err)
	}
	if hand, head := client.Timeouts(); hand != OutboundHandshakeTimeout || head != 20*time.Millisecond {
		t.Fatalf("unexpected timeouts: %v %v", hand, head)
	}
	for _, tc := range []struct {
		name, path string
		want       int
	}{
		{"ok", "/ok", specconst.CodeSuccess},
		{"redirect not followed", "/redirect", specconst.CodeBadUpstream},
		{"header timeout", "/slow", specconst.CodeUpstreamTime},
		{"bad response", "/bad", specconst.CodeBadUpstream},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, code := client.Call(context.Background(), tc.path, map[string]string{"token": "secret-token"})
			if code != tc.want || (tc.want == specconst.CodeSuccess) != (len(out) > 0) {
				t.Fatalf("code=%d want=%d out=%q", code, tc.want, out)
			}
		})
	}
	if strings.Contains(logs.String(), "secret-token") || !strings.Contains(logs.String(), `"code"`) {
		t.Fatalf("diagnostics leaked payload or lacks code: %s", logs.String())
	}
}
