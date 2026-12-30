package metering

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// autonomousAdmissionModel is a test oracle, not the HTTP implementation. Its mutex
// represents one authority transaction; it makes no claim about distributed atomicity.
// beginSend commits a local intent, not a transaction with the external provider.
type autonomousAdmissionModel struct {
	mu          sync.Mutex
	active      bool
	revision    int
	available   map[string]int
	invocations map[string]*modelInvocation
}

type modelInvocation struct {
	revision int
	held     int
	state    string
}

func newAutonomousAdmissionModel() *autonomousAdmissionModel {
	return &autonomousAdmissionModel{active: true, revision: 1, available: map[string]int{"app": 80, "project": 150}, invocations: make(map[string]*modelInvocation)}
}

func (m *autonomousAdmissionModel) reserve(id string, units int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.active || units <= 0 || m.invocations[id] != nil {
		return false
	}
	for _, account := range []string{"app", "project"} {
		if m.available[account] < units {
			return false
		}
	}
	for _, account := range []string{"app", "project"} {
		m.available[account] -= units
	}
	m.invocations[id] = &modelInvocation{revision: m.revision, held: units, state: "RESERVED"}
	return true
}

func (m *autonomousAdmissionModel) admit(id string) (first bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.invocations[id]
	if !m.active || i == nil || i.revision != m.revision || i.state != "RESERVED" {
		return false
	}
	i.state = "ADMITTED"
	return true
}

func (m *autonomousAdmissionModel) beginSend(id string, receivedFirstGrant bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.invocations[id]
	if !receivedFirstGrant || !m.active || i == nil || i.revision != m.revision || i.state != "ADMITTED" {
		return false
	}
	i.state = "SEND_INTENT"
	return true
}

func (m *autonomousAdmissionModel) revoke() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.active = false
	m.revision++
}

// A timeout alone cannot release money. These transitions model a receipt already
// verified by the trusted source adapter, not an untrusted usage claim.
func (m *autonomousAdmissionModel) markUnknown(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i := m.invocations[id]; i != nil && (i.state == "ADMITTED" || i.state == "SEND_INTENT") {
		i.state = "UNKNOWN"
	}
}

func (m *autonomousAdmissionModel) settleVerified(id string, actual int) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := m.invocations[id]
	if i == nil || actual < 0 || (i.state != "SEND_INTENT" && i.state != "UNKNOWN") {
		return false
	}
	for _, account := range []string{"app", "project"} {
		m.available[account] += i.held - actual
	}
	i.held, i.state = 0, "SETTLED"
	return true
}

func TestAutonomousAdmissionModel(t *testing.T) {
	t.Run("concurrent_app_budget_is_atomic", func(t *testing.T) {
		m := newAutonomousAdmissionModel()
		start, results := make(chan struct{}), make(chan bool, 2)
		for _, id := range []string{"one", "two"} {
			go func(id string) { <-start; results <- m.reserve(id, 50) }(id)
		}
		close(start)
		a, b := <-results, <-results
		if a == b || m.available["app"] != 30 || m.available["project"] != 100 {
			t.Fatalf("expected one full reservation: results=%v/%v balances=%v", a, b, m.available)
		}
	})
	t.Run("revoke_before_intent_blocks_even_after_admission", func(t *testing.T) {
		m := newAutonomousAdmissionModel()
		if !m.reserve("one", 50) || !m.admit("one") {
			t.Fatal("setup failed")
		}
		m.revoke()
		if m.beginSend("one", true) || m.admit("one") || m.reserve("two", 20) {
			t.Fatal("revoked revision allowed new authorization or send intent")
		}
	})
	t.Run("concurrent_revoke_and_intent_have_one_order", func(t *testing.T) {
		m := newAutonomousAdmissionModel()
		if !m.reserve("one", 50) || !m.admit("one") {
			t.Fatal("setup failed")
		}
		start, sent, revoked := make(chan struct{}), make(chan bool, 1), make(chan struct{})
		go func() { <-start; sent <- m.beginSend("one", true) }()
		go func() { <-start; m.revoke(); close(revoked) }()
		close(start)
		intent := <-sent
		<-revoked
		if intent != (m.invocations["one"].state == "SEND_INTENT") || m.beginSend("one", true) {
			t.Fatal("send intent not uniquely ordered against revoke")
		}
	})
	t.Run("lost_admission_receipt_cannot_send_or_release", func(t *testing.T) {
		m := newAutonomousAdmissionModel()
		if !m.reserve("one", 50) || !m.admit("one") {
			t.Fatal("setup failed")
		}
		// The first result was lost. Only the replay result reaches the sender.
		replayGrant := m.admit("one")
		m.markUnknown("one")
		if replayGrant || m.beginSend("one", replayGrant) || m.reserve("two", 50) || m.available["app"] != 30 || m.invocations["one"].held != 50 {
			t.Fatal("unknown outcome reopened send or released held budget")
		}
	})
	t.Run("prior_intent_can_settle_after_revoke_once", func(t *testing.T) {
		m := newAutonomousAdmissionModel()
		if !m.reserve("one", 50) || !m.admit("one") || !m.beginSend("one", true) {
			t.Fatal("setup failed")
		}
		m.revoke()
		m.markUnknown("one")
		if !m.settleVerified("one", 45) || m.settleVerified("one", 45) || m.available["app"] != 35 || m.available["project"] != 105 || m.beginSend("one", true) {
			t.Fatal("late trusted settlement must close once without granting a send")
		}
	})
}

