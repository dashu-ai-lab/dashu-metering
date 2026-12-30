package metering

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"time"
)

// PostgresReservations is the task reservation command repository, not the
// general Store. Call it only after current gateway/employee authorization.
// Its receipt is not permission to send a model or MCP request.
type PostgresReservations struct{ DB *sql.DB }

type TaskReservationCommand struct {
	Principal                                 Principal
	InvocationRef, Key, ProviderRef, TraceRef string
	Request                                   Reserve
	Fence                                     TaskExecutionFence
	Accounts                                  AccountSelection
	TTL                                       time.Duration
}

func canonicalAccountID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func (c TaskReservationCommand) normalizeInput() (TaskReservationCommand, error) {
	p := c.Principal
	if c.Request.Project == "" {
		c.Request.Project = p.Project
	}
	if err := ids(p.Tenant, p.Environment, p.Client, p.Subject, c.InvocationRef, c.Key, c.Request.TaskID, c.Request.ResourceID, c.Request.Bound.Unit, c.Request.Bound.PriceVersion); err != nil {
		return c, err
	}
	if c.Request.Bound.Units <= 0 || len(c.Request.Bound.Unit) > 32 || (c.Request.Project != "" && !validID(c.Request.Project)) {
		return c, Invalid
	}
	if p.Project != "" && p.Project != c.Request.Project {
		return c, Forbidden
	}
	return c, nil
}

func (c TaskReservationCommand) freshAccounts() ([]string, error) {
	if err := ids(c.ProviderRef, c.TraceRef); err != nil {
		return nil, err
	}
	if c.TTL <= 0 {
		return nil, Invalid
	}
	// Only fresh commands use the current resolved plan; idempotent recovery does not reassemble it.
	if !c.Fence.matches(c.Principal, Access{TaskID: c.Request.TaskID, ResourceID: c.Request.ResourceID, Project: c.Request.Project}) {
		return nil, Forbidden
	}
	accounts := append([]string(nil), c.Accounts.Other...)
	if c.Request.Project != "" {
		accounts = append(accounts, c.Accounts.Project)
	} else if c.Accounts.Project != "" {
		return nil, PolicyDown
	}
	if len(accounts) == 0 || len(accounts) > 100 {
		return nil, PolicyDown
	}
	sort.Strings(accounts)
	for i, a := range accounts {
		if !canonicalAccountID(a) || i > 0 && a == accounts[i-1] {
			return nil, PolicyDown
		}
	}
	return accounts, nil
}

