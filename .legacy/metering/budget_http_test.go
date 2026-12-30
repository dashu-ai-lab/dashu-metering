package metering

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPostgresTaskBudgetMTLS(t *testing.T) {
	ctx, owner, reader := postgresMeteringFixture(t)
	seed := pgTaskCommand(t, ctx, owner, "budget-wire")
	tenant := seed.Principal.Tenant
	allowed := newBudgetTestCert(t, 1)
	other := newBudgetTestCert(t, 2)
	roots := x509.NewCertPool()
	roots.AddCert(allowed.Leaf)
	roots.AddCert(other.Leaf)
	h, err := NewTaskBudgetHandler(PostgresReservations{DB: reader}, allowed.Leaf, tenant, "test")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(h)
	server.TLS = &tls.Config{ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	defer server.Close()
	for _, tc := range []struct {
		name, units, status string
		peers               []tls.Certificate
		code                int
	}{
		{"allowed", "80", "AVAILABLE", []tls.Certificate{allowed}, 200},
		{"insufficient", "80.00000001", "INSUFFICIENT", []tls.Certificate{allowed}, 200},
		{"other signed peer", "80", "", []tls.Certificate{other}, 403},
		{"no client certificate", "80", "", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := TaskBudgetQuery{Tenant: tenant, Environment: "test", Employee: "employee", Project: "project",
				Unit: "TOKEN", Groups: []string{}, Estimates: []BudgetEstimate{{"resource", tc.units}}}
			runBudgetMTLS(t, server, tc.peers, q, tc.code, tc.status)
		})
	}
	pgBalances(t, ctx, reader, tenant, 0, 0)
}

func runBudgetMTLS(
	t *testing.T, server *httptest.Server, peers []tls.Certificate, q TaskBudgetQuery, code int, status string,
) {
	t.Helper()
	roots := x509.NewCertPool()
	roots.AddCert(server.Certificate())
	client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: roots, Certificates: peers, MinVersion: tls.VersionTLS12,
	}}}
	defer client.CloseIdleConnections()
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	res, err := client.Post(server.URL+taskBudgetPath, "application/json", bytes.NewReader(body))
	if err != nil && code == 0 {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if res.StatusCode != code {
		t.Fatalf("status=%d want=%d", res.StatusCode, code)
	}
	if code == 200 {
		var payload map[string]string
		if err := json.NewDecoder(res.Body).Decode(&payload); err != nil || payload["status"] != status {
			t.Fatalf("budget=%v err=%v", payload, err)
		}
	}
}

func newBudgetTestCert(t *testing.T, serial int64) tls.Certificate {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(serial), NotBefore: now.Add(-time.Minute),
		NotAfter: now.Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

type budgetCheckFunc func(context.Context, TaskBudgetQuery) (TaskBudgetStatus, error)

func (f budgetCheckFunc) CheckTaskBudget(ctx context.Context, q TaskBudgetQuery) (TaskBudgetStatus, error) {
	return f(ctx, q)
}

func TestTaskBudgetHandler(t *testing.T) {
	const body = `{"tenant_id":"t1","environment_ref":"env","employee_id":"e1","unit":"cu",` +
		`"groups":[],"estimates":[{"resource":"m1","units":"1.25"}]}`
	peer := &x509.Certificate{Raw: []byte("task peer")}
	for _, tc := range []struct {
		name, body, peer string
		status           TaskBudgetStatus
		err              error
		code, calls      int
	}{
		{"available", body, string(peer.Raw), BudgetAvailable, nil, 200, 1},
		{"insufficient", body, string(peer.Raw), BudgetInsufficient, nil, 200, 1},
		{"unknown", body, string(peer.Raw), BudgetUnknown, nil, 200, 1},
		{"authority down", body, string(peer.Raw), BudgetUnknown, DatabaseDown, 503, 1},
		{"wrong peer", body, "other", "", nil, 403, 0},
		{"no verified peer", body, "", "", nil, 403, 0},
		{"wrong scope", strings.Replace(body, `"t1"`, `"t2"`, 1), string(peer.Raw), "", nil, 403, 0},
		{"unknown membership", strings.Replace(body, `[]`, `null`, 1), string(peer.Raw), "", nil, 400, 0},
		{"invalid employee", strings.Replace(body, `"e1"`, `"e 1"`, 1), string(peer.Raw), "", nil, 400, 0},
		{"trailing data", body + `{}`, string(peer.Raw), "", nil, 400, 0},
		{"oversized", body + strings.Repeat(" ", taskBudgetBodyLimit), string(peer.Raw), "", nil, 400, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			reader := budgetCheckFunc(func(_ context.Context, q TaskBudgetQuery) (TaskBudgetStatus, error) {
				calls++
				if q.Tenant != "t1" || q.Environment != "env" || q.Employee != "e1" || q.Groups == nil ||
					len(q.Estimates) != 1 || q.Estimates[0].Units != "1.25" {
					t.Error("incorrect budget projection input")
				}
				return tc.status, tc.err
			})
			h, err := NewTaskBudgetHandler(reader, peer, "t1", "env")
			if err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", taskBudgetPath, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			if tc.peer != "" {
				req.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{Raw: []byte(tc.peer)}}}}
			}
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != tc.code || calls != tc.calls || res.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d reads=%d", res.Code, calls)
			}
			if tc.code == 200 && res.Body.String() != `{"status":"`+string(tc.status)+`"}`+"\n" {
				t.Fatal("response must contain only the budget decision")
			}
		})
	}
}
