package meterstore

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
)

// 结算、释放与永久围栏全部在 meter 单库本地事务内闭合；事务外不发起网络或费率库调用。
// 账本只追加：SETTLEMENT 记可信实耗，REVERSAL／RELEASE 冲减原占额，终态由条件更新兜底。
const (
	readFinalizationState = `SELECT reservation_state, admission_state,
	    locked_tariff_version, price_snapshot::text, COALESCE(receipt_ref, ''),
	    COALESCE(dispatch_id, ''), COALESCE(grant_expires_at::text, '')
	    FROM meter.invocations WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3`

	readHoldRows = `SELECT account_id, unit, COALESCE(currency_code, ''), delta::text,
	    COALESCE(locked_tariff_version, ''), COALESCE(price_snapshot_ref, '')
	    FROM meter.ledger WHERE environment_ref=$1 AND tenant_id=$2
	      AND invocation_id=$3 AND entry_kind='HOLD' ORDER BY account_id`

	readResolution = `SELECT evidence_kind, billing_certainty, terminal_state,
	    COALESCE(final_usage::text, ''), COALESCE(conflict_evidence_ref, ''),
	    COALESCE(recovery_decision_ref, '')
	    FROM meter.invocation_resolution WHERE environment_ref=$1 AND tenant_id=$2
	      AND invocation_id=$3 AND evidence_ref=$4`

	readSendIntent = `SELECT count(*) FROM meter.invocation_resolution
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3
	      AND evidence_kind='SEND_INTENT'`

	readFrozenAccounts = `SELECT count(*) FROM meter.invocation_resolution r
	    WHERE r.environment_ref=$1 AND r.tenant_id=$2 AND r.conflict_evidence_ref IS NOT NULL
	      AND r.invocation_id IN (SELECT l.invocation_id FROM meter.ledger l
	        WHERE l.environment_ref=$1 AND l.tenant_id=$2 AND l.account_id = ANY($3::uuid[]))`

	markFinal = `UPDATE meter.invocations SET reservation_state=$3, admission_state=$4,
	    receipt_ref=$5, next_check_at=NULL
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$6
	      AND reservation_state IN ('RESERVED','RECONCILING') AND admission_state=$7`

	markAdmissionFence = `UPDATE meter.invocation_admissions SET execution_fence_ref=$3
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$4
	      AND COALESCE(execution_fence_ref, '') = ''`

	consumeFence = `UPDATE meter.invocation_resolution
	    SET recovery_decision_ref=$3, recovery_consumed_at=now()
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$4
	      AND evidence_ref=$5 AND COALESCE(recovery_decision_ref, '') = ''`

	markFenceResolution = `UPDATE meter.invocation_resolution SET terminal_state='RELEASED'
	    WHERE environment_ref=$1 AND tenant_id=$2 AND invocation_id=$3
	      AND evidence_ref=$4 AND terminal_state='PENDING'`

	insertLocalFence = `INSERT INTO meter.invocation_admissions
	    (environment_ref, tenant_id, invocation_id, dispatch_id, request_digest,
	     grant_expires_at, execution_fence_ref, admission_decision, admitted_at,
	     original_receipt_ref, audit_intent_ref)
	    SELECT i.environment_ref, i.tenant_id, i.invocation_id, $3, i.request_digest,
	      COALESCE(i.grant_expires_at, now()), $4, 'FENCED', now(), '', ''
	    FROM meter.invocations i WHERE i.environment_ref=$1 AND i.tenant_id=$2
	      AND i.invocation_id=$5 AND i.admission_state='NOT_ADMITTED'`

	insertFinalResolution = `INSERT INTO meter.invocation_resolution
	    (environment_ref, tenant_id, invocation_id, evidence_ref, evidence_kind,
	     final_usage, billing_certainty, terminal_state, conflict_evidence_ref, occurred_at)
	    VALUES ($1,$2,$3,$4,$5,NULLIF($6::text,'')::jsonb,$7,$8,NULLIF($9::text,''),$10)`

	decimalScale = 12

	kindFinalUsage     = "FINAL_USAGE"
	kindNoSendFence    = "NO_SEND_FENCE"
	kindNoCharge       = "FINAL_NO_CHARGE"
	kindLocalFence     = "LOCAL_NO_SEND_FENCE"
	kindConflict       = "CONFLICT"
	certaintyConfirmed = "CONFIRMED"
	certaintyUnknown   = "UNKNOWN"
	terminalPending    = "PENDING"
	terminalSettled    = "SETTLED"
	terminalReleased   = "RELEASED"
)

// finalState 是终态闭环前的原调用事实，不含账本或供应商正文。
type finalState struct {
	State, Dispatch, Version, Snapshot, Receipt, DispatchID, ExpiresAt string
}

// holdRow 是原账户 HOLD 的定点上界与计价引用；结算与释放只沿原账户冲减。
type holdRow struct {
	AccountID, Unit, Currency, Bound, Version, SnapshotRef string
}

