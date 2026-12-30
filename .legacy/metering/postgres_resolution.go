package metering

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

// PgAdmission records a database-owned claim on the physical dispatch. First
// means this transaction committed that claim; it is not an outbound grant.
// Gateway wiring still needs the authority-ordered durable send-intent fence.
type PgAdmission struct {
	DispatchRef string
	First       bool
}

type TaskAdmissionCommand struct {
	Principal                                 Principal
	InvocationRef, ReservationID, DispatchRef string
	Fence                                     TaskExecutionFence
	Limit                                     TaskCallLimit
}

// TaskCallLimit is resolved by the trusted execution policy, not a public
// request body. It describes the whole task lifetime, including retries and
// new claims; an admission never refunds a consumed call slot. The caller
// must still enforce per-call token bounds and revalidate before transmission.
type TaskCallLimit struct {
	Scope
	TaskID, Employee, ConfigDigest, ResourceID, ResourceDigest string
	BindingID, LogicalModel, ToolKey, PriceVersion, Unit       string
	BindingGeneration                                          uint64
	MaxCalls, RequiredUnits                                    int64
	ValidUntil                                                 time.Time
}

func (l TaskCallLimit) matches(f TaskExecutionFence) bool {
	return l.Scope == f.Scope && l.TaskID == f.TaskID && l.Employee == f.Employee &&
		l.ConfigDigest == f.ConfigDigest && l.ResourceID == f.ResourceID && l.ResourceDigest == f.ResourceDigest &&
		l.BindingID == f.BindingID && l.BindingGeneration == f.BindingGeneration &&
		l.LogicalModel == f.LogicalModel && l.ToolKey == f.ToolKey && validID(l.PriceVersion) &&
		l.MaxCalls > 0 && l.RequiredUnits > 0 && validID(l.Unit) && len(l.Unit) <= 32 && !l.ValidUntil.IsZero()
}

type lockedInvocation struct {
	id, state, provider string
	expiry              time.Time
}

func (s PostgresReservations) beginInvocation(ctx context.Context, scope Scope, ref, reservationID string) (*sql.Tx, lockedInvocation, error) {
	var v lockedInvocation
	if err := ids(scope.Tenant, scope.Environment, ref); err != nil {
		return nil, v, err
	}
	if !canonicalAccountID(reservationID) {
		return nil, v, Invalid
	}
	if s.DB == nil {
		return nil, v, DatabaseDown
	}
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, v, err
	}
	if _, err = tx.ExecContext(ctx, `SELECT set_config('control_plane.tenant_id',$1,true)`, scope.Tenant); err != nil {
		tx.Rollback()
		return nil, v, err
	}
	err = tx.QueryRowContext(ctx, `SELECT i.id::text,i.status,i.provider_ref,i.reservation_expires_at
 FROM meter.reservation_commands r JOIN meter.invocations i ON (i.tenant_id,i.id)=(r.tenant_id,r.invocation_id)
 WHERE r.tenant_id=$1 AND r.environment_ref=$2 AND i.environment_ref=$2 AND r.invocation_ref=$3 AND i.id=$4::uuid FOR UPDATE OF i`, scope.Tenant, scope.Environment, ref, reservationID).Scan(&v.id, &v.state, &v.provider, &v.expiry)
	if err != nil {
		tx.Rollback()
		if errors.Is(err, sql.ErrNoRows) {
			err = NotFound
		}
		return nil, v, err
	}
	return tx, v, nil
}

