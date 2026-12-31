package application

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 调额申请的具名边界；周期按 UTC 左闭右开比较，不静默压缩时间窗。
const (
	maxQuotaScopeField  = 128
	maxApprovalActions  = 100
	quotaApprovalStatus = "PENDING"
)

var (
	// ErrQuotaChangeInvalid 表示申请输入违反契约，不创建申请、不生成 input_digest。
	ErrQuotaChangeInvalid = specconst.Fail(specconst.CodeBadValue, "调额申请输入不合法", nil)
	// ErrQuotaOverlap 表示同范围重叠周期无明确同时约束策略，保留原账户唯一键。
	ErrQuotaOverlap = specconst.Fail(specconst.CodeConflict, "账户周期重叠", nil)
	// ErrQuotaApprovalInvalid 表示审批权威未给出可读且自洽的持久受理回执。
	ErrQuotaApprovalInvalid = specconst.Fail(specconst.CodeDependency, "审批受理回执不自洽", nil)
	quotaKeyPattern         = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
)

// QuotaScopeRef 是申请锁定的精确作用域，缺省不得推导为通配。
type QuotaScopeRef struct {
	ResourceID     string `json:"resource_id"`
	ProjectRef     string `json:"project_ref"`
	EnvironmentRef string `json:"environment_ref"`
	DataScopeRef   string `json:"data_scope_ref"`
}

// QuotaChangeRequest 是申请报文九字段；已有账户与新建账户条件恰居其一。
type QuotaChangeRequest struct {
	AccountID              string        `json:"account_id"`
	Scope                  QuotaScopeRef `json:"scope"`
	SubjectRef             string        `json:"subject_ref"`
	Unit                   string        `json:"unit"`
	PeriodStart            string        `json:"period_start"`
	PeriodEnd              string        `json:"period_end"`
	AbsoluteLimit          string        `json:"absolute_limit"`
	BaselineConfigRevision string        `json:"baseline_config_revision"`
	Reason                 string        `json:"reason"`
}

// QuotaChangeFacts 是规范化申请输入，供审批受理与后续办理按原摘要重验。
type QuotaChangeFacts struct {
	Scope         Scope
	Key           CommandKey
	Window        QuotaWindow
	Digest        string
	ObjectID      string
	ObjectVersion string
	NewAccount    bool
	SubjectKind   string
	AbsoluteLimit string
	Reason        string
}

// QuotaWindow 是 UTC 左闭右开周期与作用范围，重叠判定只由权威账户配置给出。
type QuotaWindow struct {
	ScopeRef, SubjectRef, Unit string
	StartsAtUTC, EndsAtUTC     string
}

// ApprovalInput 只登记审批输入摘要，不含账户或账本写入能力。
type ApprovalInput struct {
	Key           CommandKey
	Digest        string
	Window        QuotaWindow
	ObjectID      string
	ObjectVersion string
	NewAccount    bool
	AbsoluteLimit string
	Reason        string
	ScopeKey      string
}

// ApprovalRecord 是审批域持久创建且可读的受理回执，不代表计量已应用。
type ApprovalRecord struct {
	ID             string
	ObjectID       string
	ObjectVersion  string
	Digest         string
	Action         string
	Status         string
	ExpiresAtUTC   string
	AllowedActions []string
}

// ApprovalAuthority 是审批域窄端口；申请不能经此端口改写计量账户或账本。
type ApprovalAuthority interface {
	Create(context.Context, Scope, ApprovalInput) (ApprovalRecord, error)
	Read(context.Context, Scope, string) (ApprovalRecord, error)
}

// ApprovalCommandStore 提供原键重放核对与命令登记，申请链路不写账户或账本。
type ApprovalCommandStore interface {
	RequestDigest(context.Context, Scope, QuotaChangeFacts) (string, string, bool, error)
	SaveApproval(context.Context, Scope, QuotaChangeFacts, string) error
}

// QuotaPeriodReader 只读既有账户周期，不静默合并或选择最宽松账户。
type QuotaPeriodReader interface {
	Overlapping(context.Context, Scope, QuotaWindow) (bool, error)
}

