package application

import (
	"context"
	"sort"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

var (
	// ErrUsageDirectoryDown 表示已授权员工目录未装配，不构造无 ID 的虚构分组。
	ErrUsageDirectoryDown = specconst.Fail(specconst.CodeDependency, "员工目录数据源不可用", nil)
	// ErrUsageTrustedFilterDown 表示实际模型／组织／渠道筛选无可信数据源，失败关闭。
	ErrUsageTrustedFilterDown = specconst.Fail(specconst.CodeDependency,
		"实际模型数据源未获授权接入", nil)
)

// EmployeeDirectory 是已授权目录；只给显示名与员工标识，不返回账本或供应商正文。
type EmployeeDirectory interface {
	DisplayName(context.Context, Caller, Scope, string) (*string, error)
	Search(context.Context, Caller, Scope, string) ([]string, error)
}

// EmployeeUsageGroup 按员工 ID 唯一分组，指标只来自本域已验真事实。
type EmployeeUsageGroup struct {
	EmployeeID  string
	DisplayName *string
	Metrics     UsageMetricsFacts
}

// EmployeeUsageFacts 是目录授权交集下的单页分组与权威读取水位。
type EmployeeUsageFacts struct {
	Groups   []EmployeeUsageGroup
	More     bool
	Revision string
	AsOfUTC  string
}

// CollectEmployeeUsage 先做已授权交集，再按 employee_id 升序唯一分组；缺 ID 不成组。
func CollectEmployeeUsage(ctx context.Context, authority AuthorityRevisionReader,
	visibility UsageVisibility, reader UsageFactReader, directory EmployeeDirectory,
	caller Caller, query UsageQuery, offset int) (EmployeeUsageFacts, error) {
	if directory == nil {
		return EmployeeUsageFacts{}, ErrUsageDirectoryDown
	}
	if usageModelFilters(query) || offset < 0 {
		return EmployeeUsageFacts{}, ErrUsageTrustedFilterDown
	}
	scope := Scope{Tenant: caller.Tenant, Environment: caller.Environment}
	allowed, err := usageEmployeeSearch(ctx, directory, caller, scope, query.EmployeeQuery)
	if err != nil {
		return EmployeeUsageFacts{}, err
	}
	page := query
	page.Limit = specconst.MaxEmployeeLimit
	facts, err := CollectUsage(ctx, authority, visibility, reader, caller, page, "", 0)
	if err != nil {
		return EmployeeUsageFacts{}, err
	}
	if facts.More {
		return EmployeeUsageFacts{}, ErrUsageTrustedFilterDown
	}
	groups, err := usageEmployeeGroups(ctx, directory, caller, scope,
		usageEmployeeItems(facts.Items, allowed))
	if err != nil {
		return EmployeeUsageFacts{}, err
	}
	if offset > len(groups) {
		return EmployeeUsageFacts{}, ErrUsageCursorRejected
	}
	end := min(offset+query.Limit, len(groups))
	return EmployeeUsageFacts{Groups: groups[offset:end], More: end < len(groups),
		Revision: facts.Revision, AsOfUTC: facts.AsOfUTC}, nil
}

// usageModelFilters 列出必须由实际模型／目录权威数据源支撑的合法筛选。
func usageModelFilters(query UsageQuery) bool {
	return query.ModelRef != "" || query.OrgRef != "" || query.Channel != "" ||
		query.ProviderRef != ""
}

// usageEmployeeSearch 把员工查询收敛为已授权目录给出的 ID 集合，不把筛选当空条件。
func usageEmployeeSearch(ctx context.Context, directory EmployeeDirectory, caller Caller,
	scope Scope, text string) (map[string]bool, error) {
	if text == "" {
		return nil, nil
	}
	ids, err := directory.Search(ctx, caller, scope, text)
	if err != nil {
		return nil, specconst.Fail(specconst.CodeDependency, "员工目录数据源不可用", err)
	}
	allowed := make(map[string]bool, len(ids))
	for _, id := range ids {
		allowed[id] = true
	}
	return allowed, nil
}

// usageEmployeeItems 过滤到目录给出的员工集合；空集合不退回更宽范围。
func usageEmployeeItems(items []UsageFact, allowed map[string]bool) []UsageFact {
	if allowed == nil {
		return items
	}
	out := make([]UsageFact, 0, len(items))
	for _, fact := range items {
		if allowed[fact.EmployeeRef] {
			out = append(out, fact)
		}
	}
	return out
}

// usageEmployeeGroups 每组只计唯一调用；显示名由已授权目录按同一作用域给出。
func usageEmployeeGroups(ctx context.Context, directory EmployeeDirectory, caller Caller,
	scope Scope, items []UsageFact) ([]EmployeeUsageGroup, error) {
	byID := make(map[string][]UsageFact)
	for _, fact := range items {
		if fact.EmployeeRef == "" {
			continue
		}
		byID[fact.EmployeeRef] = append(byID[fact.EmployeeRef], fact)
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]EmployeeUsageGroup, 0, len(ids))
	for _, id := range ids {
		metrics, err := usageMetrics(byID[id])
		if err != nil {
			return nil, err
		}
		display, err := directory.DisplayName(ctx, caller, scope, id)
		if err != nil {
			return nil, specconst.Fail(specconst.CodeDependency, "员工目录数据源不可用", err)
		}
		out = append(out, EmployeeUsageGroup{EmployeeID: id,
			DisplayName: display, Metrics: metrics})
	}
	return out, nil
}