// TestAutonomousAdmissionDiskTransactions runs every command in a fresh OS
// process against a temporary SQLite database. It is a transaction experiment,
// not the production SQL implementation or PostgreSQL isolation verification.
func TestAutonomousAdmissionDiskTransactions(t *testing.T) {
	binary, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 CLI unavailable")
	}
	const setup = `
PRAGMA journal_mode=WAL;
CREATE TABLE authority (id INTEGER PRIMARY KEY CHECK(id=1), active INTEGER NOT NULL, revision INTEGER NOT NULL);
INSERT INTO authority VALUES(1,1,1);
CREATE TABLE account (id TEXT PRIMARY KEY, remaining INTEGER NOT NULL CHECK(remaining>=0));
INSERT INTO account VALUES('app',80),('project',150);
CREATE TABLE invocation (id TEXT PRIMARY KEY, revision INTEGER NOT NULL, state TEXT NOT NULL, held INTEGER NOT NULL, send_intent INTEGER NOT NULL DEFAULT 0);
CREATE TRIGGER hold AFTER INSERT ON invocation BEGIN
  UPDATE account SET remaining=remaining-NEW.held WHERE id IN ('app','project');
END;
CREATE TABLE settlement (invocation_id TEXT PRIMARY KEY, units INTEGER NOT NULL CHECK(units>=0));
CREATE TRIGGER settle AFTER INSERT ON settlement BEGIN
  UPDATE account SET remaining=remaining+(SELECT held FROM invocation WHERE id=NEW.invocation_id)-NEW.units WHERE id IN ('app','project');
  UPDATE invocation SET held=0,state='SETTLED' WHERE id=NEW.invocation_id;
END;`
	const reserve = `INSERT INTO invocation(id,revision,state,held)
SELECT '%s',revision,'RESERVED',50 FROM authority WHERE id=1 AND active=1
AND (SELECT count(*) FROM account WHERE id IN ('app','project') AND remaining>=50)=2
ON CONFLICT(id) DO NOTHING;`
	const admit = `UPDATE invocation SET state='ADMITTED' WHERE id='one' AND state='RESERVED'
AND EXISTS(SELECT 1 FROM authority WHERE id=1 AND active=1 AND authority.revision=invocation.revision);`
	const intent = `UPDATE invocation SET state='SEND_INTENT',send_intent=1 WHERE id='one' AND state='ADMITTED' AND send_intent=0
AND EXISTS(SELECT 1 FROM authority WHERE id=1 AND active=1 AND authority.revision=invocation.revision);`
	const revoke = `UPDATE authority SET active=0,revision=revision+1 WHERE id=1 AND active=1;`
	const unknown = `UPDATE invocation SET state='UNKNOWN' WHERE id='one' AND state IN ('ADMITTED','SEND_INTENT');`
	const settle = `INSERT INTO settlement SELECT id,45 FROM invocation WHERE id='one' AND send_intent=1 AND state IN ('SEND_INTENT','UNKNOWN') ON CONFLICT(invocation_id) DO NOTHING;`
	const balances = `SELECT group_concat(remaining,',') FROM (SELECT remaining FROM account ORDER BY id);`
	const row = `SELECT state||'|'||held||'|'||send_intent FROM invocation WHERE id='one';`
	tx := func(sql string) string { return "BEGIN IMMEDIATE;\n" + sql + "\nCOMMIT;\nSELECT changes();" }
	type commandResult struct {
		output string
		err    error
	}
	withDB := func(t *testing.T) (func(string) commandResult, func(string, string)) {
		t.Helper()
		db := filepath.Join(t.TempDir(), "authority.sqlite")
		run := func(sql string) commandResult {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c := exec.CommandContext(ctx, binary, "-batch", "-bail", "-cmd", ".timeout 5000", db)
			c.Stdin = strings.NewReader(sql)
			out, err := c.CombinedOutput()
			return commandResult{strings.TrimSpace(string(out)), err}
		}
		want := func(sql, expected string) {
			t.Helper()
			r := run(sql)
			if r.err != nil || r.output != expected {
				t.Fatalf("expected %q, got %q (%v)", expected, r.output, r.err)
			}
		}
		want(setup, "wal")
		return run, want
	}
	parallel := func(run func(string) commandResult, a, b string) (commandResult, commandResult) {
		start, first, second := make(chan struct{}), make(chan commandResult, 1), make(chan commandResult, 1)
		go func() { <-start; first <- run(a) }()
		go func() { <-start; second <- run(b) }()
		close(start)
		return <-first, <-second
	}
	t.Run("two_processes_cannot_overbook", func(t *testing.T) {
		run, want := withDB(t)
		a, b := parallel(run, tx(fmt.Sprintf(reserve, "one")), tx(fmt.Sprintf(reserve, "two")))
		if a.err != nil || b.err != nil || !((a.output == "1" && b.output == "0") || (a.output == "0" && b.output == "1")) {
			t.Fatalf("expected one full commit: %+v / %+v", a, b)
		}
		want(balances, "30,100")
		want(`SELECT count(*) FROM invocation;`, "1")
	})
	t.Run("revoke_before_intent_across_processes", func(t *testing.T) {
		_, want := withDB(t)
		want(tx(fmt.Sprintf(reserve, "one")), "1")
		want(tx(admit), "1")
		want(tx(revoke), "1")
		want(tx(intent), "0")
		want(row, "ADMITTED|50|0")
	})
	t.Run("concurrent_revoke_and_intent_have_durable_order", func(t *testing.T) {
		run, want := withDB(t)
		want(tx(fmt.Sprintf(reserve, "one")), "1")
		want(tx(admit), "1")
		a, b := parallel(run, tx(intent), tx(revoke))
		if a.err != nil || b.err != nil || b.output != "1" || (a.output != "0" && a.output != "1") {
			t.Fatalf("unexpected commits: %+v / %+v", a, b)
		}
		if a.output == "1" {
			want(row, "SEND_INTENT|50|1")
		} else {
			want(row, "ADMITTED|50|0")
		}
		want(tx(intent), "0")
	})
	t.Run("uncommitted_exit_then_lost_commit_receipt", func(t *testing.T) {
		_, want := withDB(t)
		want("BEGIN IMMEDIATE;\n"+fmt.Sprintf(reserve, "one"), "") // process exits without commit
		want(balances, "80,150")
		want(tx(fmt.Sprintf(reserve, "one")), "1")
		// The process committed but the caller discards the response. The next
		// process treats only its own conditional transition as a send grant.
		want("BEGIN IMMEDIATE;\n"+admit+"\nCOMMIT;", "")
		want(tx(admit), "0")
		want(tx(unknown), "1")
		want(tx(intent), "0")
		want(tx(settle), "0")
		want(row, "UNKNOWN|50|0")
		want(balances, "30,100")
	})
	t.Run("verified_late_usage_commits_once_after_revoke", func(t *testing.T) {
		run, want := withDB(t)
		want(tx(fmt.Sprintf(reserve, "one")), "1")
		want(tx(admit), "1")
		want(tx(intent), "1")
		want(tx(revoke), "1")
		want(tx(unknown), "1")
		a, b := parallel(run, tx(settle), tx(settle))
		if a.err != nil || b.err != nil || !((a.output == "1" && b.output == "0") || (a.output == "0" && b.output == "1")) {
			t.Fatalf("expected one settlement: %+v / %+v", a, b)
		}
		want(row, "SETTLED|0|1")
		want(balances, "35,105")
		want(`SELECT count(*) FROM settlement;`, "1")
	})
}

