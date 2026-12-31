package application

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 持久命令的回执状态；临时依赖错误不登记为永久结果。
const (
	ReceiptGranted = "GRANTED"
	ReceiptReplay  = "REPLAY"
	// AccountKindProject 是项目周期硬账户的主体种类，其余主体归其他额度主体。
	AccountKindProject = "project"
)

// 层间哨兵本身即带已登记码与安全描述，原因链由调用方按需追加。
var (
	// ErrAdmissionConflict 表示换键、换派发或摘要冲突，整笔事务不预占不授许可。
	ErrAdmissionConflict = specconst.Fail(specconst.CodeConflict, "状态冲突", nil)
	// ErrReplayClash 表示同键异参，不据此断定先前请求未执行。
	ErrReplayClash = specconst.Fail(specconst.CodeReplayClash, "幂等键冲突", nil)
	// ErrQuotaExhausted 表示其他额度主体不足整笔占额，不产生部分预占。
	ErrQuotaExhausted = specconst.Fail(specconst.CodeSubjectQuota, "额度不足", nil)
	// ErrProjectQuotaExhausted 表示项目周期硬额度耗尽，按已登记 429003 映射。
	ErrProjectQuotaExhausted = specconst.Fail(specconst.CodeProjectQuota, "项目周期额度不足", nil)
	// ErrAccountHitsIncomplete 表示账户命中缺失或不完整，失败关闭。
	ErrAccountHitsIncomplete = specconst.Fail(specconst.CodeDependency, "账户命中不完整", nil)
	// ErrEvidenceIncomplete 表示必要分项、最终性或锁价事实不足，保留全额占额。
	ErrEvidenceIncomplete = specconst.Fail(specconst.CodeConflict, "证据未完备", nil)
	// ErrAccountFrozen 表示冲突证据已冻结受影响账户的新准入。
	ErrAccountFrozen = specconst.Fail(specconst.CodeConflict, "账户因证据冲突冻结", nil)
	// ErrReservationInconsistent 表示状态组合或定点占额不自洽，失败关闭不推断零实耗。
	ErrReservationInconsistent = specconst.Fail(specconst.CodeDependency, "回执状态不自洽", nil)
)

// AdmissionRecord 是由不可变事实构成的稳定业务回执，不含账本或供应商正文。
type AdmissionRecord struct {
	InvocationID  string `json:"invocation_id"`
	State         string `json:"state"`
	DispatchState string `json:"dispatch_state"`
	BoundUnits    string `json:"bound_units"`
	HeldUnits     string `json:"held_units"`
	PriceVersion  string `json:"price_version"`
}

// AdmissionOutcome 是首次提交与重放的稳定回执与发送许可头取值。
type AdmissionOutcome struct {
	StatusCode int
	Body       []byte
	Grant      string
}

// MergeAdmission 在 meter 本地事务内完成原键去重、账户重算、全账户 HOLD 与唯一首次发送权。
// 事务回调只使用窄事务端口，不发起任何网络调用；提交冲突按原键只读查回原回执。
func MergeAdmission(ctx context.Context, store MeterStore, scope Scope, key CommandKey,
	facts AdmissionFacts) (AdmissionOutcome, error) {
	out := AdmissionOutcome{Grant: domain.SendGrantReplay}
	if store == nil || !validAdmission(key, scope, facts) {
		return out, Coded(ErrAdmissionConflict)
	}
	err := store.Tx(ctx, scope, func(tx Tx) error {
		receipt, found, err := tx.Command(ctx, key, facts.Digest)
		if err != nil {
			return err
		}
		if found {
			return replayOutcome(&out, facts, receipt)
		}
		return commitFirstAdmission(&out, tx, ctx, key, facts)
	})
	if err == nil {
		return out, nil
	}
	if errors.Is(err, ErrAdmissionConflict) {
		if stored, ok := storedReceipt(ctx, store, scope, key, facts.Digest); ok {
			body := stored.Body
			if len(body) == 0 {
				if body, err = admissionReceipt(facts); err != nil {
					return AdmissionOutcome{}, Coded(err)
				}
			}
			return AdmissionOutcome{StatusCode: stored.StatusCode, Body: body,
				Grant: domain.SendGrantReplay}, nil
		}
	}
	return AdmissionOutcome{}, Coded(err)
}

