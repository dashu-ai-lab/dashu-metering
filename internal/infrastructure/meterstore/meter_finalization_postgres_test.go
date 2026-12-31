package meterstore

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 隔离库终态正／反例只作运行时 SQL 自洽证据，不作门禁放行或真实联验证据。
const (
	finSnapshot = `{"unit":"amount","currency_code":"CNY","bound_units":"10","price_version":"price-v1"}`
	finBound    = "10"
	finEvidence = "receipt-final-1"
	finFence    = "fence-valid-1"
	finAccountA = "11111111-1111-1111-1111-111111111111"
	finAccountB = "22222222-2222-2222-2222-222222222222"

	finLedgerCounts = `SELECT count(*) FILTER (WHERE entry_kind='SETTLEMENT'),
	    count(*) FILTER (WHERE entry_kind='REVERSAL'),
	    count(*) FILTER (WHERE entry_kind='RELEASE'),
	    COALESCE(sum(delta), 0)::text FROM meter.ledger
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid`

	finState = `SELECT reservation_state, admission_state, COALESCE(receipt_ref, ''),
	    locked_tariff_version, price_snapshot::text FROM meter.invocations
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid`

	finFenceState = `SELECT COALESCE(execution_fence_ref, ''), admission_decision
	    FROM meter.invocation_admissions
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid`

	finResolutionCount = `SELECT count(*) FROM meter.invocation_resolution
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3::uuid`

	finSeedFence = `INSERT INTO meter.invocation_resolution
	    (environment_ref, tenant_id, invocation_id, evidence_ref, evidence_kind,
	     final_usage, billing_certainty, terminal_state, conflict_evidence_ref, occurred_at)
	    VALUES ($1,$2,$3,$4,$5,NULL,$6,$7,NULL,$8)`

	finSeedSendIntent = `INSERT INTO meter.invocation_resolution
	    (environment_ref, tenant_id, invocation_id, evidence_ref, evidence_kind,
	     final_usage, billing_certainty, terminal_state, conflict_evidence_ref, occurred_at)
	    VALUES ($1,$2,$3,'send-intent-1','SEND_INTENT',NULL,'CONFIRMED','PENDING',NULL,$4)`
)

