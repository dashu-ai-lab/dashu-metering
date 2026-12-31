package transport

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 额度组具名边界来自额度管理与恢复两份评审 OpenAPI，不新编编号或字段。
const (
	listQuotaAccountsOp      = "listQuotaAccounts"
	getQuotaBalanceOp        = "getQuotaBalance"
	requestQuotaChangeOp     = "requestQuotaChange"
	fulfillQuotaChangeOp     = "fulfillQuotaChange"
	readQuotaChangeReceiptOp = "readQuotaChangeReceipt"
	quotaCreated             = 201
	quotaLocationPrefix      = specconst.PrefixInternalV1 + "/quota-change-requests/"
	maxApprovalActions       = 100
)

var (
	quotaIdempotencyKey = regexp.MustCompile(`^[A-Za-z0-9_-]{16,128}$`)
	quotaIdentifier     = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
	// 受众分流：四类调额动作归 quotaBff，单账户余额读取归 meteringRead。
	quotaAudiences = map[string]string{
		listQuotaAccountsOp: specconst.AudienceQuota, requestQuotaChangeOp: specconst.AudienceQuota,
		fulfillQuotaChangeOp: specconst.AudienceQuota, readQuotaChangeReceiptOp: specconst.AudienceQuota,
		getQuotaBalanceOp: specconst.AudienceRead,
	}
	quotaWriteOps     = map[string]bool{requestQuotaChangeOp: true, fulfillQuotaChangeOp: true}
	quotaChangeFields = map[string]bool{
		"account_id": true, "scope": true, "subject_ref": true, "unit": true,
		"period_start": true, "period_end": true, "absolute_limit": true,
		"baseline_config_revision": true, "reason": true,
	}
	quotaChangeRequired = []string{"scope", "subject_ref", "unit",
		"period_start", "period_end", "absolute_limit", "reason"}
	approvalStatuses = map[string]bool{
		"PENDING": true, "APPROVED": true, "RETURNED": true, "WITHDRAWN": true, "EXPIRED": true,
	}
)

// QuotaResult 是窄端口返回的稳定回执或已登记六位错误码。
type QuotaResult struct {
	Data    any
	Status  int
	Code    int
	Headers http.Header
}

// QuotaService 是应用用例注入的窄端口；请求头只用于取幂等键，查询只用于列表分页。
type QuotaService func(context.Context, application.Caller, string, []byte,
	http.Header, url.Values) QuotaResult

// QuotaHandlers 逐操作注册端口；缺端口即显式依赖错误，不返回占位成功。
type QuotaHandlers struct {
	Services map[string]QuotaService
	Balance  application.QuotaBalanceView
}

// Handler 只做受众复核、契约校验、验权上下文取值与统一信封映射。
func (h *QuotaHandlers) Handler(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, ok := TrustedCaller(r)
		if !ok || caller.Audience != quotaAudiences[op] {
			WriteError(w, r, specconst.CodeForbidden)
			return
		}
		body, code := validateQuotaRequest(op, r)
		if code != specconst.CodeSuccess {
			WriteError(w, r, code)
			return
		}
		if op == getQuotaBalanceOp {
			h.writeBalance(w, r, caller)
			return
		}
		service := h.Services[op]
		if service == nil {
			WriteError(w, r, specconst.CodeDependency)
			return
		}
		result := service(r.Context(), caller, r.PathValue("approval_id"), body,
			r.Header, r.URL.Query())
		h.writeServiceResult(w, r, op, result)
	}
}

// validateQuotaRequest 校验必填头、ETag 冒充、无正文读取与写操作报文结构。
func validateQuotaRequest(op string, r *http.Request) ([]byte, int) {
	if code := quotaHeaders(op, r); code != specconst.CodeSuccess {
		return nil, code
	}
	if !quotaWriteOps[op] {
		if r.ContentLength > 0 || (r.Body != nil && !emptyBody(r)) {
			return nil, specconst.CodeBadFormat
		}
		if op == getQuotaBalanceOp && (r.URL.Query().Has("limit") || r.URL.Query().Has("cursor")) {
			return nil, specconst.CodeBadValue
		}
		if op == listQuotaAccountsOp {
			if _, err := application.ParseQuotaFilters(r.URL.Query()); err != nil {
				code, _ := application.Describe(err)
				return nil, code
			}
		}
		return nil, specconst.CodeSuccess
	}
	body, code := readStrictBody(r)
	if code != specconst.CodeSuccess {
		return nil, code
	}
	return body, quotaBodyFields(op, body)
}

// quotaHeaders 拒绝 ETag／If-Match 冒充配置基线，并核验具名员工委托与幂等键。
func quotaHeaders(op string, r *http.Request) int {
	for _, name := range []string{"If-Match", "If-None-Match", "ETag"} {
		if len(r.Header.Values(name)) != 0 {
			return specconst.CodeBadValue
		}
	}
	if quotaAudiences[op] == specconst.AudienceQuota {
		delegation := r.Header.Values(specconst.HeaderGovernance)
		if len(delegation) == 0 {
			return specconst.CodeMissingInput
		}
		if len(delegation) != 1 || delegation[0] == "" ||
			len(delegation[0]) > specconst.MaxDelegationHeader {
			return specconst.CodeBadValue
		}
	}
	if !quotaWriteOps[op] {
		return specconst.CodeSuccess
	}
	keys := r.Header.Values(specconst.HeaderIdempotency)
	if len(keys) == 0 {
		return specconst.CodeMissingInput
	}
	if len(keys) != 1 {
		return specconst.CodeBadFormat
	}
	if !quotaIdempotencyKey.MatchString(keys[0]) {
		return specconst.CodeBadValue
	}
	return specconst.CodeSuccess
}

