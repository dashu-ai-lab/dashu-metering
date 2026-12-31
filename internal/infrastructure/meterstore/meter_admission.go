package meterstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/big"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"

	"github.com/jackc/pgx/v5/pgconn"
)

// 目标结构里账户命中、余额核对与账本写入均只在 meter 单库本地事务内完成。
const (
	selectAccountHits = `SELECT account_id, unit, COALESCE(currency_code, '')
    FROM meter.accounts WHERE environment_ref=$1 AND tenant_id=$2 AND enabled
      AND (subject_ref=$3 OR root_ref=$3)
      AND period_starts_at <= now() AND now() < period_ends_at
    ORDER BY account_id`

	// 主体种类只用于耗尽归因，不据此换账户或改变命中集合。
	readAccountBalance = `SELECT a.account_id, a.absolute_limit::text,
      (SELECT COALESCE(SUM(l.delta), 0)::text FROM meter.ledger l
        WHERE l.environment_ref=a.environment_ref AND l.tenant_id=a.tenant_id
          AND l.account_id=a.account_id), a.subject_kind
    FROM meter.accounts a
    WHERE a.environment_ref=$1 AND a.tenant_id=$2 AND a.account_id = ANY($3::uuid[])
    ORDER BY a.account_id`

	readAdmission = `SELECT dispatch_id, request_digest FROM meter.invocation_admissions
    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3`

	markAdmitted = `UPDATE meter.invocations SET admission_state='ADMITTED', dispatch_id=$3
    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$4
      AND admission_state='NOT_ADMITTED'`

	readCurrentTime = `SELECT now()::text`

	readHeldUnits = `SELECT delta::text FROM meter.ledger
    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3
      AND entry_kind='HOLD' ORDER BY account_id`

	pgSerializationFailure = "40001"
)

// MeterUnitOfWork 把 meter 单库本地事务适配为应用窄端口，不携带第二库连接或出站客户端。
type MeterUnitOfWork struct{ store *MeterStore }

func NewMeterUnitOfWork(store *MeterStore) (*MeterUnitOfWork, error) {
	if store == nil {
		return nil, specconst.Fail(specconst.CodeMisconfigured, "计量库事务端口未装配", nil)
	}
	return &MeterUnitOfWork{store: store}, nil
}

func (u *MeterUnitOfWork) Tx(ctx context.Context, scope application.Scope,
	fn func(application.Tx) error) error {
	err := u.store.Tx(ctx, scope, func(tx *MeterTx) error {
		return fn(coded(tx))
	})
	return infraError(mapHoldError(err))
}

func (u *MeterUnitOfWork) View(ctx context.Context, scope application.Scope,
	fn func(application.View) error) error {
	return infraError(u.store.View(ctx, scope, func(tx *MeterTx) error {
		return fn(coded(tx))
	}))
}

// coded 保证基础设施交给应用层的每个错误都带已登记码与安全描述。
func coded(tx *MeterTx) application.Tx {
	return &codedTx{tx: &admissionTx{tx: tx}}
}

// infraError 把驱动错误收敛为带码错误；上游原文只留在原因链，不作描述或错误码。
func infraError(err error) error {
	if err == nil {
		return nil
	}
	if _, _, ok := specconst.CodeOf(err); ok {
		return err
	}
	code, message := application.Describe(err)
	if code == specconst.CodeDatabase {
		code = MapDBError(err)
	}
	return specconst.Fail(code, message, err)
}

// codedTx 包装窄端口的每个错误出口，保留可诊断原因链。
type codedTx struct{ tx *admissionTx }

func (c *codedTx) Command(ctx context.Context, key application.CommandKey,
	digest string) (application.Receipt, bool, error) {
	receipt, found, err := c.tx.Command(ctx, key, digest)
	return receipt, found, infraError(err)
}

func (c *codedTx) SaveCommand(ctx context.Context, key application.CommandKey,
	receipt application.Receipt) error {
	return infraError(c.tx.SaveCommand(ctx, key, receipt))
}

func (c *codedTx) Accounts(ctx context.Context, scope string) ([]application.AccountHit, error) {
	hits, err := c.tx.Accounts(ctx, scope)
	return hits, infraError(err)
}

