package meterstore

import (
	"context"
	"encoding/json"
	"math/big"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
)

// 账本写入只走 append-only 入口；常量与 DDL 的 entry_kind、确定性、终态取值一致。
const (
	kindReversal  = "REVERSAL"
	zeroUsageText = "0"
)

// writeSettlement 把可信分项、原占额冲减、终态、回执与证据验真闭合于同一事务。
func (a *admissionTx) writeSettlement(ctx context.Context, state finalState,
	holds []holdRow, facts application.SettlementFacts, usage string) error {
	actual, err := domain.FixedDecimal(facts.ActualUnits)
	if err != nil {
		return application.ErrEvidenceIncomplete
	}
	for _, row := range holds {
		bound, errBound := domain.FixedDecimal(row.Bound)
		if errBound != nil {
			return application.ErrEvidenceIncomplete
		}
		if actual.Sign() > 0 {
			entry := LedgerRow{
				LedgerEntryID: CommandID(a.tx.scope, facts.Invocation, domain.LedgerSettle, row.AccountID),
				AccountID:     row.AccountID, InvocationID: facts.Invocation,
				EntryKind: domain.LedgerSettle,
				EventKey:  "settle:" + facts.Invocation + ":" + row.AccountID,
				Delta:     facts.ActualUnits, Unit: row.Unit, Currency: row.Currency,
				LockedTariffVersion: state.Version, PriceSnapshotRef: state.Version,
				EvidenceRef: facts.Evidence, OccurredAtUTC: facts.OccurredAtUTC,
			}
			if err = a.tx.AppendLedger(ctx, entry); err != nil {
				return err
			}
		}
		reverse := LedgerRow{
			LedgerEntryID: CommandID(a.tx.scope, facts.Invocation, kindReversal, row.AccountID),
			AccountID:     row.AccountID, InvocationID: facts.Invocation,
			EntryKind: kindReversal,
			EventKey:  "reverse:" + facts.Invocation + ":" + row.AccountID,
			Delta:     negativeDecimal(bound), Unit: row.Unit, Currency: row.Currency,
			LockedTariffVersion: state.Version, PriceSnapshotRef: state.Version,
			EvidenceRef: facts.Evidence, OccurredAtUTC: facts.OccurredAtUTC,
		}
		if err = a.tx.AppendLedger(ctx, reverse); err != nil {
			return err
		}
	}
	if err = a.insertFinalResolution(ctx, facts.Invocation, facts.Evidence, kindFinalUsage,
		usage, certaintyConfirmed, terminalSettled, "", facts.OccurredAtUTC); err != nil {
		return err
	}
	return a.markFinal(ctx, facts.Invocation, domain.StateSettled,
		domain.DispatchAdmitted, facts.Evidence, domain.DispatchAdmitted)
}

// appendReleaseRows 沿原账户逐笔冲减原占额，零实耗不伪造结算分录。
func (a *admissionTx) appendReleaseRows(ctx context.Context, state finalState,
	holds []holdRow, facts application.ReleaseFacts, evidence string) error {
	for _, row := range holds {
		bound, err := domain.FixedDecimal(row.Bound)
		if err != nil {
			return application.ErrEvidenceIncomplete
		}
		entry := LedgerRow{
			LedgerEntryID: CommandID(a.tx.scope, facts.Invocation, domain.LedgerRelease, row.AccountID),
			AccountID:     row.AccountID, InvocationID: facts.Invocation,
			EntryKind: domain.LedgerRelease,
			EventKey:  "release:" + facts.Invocation + ":" + row.AccountID,
			Delta:     negativeDecimal(bound), Unit: row.Unit, Currency: row.Currency,
			LockedTariffVersion: state.Version, PriceSnapshotRef: state.Version,
			EvidenceRef: evidence, OccurredAtUTC: facts.OccurredAtUTC,
		}
		if err = a.tx.AppendLedger(ctx, entry); err != nil {
			return err
		}
	}
	return nil
}

// finishFenceResolution 把本域围栏或已验真网关围栏登记为释放证据，不重复消费。
func (a *admissionTx) finishFenceResolution(ctx context.Context, state finalState,
	facts application.ReleaseFacts, holds []holdRow, evidence string) error {
	if state.Dispatch != domain.DispatchNone {
		return a.execOne(ctx, markFenceResolution, a.tx.scope.Environment,
			a.tx.scope.Tenant, facts.Invocation, evidence)
	}
	usage, err := json.Marshal(finalUsageFields{Unit: holds[0].Unit,
		ActualUnits: zeroUsageText, CurrencyCode: holds[0].Currency,
		PriceVersion: state.Version, BoundUnits: holds[0].Bound})
	if err != nil {
		return err
	}
	return a.insertFinalResolution(ctx, facts.Invocation, evidence, kindLocalFence,
		string(usage), certaintyConfirmed, terminalReleased, "", facts.OccurredAtUTC)
}

