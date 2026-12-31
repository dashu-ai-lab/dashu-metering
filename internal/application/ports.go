// Package application 划定应用用例与事务边界，只依赖领域类型和窄端口。
package application

import (
	"context"
	"errors"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// Scope 是受信服务上下文给出的租户与环境，绝不接受请求体自报身份。
type Scope struct {
	Tenant      string
	Environment string
}

// Caller 是三步验权后的可信调用方投影，含宿主受众与独立动作。
type Caller struct {
	Service     string
	Audience    string
	Action      string
	Subject     string
	Mode        string
	Tenant      string
	Environment string
}

// MeterStore 把账务写入收敛为 meter 单库本地事务；事务外副作用不得由回调重放。
type MeterStore interface {
	Tx(context.Context, Scope, func(Tx) error) error
	View(context.Context, Scope, func(View) error) error
}

// Tx 是应用用例可见的窄事务端口，不含 SQL、连接或 HTTP 类型。
type Tx interface {
	View
	SaveCommand(ctx context.Context, key CommandKey, receipt Receipt) error
	Hold(ctx context.Context, facts AdmissionFacts) error
	Admit(ctx context.Context, invocation, dispatch, digest string) (bool, error)
	Settle(ctx context.Context, facts SettlementFacts) (bool, error)
	Release(ctx context.Context, facts ReleaseFacts) (bool, error)
	Postpone(ctx context.Context, invocation, now, nextCheck string) error
}

// View 提供只读投影，不返回账本或供应商原始报文正文。
type View interface {
	Reservation(ctx context.Context, invocation string) (ReservationView, bool, error)
	Accounts(ctx context.Context, scope string) ([]AccountHit, error)
	Command(ctx context.Context, key CommandKey, digest string) (Receipt, bool, error)
}

// CommandKey 是持久命令的业务唯一键域。
type CommandKey struct {
	Scope    Scope
	Service  string
	Action   string
	Original string
}

// Receipt 是已持久的原回执；StatusCode 为原 HTTP 状态，Digest 绑定规范化请求摘要。
type Receipt struct {
	StatusCode int
	Digest     string
	Body       []byte
}

// AccountHit 是一次调用在准入事务内重新计算的账户命中集合成员。
type AccountHit struct {
	AccountID string
	Unit      string
	Currency  string
}

// AdmissionFacts 是合并准入事务内的不可变事实，不含请求正文、凭据或诊断头。
// 账户命中由事务内 Accounts 重新计算后填入，不以预检结果或代理头代替。
type AdmissionFacts struct {
	Invocation, Dispatch, Digest, ScopeKey            string
	PriceVersion, PriceSnapshot, BoundUnits           string
	GrantExpiresAtUTC, NextCheckAtUTC, OccurredAtUTC  string
	IdentityRef, ExecutionBindingRef, RootTaskRef     string
	ApplicablePolicyRef, ModelRef, ResourceVersionRef string
	Accounts                                          []AccountHit
}

// SettlementFacts 是结算事务内的可信最终用量声明；单位、费率与分项必须与锁价快照逐项一致。
type SettlementFacts struct {
	Invocation, Digest, Evidence, ActualUnits, Unit, PriceVersion, OccurredAtUTC string
}

// ReleaseFacts 是释放事务内的依据引用；未准入可省略 Evidence，由计量本域原子建立围栏。
type ReleaseFacts struct {
	Invocation, Digest, Evidence, OccurredAtUTC string
}

// ReservationView 是两条状态轴与占额的只读投影，不含最终实耗推断。
type ReservationView struct {
	InvocationID   string
	State          string
	DispatchState  string
	BoundUnits     string
	HeldUnits      string
	PriceSnapshot  string
	NextCheckAtUTC string
}

// Describe 把层间错误收敛成已登记六位码与可安全展示的描述；已带码错误优先沿用。
func Describe(err error) (int, string) {
	if err == nil {
		return specconst.CodeSuccess, specconst.SuccessMessage
	}
	if code, message, ok := specconst.CodeOf(err); ok {
		return code, message
	}
	switch {
	case errors.Is(err, ErrBindingMismatch):
		return specconst.CodeForbidden, "绑定关系不一致"
	case errors.Is(err, ErrAdmissionConflict), errors.Is(err, ErrTariffConflict),
		errors.Is(err, ErrEvidenceIncomplete), errors.Is(err, ErrAccountFrozen):
		return specconst.CodeConflict, "状态冲突"
	case errors.Is(err, ErrReplayClash):
		return specconst.CodeReplayClash, "幂等键冲突"
	case errors.Is(err, ErrQuotaExhausted):
		return specconst.CodeSubjectQuota, "额度不足"
	case errors.Is(err, ErrProjectionDown), errors.Is(err, ErrTariffUnavailable),
		errors.Is(err, ErrAccountHitsIncomplete), errors.Is(err, ErrReservationInconsistent):
		return specconst.CodeDependency, "内部依赖不可用"
	default:
		return specconst.CodeDatabase, "内部依赖不可用"
	}
}

// Coded 把应用出口错误补齐登记码与安全描述，保留可诊断的原因链。
func Coded(err error) error {
	if err == nil {
		return nil
	}
	if _, _, ok := specconst.CodeOf(err); ok {
		return err
	}
	code, message := Describe(err)
	return specconst.Fail(code, message, err)
}

// IdentityVerifier 在事务外验真服务身份与委托，失败关闭不得降级为空权限。
type IdentityVerifier interface {
	Verify(context.Context, string, string) (Caller, error)
}

// AuthorityVerifier 在事务外做逐对象与查询级在线判权。
type AuthorityVerifier interface {
	Decide(context.Context, Caller, Scope, string) (bool, error)
}

// EvidenceReader 在事务外读取网关证据；未知结果必须保持未决占额。
type EvidenceReader interface {
	FinalUsage(context.Context, string) (string, bool, error)
}

// RecoveryScanner 只列出到点未决调用，供对账主体按原键、原账户与原锁价继续查证。
type RecoveryScanner interface {
	Due(context.Context, Scope, string) ([]string, error)
}
