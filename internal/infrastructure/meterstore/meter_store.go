package meterstore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"

	"github.com/jackc/pgx/v5/pgconn"
)

// 目标结构的账务行；字段名与 database/meter/schema.sql 逐列对应，不保留旧列口径。
type AccountRow struct {
	AccountID, SubjectKind, SubjectRef, RootRef, Unit, Currency string
	StartsAtUTC, EndsAtUTC, AbsoluteLimit                       string
	ConfigRevision                                              int64
	Enabled                                                     bool
}

// InvocationRow 是两条状态轴、不可变锁价快照与派发绑定的目标列投影。
type InvocationRow struct {
	InvocationID, ReservationID, DispatchID           string
	EmployeeRef, OrganizationRef, ProjectRef          string
	ModelRef, ProviderRef, ResourceVersionRef         string
	RequestDigest, LockedTariffVersion, PriceSnapshot string
	ReservationState, AdmissionState                  string
	GrantExpiresAtUTC, NextCheckAtUTC, ReceiptRef     string
}

// ScopeRow 是准入时重新计算并持久的适用范围快照，不存任务／身份镜像。
type ScopeRow struct {
	InvocationID, IdentityRef, ExecutionBindingRef, RootTaskRef string
	BudgetBasisRef, ApplicablePolicyRef, AccountHits            string
	ModelVersionRef, ResourceVersionRef, ScopeDigest            string
	ScopeSnapshot, ContextKind, OrganizationSnapshotRef         string
}

// AdmissionRow 是唯一首次发送权与原派发绑定的目标列投影。
type AdmissionRow struct {
	InvocationID, DispatchID, RequestDigest string
	GrantExpiresAtUTC, ExecutionFenceRef    string
	Decision, AdmittedAtUTC                 string
	OriginalReceiptRef, AuditIntentRef      string
}

// ResolutionRow 是最终用量、冲突证据与恢复决定的目标列投影。
type ResolutionRow struct {
	InvocationID, EvidenceRef, EvidenceKind, FinalUsage string
	BillingCertainty, TerminalState                     string
	ConflictEvidenceRef, RecoveryDecisionRef            string
	RecoveryConsumedAtUTC, OccurredAtUTC                string
}

// LedgerRow 是 append-only 账项目标列投影；Delta 为定点十进制字符串。
type LedgerRow struct {
	LedgerEntryID, AccountID, InvocationID, EntryKind, EventKey string
	Delta, Unit, Currency, LockedTariffVersion                  string
	PriceSnapshotRef, EvidenceRef, OccurredAtUTC                string
}

// CommandRow 是持久命令去重与稳定回执的目标列投影。
type CommandRow struct {
	CommandID, CallerRef, OperationKind, IdempotencyKey string
	RequestDigest, ReceiptStatus, AuditIntentRef        string
	HTTPStatus                                          int
	Receipt                                             []byte
}

// ReceiptRow 是原键查回的稳定回执，不缓存临时错误。
type ReceiptRow struct {
	HTTPStatus int
	Digest     string
	Status     string
	Receipt    []byte
}

// MeterStore 只连接 meter 单库；所有事务为本地事务，固定加锁顺序为账户 → 调用 → 命令。
type MeterStore struct{ db *sql.DB }

func NewMeterStore(db *sql.DB) (*MeterStore, error) {
	if db == nil {
		return nil, specconst.Fail(specconst.CodeMisconfigured, "计量库仓储未装配", nil)
	}
	return &MeterStore{db: db}, nil
}

