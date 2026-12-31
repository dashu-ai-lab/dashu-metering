package meterstore

import (
	"context"
	"database/sql"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 隔离库恢复扫描用例只证明持久事实自洽，不声称真实联验或门禁放行。
const (
	recNow   = "2026-12-30T00:00:00Z"
	recNext  = "2026-12-30T00:00:30Z"
	recState = `SELECT reservation_state, COALESCE(next_check_at::text, ''),
	    price_snapshot::text FROM meter.invocations
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid`
	recGrants = `SELECT count(*) FROM meter.invocation_admissions
	    WHERE environment_ref=$1 AND tenant_id=$2`
)

// recEvidence 只给出「证据未完备」，事务外调用次数由用例核对。
type recEvidence struct{ calls int }

func (e *recEvidence) FinalUsage(context.Context, string) (string, bool, error) {
	e.calls++
	return "", false, nil
}

func recFacts(invocation string) application.ReconciliationFacts {
	return application.ReconciliationFacts{Invocation: invocation, Digest: isoDigest,
		NowUTC: recNow, NextCheckUTC: recNext}
}

func recKey(scope application.Scope) application.CommandKey {
	return application.CommandKey{Scope: scope, Service: "adapter-1",
		Action: "usage.reconcile", Original: "key-reconcile-1"}
}

func recView(t *testing.T, db *sql.DB, invocation string) (string, string, string) {
	t.Helper()
	var state, next, snapshot string
	if err := db.QueryRow(recState, isoEnv, isoTenant, invocation).Scan(
		&state, &next, &snapshot); err != nil {
		t.Fatal(err)
	}
	return state, next, snapshot
}

func recGrantCount(t *testing.T, db *sql.DB) int {
	t.Helper()
	var count int
	if err := db.QueryRow(recGrants, isoEnv, isoTenant).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func recHasDue(t *testing.T, scanner application.RecoveryScanner,
	scope application.Scope, invocation string) bool {
	t.Helper()
	ids, err := scanner.Due(context.Background(), scope, recNow)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		if id == invocation {
			return true
		}
	}
	return false
}

func TestMeterRecoveryIsolatedPostgres(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *sql.DB, *MeterStore, application.MeterStore, application.Scope)
	}{
		{"到点扫描与持久退避", recScanAndPostpone},
		{"重启后按原事实继续查证", recRestartLookup},
		{"终态不进入恢复扫描", recTerminalExcluded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, store, scope := isoStore(t)
			tc.run(t, db, store, finUnit(t, store), scope)
		})
	}
}

// 到点扫描后只写 RECONCILING 与下次查证时点，原占额与发送权不变。
func recScanAndPostpone(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	invocation := isoUUID(0x61)
	finSeed(t, store, scope, invocation, true)
	scanner, err := NewRecoveryScanner(db)
	if err != nil {
		t.Fatal(err)
	}
	if !recHasDue(t, scanner, scope, invocation) {
		t.Fatal("due invocation missing from recovery scan")
	}
	evidence := &recEvidence{}
	out, err := application.ReconcileInvocation(context.Background(), unit, scope,
		recKey(scope), recFacts(invocation), evidence, scanner)
	if err != nil || out.StatusCode != specconst.StatusOK || evidence.calls != 1 {
		t.Fatalf("status=%d evidence=%d err=%v", out.StatusCode, evidence.calls, err)
	}
	state, next, _ := recView(t, db, invocation)
	if state != domain.StateReconciling || next == "" || recHasDue(t, scanner, scope, invocation) {
		t.Fatalf("state=%s next=%s still due", state, next)
	}
	_, _, _, sum := finLedger(t, db, invocation)
	if !domain.EqualDecimal(sum, "20") || recGrantCount(t, db) != 1 {
		t.Fatalf("sum=%s grants=%d", sum, recGrantCount(t, db))
	}
}

// 重启后新装配的扫描与读回端口仍按原调用、原账户、原锁价与持久时点查证。
func recRestartLookup(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	invocation := isoUUID(0x62)
	finSeed(t, store, scope, invocation, true)
	restarted, err := NewRecoveryScanner(db)
	if err != nil {
		t.Fatal(err)
	}
	if !recHasDue(t, restarted, scope, invocation) {
		t.Fatal("restart lost the due invocation")
	}
	view, found, err := application.ReadReservation(context.Background(), unit, scope, invocation)
	if err != nil || !found || view.State != domain.StateReserved ||
		view.DispatchState != domain.DispatchAdmitted ||
		!domain.EqualDecimal(view.BoundUnits, view.HeldUnits) || view.NextCheckAtUTC == "" {
		t.Fatalf("view=%+v found=%v err=%v", view, found, err)
	}
	snapshot, err := lockedFacts(finalState{Snapshot: view.PriceSnapshot})
	if err != nil || snapshot.Unit != "amount" || snapshot.BoundUnits != finBound ||
		snapshot.PriceVersion != "price-v1" || recGrantCount(t, db) != 1 {
		t.Fatalf("snapshot=%+v grants=%d err=%v", snapshot, recGrantCount(t, db), err)
	}
}

// 已结算终态不进入恢复扫描，也不改写已提交终态或补发许可。
func recTerminalExcluded(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	ctx := context.Background()
	invocation := isoUUID(0x63)
	finSeed(t, store, scope, invocation, true)
	if _, err := application.SettleInvocation(ctx, unit, scope,
		finKey("usage.settle", "key-rec-1", scope),
		finSettlement(invocation, isoDigest, finEvidence, "12", "amount", "price-v1")); err != nil {
		t.Fatal(err)
	}
	scanner, err := NewRecoveryScanner(db)
	if err != nil {
		t.Fatal(err)
	}
	if recHasDue(t, scanner, scope, invocation) {
		t.Fatal("settled invocation returned by recovery scan")
	}
	state, next, _ := recView(t, db, invocation)
	if state != domain.StateSettled || next != "" || recGrantCount(t, db) != 1 {
		t.Fatalf("state=%s next=%s grants=%d", state, next, recGrantCount(t, db))
	}
}
