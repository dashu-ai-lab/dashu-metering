package application

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

type listRevisionFake struct {
	revisions []string
	err       error
	calls     int
}

func (f *listRevisionFake) Revision(context.Context, Caller, Scope) (string, error) {
	f.calls++
	if f.err != nil {
		return "", f.err
	}
	index := f.calls - 1
	if index >= len(f.revisions) {
		index = len(f.revisions) - 1
	}
	if index < 0 {
		return "", nil
	}
	return f.revisions[index], nil
}

type listAccountFake struct {
	summaries    []string
	items        []QuotaItem
	more         bool
	err          error
	summaryCalls int
	pageCalls    int
	offset       int
}

func (f *listAccountFake) Summary(context.Context, Scope, QuotaListFilters) (string, error) {
	f.summaryCalls++
	if f.err != nil {
		return "", f.err
	}
	index := f.summaryCalls - 1
	if index >= len(f.summaries) {
		index = len(f.summaries) - 1
	}
	if index < 0 {
		return "", nil
	}
	return f.summaries[index], nil
}

func (f *listAccountFake) Page(_ context.Context, _ Scope, _ QuotaListFilters,
	offset int) ([]QuotaItem, bool, error) {
	f.pageCalls++
	f.offset = offset
	return f.items, f.more, nil
}

func listCaller() Caller {
	return Caller{Service: "adapter-1", Action: "meter:quota-list", Subject: "employee-1",
		Tenant: "tenant-1", Environment: "prod", Mode: specconst.ModeCurrentFact}
}

func listCode(err error) int {
	code, _ := Describe(err)
	return code
}

// 查询参数只接受登记的过滤条件、页大小与游标，越界值一律 400003。
func TestParseQuotaFilters(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values map[string][]string
		want   int
		limit  int
	}{
		{"default", nil, specconst.CodeSuccess, QuotaDefaultLimit},
		{"all parameters", map[string][]string{"project_ref": {"p-1"},
			"subject_ref": {"e-1"}, "limit": {"1"}, "cursor": {"c-1"}},
			specconst.CodeSuccess, 1},
		{"upper limit", map[string][]string{"limit": {"100"}},
			specconst.CodeSuccess, QuotaMaxLimit},
		{"unknown parameter", map[string][]string{"extra": {"1"}}, specconst.CodeBadValue, 0},
		{"zero limit", map[string][]string{"limit": {"0"}}, specconst.CodeBadValue, 0},
		{"over limit", map[string][]string{"limit": {"101"}}, specconst.CodeBadValue, 0},
		{"non numeric limit", map[string][]string{"limit": {"x"}}, specconst.CodeBadValue, 0},
		{"duplicate limit", map[string][]string{"limit": {"1", "2"}}, specconst.CodeBadValue, 0},
		{"empty cursor", map[string][]string{"cursor": {""}}, specconst.CodeBadValue, 0},
		{"long cursor", map[string][]string{"cursor": {strings.Repeat("x", 2049)}},
			specconst.CodeBadValue, 0},
		{"bad project ref", map[string][]string{"project_ref": {"bad/id"}},
			specconst.CodeBadValue, 0},
		{"duplicate subject", map[string][]string{"subject_ref": {"a", "b"}},
			specconst.CodeBadValue, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filters, err := ParseQuotaFilters(tc.values)
			if listCode(err) != tc.want {
				t.Fatalf("err=%v want=%d", err, tc.want)
			}
			if tc.want != specconst.CodeSuccess {
				return
			}
			if filters.Limit != tc.limit {
				t.Fatalf("limit=%d want=%d", filters.Limit, tc.limit)
			}
		})
	}
}

// 权限修订或可见汇总变化要求从首页重查；授权不可用不得降级为空列表或业务拒绝。
func TestListQuotaAccountsRevisionGates(t *testing.T) {
	for _, tc := range []struct {
		name      string
		authority *listRevisionFake
		reader    *listAccountFake
		want      int
		pageCalls int
	}{
		{"stable", &listRevisionFake{revisions: []string{"rev-1"}},
			&listAccountFake{summaries: []string{"1:100"}}, specconst.CodeSuccess, 1},
		{"revision downgrade", &listRevisionFake{revisions: []string{"rev-1", "rev-2"}},
			&listAccountFake{summaries: []string{"1:100"}}, specconst.CodeConflict, 1},
		{"visible summary changed", &listRevisionFake{revisions: []string{"rev-1"}},
			&listAccountFake{summaries: []string{"2:300", "1:100"}}, specconst.CodeConflict, 1},
		{"authority error", &listRevisionFake{err: errors.New("down")},
			&listAccountFake{}, specconst.CodePolicy, 0},
		{"uncertain revision", &listRevisionFake{revisions: []string{""}},
			&listAccountFake{}, specconst.CodePolicy, 0},
		{"summary read failed", &listRevisionFake{revisions: []string{"rev-1"}},
			&listAccountFake{err: errors.New("down")}, specconst.CodeDatabase, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			page, err := ListQuotaAccounts(context.Background(), tc.authority, tc.reader,
				listCaller(), QuotaListFilters{Limit: QuotaDefaultLimit}, "")
			if listCode(err) != tc.want || tc.reader.pageCalls != tc.pageCalls {
				t.Fatalf("err=%v code=%d pageCalls=%d want=%d/%d", err, listCode(err),
					tc.reader.pageCalls, tc.want, tc.pageCalls)
			}
			if tc.want != specconst.CodeSuccess {
				if len(page.Items) != 0 || page.NextCursor != nil {
					t.Fatalf("failure must not return items or cursor: %+v", page)
				}
				return
			}
			if tc.authority.calls != 2 || tc.reader.summaryCalls != 2 {
				t.Fatalf("authority=%d summary=%d want=2/2", tc.authority.calls,
					tc.reader.summaryCalls)
			}
		})
	}
}

