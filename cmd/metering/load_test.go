package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

// writeTLSFixtures 把夹具写在工作区内的临时目录，避免沙箱对系统临时目录的写入拦截。
func writeTLSFixtures(t *testing.T) map[string]string {
	t.Helper()
	base := filepath.Join("..", "..", ".tmp-tls-fixtures")
	if err := os.MkdirAll(base, 0700); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(base, "case-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "metering-ca"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leaf := func(name string, serial int64) ([]byte, []byte) {
		key, keyErr := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if keyErr != nil {
			t.Fatal(keyErr)
		}
		cert := &x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name},
			NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth,
				x509.ExtKeyUsageClientAuth}, BasicConstraintsValid: true}
		der, certErr := x509.CreateCertificate(rand.Reader, cert, ca, &key.PublicKey, caKey)
		if certErr != nil {
			t.Fatal(certErr)
		}
		keyDER, keyErr := x509.MarshalECPrivateKey(key)
		if keyErr != nil {
			t.Fatal(keyErr)
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	}
	serverCert, _ := leaf("metering-host", 2)
	taskCert, _ := leaf("task-host", 3)
	files := map[string]string{
		"METERING_TLS_CERT_FILE":  "server.crt",
		"METERING_TLS_KEY_FILE":   "server.crt",
		"METERING_CLIENT_CA_FILE": "ca.crt",
		"METERING_TASK_CERT_FILE": "task.crt",
	}
	contents := map[string][]byte{
		"server.crt": serverCert,
		"ca.crt":     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		"task.crt":   taskCert,
	}
	for name, body := range contents {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0600); err != nil {
			t.Fatal(err)
		}
	}
	for env, name := range files {
		files[env] = filepath.Join(dir, name)
	}
	return files
}

func baseEnv(t *testing.T) map[string]string {
	t.Helper()
	env := writeTLSFixtures(t)
	actions := make([]string, 0, len(transport.Operations))
	for _, op := range transport.Operations {
		actions = append(actions, op.Action)
	}
	env["METERING_ADDR"] = "127.0.0.1:18443"
	env["METERING_METER_DSN"] = "host=/tmp dbname=meter user=meter sslmode=disable"
	env["METERING_TARIFF_DSN"] = "host=/tmp dbname=tariff user=tariff sslmode=disable"
	env["METERING_TENANT"] = "tenant-1"
	env["METERING_ENVIRONMENT"] = "prod"
	env["METERING_IDENTITY_URL"] = "https://identity.internal"
	env["METERING_AUTHORITY_URL"] = "https://authority.internal"
	env["METERING_EVIDENCE_URL"] = "https://evidence.internal"
	env["METERING_AUDIENCES"] = strings.Join([]string{"meteringRuntime", "meteringRead",
		"meteringBearer", "quotaBff", "serviceBearer", "taskPeer"}, ",")
	env["METERING_ACTIONS"] = strings.Join(actions, ",")
	return env
}

func TestLoadRejectsIncompleteConfig(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(map[string]string)
	}{
		{"missing address", func(e map[string]string) { e["METERING_ADDR"] = "" }},
		{"missing audiences", func(e map[string]string) { e["METERING_AUDIENCES"] = "" }},
		{"empty actions", func(e map[string]string) { e["METERING_ACTIONS"] = "" }},
		{"shared DSN", func(e map[string]string) { e["METERING_TARIFF_DSN"] = e["METERING_METER_DSN"] }},
		{"plain TCP DSN", func(e map[string]string) {
			e["METERING_METER_DSN"] = "host=localhost dbname=meter user=meter sslmode=disable"
		}},
		{"bad key pair", func(e map[string]string) {
			e["METERING_TLS_KEY_FILE"] = e["METERING_CLIENT_CA_FILE"]
		}},
		{"missing task certificate", func(e map[string]string) { e["METERING_TASK_CERT_FILE"] = "" }},
		{"missing identity origin", func(e map[string]string) { e["METERING_IDENTITY_URL"] = "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := baseEnv(t)
			tc.mutate(env)
			cfg, err := Load(func(k string) string { return env[k] })
			if err == nil || cfg.Candidates.Handoff {
				t.Fatal("incomplete configuration must be rejected")
			}
		})
	}
}