// PrepareQuotaChange 严格解码、校验并规范化申请；失败不生成 input_digest。
func PrepareQuotaChange(caller Caller, body []byte, key string) (QuotaChangeFacts, error) {
	var req QuotaChangeRequest
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil || !errors.Is(dec.Decode(new(any)), io.EOF) {
		return QuotaChangeFacts{}, ErrQuotaChangeInvalid
	}
	facts, ok := normalizeQuotaChange(caller, req, key)
	if !ok {
		return QuotaChangeFacts{}, ErrQuotaChangeInvalid
	}
	return facts, nil
}

// normalizeQuotaChange 用定点值与 UTC 时点比较，不允许浮点、字符串或零值补齐。
func normalizeQuotaChange(caller Caller, req QuotaChangeRequest,
	key string) (QuotaChangeFacts, bool) {
	if !quotaKeyPattern.MatchString(key) || caller.Tenant == "" || caller.Environment == "" ||
		(req.AccountID == "") != (req.BaselineConfigRevision == "") ||
		!quotaRefValid(req.AccountID, true) || !quotaRefValid(req.BaselineConfigRevision, true) ||
		!quotaRefValid(req.SubjectRef, false) || req.Unit == "" ||
		len(req.Unit) > maxQuotaUnit || req.Reason == "" ||
		len(req.Reason) > specconst.MaxReasonLength || !quotaScopeValid(req.Scope) {
		return QuotaChangeFacts{}, false
	}
	if _, err := domain.FixedDecimal(req.AbsoluteLimit); err != nil {
		return QuotaChangeFacts{}, false
	}
	start, okStart := time.Parse(time.RFC3339Nano, req.PeriodStart)
	end, okEnd := time.Parse(time.RFC3339Nano, req.PeriodEnd)
	if okStart != nil || okEnd != nil || !start.UTC().Before(end.UTC()) {
		return QuotaChangeFacts{}, false
	}
	window := QuotaWindow{ScopeRef: quotaScopeKey(req.Scope), SubjectRef: req.SubjectRef,
		Unit: req.Unit, StartsAtUTC: start.UTC().Format(time.RFC3339Nano),
		EndsAtUTC: end.UTC().Format(time.RFC3339Nano)}
	canonical, err := json.Marshal(window)
	if err != nil {
		return QuotaChangeFacts{}, false
	}
	objectID := req.AccountID
	if objectID == "" {
		objectID = CanonicalDigest(caller.Action, "new-account", canonical)
	}
	return QuotaChangeFacts{
		Scope: Scope{Tenant: caller.Tenant, Environment: caller.Environment},
		Key: CommandKey{Scope: Scope{Tenant: caller.Tenant, Environment: caller.Environment},
			Service: caller.Service, Action: caller.Action, Original: key},
		Window: window, Digest: CanonicalDigest(caller.Action, objectID, canonicalQuotaInput(req, canonical)),
		ObjectID: objectID, ObjectVersion: req.BaselineConfigRevision,
		NewAccount: req.AccountID == "", SubjectKind: quotaSubjectKind(req.Scope),
		AbsoluteLimit: req.AbsoluteLimit, Reason: req.Reason,
	}, true
}

// canonicalQuotaInput 按固定字段序规范化申请输入；凭据与诊断头不入摘要。
func canonicalQuotaInput(req QuotaChangeRequest, window []byte) []byte {
	fields := []string{req.Scope.ProjectRef, req.Scope.ResourceID, req.Scope.EnvironmentRef,
		req.Scope.DataScopeRef, req.SubjectRef, req.Unit, req.AbsoluteLimit,
		req.AccountID, req.BaselineConfigRevision, req.Reason, string(window)}
	out, err := json.Marshal(fields)
	if err != nil {
		return nil
	}
	return out
}

func quotaRefValid(text string, optional bool) bool {
	if text == "" {
		return optional
	}
	return len(text) <= maxQuotaScopeField && quotaIdentifier.MatchString(text)
}

func quotaScopeValid(scope QuotaScopeRef) bool {
	for _, text := range []string{scope.ResourceID, scope.ProjectRef,
		scope.EnvironmentRef, scope.DataScopeRef} {
		if !quotaRefValid(text, true) {
			return false
		}
	}
	return scope.ProjectRef != "" || scope.ResourceID != "" || scope.DataScopeRef != ""
}

