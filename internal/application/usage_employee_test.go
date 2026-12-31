package application

import (
	"context"
	"errors"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

type employeeDirectoryFake struct {
	names                 map[string]string
	search                []string
	displayErr, searchErr error
	displayCalls          int
	searchCalls           int
}

func (f *employeeDirectoryFake) DisplayName(_ context.Context, _ Caller, _ Scope,
	id string) (*string, error) {
	f.displayCalls++
	if f.displayErr != nil {
		return nil, f.displayErr
	}
	name, ok := f.names[id]
	if !ok {
		return nil, nil
	}
	return &name, nil
}

func (f *employeeDirectoryFake) Search(_ context.Context, _ Caller, _ Scope,
	_ string) ([]string, error) {
	f.searchCalls++
	return f.search, f.searchErr
}

func employeeFact(id, employee, reserved string) UsageFact {
	fact := projFact(id, domain.StateReserved)
	fact.EmployeeRef, fact.Reserved = employee, reserved
	return fact
}

func employeeQuery() UsageQuery {
	query := projQuery()
	query.Operation = listEmployeeUsageOp
	return query
}

func employeePorts(items []UsageFact) (*projRevisionFake, *projVisibilityFake,
	*projReaderFake) {
	allow := make(map[string]bool, len(items))
	for _, fact := range items {
		allow[fact.InvocationID] = true
	}
	return &projRevisionFake{revisions: []string{"rev-1"}},
		&projVisibilityFake{allow: allow}, &projReaderFake{items: items}
}

// 员工 ID 升序唯一分组；缺 ID 不构造虚构分组，目录只给已授权显示名。
func TestCollectEmployeeUsageAscendingGroups(t *testing.T) {
	items := []UsageFact{
		employeeFact("inv-1", "emp-b", "10"),
		employeeFact("inv-2", "emp-a", "20"),
		employeeFact("inv-3", "emp-b", "30"),
		employeeFact("inv-4", "", "40"),
	}
	authority, visibility, reader := employeePorts(items)
	directory := &employeeDirectoryFake{names: map[string]string{
		"emp-a": "员工甲", "emp-b": "员工乙"}}
	out, err := CollectEmployeeUsage(context.Background(), authority, visibility, reader,
		directory, usageCaller(), employeeQuery(), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Groups) != 2 || out.Groups[0].EmployeeID != "emp-a" ||
		out.Groups[1].EmployeeID != "emp-b" || out.More || out.Revision != "rev-1" {
		t.Fatalf("groups=%+v", out.Groups)
	}
	if out.Groups[0].DisplayName == nil || *out.Groups[0].DisplayName != "员工甲" ||
		out.Groups[0].Metrics.InvocationCount != 1 ||
		out.Groups[1].Metrics.InvocationCount != 2 ||
		out.Groups[1].Metrics.ReservedTotal != "40.000000000000" {
		t.Fatalf("groups=%+v", out.Groups)
	}
	if directory.displayCalls != 2 || directory.searchCalls != 0 {
		t.Fatalf("display=%d search=%d", directory.displayCalls, directory.searchCalls)
	}
}

// 法律筛选没有可信数据源时 503003 且 0 次事实读取，不把筛选当空条件。
func TestEmployeeUsageLegalFiltersFailClosed(t *testing.T) {
	items := []UsageFact{employeeFact("inv-1", "emp-a", "10")}
	for _, tc := range []struct {
		name      string
		mutate    func(*UsageQuery)
		directory *employeeDirectoryFake
	}{
		{"no directory", func(*UsageQuery) {}, nil},
		{"model ref no directory", func(q *UsageQuery) { q.ModelRef = "model-1" }, nil},
		{"org ref no directory", func(q *UsageQuery) { q.OrgRef = "org-1" }, nil},
		{"channel no directory", func(q *UsageQuery) { q.Channel = "GATEWAY" }, nil},
		{"employee query no directory", func(q *UsageQuery) {
			q.EmployeeQuery = "张三"
		}, nil},
		{"provider ref no directory", func(q *UsageQuery) {
			q.ProviderRef = "provider-1"
		}, nil},
		{"model ref with directory", func(q *UsageQuery) { q.ModelRef = "model-1" },
			&employeeDirectoryFake{}},
		{"org ref with directory", func(q *UsageQuery) { q.OrgRef = "org-1" },
			&employeeDirectoryFake{}},
		{"channel with directory", func(q *UsageQuery) { q.Channel = "GATEWAY" },
			&employeeDirectoryFake{}},
		{"provider ref with directory", func(q *UsageQuery) {
			q.ProviderRef = "provider-1"
		}, &employeeDirectoryFake{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := employeeQuery()
			tc.mutate(&query)
			authority, visibility, reader := employeePorts(items)
			var directory EmployeeDirectory
			if tc.directory != nil {
				directory = tc.directory
			}
			out, err := CollectEmployeeUsage(context.Background(), authority, visibility,
				reader, directory, usageCaller(), query, 0)
			if projCode(err) != specconst.CodeDependency || len(out.Groups) != 0 ||
				reader.reads != 0 {
				t.Fatalf("err=%v groups=%d reads=%d", err, len(out.Groups), reader.reads)
			}
		})
	}
}

// 员工搜索按目录给出的 ID 集合收敛；目录故障不退回更宽范围。
func TestEmployeeUsageSearchNarrowsScope(t *testing.T) {
	items := []UsageFact{employeeFact("inv-1", "emp-a", "10"),
		employeeFact("inv-2", "emp-b", "20")}
	query := employeeQuery()
	query.EmployeeQuery = "员"
	for _, tc := range []struct {
		name       string
		directory  *employeeDirectoryFake
		want       int
		wantGroups []string
	}{
		{"directory narrows", &employeeDirectoryFake{search: []string{"emp-b"}},
			specconst.CodeSuccess, []string{"emp-b"}},
		{"empty search narrows to none", &employeeDirectoryFake{},
			specconst.CodeSuccess, nil},
		{"directory down", &employeeDirectoryFake{searchErr: errors.New("down")},
			specconst.CodeDependency, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority, visibility, reader := employeePorts(items)
			out, err := CollectEmployeeUsage(context.Background(), authority, visibility,
				reader, tc.directory, usageCaller(), query, 0)
			if projCode(err) != tc.want {
				t.Fatalf("err=%v want=%d", err, tc.want)
			}
			if tc.want != specconst.CodeSuccess {
				if len(out.Groups) != 0 || reader.reads != 0 {
					t.Fatalf("groups=%d reads=%d", len(out.Groups), reader.reads)
				}
				return
			}
			if len(out.Groups) != len(tc.wantGroups) {
				t.Fatalf("groups=%+v want=%v", out.Groups, tc.wantGroups)
			}
			for index, id := range tc.wantGroups {
				if out.Groups[index].EmployeeID != id {
					t.Fatalf("group=%+v want=%s", out.Groups[index], id)
				}
			}
			if tc.directory.searchCalls != 1 {
				t.Fatalf("search calls=%d", tc.directory.searchCalls)
			}
		})
	}
}