// finSeed 按目标列装配有占额的原调用；已准入时同时写入唯一首次发送权。
func finSeed(t *testing.T, store *MeterStore, scope application.Scope,
	invocation string, admitted bool) {
	t.Helper()
	ctx := context.Background()
	ids := []string{finAccountA, finAccountB}
	kinds := []string{"personal", "project"}
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		for index, id := range ids {
			row := isoAccount(id, "100")
			row.SubjectKind = kinds[index]
			if err := tx.InsertAccount(ctx, row); err != nil {
				return err
			}
		}
		inv := isoInvocation(invocation)
		inv.PriceSnapshot = finSnapshot
		inv.ReservationID = isoUUID(0x52)
		if admitted {
			inv.AdmissionState = domain.DispatchAdmitted
		}
		if err := tx.InsertInvocation(ctx, inv); err != nil {
			return err
		}
		scopeRow := ScopeRow{InvocationID: invocation, IdentityRef: "employee-1",
			ExecutionBindingRef: inv.DispatchID, RootTaskRef: "root-1",
			ApplicablePolicyRef: "cfg-1", AccountHits: `[]`, ModelVersionRef: "model-1",
			ResourceVersionRef: "resource-1", ScopeDigest: isoDigest,
			ScopeSnapshot: finSnapshot, ContextKind: specconst.ModeLiveTask}
		if err := tx.InsertScope(ctx, scopeRow); err != nil {
			return err
		}
		for index, id := range ids {
			entry := isoLedger(isoUUID(byte(0x60+index)), id, invocation,
				"hold:"+invocation+":"+id, finBound, domain.LedgerHold)
			if err := tx.AppendLedger(ctx, entry); err != nil {
				return err
			}
		}
		if admitted {
			return tx.InsertAdmission(ctx, AdmissionRow{InvocationID: invocation,
				DispatchID: inv.DispatchID, RequestDigest: isoDigest,
				GrantExpiresAtUTC: isoExpiresAt, Decision: domain.DispatchAdmitted,
				AdmittedAtUTC: isoOccurredAt})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func finUnit(t *testing.T, store *MeterStore) application.MeterStore {
	t.Helper()
	return isoAdmissionUnit(t, store)
}

func finKey(action, original string, scope application.Scope) application.CommandKey {
	return application.CommandKey{Scope: scope, Service: "adapter-1",
		Action: action, Original: original}
}

func finSettlement(invocation, digest, evidence, units, unit,
	version string) application.SettlementFacts {
	return application.SettlementFacts{Invocation: invocation, Digest: digest,
		Evidence: evidence, ActualUnits: units, Unit: unit,
		PriceVersion: version, OccurredAtUTC: isoOccurredAt}
}

func finRelease(invocation, digest, evidence string) application.ReleaseFacts {
	return application.ReleaseFacts{Invocation: invocation, Digest: digest,
		Evidence: evidence, OccurredAtUTC: isoOccurredAt}
}

// finLedger 返回结算、冲减、释放行数与账户定点差额合计。
func finLedger(t *testing.T, db *sql.DB, invocation string) (int, int, int, string) {
	t.Helper()
	var settled, reversed, released int
	var sum string
	err := db.QueryRow(finLedgerCounts, isoEnv, isoTenant, invocation).Scan(
		&settled, &reversed, &released, &sum)
	if err != nil {
		t.Fatal(err)
	}
	return settled, reversed, released, sum
}

func finView(t *testing.T, db *sql.DB, invocation string) finalState {
	t.Helper()
	out := finalState{}
	err := db.QueryRow(finState, isoEnv, isoTenant, invocation).Scan(&out.State,
		&out.Dispatch, &out.Receipt, &out.Version, &out.Snapshot)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// finCause 只在失败断言中展开可诊断原因链，不进入响应信封或日志正文。
func finCause(err error) string {
	out := ""
	for cause := errors.Unwrap(err); cause != nil; cause = errors.Unwrap(cause) {
		out += cause.Error() + " | "
	}
	return out
}

// finSnapshotIntact 按字段语义核对不可变锁价快照，不与 jsonb 的显示文本比较。
func finSnapshotIntact(view finalState) bool {
	snapshot, err := lockedFacts(view)
	return err == nil && view.Version == "price-v1" && snapshot.Unit == "amount" &&
		snapshot.CurrencyCode == "CNY" && snapshot.PriceVersion == "price-v1" &&
		snapshot.BoundUnits == finBound
}

func finResolutionRows(t *testing.T, db *sql.DB, invocation string) int {
	t.Helper()
	var count int
	if err := db.QueryRow(finResolutionCount, isoEnv, isoTenant, invocation).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestMeterFinalizationIsolatedPostgres(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *sql.DB, *MeterStore, application.MeterStore, application.Scope)
	}{
		{"原锁价结算与重复证据不双计", finSettleOnce},
		{"可信超上界实耗如实入账并阻断新准入", finSettleOverBound},
		{"费率换代与分项不全保留全额占额", finIncompleteEvidence},
		{"冲突证据隔离升级并冻结新准入", finConflictEscalation},
		{"未准入本域围栏释放与迟到准入拒绝", finLocalFenceRelease},
		{"已准入权威围栏释放与过期不释放", finAdmittedFenceRelease},
		{"发送意图不充当未发证据", finSendIntentRefusal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, store, scope := isoStore(t)
			tc.run(t, db, store, finUnit(t, store), scope)
		})
	}
}

// 结算沿原锁价一次闭合，重复同一有效证据（换键或同键重放）不新增分录。
func finSettleOnce(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	ctx := context.Background()
	invocation := isoUUID(0x53)
	finSeed(t, store, scope, invocation, true)
	facts := finSettlement(invocation, isoDigest, finEvidence, "12", "amount", "price-v1")
	first, err := application.SettleInvocation(ctx, unit, scope,
		finKey("usage.settle", "key-final-1", scope), facts)
	if err != nil || first.StatusCode != specconst.StatusOK || first.Conflict {
		t.Fatalf("first status=%d conflict=%v err=%v", first.StatusCode, first.Conflict, err)
	}
	settled, reversed, released, sum := finLedger(t, db, invocation)
	if settled != 2 || reversed != 2 || released != 0 || !domain.EqualDecimal(sum, "24") {
		t.Fatalf("settled=%d reversed=%d released=%d sum=%s", settled, reversed, released, sum)
	}
	view := finView(t, db, invocation)
	if view.State != domain.StateSettled || view.Dispatch != domain.DispatchAdmitted ||
		view.Receipt != finEvidence || view.Version != "price-v1" || !finSnapshotIntact(view) {
		t.Fatalf("view=%+v", view)
	}
	for _, key := range []string{"key-final-1", "key-final-2"} {
		_, err = application.SettleInvocation(ctx, unit, scope,
			finKey("usage.settle", key, scope), facts)
		if err != nil {
			t.Fatalf("repeat key=%s: %v", key, err)
		}
	}
	settled, reversed, released, sum = finLedger(t, db, invocation)
	if settled != 2 || reversed != 2 || released != 0 || !domain.EqualDecimal(sum, "24") ||
		finResolutionRows(t, db, invocation) != 1 {
		t.Fatalf("replay settled=%d reversed=%d sum=%s", settled, reversed, sum)
	}
	projection, err := NewBudgetProjection(db)
	if err != nil {
		t.Fatal(err)
	}
	req := application.BudgetCheck{Tenant: scope.Tenant, Environment: scope.Environment,
		EmployeeID: "employee-1", Unit: "amount",
		Estimates: []application.Estimate{{Resource: "model-1", Units: "88"}}}
	status, err := projection.Coverage(ctx, scope, req)
	if err != nil || status != application.BudgetAvailable {
		t.Fatalf("coverage=%s err=%v", status, err)
	}
	req.Estimates[0].Units = "89"
	status, err = projection.Coverage(ctx, scope, req)
	if err != nil || status != application.BudgetInsufficient {
		t.Fatalf("over-bound coverage=%s err=%v", status, err)
	}
}

// 可信实耗超出原上界时按真实值入账，受影响账户的新准入由硬额度条件更新阻断。
func finSettleOverBound(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	ctx := context.Background()
	invocation := isoUUID(0x54)
	finSeed(t, store, scope, invocation, true)
	facts := finSettlement(invocation, isoDigest, finEvidence, "120", "amount", "price-v1")
	if _, err := application.SettleInvocation(ctx, unit, scope,
		finKey("usage.settle", "key-over-1", scope), facts); err != nil {
		t.Fatal(err)
	}
	_, _, _, sum := finLedger(t, db, invocation)
	if !domain.EqualDecimal(sum, "240") || finView(t, db, invocation).State != domain.StateSettled {
		t.Fatalf("sum=%s state=%s", sum, finView(t, db, invocation).State)
	}
	next := isoUUID(0x55)
	_, err := application.MergeAdmission(ctx, unit, scope, isoAdmissionKey("key-over-2"),
		isoAdmissionFacts(next, "dispatch-over-1", isoDigest, finBound))
	// 种子含个人与项目两类账户，按实际耗尽的项目主体返回已登记 429003。
	if !errors.Is(err, application.ErrProjectQuotaExhausted) {
		t.Fatalf("err=%v want project quota exhausted", err)
	}
	if got := isoCounts(t, db, next); got[0] != 0 || got[3] != 0 {
		t.Fatalf("over-bound admission produced facts: %v", got)
	}
}

// 费率换代、单位不符、分项缺失与未准入结算都保留全额占额，不改锁价快照。
func finIncompleteEvidence(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	ctx := context.Background()
	invocation := isoUUID(0x56)
	finSeed(t, store, scope, invocation, true)
	for _, tc := range []struct {
		name, evidence, units, unit, version string
	}{
		{"费率换代", finEvidence, "12", "amount", "price-v2"},
		{"单位不符", finEvidence, "12", "TOKEN", "price-v1"},
		{"分项缺失", finEvidence, "", "amount", "price-v1"},
		{"证据缺失", "", "12", "amount", "price-v1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			facts := finSettlement(invocation, isoDigest, tc.evidence, tc.units,
				tc.unit, tc.version)
			_, err := application.SettleInvocation(ctx, unit, scope,
				finKey("usage.settle", "key-incomplete-"+tc.name, scope), facts)
			if !errors.Is(err, application.ErrEvidenceIncomplete) {
				t.Fatalf("err=%v want incomplete evidence", err)
			}
		})
	}
	_, _, _, sum := finLedger(t, db, invocation)
	view := finView(t, db, invocation)
	if !domain.EqualDecimal(sum, "20") || view.State != domain.StateReserved ||
		view.Version != "price-v1" || !finSnapshotIntact(view) ||
		finResolutionRows(t, db, invocation) != 0 {
		t.Fatalf("sum=%s view=%+v resolutions=%d", sum, view,
			finResolutionRows(t, db, invocation))
	}
}