// quotaSubjectKind 按显式作用域归因主体种类；缺项目范围只登记个人主体，不推导通配。
func quotaSubjectKind(scope QuotaScopeRef) string {
	if scope.ProjectRef != "" {
		return "project"
	}
	return "personal"
}

// quotaScopeKey 只由精确作用域字段拼接，不把环境或租户自报值作为作用域。
func quotaScopeKey(scope QuotaScopeRef) string {
	return scope.ResourceID + "|" + scope.ProjectRef + "|" + scope.EnvironmentRef +
		"|" + scope.DataScopeRef
}

// RequestQuotaChange 先查重叠周期，再交由审批域持久受理；0 次账户／账本写入。
func RequestQuotaChange(ctx context.Context, authority ApprovalAuthority,
	periods QuotaPeriodReader, facts QuotaChangeFacts) (ApprovalRecord, error) {
	if authority == nil || periods == nil {
		return ApprovalRecord{}, ErrQuotaApprovalInvalid
	}
	if facts.NewAccount {
		overlap, err := periods.Overlapping(ctx, facts.Scope, facts.Window)
		if err != nil {
			return ApprovalRecord{}, Coded(err)
		}
		if overlap {
			return ApprovalRecord{}, ErrQuotaOverlap
		}
	}
	record, err := authority.Create(ctx, facts.Scope, ApprovalInput{Key: facts.Key,
		Digest: facts.Digest, Window: facts.Window, ObjectID: facts.ObjectID,
		ObjectVersion: facts.ObjectVersion, NewAccount: facts.NewAccount,
		AbsoluteLimit: facts.AbsoluteLimit, Reason: facts.Reason,
		ScopeKey: facts.Window.ScopeRef})
	if err != nil {
		return ApprovalRecord{}, Coded(err)
	}
	if !validApprovalRecord(record, facts) {
		return ApprovalRecord{}, ErrQuotaApprovalInvalid
	}
	return record, nil
}

// CheckQuotaChangeReplay 在审批创建之前核对同键摘要；异参不得推断前次申请未执行。
func CheckQuotaChangeReplay(ctx context.Context, store ApprovalCommandStore,
	facts QuotaChangeFacts) (string, bool, error) {
	if store == nil {
		return "", false, ErrQuotaApprovalInvalid
	}
	digest, approvalID, found, err := store.RequestDigest(ctx, facts.Scope, facts)
	if err != nil {
		return "", false, Coded(err)
	}
	if !found {
		return "", false, nil
	}
	if digest != facts.Digest {
		return "", false, ErrReplayClash
	}
	return approvalID, true, nil
}

// ReadQuotaChangeApproval 只按原审批标识读回原回执，不创建第二份 Approval。
func ReadQuotaChangeApproval(ctx context.Context, authority ApprovalAuthority,
	facts QuotaChangeFacts, approvalID string) (ApprovalRecord, error) {
	if authority == nil || !quotaIdentifier.MatchString(approvalID) {
		return ApprovalRecord{}, ErrQuotaApprovalInvalid
	}
	record, err := authority.Read(ctx, facts.Scope, approvalID)
	if err != nil {
		return ApprovalRecord{}, Coded(err)
	}
	if record.ID != approvalID || record.Digest != facts.Digest {
		return ApprovalRecord{}, ErrQuotaApprovalInvalid
	}
	return record, nil
}

// validApprovalRecord 要求回执与输入摘要、对象基线及持久状态逐项自洽。
func validApprovalRecord(record ApprovalRecord, facts QuotaChangeFacts) bool {
	if !quotaIdentifier.MatchString(record.ID) || record.Digest != facts.Digest ||
		record.ObjectID != facts.ObjectID || record.ObjectVersion != facts.ObjectVersion ||
		record.Status != quotaApprovalStatus || record.Action == "" ||
		len(record.Action) > maxQuotaScopeField || len(record.AllowedActions) > maxApprovalActions ||
		!quotaRefValid(record.ObjectVersion, true) {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, record.ExpiresAtUTC)
	return err == nil
}