func (c *codedTx) Hold(ctx context.Context, facts application.AdmissionFacts) error {
	return infraError(c.tx.Hold(ctx, facts))
}

func (c *codedTx) Admit(ctx context.Context, invocation, dispatch, digest string) (bool, error) {
	first, err := c.tx.Admit(ctx, invocation, dispatch, digest)
	return first, infraError(err)
}

func (c *codedTx) Settle(ctx context.Context, facts application.SettlementFacts) (bool, error) {
	conflict, err := c.tx.Settle(ctx, facts)
	return conflict, infraError(err)
}

func (c *codedTx) Release(ctx context.Context, facts application.ReleaseFacts) (bool, error) {
	conflict, err := c.tx.Release(ctx, facts)
	return conflict, infraError(err)
}

func (c *codedTx) Postpone(ctx context.Context, invocation, now, next string) error {
	return infraError(c.tx.Postpone(ctx, invocation, now, next))
}

func (c *codedTx) Reservation(ctx context.Context, invocation string) (application.ReservationView,
	bool, error) {
	view, found, err := c.tx.Reservation(ctx, invocation)
	return view, found, infraError(err)
}

// admissionTx 把窄端口映射到目标表的具名 SQL；事务外不发起任何网络调用。
type admissionTx struct{ tx *MeterTx }

func (a *admissionTx) Command(ctx context.Context, key application.CommandKey,
	digest string) (application.Receipt, bool, error) {
	row := CommandRow{CallerRef: key.Service, OperationKind: key.Action,
		IdempotencyKey: key.Original, RequestDigest: digest,
		HTTPStatus: specconst.StatusOK, ReceiptStatus: application.ReceiptGranted}
	stored, found, err := a.tx.Command(ctx, row)
	if err != nil || !found {
		return application.Receipt{}, found, err
	}
	return application.Receipt{StatusCode: stored.HTTPStatus, Digest: stored.Digest,
		Body: stored.Receipt}, true, nil
}

func (a *admissionTx) SaveCommand(ctx context.Context, key application.CommandKey,
	receipt application.Receipt) error {
	row := CommandRow{
		CommandID: CommandID(a.tx.scope, key.Service, key.Action, key.Original),
		CallerRef: key.Service, OperationKind: key.Action, IdempotencyKey: key.Original,
		RequestDigest: receipt.Digest, HTTPStatus: receipt.StatusCode,
		ReceiptStatus: application.ReceiptGranted,
	}
	return a.tx.SaveCommand(ctx, row)
}

