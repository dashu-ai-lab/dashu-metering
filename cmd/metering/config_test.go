package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/dbconn"
	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/meterstore"
	"github.com/dashu-ai-lab/dashu-metering/internal/infrastructure/tariffstore"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

func TestDBTransport(t *testing.T) {
	for _, tc := range []struct {
		name, dsn string
		allowed   bool
	}{
		{"missing", "", false},
		{"unix", "host=/tmp dbname=test user=test sslmode=disable", true},
		{"plain TCP", "host=localhost dbname=test user=test sslmode=disable", false},
		{"unverified TLS", "host=localhost dbname=test user=test sslmode=require", false},
		{"mixed fallback", "host=/tmp,localhost dbname=test user=test sslmode=disable", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, err := dbconn.OpenDB(tc.dsn)
			if (err == nil) != tc.allowed {
				t.Fatalf("transport validation: %v", err)
			}
			if db != nil {
				_ = db.Close()
			}
		})
	}
}

func TestMountRequiresRegularFile(t *testing.T) {
	dir := t.TempDir()
	file, fifo := filepath.Join(dir, "file"), filepath.Join(dir, "pipe")
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, path string
		allowed    bool
	}{
		{"file", file, true}, {"directory", dir, false}, {"FIFO", fifo, false}, {"relative", "file", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := mount(func(string) string { return tc.path }, "FIXTURE")
			if (err == nil) != tc.allowed || (tc.allowed && string(b) != "fixture") {
				t.Fatalf("unexpected mount result: %v", err)
			}
		})
	}
}

func TestWhitelistRequiresExactActions(t *testing.T) {
	actions := make([]string, 0, len(transport.Operations))
	for _, op := range transport.Operations {
		actions = append(actions, op.Action)
	}
	for _, tc := range []struct {
		name, raw string
		allowed   bool
	}{
		{"exact", join(actions), true},
		{"missing", join(actions[:len(actions)-1]), false},
		{"duplicate", join(actions) + "," + actions[0], false},
		{"unknown", join(actions[:len(actions)-1]) + ",meter:unknown", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := whitelist(tc.raw, actions)
			if (err == nil) != tc.allowed {
				t.Fatalf("whitelist: %v", err)
			}
		})
	}
}

func join(items []string) string {
	out := ""
	for i, item := range items {
		if i > 0 {
			out += ","
		}
		out += item
	}
	return out
}

// 两库所有者或越权角色必须被启动门禁拒绝，不代责任域重授角色或降级放行。
func TestVerifyRolesRejectsOwner(t *testing.T) {
	meterDSN, tariffDSN := os.Getenv("METERING_TEST_POSTGRES_DSN"), os.Getenv("TARIFF_TEST_OWNER_DSN")
	if meterDSN == "" || tariffDSN == "" {
		t.Skip("set METERING_TEST_POSTGRES_DSN and TARIFF_TEST_OWNER_DSN for the role gate")
	}
	meter, err := dbconn.OpenDB(meterDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer meter.Close()
	tariff, err := dbconn.OpenDB(tariffDSN)
	if err != nil {
		t.Fatal(err)
	}
	defer tariff.Close()
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		run  func() error
	}{
		{"meter owner", func() error { return meterstore.CheckMeterReadRole(ctx, meter) }},
		{"tariff owner", func() error { return tariffstore.CheckTariffReadRole(ctx, tariff) }},
		{"startup gate", func() error { return verifyRoles(ctx, meter, tariff) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.run(); !errors.Is(err, dbconn.ErrRoleNotMinimal) {
				t.Fatalf("want %v, got %v", dbconn.ErrRoleNotMinimal, err)
			}
		})
	}
}

func TestCandidateDefaultsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      bool
	}{
		{"missing", "", false}, {"other", "yes", false}, {"explicit", "true", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := flagEnabled(tc.raw); got != tc.want {
				t.Fatalf("flagEnabled(%q)=%v", tc.raw, got)
			}
		})
	}
}