var testScope = Scope{"tenant-a", "test"}

const reserveBody = `{"task_id":"task-a","resource_id":"resource-a","bound":{"units":5,"unit":"TOKEN","price_version":"price-1"}}`
const settlementBody = `{"receipt_ref":"receipt-a","actual_units":12,"unit":"TOKEN","occurred_at":"2026-12-19T12:00:00Z"}`

type adapters struct {
	approvalOps                            []string
	rejectAction                           string
	approveError, policyError, proofsError error
}

func (a *adapters) Authenticate(_ context.Context, c Credentials) (Principal, error) {
	if c.Audience != Audience {
		return Principal{}, Unauthorized
	}
	p := Principal{testScope, "gateway", "alice", "project-a"}
	switch c.Bearer {
	case "valid":
	case "other-tenant":
		p.Tenant = "tenant-b"
	case "other-env":
		p.Environment = "prod"
	case "expired":
		return Principal{}, Expired
	default:
		return Principal{}, Unauthorized
	}
	if c.Delegation != "" && c.Delegation != "delegated" {
		return Principal{}, Unauthorized
	}
	return p, nil
}
func (a *adapters) Authorize(_ context.Context, _ Principal, access Access) (bool, error) {
	return access.Action != a.rejectAction, a.policyError
}
func (a *adapters) Accounts(context.Context, Principal, Access, Bound) (AccountSelection, error) {
	return AccountSelection{"project-account", []string{"personal-account"}}, nil
}
func (a *adapters) ConfirmUsage(_ context.Context, _ Principal, _ Invocation, s Settlement) error {
	if a.proofsError != nil {
		return a.proofsError
	}
	if s.ReceiptRef != "receipt-a" {
		return Conflict
	}
	return nil
}
func (a *adapters) ConfirmZero(_ context.Context, _ Principal, _ Invocation, evidence string) error {
	if a.proofsError != nil {
		return a.proofsError
	}
	if evidence != "zero-use" {
		return Conflict
	}
	return nil
}
func (a *adapters) ConsumeQuotaChange(_ context.Context, _ Principal, op string, in QuotaChange) error {
	if in.ApprovalID != "approved-change" {
		return Conflict
	}
	a.approvalOps = append(a.approvalOps, op)
	return a.approveError
}