// AdmitTask accepts only a fresh authoritative fence already checked by the
// caller. The check below compares it to the original persisted snapshot; it
// cannot prove atomicity against external revocation on its own.
func (s PostgresReservations) AdmitTask(ctx context.Context, c TaskAdmissionCommand) (PgAdmission, error) {
	p, f := c.Principal, c.Fence
	if err := ids(p.Client, p.Subject, c.DispatchRef); err != nil {
		return PgAdmission{}, err
	}
	// A gateway principal need not carry a project claim; an explicit claim, if
	// present, must agree. The SQL below still compares the trusted fence's
	// project against the original persisted invocation.
	if (p.Project != "" && p.Project != f.Project) || !f.matches(p, Access{TaskID: f.TaskID, ResourceID: f.ResourceID, Project: f.Project}) {
		return PgAdmission{}, Forbidden
	}
	tx, v, err := s.beginInvocation(ctx, p.Scope, c.InvocationRef, c.ReservationID)
	if err != nil {
		return PgAdmission{}, err
	}
	defer tx.Rollback()
	var matches bool
	err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meter.invocation_scope f
 JOIN meter.invocations i ON (i.tenant_id,i.id)=(f.tenant_id,f.invocation_id)
 JOIN meter.reservation_commands r ON (r.tenant_id,r.invocation_id)=(i.tenant_id,i.id)
 WHERE f.tenant_id=$1 AND f.invocation_id=$2::uuid AND r.client_ref=$3 AND r.employee_ref=$4 AND f.context_kind='TASK'
 AND f.task_id=$5 AND f.attempt_id=$6 AND f.claim_id=$7 AND f.claim_epoch=$8 AND i.resource_ref=$9 AND i.version_ref=$10
 AND f.resource_digest=$11 AND f.config_id=$12 AND f.config_version_id=$13 AND f.config_digest=$14
 AND f.binding_id=$15 AND f.binding_generation=$16 AND f.execution_subject_ref=$17 AND f.employee_ref=$4
 AND f.project_ref IS NOT DISTINCT FROM $18 AND f.logical_model_ref IS NOT DISTINCT FROM $19 AND f.tool_key IS NOT DISTINCT FROM $20)`,
		p.Tenant, v.id, p.Client, p.Subject, f.TaskID, f.AttemptID, f.ClaimID, f.ClaimEpoch, f.ResourceID, f.ResourceVersion, f.ResourceDigest, f.ConfigID, f.ConfigVersion, f.ConfigDigest, f.BindingID, f.BindingGeneration, f.ExecutionSubject, nullableText(f.Project), nullableText(f.LogicalModel), nullableText(f.ToolKey)).Scan(&matches)
	if err != nil {
		return PgAdmission{}, err
	}
	if !matches {
		return PgAdmission{}, Forbidden
	}
	prior, err := readDispatch(ctx, tx, p.Tenant, v.id)
	if err != nil {
		return PgAdmission{}, err
	}
	if prior != "" {
		if prior != c.DispatchRef {
			return PgAdmission{}, Conflict
		}
		if err = tx.Commit(); err != nil {
			return PgAdmission{}, err
		}
		return PgAdmission{DispatchRef: prior}, nil
	}
	if v.state != "PENDING" {
		return PgAdmission{}, Conflict
	}
	if err := checkTaskCallLimit(ctx, tx, v.id, f, c.Limit); err != nil {
		return PgAdmission{}, err
	}
	r, err := tx.ExecContext(ctx, `INSERT INTO meter.invocation_admissions(tenant_id,invocation_id,dispatch_ref)
 SELECT tenant_id,id,$3 FROM meter.invocations WHERE tenant_id=$1 AND id=$2::uuid AND reservation_expires_at>clock_timestamp() AND $4::timestamptz>clock_timestamp()
 ON CONFLICT DO NOTHING`, p.Tenant, v.id, c.DispatchRef, c.Limit.ValidUntil)
	if err != nil {
		return PgAdmission{}, err
	}
	n, err := r.RowsAffected()
	if err != nil {
		return PgAdmission{}, err
	}
	if n != 1 {
		return PgAdmission{}, Conflict
	}
	if err = tx.Commit(); err != nil {
		return PgAdmission{}, err
	}
	return PgAdmission{DispatchRef: c.DispatchRef, First: true}, nil
}

// checkTaskCallLimit serializes admissions of the same employee/task across
// database connections. The predicate deliberately excludes attempts, claims,
// configuration generations and price versions so a retry cannot reset usage.
// Reservations that were never admitted do not consume a slot. All admitted
// dispatches do, even after final zero usage or an unknown receipt.
func checkTaskCallLimit(ctx context.Context, tx *sql.Tx, invocation string, f TaskExecutionFence, limit TaskCallLimit) error {
	if !limit.matches(f) {
		return PolicyDown
	}
	key := fingerprint([]string{"task-call-admission", f.Tenant, f.Environment, f.Employee, f.TaskID})
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, key); err != nil {
		return err
	}
	var priceMatches, current, held bool
	if err := tx.QueryRowContext(ctx, `SELECT price_version=$3 AND unit=$5, $4::timestamptz>clock_timestamp(),
 EXISTS(SELECT 1 FROM meter.ledger l WHERE l.tenant_id=$1 AND l.invocation_id=$2::uuid AND l.kind='HOLD')
 AND NOT EXISTS(SELECT 1 FROM meter.ledger l WHERE l.tenant_id=$1 AND l.invocation_id=$2::uuid AND l.kind='HOLD' AND l.delta_reserved<>$6)
 FROM meter.invocation_scope WHERE tenant_id=$1 AND invocation_id=$2::uuid`, f.Tenant, invocation, limit.PriceVersion, limit.ValidUntil, limit.Unit, limit.RequiredUnits).Scan(&priceMatches, &current, &held); err != nil {
		return err
	}
	if !current || !priceMatches || !held {
		return Conflict
	}
	var used int64
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM meter.invocation_admissions a
 JOIN meter.invocation_scope s ON (s.tenant_id,s.invocation_id)=(a.tenant_id,a.invocation_id)
 JOIN meter.invocations i ON (i.tenant_id,i.id)=(a.tenant_id,a.invocation_id)
 WHERE a.tenant_id=$1 AND i.environment_ref=$2 AND s.context_kind='TASK' AND s.employee_ref=$3 AND s.task_id=$4
 AND i.resource_ref=$5 AND s.logical_model_ref IS NOT DISTINCT FROM $6 AND s.tool_key IS NOT DISTINCT FROM $7`,
		f.Tenant, f.Environment, f.Employee, f.TaskID, f.ResourceID, nullableText(f.LogicalModel), nullableText(f.ToolKey)).Scan(&used); err != nil {
		return err
	}
	if used >= limit.MaxCalls {
		return OtherQuota
	}
	return nil
}

