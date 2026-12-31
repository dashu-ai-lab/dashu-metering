package meterstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"

	"github.com/jackc/pgx/v5/pgconn"
)

var errQuotaStoreDown = specconst.Fail(specconst.CodeDatabase, "调额命令仓储不可用", nil)

// 命令表承载审批输入摘要引用、办理标识与两轴回执；不新增第 9 张基线表。
const insertQuotaCommand = `INSERT INTO meter.reservation_commands
    (environment_ref, tenant_id, command_id, caller_ref, operation_kind,
     idempotency_key, request_digest, http_status, receipt_status, handling_ref,
     audit_intent_ref)
    VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)`

// 原键重放核对只读请求摘要与原审批标识，不推断前次申请是否执行。
const selectRequestByKey = `SELECT request_digest, handling_ref FROM meter.reservation_commands
    WHERE environment_ref=$1 AND tenant_id=$2 AND operation_kind=$3 AND command_id=$4`

const selectApprovalByDigest = `SELECT handling_ref, audit_intent_ref, receipt_status
    FROM meter.reservation_commands WHERE environment_ref=$1 AND tenant_id=$2
      AND operation_kind=$3 AND request_digest=$4 AND receipt_status='PENDING'`

const selectFulfillmentByID = `SELECT receipt_status, audit_intent_ref
    FROM meter.reservation_commands WHERE environment_ref=$1 AND tenant_id=$2
      AND operation_kind=$3 AND handling_ref=$4`

const selectReceiptByApproval = `SELECT handling_ref, receipt_status, request_digest
    FROM meter.reservation_commands WHERE environment_ref=$1 AND tenant_id=$2
      AND operation_kind=$3 AND audit_intent_ref=$4`

// 账户行锁在计量本地事务内只锁 meter.accounts，账本差额由 LATERAL 只读汇总。
const quotaAccountForUpdate = `SELECT a.config_revision::text, a.absolute_limit::text, a.unit,
    COALESCE(l.settled, 0)::text, (COALESCE(l.held, 0) + COALESCE(l.released, 0))::text
    FROM meter.accounts a
    LEFT JOIN LATERAL (
        SELECT COALESCE(sum(delta) FILTER (WHERE entry_kind='SETTLEMENT'), 0) AS settled,
               COALESCE(sum(delta) FILTER (WHERE entry_kind='HOLD'), 0) AS held,
               COALESCE(sum(delta) FILTER (WHERE entry_kind IN ('RELEASE','REVERSAL')), 0)
                   AS released
        FROM meter.ledger l
        WHERE l.environment_ref=a.environment_ref AND l.tenant_id=a.tenant_id
          AND l.account_id=a.account_id
    ) l ON true
    WHERE a.environment_ref=$1 AND a.tenant_id=$2 AND a.account_id=$3::uuid
    FOR UPDATE OF a`

const quotaUpdateAccount = `UPDATE meter.accounts SET absolute_limit=$3::numeric,
    config_revision=config_revision+1, updated_at=now()
    WHERE environment_ref=$1 AND tenant_id=$2 AND account_id=$4::uuid
      AND config_revision=$5::bigint`

const quotaKeyConflictSQL = `SELECT count(*) FROM meter.accounts
    WHERE environment_ref=$1 AND tenant_id=$2 AND subject_ref=$3 AND unit=$4
      AND root_ref=$5 AND tstzrange(period_starts_at, period_ends_at, '[)') &&
        tstzrange($6::timestamptz, $7::timestamptz, '[)')`

// QuotaChangeStore 把审批输入登记、办理重验与回执读回收敛在 meter 单库本地事务。
type QuotaChangeStore struct{ db *sql.DB }

func NewQuotaChangeStore(db *sql.DB) (*QuotaChangeStore, error) {
	if db == nil {
		return nil, errQuotaStoreDown
	}
	return &QuotaChangeStore{db: db}, nil
}

func (s *QuotaChangeStore) tx(ctx context.Context, scope application.Scope,
	fn func(*sql.Tx) error) error {
	if s == nil || s.db == nil || scope.Tenant == "" || scope.Environment == "" {
		return errQuotaStoreDown
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelSerializable})
	if err != nil {
		return infraError(err)
	}
	if err = fn(tx); err != nil {
		_ = tx.Rollback()
		return infraError(err)
	}
	return infraError(tx.Commit())
}