func nullableText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s PostgresReservations) ReserveTask(ctx context.Context, input TaskReservationCommand) (out Reservation, err error) {
	c, err := input.normalizeInput()
	if err != nil {
		return out, err
	}
	if s.DB == nil {
		return out, DatabaseDown
	}
	p, f, b := c.Principal, c.Fence, c.Request.Bound
	digest := "sha256:" + fingerprint(c.Request)
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return out, err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT set_config('control_plane.tenant_id',$1,true)`, p.Tenant); err != nil {
		return out, err
	}
	var id string
	err = tx.QueryRowContext(ctx, `INSERT INTO meter.reservation_commands(tenant_id,invocation_ref,environment_ref,client_ref,employee_ref,command_key,input_digest)
 VALUES ($1,$2,$3,$4,$5,$6,$7) ON CONFLICT(tenant_id,invocation_ref) DO NOTHING RETURNING invocation_id::text`, p.Tenant, c.InvocationRef, p.Environment, p.Client, p.Subject, c.Key, digest).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		out, err = s.readOriginal(ctx, tx, c, digest)
		if err != nil {
			return Reservation{}, err
		}
		if err = tx.Commit(); err != nil {
			return Reservation{}, err
		}
		return out, nil
	}
	if err != nil {
		return out, err
	}
	accounts, err := c.freshAccounts()
	if err != nil {
		return out, err
	}
	// Acquire every account lock in the same order before reading any balance.
	var expiry time.Time
	for _, accountID := range accounts {
		var scope AccountScope
		var unit string
		var enabled bool
		var start, end time.Time
		scope.Tenant = p.Tenant
		err = tx.QueryRowContext(ctx, `SELECT scope_kind,scope_ref,coalesce(environment_ref,''),coalesce(resource_ref,''),unit,enabled,period_start,period_end
 FROM meter.accounts WHERE tenant_id=$1 AND id=$2::uuid FOR UPDATE`, p.Tenant, accountID).Scan(&scope.Kind, &scope.Ref, &scope.Environment, &scope.ResourceID, &unit, &enabled, &start, &end)
		if errors.Is(err, sql.ErrNoRows) {
			return out, DependencyDown
		}
		if err != nil {
			return out, err
		}
		if !scope.matches(f) || ((accountID == c.Accounts.Project) != (scope.Kind == "PROJECT")) {
			return out, Forbidden
		}
		if !enabled || unit != b.Unit {
			return out, Conflict
		}
		var now time.Time
		if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
			return out, err
		}
		if now.Before(start) || !now.Before(end) {
			return out, DependencyDown
		}
		if expiry.IsZero() {
			expiry = now.Add(c.TTL)
		}
		if end.Before(expiry) {
			expiry = end
		}
	}
	for _, accountID := range accounts {
		var fits bool
		if err = tx.QueryRowContext(ctx, `SELECT hard_limit-reserved-settled >= $3 FROM meter.balances WHERE tenant_id=$1 AND account_id=$2::uuid`, p.Tenant, accountID, b.Units).Scan(&fits); err != nil {
			return out, err
		}
		if !fits {
			if accountID == c.Accounts.Project {
				return out, ProjectQuota
			}
			return out, OtherQuota
		}
	}
	var created time.Time
	if err = tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&created); err != nil {
		return out, err
	}
	if !expiry.After(created) {
		return out, DependencyDown
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO meter.invocations(tenant_id,id,subject_ref,actor_ref,resource_ref,version_ref,environment_ref,provider_ref,trace_id,created_at,reservation_expires_at)
 VALUES ($1,$2::uuid,$3,$4,$5,$6,$7,$8,$9,$10,$11)`, p.Tenant, id, f.Employee, f.ExecutionSubject, f.ResourceID, f.ResourceVersion, p.Environment, c.ProviderRef, c.TraceRef, created, expiry); err != nil {
		return out, err
	}
	groups, err := json.Marshal(append([]string{}, f.Groups...))
	if err != nil {
		return out, err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO meter.invocation_scope(tenant_id,invocation_id,context_kind,task_id,attempt_id,claim_id,claim_epoch,config_id,config_version_id,config_digest,resource_digest,binding_id,binding_generation,execution_subject_ref,employee_ref,project_ref,group_refs,logical_model_ref,tool_key,unit,price_version)
 VALUES ($1,$2::uuid,'TASK',$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,ARRAY(SELECT jsonb_array_elements_text($16::jsonb)),$17,$18,$19,$20)`,
		p.Tenant, id, f.TaskID, f.AttemptID, f.ClaimID, f.ClaimEpoch, f.ConfigID, f.ConfigVersion, f.ConfigDigest, f.ResourceDigest, f.BindingID, f.BindingGeneration, f.ExecutionSubject, f.Employee, nullableText(f.Project), string(groups), nullableText(f.LogicalModel), nullableText(f.ToolKey), b.Unit, b.PriceVersion); err != nil {
		return out, err
	}
	for _, accountID := range accounts {
		if _, err = tx.ExecContext(ctx, `INSERT INTO meter.ledger(tenant_id,account_id,invocation_id,kind,event_key,delta_reserved,delta_settled,reason)
 VALUES ($1,$2::uuid,$3::uuid,'HOLD',$3::uuid::text,$4,0,'initial task reservation')`, p.Tenant, accountID, id, b.Units); err != nil {
			return out, err
		}
	}
	// Use the same database projection for fresh acceptance and idempotent readback.
	out, err = s.readOriginal(ctx, tx, c, digest)
	if err != nil {
		return Reservation{}, err
	}
	if err = tx.Commit(); err != nil {
		return Reservation{}, err
	}
	return out, nil
}

func (s PostgresReservations) readOriginal(ctx context.Context, tx *sql.Tx, c TaskReservationCommand, digest string) (out Reservation, err error) {
	p := c.Principal
	var key, stored string
	err = tx.QueryRowContext(ctx, `SELECT i.id::text,i.reservation_expires_at,r.command_key,r.input_digest FROM meter.reservation_commands r
 JOIN meter.invocations i ON (i.tenant_id,i.id)=(r.tenant_id,r.invocation_id)
 WHERE r.tenant_id=$1 AND r.invocation_ref=$2 AND r.environment_ref=$3 AND r.client_ref=$4 AND r.employee_ref=$5`, p.Tenant, c.InvocationRef, p.Environment, p.Client, p.Subject).Scan(&out.ID, &out.ExpiresAt, &key, &stored)
	if errors.Is(err, sql.ErrNoRows) {
		return out, NotFound
	}
	if err != nil {
		return out, err
	}
	if key != c.Key {
		return out, Conflict
	}
	if stored != digest {
		return out, ReplayClash
	}
	rows, err := tx.QueryContext(ctx, `SELECT account_id::text,delta_reserved::bigint FROM meter.ledger WHERE tenant_id=$1 AND invocation_id=$2::uuid AND kind='HOLD' ORDER BY account_id`, p.Tenant, out.ID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var account string
		var units int64
		if err = rows.Scan(&account, &units); err != nil {
			return out, err
		}
		if out.ReservedUnits != 0 && out.ReservedUnits != units {
			return out, Internal
		}
		out.ReservedUnits = units
		out.AccountRefs = append(out.AccountRefs, account)
	}
	if err = rows.Err(); err != nil {
		return out, err
	}
	if len(out.AccountRefs) == 0 {
		return out, Internal
	}
	out.InvocationID, out.State = c.InvocationRef, Reserved
	return out, nil
}

// TaskReservationFacts is an internal projection, not the HTTP Reservation
// contract. It does not assert evidence-conflict status or authorize a send.
// Amounts are the integer units used by the task reservation repository.
type TaskReservationFacts struct {
	InvocationRef, ReservationID string
	State                        State
	DispatchState, DispatchRef   string
	AccountRefs, LedgerRefs      []string
	Unit, PriceVersion           string
	BoundUnits, HeldUnits        int64
	ActualUnits                  *int64
	ExpiresAt                    time.Time
	ReceiptRef                   string
}

// ReadTaskReservationFacts reads the current ledger snapshot by the original
// physical call reference. The caller must first authorize the operation and
// resolve the original client, employee, project and account visibility. p is
// that original scope, never an unverified request or a reconciler's identity.
func (s PostgresReservations) ReadTaskReservationFacts(ctx context.Context, p Principal, invocation string) (TaskReservationFacts, error) {
	var out TaskReservationFacts
	if ids(p.Tenant, p.Environment, p.Client, p.Subject, invocation) != nil || (p.Project != "" && !validID(p.Project)) {
		return out, Invalid
	}
	if s.DB == nil {
		return out, DatabaseDown
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return out, DatabaseDown
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `SELECT set_config('control_plane.tenant_id',$1,true)`, p.Tenant); err != nil {
		return out, DatabaseDown
	}
	var status, disposition string
	var expired bool
	err = tx.QueryRowContext(ctx, `SELECT i.id::text,i.status,i.reservation_expires_at,
 i.reservation_expires_at<=statement_timestamp(),f.unit,f.price_version,coalesce(a.dispatch_ref,''),
 coalesce(i.evidence_ref,''),coalesce(fin.disposition,'')
 FROM meter.reservation_commands r
 JOIN meter.invocations i ON (i.tenant_id,i.id)=(r.tenant_id,r.invocation_id)
 JOIN meter.invocation_scope f ON (f.tenant_id,f.invocation_id)=(i.tenant_id,i.id)
 LEFT JOIN meter.invocation_admissions a ON (a.tenant_id,a.invocation_id)=(i.tenant_id,i.id)
 LEFT JOIN meter.invocation_resolution fin ON (fin.tenant_id,fin.invocation_id)=(i.tenant_id,i.id)
 WHERE r.tenant_id=$1 AND r.environment_ref=$2 AND i.environment_ref=$2 AND r.invocation_ref=$3
 AND r.client_ref=$4 AND r.employee_ref=$5 AND f.employee_ref=$5 AND f.project_ref IS NOT DISTINCT FROM $6
 AND f.context_kind='TASK'`, p.Tenant, p.Environment, invocation, p.Client, p.Subject, nullableText(p.Project)).
		Scan(&out.ReservationID, &status, &out.ExpiresAt, &expired, &out.Unit, &out.PriceVersion,
			&out.DispatchRef, &out.ReceiptRef, &disposition)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskReservationFacts{}, NotFound
	}
	if err != nil {
		return TaskReservationFacts{}, DatabaseDown
	}
	out.InvocationRef = invocation
	if ids(out.Unit, out.PriceVersion) != nil || !out.setState(status, disposition, expired) {
		return TaskReservationFacts{}, Internal
	}
	if err = out.readLedger(ctx, tx, p.Tenant); err != nil {
		return TaskReservationFacts{}, err
	}
	if err = tx.Commit(); err != nil {
		return TaskReservationFacts{}, DatabaseDown
	}
	return out, nil
}

func (out *TaskReservationFacts) setState(status, disposition string, expired bool) bool {
	out.DispatchState = "NOT_ADMITTED"
	if out.DispatchRef != "" {
		if !validID(out.DispatchRef) {
			return false
		}
		out.DispatchState = "ADMITTED"
	}
	switch status {
	case "PENDING", "UNKNOWN":
		if disposition != "" || out.ReceiptRef != "" || (status == "UNKNOWN" && out.DispatchRef == "") {
			return false
		}
		out.State = Reserved
		if status == "UNKNOWN" || expired {
			out.State = Reconciling
		}
	case string(Settled), string(Released):
		if disposition != status || !validID(out.ReceiptRef) || (status == string(Settled) && out.DispatchRef == "") {
			return false
		}
		out.State = State(status)
		if out.State == Released {
			out.DispatchState = "FENCED"
		}
	default:
		return false
	}
	return true
}

func (out *TaskReservationFacts) readLedger(ctx context.Context, tx *sql.Tx, tenant string) error {
	// The unique HOLD and resolution indexes make each filtered aggregate a
	// single row. Corrections are accounting adjustments, not original usage.
	rows, err := tx.QueryContext(ctx, `SELECT account_id::text,
 max(trim_scale(delta_reserved)::text) FILTER (WHERE kind='HOLD'),
 max(trim_scale(delta_reserved)::text) FILTER (WHERE kind IN ('SETTLE','RELEASE')),
 max(trim_scale(delta_settled)::text) FILTER (WHERE kind IN ('SETTLE','RELEASE')),
 max(kind) FILTER (WHERE kind IN ('SETTLE','RELEASE')),
 max(id::text) FILTER (WHERE kind IN ('SETTLE','RELEASE'))
 FROM meter.ledger WHERE tenant_id=$1 AND invocation_id=$2::uuid AND kind IN ('HOLD','SETTLE','RELEASE')
 GROUP BY account_id ORDER BY account_id LIMIT 101`, tenant, out.ReservationID)
	if err != nil {
		return DatabaseDown
	}
	defer rows.Close()
	out.AccountRefs, out.LedgerRefs = []string{}, []string{}
	for rows.Next() {
		var account string
		var hold, release, used, kind, ref sql.NullString
		if err = rows.Scan(&account, &hold, &release, &used, &kind, &ref); err != nil {
			return DatabaseDown
		}
		bound, err := strconv.ParseInt(hold.String, 10, 64)
		if err != nil || bound <= 0 || (out.BoundUnits != 0 && bound != out.BoundUnits) || len(out.AccountRefs) == 100 {
			return Internal
		}
		out.BoundUnits = bound
		out.AccountRefs = append(out.AccountRefs, account)
		if out.State == Reserved || out.State == Reconciling {
			if kind.Valid {
				return Internal
			}
			out.HeldUnits = bound
			continue
		}
		wantKind := "SETTLE"
		if out.State == Released {
			wantKind = "RELEASE"
		}
		actual, err := strconv.ParseInt(used.String, 10, 64)
		if kind.String != wantKind || release.String != strconv.FormatInt(-bound, 10) || !ref.Valid || err != nil ||
			actual < 0 || (out.State == Released && actual != 0) || (out.ActualUnits != nil && *out.ActualUnits != actual) {
			return Internal
		}
		out.ActualUnits = &actual
		out.LedgerRefs = append(out.LedgerRefs, ref.String)
	}
	if rows.Err() != nil {
		return DatabaseDown
	}
	if len(out.AccountRefs) == 0 {
		return Internal
	}
	return nil
}