// MarkUncertain records an admitted invocation with no trusted terminal result.
// It deliberately does not write ledger movements or create another admission.
func (s PostgresReservations) MarkUncertain(ctx context.Context, scope Scope, invocation, reservation, dispatch string) error {
	if err := ids(dispatch); err != nil {
		return err
	}
	tx, v, err := s.beginInvocation(ctx, scope, invocation, reservation)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	prior, err := readDispatch(ctx, tx, scope.Tenant, v.id)
	if err != nil {
		return err
	}
	if prior != dispatch {
		return Conflict
	}
	if v.state != "PENDING" && v.state != "UNKNOWN" {
		return Conflict
	}
	if v.state == "PENDING" {
		if _, err = tx.ExecContext(ctx, `UPDATE meter.invocations SET status='UNKNOWN' WHERE tenant_id=$1 AND id=$2::uuid`, scope.Tenant, v.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func readDispatch(ctx context.Context, tx *sql.Tx, tenant, id string) (string, error) {
	var dispatch string
	err := tx.QueryRowContext(ctx, `SELECT dispatch_ref FROM meter.invocation_admissions WHERE tenant_id=$1 AND invocation_id=$2::uuid`, tenant, id).Scan(&dispatch)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return dispatch, err
}

// TerminalProofKind identifies evidence whose truth must be checked by a
// trusted source adapter before calling Resolve. An unverified timeout is none
// of these. The unadmitted case also establishes a durable not-admitted fence
// by committing the terminal state under the same invocation lock as AdmitTask.
type TerminalProofKind string

const (
	VerifiedUsage         TerminalProofKind = "VERIFIED_USAGE"
	VerifiedZero          TerminalProofKind = "VERIFIED_ZERO"
	PermanentlyUnadmitted TerminalProofKind = "PERMANENTLY_UNADMITTED"
)

type TerminalCommand struct {
	Scope
	InvocationRef, ReservationID, Key                      string
	ProviderRef, DispatchRef, ExternalCallRef, EvidenceRef string
	Kind                                                   TerminalProofKind
	ActualUnits                                            int64
	Unit, PriceVersion                                     string
	OccurredAt                                             time.Time
	// 旧调用没有分项时省略，保持历史命令摘要兼容。
	Measurement *UsageMeasurement `json:",omitempty"`
}

func (c TerminalCommand) valid() error {
	if err := ids(c.Tenant, c.Environment, c.InvocationRef, c.Key, c.ProviderRef, c.EvidenceRef, c.Unit, c.PriceVersion); err != nil {
		return err
	}
	if c.OccurredAt.IsZero() || c.ActualUnits < 0 {
		return Invalid
	}
	// 未取得发送资格的终态不能携带上游消耗分项。
	if c.Measurement != nil {
		if c.Kind == PermanentlyUnadmitted {
			return Invalid
		}
		if err := c.Measurement.validate(c.Kind == VerifiedZero); err != nil {
			return err
		}
	}
	switch c.Kind {
	case VerifiedUsage, VerifiedZero:
		if err := ids(c.DispatchRef, c.ExternalCallRef); err != nil {
			return err
		}
		if c.Kind == VerifiedZero && c.ActualUnits != 0 {
			return Invalid
		}
	case PermanentlyUnadmitted:
		if c.DispatchRef != "" || c.ExternalCallRef != "" || c.ActualUnits != 0 {
			return Invalid
		}
	default:
		return Invalid
	}
	return nil
}

// Resolve records verified final evidence once and releases/settles only the
// original HOLD rows. Current account selection and periods are irrelevant.
func (s PostgresReservations) Resolve(ctx context.Context, c TerminalCommand) (State, error) {
	if err := c.valid(); err != nil {
		return "", err
	}
	c.OccurredAt = c.OccurredAt.UTC()
	tx, v, err := s.beginInvocation(ctx, c.Scope, c.InvocationRef, c.ReservationID)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	digest := fingerprint(c)
	target := Released
	if c.Kind == VerifiedUsage {
		target = Settled
	}
	var key, priorDigest string
	err = tx.QueryRowContext(ctx, `SELECT command_key,input_digest FROM meter.invocation_resolution WHERE tenant_id=$1 AND invocation_id=$2::uuid`, c.Tenant, v.id).Scan(&key, &priorDigest)
	if err == nil {
		if key != c.Key {
			return "", Conflict
		}
		if priorDigest != digest {
			return "", ReplayClash
		}
		if v.state != string(target) {
			return "", Internal
		}
		if err = tx.Commit(); err != nil {
			return "", err
		}
		return target, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if v.state != "PENDING" && v.state != "UNKNOWN" || v.provider != c.ProviderRef {
		return "", Conflict
	}
	dispatch, err := readDispatch(ctx, tx, c.Tenant, v.id)
	if err != nil {
		return "", err
	}
	if dispatch != c.DispatchRef {
		return "", Conflict
	}
	var priceMatches bool
	if err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM meter.invocation_scope WHERE tenant_id=$1 AND invocation_id=$2::uuid AND unit=$3 AND price_version=$4)`, c.Tenant, v.id, c.Unit, c.PriceVersion).Scan(&priceMatches); err != nil {
		return "", err
	}
	if !priceMatches {
		return "", Conflict
	}
	holds, err := readOriginalHolds(ctx, tx, c.Tenant, v.id)
	if err != nil {
		return "", err
	}
	for _, h := range holds {
		var id string
		if err = tx.QueryRowContext(ctx, `SELECT id::text FROM meter.accounts WHERE tenant_id=$1 AND id=$2::uuid FOR UPDATE`, c.Tenant, h.account).Scan(&id); err != nil {
			return "", err
		}
	}
	if err = persistResolution(ctx, tx, c, v.id, target, holds, digest); err != nil {
		return "", err
	}
	if err = tx.Commit(); err != nil {
		return "", err
	}
	return target, nil
}

// 终态、计量分项、原预占分录及幂等回执同事务提交。
// 计量事实只记录到调用行一次；多个额度账户只维护各自账本。
func persistResolution(ctx context.Context, tx *sql.Tx, c TerminalCommand, id string,
	target State, holds []originalHold, digest string) error {
	var usage any
	delta, kind := int64(0), "RELEASE"
	if target == Settled {
		delta, kind = c.ActualUnits, "SETTLE"
	}
	if target == Settled || c.Measurement != nil {
		// 零使用回执仍可有可信分项，但不凭释放状态补造 Token 或成本。
		record := settlementRecord{Settlement: Settlement{ReceiptRef: c.EvidenceRef,
			ActualUnits: c.ActualUnits, Unit: c.Unit, OccurredAt: c.OccurredAt}, Measurement: c.Measurement}
		raw, err := json.Marshal(record)
		if err != nil {
			return err
		}
		usage = string(raw)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE meter.invocations SET status=$3, external_call_id=$4,
 usage=$5::jsonb,evidence_ref=$6,resolved_at=clock_timestamp() WHERE tenant_id=$1 AND id=$2::uuid`,
		c.Tenant, id, string(target), nullableText(c.ExternalCallRef), usage, c.EvidenceRef); err != nil {
		return err
	}
	for _, h := range holds {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meter.ledger(tenant_id,account_id,invocation_id,
 kind,event_key,delta_reserved,delta_settled,reason)
 VALUES ($1,$2::uuid,$3::uuid,$4,$5,-($6::text::numeric),$7,'verified original invocation resolution')`,
			c.Tenant, h.account, id, kind, id+":resolution", h.units, delta); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO meter.invocation_resolution(tenant_id,invocation_id,
 command_key,input_digest,disposition) VALUES ($1,$2::uuid,$3,$4,$5)`, c.Tenant, id, c.Key, digest, string(target))
	return err
}

type originalHold struct{ account, units string }

func readOriginalHolds(ctx context.Context, tx *sql.Tx, tenant, id string) ([]originalHold, error) {
	rows, err := tx.QueryContext(ctx, `SELECT account_id::text,delta_reserved::text FROM meter.ledger WHERE tenant_id=$1 AND invocation_id=$2::uuid AND kind='HOLD' ORDER BY account_id`, tenant, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var holds []originalHold
	for rows.Next() {
		var h originalHold
		if err = rows.Scan(&h.account, &h.units); err != nil {
			return nil, err
		}
		holds = append(holds, h)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	if len(holds) == 0 {
		return nil, Internal
	}
	return holds, nil
}