// resolutionRow 是已持久证据的种类、确定性、终态与冲突引用。
type resolutionRow struct {
	Kind, Certainty, Terminal, Usage, ConflictRef, DecisionRef string
}

// lockedSnapshot 只回读准入时保存的不可变计价要素，不查询当前费率库。
type lockedSnapshot struct {
	Unit         string `json:"unit"`
	CurrencyCode string `json:"currency_code"`
	BoundUnits   string `json:"bound_units"`
	PriceVersion string `json:"price_version"`
}

// finalUsageFields 是分项声明的可核验定点投影，绑定单位、币种与原锁价版本。
type finalUsageFields struct {
	Unit         string `json:"unit"`
	ActualUnits  string `json:"actual_units"`
	CurrencyCode string `json:"currency_code"`
	PriceVersion string `json:"price_version"`
	BoundUnits   string `json:"bound_units"`
}

// Settle 按原锁价与可信最终证据一次闭合分项、冲减、终态、回执与证据验真。
func (a *admissionTx) Settle(ctx context.Context,
	facts application.SettlementFacts) (bool, error) {
	state, err := a.finalState(ctx, facts.Invocation)
	if err != nil {
		return false, err
	}
	known, err := a.resolution(ctx, facts.Invocation, facts.Evidence)
	if err != nil {
		return false, err
	}
	repeated, err := a.repeatedEvidence(ctx, facts, state, known)
	if err != nil {
		return false, err
	}
	if repeated {
		return false, nil
	}
	if terminal(state.State) {
		return true, a.registerConflict(ctx, facts.Invocation,
			facts.Evidence, facts.OccurredAtUTC)
	}
	snapshot, err := lockedFacts(state)
	if err != nil || !validSettlement(state, facts, snapshot) {
		return false, application.ErrEvidenceIncomplete
	}
	holds, err := a.holdRows(ctx, facts.Invocation)
	if err != nil {
		return false, err
	}
	if len(holds) == 0 || !holdsConsistent(holds, facts.Unit, snapshot.CurrencyCode) {
		return false, application.ErrEvidenceIncomplete
	}
	usage, err := settlementUsage(facts, snapshot, holds)
	if err != nil {
		return false, application.ErrEvidenceIncomplete
	}
	if err = a.writeSettlement(ctx, state, holds, facts, usage); err != nil {
		return false, mapHoldError(err)
	}
	return false, nil
}

// Release 只在永久围栏、释放账项、终态与回执同事务成立后返回；未发证据不足即拒绝。
func (a *admissionTx) Release(ctx context.Context,
	facts application.ReleaseFacts) (bool, error) {
	state, err := a.finalState(ctx, facts.Invocation)
	if err != nil {
		return false, err
	}
	if terminal(state.State) {
		return true, a.registerConflict(ctx, facts.Invocation,
			releaseEvidence(facts), facts.OccurredAtUTC)
	}
	holds, err := a.holdRows(ctx, facts.Invocation)
	if err != nil {
		return false, err
	}
	if len(holds) == 0 {
		return false, application.ErrEvidenceIncomplete
	}
	evidence, err := a.releaseFence(ctx, state, facts)
	if err != nil {
		return false, err
	}
	if err = a.appendReleaseRows(ctx, state, holds, facts, evidence); err != nil {
		return false, mapHoldError(err)
	}
	if err = a.finishFenceResolution(ctx, state, facts, holds, evidence); err != nil {
		return false, mapHoldError(err)
	}
	return false, a.markFinal(ctx, facts.Invocation, domain.StateReleased,
		domain.DispatchFenced, evidence, state.Dispatch)
}

// finalState 读回原调用两条状态轴与不可变锁价；组合不自洽即失败关闭。
func (a *admissionTx) finalState(ctx context.Context, invocation string) (finalState, error) {
	out := finalState{}
	err := a.tx.tx.QueryRowContext(ctx, readFinalizationState, a.tx.scope.Environment,
		a.tx.scope.Tenant, invocation).Scan(&out.State, &out.Dispatch, &out.Version,
		&out.Snapshot, &out.Receipt, &out.DispatchID, &out.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return out, application.ErrEvidenceIncomplete
	}
	if err != nil {
		return out, err
	}
	if !domain.ValidStatePair(out.State, out.Dispatch) {
		return out, application.ErrReservationInconsistent
	}
	return out, nil
}

