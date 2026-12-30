package metering

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// Uses a freshly created database, not tables in the DSN's database. The
// opt-in DSN must be for an isolated test cluster with CREATE DATABASE access.
func postgresMeteringFixture(t *testing.T) (context.Context, *sql.DB, *sql.DB) {
	t.Helper()
	if testing.Short() {
		t.Skip("PostgreSQL integration disabled in short mode")
	}
	dsn := os.Getenv("METERING_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("set METERING_TEST_POSTGRES_DSN for the disposable PostgreSQL integration test")
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal("invalid metering test PostgreSQL configuration")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	t.Cleanup(cancel)
	admin := stdlib.OpenDB(*cfg)
	t.Cleanup(func() { _ = admin.Close() })
	suffix, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	name := "meter_test_" + suffix
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err = admin.ExecContext(ctx, "CREATE DATABASE "+quoted); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		clean, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if _, err := admin.ExecContext(clean, "DROP DATABASE "+quoted); err != nil {
			t.Error(err)
		}
	})
	cfg.Database = name
	a, b := stdlib.OpenDB(*cfg), stdlib.OpenDB(*cfg)
	a.SetMaxOpenConns(1)
	b.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = b.Close(); _ = a.Close() })
	schema, err := os.ReadFile("../../schema/metering_service.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.ExecContext(ctx, string(schema)); err != nil {
		t.Fatal(err)
	}
	var left, right int
	if err = a.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if err = b.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&right); err != nil {
		t.Fatal(err)
	}
	if left == right {
		t.Fatal("test needs two independent PostgreSQL backends")
	}
	return ctx, a, b
}

const pgProjectAccount = "00000000-0000-0000-0000-000000000001"
const pgPersonAccount = "00000000-0000-0000-0000-000000000002"

func pgTenantTx(t *testing.T, ctx context.Context, db *sql.DB, tenant string, work func(*sql.Tx) error) {
	t.Helper()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT set_config('control_plane.tenant_id',$1,true)`, tenant); err != nil {
		t.Fatal(err)
	}
	if err = work(tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

func pgTaskCommand(t *testing.T, ctx context.Context, db *sql.DB, tenant string) TaskReservationCommand {
	t.Helper()
	pgTenantTx(t, ctx, db, tenant, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO meter.accounts(tenant_id,id,scope_kind,scope_ref,environment_ref,resource_ref,period_start,period_end,unit,hard_limit)
 VALUES ($1,$2::uuid,'PROJECT','project','test','resource',now()-interval '1 hour',now()+interval '1 hour','TOKEN',80),
        ($1,$3::uuid,'PRINCIPAL','employee','test','resource',now()-interval '1 hour',now()+interval '1 hour','TOKEN',80)`, tenant, pgProjectAccount, pgPersonAccount)
		return err
	})
	p := Principal{Scope: Scope{tenant, "test"}, Client: "gateway", Subject: "employee", Project: "project"}
	digest := "sha256:" + strings.Repeat("a", 64)
	return TaskReservationCommand{Principal: p, InvocationRef: "physical-call", Key: "reserve-key", ProviderRef: "provider", TraceRef: "trace", TTL: time.Minute,
		Request:  Reserve{TaskID: "task", ResourceID: "resource", Bound: Bound{50, "TOKEN", "rate-v1"}},
		Fence:    TaskExecutionFence{Scope: p.Scope, TaskID: "task", AttemptID: "attempt", ClaimID: "claim", ClaimEpoch: 2, ConfigID: "config", ConfigVersion: "v1", ConfigDigest: digest, ResourceID: "resource", ResourceVersion: "resource-v1", ResourceDigest: digest, BindingID: "binding", BindingGeneration: 3, ExecutionSubject: "worker", Employee: p.Subject, Project: p.Project, LogicalModel: "model"},
		Accounts: AccountSelection{Project: pgProjectAccount, Other: []string{pgPersonAccount}}}
}

func pgAdmission(c TaskReservationCommand, r Reservation, dispatch string, max int64) TaskAdmissionCommand {
	f := c.Fence
	return TaskAdmissionCommand{Principal: c.Principal, InvocationRef: c.InvocationRef, ReservationID: r.ID, DispatchRef: dispatch, Fence: f,
		Limit: TaskCallLimit{Scope: f.Scope, TaskID: f.TaskID, Employee: f.Employee, ConfigDigest: f.ConfigDigest, ResourceID: f.ResourceID, ResourceDigest: f.ResourceDigest, BindingID: f.BindingID, BindingGeneration: f.BindingGeneration, LogicalModel: f.LogicalModel, ToolKey: f.ToolKey, PriceVersion: c.Request.Bound.PriceVersion, Unit: c.Request.Bound.Unit, RequiredUnits: c.Request.Bound.Units, MaxCalls: max, ValidUntil: time.Now().Add(time.Minute)}}
}

