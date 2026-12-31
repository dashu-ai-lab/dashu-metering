package meterstore

import (
	"context"
	"database/sql"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 隔离库只验证 meter 单库只读投影的 SQL 自洽，不作门禁放行或真实联验证据。
const usageSeedResolution = `INSERT INTO meter.invocation_resolution
    (environment_ref, tenant_id, invocation_id, evidence_ref, evidence_kind,
     billing_certainty, terminal_state, occurred_at)
    VALUES ($1,$2,$3::uuid,$4,$5,$6,$7,$8)`

func usageQueryWindow() application.UsageQuery {
	return application.UsageQuery{Operation: "listUsage",
		FromUTC: "2026-12-01T00:00:00Z", ToUTC: "2026-12-31T00:00:00Z",
		Limit: specconst.DefaultEmployeePage}
}

// 种子只用目标列写入：个人与项目两个账户各有 HOLD／结算分录与一条终态证据。
func usageSeedFacts(t *testing.T, db *sql.DB, store *MeterStore,
	scope application.Scope, invocation string) {
	t.Helper()
	ctx := context.Background()
	personal, project := isoUUID(0x92), isoUUID(0x93)
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		first := isoAccount(personal, "100")
		first.SubjectRef = "employee-1"
		if err := tx.InsertAccount(ctx, first); err != nil {
			return err
		}
		second := isoAccount(project, "100")
		second.SubjectKind, second.SubjectRef = "project", "employee-1"
		if err := tx.InsertAccount(ctx, second); err != nil {
			return err
		}
		inv := isoInvocation(invocation)
		if err := tx.InsertInvocation(ctx, inv); err != nil {
			return err
		}
		if err := tx.InsertScope(ctx, ScopeRow{InvocationID: invocation,
			IdentityRef: "employee-1", ExecutionBindingRef: inv.DispatchID,
			RootTaskRef: "root-1", ApplicablePolicyRef: "cfg-1", AccountHits: `[]`,
			ModelVersionRef: "model-1", ResourceVersionRef: "resource-1",
			ScopeDigest: isoDigest, ScopeSnapshot: finSnapshot,
			ContextKind: specconst.ModeLiveTask}); err != nil {
			return err
		}
		for index, account := range []string{personal, project} {
			hold := isoLedger(isoUUID(byte(0xa0+index)), account, invocation,
				"hold:"+invocation+":"+account, "10", domain.LedgerHold)
			if err := tx.AppendLedger(ctx, hold); err != nil {
				return err
			}
			settle := isoLedger(isoUUID(byte(0xb0+index)), account, invocation,
				"settle:"+invocation+":"+account, "5", domain.LedgerSettle)
			if err := tx.AppendLedger(ctx, settle); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.ExecContext(ctx, usageSeedResolution, scope.Environment, scope.Tenant,
		invocation, "evidence-usage-1", "FINAL_USAGE", "CONFIRMED", "SETTLED",
		isoOccurredAt); err != nil {
		t.Fatal(err)
	}
}

// 同调用多账户分录只返回一行调用事实；终态证据与 UTC 窗口按权威列给出。
func TestUsageProjectionIsolatedUniqueInvocation(t *testing.T) {
	db, store, scope := isoStore(t)
	ctx := context.Background()
	invocation := isoUUID(0x91)
	usageSeedFacts(t, db, store, scope, invocation)
	projection, err := NewUsageProjection(db)
	if err != nil {
		t.Fatal(err)
	}
	query := usageQueryWindow()
	items, more, err := projection.Read(ctx, scope, query, 0)
	if err != nil || more || len(items) != 1 {
		t.Fatalf("items=%+v more=%v err=%v want one row", items, more, err)
	}
	fact := items[0]
	if fact.InvocationID != invocation || fact.Reserved != "20.000000000000" ||
		fact.Settled == nil || *fact.Settled != "10.000000000000" ||
		!fact.TerminalEvidence || fact.AsOfUTC == "" || fact.OccurredAtUTC == "" {
		t.Fatalf("fact=%+v", fact)
	}
	detail, found, err := projection.Detail(ctx, scope, invocation)
	if err != nil || !found || detail.InvocationID != invocation {
		t.Fatalf("detail=%+v found=%v err=%v", detail, found, err)
	}
	for _, tc := range []struct {
		name  string
		scope application.Scope
		query application.UsageQuery
	}{
		{"other tenant", application.Scope{Tenant: isoOtherTenant, Environment: isoEnv}, query},
		{"outside window", scope, application.UsageQuery{Operation: "listUsage",
			FromUTC: "2026-01-01T00:00:00Z", ToUTC: "2026-01-02T00:00:00Z", Limit: 50}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, _, err := projection.Read(ctx, tc.scope, tc.query, 0)
			if err != nil || len(rows) != 0 {
				t.Fatalf("rows=%+v err=%v want empty", rows, err)
			}
		})
	}
	if _, err := NewUsageProjection(nil); err == nil {
		t.Fatal("nil connection must be rejected")
	}
}