// holdRows 逐原账户读回 HOLD 上界，定点值不做字符串或浮点比较。
func (a *admissionTx) holdRows(ctx context.Context, invocation string) ([]holdRow, error) {
	rows, err := a.tx.tx.QueryContext(ctx, readHoldRows,
		a.tx.scope.Environment, a.tx.scope.Tenant, invocation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]holdRow, 0)
	for rows.Next() {
		var row holdRow
		if err = rows.Scan(&row.AccountID, &row.Unit, &row.Currency, &row.Bound,
			&row.Version, &row.SnapshotRef); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// resolution 只按原调用与证据引用读回已持久裁决，不把请求声明当权威金额。
func (a *admissionTx) resolution(ctx context.Context, invocation,
	evidence string) (*resolutionRow, error) {
	out := &resolutionRow{}
	err := a.tx.tx.QueryRowContext(ctx, readResolution, a.tx.scope.Environment,
		a.tx.scope.Tenant, invocation, evidence).Scan(&out.Kind, &out.Certainty,
		&out.Terminal, &out.Usage, &out.ConflictRef, &out.DecisionRef)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

// repeatedEvidence 只按原调用、原锁价与已持久分项辨认重复有效证据，不新增分录。
func (a *admissionTx) repeatedEvidence(ctx context.Context, facts application.SettlementFacts,
	state finalState, known *resolutionRow) (bool, error) {
	if known == nil || known.Kind != kindFinalUsage {
		return false, nil
	}
	snapshot, err := lockedFacts(state)
	if err != nil {
		return false, nil
	}
	holds, err := a.holdRows(ctx, facts.Invocation)
	if err != nil {
		return false, err
	}
	if len(holds) == 0 {
		return false, nil
	}
	usage, err := settlementUsage(facts, snapshot, holds)
	if err != nil {
		return false, nil
	}
	return sameFinalEvidence(known, usage), nil
}

// registerConflict 持久隔离并升级相反或迟到证据，不覆写原终态与账本。
func (a *admissionTx) registerConflict(ctx context.Context, invocation, evidence,
	occurred string) error {
	if evidence == "" {
		return application.ErrEvidenceIncomplete
	}
	known, err := a.resolution(ctx, invocation, evidence)
	if err != nil {
		return err
	}
	if known != nil && known.ConflictRef != "" {
		return nil
	}
	ref := evidence
	if known != nil {
		ref = evidence + ":conflict"
	}
	return a.insertFinalResolution(ctx, invocation, ref, kindConflict, "",
		certaintyUnknown, terminalPending, evidence, occurred)
}

// validSettlement 逐项核对原锁价版本、单位、定点实耗与已准入状态；费率换代不重算。
func validSettlement(state finalState, facts application.SettlementFacts,
	snapshot lockedSnapshot) bool {
	if facts.Evidence == "" || facts.OccurredAtUTC == "" || facts.Unit == "" ||
		facts.PriceVersion != state.Version || state.Dispatch != domain.DispatchAdmitted {
		return false
	}
	if snapshot.Unit != "" && snapshot.Unit != facts.Unit {
		return false
	}
	if snapshot.PriceVersion != "" && snapshot.PriceVersion != facts.PriceVersion {
		return false
	}
	actual, err := domain.FixedDecimal(facts.ActualUnits)
	return err == nil && actual.Sign() >= 0
}

func lockedFacts(state finalState) (lockedSnapshot, error) {
	out := lockedSnapshot{}
	if err := json.Unmarshal([]byte(state.Snapshot), &out); err != nil {
		return out, err
	}
	return out, nil
}

func terminal(state string) bool {
	return state == domain.StateSettled || state == domain.StateReleased
}

func holdsConsistent(holds []holdRow, unit, currency string) bool {
	for _, row := range holds {
		if row.Unit != unit || (currency != "" && row.Currency != currency) {
			return false
		}
	}
	return true
}

// settlementUsage 由可信声明与原锁价事实重建分项；各账户上界必须定点一致。
func settlementUsage(facts application.SettlementFacts, snapshot lockedSnapshot,
	holds []holdRow) (string, error) {
	bound := holds[0].Bound
	for _, row := range holds {
		if !domain.EqualDecimal(bound, row.Bound) {
			return "", application.ErrEvidenceIncomplete
		}
	}
	if snapshot.BoundUnits != "" && !domain.EqualDecimal(snapshot.BoundUnits, bound) {
		return "", application.ErrEvidenceIncomplete
	}
	body, err := json.Marshal(finalUsageFields{Unit: facts.Unit,
		ActualUnits: facts.ActualUnits, CurrencyCode: snapshot.CurrencyCode,
		PriceVersion: stateVersion(facts), BoundUnits: bound})
	return string(body), err
}

func stateVersion(facts application.SettlementFacts) string {
	return facts.PriceVersion
}

// sameFinalEvidence 按定点值而非字符串比较重复证据，避免同证据新增第二笔分录。
func sameFinalEvidence(known *resolutionRow, usage string) bool {
	if known.Kind != kindFinalUsage || known.Certainty != certaintyConfirmed ||
		known.Terminal != terminalSettled || known.ConflictRef != "" {
		return false
	}
	var saved, current finalUsageFields
	if json.Unmarshal([]byte(known.Usage), &saved) != nil ||
		json.Unmarshal([]byte(usage), &current) != nil {
		return false
	}
	return saved.Unit == current.Unit && saved.CurrencyCode == current.CurrencyCode &&
		saved.PriceVersion == current.PriceVersion &&
		domain.EqualDecimal(saved.ActualUnits, current.ActualUnits) &&
		domain.EqualDecimal(saved.BoundUnits, current.BoundUnits)
}