func pgBalances(t *testing.T, ctx context.Context, db *sql.DB, tenant string, wantHeld, wantSpent int64) {
	t.Helper()
	pgTenantTx(t, ctx, db, tenant, func(tx *sql.Tx) error {
		for _, id := range []string{pgProjectAccount, pgPersonAccount} {
			var held, spent int64
			if err := tx.QueryRowContext(ctx, `SELECT reserved::bigint,settled::bigint FROM meter.balances WHERE tenant_id=$1 AND account_id=$2::uuid`, tenant, id).Scan(&held, &spent); err != nil {
				return err
			}
			if held != wantHeld || spent != wantSpent {
				t.Errorf("account %s held/spent=%d/%d, want %d/%d", id, held, spent, wantHeld, wantSpent)
			}
		}
		return nil
	})
}

func TestTaskReservationFactsRejectsIncompleteState(t *testing.T) {
	for _, tc := range []struct {
		status, terminal, dispatch, receipt string
	}{
		{status: "UNKNOWN"},
		{status: "PENDING", receipt: "premature-proof"},
		{status: "RELEASED", receipt: "uncommitted-proof"},
		{status: "SETTLED", terminal: "SETTLED", receipt: "settlement-without-admission"},
		{status: "RELEASED", terminal: "RELEASED"},
	} {
		facts := TaskReservationFacts{DispatchRef: tc.dispatch, ReceiptRef: tc.receipt}
		if facts.setState(tc.status, tc.terminal, false) {
			t.Errorf("accepted incomplete facts: %+v", tc)
		}
	}
	facts := TaskReservationFacts{}
	if !facts.setState("PENDING", "", true) || facts.State != Reconciling || facts.DispatchState != "NOT_ADMITTED" || facts.ActualUnits != nil {
		t.Fatalf("expiry became terminal or implied zero use: %+v", facts)
	}
}

