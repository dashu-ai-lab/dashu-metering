package application

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 终态稳定回执的两条状态轴取值；完整 15 字段 Reservation 由 readReservation 提供。
const (
	settleState    = "SETTLED"
	releaseState   = "RELEASED"
	fencedDispatch = "FENCED"
	zeroUsage      = "0"
	localFenceName = "local-fence:"
)

// FinalizationOutcome 是结算与释放的稳定回执；Conflict 表示冲突证据已持久登记并升级。
type FinalizationOutcome struct {
	StatusCode int
	Body       []byte
	Conflict   bool
}

// FinalizationRecord 是终态稳定业务回执，只含可安全展示的业务事实。
// 不含账本、供应商正文或凭据；客户端按 code 判断，不解析文案。
type FinalizationRecord struct {
	InvocationID     string `json:"invocation_id"`
	State            string `json:"state"`
	DispatchState    string `json:"dispatch_state"`
	ActualUnits      string `json:"actual_units"`
	ReceiptRef       string `json:"receipt_ref"`
	EvidenceConflict bool   `json:"evidence_conflict"`
}

// finalizationFacts 是写命令键域与稳定回执所需的不可变事实，不含请求正文。
type finalizationFacts struct {
	Invocation, Digest, Evidence, State, DispatchState, ActualUnits string
}

// LocalFenceRef 由原调用稳定派生本域围栏引用，不携带请求正文或凭据。
func LocalFenceRef(invocation string) string {
	return localFenceName + invocation
}

// SettleInvocation 按原键去重后在 meter 本地事务内闭合结算；证据不全不写账。
func SettleInvocation(ctx context.Context, store MeterStore, scope Scope, key CommandKey,
	facts SettlementFacts) (FinalizationOutcome, error) {
	record := finalizationFacts{Invocation: facts.Invocation, Digest: facts.Digest,
		Evidence: facts.Evidence, State: settleState,
		DispatchState: domain.DispatchAdmitted, ActualUnits: facts.ActualUnits}
	return finalize(ctx, store, scope, key, record, func(tx Tx) (bool, error) {
		return tx.Settle(ctx, facts)
	})
}

// ReleaseInvocation 按原键去重后在 meter 本地事务内闭合释放与永久围栏。
func ReleaseInvocation(ctx context.Context, store MeterStore, scope Scope, key CommandKey,
	facts ReleaseFacts) (FinalizationOutcome, error) {
	evidence := facts.Evidence
	if evidence == "" {
		evidence = LocalFenceRef(facts.Invocation)
	}
	record := finalizationFacts{Invocation: facts.Invocation, Digest: facts.Digest,
		Evidence: evidence, State: releaseState,
		DispatchState: fencedDispatch, ActualUnits: zeroUsage}
	return finalize(ctx, store, scope, key, record, func(tx Tx) (bool, error) {
		return tx.Release(ctx, facts)
	})
}

// finalize 先认原键再判账务；冲突登记提交后才对外报 409001，不覆写终态与账本。
func finalize(ctx context.Context, store MeterStore, scope Scope, key CommandKey,
	record finalizationFacts, apply func(Tx) (bool, error)) (FinalizationOutcome, error) {
	out := FinalizationOutcome{}
	if store == nil || !validFinalization(key, scope, record) {
		return out, Coded(ErrReservationInconsistent)
	}
	body, err := finalizationReceipt(record)
	if err != nil {
		return out, Coded(err)
	}
	conflict := false
	err = store.Tx(ctx, scope, func(tx Tx) error {
		receipt, found, errTx := tx.Command(ctx, key, record.Digest)
		if errTx != nil {
			return errTx
		}
		if found {
			if receipt.Digest != record.Digest {
				return ErrReplayClash
			}
			out.StatusCode = receipt.StatusCode
			return nil
		}
		conflict, errTx = apply(tx)
		if errTx != nil || conflict {
			return errTx
		}
		return tx.SaveCommand(ctx, key, Receipt{StatusCode: specconst.StatusOK,
			Digest: record.Digest, Body: body})
	})
	if err == nil {
		if conflict {
			return FinalizationOutcome{}, Coded(ErrAdmissionConflict)
		}
		if out.StatusCode == 0 {
			out.StatusCode = specconst.StatusOK
		}
		out.Body = body
		return out, nil
	}
	if errors.Is(err, ErrAdmissionConflict) {
		if stored, ok := storedReceipt(ctx, store, scope, key, record.Digest); ok {
			return FinalizationOutcome{StatusCode: stored.StatusCode, Body: body}, nil
		}
	}
	return FinalizationOutcome{}, Coded(err)
}

// validFinalization 核对键域与摘要形状；凭据与诊断头一律不进入摘要。
func validFinalization(key CommandKey, scope Scope, record finalizationFacts) bool {
	if key.Scope != scope || key.Original == "" || key.Service == "" || key.Action == "" ||
		record.Invocation == "" {
		return false
	}
	return strings.HasPrefix(record.Digest, domain.HashPrefix) &&
		len(record.Digest) == len(domain.HashPrefix)+domain.DigestHexLength
}

// finalizationReceipt 由不可变事实重建稳定回执；重放与提交冲突查回必须返回同一正文。
func finalizationReceipt(record finalizationFacts) ([]byte, error) {
	return json.Marshal(FinalizationRecord{InvocationID: record.Invocation,
		State: record.State, DispatchState: record.DispatchState,
		ActualUnits: record.ActualUnits, ReceiptRef: record.Evidence})
}
