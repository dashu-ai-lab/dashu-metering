package metering

import (
	"context"
	"database/sql"
	"errors"
	"testing"
)

func TestBudgetEstimateValidation(t *testing.T) {
	q := TaskBudgetQuery{Tenant: "tenant", Environment: "test", Employee: "employee", Unit: "TOKEN", Groups: []string{}, Estimates: []BudgetEstimate{{"resource", "0.00000001"}}}
	if !q.valid() {
		t.Fatal("valid estimate rejected")
	}
	for _, units := range []string{"0", "0.00000000", "-1", "1e9", "1.000000001", "10000000000000000"} {
		bad := q
		bad.Estimates = []BudgetEstimate{{"resource", units}}
		if status, err := (PostgresReservations{}).CheckTaskBudget(context.Background(), bad); status != BudgetUnknown || !errors.Is(err, Invalid) {
			t.Fatalf("accepted %q: %s %v", units, status, err)
		}
	}
	q.Groups = nil
	if q.valid() {
		t.Fatal("unknown membership accepted")
	}
}

func TestPostgresTaskBudgetProjection(t *testing.T) {
	ctx, a, b := postgresMeteringFixture(t)
	command := pgTaskCommand(t, ctx, a, "budget-test")
	r := PostgresReservations{DB: b}
	q := TaskBudgetQuery{Tenant: command.Principal.Tenant, Environment: "test", Employee: "employee", Project: "project", Unit: "TOKEN", Groups: []string{}, Estimates: []BudgetEstimate{{"resource", "80"}}}
	check := func(q TaskBudgetQuery, want TaskBudgetStatus) {
		t.Helper()
		got, err := r.CheckTaskBudget(ctx, q)
		if err != nil || got != want {
			t.Fatalf("budget %s != %s: %v", got, want, err)
		}
	}
	check(q, BudgetAvailable)
	q.Estimates[0].Units = "80.00000001"
	check(q, BudgetInsufficient)
	q.Estimates[0].Units = "30"
	wrong := q
	wrong.Employee = "another"
	check(wrong, BudgetUnknown)
	wrong = q
	wrong.Environment = "another"
	check(wrong, BudgetUnknown)
	wrong = q
	wrong.Project = "another"
	check(wrong, BudgetUnknown)
	wrong = q
	wrong.Tenant = "another"
	check(wrong, BudgetUnknown)
	pgBalances(t, ctx, b, q.Tenant, 0, 0)
	// The same shared accounts cover both model and tool estimates. The projection
	// must add their costs, not independently compare each with the same balance.
	pgTenantTx(t, ctx, a, q.Tenant, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE meter.accounts SET resource_ref=NULL WHERE tenant_id=$1`, q.Tenant)
		return err
	})
	q.Estimates = []BudgetEstimate{{"resource", "40"}, {"tool", "40.00000001"}}
	check(q, BudgetInsufficient)
	q.Estimates[1].Units = "40"
	check(q, BudgetAvailable)
	if _, err := (PostgresReservations{DB: a}).ReserveTask(ctx, command); err != nil {
		t.Fatal(err)
	}
	q.Estimates = []BudgetEstimate{{"resource", "15"}, {"tool", "15"}}
	check(q, BudgetAvailable)
	q.Estimates[1].Units = "15.00000001"
	check(q, BudgetInsufficient)
	pgBalances(t, ctx, b, q.Tenant, 50, 0)
	// Only verified groups in the current environment and billing period apply.
	pgTenantTx(t, ctx, a, q.Tenant, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO meter.accounts(tenant_id,scope_kind,scope_ref,environment_ref,period_start,period_end,unit,hard_limit) VALUES
		 ($1,'GROUP','group-a','test',now()-interval '1 hour',now()+interval '1 hour','TOKEN',10),
		 ($1,'GROUP','group-a','other',now()-interval '1 hour',now()+interval '1 hour','TOKEN',0),
		 ($1,'GROUP','group-a','test',now()-interval '3 hours',now()-interval '2 hours','TOKEN',0)`, q.Tenant)
		return err
	})
	q.Estimates = []BudgetEstimate{{"resource", "15"}}
	check(q, BudgetAvailable)
	q.Groups = []string{"group-a"}
	check(q, BudgetInsufficient)
	q.Estimates[0].Units = "10"
	check(q, BudgetAvailable)
	pgTenantTx(t, ctx, a, q.Tenant, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE meter.accounts SET enabled=false WHERE tenant_id=$1 AND scope_kind='GROUP' AND environment_ref='test' AND period_end>now()`, q.Tenant)
		return err
	})
	check(q, BudgetInsufficient)
	pgTenantTx(t, ctx, b, q.Tenant, func(tx *sql.Tx) error {
		var n int
		err := tx.QueryRowContext(ctx, `SELECT count(*) FROM meter.reservation_commands WHERE tenant_id=$1`, q.Tenant).Scan(&n)
		if err == nil && n != 1 {
			t.Fatalf("budget projection created command: %d", n)
		}
		return err
	})
}