// RequestDigest 按持久命令键读回原摘要与审批标识；同键异交由调用方按 409002 拒绝。
func (s *QuotaChangeStore) RequestDigest(ctx context.Context, scope application.Scope,
	facts application.QuotaChangeFacts) (string, string, bool, error) {
	if s == nil || s.db == nil || scope.Tenant == "" || scope.Environment == "" {
		return "", "", false, errQuotaStoreDown
	}
	var digest, approvalID string
	err := s.db.QueryRowContext(ctx, selectRequestByKey, scope.Environment, scope.Tenant,
		application.QuotaRequestKind,
		CommandID(scope, facts.Key.Service, facts.Key.Action, facts.Key.Original)).Scan(&digest, &approvalID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, infraError(err)
	}
	return digest, approvalID, true, nil
}

// SaveApproval 只写命令表；申请链路 0 次账户／账本写入，同键异参不覆盖原登记。
func (s *QuotaChangeStore) SaveApproval(ctx context.Context, scope application.Scope,
	facts application.QuotaChangeFacts, approvalID string) error {
	stored, _, found, err := s.RequestDigest(ctx, scope, facts)
	if err != nil {
		return err
	}
	if found {
		if stored != facts.Digest {
			return application.ErrReplayClash
		}
		return nil
	}
	ref, err := application.EncodeRef(facts.Ref())
	if err != nil {
		return err
	}
	err = s.tx(ctx, scope, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, insertQuotaCommand, scope.Environment, scope.Tenant,
			CommandID(scope, facts.Key.Service, facts.Key.Action, facts.Key.Original),
			facts.Key.Service, application.QuotaRequestKind, facts.Key.Original,
			facts.Digest, specconst.StatusCreated, "PENDING", approvalID, ref)
		if isUniqueViolation(err) {
			return application.ErrReplayClash
		}
		return err
	})
	if !errors.Is(err, application.ErrReplayClash) {
		return err
	}
	// 并发同键插入后回滚，再按已登记摘要区分同参恢复与异参冲突。
	stored, _, found, checkErr := s.RequestDigest(ctx, scope, facts)
	if checkErr != nil {
		return checkErr
	}
	if found && stored == facts.Digest {
		return nil
	}
	return application.ErrReplayClash
}

// Apply 在同一本地事务内查原办理、读原审批摘要、重验并持久裁决或恢复原回执。
func (s *QuotaChangeStore) Apply(ctx context.Context, scope application.Scope,
	facts application.FulfillmentFacts) (application.FulfillmentOutcome, error) {
	var out application.FulfillmentOutcome
	err := s.tx(ctx, scope, func(tx *sql.Tx) error {
		result, err := applyInTx(ctx, tx, scope, facts)
		out = result
		return err
	})
	return out, err
}

func applyInTx(ctx context.Context, tx *sql.Tx, scope application.Scope,
	facts application.FulfillmentFacts) (application.FulfillmentOutcome, error) {
	status, approvalID, err := lookupFulfillment(ctx, tx, scope, facts)
	if err != nil {
		return application.FulfillmentOutcome{}, err
	}
	if status != "" {
		return recoveredOutcome(ctx, tx, scope, facts, status, approvalID)
	}
	ref, loadedID, err := loadApprovalInput(ctx, tx, scope, facts.InputDigest)
	if err != nil {
		return application.FulfillmentOutcome{}, err
	}
	if loadedID != facts.ApprovalID {
		return application.FulfillmentOutcome{}, application.ErrApprovalNotFound
	}
	accountID, reason, err := revalidate(ctx, tx, scope, ref, facts)
	if err != nil {
		return application.FulfillmentOutcome{}, err
	}
	status = notAppliedStatus(reason)
	if reason == "" {
		status = appliedStatus(accountID)
	}
	if err = persistOutcome(ctx, tx, scope, facts, loadedID, status); err != nil {
		return application.FulfillmentOutcome{}, err
	}
	balance, err := appliedBalance(ctx, tx, scope, accountID, reason)
	if err != nil {
		return application.FulfillmentOutcome{}, err
	}
	return outcomeFrom(status, facts, balance), nil
}

