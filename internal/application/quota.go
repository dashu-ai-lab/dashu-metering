package application

import (
	"context"
	"regexp"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 余额投影的具名边界；账户不可见与投影不自洽分别按已登记码失败关闭。
const (
	maxQuotaUnit = 256
)

var (
	ErrQuotaBalanceMissing = specconst.Fail(specconst.CodeNotFound, "账户余额不可见", nil)
	ErrQuotaBalanceInvalid = specconst.Fail(specconst.CodeDependency, "余额投影不自洽", nil)
	ErrQuotaBalanceBadID   = specconst.Fail(specconst.CodeBadValue, "账户标识不合法", nil)
	quotaIdentifier        = regexp.MustCompile(`^[A-Za-z0-9_.:-]{1,128}$`)
)

// QuotaBalanceView 是 meter 单库只读余额投影，不写账户、账本或预占。
type QuotaBalanceView interface {
	Balance(context.Context, Scope, string) (BalanceFacts, bool, error)
}

// BalanceFacts 是权威读取水位与定点分项；Remaining 只由领域不变量计算。
type BalanceFacts struct {
	AccountID      string
	Unit           string
	Limit          string
	Settled        string
	Reserved       string
	Remaining      string
	AsOfUTC        string
	ConfigRevision string
}

// ReadQuotaBalance 只读单账户余额：定点计算剩余额，超额时如实保留已结算与持有额。
// as_of 直接取权威读取水位，不伪造时点；config_revision 是账户配置修订而非 HTTP ETag。
func ReadQuotaBalance(ctx context.Context, view QuotaBalanceView, scope Scope,
	account string) (BalanceFacts, error) {
	if !quotaIdentifier.MatchString(account) || account == "." || account == ".." {
		return BalanceFacts{}, ErrQuotaBalanceBadID
	}
	if view == nil || scope.Tenant == "" || scope.Environment == "" {
		return BalanceFacts{}, ErrQuotaBalanceInvalid
	}
	facts, found, err := view.Balance(ctx, scope, account)
	if err != nil {
		return BalanceFacts{}, Coded(err)
	}
	if !found {
		return BalanceFacts{}, ErrQuotaBalanceMissing
	}
	if !validBalanceFacts(facts, account) {
		return BalanceFacts{}, ErrQuotaBalanceInvalid
	}
	remaining, err := domain.Remaining(facts.Limit, facts.Settled, facts.Reserved)
	if err != nil {
		return BalanceFacts{}, ErrQuotaBalanceInvalid
	}
	facts.Remaining = remaining
	return facts, nil
}

// validBalanceFacts 拒绝跨域镜像、伪造水位与非账户配置修订，不把未知填零。
func validBalanceFacts(facts BalanceFacts, account string) bool {
	if facts.AccountID != account || facts.Unit == "" || len(facts.Unit) > maxQuotaUnit ||
		!quotaIdentifier.MatchString(facts.ConfigRevision) {
		return false
	}
	_, err := time.Parse(time.RFC3339Nano, facts.AsOfUTC)
	return err == nil
}
