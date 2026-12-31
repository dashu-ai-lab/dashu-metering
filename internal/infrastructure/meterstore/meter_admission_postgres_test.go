package meterstore

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

const isoOtherDigest = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

const isoForceFenced = `UPDATE meter.invocations SET admission_state='FENCED'
    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid`

// 隔离库逐表计数；缺显式 DSN 即由 isoStore 跳过，不作门禁放行证据。
const isoAdmissionCounts = `SELECT
    (SELECT count(*) FROM meter.invocations
      WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid),
    (SELECT count(*) FROM meter.invocation_scope
      WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid),
    (SELECT count(*) FROM meter.invocation_admissions
      WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid),
    (SELECT count(*) FROM meter.ledger
      WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid
        AND entry_kind='HOLD'),
    (SELECT count(*) FROM meter.reservation_commands
      WHERE environment_ref=$1 AND tenant_id=$2)`

func isoAdmissionKey(original string) application.CommandKey {
	return application.CommandKey{Scope: application.Scope{Tenant: isoTenant,
		Environment: isoEnv}, Service: "gateway-1",
		Action: "meter:reserve-and-admit", Original: original}
}

func isoAdmissionFacts(invocation, dispatch, digest, bound string) application.AdmissionFacts {
	return application.AdmissionFacts{
		Invocation: invocation, Dispatch: dispatch, Digest: digest,
		ScopeKey: "employee-1", PriceVersion: "price-v1",
		PriceSnapshot: `{"unit":"amount","currency_code":"CNY","bound_units":"` + bound + `"}`,
		BoundUnits:    bound, GrantExpiresAtUTC: isoExpiresAt,
		NextCheckAtUTC: isoExpiresAt, OccurredAtUTC: isoOccurredAt,
		IdentityRef: "employee-1", ExecutionBindingRef: dispatch, RootTaskRef: "root-1",
		ApplicablePolicyRef: "policy-1", ModelRef: "model-1",
		ResourceVersionRef: "resource-1",
	}
}

