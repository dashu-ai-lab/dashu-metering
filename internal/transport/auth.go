package transport

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 三步验权使用的具名错误，适配器不得把权威不可用映射成业务拒绝。
var (
	ErrCredentials   = specconst.Fail(specconst.CodeUnauthorized, "凭据缺失", nil)
	ErrActionDenied  = specconst.Fail(specconst.CodeForbidden, "动作未授权", nil)
	ErrAuthorityDown = specconst.Fail(specconst.CodePolicy, "授权权威不可用", nil)
)

// Authorizer 按服务端配置与可信验真结果做「认服务／认动作／认对象」三步验权。
// 静态登记项与请求头中的 allowed_callers、audience_host 或追踪头都不是已签发权限。
type Authorizer struct {
	Audiences   map[string]bool
	Actions     map[string]bool
	Tenant      string
	Environment string
	TaskLeaf    []byte
	Identity    application.IdentityVerifier
	Authority   application.AuthorityVerifier
}

type callerContextKey struct{}

// TrustedCaller 只返回三步验权后绑定的可信调用方；处理器不得用请求头替代。
func TrustedCaller(r *http.Request) (application.Caller, bool) {
	caller, ok := r.Context().Value(callerContextKey{}).(application.Caller)
	return caller, ok
}

// Guard 把操作元数据与验权结果绑定到处理器；未提供验真器时默认 DENY。
func (a *Authorizer) Guard(op Operation, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, code := a.check(r, op)
		if code != specconst.CodeSuccess {
			WriteError(w, r, code)
			return
		}
		ctx := context.WithValue(r.Context(), callerContextKey{}, caller)
		next(w, r.WithContext(ctx))
	}
}

func (a *Authorizer) check(r *http.Request, op Operation) (application.Caller, int) {
	if a == nil || a.Identity == nil || !a.Audiences[op.Audience] || !a.Actions[op.Action] {
		return application.Caller{}, specconst.CodeForbidden
	}
	code := a.verifyService(r, op)
	if code != specconst.CodeSuccess {
		return application.Caller{}, code
	}
	caller, err := a.Identity.Verify(r.Context(), bearer(r.Header), single(r.Header, specconst.HeaderTaskDelegation))
	if err != nil {
		return application.Caller{}, identityCode(err)
	}
	if caller.Audience != op.Audience || caller.Action != op.Action || caller.Mode != op.Mode ||
		!a.Audiences[caller.Audience] || !a.Actions[caller.Action] {
		return application.Caller{}, specconst.CodeForbidden
	}
	return caller, a.verifyObject(r, op, caller)
}

// verifyService 核验 mTLS 工作负载、单一 Bearer 与固定任务宿主叶证书。
func (a *Authorizer) verifyService(r *http.Request, op Operation) int {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.VerifiedChains[0]) == 0 ||
		len(bearer(r.Header)) == 0 || single(r.Header, "Authorization") == "" {
		return specconst.CodeUnauthorized
	}
	if op.Audience == specconst.AudienceTask {
		peer := r.TLS.VerifiedChains[0][0]
		if len(a.TaskLeaf) == 0 || !bytesEqual(peer.Raw, a.TaskLeaf) {
			return specconst.CodeForbidden
		}
	}
	return specconst.CodeSuccess
}

// verifyObject 用可信租户／环境与逐对象在线判权收口，不用请求体或代理头自报身份。
func (a *Authorizer) verifyObject(r *http.Request, op Operation, caller application.Caller) int {
	if caller.Tenant != a.Tenant || caller.Environment != a.Environment {
		return specconst.CodeForbidden
	}
	if a.Authority == nil {
		return specconst.CodeForbidden
	}
	scope := application.Scope{Tenant: caller.Tenant, Environment: caller.Environment}
	ok, err := a.Authority.Decide(r.Context(), caller, scope, objectID(r, op))
	if err != nil || errors.Is(err, ErrAuthorityDown) {
		return specconst.CodePolicy
	}
	if !ok {
		return specconst.CodeForbidden
	}
	return specconst.CodeSuccess
}

func bearer(h http.Header) string {
	raw := single(h, "Authorization")
	parts := strings.Fields(raw)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return ""
	}
	return parts[1]
}

// single 拒绝重复头；重复的身份或委托头不参与授权判定。
func single(h http.Header, name string) string {
	values := h.Values(name)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func identityCode(err error) int {
	switch {
	case errors.Is(err, ErrCredentials), errors.Is(err, context.Canceled):
		return specconst.CodeUnauthorized
	case errors.Is(err, ErrAuthorityDown):
		return specconst.CodePolicy
	default:
		return specconst.CodeUnauthorized
	}
}

func objectID(r *http.Request, op Operation) string {
	if strings.Contains(op.Path, "{invocation_id}") {
		return r.PathValue("invocation_id")
	}
	if strings.Contains(op.Path, "{account_id}") {
		return r.PathValue("account_id")
	}
	return r.URL.Path
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