// 相反证据持久隔离升级、冻结受影响账户，终态与账本均不覆写。
func finConflictEscalation(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	ctx := context.Background()
	invocation := isoUUID(0x57)
	finSeed(t, store, scope, invocation, true)
	if _, err := application.SettleInvocation(ctx, unit, scope,
		finKey("usage.settle", "key-conflict-1", scope),
		finSettlement(invocation, isoDigest, finEvidence, "12", "amount", "price-v1")); err != nil {
		t.Fatal(err)
	}
	late := finSettlement(invocation, isoOtherDigest, "receipt-late-1", "99", "amount", "price-v1")
	_, err := application.SettleInvocation(ctx, unit, scope,
		finKey("usage.settle", "key-conflict-2", scope), late)
	if !errors.Is(err, application.ErrAdmissionConflict) {
		t.Fatalf("err=%v want conflict escalation", err)
	}
	settled, reversed, _, sum := finLedger(t, db, invocation)
	if settled != 2 || reversed != 2 || !domain.EqualDecimal(sum, "24") ||
		finResolutionRows(t, db, invocation) != 2 {
		t.Fatalf("settled=%d reversed=%d sum=%s", settled, reversed, sum)
	}
	next := isoUUID(0x58)
	_, err = application.MergeAdmission(ctx, unit, scope, isoAdmissionKey("key-conflict-3"),
		isoAdmissionFacts(next, "dispatch-conflict-1", isoDigest, finBound))
	if !errors.Is(err, application.ErrAccountFrozen) {
		t.Fatalf("err=%v want frozen account", err)
	}
}