// 游标只属于首次读取的身份、筛选、修订与水位；越域游标按 400003 拒绝。
func TestListQuotaAccountsCursorBinding(t *testing.T) {
	authority := &listRevisionFake{revisions: []string{"rev-1"}}
	reader := &listAccountFake{summaries: []string{"2:300"}, more: true,
		items: []QuotaItem{{ID: "account-1", Unit: "amount", Limit: "100"}}}
	filters := QuotaListFilters{Limit: 1, ProjectRef: "p-1"}
	first, err := ListQuotaAccounts(context.Background(), authority, reader,
		listCaller(), filters, "")
	if err != nil || first.NextCursor == nil {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	cursor := *first.NextCursor
	other := listCaller()
	other.Subject = "employee-2"
	changedFilters := filters
	changedFilters.Limit = 2
	for _, tc := range []struct {
		name     string
		caller   Caller
		filters  QuotaListFilters
		cursor   string
		revision string
		want     int
	}{
		{"same binding", listCaller(), filters, cursor, "rev-1", specconst.CodeSuccess},
		{"other subject", other, filters, cursor, "rev-1", specconst.CodeBadValue},
		{"other filters", listCaller(), changedFilters, cursor, "rev-1", specconst.CodeBadValue},
		{"other revision", listCaller(), filters, cursor, "rev-2", specconst.CodeBadValue},
		{"forged cursor", listCaller(), filters, "a|b|0", "rev-1", specconst.CodeBadValue},
		{"truncated cursor", listCaller(), filters, cursor + "|extra", "rev-1",
			specconst.CodeBadValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority.calls, reader.summaryCalls = 0, 0
			authority.revisions = []string{tc.revision}
			_, err := ListQuotaAccounts(context.Background(), authority, reader,
				tc.caller, tc.filters, tc.cursor)
			if listCode(err) != tc.want {
				t.Fatalf("err=%v want=%d", err, tc.want)
			}
		})
	}
	if reader.offset != 1 {
		t.Fatalf("second page offset=%d want=1", reader.offset)
	}
}

// 权限降级后原游标不再可用，只有不带游标的首页请求能按新修订重查。
func TestListQuotaAccountsRestartFromFirstPage(t *testing.T) {
	authority := &listRevisionFake{revisions: []string{"rev-1"}}
	reader := &listAccountFake{summaries: []string{"2:300"}, more: true,
		items: []QuotaItem{{ID: "account-1", Unit: "amount", Limit: "100"}}}
	filters := QuotaListFilters{Limit: 1}
	first, err := ListQuotaAccounts(context.Background(), authority, reader,
		listCaller(), filters, "")
	if err != nil || first.NextCursor == nil {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	authority.calls, reader.summaryCalls, reader.pageCalls = 0, 0, 0
	authority.revisions = []string{"rev-2", "rev-2"}
	if _, err = ListQuotaAccounts(context.Background(), authority, reader,
		listCaller(), filters, *first.NextCursor); listCode(err) != specconst.CodeBadValue {
		t.Fatalf("downgraded cursor err=%v want=%d", err, specconst.CodeBadValue)
	}
	authority.calls, reader.summaryCalls, reader.pageCalls = 0, 0, 0
	restart, err := ListQuotaAccounts(context.Background(), authority, reader,
		listCaller(), filters, "")
	if err != nil || restart.NextCursor == nil || reader.offset != 0 || reader.pageCalls != 1 {
		t.Fatalf("restart=%+v offset=%d err=%v", restart, reader.offset, err)
	}
	if *restart.NextCursor == *first.NextCursor {
		t.Fatal("restart cursor must bind the new authority revision")
	}
}

// 首页水位在翻页时保持不变；末页游标为 null，不返回滞后副本。
func TestListQuotaAccountsWaterMarkAndLastPage(t *testing.T) {
	authority := &listRevisionFake{revisions: []string{"rev-1"}}
	reader := &listAccountFake{summaries: []string{"1:100"}, more: true,
		items: []QuotaItem{{ID: "account-1", Unit: "amount", Limit: "100"}}}
	filters := QuotaListFilters{Limit: 1}
	first, err := ListQuotaAccounts(context.Background(), authority, reader,
		listCaller(), filters, "")
	if err != nil || first.NextCursor == nil {
		t.Fatalf("first=%+v err=%v", first, err)
	}
	reader.more = false
	second, err := ListQuotaAccounts(context.Background(), authority, reader,
		listCaller(), filters, *first.NextCursor)
	if err != nil || second.NextCursor != nil || len(second.Items) != 1 {
		t.Fatalf("second=%+v err=%v", second, err)
	}
	if strings.Split(*first.NextCursor, "|")[1] == "" {
		t.Fatal("first-read water mark must be bound into the cursor")
	}
}
