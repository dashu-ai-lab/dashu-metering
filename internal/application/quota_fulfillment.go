package application

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 两轴回执只允许五种组合；NOT_APPLIED 的三类原因按 MQ-05 登记，不新增枚举。
const (
	ConsumptionNotConsumed = "NOT_CONSUMED"
	ConsumptionConsumed    = "CONSUMED"
	ConsumptionUnknown     = "UNKNOWN"
	ApplicationNotStarted  = "NOT_STARTED"
	ApplicationNotApplied  = "NOT_APPLIED"
	ApplicationApplied     = "APPLIED"
	ApplicationUnknown     = "UNKNOWN"
	ReasonBaselineChanged  = "BASELINE_CHANGED"
	ReasonKeyConflict      = "NEW_KEY_CONFLICT"
	ReasonBelowSettled     = "BELOW_SETTLED_PLUS_HELD"
	QuotaRequestKind       = "QUOTA_CHANGE_REQUEST"
	QuotaFulfillKind       = "QUOTA_CHANGE_FULFILLMENT"
	QuotaConsumeKind       = "QUOTA_CHANGE_CONSUMPTION"
	maxApprovalRefBytes    = 512
)

var (
	// ErrConsumptionUnknown 表示审批消费结论未知；只查原消费，不重复消费。
	ErrConsumptionUnknown = specconst.Fail(specconst.CodeDependency, "审批消费结论未知", nil)
	// ErrConsumptionAbsent 表示审批尚未确认消费，计量不得据此办理。
	ErrConsumptionAbsent = specconst.Fail(specconst.CodeConflict, "审批消费未确认", nil)
	// ErrReceiptInconsistent 表示持久事实呈现五种组合外的回执。
	ErrReceiptInconsistent = specconst.Fail(specconst.CodeInternal, "回执状态组合不自洽", nil)
	// ErrApprovalNotFound 表示办理找不到原审批输入摘要，不重新消费审批。
	ErrApprovalNotFound = specconst.Fail(specconst.CodeNotFound, "原审批输入不可见", nil)
	// ErrFulfillmentNotApplied 表示计量已持久裁决不能应用，保留全额占额。
	ErrFulfillmentNotApplied = specconst.Fail(specconst.CodeConflict, "调额办理未应用", nil)
)

// ApprovalInputRef 是脱敏的审批输入摘要引用，不含 reason、凭据或身份正文。
type ApprovalInputRef struct {
	ObjectID      string      `json:"object_id"`
	ObjectVersion string      `json:"object_version"`
	AbsoluteLimit string      `json:"absolute_limit"`
	SubjectKind   string      `json:"subject_kind"`
	NewAccount    bool        `json:"new_account"`
	Window        QuotaWindow `json:"window"`
}

// FulfillmentFacts 是确认消费后的稳定办理／消费标识与原审批摘要绑定。
type FulfillmentFacts struct {
	Scope         Scope
	Key           CommandKey
	ApprovalID    string
	FulfillmentID string
	ConsumptionID string
	InputDigest   string
}

// ReceiptFacts 是审批消费与计量应用两轴回执，balance 只取办理时快照。
type ReceiptFacts struct {
	ApprovalID       string
	FulfillmentID    *string
	ConsumptionState string
	ApplicationState string
	ReasonCode       *string
	Balance          *BalanceFacts
}

// FulfillmentOutcome 是本地事务的持久裁决；未应用时 Code 为业务状态冲突码。
type FulfillmentOutcome struct {
	Receipt ReceiptFacts
	Balance *BalanceFacts
	Code    int
}

// ApprovalCommandWriter 只写命令表，供办理在计量本地事务内按原摘要重验。
type ApprovalCommandWriter interface {
	SaveApproval(context.Context, Scope, QuotaChangeFacts, string) error
}

// ConsumptionReader 只按原消费标识查审批消费状态，不提供重复消费入口。
type ConsumptionReader interface {
	State(context.Context, Scope, string) (string, error)
}

// FulfillmentStore 在计量自身事务内重验基线／唯一键／已结算加持有额并持久回执。
type FulfillmentStore interface {
	Apply(context.Context, Scope, FulfillmentFacts) (FulfillmentOutcome, error)
	Receipt(context.Context, Scope, string) (ReceiptFacts, bool, error)
}

// PrepareFulfillment 由原审批 ID 与输入摘要派生稳定办理／消费标识，不随 HTTP 键变化。
func PrepareFulfillment(caller Caller, approvalID, digest, key string) (FulfillmentFacts, error) {
	if !quotaIdentifier.MatchString(approvalID) || !quotaKeyPattern.MatchString(key) ||
		!ValidQuotaDigest(digest) || caller.Tenant == "" || caller.Environment == "" {
		return FulfillmentFacts{}, ErrQuotaChangeInvalid
	}
	scope := Scope{Tenant: caller.Tenant, Environment: caller.Environment}
	consumptionID := CanonicalDigest(QuotaConsumeKind, approvalID, nil)
	return FulfillmentFacts{Scope: scope, ApprovalID: approvalID, ConsumptionID: consumptionID,
		FulfillmentID: CanonicalDigest(QuotaFulfillKind, approvalID, []byte(digest)),
		InputDigest:   digest,
		Key:           CommandKey{Scope: scope, Service: caller.Service, Action: caller.Action, Original: key}}, nil
}