func TestPostgresTaskReservationFacts(t *testing.T) {
	ctx, a, b := postgresMeteringFixture(t)
	writer, reader := PostgresReservations{DB: a}, PostgresReservations{DB: b}
	for _, tc := range []struct {
		name, finalDispatch string
		kind                TerminalProofKind
		state               State
		actual              int64
	}{
		{"settle", "ADMITTED", VerifiedUsage, Settled, 47},
		{"verified-zero", "FENCED", VerifiedZero, Released, 0},
		{"permanently-unadmitted", "FENCED", PermanentlyUnadmitted, Released, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := pgTaskCommand(t, ctx, a, "facts-"+tc.name)
			r, err := writer.ReserveTask(ctx, c)
			if err != nil {
				t.Fatal(err)
			}
			p := c.Principal
			read := func(state State, dispatch, ref string) TaskReservationFacts {
				t.Helper()
				got, err := reader.ReadTaskReservationFacts(ctx, p, c.InvocationRef)
				if err != nil || got.InvocationRef != c.InvocationRef || got.ReservationID != r.ID || got.State != state ||
					got.DispatchState != dispatch || got.DispatchRef != ref || got.Unit != "TOKEN" || got.PriceVersion != "rate-v1" ||
					got.BoundUnits != 50 || !got.ExpiresAt.Equal(r.ExpiresAt) || !slices.Equal(got.AccountRefs, r.AccountRefs) {
					t.Fatalf("read %s/%s: %+v, %v", state, dispatch, got, err)
				}
				return got
			}
			assertHeld := func(state State, dispatch, ref string) {
				t.Helper()
				got := read(state, dispatch, ref)
				if got.HeldUnits != 50 || got.ActualUnits != nil || got.ReceiptRef != "" || len(got.LedgerRefs) != 0 {
					t.Fatalf("unresolved call did not keep the original hold: %+v", got)
				}
			}
			assertHeld(Reserved, "NOT_ADMITTED", "")
			for _, mutate := range []func(*Principal){
				func(p *Principal) { p.Tenant = "other-tenant" },
				func(p *Principal) { p.Environment = "other-env" },
				func(p *Principal) { p.Client = "other-gateway" },
				func(p *Principal) { p.Subject = "other-employee" },
				func(p *Principal) { p.Project = "" },
				func(p *Principal) { p.Project = "other-project" },
			} {
				other := p
				mutate(&other)
				if got, err := reader.ReadTaskReservationFacts(ctx, other, c.InvocationRef); !errors.Is(err, NotFound) || got.ReservationID != "" {
					t.Fatalf("wrong original scope produced data: %v", err)
				}
			}
			if _, err := reader.ReadTaskReservationFacts(ctx, p, r.ID); !errors.Is(err, NotFound) {
				t.Fatalf("substituting internal UUID for the original call key: %v", err)
			}
			command := TerminalCommand{Scope: p.Scope, InvocationRef: c.InvocationRef, ReservationID: r.ID,
				Key: "resolve-original", ProviderRef: c.ProviderRef, EvidenceRef: "authority-evidence", Kind: tc.kind,
				ActualUnits: tc.actual, Unit: "TOKEN", PriceVersion: "rate-v1", OccurredAt: time.Now().UTC()}
			if tc.kind != PermanentlyUnadmitted {
				command.DispatchRef, command.ExternalCallRef = "dispatch-"+tc.name, "external-"+tc.name
				if result, err := writer.AdmitTask(ctx, pgAdmission(c, r, command.DispatchRef, 1)); err != nil || !result.First {
					t.Fatalf("first admission did not succeed after the read: %v", err)
				}
				assertHeld(Reserved, "ADMITTED", command.DispatchRef)
				if err := writer.MarkUncertain(ctx, p.Scope, c.InvocationRef, r.ID, command.DispatchRef); err != nil {
					t.Fatal(err)
				}
				assertHeld(Reconciling, "ADMITTED", command.DispatchRef)
			}
			pgBalances(t, ctx, a, p.Tenant, 50, 0)
			if state, err := writer.Resolve(ctx, command); err != nil || state != tc.state {
				t.Fatalf("resolve: %s %v", state, err)
			}
			final := read(tc.state, tc.finalDispatch, command.DispatchRef)
			if final.HeldUnits != 0 || final.ActualUnits == nil || *final.ActualUnits != tc.actual || final.ReceiptRef != command.EvidenceRef ||
				len(final.LedgerRefs) != len(r.AccountRefs) || !canonicalAccountID(final.LedgerRefs[0]) ||
				!canonicalAccountID(final.LedgerRefs[1]) || final.LedgerRefs[0] == final.LedgerRefs[1] {
				t.Fatalf("terminal facts did not match the original evidence and ledger: %+v", final)
			}
			pgBalances(t, ctx, a, p.Tenant, 0, tc.actual)
			original, err := writer.ReserveTask(ctx, c)
			if err != nil || original.ID != r.ID || original.State != Reserved || original.ReservedUnits != r.ReservedUnits {
				t.Fatalf("current facts changed the original acceptance receipt: %+v %v", original, err)
			}
		})
	}
	if err := b.Close(); err != nil {
		t.Fatal(err)
	}
	p := Principal{Scope: Scope{"facts-settle", "test"}, Client: "gateway", Subject: "employee", Project: "project"}
	if got, err := reader.ReadTaskReservationFacts(ctx, p, "physical-call"); !errors.Is(err, DatabaseDown) || got.ReservationID != "" {
		t.Fatalf("database outage was not distinguished from absence: %+v %v", got, err)
	}
}