// 未准入且有占额时由本域原子建立围栏；此后迟到准入、重放与换键都不得获得发送权。
func finLocalFenceRelease(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	ctx := context.Background()
	invocation := isoUUID(0x59)
	finSeed(t, store, scope, invocation, false)
	out, err := application.ReleaseInvocation(ctx, unit, scope,
		finKey("usage.release", "key-rel-1", scope), finRelease(invocation, isoDigest, ""))
	if err != nil || out.Conflict || out.StatusCode != specconst.StatusOK {
		t.Fatalf("status=%d conflict=%v err=%v cause=%s", out.StatusCode, out.Conflict, err, finCause(err))
	}
	_, _, released, sum := finLedger(t, db, invocation)
	view := finView(t, db, invocation)
	ref := application.LocalFenceRef(invocation)
	if released != 2 || !domain.EqualDecimal(sum, "0") ||
		view.State != domain.StateReleased || view.Dispatch != domain.DispatchFenced ||
		view.Receipt != ref || finResolutionRows(t, db, invocation) != 1 {
		t.Fatalf("released=%d sum=%s view=%+v", released, sum, view)
	}
	var fence, decision string
	if err = db.QueryRow(finFenceState, isoEnv, isoTenant, invocation).Scan(
		&fence, &decision); err != nil || fence != ref || decision != domain.DispatchFenced {
		t.Fatalf("fence=%s decision=%s err=%v", fence, decision, err)
	}
	_, err = application.MergeAdmission(ctx, unit, scope, isoAdmissionKey("key-rel-2"),
		isoAdmissionFacts(invocation, "dispatch-rel-2", isoDigest, finBound))
	if !errors.Is(err, application.ErrAdmissionConflict) {
		t.Fatalf("late admission err=%v cause=%s", err, finCause(err))
	}
	_, err = application.ReleaseInvocation(ctx, unit, scope,
		finKey("usage.release", "key-rel-3", scope),
		finRelease(invocation, isoOtherDigest, ""))
	if !errors.Is(err, application.ErrAdmissionConflict) {
		t.Fatalf("changed key release err=%v", err)
	}
	if _, _, released, sum = finLedger(t, db, invocation); released != 2 ||
		!domain.EqualDecimal(sum, "0") {
		t.Fatalf("second release released=%d sum=%s", released, sum)
	}
}