// releaseFence 只接受与准入互斥的本域围栏或网关权威持久未发／最终不计费证据。
// 许可过期、验权失败、查无供应商记录与本地超时都不充当未发证据。
func (a *admissionTx) releaseFence(ctx context.Context, state finalState,
	facts application.ReleaseFacts) (string, error) {
	if state.Dispatch == domain.DispatchNone {
		if facts.Evidence != "" {
			return "", application.ErrEvidenceIncomplete
		}
		ref := application.LocalFenceRef(facts.Invocation)
		return ref, a.execOne(ctx, insertLocalFence, a.tx.scope.Environment,
			a.tx.scope.Tenant, ref, ref, facts.Invocation)
	}
	if state.Dispatch != domain.DispatchAdmitted || facts.Evidence == "" {
		return "", application.ErrEvidenceIncomplete
	}
	known, err := a.resolution(ctx, facts.Invocation, facts.Evidence)
	if err != nil {
		return "", err
	}
	if known == nil || (known.Kind != kindNoSendFence && known.Kind != kindNoCharge) ||
		known.Certainty != certaintyConfirmed || known.Terminal != terminalPending ||
		known.ConflictRef != "" || known.DecisionRef != "" {
		return "", application.ErrEvidenceIncomplete
	}
	if err = a.noSendIntent(ctx, facts.Invocation); err != nil {
		return "", err
	}
	if err = a.execOne(ctx, consumeFence, a.tx.scope.Environment, a.tx.scope.Tenant,
		"release:"+facts.Evidence, facts.Invocation, facts.Evidence); err != nil {
		return "", err
	}
	return facts.Evidence, a.execOne(ctx, markAdmissionFence, a.tx.scope.Environment,
		a.tx.scope.Tenant, facts.Evidence, facts.Invocation)
}

func (a *admissionTx) noSendIntent(ctx context.Context, invocation string) error {
	var count int
	err := a.tx.tx.QueryRowContext(ctx, readSendIntent, a.tx.scope.Environment,
		a.tx.scope.Tenant, invocation).Scan(&count)
	if err != nil {
		return err
	}
	if count > 0 {
		return application.ErrEvidenceIncomplete
	}
	return nil
}

// insertFinalResolution 用显式空值处理可空分项与冲突引用，不把未知写成零。
func (a *admissionTx) insertFinalResolution(ctx context.Context, invocation, ref, kind,
	usage, certainty, terminalState, conflictRef, occurred string) error {
	_, err := a.tx.tx.ExecContext(ctx, insertFinalResolution, a.tx.scope.Environment,
		a.tx.scope.Tenant, invocation, ref, kind, usage, certainty, terminalState,
		conflictRef, occurred)
	return err
}

// markFinal 用状态条件更新保住终态不可覆写；受影响行数不为 1 即整事务回滚。
func (a *admissionTx) markFinal(ctx context.Context, invocation, reservationState,
	admissionState, receipt, expectedDispatch string) error {
	return a.execOne(ctx, markFinal, a.tx.scope.Environment, a.tx.scope.Tenant,
		reservationState, admissionState, receipt, invocation, expectedDispatch)
}

// execOne 把条件写的影响行数作为并发裁决点，避免静默落到半套终态。
func (a *admissionTx) execOne(ctx context.Context, statement string, args ...any) error {
	result, err := a.tx.tx.ExecContext(ctx, statement, args...)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return application.ErrAdmissionConflict
	}
	return nil
}

// checkAccountFreeze 在账户加锁后拒绝受冲突证据隔离影响的新准入。
func checkAccountFreeze(ctx context.Context, tx *MeterTx, ids []string) error {
	var frozen int
	err := tx.tx.QueryRowContext(ctx, readFrozenAccounts, tx.scope.Environment,
		tx.scope.Tenant, ids).Scan(&frozen)
	if err != nil {
		return err
	}
	if frozen > 0 {
		return application.ErrAccountFrozen
	}
	return nil
}

// negativeDecimal 按 numeric 精度给出定点冲减差额，不引入浮点或分数文本。
func negativeDecimal(value *big.Rat) string {
	return new(big.Rat).Neg(value).FloatString(decimalScale)
}

func releaseEvidence(facts application.ReleaseFacts) string {
	if facts.Evidence != "" {
		return facts.Evidence
	}
	return application.LocalFenceRef(facts.Invocation)
}