func TestPostgresTaskCallLimit(t *testing.T) {
	ctx, a, b := postgresMeteringFixture(t)
	ra, rb := PostgresReservations{DB: a}, PostgresReservations{DB: b}
	c := pgTaskCommand(t, ctx, a, "call-limit-test")
	c.Request.Bound.Units = 1
	reserve := func(cmd TaskReservationCommand, dispatch string, max int64) TaskAdmissionCommand {
		t.Helper()
		r, err := ra.ReserveTask(ctx, cmd)
		if err != nil {
			t.Fatal(err)
		}
		return pgAdmission(cmd, r, dispatch, max)
	}
	first := reserve(c, "first-send", 1)
	c.InvocationRef = "second-call"
	second := reserve(c, "second-send", 1)
	missing := first
	missing.Limit = TaskCallLimit{}
	if _, err := ra.AdmitTask(ctx, missing); !errors.Is(err, PolicyDown) {
		t.Fatalf("missing cap accepted: %v", err)
	}
	expired := first
	expired.Limit.ValidUntil = time.Now().Add(-time.Second)
	if _, err := ra.AdmitTask(ctx, expired); !errors.Is(err, Conflict) {
		t.Fatalf("expired cap accepted: %v", err)
	}
	underfunded := first
	underfunded.Limit.RequiredUnits++
	if _, err := ra.AdmitTask(ctx, underfunded); !errors.Is(err, Conflict) {
		t.Fatalf("insufficient reservation admitted: %v", err)
	}
	wrong := first
	wrong.Limit.PriceVersion = "different-price"
	if _, err := ra.AdmitTask(ctx, wrong); !errors.Is(err, Conflict) {
		t.Fatalf("wrong price version accepted: %v", err)
	}
	type result struct {
		command TaskAdmissionCommand
		grant   PgAdmission
		err     error
	}
	results, start := make(chan result, 2), make(chan struct{})
	for i, command := range []TaskAdmissionCommand{first, second} {
		repo := []PostgresReservations{ra, rb}[i]
		go func() { <-start; g, err := repo.AdmitTask(ctx, command); results <- result{command, g, err} }()
	}
	close(start)
	winner, loser := <-results, <-results
	if winner.err != nil {
		winner, loser = loser, winner
	}
	if winner.err != nil || !winner.grant.First || !errors.Is(loser.err, OtherQuota) {
		t.Fatalf("expected exactly one admission: %+v / %+v", winner, loser)
	}
	// Replay after cap expiry is a receipt only, never another dispatch grant.
	replay := winner.command
	replay.Limit = TaskCallLimit{}
	if g, err := rb.AdmitTask(ctx, replay); err != nil || g.First || g.DispatchRef != replay.DispatchRef {
		t.Fatalf("receipt replay failed: %+v %v", g, err)
	}
	if err := ra.MarkUncertain(ctx, c.Principal.Scope, replay.InvocationRef, replay.ReservationID, replay.DispatchRef); err != nil {
		t.Fatal(err)
	}
	// A new attempt/claim and changed pricing version cannot reset the same task's count.
	c.InvocationRef = "retry-call"
	c.Fence.AttemptID = "attempt-next"
	c.Fence.ClaimID = "claim-next"
	c.Fence.ClaimEpoch++
	c.Request.Bound.PriceVersion = "rate-v2"
	retry := reserve(c, "retry-send", 1)
	if _, err := rb.AdmitTask(ctx, retry); !errors.Is(err, OtherQuota) {
		t.Fatalf("retry reset task cap: %v", err)
	}
	// A different selected tool on the same resource is metered independently.
	c.InvocationRef = "tool-call"
	c.Fence.LogicalModel = ""
	c.Fence.ToolKey = "read"
	tool := reserve(c, "tool-send", 1)
	if g, err := rb.AdmitTask(ctx, tool); err != nil || !g.First {
		t.Fatalf("unrelated tool cap blocked: %+v %v", g, err)
	}
}

type settlementVerifierFunc func(context.Context, SettlementEvidence, OriginalPricing) (VerifiedConsumption, error)

func (f settlementVerifierFunc) VerifyTaskUsage(ctx context.Context, c SettlementEvidence, o OriginalPricing) (VerifiedConsumption, error) {
	return f(ctx, c, o)
}

type historicalPricerFunc func(context.Context, OriginalPricing, VerifiedConsumption) (int64, error)

func (f historicalPricerFunc) PriceVerifiedTaskUsage(ctx context.Context, o OriginalPricing, u VerifiedConsumption) (int64, error) {
	return f(ctx, o, u)
}