// Tx 在同一本地事务内执行回调；外部网络调用必须在事务外。
func (s *MeterStore) Tx(ctx context.Context, scope application.Scope, fn func(*MeterTx) error) error {
	if scope.Tenant == "" || scope.Environment == "" {
		return specconst.Fail(specconst.CodeBadValue, "缺少可信作用域", nil)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return err
	}
	if err = fn(&MeterTx{tx: tx, scope: scope}); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// View 用只读事务提供余额与调用投影，不从滞后副本读取即时权限。
func (s *MeterStore) View(ctx context.Context, scope application.Scope, fn func(*MeterTx) error) error {
	if scope.Tenant == "" || scope.Environment == "" {
		return specconst.Fail(specconst.CodeBadValue, "缺少可信作用域", nil)
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	return fn(&MeterTx{tx: tx, scope: scope})
}

// MeterTx 把作用域固定为受信上下文，所有 SQL 均带 environment_ref／tenant_id 组合键。
type MeterTx struct {
	tx    *sql.Tx
	scope application.Scope
}

const insertAccount = `INSERT INTO meter.accounts
    (environment_ref, tenant_id, account_id, subject_kind, subject_ref, root_ref,
     unit, currency_code, period_starts_at, period_ends_at, absolute_limit,
     config_revision, enabled)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13)`

const lockAccounts = `SELECT account_id FROM meter.accounts
    WHERE environment_ref=$1 AND tenant_id=$2 AND account_id = ANY($3::uuid[])
    ORDER BY account_id FOR UPDATE`

const insertInvocation = `INSERT INTO meter.invocations
    (environment_ref, tenant_id, invocation_id, reservation_id, dispatch_id,
     employee_ref, organization_ref, project_ref, model_ref, provider_ref,
     resource_version_ref, request_digest, locked_tariff_version, price_snapshot,
     reservation_state, admission_state, grant_expires_at, next_check_at, receipt_ref)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19)`

const insertScope = `INSERT INTO meter.invocation_scope
    (environment_ref, tenant_id, invocation_id, identity_ref, execution_binding_ref,
     root_task_ref, budget_basis_ref, applicable_policy_ref, account_hits,
     model_version_ref, resource_version_ref, scope_digest, scope_snapshot,
     context_kind, organization_snapshot_ref)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15)`

const insertAdmission = `INSERT INTO meter.invocation_admissions
    (environment_ref, tenant_id, invocation_id, dispatch_id, request_digest,
     grant_expires_at, execution_fence_ref, admission_decision, admitted_at,
     original_receipt_ref, audit_intent_ref)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`

const insertResolution = `INSERT INTO meter.invocation_resolution
    (environment_ref, tenant_id, invocation_id, evidence_ref, evidence_kind,
     final_usage, billing_certainty, terminal_state, conflict_evidence_ref,
     recovery_decision_ref, recovery_consumed_at, occurred_at)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`

const appendLedger = `INSERT INTO meter.ledger
    (environment_ref, tenant_id, ledger_entry_id, account_id, invocation_id,
     entry_kind, event_key, delta, unit, currency_code, locked_tariff_version,
     price_snapshot_ref, evidence_ref, occurred_at)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14)`

const lookupCommand = `SELECT request_digest, http_status, receipt_status FROM meter.reservation_commands
    WHERE environment_ref=$1 AND tenant_id=$2 AND caller_ref=$3
      AND operation_kind=$4 AND idempotency_key=$5`

const insertCommand = `INSERT INTO meter.reservation_commands
    (environment_ref, tenant_id, command_id, caller_ref, operation_kind,
     idempotency_key, request_digest, http_status, receipt_status, audit_intent_ref)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`

const readReservation = `SELECT reservation_state, admission_state, request_digest,
    locked_tariff_version, price_snapshot, COALESCE(next_check_at::text, ''), receipt_ref,
    COALESCE(dispatch_id, ''), COALESCE(grant_expires_at::text, '')
    FROM meter.invocations WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3`

// InsertAccount 写硬额度账户；作用域组合主键与业务唯一键由目标结构兜底。
func (t *MeterTx) InsertAccount(ctx context.Context, row AccountRow) error {
	_, err := t.tx.ExecContext(ctx, insertAccount, t.scope.Environment, t.scope.Tenant,
		row.AccountID, row.SubjectKind, row.SubjectRef, row.RootRef, row.Unit, row.Currency,
		row.StartsAtUTC, row.EndsAtUTC, row.AbsoluteLimit, row.ConfigRevision, row.Enabled)
	return err
}

// LockAccounts 按 account_id 升序加行锁，是固定加锁顺序的第一步。
func (t *MeterTx) LockAccounts(ctx context.Context, ids []string) error {
	rows, err := t.tx.QueryContext(ctx, lockAccounts, t.scope.Environment, t.scope.Tenant, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	found := 0
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		found++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if found != len(ids) {
		return specconst.Fail(specconst.CodeDependency, "账户命中不完整", nil)
	}
	return nil
}

func (t *MeterTx) InsertInvocation(ctx context.Context, row InvocationRow) error {
	_, err := t.tx.ExecContext(ctx, insertInvocation, t.args(row.InvocationID, row.ReservationID,
		row.DispatchID, row.EmployeeRef, row.OrganizationRef, row.ProjectRef, row.ModelRef,
		row.ProviderRef, row.ResourceVersionRef, row.RequestDigest, row.LockedTariffVersion,
		row.PriceSnapshot, row.ReservationState, row.AdmissionState, row.GrantExpiresAtUTC,
		row.NextCheckAtUTC, row.ReceiptRef)...)
	return err
}

func (t *MeterTx) InsertScope(ctx context.Context, row ScopeRow) error {
	_, err := t.tx.ExecContext(ctx, insertScope, t.args(row.InvocationID, row.IdentityRef,
		row.ExecutionBindingRef, row.RootTaskRef, row.BudgetBasisRef, row.ApplicablePolicyRef,
		row.AccountHits, row.ModelVersionRef, row.ResourceVersionRef, row.ScopeDigest,
		row.ScopeSnapshot, row.ContextKind, row.OrganizationSnapshotRef)...)
	return err
}

func (t *MeterTx) InsertAdmission(ctx context.Context, row AdmissionRow) error {
	_, err := t.tx.ExecContext(ctx, insertAdmission, t.args(row.InvocationID, row.DispatchID,
		row.RequestDigest, row.GrantExpiresAtUTC, row.ExecutionFenceRef, row.Decision,
		row.AdmittedAtUTC, row.OriginalReceiptRef, row.AuditIntentRef)...)
	return err
}

func (t *MeterTx) InsertResolution(ctx context.Context, row ResolutionRow) error {
	_, err := t.tx.ExecContext(ctx, insertResolution, t.args(row.InvocationID, row.EvidenceRef,
		row.EvidenceKind, row.FinalUsage, row.BillingCertainty, row.TerminalState,
		row.ConflictEvidenceRef, row.RecoveryDecisionRef, row.RecoveryConsumedAtUTC,
		row.OccurredAtUTC)...)
	return err
}

// AppendLedger 只追加账项；重复事件键、同调用双 HOLD 与原地改账由目标约束／触发器拒绝。
func (t *MeterTx) AppendLedger(ctx context.Context, row LedgerRow) error {
	_, err := t.tx.ExecContext(ctx, appendLedger, t.args(row.LedgerEntryID, row.AccountID,
		row.InvocationID, row.EntryKind, row.EventKey, row.Delta, row.Unit, row.Currency,
		row.LockedTariffVersion, row.PriceSnapshotRef, row.EvidenceRef, row.OccurredAtUTC)...)
	return err
}

// Command 先核对原键再判账务状态；同键异参由调用方按 409002 拒绝，不换键重放。
func (t *MeterTx) Command(ctx context.Context, row CommandRow) (ReceiptRow, bool, error) {
	out := ReceiptRow{}
	err := t.tx.QueryRowContext(ctx, lookupCommand, t.scope.Environment, t.scope.Tenant,
		row.CallerRef, row.OperationKind, row.IdempotencyKey).Scan(
		&out.Digest, &out.HTTPStatus, &out.Status)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	if err != nil {
		return out, false, err
	}
	return out, true, nil
}

func (t *MeterTx) SaveCommand(ctx context.Context, row CommandRow) error {
	_, err := t.tx.ExecContext(ctx, insertCommand, t.scope.Environment, t.scope.Tenant,
		row.CommandID, row.CallerRef, row.OperationKind, row.IdempotencyKey,
		row.RequestDigest, row.HTTPStatus, row.ReceiptStatus, row.AuditIntentRef)
	return err
}

// Reservation 读回两条状态轴与锁价事实，不推断最终实耗。
func (t *MeterTx) Reservation(ctx context.Context, id string) (InvocationRow, bool, error) {
	row := InvocationRow{InvocationID: id}
	err := t.tx.QueryRowContext(ctx, readReservation, t.scope.Environment, t.scope.Tenant, id).Scan(
		&row.ReservationState, &row.AdmissionState, &row.RequestDigest,
		&row.LockedTariffVersion, &row.PriceSnapshot, &row.NextCheckAtUTC, &row.ReceiptRef,
		&row.DispatchID, &row.GrantExpiresAtUTC)
	if errors.Is(err, sql.ErrNoRows) {
		return row, false, nil
	}
	return row, err == nil, err
}

func (t *MeterTx) args(values ...string) []any {
	out := make([]any, 0, len(values)+2)
	out = append(out, t.scope.Environment, t.scope.Tenant)
	for _, v := range values {
		out = append(out, v)
	}
	return out
}

// CommandID 由键域派生稳定 uuid 形态命令 ID，避免重试换键产生第二份持久命令。
func CommandID(scope application.Scope, caller, action, key string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{scope.Environment, scope.Tenant,
		caller, action, key}, "|")))
	p := hex.EncodeToString(sum[:16])
	return p[:8] + "-" + p[8:12] + "-" + p[12:16] + "-" + p[16:20] + "-" + p[20:]
}

// 只把可确证的 SQLSTATE 约束冲突纳入映射，其余状态保持失败关闭。
const (
	pgUniqueViolation     = "23505"
	pgExclusionViolation  = "23P01"
	pgForeignKeyViolation = "23503"
	pgCheckViolation      = "23514"
)

// MapDBError 只把可确证的数据库约束映射为已登记错误码，其余按依赖不可用失败关闭。
func MapDBError(err error) int {
	if err == nil {
		return specconst.CodeSuccess
	}
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case pgUniqueViolation, pgExclusionViolation:
			return specconst.CodeConflict
		case pgForeignKeyViolation:
			return specconst.CodeNotFound
		case pgCheckViolation:
			return specconst.CodeBadValue
		}
	}
	return specconst.CodeDatabase
}
