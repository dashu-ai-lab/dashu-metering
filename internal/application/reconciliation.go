package application

import (
	"context"
	"encoding/json"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 对账成功只允许两条状态轴的既有取值；未知一律以 RECONCILING 保留全额占额。
const reconcileState = "RECONCILING"

// ErrEvidenceDependency 表示网关证据入口未装配或不可用，不按零实耗放行。
var ErrEvidenceDependency = specconst.Fail(specconst.CodeDependency, "证据依赖不可用", nil)

// ReconciliationFacts 是对账命令的键域、权威读取时点与持久退避时点。
type ReconciliationFacts struct {
	Invocation, Digest, NowUTC, NextCheckUTC string
}

// ReconciliationOutcome 是同键可复现的原对账快照或当前权威状态快照。
type ReconciliationOutcome struct {
	StatusCode int
	Body       []byte
}

// ReconciliationRecord 不携带账本、供应商正文或凭据，也不推断最终实耗。
type ReconciliationRecord struct {
	InvocationID     string `json:"invocation_id"`
	State            string `json:"state"`
	DispatchState    string `json:"dispatch_state"`
	NextCheckAt      string `json:"next_check_at"`
	EvidenceConflict bool   `json:"evidence_conflict"`
}

// ReconcileInvocation 在事务外查证证据，事务内二次查状态并只写持久下次查证时点。
// 不自动结算、不释放、不重派、不清除未决占额，也不把超时解释为上游未执行。
func ReconcileInvocation(ctx context.Context, store MeterStore, scope Scope,
	key CommandKey, facts ReconciliationFacts, evidence EvidenceReader,
	scanner RecoveryScanner) (ReconciliationOutcome, error) {
	out := ReconciliationOutcome{}
	record := finalizationFacts{Invocation: facts.Invocation, Digest: facts.Digest}
	if store == nil || !validFinalization(key, scope, record) {
		return out, Coded(ErrReservationInconsistent)
	}
	view, found, err := ReadReservation(ctx, store, scope, facts.Invocation)
	if err != nil {
		return out, Coded(err)
	}
	if !found {
		return out, Coded(specconst.Fail(specconst.CodeNotFound, "对象不可见", nil))
	}
	replay, err := reconcileReplay(ctx, store, scope, key, facts.Digest)
	if err != nil {
		return out, Coded(err)
	}
	if replay {
		return snapshot(facts, view, reconcileState, view.NextCheckAtUTC)
	}
	if terminalState(view.State) {
		return snapshot(facts, view, view.State, "")
	}
	due, err := scannerDue(ctx, scanner, scope, facts)
	if err != nil {
		return out, Coded(err)
	}
	if !due {
		return snapshot(facts, view, reconcileState, view.NextCheckAtUTC)
	}
	if evidence == nil {
		return out, Coded(ErrEvidenceDependency)
	}
	if _, _, err = evidence.FinalUsage(ctx, facts.Invocation); err != nil {
		return out, codedEvidenceError(err)
	}
	if err = postpone(ctx, store, scope, facts); err != nil {
		return out, Coded(err)
	}
	return snapshot(facts, view, reconcileState, facts.NextCheckUTC)
}

// snapshot 由稳定事实重建回执；同键重放保持原对账快照，不随后续终态变化。
func snapshot(facts ReconciliationFacts, view ReservationView, state,
	next string) (ReconciliationOutcome, error) {
	body, err := reconciliationReceipt(ReconciliationRecord{
		InvocationID: facts.Invocation, State: state,
		DispatchState: view.DispatchState, NextCheckAt: next})
	if err != nil {
		return ReconciliationOutcome{}, Coded(err)
	}
	return ReconciliationOutcome{StatusCode: specconst.StatusOK, Body: body}, nil
}

func terminalState(state string) bool {
	return state == domain.StateSettled || state == domain.StateReleased
}

// reconcileReplay 只按原键查回原命令快照；同键异参拒绝，不重新查证。
func reconcileReplay(ctx context.Context, store MeterStore, scope Scope,
	key CommandKey, digest string) (bool, error) {
	replay := false
	err := store.View(ctx, scope, func(view View) error {
		receipt, found, err := view.Command(ctx, key, digest)
		if err != nil || !found {
			return err
		}
		if receipt.Digest != digest {
			return ErrReplayClash
		}
		replay = true
		return nil
	})
	return replay, err
}

// scannerDue 按权威读取时点判定是否到点；未到点不触发证据调用或写事务。
func scannerDue(ctx context.Context, scanner RecoveryScanner, scope Scope,
	facts ReconciliationFacts) (bool, error) {
	if scanner == nil {
		return false, ErrEvidenceDependency
	}
	ids, err := scanner.Due(ctx, scope, facts.NowUTC)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		if id == facts.Invocation {
			return true, nil
		}
	}
	return false, nil
}

// codedEvidenceError 保留可诊断原因链，把未知证据故障收敛为其他必要依赖不可用。
func codedEvidenceError(err error) error {
	code, message := Describe(err)
	if code == specconst.CodeDatabase {
		code = specconst.CodeDependency
	}
	return specconst.Fail(code, message, err)
}

// postpone 只写持久下次查证时点与 RECONCILING，事务内由条件更新二次查状态。
func postpone(ctx context.Context, store MeterStore, scope Scope,
	facts ReconciliationFacts) error {
	err := store.Tx(ctx, scope, func(tx Tx) error {
		return tx.Postpone(ctx, facts.Invocation, facts.NowUTC, facts.NextCheckUTC)
	})
	return Coded(err)
}

func reconciliationReceipt(record ReconciliationRecord) ([]byte, error) {
	if record.State == "" {
		record.State = reconcileState
	}
	if !domain.ValidReservationState(record.State) {
		return nil, specconst.Fail(specconst.CodeInternal, "内部约束不一致", nil)
	}
	return json.Marshal(record)
}