func TestPostgresVerifiedUsageRetainsOriginalPriceAndHold(t *testing.T) {
	ctx, a, b := postgresMeteringFixture(t)
	ra, rb := PostgresReservations{DB: a}, PostgresReservations{DB: b}
	c := pgTaskCommand(t, ctx, a, "verified-usage")
	r, err := ra.ReserveTask(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	admission := pgAdmission(c, r, "dispatch", 2)
	if first, err := ra.AdmitTask(ctx, admission); err != nil || !first.First {
		t.Fatal(first, err)
	}
	cmd := SettlementEvidence{Scope: c.Principal.Scope, InvocationRef: c.InvocationRef, ReservationID: r.ID, DispatchRef: admission.DispatchRef, Key: "settle", EvidenceRef: "receipt"}
	f := c.Fence
	verified := VerifiedConsumption{ExternalCallRef: "physical-provider-call", OccurredAt: time.Now().UTC(), InputTokens: 42, OutputTokens: 13}
	available, priceAvailable := false, false
	verifier := settlementVerifierFunc(func(_ context.Context, got SettlementEvidence, o OriginalPricing) (VerifiedConsumption, error) {
		if got != cmd || o.Scope != c.Principal.Scope || o.Provider != c.ProviderRef || o.Resource != f.ResourceID || o.ResourceVersion != f.ResourceVersion || o.ResourceDigest != f.ResourceDigest || o.Binding != f.BindingID || o.Generation != int64(f.BindingGeneration) || o.LogicalModel != f.LogicalModel || o.Unit != "TOKEN" || o.Version != "rate-v1" || o.ReservedAt.IsZero() {
			t.Fatal("wrong original billing identity", got, o)
		}
		if !available {
			return VerifiedConsumption{}, DependencyDown
		}
		return verified, nil
	})
	pricer := historicalPricerFunc(func(_ context.Context, o OriginalPricing, u VerifiedConsumption) (int64, error) {
		if o.Version != "rate-v1" || u != verified {
			t.Fatal(o, u)
		}
		if !priceAvailable {
			return 0, DependencyDown
		}
		return 55, nil // verified overage is recorded, not clipped at the 50-unit hold
	})
	wrong := cmd
	wrong.DispatchRef = "other-dispatch"
	if _, err := ra.ResolveTaskUsage(ctx, wrong, verifier, pricer); !errors.Is(err, Conflict) {
		t.Fatal("wrong dispatch accepted", err)
	}
	if _, err := ra.ResolveTaskUsage(ctx, cmd, verifier, pricer); !errors.Is(err, DependencyDown) {
		t.Fatal("missing evidence accepted", err)
	}
	available = true
	if _, err := rb.ResolveTaskUsage(ctx, cmd, verifier, pricer); !errors.Is(err, DependencyDown) {
		t.Fatal("missing historical price accepted", err)
	}
	pgBalances(t, ctx, a, c.Principal.Tenant, 50, 0)
	if state, err := ra.GetTaskSettlement(ctx, cmd); state != "" || !errors.Is(err, NotFound) {
		t.Fatal("unresolved receipt returned a final result", state, err)
	}
	priceAvailable = true
	if state, err := rb.ResolveTaskUsage(ctx, cmd, verifier, pricer); err != nil || state != Settled {
		t.Fatal(state, err)
	}
	// Simulate a lost response followed by external dependency outage; recover
	// through the independent connection without supplying either dependency.
	if state, err := ra.ResolveTaskUsage(ctx, cmd, nil, nil); err != nil || state != Settled {
		t.Fatal("committed replay depended on external calls", state, err)
	}
	if state, err := rb.GetTaskSettlement(ctx, cmd); err != nil || state != Settled {
		t.Fatal("committed receipt unavailable", state, err)
	}
	for _, tc := range []struct {
		edit func(*SettlementEvidence)
		want error
	}{
		{func(c *SettlementEvidence) { c.Key = "other-key" }, Conflict},
		{func(c *SettlementEvidence) { c.EvidenceRef = "other-receipt" }, ReplayClash},
		{func(c *SettlementEvidence) { c.DispatchRef = "other-dispatch" }, Conflict},
		{func(c *SettlementEvidence) { c.Environment = "other-environment" }, NotFound},
		{func(c *SettlementEvidence) { c.Tenant = "other-tenant" }, NotFound},
	} {
		changed := cmd
		tc.edit(&changed)
		if state, err := rb.ResolveTaskUsage(ctx, changed, nil, nil); state != "" || !errors.Is(err, tc.want) {
			t.Fatal("wrong binding recovered receipt", state, err, tc.want)
		}
	}
	pgBalances(t, ctx, a, c.Principal.Tenant, 0, 55)
}

// 用既有的管理员连接安装部署 SQL，另一连接从此以实际受限会话身份执行事务。
func useTaskMeterRole(t *testing.T, ctx context.Context, admin, runtime *sql.DB) {
	t.Helper()
	suffix, err := newID()
	if err != nil {
		t.Fatal(err)
	}
	role := pgx.Identifier{"meter_runtime_" + suffix}.Sanitize()
	if _, err = admin.ExecContext(ctx, "CREATE ROLE "+role+" NOLOGIN NOBYPASSRLS"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		clean, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		for _, statement := range []string{"DROP OWNED BY " + role, "DROP ROLE " + role} {
			if _, err := admin.ExecContext(clean, statement); err != nil {
				t.Error(err)
			}
		}
	})
	grants, err := os.ReadFile("testdata/legacy_task_meter_role.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = admin.ExecContext(ctx, strings.ReplaceAll(string(grants), `:"runtime_role"`, role)); err != nil {
		t.Fatal(err)
	}
	if _, err = runtime.ExecContext(ctx, "SET SESSION AUTHORIZATION "+role); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresRestrictedTaskMeter(t *testing.T) {
	ctx, admin, runtime := postgresMeteringFixture(t)
	useTaskMeterRole(t, ctx, admin, runtime)
	meter := PostgresReservations{DB: runtime}
	cmd := pgTaskCommand(t, ctx, admin, "restricted-meter-tenant")
	held, err := meter.ReserveTask(ctx, cmd)
	if err != nil {
		t.Fatal("受限角色不能完成预占", err)
	}
	if replay, err := meter.ReserveTask(ctx, cmd); err != nil || replay.ID != held.ID {
		t.Fatal("预占重放未返回同一调用", replay, err)
	}
	pgBalances(t, ctx, runtime, cmd.Principal.Tenant, 50, 0)
	larger := cmd
	larger.InvocationRef, larger.Key = "second-billable-call", "second-reserve-key"
	if _, err := meter.ReserveTask(ctx, larger); !errors.Is(err, ProjectQuota) {
		t.Fatal("预算不足应拒绝第二次预占", err)
	}
	admit := pgAdmission(cmd, held, "restricted-dispatch", 2)
	if out, err := meter.AdmitTask(ctx, admit); err != nil || !out.First {
		t.Fatal("受限角色不能登记首次执行", out, err)
	}
	settle := SettlementEvidence{Scope: cmd.Principal.Scope, InvocationRef: cmd.InvocationRef,
		ReservationID: held.ID, DispatchRef: admit.DispatchRef, Key: "restricted-settle", EvidenceRef: "test-receipt"}
	verify := settlementVerifierFunc(func(
		context.Context, SettlementEvidence, OriginalPricing,
	) (VerifiedConsumption, error) {
		return VerifiedConsumption{ExternalCallRef: "test-external", OccurredAt: time.Now(), InputTokens: 42}, nil
	})
	price := historicalPricerFunc(func(context.Context, OriginalPricing, VerifiedConsumption) (int64, error) {
		return 42, nil
	})
	if state, err := meter.ResolveTaskUsage(ctx, settle, verify, price); err != nil || state != Settled {
		t.Fatal("受限角色不能结算", state, err)
	}
	if state, err := meter.ResolveTaskUsage(ctx, settle, nil, nil); err != nil || state != Settled {
		t.Fatal("结算重放未返回原收据", state, err)
	}
	pgBalances(t, ctx, runtime, cmd.Principal.Tenant, 0, 42)
	checkTaskMeterRestrictions(t, ctx, runtime, cmd.Principal.Tenant)
}

func checkTaskMeterRestrictions(t *testing.T, ctx context.Context, runtime *sql.DB, tenant string) {
	t.Helper()
	// 即使应用角色已获得行锁所需的列权限，也不能修改预算、账本或冻结事实。
	for _, tc := range []struct{ name, statement string }{
		{"不能修改账户锁列", "UPDATE meter.accounts SET id=id"},
		{"不能调高预算", "UPDATE meter.accounts SET hard_limit=999"},
		{"不能改写账本", "UPDATE meter.ledger SET reason='altered'"},
		{"不能删除预占凭据", "DELETE FROM meter.reservation_commands"},
		{"不能登记事后冲正", `INSERT INTO meter.ledger
		 (tenant_id,account_id,invocation_id,kind,event_key,delta_reserved,delta_settled,reason)
		 SELECT tenant_id,account_id,invocation_id,'CORRECTION','test-adjust',0,1,'test correction'
		 FROM meter.ledger WHERE kind='SETTLE' LIMIT 1`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx, err := runtime.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			const setTenant = `SELECT set_config('control_plane.tenant_id',$1,true)`
			if _, err := tx.ExecContext(ctx, setTenant, tenant); err != nil {
				t.Fatal(err)
			}
			_, err = tx.ExecContext(ctx, tc.statement)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
				t.Fatal("应由数据库权限或 RLS 拒绝", err)
			}
		})
	}
	pgTenantTx(t, ctx, runtime, "different-meter-tenant", func(tx *sql.Tx) error {
		var count int
		err := tx.QueryRowContext(ctx, `SELECT count(*) FROM meter.ledger WHERE tenant_id=$1`, tenant).Scan(&count)
		if err == nil && count != 0 {
			t.Fatal("不同租户不应读到计量账本")
		}
		return err
	})
}

