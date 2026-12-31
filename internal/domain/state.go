// Package domain 只保存计量账务不变量，不依赖 HTTP、SQL 或任何外部适配器。
package domain

import (
	"math/big"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 额度轴与发送轴是两条独立状态轴：一次物理调用各自只有一个当前值。
const (
	StateReserved     = "RESERVED"
	StateReconciling  = "RECONCILING"
	StateSettled      = "SETTLED"
	StateReleased     = "RELEASED"
	DispatchNone      = "NOT_ADMITTED"
	DispatchAdmitted  = "ADMITTED"
	DispatchFenced    = "FENCED"
	LedgerHold        = "HOLD"
	LedgerSettle      = "SETTLEMENT"
	LedgerRelease     = "RELEASE"
	LedgerCorrection  = "REVERSAL"
	SendGrantGranted  = "granted"
	SendGrantReplay   = "not-granted"
	HashPrefix        = "sha256:"
	DigestHexLength   = 64
	IdempotencyMinLen = 16
	IdempotencyMaxLen = 128
)

// ErrDecimal 是带登记码的领域错误；调用方不得用字符串相等替代金额比较。
var ErrDecimal = specconst.Fail(specconst.CodeBadValue, "定点值不合法", nil)

// ValidReservationState 判定额度轴取值；未知值一律失败关闭。
func ValidReservationState(s string) bool {
	switch s {
	case StateReserved, StateReconciling, StateSettled, StateReleased:
		return true
	default:
		return false
	}
}

// ValidAdmissionState 判定发送轴取值；FENCED 只允许与 RELEASED 同时出现。
func ValidAdmissionState(s string) bool {
	switch s {
	case DispatchNone, DispatchAdmitted, DispatchFenced:
		return true
	default:
		return false
	}
}

// ValidStatePair 校验两条状态轴的组合；FENCED 只随 RELEASED，SETTLED 必须已准入。
func ValidStatePair(reservation, admission string) bool {
	if !ValidReservationState(reservation) || !ValidAdmissionState(admission) {
		return false
	}
	if admission == DispatchFenced || reservation == StateReleased {
		return admission == DispatchFenced && reservation == StateReleased
	}
	if reservation == StateSettled {
		return admission == DispatchAdmitted
	}
	return true
}

// FixedDecimal 返回规范化后的定点值；100 与 100.00 等价，零值不被当作未知。
func FixedDecimal(s string) (*big.Rat, error) {
	text := strings.TrimSpace(s)
	if text == "" || strings.HasPrefix(text, "+") || strings.ContainsAny(text, "eE ") {
		return nil, ErrDecimal
	}
	r, ok := new(big.Rat).SetString(text)
	if !ok || r.Sign() < 0 {
		return nil, ErrDecimal
	}
	return r, nil
}

// EqualDecimal 按数值比较定点值，不做字符串或浮点比较。
func EqualDecimal(a, b string) bool {
	left, err := FixedDecimal(a)
	if err != nil {
		return false
	}
	right, err := FixedDecimal(b)
	return err == nil && left.Cmp(right) == 0
}

// IsTemporaryStatus 判定哪些状态不得缓存为永久持久回执。
func IsTemporaryStatus(code int) bool {
	switch code {
	case specconst.CodeBadUpstream, specconst.CodeDatabase, specconst.CodePolicy,
		specconst.CodeDependency, specconst.CodeUpstreamTime:
		return true
	default:
		return false
	}
}
