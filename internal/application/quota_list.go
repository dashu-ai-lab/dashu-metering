package application

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 列表分页边界来自额度管理评审稿；游标绑定身份、筛选、权限修订与首读水位。
const (
	QuotaDefaultLimit = 50
	QuotaMaxLimit     = 100
	quotaCursorLimit  = 2048
)

var (
	// ErrQuotaAuthorityDown 表示在线判权依赖不可用，不降级为业务拒绝或成功空列表。
	ErrQuotaAuthorityDown = specconst.Fail(specconst.CodePolicy, "授权权威不可用", nil)
	// ErrQuotaRevisionChanged 表示分页期间权限或可见汇总变化，必须从第一页重查。
	ErrQuotaRevisionChanged = specconst.Fail(specconst.CodeConflict, "权限修订已变化", nil)
	// ErrQuotaCursorInvalid 表示游标不属于本次查询身份、筛选、修订或首读水位。
	ErrQuotaCursorInvalid = specconst.Fail(specconst.CodeBadValue, "列表游标不可用", nil)
)

// QuotaListFilters 是查询级筛选；省略过滤条件不得扩大委托范围。
type QuotaListFilters struct {
	ProjectRef string
	SubjectRef string
	Limit      int
}

// QuotaItem 只展示已存在且可见账户的配置，不表示余额。
type QuotaItem struct {
	ID          string
	Scope       QuotaScopeRef
	SubjectRef  string
	Unit        string
	PeriodStart string
	PeriodEnd   string
	Limit       string
}

// QuotaPage 是稳定排序的单页结果与下一页游标；末页游标为空。
type QuotaPage struct {
	Items      []QuotaItem
	NextCursor *string
}

// AuthorityRevisionReader 在分页前后各读一次当前授权修订，不做缓存快照。
type AuthorityRevisionReader interface {
	Revision(context.Context, Caller, Scope) (string, error)
}

// QuotaAccountReader 只读当前可见账户配置与汇总，不接受滞后副本。
type QuotaAccountReader interface {
	Summary(context.Context, Scope, QuotaListFilters) (string, error)
	Page(context.Context, Scope, QuotaListFilters, int) ([]QuotaItem, bool, error)
}

// QuotaListCursor 是验签前不解析载荷的游标绑定；偏移只由绑定摘要保护。
type QuotaListCursor struct {
	Binding   string
	Offset    int
	WaterMark string
}

// ParseQuotaFilters 把查询参数收敛为筛选与页大小，不接受未知参数或非法取值。
func ParseQuotaFilters(values map[string][]string) (QuotaListFilters, error) {
	out := QuotaListFilters{Limit: QuotaDefaultLimit}
	for name, list := range values {
		switch name {
		case "project_ref", "subject_ref":
			if len(list) != 1 || !quotaRefValid(list[0], false) {
				return out, ErrQuotaCursorInvalid
			}
			if name == "project_ref" {
				out.ProjectRef = list[0]
			} else {
				out.SubjectRef = list[0]
			}
		case "limit":
			if len(list) != 1 {
				return out, ErrQuotaCursorInvalid
			}
			limit, err := strconv.Atoi(list[0])
			if err != nil || limit < 1 || limit > QuotaMaxLimit {
				return out, ErrQuotaCursorInvalid
			}
			out.Limit = limit
		case "cursor":
			if len(list) != 1 || len(list[0]) == 0 || len(list[0]) > quotaCursorLimit {
				return out, ErrQuotaCursorInvalid
			}
		default:
			return out, ErrQuotaCursorInvalid
		}
	}
	return out, nil
}

// ListQuotaAccounts 在前后两次验权修订一致且可见汇总未变时才返回当前页。
func ListQuotaAccounts(ctx context.Context, authority AuthorityRevisionReader,
	reader QuotaAccountReader, caller Caller, filters QuotaListFilters,
	cursor string) (QuotaPage, error) {
	if authority == nil || reader == nil || caller.Tenant == "" || caller.Environment == "" {
		return QuotaPage{}, ErrQuotaAuthorityDown
	}
	scope := Scope{Tenant: caller.Tenant, Environment: caller.Environment}
	revision, err := currentRevision(ctx, authority, caller, scope)
	if err != nil {
		return QuotaPage{}, err
	}
	page, waterMark, err := quotaPageCursor(caller, filters, revision, cursor)
	if err != nil {
		return QuotaPage{}, err
	}
	before, err := reader.Summary(ctx, scope, filters)
	if err != nil {
		return QuotaPage{}, Coded(err)
	}
	items, more, err := reader.Page(ctx, scope, filters, page.Offset)
	if err != nil {
		return QuotaPage{}, Coded(err)
	}
	after, err := reader.Summary(ctx, scope, filters)
	if err != nil {
		return QuotaPage{}, Coded(err)
	}
	last, err := currentRevision(ctx, authority, caller, scope)
	if err != nil {
		return QuotaPage{}, err
	}
	if last != revision || before != after {
		return QuotaPage{}, ErrQuotaRevisionChanged
	}
	return quotaPageResult(caller, filters, revision, waterMark, items, page.Offset, more), nil
}

// currentRevision 把不确定结论与权威错误收敛为 503002，保留可诊断原因链。
func currentRevision(ctx context.Context, authority AuthorityRevisionReader,
	caller Caller, scope Scope) (string, error) {
	revision, err := authority.Revision(ctx, caller, scope)
	if err != nil {
		return "", specconst.Fail(specconst.CodePolicy, "授权权威不可用", err)
	}
	if revision == "" {
		return "", ErrQuotaAuthorityDown
	}
	return revision, nil
}

// quotaPageCursor 先验绑定摘要再取偏移，不信任游标载荷中的身份或权限声明。
func quotaPageCursor(caller Caller, filters QuotaListFilters, revision,
	cursor string) (QuotaListCursor, string, error) {
	binding := quotaCursorBinding(caller, filters, revision)
	if cursor == "" {
		return QuotaListCursor{Binding: binding}, time.Now().UTC().Format(time.RFC3339Nano), nil
	}
	text, waterMark, offset, ok := decodeCursor(cursor)
	if !ok || text != binding {
		return QuotaListCursor{}, "", ErrQuotaCursorInvalid
	}
	return QuotaListCursor{Binding: binding, Offset: offset, WaterMark: waterMark}, waterMark, nil
}

func quotaCursorBinding(caller Caller, filters QuotaListFilters, revision string) string {
	return CanonicalDigest(caller.Action, caller.Subject, []byte(strings.Join([]string{
		caller.Service, caller.Tenant, caller.Environment, caller.Mode, revision,
		filters.ProjectRef, filters.SubjectRef, strconv.Itoa(filters.Limit)}, "|")))
}

func decodeCursor(cursor string) (string, string, int, bool) {
	parts := strings.Split(cursor, "|")
	if len(parts) != 3 {
		return "", "", 0, false
	}
	offset, err := strconv.Atoi(parts[2])
	if err != nil || offset < 0 || !ValidQuotaDigest(parts[0]) || parts[1] == "" {
		return "", "", 0, false
	}
	return parts[0], parts[1], offset, true
}

func quotaPageResult(caller Caller, filters QuotaListFilters, revision, waterMark string,
	items []QuotaItem, offset int, more bool) QuotaPage {
	out := QuotaPage{Items: items}
	if out.Items == nil {
		out.Items = []QuotaItem{}
	}
	if !more {
		return out
	}
	next := quotaCursorBinding(caller, filters, revision) + "|" + waterMark + "|" +
		strconv.Itoa(offset+len(items))
	out.NextCursor = &next
	return out
}
