package meterstore

import (
	"context"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
)

// 预检只读投影的隔离用例，只作结构与运行时 SQL 自洽证据，不作放行证据。
func preflightRequest(scope application.Scope) application.BudgetCheck {
	return application.BudgetCheck{
		Tenant: scope.Tenant, Environment: scope.Environment,
		EmployeeID: "employee-1", ProjectID: "project-1", Unit: "amount",
		Groups: []string{}, Estimates: []application.Estimate{{Resource: "model-1", Units: "100"}},
	}
}

func preflightSeed(t *testing.T, store *MeterStore, scope application.Scope) (string, string, string) {
	t.Helper()
	personal, project, invocation := isoUUID(0x31), isoUUID(0x32), isoUUID(0x33)
	err := store.Tx(context.Background(), scope, func(tx *MeterTx) error {
		if err := tx.InsertAccount(context.Background(), isoAccount(personal, "100")); err != nil {
			return err
		}
		row := isoAccount(project, "100.00")
		row.SubjectKind, row.SubjectRef = "project", "project-1"
		if err := tx.InsertAccount(context.Background(), row); err != nil {
			return err
		}
		if err := tx.LockAccounts(context.Background(), []string{personal, project}); err != nil {
			return err
		}
		return tx.InsertInvocation(context.Background(), isoInvocation(invocation))
	})
	if err != nil {
		t.Fatal(err)
	}
	return personal, project, invocation
}

func preflightCoverage(t *testing.T, hold string, mutate func(*application.BudgetCheck)) string {
	t.Helper()
	db, store, scope := isoStore(t)
	personal, project, invocation := preflightSeed(t, store, scope)
	if hold != "" {
		err := store.Tx(context.Background(), scope, func(tx *MeterTx) error {
			for i, account := range []string{personal, project} {
				row := isoLedger([]string{isoUUID(0x41), isoUUID(0x42)}[i], account,
					invocation, "hold-"+account, hold, "HOLD")
				if err := tx.AppendLedger(context.Background(), row); err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	projection, err := NewBudgetProjection(db)
	if err != nil {
		t.Fatal(err)
	}
	req := preflightRequest(scope)
	if mutate != nil {
		mutate(&req)
	}
	status, err := projection.Coverage(context.Background(), scope, req)
	if err != nil {
		t.Fatal(err)
	}
	return status
}

func TestBudgetProjectionCoverage(t *testing.T) {
	for _, tc := range []struct {
		name, hold, want string
		mutate           func(*application.BudgetCheck)
	}{
		{"available", "", application.BudgetAvailable, nil},
		{"fixed point equivalent", "90", application.BudgetAvailable,
			func(r *application.BudgetCheck) { r.Estimates[0].Units = "10.00" }},
		{"insufficient", "90", application.BudgetInsufficient,
			func(r *application.BudgetCheck) { r.Estimates[0].Units = "20" }},
		{"missing project account", "", application.BudgetUnknown,
			func(r *application.BudgetCheck) { r.ProjectID = "project-absent" }},
		{"missing principal account", "", application.BudgetUnknown,
			func(r *application.BudgetCheck) { r.EmployeeID = "emp-absent" }},
		{"missing group account", "", application.BudgetUnknown,
			func(r *application.BudgetCheck) { r.Groups = []string{"group-absent"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := preflightCoverage(t, tc.hold, tc.mutate); got != tc.want {
				t.Fatalf("status=%s want=%s", got, tc.want)
			}
		})
	}
}

// 账本一致性被破坏时只判 UNKNOWN，不修复账本、不归类为数据库不可用。
func TestBudgetProjectionInconsistentLedger(t *testing.T) {
	db, store, scope := isoStore(t)
	personal, _, _ := preflightSeed(t, store, scope)
	other := isoInvocation(isoUUID(0x34))
	other.ReservationID, other.DispatchID = isoUUID(0x35), "dispatch-"+isoUUID(0x34)
	ctx := context.Background()
	err := store.Tx(ctx, scope, func(tx *MeterTx) error {
		if err := tx.InsertInvocation(ctx, other); err != nil {
			return err
		}
		return tx.AppendLedger(ctx, isoLedger(isoUUID(0x43), personal,
			other.InvocationID, "zero-delta", "0", "HOLD"))
	})
	if err != nil {
		t.Fatal(err)
	}
	projection, err := NewBudgetProjection(db)
	if err != nil {
		t.Fatal(err)
	}
	got, err := projection.Coverage(ctx, scope, preflightRequest(scope))
	if err != nil || got != application.BudgetUnknown {
		t.Fatalf("status=%s err=%v", got, err)
	}
}