// 账户命中由事务内按 subject_ref 重新计算；不同 subject_kind 避免业务唯一键冲突。
func isoSeedAdmissionAccounts(t *testing.T, store *MeterStore, scope application.Scope,
	ids ...string) {
	t.Helper()
	kinds := []string{"personal", "project", "organization"}
	err := store.Tx(context.Background(), scope, func(tx *MeterTx) error {
		for index, id := range ids {
			row := isoAccount(id, "100")
			row.SubjectRef = "employee-1"
			row.SubjectKind = kinds[index]
			if err := tx.InsertAccount(context.Background(), row); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func isoAdmissionUnit(t *testing.T, store *MeterStore) application.MeterStore {
	t.Helper()
	unit, err := NewMeterUnitOfWork(store)
	if err != nil {
		t.Fatal(err)
	}
	return unit
}

func isoCounts(t *testing.T, db *sql.DB, invocation string) [5]int {
	t.Helper()
	var out [5]int
	err := db.QueryRow(isoAdmissionCounts, isoEnv, isoTenant, invocation).Scan(
		&out[0], &out[1], &out[2], &out[3], &out[4])
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMeterAdmissionIsolatedPostgres(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *sql.DB, *MeterStore, application.MeterStore, application.Scope)
	}{
		{"首次提交与同键重放", isoAdmissionFirstAndReplay},
		{"额度不足无部分预占", isoAdmissionInsufficient},
		{"个人与项目同时不足", isoAdmissionBothSubjectsShort},
		{"换派发与摘要冲突", isoAdmissionConflict},
		{"并发同键只一次许可", isoAdmissionConcurrent},
		{"响应丢失后原键读回", isoAdmissionReadBack},
		{"非法状态组合失败关闭", isoAdmissionBadStatePair},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, store, scope := isoStore(t)
			tc.run(t, db, store, isoAdmissionUnit(t, store), scope)
		})
	}
}

func isoAdmissionFirstAndReplay(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	accountA, accountB, invocation := isoUUID(0x21), isoUUID(0x22), isoUUID(0x23)
	isoSeedAdmissionAccounts(t, store, scope, accountA, accountB)
	facts := isoAdmissionFacts(invocation, "dispatch-iso-1", isoDigest, "10")
	key := isoAdmissionKey("key-1")
	first, err := application.MergeAdmission(context.Background(), unit, scope, key, facts)
	if err != nil || first.Grant != domain.SendGrantGranted ||
		first.StatusCode != specconst.StatusOK {
		t.Fatalf("first grant=%s status=%d err=%v", first.Grant, first.StatusCode, err)
	}
	if got := isoCounts(t, db, invocation); got != [5]int{1, 1, 1, 2, 1} {
		t.Fatalf("first counts=%v", got)
	}
	replay, err := application.MergeAdmission(context.Background(), unit, scope, key, facts)
	if err != nil || replay.Grant != domain.SendGrantReplay ||
		string(replay.Body) != string(first.Body) {
		t.Fatalf("replay grant=%s body=%s err=%v", replay.Grant, replay.Body, err)
	}
	if got := isoCounts(t, db, invocation); got != [5]int{1, 1, 1, 2, 1} {
		t.Fatalf("replay counts=%v", got)
	}
}

func isoAdmissionInsufficient(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	account, invocation := isoUUID(0x24), isoUUID(0x25)
	isoSeedAdmissionAccounts(t, store, scope, account)
	facts := isoAdmissionFacts(invocation, "dispatch-iso-2", isoDigest, "1000")
	_, err := application.MergeAdmission(context.Background(), unit, scope,
		isoAdmissionKey("key-2"), facts)
	if !errors.Is(err, application.ErrQuotaExhausted) {
		t.Fatalf("err=%v want quota exhausted", err)
	}
	if got := isoCounts(t, db, invocation); got != [5]int{0, 0, 0, 0, 0} {
		t.Fatalf("insufficient counts=%v", got)
	}
}

// 个人与项目同时不足时按项目主体返回 429003，不换账户、不重试、不写部分 HOLD。
func isoAdmissionBothSubjectsShort(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	personal, project, invocation := isoUUID(0x2e), isoUUID(0x2f), isoUUID(0x30)
	isoSeedAdmissionAccounts(t, store, scope, personal, project)
	_, err := application.MergeAdmission(context.Background(), unit, scope,
		isoAdmissionKey("key-both-short"), isoAdmissionFacts(invocation,
			"dispatch-both-short", isoDigest, "1000"))
	if !errors.Is(err, application.ErrProjectQuotaExhausted) {
		t.Fatalf("err=%v want project quota exhausted", err)
	}
	code, _ := application.Describe(err)
	if code != specconst.CodeProjectQuota || specconst.StatusOf(code) != specconst.StatusTooMany {
		t.Fatalf("code=%d want=%d", code, specconst.CodeProjectQuota)
	}
	if got := isoCounts(t, db, invocation); got != [5]int{0, 0, 0, 0, 0} {
		t.Fatalf("both-short counts=%v want no partial hold", got)
	}
}

func isoAdmissionConflict(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	account, invocation := isoUUID(0x26), isoUUID(0x27)
	isoSeedAdmissionAccounts(t, store, scope, account)
	facts := isoAdmissionFacts(invocation, "dispatch-iso-3", isoDigest, "10")
	if _, err := application.MergeAdmission(context.Background(), unit, scope,
		isoAdmissionKey("key-3"), facts); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ key, dispatch, digest string }{
		{"key-4", "dispatch-iso-4", isoDigest},
		{"key-5", "dispatch-iso-3", isoOtherDigest},
	} {
		_, err := application.MergeAdmission(context.Background(), unit, scope,
			isoAdmissionKey(tc.key), isoAdmissionFacts(invocation, tc.dispatch, tc.digest, "10"))
		if !errors.Is(err, application.ErrAdmissionConflict) {
			t.Fatalf("err=%v want admission conflict", err)
		}
		if got := isoCounts(t, db, invocation); got != [5]int{1, 1, 1, 1, 1} {
			t.Fatalf("conflict counts=%v", got)
		}
	}
}