// 已准入必须持网关权威持久未发围栏；许可过期或自报证据都不充当未发证据。
func finAdmittedFenceRelease(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	ctx := context.Background()
	invocation := isoUUID(0x5a)
	finSeed(t, store, scope, invocation, true)
	_, err := application.ReleaseInvocation(ctx, unit, scope,
		finKey("usage.release", "key-fence-1", scope),
		finRelease(invocation, isoDigest, finFence))
	if !errors.Is(err, application.ErrEvidenceIncomplete) {
		t.Fatalf("expired grant without fence err=%v", err)
	}
	_, err = application.ReleaseInvocation(ctx, unit, scope,
		finKey("usage.release", "key-fence-2", scope),
		finRelease(invocation, isoDigest, ""))
	if !errors.Is(err, application.ErrEvidenceIncomplete) {
		t.Fatalf("missing fence err=%v", err)
	}
	if _, _, _, sum := finLedger(t, db, invocation); !domain.EqualDecimal(sum, "20") ||
		finView(t, db, invocation).State != domain.StateReserved {
		t.Fatalf("sum=%s state=%s", sum, finView(t, db, invocation).State)
	}
	if _, err = db.Exec(finSeedFence, isoEnv, isoTenant, invocation, finFence,
		kindNoSendFence, certaintyConfirmed, terminalPending, isoOccurredAt); err != nil {
		t.Fatal(err)
	}
	out, err := application.ReleaseInvocation(ctx, unit, scope,
		finKey("usage.release", "key-fence-3", scope),
		finRelease(invocation, isoOtherDigest, finFence))
	if err != nil || out.Conflict || out.StatusCode != specconst.StatusOK {
		t.Fatalf("status=%d conflict=%v err=%v cause=%s", out.StatusCode, out.Conflict, err, finCause(err))
	}
	_, _, released, sum := finLedger(t, db, invocation)
	view := finView(t, db, invocation)
	if released != 2 || !domain.EqualDecimal(sum, "0") ||
		view.State != domain.StateReleased || view.Dispatch != domain.DispatchFenced ||
		view.Receipt != finFence {
		t.Fatalf("released=%d sum=%s view=%+v", released, sum, view)
	}
	var fence, terminal, decision string
	const finConsumed = `SELECT COALESCE((SELECT a.execution_fence_ref FROM
	    meter.invocation_admissions a WHERE a.environment_ref=$1 AND a.tenant_id=$2
	      AND a.invocation_id=$3::uuid), ''), r.terminal_state,
	    COALESCE(r.recovery_decision_ref, '') FROM meter.invocation_resolution r
	    WHERE r.environment_ref=$1 AND r.tenant_id=$2 AND r.invocation_id=$3::uuid
	      AND r.evidence_ref=$4`
	if err = db.QueryRow(finConsumed, isoEnv, isoTenant, invocation, finFence).Scan(
		&fence, &terminal, &decision); err != nil {
		t.Fatal(err)
	}
	if fence != finFence || terminal != terminalReleased || decision == "" {
		t.Fatalf("fence=%s terminal=%s decision=%s", fence, terminal, decision)
	}
}

// 已进入可能发包阶段时，即便有围栏登记，也保留全额占额并进入对账。
func finSendIntentRefusal(t *testing.T, db *sql.DB, store *MeterStore,
	unit application.MeterStore, scope application.Scope) {
	ctx := context.Background()
	invocation := isoUUID(0x5b)
	finSeed(t, store, scope, invocation, true)
	if _, err := db.Exec(finSeedFence, isoEnv, isoTenant, invocation, finFence,
		kindNoSendFence, certaintyConfirmed, terminalPending, isoOccurredAt); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(finSeedSendIntent, isoEnv, isoTenant, invocation,
		isoOccurredAt); err != nil {
		t.Fatal(err)
	}
	_, err := application.ReleaseInvocation(ctx, unit, scope,
		finKey("usage.release", "key-intent-1", scope),
		finRelease(invocation, isoDigest, finFence))
	if !errors.Is(err, application.ErrEvidenceIncomplete) {
		t.Fatalf("err=%v want incomplete evidence", err)
	}
	if _, _, released, sum := finLedger(t, db, invocation); released != 0 ||
		!domain.EqualDecimal(sum, "20") ||
		finView(t, db, invocation).State != domain.StateReserved {
		t.Fatalf("released=%d sum=%s state=%s", released, sum,
			finView(t, db, invocation).State)
	}
}
