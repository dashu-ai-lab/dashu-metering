package metering

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Fault is a registered platform business code; transport owns its serialization.
type Fault int

func (f Fault) Error() string { return messages[f] }

const (
	InvalidFormat  Fault = 400001
	Missing        Fault = 400002
	Invalid        Fault = 400003
	Unauthorized   Fault = 401001
	Expired        Fault = 401002
	Forbidden      Fault = 403001
	NotFound       Fault = 404001
	Conflict       Fault = 409001
	ReplayClash    Fault = 409002
	ProjectQuota   Fault = 429003
	OtherQuota     Fault = 429004
	Internal       Fault = 500001
	DatabaseDown   Fault = 503001
	PolicyDown     Fault = 503002
	DependencyDown Fault = 503003
)

var messages = map[Fault]string{
	InvalidFormat: "请求格式不合法", Missing: "缺少必填参数", Invalid: "请求参数不合法", Unauthorized: "未提供有效凭据", Expired: "凭据已过期", Forbidden: "当前主体无操作权限", NotFound: "对象不存在或不可见", Conflict: "当前业务状态不允许该操作", ReplayClash: "同一幂等键对应不同请求内容", ProjectQuota: "项目用量额度耗尽", OtherQuota: "其他主体用量额度耗尽", Internal: "服务内部错误", DatabaseDown: "数据库不可用", PolicyDown: "授权服务不可用", DependencyDown: "必需依赖不可用",
}

func classify(err error, fallback Fault) Fault {
	var f Fault
	if errors.As(err, &f) && messages[f] != "" {
		return f
	}
	return fallback
}

// Audience 是目标契约的写入宿主受众；旧 Governance 受众不再进入装配。
const Audience = "meteringRuntime"

// ReportAudience 不可用于执行计量写入或恢复路径。
const ReportAudience = "meteringRead"

type Scope struct{ Tenant, Environment string }
type Principal struct {
	Scope
	Client, Subject, Project string
}
type Credentials struct{ Bearer, Delegation, Audience string }
type Access struct{ Action, InvocationID, AccountID, TaskID, ResourceID, Project string }

// Policy validates issuer, audience and delegation before returning a scope.
// Accounts resolves the applicable quota accounts from trusted task/project and
// subject context; it must never trust account identifiers supplied by the caller.
type Policy interface {
	Authenticate(context.Context, Credentials) (Principal, error)
	Authorize(context.Context, Principal, Access) (bool, error)
	Accounts(context.Context, Principal, Access, Bound) (AccountSelection, error)
}
type AccountSelection struct {
	Project string
	Other   []string
}

// Proofs must verify final authoritative usage or confirmed zero usage for this
// exact scoped physical invocation. A job timeout is not zero-use evidence.
// Return Conflict for a known mismatch and DependencyDown for unknown evidence.
type Proofs interface {
	ConfirmUsage(context.Context, Principal, Invocation, Settlement) error
	ConfirmZero(context.Context, Principal, Invocation, string) error
}

// Approval consumes only the exact approved command and must be idempotent for
// operationID, including a retry after an unknown outcome. It must check actor,
// environment, target, final decision, validity and the digest before consumption.
type Approval interface {
	ConsumeQuotaChange(context.Context, Principal, string, QuotaChange) error
}

type Bound struct {
	Units        int64  `json:"units"`
	Unit         string `json:"unit"`
	PriceVersion string `json:"price_version"`
}
type Reserve struct {
	TaskID     string `json:"task_id"`
	ResourceID string `json:"resource_id"`
	Bound      Bound  `json:"bound"`
	Project    string `json:"project_ref,omitempty"`
}
type Settlement struct {
	ReceiptRef  string    `json:"receipt_ref"`
	ActualUnits int64     `json:"actual_units"`
	Unit        string    `json:"unit"`
	OccurredAt  time.Time `json:"occurred_at"`
}
type QuotaChange struct {
	AccountID        string `json:"account_id"`
	ApprovalID       string `json:"approval_id"`
	InputDigest      string `json:"input_digest"`
	ExpectedRevision string `json:"expected_policy_revision"`
	NewLimit         int64  `json:"new_limit"`
}
type LimitReceipt struct {
	AccountID string `json:"account_id"`
	NewLimit  int64  `json:"new_limit"`
	Revision  string `json:"policy_revision"`
}

// QuotaDigest locks the exact approved action and business inputs. It is not
// used to authenticate an approval; only the authoritative approval adapter can.
func QuotaDigest(q QuotaChange) string {
	return "sha256:" + fingerprint(struct {
		Action           string `json:"action"`
		AccountID        string `json:"account_id"`
		ExpectedRevision string `json:"expected_policy_revision"`
		NewLimit         int64  `json:"new_limit"`
	}{"metering.quota.change", q.AccountID, q.ExpectedRevision, q.NewLimit})
}