func lookupFulfillment(ctx context.Context, tx *sql.Tx, scope application.Scope,
	facts application.FulfillmentFacts) (string, string, error) {
	var status, approvalID string
	err := tx.QueryRowContext(ctx, selectFulfillmentByID, scope.Environment,
		scope.Tenant, application.QuotaFulfillKind, facts.FulfillmentID).Scan(&status, &approvalID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return status, approvalID, err
}

func loadApprovalInput(ctx context.Context, tx *sql.Tx, scope application.Scope,
	digest string) (application.ApprovalInputRef, string, error) {
	var approvalID, raw, status string
	err := tx.QueryRowContext(ctx, selectApprovalByDigest, scope.Environment,
		scope.Tenant, application.QuotaRequestKind, digest).Scan(&approvalID, &raw, &status)
	if errors.Is(err, sql.ErrNoRows) || status != "PENDING" {
		return application.ApprovalInputRef{}, "", application.ErrApprovalNotFound
	}
	if err != nil {
		return application.ApprovalInputRef{}, "", err
	}
	var ref application.ApprovalInputRef
	if err = json.Unmarshal([]byte(raw), &ref); err != nil ||
		ref.AbsoluteLimit == "" || ref.ObjectID == "" {
		return application.ApprovalInputRef{}, "", application.ErrApprovalNotFound
	}
	return ref, approvalID, nil
}

// revalidate 在行锁内重验基线或新建唯一键、已结算加持有额；不清除未决占额。
func revalidate(ctx context.Context, tx *sql.Tx, scope application.Scope,
	ref application.ApprovalInputRef, facts application.FulfillmentFacts) (string, string, error) {
	if ref.NewAccount {
		return revalidateNewAccount(ctx, tx, scope, ref, facts)
	}
	return revalidateExistingAccount(ctx, tx, scope, ref)
}

func revalidateExistingAccount(ctx context.Context, tx *sql.Tx, scope application.Scope,
	ref application.ApprovalInputRef) (string, string, error) {
	var revision, limit, unit, settled, reserved string
	err := tx.QueryRowContext(ctx, quotaAccountForUpdate, scope.Environment, scope.Tenant,
		ref.ObjectID).Scan(&revision, &limit, &unit, &settled, &reserved)
	if errors.Is(err, sql.ErrNoRows) {
		return "", application.ReasonBaselineChanged, nil
	}
	if err != nil || revision != ref.ObjectVersion || unit != ref.Window.Unit {
		if err != nil {
			return "", "", err
		}
		return "", application.ReasonBaselineChanged, nil
	}
	if _, err := domain.FixedDecimal(limit); err != nil {
		return "", application.ReasonBaselineChanged, nil
	}
	if lessThanUsed(ref.AbsoluteLimit, settled, reserved) {
		return "", application.ReasonBelowSettled, nil
	}
	_, err = tx.ExecContext(ctx, quotaUpdateAccount, scope.Environment, scope.Tenant,
		ref.AbsoluteLimit, ref.ObjectID, revision)
	return ref.ObjectID, "", err
}

func lessThanUsed(limit, settled, reserved string) bool {
	value, err := domain.FixedDecimal(limit)
	if err != nil {
		return true
	}
	for _, text := range []string{settled, reserved} {
		part, e := domain.FixedDecimal(text)
		if e != nil {
			return true
		}
		value.Sub(value, part)
	}
	return value.Sign() < 0
}

func revalidateNewAccount(ctx context.Context, tx *sql.Tx, scope application.Scope,
	ref application.ApprovalInputRef, facts application.FulfillmentFacts) (string, string, error) {
	var count int
	err := tx.QueryRowContext(ctx, quotaKeyConflictSQL, scope.Environment, scope.Tenant,
		ref.Window.SubjectRef, ref.Window.Unit, ref.Window.ScopeRef,
		ref.Window.StartsAtUTC, ref.Window.EndsAtUTC).Scan(&count)
	if err != nil {
		return "", "", err
	}
	if count != 0 {
		return "", application.ReasonKeyConflict, nil
	}
	id := CommandID(scope, facts.Key.Service, application.QuotaFulfillKind, facts.FulfillmentID)
	_, err = tx.ExecContext(ctx, insertAccount, scope.Environment, scope.Tenant, id,
		ref.SubjectKind, ref.Window.SubjectRef, ref.Window.ScopeRef, ref.Window.Unit, "",
		ref.Window.StartsAtUTC, ref.Window.EndsAtUTC, ref.AbsoluteLimit, 1, true)
	return "", id, err
}

func persistOutcome(ctx context.Context, tx *sql.Tx, scope application.Scope,
	facts application.FulfillmentFacts, approvalID, status string) error {
	httpStatus := specconst.StatusOK
	if strings.HasPrefix(status, application.ApplicationNotApplied) {
		httpStatus = specconst.StatusOf(specconst.CodeConflict)
	}
	_, err := tx.ExecContext(ctx, insertQuotaCommand, scope.Environment, scope.Tenant,
		CommandID(scope, facts.Key.Service, facts.Key.Action, facts.Key.Original),
		facts.Key.Service, application.QuotaFulfillKind, facts.Key.Original,
		facts.InputDigest, httpStatus, status, facts.FulfillmentID, approvalID)
	return err
}

func appliedBalance(ctx context.Context, tx *sql.Tx, scope application.Scope,
	accountID, reason string) (*application.BalanceFacts, error) {
	if reason != "" || accountID == "" {
		return nil, nil
	}
	var facts application.BalanceFacts
	err := tx.QueryRowContext(ctx, quotaBalanceSQL, scope.Environment, scope.Tenant,
		accountID).Scan(&facts.AccountID, &facts.Unit, &facts.Limit,
		&facts.ConfigRevision, &facts.Settled, &facts.Reserved, &facts.AsOfUTC)
	if err != nil {
		return nil, err
	}
	facts.Remaining, err = domain.Remaining(facts.Limit, facts.Settled, facts.Reserved)
	return &facts, err
}

func recoveredOutcome(ctx context.Context, tx *sql.Tx, scope application.Scope,
	facts application.FulfillmentFacts, status, approvalID string) (application.FulfillmentOutcome, error) {
	if approvalID != facts.ApprovalID {
		return application.FulfillmentOutcome{}, application.ErrApprovalNotFound
	}
	accountID := ""
	if prefix, id, ok := strings.Cut(status, ":"); ok && prefix == application.ApplicationApplied {
		accountID = id
	}
	balance, err := appliedBalance(ctx, tx, scope, accountID, notAppliedReason(status))
	if err != nil {
		return application.FulfillmentOutcome{}, err
	}
	return outcomeFrom(status, facts, balance), nil
}

func outcomeFrom(status string, facts application.FulfillmentFacts,
	balance *application.BalanceFacts) application.FulfillmentOutcome {
	receipt := application.ReceiptFacts{ApprovalID: facts.ApprovalID,
		FulfillmentID: &facts.FulfillmentID, ConsumptionState: application.ConsumptionConsumed,
		ApplicationState: application.ApplicationApplied, Balance: balance}
	if reason := notAppliedReason(status); reason != "" {
		receipt.ApplicationState, receipt.ReasonCode, receipt.Balance =
			application.ApplicationNotApplied, &reason, nil
		return application.FulfillmentOutcome{Receipt: receipt, Code: specconst.CodeConflict}
	}
	return application.FulfillmentOutcome{Receipt: receipt, Balance: balance}
}

func appliedStatus(accountID string) string {
	return application.ApplicationApplied + ":" + accountID
}

func notAppliedStatus(reason string) string {
	return application.ApplicationNotApplied + ":" + reason
}

func notAppliedReason(status string) string {
	if !strings.HasPrefix(status, application.ApplicationNotApplied+":") {
		return ""
	}
	return strings.TrimPrefix(status, application.ApplicationNotApplied+":")
}

// Receipt 只按原审批关联读回持久办理状态，不聚合其他来源或猜测业务状态。
func (s *QuotaChangeStore) Receipt(ctx context.Context, scope application.Scope,
	approvalID string) (application.ReceiptFacts, bool, error) {
	if s == nil || s.db == nil || scope.Tenant == "" || scope.Environment == "" {
		return application.ReceiptFacts{}, false, errQuotaStoreDown
	}
	var fulfillmentID, status, digest string
	err := s.db.QueryRowContext(ctx, selectReceiptByApproval, scope.Environment,
		scope.Tenant, application.QuotaFulfillKind, approvalID).Scan(&fulfillmentID, &status, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return application.ReceiptFacts{}, false, nil
	}
	if err != nil {
		return application.ReceiptFacts{}, false, infraError(err)
	}
	out := application.ReceiptFacts{ApprovalID: approvalID, FulfillmentID: &fulfillmentID,
		ApplicationState: application.ApplicationApplied}
	if reason := notAppliedReason(status); reason != "" {
		out.ApplicationState, out.ReasonCode = application.ApplicationNotApplied, &reason
	}
	return out, true, nil
}

func isUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == pgUniqueViolation
}