// Accounts 在准入事务内按可信作用域引用重新计算账户命中，不用预检结果或代理头。
func (a *admissionTx) Accounts(ctx context.Context, scopeKey string) ([]application.AccountHit, error) {
	rows, err := a.tx.tx.QueryContext(ctx, selectAccountHits,
		a.tx.scope.Environment, a.tx.scope.Tenant, scopeKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	hits := make([]application.AccountHit, 0)
	for rows.Next() {
		var hit application.AccountHit
		if err = rows.Scan(&hit.AccountID, &hit.Unit, &hit.Currency); err != nil {
			return nil, err
		}
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}

// Hold 按账户 → 调用 → 作用域 → 账本的固定次序在同事务内提交全账户条件扣减。
func (a *admissionTx) Hold(ctx context.Context, facts application.AdmissionFacts) error {
	_, found, err := a.tx.Reservation(ctx, facts.Invocation)
	if err != nil {
		return err
	}
	if found {
		return application.ErrAdmissionConflict
	}
	ids := make([]string, 0, len(facts.Accounts))
	for _, hit := range facts.Accounts {
		ids = append(ids, hit.AccountID)
	}
	if err = a.tx.LockAccounts(ctx, ids); err != nil {
		return mapHoldError(err)
	}
	if err = checkAccountFreeze(ctx, a.tx, ids); err != nil {
		return err
	}
	if err = checkWholeHold(ctx, a.tx, ids, facts.BoundUnits); err != nil {
		return err
	}
	return a.writeHoldRows(ctx, facts)
}

func checkWholeHold(ctx context.Context, tx *MeterTx, ids []string, boundText string) error {
	bound, err := domain.FixedDecimal(boundText)
	if err != nil {
		return application.ErrAdmissionConflict
	}
	rows, err := tx.tx.QueryContext(ctx, readAccountBalance, tx.scope.Environment,
		tx.scope.Tenant, ids)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen, projectShort, otherShort := 0, false, false
	for rows.Next() {
		var id, limitText, usedText, kind string
		if err = rows.Scan(&id, &limitText, &usedText, &kind); err != nil {
			return err
		}
		limit, errLimit := domain.FixedDecimal(limitText)
		used, errUsed := domain.FixedDecimal(usedText)
		if errLimit != nil || errUsed != nil || new(big.Rat).Sub(limit, used).Cmp(bound) < 0 {
			// 全部命中账户都核对完再归因；项目主体优先，不自动换账户或重试。
			if kind == application.AccountKindProject {
				projectShort = true
			} else {
				otherShort = true
			}
		}
		seen++
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if seen != len(ids) {
		return application.ErrAccountHitsIncomplete
	}
	switch {
	case projectShort:
		return application.ErrProjectQuotaExhausted
	case otherShort:
		return application.ErrQuotaExhausted
	default:
		return nil
	}
}

func (a *admissionTx) writeHoldRows(ctx context.Context, facts application.AdmissionFacts) error {
	if err := a.tx.InsertInvocation(ctx, invocationOf(a.tx.scope, facts)); err != nil {
		return mapHoldError(err)
	}
	if err := a.tx.InsertScope(ctx, scopeOf(facts)); err != nil {
		return mapHoldError(err)
	}
	for _, hit := range facts.Accounts {
		row := LedgerRow{
			LedgerEntryID: CommandID(a.tx.scope, facts.Invocation, "HOLD", hit.AccountID),
			AccountID:     hit.AccountID, InvocationID: facts.Invocation,
			EntryKind: domain.LedgerHold, EventKey: "hold:" + facts.Invocation + ":" + hit.AccountID,
			Delta: facts.BoundUnits, Unit: hit.Unit, Currency: hit.Currency,
			LockedTariffVersion: facts.PriceVersion, PriceSnapshotRef: facts.PriceVersion,
			EvidenceRef: "", OccurredAtUTC: facts.OccurredAtUTC,
		}
		if err := a.tx.AppendLedger(ctx, row); err != nil {
			return mapHoldError(err)
		}
	}
	return nil
}

func invocationOf(scope application.Scope, facts application.AdmissionFacts) InvocationRow {
	return InvocationRow{
		InvocationID:  facts.Invocation,
		ReservationID: CommandID(scope, facts.Invocation, "reservation", ""),
		DispatchID:    facts.Dispatch, EmployeeRef: facts.IdentityRef,
		OrganizationRef: facts.ExecutionBindingRef, ProjectRef: facts.RootTaskRef,
		ModelRef: facts.ModelRef, ProviderRef: facts.ApplicablePolicyRef,
		ResourceVersionRef: facts.ResourceVersionRef, RequestDigest: facts.Digest,
		LockedTariffVersion: facts.PriceVersion, PriceSnapshot: facts.PriceSnapshot,
		ReservationState: domain.StateReserved, AdmissionState: domain.DispatchNone,
		GrantExpiresAtUTC: facts.GrantExpiresAtUTC, NextCheckAtUTC: facts.NextCheckAtUTC,
	}
}

func scopeOf(facts application.AdmissionFacts) ScopeRow {
	hits := make([]string, 0, len(facts.Accounts))
	for _, hit := range facts.Accounts {
		hits = append(hits, hit.AccountID)
	}
	encoded, _ := json.Marshal(hits)
	return ScopeRow{
		InvocationID: facts.Invocation, IdentityRef: facts.IdentityRef,
		ExecutionBindingRef: facts.ExecutionBindingRef, RootTaskRef: facts.RootTaskRef,
		BudgetBasisRef: "", ApplicablePolicyRef: facts.ApplicablePolicyRef,
		AccountHits: string(encoded), ModelVersionRef: facts.ModelRef,
		ResourceVersionRef: facts.ResourceVersionRef, ScopeDigest: facts.Digest,
		ScopeSnapshot: facts.PriceSnapshot, ContextKind: specconst.ModeLiveTask,
	}
}

// Admit 只登记唯一首次发送权与原派发绑定；准入记录不证明已出站。
func (a *admissionTx) Admit(ctx context.Context, invocation, dispatch, digest string) (bool, error) {
	var savedDispatch, savedDigest string
	err := a.tx.tx.QueryRowContext(ctx, readAdmission, a.tx.scope.Environment,
		a.tx.scope.Tenant, invocation).Scan(&savedDispatch, &savedDigest)
	if err == nil {
		if savedDispatch != dispatch || savedDigest != digest {
			return false, application.ErrAdmissionConflict
		}
		return false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	return a.insertAdmission(ctx, invocation, dispatch, digest)
}

func (a *admissionTx) insertAdmission(ctx context.Context, invocation, dispatch, digest string) (bool, error) {
	inv, found, err := a.tx.Reservation(ctx, invocation)
	if err != nil || !found {
		return false, errors.Join(err, application.ErrAdmissionConflict)
	}
	var admittedAt string
	if err = a.tx.tx.QueryRowContext(ctx, readCurrentTime).Scan(&admittedAt); err != nil {
		return false, err
	}
	row := AdmissionRow{InvocationID: invocation, DispatchID: dispatch,
		RequestDigest: digest, GrantExpiresAtUTC: inv.GrantExpiresAtUTC,
		Decision: domain.DispatchAdmitted, AdmittedAtUTC: admittedAt}
	if err = a.tx.InsertAdmission(ctx, row); err != nil {
		return false, mapHoldError(err)
	}
	_, err = a.tx.tx.ExecContext(ctx, markAdmitted, a.tx.scope.Environment,
		a.tx.scope.Tenant, dispatch, invocation)
	return err == nil, err
}

// Reservation 只读回查原锁价上界与全额 HOLD；状态组合或定点占额不自洽即失败关闭。
func (a *admissionTx) Reservation(ctx context.Context, invocation string) (application.ReservationView,
	bool, error) {
	row, found, err := a.tx.Reservation(ctx, invocation)
	if err != nil || !found {
		return application.ReservationView{}, found, err
	}
	if !domain.ValidStatePair(row.ReservationState, row.AdmissionState) {
		return application.ReservationView{}, false, application.ErrReservationInconsistent
	}
	held, err := a.heldUnits(ctx, invocation)
	if err != nil {
		return application.ReservationView{}, false, err
	}
	var snapshot struct {
		BoundUnits string `json:"bound_units"`
	}
	if err = json.Unmarshal([]byte(row.PriceSnapshot), &snapshot); err != nil {
		return application.ReservationView{}, false, application.ErrReservationInconsistent
	}
	if (row.ReservationState == domain.StateReserved ||
		row.ReservationState == domain.StateReconciling) &&
		(snapshot.BoundUnits == "" || !domain.EqualDecimal(snapshot.BoundUnits, held)) {
		return application.ReservationView{}, false, application.ErrReservationInconsistent
	}
	return application.ReservationView{InvocationID: invocation, State: row.ReservationState,
		DispatchState: row.AdmissionState, BoundUnits: snapshot.BoundUnits, HeldUnits: held,
		PriceSnapshot: row.PriceSnapshot, NextCheckAtUTC: row.NextCheckAtUTC}, true, nil
}

// heldUnits 逐原账户核验完整 HOLD，不跨账户求和或按字符串比较定点占额。
func (a *admissionTx) heldUnits(ctx context.Context, invocation string) (string, error) {
	rows, err := a.tx.tx.QueryContext(ctx, readHeldUnits, a.tx.scope.Environment,
		a.tx.scope.Tenant, invocation)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	held := ""
	count := 0
	for rows.Next() {
		var delta string
		if err = rows.Scan(&delta); err != nil {
			return "", err
		}
		if held == "" {
			held = delta
		} else if !domain.EqualDecimal(held, delta) {
			return "", application.ErrReservationInconsistent
		}
		count++
	}
	if err = rows.Err(); err != nil {
		return "", err
	}
	if count == 0 {
		return "", application.ErrReservationInconsistent
	}
	return held, nil
}

func mapHoldError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		switch pg.Code {
		case pgUniqueViolation, pgSerializationFailure:
			return application.ErrAdmissionConflict
		case pgForeignKeyViolation, pgCheckViolation:
			return application.ErrAccountHitsIncomplete
		}
	}
	return err
}