func TestPostgresVerifiedZeroReleasesWithoutTariff(t *testing.T) {
	ctx, a, b := postgresMeteringFixture(t)
	ra, rb := PostgresReservations{DB: a}, PostgresReservations{DB: b}
	c := pgTaskCommand(t, ctx, a, "verified-zero")
	r, err := ra.ReserveTask(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	admit := pgAdmission(c, r, "zero-dispatch", 2)
	if _, err := ra.AdmitTask(ctx, admit); err != nil {
		t.Fatal(err)
	}
	cmd := SettlementEvidence{Scope: c.Principal.Scope, InvocationRef: c.InvocationRef, ReservationID: r.ID, DispatchRef: admit.DispatchRef, Key: "zero-key", EvidenceRef: "zero-proof"}
	usage := VerifiedConsumption{ExternalCallRef: "physical-zero", OccurredAt: time.Now().UTC(), ZeroUse: true, InputTokens: 1}
	verify := settlementVerifierFunc(func(context.Context, SettlementEvidence, OriginalPricing) (VerifiedConsumption, error) {
		return usage, nil
	})
	if state, err := ra.ResolveTaskUsage(ctx, cmd, verify, nil); state != "" || !errors.Is(err, Conflict) {
		t.Fatal("contradictory zero receipt accepted", state, err)
	}
	pgBalances(t, ctx, b, c.Principal.Tenant, 50, 0)
	usage.InputTokens = 0
	if state, err := ra.ResolveTaskUsage(ctx, cmd, verify, nil); state != Released || err != nil {
		t.Fatal(state, err)
	}
	if state, err := rb.GetTaskSettlement(ctx, cmd); state != Released || err != nil {
		t.Fatal(state, err)
	}
	pgBalances(t, ctx, b, c.Principal.Tenant, 0, 0)
}

func TestPostgresMeteringTransactions(t *testing.T) {
	ctx, a, b := postgresMeteringFixture(t)
	ra, rb := PostgresReservations{DB: a}, PostgresReservations{DB: b}
	t.Run("competing_holds_and_lost_commit_response", func(t *testing.T) {
		c := pgTaskCommand(t, ctx, a, "hold-test")
		d := c
		d.InvocationRef = "competing-call"
		type result struct {
			cmd TaskReservationCommand
			r   Reservation
			err error
		}
		start, results := make(chan struct{}), make(chan result, 2)
		go func() { <-start; r, err := ra.ReserveTask(ctx, c); results <- result{c, r, err} }()
		go func() { <-start; r, err := rb.ReserveTask(ctx, d); results <- result{d, r, err} }()
		close(start)
		winner, loser := <-results, <-results
		if winner.err != nil {
			winner, loser = loser, winner
		}
		if winner.err != nil || !errors.Is(loser.err, ProjectQuota) {
			t.Fatalf("expected one commit plus quota refusal: %v / %v", winner.err, loser.err)
		}
		pgBalances(t, ctx, b, c.Principal.Tenant, 50, 0)
		replay := winner.cmd
		replay.Fence = TaskExecutionFence{}
		replay.Accounts = AccountSelection{}
		r, err := rb.ReserveTask(ctx, replay)
		if err != nil || r.ID != winner.r.ID || r.ReservedUnits != 50 || len(r.AccountRefs) != 2 {
			t.Fatalf("lost response did not recover original reservation, err=%v receipt=%+v", err, r)
		}
		replay.Request.Bound.Units = 51
		if _, err = rb.ReserveTask(ctx, replay); !errors.Is(err, ReplayClash) {
			t.Fatalf("replay with different amount accepted: %v", err)
		}
		pgTenantTx(t, ctx, b, c.Principal.Tenant, func(tx *sql.Tx) error {
			var commands int
			err := tx.QueryRowContext(ctx, `SELECT count(*) FROM meter.reservation_commands WHERE tenant_id=$1`, c.Principal.Tenant).Scan(&commands)
			if err == nil && commands != 1 {
				t.Errorf("refused hold left a command row: %d", commands)
			}
			return err
		})
	})
	t.Run("commit_failure_rolls_back_command_fence_and_holds", func(t *testing.T) {
		c := pgTaskCommand(t, ctx, a, "rollback-test")
		// A deferred test-only trigger fails after all writes, when Commit runs.
		_, err := a.ExecContext(ctx, `CREATE FUNCTION meter.test_abort_commit() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NEW.tenant_id='rollback-test' THEN RAISE EXCEPTION 'test-only deferred commit failure' USING ERRCODE='P0001'; END IF;
 RETURN NULL;
END $$;
CREATE CONSTRAINT TRIGGER test_abort_commit AFTER INSERT ON meter.ledger DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION meter.test_abort_commit();`)
		if err != nil {
			t.Fatal(err)
		}
		got, err := ra.ReserveTask(ctx, c)
		var pgErr *pgconn.PgError
		if got.ID != "" || !errors.As(err, &pgErr) || pgErr.Code != "P0001" {
			t.Fatalf("expected commit failure with no receipt: %+v %v", got, err)
		}
		pgBalances(t, ctx, b, c.Principal.Tenant, 0, 0)
		pgTenantTx(t, ctx, b, c.Principal.Tenant, func(tx *sql.Tx) error {
			var count int
			err := tx.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM meter.reservation_commands WHERE tenant_id=$1)+(SELECT count(*) FROM meter.invocation_scope WHERE tenant_id=$1)+(SELECT count(*) FROM meter.ledger WHERE tenant_id=$1)`, c.Principal.Tenant).Scan(&count)
			if err == nil && count != 0 {
				t.Errorf("commit failure left persisted rows: %d", count)
			}
			return err
		})
		if _, err = a.ExecContext(ctx, `DROP TRIGGER test_abort_commit ON meter.ledger; DROP FUNCTION meter.test_abort_commit();`); err != nil {
			t.Fatal(err)
		}
		if got, err = rb.ReserveTask(ctx, c); err != nil || got.ID == "" {
			t.Fatalf("same command cannot recover after verified rollback: %+v %v", got, err)
		}
		pgBalances(t, ctx, b, c.Principal.Tenant, 50, 0)
	})
	t.Run("admission_replay_and_late_terminal_deduplication", func(t *testing.T) {
		c := pgTaskCommand(t, ctx, a, "terminal-test")
		r, err := ra.ReserveTask(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		input := pgAdmission(c, r, "dispatch", 5)
		// The original invocation and trusted fence bind the project even if the
		// gateway principal has no explicit project claim.
		input.Principal.Project = ""
		wrongProject := input
		wrongProject.Principal.Project = "unrelated-project"
		if _, err := ra.AdmitTask(ctx, wrongProject); !errors.Is(err, Forbidden) {
			t.Fatalf("mismatched explicit project accepted: %v", err)
		}
		stale := input
		stale.Fence.ClaimEpoch--
		if _, err = rb.AdmitTask(ctx, stale); !errors.Is(err, Forbidden) {
			t.Fatalf("old epoch admitted: %v", err)
		}
		if first, err := ra.AdmitTask(ctx, input); err != nil || !first.First {
			t.Fatalf("first admit: %+v %v", first, err)
		}
		if again, err := rb.AdmitTask(ctx, input); err != nil || again.First || again.DispatchRef != input.DispatchRef {
			t.Fatalf("lost first receipt granted again: %+v %v", again, err)
		}
		if err = rb.MarkUncertain(ctx, c.Principal.Scope, c.InvocationRef, r.ID, input.DispatchRef); err != nil {
			t.Fatal(err)
		}
		pgBalances(t, ctx, a, c.Principal.Tenant, 50, 0)
		// Model a closed original account window without changing its identity.
		pgTenantTx(t, ctx, a, c.Principal.Tenant, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE meter.accounts SET period_end=now()-interval '1 second' WHERE tenant_id=$1`, c.Principal.Tenant)
			return err
		})
		end := TerminalCommand{Scope: c.Principal.Scope, InvocationRef: c.InvocationRef, ReservationID: r.ID, Key: "settle", ProviderRef: c.ProviderRef, DispatchRef: input.DispatchRef, ExternalCallRef: "provider-physical-call", EvidenceRef: "verified-receipt", Kind: VerifiedUsage, ActualUnits: 45, Unit: "TOKEN", PriceVersion: "rate-v1", OccurredAt: time.Now().UTC()}
		results, start := make(chan error, 2), make(chan struct{})
		for _, repo := range []PostgresReservations{ra, rb} {
			go func(repo PostgresReservations) {
				<-start
				state, err := repo.Resolve(ctx, end)
				if err == nil && state != Settled {
					err = Internal
				}
				results <- err
			}(repo)
		}
		close(start)
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
		changed := end
		changed.ActualUnits = 46
		if _, err = rb.Resolve(ctx, changed); !errors.Is(err, ReplayClash) {
			t.Fatalf("changed terminal command accepted: %v", err)
		}
		pgBalances(t, ctx, b, c.Principal.Tenant, 0, 45)
	})
	t.Run("unadmitted_release_and_first_admission_cannot_both_win", func(t *testing.T) {
		c := pgTaskCommand(t, ctx, a, "release-race")
		r, err := ra.ReserveTask(ctx, c)
		if err != nil {
			t.Fatal(err)
		}
		admit := pgAdmission(c, r, "dispatch", 5)
		release := TerminalCommand{Scope: c.Principal.Scope, InvocationRef: c.InvocationRef, ReservationID: r.ID, Key: "release", ProviderRef: c.ProviderRef, EvidenceRef: "local-permanent-fence", Kind: PermanentlyUnadmitted, Unit: "TOKEN", PriceVersion: "rate-v1", OccurredAt: time.Now().UTC()}
		start, aResult, rResult := make(chan struct{}), make(chan error, 1), make(chan error, 1)
		go func() {
			<-start
			grant, err := ra.AdmitTask(ctx, admit)
			if err == nil && !grant.First {
				err = Internal
			}
			aResult <- err
		}()
		go func() {
			<-start
			state, err := rb.Resolve(ctx, release)
			if err == nil && state != Released {
				err = Internal
			}
			rResult <- err
		}()
		close(start)
		ae, re := <-aResult, <-rResult
		switch {
		case ae == nil && errors.Is(re, Conflict):
			pgBalances(t, ctx, b, c.Principal.Tenant, 50, 0)
		case re == nil && errors.Is(ae, Conflict):
			pgBalances(t, ctx, b, c.Principal.Tenant, 0, 0)
		default:
			t.Fatalf("unexpected race outcomes: admission=%v release=%v", ae, re)
		}
	})
}