// quotaBodyFields 严格核对报文字段集合；ETag 形状的配置修订直接按状态冲突拒绝。
func quotaBodyFields(op string, body []byte) int {
	fields, ok := admissionFields(body)
	if !ok {
		return specconst.CodeBadFormat
	}
	if op == fulfillQuotaChangeOp {
		return quotaFulfillmentFields(fields)
	}
	for name := range fields {
		if !quotaChangeFields[name] {
			return specconst.CodeBadFormat
		}
	}
	for _, name := range quotaChangeRequired {
		if fields[name] == nil {
			return specconst.CodeMissingInput
		}
	}
	if (fields["account_id"] == nil) != (fields["baseline_config_revision"] == nil) {
		return specconst.CodeBadValue
	}
	if fields["baseline_config_revision"] != nil {
		return quotaConfigRevision(fields["baseline_config_revision"])
	}
	return specconst.CodeSuccess
}

// quotaFulfillmentFields 只接受 input_digest，不接收审批材料或自动办理候选字段。
func quotaFulfillmentFields(fields map[string]json.RawMessage) int {
	if len(fields) != 1 || fields["input_digest"] == nil {
		return specconst.CodeBadValue
	}
	var digest string
	if err := json.Unmarshal(fields["input_digest"], &digest); err != nil || !ValidDigest(digest) {
		return specconst.CodeBadValue
	}
	return specconst.CodeSuccess
}

// quotaConfigRevision 拒绝 HTTP ETag 值充当账户配置修订，不推进修订、不创建账户。
func quotaConfigRevision(raw json.RawMessage) int {
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return specconst.CodeBadValue
	}
	if strings.Contains(text, "\"") || strings.HasPrefix(text, "W/") {
		return specconst.CodeConflict
	}
	if !quotaIdentifier.MatchString(text) {
		return specconst.CodeBadValue
	}
	return specconst.CodeSuccess
}

// writeBalance 按获权主体与作用域只读单账户余额，返回八字段 Balance。
func (h *QuotaHandlers) writeBalance(w http.ResponseWriter, r *http.Request,
	caller application.Caller) {
	id := r.PathValue("account_id")
	if !quotaIdentifier.MatchString(id) || id == "." || id == ".." {
		WriteError(w, r, specconst.CodeBadValue)
		return
	}
	if h.Balance == nil {
		WriteError(w, r, specconst.CodeDependency)
		return
	}
	scope := application.Scope{Tenant: caller.Tenant, Environment: caller.Environment}
	facts, err := application.ReadQuotaBalance(r.Context(), h.Balance, scope, id)
	if err != nil {
		code, _ := application.Describe(err)
		WriteError(w, r, code)
		return
	}
	WriteData(w, r, specconst.StatusOK, Balance{AccountID: facts.AccountID, Unit: facts.Unit,
		Limit: facts.Limit, Settled: facts.Settled, Reserved: facts.Reserved,
		Remaining: facts.Remaining, AsOf: facts.AsOfUTC, ConfigRevision: facts.ConfigRevision})
}

// writeServiceResult 只允许契约成功状态与合法 Location，余者失败关闭。
func (h *QuotaHandlers) writeServiceResult(
	w http.ResponseWriter, r *http.Request, op string, result QuotaResult,
) {
	if result.Code != specconst.CodeSuccess {
		WriteError(w, r, result.Code)
		return
	}
	want := specconst.StatusOK
	if op == requestQuotaChangeOp {
		want = quotaCreated
	}
	if result.Status != want || !quotaDataValid(op, result.Data) {
		WriteError(w, r, specconst.CodeInternal)
		return
	}
	if op == requestQuotaChangeOp {
		approval := result.Data.(Approval)
		location := result.Headers.Get("Location")
		if !validApproval(approval) || location != quotaLocationPrefix+approval.ID {
			WriteError(w, r, specconst.CodeInternal)
			return
		}
		w.Header().Set("Location", location)
	}
	WriteData(w, r, result.Status, result.Data)
}

// quotaDataValid 逐操作绑定响应 Schema，不允许不同端点混用报文。
func quotaDataValid(op string, data any) bool {
	switch op {
	case requestQuotaChangeOp:
		_, ok := data.(Approval)
		return ok
	case fulfillQuotaChangeOp:
		_, ok := data.(Balance)
		return ok
	case readQuotaChangeReceiptOp:
		_, ok := data.(QuotaChangeReceipt)
		return ok
	case listQuotaAccountsOp:
		list, ok := data.(QuotaList)
		return ok && quotaListValid(list)
	default:
		return false
	}
}

// quotaListValid 只放行登记边界内的当前可见项与游标；末页游标必须为 null。
func quotaListValid(list QuotaList) bool {
	if list.Items == nil || len(list.Items) > application.QuotaMaxLimit {
		return false
	}
	if list.NextCursor == nil {
		return true
	}
	cursor := *list.NextCursor
	if len(cursor) == 0 || len(cursor) > specconst.MaxCursor {
		return false
	}
	parts := strings.Split(cursor, "|")
	return len(parts) == 3 && application.ValidQuotaDigest(parts[0]) &&
		parts[1] != "" && parts[2] != ""
}

// validApproval 校验受理回执八字段与时效，不接受 ETag 形状的配置修订。
func validApproval(a Approval) bool {
	if !quotaIdentifier.MatchString(a.ID) || !quotaIdentifier.MatchString(a.ObjectID) ||
		!quotaIdentifier.MatchString(a.ObjectVersion) || !quotaIdentifier.MatchString(a.Action) ||
		!ValidDigest(a.InputDigest) || !approvalStatuses[a.Status] ||
		len(a.AllowedActions) > maxApprovalActions {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, a.ExpiresAt)
	return err == nil
}