type fixture struct {
	mux   *http.ServeMux
	a     *adapters
	store *MemoryStore
	clock time.Time
}

func setup(t *testing.T, projectLimit, personLimit int64) *fixture {
	t.Helper()
	f := &fixture{http.NewServeMux(), &adapters{}, NewMemoryStore(), time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	seed := func(k string, limit int64) Account {
		return Account{Balance{k, limit, 0, 0, f.clock.Add(-time.Hour), f.clock.Add(time.Hour)}, "TOKEN", "revise-pricing", "rev-1", AccountScope{}}
	}
	err := f.store.Update(context.Background(), testScope, func(tx Transaction) error {
		for _, a := range []Account{seed("project-account", projectLimit), seed("personal-account", personLimit)} {
			a.PriceVersion = "price-1"
			tx.PutAccount(a)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(f.store, f.a, f.a, f.a, 5*time.Minute, func() time.Time { return f.clock })
	if err != nil {
		t.Fatal(err)
	}
	s.Mount(f.mux)
	return f
}

type taskResolverFunc func(context.Context, Principal, Access) (TaskExecutionFence, error)

func (f taskResolverFunc) ResolveTaskExecution(ctx context.Context, p Principal, a Access) (TaskExecutionFence, error) {
	return f(ctx, p, a)
}

func TestScopedTaskMetering(t *testing.T) {
	ctx := context.Background()
	f := setup(t, 100, 100)
	p := Principal{testScope, "gateway", "alice", "project-a"}
	in := Reserve{TaskID: "task-a", ResourceID: "resource-a", Bound: Bound{5, "TOKEN", "price-1"}}
	digest := "sha256:" + strings.Repeat("a", 64)
	fence := TaskExecutionFence{Scope: testScope, TaskID: in.TaskID, AttemptID: "attempt-a", ClaimID: "claim-a", ClaimEpoch: 1, ConfigID: "config-a", ConfigVersion: "v1", ConfigDigest: digest, ResourceID: in.ResourceID, ResourceVersion: "v1", ResourceDigest: digest, BindingID: "binding-a", BindingGeneration: 2, ExecutionSubject: "worker-a", Employee: p.Subject, Project: p.Project, LogicalModel: "model-a", Groups: []string{"group-a"}}
	resolverDown := false
	s, err := NewScopedTaskService(f.store, f.a, f.a, f.a, taskResolverFunc(func(context.Context, Principal, Access) (TaskExecutionFence, error) {
		if resolverDown {
			return TaskExecutionFence{}, PolicyDown
		}
		return fence, nil
	}), 5*time.Minute, func() time.Time { return f.clock })
	if err != nil {
		t.Fatal(err)
	}
	setAccounts := func(project, personal AccountScope) {
		t.Helper()
		if err := f.store.Update(ctx, p.Scope, func(tx Transaction) error {
			for k, scope := range map[string]AccountScope{"project-account": project, "personal-account": personal} {
				a, _ := tx.Account(k)
				a.Attribution = scope
				tx.PutAccount(a)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	project := AccountScope{p.Tenant, p.Environment, in.ResourceID, "PROJECT", p.Project}
	personal := AccountScope{p.Tenant, p.Environment, in.ResourceID, "PRINCIPAL", p.Subject}
	for _, bad := range []AccountScope{{"other", p.Environment, in.ResourceID, "PRINCIPAL", p.Subject}, {p.Tenant, "other", in.ResourceID, "PRINCIPAL", p.Subject}, {p.Tenant, p.Environment, "other", "PRINCIPAL", p.Subject}, {p.Tenant, p.Environment, in.ResourceID, "PRINCIPAL", "other"}, {p.Tenant, p.Environment, in.ResourceID, "GROUP", "other"}} {
		setAccounts(project, bad)
		if _, err := s.reserve(ctx, p, "call", "key", in); !errors.Is(err, Forbidden) {
			t.Fatalf("wrong scope accepted: %+v, %v", bad, err)
		}
	}
	setAccounts(AccountScope{p.Tenant, p.Environment, in.ResourceID, "PROJECT", "other"}, personal)
	if _, err := s.reserve(ctx, p, "call", "key", in); !errors.Is(err, Forbidden) {
		t.Fatalf("wrong project accepted: %v", err)
	}
	setAccounts(project, personal)
	fence.ClaimEpoch = 0
	if _, err := s.reserve(ctx, p, "call", "key", in); !errors.Is(err, Forbidden) {
		t.Fatalf("missing epoch accepted: %v", err)
	}
	fence.ClaimEpoch = 1
	if _, err := s.reserve(ctx, p, "call", "key", in); err != nil {
		t.Fatal(err)
	}
	fence.Groups[0] = "changed"
	saved, err := s.readInvocation(ctx, p, "call")
	if err != nil || saved.Fence == nil || saved.Fence.Groups[0] != "group-a" || saved.Fence.ClaimEpoch != 1 {
		t.Fatalf("fence not immutable: %+v %v", saved.Fence, err)
	}
	resolverDown = true
	f.clock = f.clock.Add(2 * time.Hour)
	if _, err := s.settle(ctx, p, "call", "settle-key", Settlement{"receipt-a", 4, "TOKEN", f.clock}); err != nil {
		t.Fatalf("late terminal should use original accounts without a new fence: %v", err)
	}
	if err := f.store.View(ctx, p.Scope, func(r Reader) error {
		for _, id := range []string{"project-account", "personal-account"} {
			a, _ := r.Account(id)
			if a.Reserved != 0 || a.Spent != 4 {
				return fmt.Errorf("unexpected original balance: %+v", a)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPostgresTerminalCommandValidation(t *testing.T) {
	base := TerminalCommand{Scope: testScope, InvocationRef: "call", ReservationID: "00000000-0000-0000-0000-000000000001", Key: "finish", ProviderRef: "provider", DispatchRef: "dispatch", ExternalCallRef: "external", EvidenceRef: "source-receipt", Kind: VerifiedUsage, ActualUnits: 6, Unit: "TOKEN", PriceVersion: "v1", OccurredAt: time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)}
	if err := base.valid(); err != nil {
		t.Fatal(err)
	}
	zero := base
	zero.Kind, zero.ActualUnits = VerifiedZero, 0
	if err := zero.valid(); err != nil {
		t.Fatal(err)
	}
	unadmitted := zero
	unadmitted.Kind, unadmitted.DispatchRef, unadmitted.ExternalCallRef = PermanentlyUnadmitted, "", ""
	if err := unadmitted.valid(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*TerminalCommand){
		"timeout is not evidence":                      func(c *TerminalCommand) { c.Kind = "TIMEOUT" },
		"usage lacks dispatch":                         func(c *TerminalCommand) { c.DispatchRef = "" },
		"usage lacks provider receipt":                 func(c *TerminalCommand) { c.ExternalCallRef = "" },
		"nonzero release":                              func(c *TerminalCommand) { c.Kind = VerifiedZero },
		"admitted effect cannot be labeled unadmitted": func(c *TerminalCommand) { c.Kind = PermanentlyUnadmitted; c.ActualUnits = 0 },
		"negative units":                               func(c *TerminalCommand) { c.ActualUnits = -1 },
	} {
		t.Run(name, func(t *testing.T) {
			c := base
			change(&c)
			if err := c.valid(); err == nil {
				t.Fatal("invalid terminal command accepted")
			}
		})
	}
}

func TestPostgresReservationCommandValidation(t *testing.T) {
	p := Principal{testScope, "gateway", "alice", "project-a"}
	digest := "sha256:" + strings.Repeat("a", 64)
	project, personal := "10000000-0000-0000-0000-000000000000", "00000000-0000-0000-0000-000000000001"
	cmd := TaskReservationCommand{Principal: p, InvocationRef: "opaque-platform-call", Key: "command-key", ProviderRef: "provider", TraceRef: "trace", TTL: time.Minute,
		Request: Reserve{TaskID: "task", ResourceID: "opaque-resource", Bound: Bound{5, "TOKEN", "price-1"}},
		Fence: TaskExecutionFence{Scope: p.Scope, TaskID: "task", AttemptID: "attempt", ClaimID: "claim", ClaimEpoch: 1, ConfigID: "config", ConfigVersion: "v1", ConfigDigest: digest,
			ResourceID: "opaque-resource", ResourceVersion: "opaque-version", ResourceDigest: digest, BindingID: "binding", BindingGeneration: 1, ExecutionSubject: "worker", Employee: p.Subject, Project: p.Project, LogicalModel: "model"},
		Accounts: AccountSelection{Project: project, Other: []string{personal}}}
	normalized, err := cmd.normalizeInput()
	if err != nil || normalized.Request.Project != p.Project || normalized.InvocationRef != cmd.InvocationRef {
		t.Fatalf("opaque input normalization failed: %+v %v", normalized, err)
	}
	accounts, err := normalized.freshAccounts()
	if err != nil || len(accounts) != 2 || accounts[0] != personal || accounts[1] != project || cmd.Accounts.Other[0] != personal {
		t.Fatalf("unstable lock order: %v %v", accounts, err)
	}
	bad := normalized
	bad.Accounts.Other = []string{project}
	if _, err := bad.freshAccounts(); !errors.Is(err, PolicyDown) {
		t.Fatalf("duplicate quota accounts accepted: %v", err)
	}
	bad = normalized
	bad.Fence.ResourceID = "replacement-resource"
	if _, err := bad.freshAccounts(); !errors.Is(err, Forbidden) {
		t.Fatalf("wrong fence accepted: %v", err)
	}
	bad = normalized
	bad.Request.Project = "other-project"
	if _, err := bad.normalizeInput(); !errors.Is(err, Forbidden) {
		t.Fatalf("wrong project accepted: %v", err)
	}
	// Original command identity is independent of changing resolved account data.
	recovery := normalized
	recovery.Fence, recovery.Accounts = TaskExecutionFence{}, AccountSelection{}
	if got, err := recovery.normalizeInput(); err != nil || fingerprint(got.Request) != fingerprint(normalized.Request) {
		t.Fatalf("recovery requires a fresh resolution: %v", err)
	}
	if _, err := recovery.freshAccounts(); !errors.Is(err, Forbidden) {
		t.Fatalf("fresh path accepted missing trusted facts: %v", err)
	}
}

func (f *fixture) call(method, path, token, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Request-ID", "req-test")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	return rec
}
func result[T any](t *testing.T, w *httptest.ResponseRecorder, status int, code Fault) (out T) {
	t.Helper()
	if w.Code != status || w.Header().Get("X-Request-ID") != "req-test" || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("status=%d headers=%v body=%s", w.Code, w.Header(), w.Body)
	}
	var env struct {
		Code    *Fault          `json:"code"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	err := json.Unmarshal(w.Body.Bytes(), &env)
	if err != nil || env.Code == nil || *env.Code != code {
		t.Fatalf("want %d: %s (%v)", code, w.Body, err)
	}
	if code != 0 {
		if string(env.Data) != "null" || env.Message == "" || int(code)/1000 != status {
			t.Fatal(w.Body.String())
		}
		return
	}
	if env.Message != "success" || json.Unmarshal(env.Data, &out) != nil {
		t.Fatal(w.Body.String())
	}
	return
}
func bad(t *testing.T, w *httptest.ResponseRecorder, f Fault) {
	t.Helper()
	result[any](t, w, int(f)/1000, f)
}
func (f *fixture) reserve(t *testing.T, id, key string) Reservation {
	t.Helper()
	w := f.call("POST", invocations+id+"/reservations", "valid", key, reserveBody)
	r := result[Reservation](t, w, 201, 0)
	if w.Header().Get("Location") != invocations+id || r.ID == "" || len(r.AccountRefs) != 2 || r.ReservedUnits != 5 || r.State != Reserved {
		t.Fatalf("reservation: %+v (%s)", r, w.Header().Get("Location"))
	}
	return r
}
func (f *fixture) balance(t *testing.T, id string, wantReserved, wantSpent int64) Balance {
	t.Helper()
	got := result[Balance](t, f.call("GET", accounts+id+"/balance", "valid", "", ""), 200, 0)
	if got.AccountID != id || got.Reserved != wantReserved || got.Spent != wantSpent {
		t.Fatalf("unexpected balance: %+v", got)
	}
	return got
}

func TestReserveLateSettlementAndReplay(t *testing.T) {
	f := setup(t, 10, 15)
	i := f.reserve(t, "call-a", "key-a")
	same := f.reserve(t, "call-a", "key-a")
	if i.ID != same.ID {
		t.Fatal("replay changed ID")
	}
	bad(t, f.call("POST", invocations+"call-a/reservations", "valid", "key-a", strings.Replace(reserveBody, `"units":5`, `"units":1`, 1)), ReplayClash)
	bad(t, f.call("POST", invocations+"call-a/reservations", "valid", "reused-physical-call", reserveBody), Conflict)
	f.clock = f.clock.Add(6 * time.Minute)
	got := result[Reservation](t, f.call("GET", invocations+"call-a", "valid", "", ""), 200, 0)
	if got.State != Reconciling || got.ID != i.ID {
		t.Fatalf("expired invocation: %+v", got)
	}
	f.balance(t, "project-account", 5, 0)
	f.balance(t, "personal-account", 5, 0)
	w := f.call("POST", invocations+"call-a/settlements", "valid", "settle", settlementBody)
	if got = result[Reservation](t, w, 200, 0); got.State != Settled {
		t.Fatalf("settlement response: %+v", got)
	}
	for _, key := range []string{"settle", "another-command-key"} {
		result[Reservation](t, f.call("POST", invocations+"call-a/settlements", "valid", key, settlementBody), 200, 0)
	}
	bad(t, f.call("POST", invocations+"call-a/settlements", "valid", "settle", strings.Replace(settlementBody, `"actual_units":12`, `"actual_units":2`, 1)), ReplayClash)
	bad(t, f.call("POST", invocations+"call-a/releases", "valid", "release-after-settle", `{"evidence_ref":"zero-use"}`), Conflict)
	f.balance(t, "project-account", 0, 12)
	f.balance(t, "personal-account", 0, 12)
	if len(f.store.partitions[testScope].ledger) != 4 {
		t.Fatal("duplicate ledger posting")
	}
	bad(t, f.call("POST", invocations+"call-b/reservations", "valid", "key-b", reserveBody), ProjectQuota)
}
func TestReleaseRequiresAuthority(t *testing.T) {
	f := setup(t, 10, 5)
	f.reserve(t, "call-a", "key-a")
	bad(t, f.call("POST", invocations+"call-b/reservations", "valid", "key-b", reserveBody), OtherQuota)
	f.balance(t, "project-account", 5, 0)
	endpoint := invocations + "call-a/releases"
	bad(t, f.call("POST", endpoint, "valid", "release", `{"evidence_ref":"local-timeout"}`), Conflict)
	f.a.proofsError = errors.New("upstream unknown")
	bad(t, f.call("POST", endpoint, "valid", "release", `{"evidence_ref":"zero-use"}`), DependencyDown)
	f.a.proofsError = nil
	for _, key := range []string{"release", "release", "release-new-key"} {
		r := result[Reservation](t, f.call("POST", endpoint, "valid", key, `{"evidence_ref":"zero-use"}`), 200, 0)
		if r.State != Released {
			t.Fatal(r)
		}
	}
	bad(t, f.call("POST", invocations+"call-a/settlements", "valid", "finish", settlementBody), Conflict)
	f.balance(t, "project-account", 0, 0)
	f.balance(t, "personal-account", 0, 0)
	if len(f.store.partitions[testScope].ledger) != 4 {
		t.Fatal("release was not exactly once")
	}
}
func TestConcurrentReserve(t *testing.T) {
	f := setup(t, 10, 50)
	const n = 18
	var wg sync.WaitGroup
	var replies [n]*httptest.ResponseRecorder
	for i := range replies {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			replies[i] = f.call("POST", invocations+fmt.Sprintf("inv-%d/reservations", i), "valid", "start", reserveBody)
		}(i)
	}
	wg.Wait()
	success := 0
	for _, w := range replies {
		if w.Code == 201 {
			result[Reservation](t, w, 201, 0)
			success++
		} else {
			bad(t, w, ProjectQuota)
		}
	}
	if success != 2 {
		t.Fatal(success)
	}
	f.balance(t, "project-account", 10, 0)
	f.balance(t, "personal-account", 10, 0)
}
func TestQuotaChangeLocksApprovalAndRevision(t *testing.T) {
	f := setup(t, 10, 10)
	base := QuotaChange{AccountID: "project-account", ApprovalID: "approved-change", ExpectedRevision: "rev-1", NewLimit: 3}
	base.InputDigest = QuotaDigest(base)
	body := func(q QuotaChange) string {
		j, err := json.Marshal(q)
		if err != nil {
			t.Fatal(err)
		}
		return string(j)
	}
	tampered := base
	tampered.NewLimit++
	bad(t, f.call("POST", quotaRequests, "valid", "change", body(tampered)), Conflict)
	f.a.approveError = errors.New("approval response indeterminate")
	bad(t, f.call("POST", quotaRequests, "valid", "change", body(base)), DependencyDown)
	if f.balance(t, "project-account", 0, 0).Limit != 10 {
		t.Fatal("unknown approval changed quota")
	}
	f.a.approveError = nil
	change := result[LimitReceipt](t, f.call("POST", quotaRequests, "valid", "change", body(base)), 200, 0)
	if change.NewLimit != 3 || change.Revision == "rev-1" || change.Revision == "" || len(f.a.approvalOps) != 2 || f.a.approvalOps[0] != f.a.approvalOps[1] {
		t.Fatalf("approval retry did not retain operation: %+v", change)
	}
	replay := result[LimitReceipt](t, f.call("POST", quotaRequests, "valid", "change", body(base)), 200, 0)
	if replay != change || len(f.a.approvalOps) != 2 {
		t.Fatal("approval consumed on replay")
	}
	bad(t, f.call("POST", quotaRequests, "valid", "change", body(tampered)), ReplayClash)
	bad(t, f.call("POST", quotaRequests, "valid", "stale-revision", body(base)), Conflict)
	f.a.rejectAction = "metering.quota.change"
	bad(t, f.call("POST", quotaRequests, "valid", "change", body(base)), Forbidden)
	if f.balance(t, "project-account", 0, 0).Limit != 3 {
		t.Fatal("quota limit not applied as absolute value")
	}
}
func TestValidationIdentityAndStoreRollback(t *testing.T) {
	f := setup(t, 10, 10)
	f.reserve(t, "call-a", "ok")
	for _, token := range []string{"other-tenant", "other-env"} {
		bad(t, f.call("GET", invocations+"call-a", token, "", ""), NotFound)
	}
	bad(t, f.call("GET", invocations+"call-a", "expired", "", ""), Expired)
	bad(t, f.call("GET", invocations+"call-a", "", "", ""), Unauthorized)
	p := invocations + "call-a/settlements"
	bad(t, f.call("POST", p, "valid", "", settlementBody), Missing)
	bad(t, f.call("POST", p, "valid", "key", strings.Replace(settlementBody, `"actual_units":12,`, "", 1)), Missing)
	for _, value := range []string{`"actual_units":null`, `"actual_units":1.5`, `"actual_units":1,"actual_units":2`, `"actual_units":1,"Unknown":0`} {
		bad(t, f.call("POST", p, "valid", "key", strings.Replace(settlementBody, `"actual_units":12`, value, 1)), InvalidFormat)
	}
	f.a.policyError = errors.New("unreachable policy")
	bad(t, f.call("GET", invocations+"call-a", "valid", "", ""), PolicyDown)
	f.a.policyError = nil
	f.a.rejectAction = "metering.invocation.read"
	bad(t, f.call("GET", invocations+"call-a", "valid", "", ""), NotFound)
	// Corrupt one test account to force a mid-transaction failure after the other
	// account's write has been staged. Neither the first write nor its ledger may commit.
	if e := f.store.Update(context.Background(), testScope, func(tx Transaction) error {
		a, _ := tx.Account("personal-account")
		a.Reserved = 0
		tx.PutAccount(a)
		return nil
	}); e != nil {
		t.Fatal(e)
	}
	bad(t, f.call("POST", p, "valid", "key", settlementBody), Internal)
	f.balance(t, "project-account", 5, 0)
	if len(f.store.partitions[testScope].ledger) != 2 {
		t.Fatal("partial tx leaked a ledger entry")
	}
}