type State string

const (
	Reserved    State = "RESERVED"
	Settled     State = "SETTLED"
	Released    State = "RELEASED"
	Reconciling State = "RECONCILING"
)

type Reservation struct {
	InvocationID  string    `json:"invocation_id"`
	ID            string    `json:"reservation_id"`
	State         State     `json:"state"`
	AccountRefs   []string  `json:"account_refs"`
	ReservedUnits int64     `json:"reserved_units"`
	ExpiresAt     time.Time `json:"expires_at"`
}

// TaskExecutionResolver obtains the current execution fence from trusted domain
// sources, not from JSON or caller-supplied account identifiers.
type TaskExecutionResolver interface {
	ResolveTaskExecution(context.Context, Principal, Access) (TaskExecutionFence, error)
}

type TaskExecutionFence struct {
	Scope
	TaskID, AttemptID, ClaimID                  string
	ClaimEpoch                                  uint64
	ConfigID, ConfigVersion, ConfigDigest       string
	ResourceID, ResourceVersion, ResourceDigest string
	BindingID                                   string
	BindingGeneration                           uint64
	ExecutionSubject, Employee, Project         string
	LogicalModel, ToolKey                       string
	Groups                                      []string
}

func (f TaskExecutionFence) matches(p Principal, a Access) bool {
	return f.Scope == p.Scope && f.TaskID == a.TaskID && f.ResourceID == a.ResourceID && f.Project == a.Project && f.Employee == p.Subject &&
		ids(f.TaskID, f.AttemptID, f.ClaimID, f.ConfigID, f.ConfigVersion, f.ResourceID, f.ResourceVersion, f.BindingID, f.ExecutionSubject, f.Employee) == nil &&
		f.ClaimEpoch > 0 && f.BindingGeneration > 0 && isDigest(f.ConfigDigest) && isDigest(f.ResourceDigest) &&
		((validID(f.LogicalModel) && f.ToolKey == "") || (validID(f.ToolKey) && f.LogicalModel == ""))
}

// Empty Environment or ResourceID means an explicitly global account dimension.
// Kind, Ref and Tenant remain mandatory for the strict path.
type AccountScope struct{ Tenant, Environment, ResourceID, Kind, Ref string }

func (a AccountScope) matches(f TaskExecutionFence) bool {
	if a.Tenant != f.Tenant || !validID(a.Ref) || (a.Environment != "" && a.Environment != f.Environment) || (a.ResourceID != "" && a.ResourceID != f.ResourceID) {
		return false
	}
	switch a.Kind {
	case "TENANT":
		return a.Ref == f.Tenant
	case "PRINCIPAL":
		return a.Ref == f.Employee
	case "PROJECT":
		return a.Ref == f.Project
	case "GROUP":
		for _, group := range f.Groups {
			if group == a.Ref {
				return true
			}
		}
	}
	return false
}

type Invocation struct {
	Reservation
	Fence       *TaskExecutionFence `json:"-"`
	Request     Reserve
	Settlement  *Settlement
	EvidenceRef string
}

func (i Invocation) access(action string) Access {
	return Access{Action: action, InvocationID: i.InvocationID, TaskID: i.Request.TaskID, ResourceID: i.Request.ResourceID, Project: i.Request.Project}
}
func (i Invocation) snapshot(now time.Time) Reservation {
	out := i.Reservation
	out.AccountRefs = append([]string(nil), out.AccountRefs...)
	if out.State == Reserved && !now.Before(out.ExpiresAt) {
		out.State = Reconciling
	}
	return out
}

type Balance struct {
	AccountID   string    `json:"account_id"`
	Limit       int64     `json:"limit"`
	Reserved    int64     `json:"reserved"`
	Spent       int64     `json:"spent"`
	PeriodStart time.Time `json:"period_start"`
	PeriodEnd   time.Time `json:"period_end"`
}
type Account struct {
	Balance
	Unit, PriceVersion, Revision string
	Attribution                  AccountScope
}
type LedgerEntry struct {
	Operation, Reference, AccountID string
	ReservedDelta, SpentDelta       int64
	At                              time.Time
}

func fingerprint(v any) string {
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}
func validID(s string) bool {
	return s != "" && s != "." && s != ".." && utf8.ValidString(s) && utf8.RuneCountInString(s) <= 128 && strings.TrimSpace(s) == s && strings.IndexFunc(s, unicode.IsControl) < 0 && !strings.ContainsAny(s, "/\\?#")
}
func ids(values ...string) error {
	for _, s := range values {
		if s == "" {
			return Missing
		}
		if !validID(s) {
			return Invalid
		}
	}
	return nil
}
func isDigest(s string) bool {
	if len(s) != 71 || !strings.HasPrefix(s, "sha256:") {
		return false
	}
	for _, c := range s[7:] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}