func validAdmission(key CommandKey, scope Scope, facts AdmissionFacts) bool {
	if key.Scope != scope || key.Original == "" || key.Service == "" || key.Action == "" ||
		facts.Invocation == "" || facts.Dispatch == "" || facts.Digest == "" ||
		facts.ScopeKey == "" || facts.PriceVersion == "" || facts.PriceSnapshot == "" ||
		len(facts.Accounts) != 0 {
		return false
	}
	value, err := domain.FixedDecimal(facts.BoundUnits)
	return err == nil && value.Sign() > 0
}

func replayOutcome(out *AdmissionOutcome, facts AdmissionFacts, receipt Receipt) error {
	if receipt.Digest != facts.Digest {
		return ErrReplayClash
	}
	if len(receipt.Body) != 0 {
		out.StatusCode, out.Body = receipt.StatusCode, receipt.Body
		return nil
	}
	body, err := admissionReceipt(facts)
	if err != nil {
		return err
	}
	out.StatusCode, out.Body = receipt.StatusCode, body
	return nil
}

func commitFirstAdmission(out *AdmissionOutcome, tx Tx, ctx context.Context,
	key CommandKey, facts AdmissionFacts) error {
	hits, err := tx.Accounts(ctx, facts.ScopeKey)
	if err != nil {
		return err
	}
	if len(hits) == 0 {
		return ErrAccountHitsIncomplete
	}
	facts.Accounts = hits
	if err = tx.Hold(ctx, facts); err != nil {
		return err
	}
	first, err := tx.Admit(ctx, facts.Invocation, facts.Dispatch, facts.Digest)
	if err != nil {
		return err
	}
	body, err := admissionReceipt(facts)
	if err != nil {
		return err
	}
	if err = tx.SaveCommand(ctx, key, Receipt{StatusCode: specconst.StatusOK,
		Digest: facts.Digest, Body: body}); err != nil {
		return err
	}
	out.StatusCode, out.Body = specconst.StatusOK, body
	if first {
		out.Grant = domain.SendGrantGranted
	}
	return nil
}

// storedReceipt 在并发冲突后只按原键只读查证，不补发许可、不重放事务外副作用。
func storedReceipt(ctx context.Context, store MeterStore, scope Scope, key CommandKey,
	digest string) (Receipt, bool) {
	out := Receipt{}
	err := store.View(ctx, scope, func(view View) error {
		receipt, found, err := view.Command(ctx, key, digest)
		if err == nil && found && receipt.Digest == digest {
			out = receipt
		}
		return err
	})
	return out, err == nil && out.Digest != ""
}

// admissionReceipt 由不可变事实重建稳定回执；重放与提交冲突查回必须返回同一正文。
func admissionReceipt(facts AdmissionFacts) ([]byte, error) {
	return json.Marshal(AdmissionRecord{InvocationID: facts.Invocation,
		State: domain.StateReserved, DispatchState: domain.DispatchAdmitted,
		BoundUnits: facts.BoundUnits, HeldUnits: facts.BoundUnits,
		PriceVersion: facts.PriceVersion})
}

// ReadReservation 按原调用只读回查两条状态轴与全额占额，不以超时或查无推断零实耗。
func ReadReservation(ctx context.Context, store MeterStore, scope Scope,
	invocation string) (ReservationView, bool, error) {
	if store == nil || invocation == "" || scope.Tenant == "" || scope.Environment == "" {
		return ReservationView{}, false, Coded(ErrReservationInconsistent)
	}
	out, found := ReservationView{}, false
	err := store.View(ctx, scope, func(view View) error {
		row, ok, err := view.Reservation(ctx, invocation)
		if err == nil && ok {
			out, found = row, true
		}
		return err
	})
	return out, found, Coded(err)
}

// CanonicalDigest 绑定操作、调用 ID 与规范化正文；凭据与诊断头一律排除。
func CanonicalDigest(action, invocation string, canonical []byte) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{action, invocation,
		string(canonical)}, "|")))
	return domain.HashPrefix + hex.EncodeToString(sum[:])
}