// ValidQuotaDigest 复用规范摘要格式，不把 HTTP ETag 或任意字符串当输入摘要。
func ValidQuotaDigest(digest string) bool {
	return strings.HasPrefix(digest, domain.HashPrefix) &&
		len(digest) == len(domain.HashPrefix)+domain.DigestHexLength &&
		hexLowerOnly(digest[len(domain.HashPrefix):])
}

func hexLowerOnly(text string) bool {
	for _, ch := range text {
		if (ch < '0' || ch > '9') && (ch < 'a' || ch > 'f') {
			return false
		}
	}
	return true
}

// ValidReceiptPair 只允许 MQ-05 的五种两轴组合，组合外判为内部约束违反。
func ValidReceiptPair(consumption, application string) bool {
	switch consumption + "+" + application {
	case ConsumptionNotConsumed + "+" + ApplicationNotStarted,
		ConsumptionUnknown + "+" + ApplicationUnknown,
		ConsumptionConsumed + "+" + ApplicationUnknown,
		ConsumptionConsumed + "+" + ApplicationNotApplied,
		ConsumptionConsumed + "+" + ApplicationApplied:
		return true
	default:
		return false
	}
}

// ValidReason 要求 NOT_APPLIED 只在已确认消费后出现，原因只取三类登记值。
func ValidReason(consumption, application, reason string) bool {
	if application != ApplicationNotApplied {
		return reason == ""
	}
	if consumption != ConsumptionConsumed {
		return false
	}
	switch reason {
	case ReasonBaselineChanged, ReasonKeyConflict, ReasonBelowSettled:
		return true
	default:
		return false
	}
}

// FulfillQuotaChange 只按原消费标识查证，之后交由计量本地事务重验并持久裁决。
func FulfillQuotaChange(ctx context.Context, consumption ConsumptionReader,
	store FulfillmentStore, facts FulfillmentFacts) (FulfillmentOutcome, error) {
	if consumption == nil || store == nil {
		return FulfillmentOutcome{}, ErrConsumptionUnknown
	}
	state, err := consumption.State(ctx, facts.Scope, facts.ConsumptionID)
	if err != nil {
		return FulfillmentOutcome{}, Coded(err)
	}
	switch state {
	case ConsumptionConsumed:
	case ConsumptionUnknown:
		return FulfillmentOutcome{}, ErrConsumptionUnknown
	default:
		return FulfillmentOutcome{}, ErrConsumptionAbsent
	}
	outcome, err := store.Apply(ctx, facts.Scope, facts)
	if err != nil {
		return FulfillmentOutcome{}, Coded(err)
	}
	if !ValidReceiptPair(outcome.Receipt.ConsumptionState, outcome.Receipt.ApplicationState) {
		return FulfillmentOutcome{}, ErrReceiptInconsistent
	}
	return outcome, nil
}

// ReadQuotaChangeReceipt 汇总审批消费结论与计量持久应用状态，不猜测业务状态。
func ReadQuotaChangeReceipt(ctx context.Context, consumption ConsumptionReader,
	store FulfillmentStore, scope Scope, approvalID string) (ReceiptFacts, error) {
	if consumption == nil || store == nil || !quotaIdentifier.MatchString(approvalID) {
		return ReceiptFacts{}, ErrConsumptionUnknown
	}
	state, err := consumption.State(ctx, scope,
		CanonicalDigest(QuotaConsumeKind, approvalID, nil))
	if err != nil {
		return ReceiptFacts{}, Coded(err)
	}
	receipt, found, err := store.Receipt(ctx, scope, approvalID)
	if err != nil {
		return ReceiptFacts{}, Coded(err)
	}
	if !found {
		return pendingReceipt(approvalID, state)
	}
	receipt.ApprovalID, receipt.ConsumptionState = approvalID, state
	if !ValidReceiptPair(state, receipt.ApplicationState) ||
		!ValidReason(state, receipt.ApplicationState, reasonText(receipt.ReasonCode)) {
		return ReceiptFacts{}, ErrReceiptInconsistent
	}
	return receipt, nil
}

func pendingReceipt(approvalID, state string) (ReceiptFacts, error) {
	out := ReceiptFacts{ApprovalID: approvalID, ConsumptionState: state}
	switch state {
	case ConsumptionNotConsumed:
		out.ApplicationState = ApplicationNotStarted
	case ConsumptionUnknown, ConsumptionConsumed:
		out.ApplicationState = ApplicationUnknown
	default:
		return ReceiptFacts{}, ErrReceiptInconsistent
	}
	if !ValidReceiptPair(state, out.ApplicationState) {
		return ReceiptFacts{}, ErrReceiptInconsistent
	}
	return out, nil
}

func reasonText(reason *string) string {
	if reason == nil {
		return ""
	}
	return *reason
}

// Ref 把规范化申请输入收敛为可持久的脱敏摘要引用。
func (f QuotaChangeFacts) Ref() ApprovalInputRef {
	return ApprovalInputRef{ObjectID: f.ObjectID, ObjectVersion: f.ObjectVersion,
		AbsoluteLimit: f.AbsoluteLimit, SubjectKind: f.SubjectKind,
		NewAccount: f.NewAccount, Window: f.Window}
}

// EncodeRef 供命令表保存紧凑摘要引用；超出上限即拒绝，不存全文正文。
func EncodeRef(ref ApprovalInputRef) (string, error) {
	out, err := json.Marshal(ref)
	if err != nil || len(out) > maxApprovalRefBytes {
		return "", ErrQuotaChangeInvalid
	}
	return string(out), nil
}