// 响应丢失后按原键重试与只读回查都必须返回原状态轴与全额占额，不推断零实耗。
func isoAdmissionReadBack(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	account, invocation := isoUUID(0x2b), isoUUID(0x2c)
	isoSeedAdmissionAccounts(t, store, scope, account)
	facts := isoAdmissionFacts(invocation, "dispatch-iso-6", isoDigest, "10")
	key := isoAdmissionKey("key-7")
	first, err := application.MergeAdmission(context.Background(), unit, scope, key, facts)
	if err != nil {
		t.Fatal(err)
	}
	retry, err := application.MergeAdmission(context.Background(), unit, scope, key, facts)
	if err != nil || retry.Grant != domain.SendGrantReplay ||
		string(retry.Body) != string(first.Body) {
		t.Fatalf("retry grant=%s err=%v", retry.Grant, err)
	}
	view, found, err := application.ReadReservation(context.Background(), unit, scope, invocation)
	if err != nil || !found || view.State != domain.StateReserved ||
		view.DispatchState != domain.DispatchAdmitted || view.NextCheckAtUTC == "" ||
		!domain.EqualDecimal(view.BoundUnits, view.HeldUnits) {
		t.Fatalf("view=%+v found=%v err=%v", view, found, err)
	}
	if got := isoCounts(t, db, invocation); got != [5]int{1, 1, 1, 1, 1} {
		t.Fatalf("read back counts=%v", got)
	}
}

// FENCED 与 RESERVED 同时出现必须由读回门禁拒绝，不返回中间态或零实耗。
func isoAdmissionBadStatePair(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	account, invocation := isoUUID(0x2d), isoUUID(0x2e)
	isoSeedAdmissionAccounts(t, store, scope, account)
	facts := isoAdmissionFacts(invocation, "dispatch-iso-7", isoDigest, "10")
	if _, err := application.MergeAdmission(context.Background(), unit, scope,
		isoAdmissionKey("key-8"), facts); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(isoForceFenced, isoEnv, isoTenant, invocation); err != nil {
		t.Fatal(err)
	}
	_, found, err := application.ReadReservation(context.Background(), unit, scope, invocation)
	if !errors.Is(err, application.ErrReservationInconsistent) || found {
		t.Fatalf("found=%v err=%v want inconsistent pair", found, err)
	}
}

func isoAdmissionConcurrent(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	const workers = 4
	accountA, accountB, invocation := isoUUID(0x28), isoUUID(0x29), isoUUID(0x2a)
	isoSeedAdmissionAccounts(t, store, scope, accountA, accountB)
	facts := isoAdmissionFacts(invocation, "dispatch-iso-5", isoDigest, "10")
	key := isoAdmissionKey("key-6")
	outcomes := make([]application.AdmissionOutcome, workers)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for index := range outcomes {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			outcomes[i], errs[i] = application.MergeAdmission(context.Background(),
				unit, scope, key, facts)
		}(index)
	}
	wg.Wait()
	granted := 0
	for index := range outcomes {
		if errs[index] != nil {
			t.Fatalf("worker %d: %v", index, errs[index])
		}
		if len(outcomes[index].Body) == 0 ||
			string(outcomes[index].Body) != string(outcomes[0].Body) {
			t.Fatalf("worker %d receipt=%s first=%s", index,
				outcomes[index].Body, outcomes[0].Body)
		}
		if outcomes[index].Grant == domain.SendGrantGranted {
			granted++
		} else if outcomes[index].Grant != domain.SendGrantReplay {
			t.Fatalf("worker %d grant=%s", index, outcomes[index].Grant)
		}
	}
	if granted != 1 {
		t.Fatalf("granted=%d want 1", granted)
	}
	if got := isoCounts(t, db, invocation); got != [5]int{1, 1, 1, 2, 1} {
		t.Fatalf("concurrent counts=%v", got)
	}
}