// 目录显示名故障不改判分组成功；事实超过单次窗口时不截断或扩大范围。
func TestEmployeeUsageDirectoryAndWindowFailClosed(t *testing.T) {
	items := []UsageFact{employeeFact("inv-1", "emp-a", "10")}
	authority, visibility, reader := employeePorts(items)
	reader.more = true
	_, err := CollectEmployeeUsage(context.Background(), authority, visibility, reader,
		&employeeDirectoryFake{}, usageCaller(), employeeQuery(), 0)
	if projCode(err) != specconst.CodeDependency {
		t.Fatalf("window err=%v", err)
	}
	authority, visibility, reader = employeePorts(items)
	_, err = CollectEmployeeUsage(context.Background(), authority, visibility, reader,
		&employeeDirectoryFake{displayErr: errors.New("down")}, usageCaller(),
		employeeQuery(), 0)
	if projCode(err) != specconst.CodeDependency {
		t.Fatalf("directory err=%v", err)
	}
}

// 员工游标使用独立签名域，不接受其他端点的令牌续页。
func TestEmployeeUsageCursorDomain(t *testing.T) {
	caller, query, revision := usageCaller(), employeeQuery(), "rev-1"
	employee := EmployeeUsageCursorBinding(caller, query, revision)
	list := UsageCursorBinding(caller, query, revision)
	if employee == list || !ValidQuotaDigest(employee) {
		t.Fatalf("employee=%s list=%s", employee, list)
	}
	cursor := UsageCursorNext(employee, "2026-12-30T00:00:00Z", 50)
	offset, waterMark, err := VerifyUsageCursor(employee, cursor)
	if err != nil || offset != 50 || waterMark == "" {
		t.Fatalf("offset=%d waterMark=%s err=%v", offset, waterMark, err)
	}
	if _, _, err := VerifyUsageCursor(list, cursor); projCode(err) != specconst.CodeBadValue {
		t.Fatalf("cross-domain cursor accepted: %v", err)
	}
	other := caller
	other.Subject = "employee-2"
	if EmployeeUsageCursorBinding(other, query, revision) == employee {
		t.Fatal("cursor binding must cover caller identity")
	}
}
