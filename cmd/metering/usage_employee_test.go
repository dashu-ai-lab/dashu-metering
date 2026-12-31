package main

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

type cmdEmployeeDirectory struct {
	names map[string]string
	ids   []string
}

func (d *cmdEmployeeDirectory) DisplayName(_ context.Context, _ application.Caller,
	_ application.Scope, id string) (*string, error) {
	name, ok := d.names[id]
	if !ok {
		return nil, nil
	}
	return &name, nil
}

func (d *cmdEmployeeDirectory) Search(_ context.Context, _ application.Caller,
	_ application.Scope, _ string) ([]string, error) {
	return d.ids, nil
}

func cmdEmployeeFacts() []application.UsageFact {
	first := cmdUsageFact("inv-1", domain.StateReserved)
	first.EmployeeRef = "emp-b"
	second := cmdUsageFact("inv-2", domain.StateReserved)
	second.EmployeeRef = "emp-a"
	noID := cmdUsageFact("inv-3", domain.StateReserved)
	noID.EmployeeRef = ""
	return []application.UsageFact{first, second, noID}
}

func cmdEmployeeService(items []application.UsageFact,
	directory application.EmployeeDirectory) (transport.UsageService, *cmdUsageReader,
	*usageRevisionFake) {
	reader := &cmdUsageReader{items: items}
	authority, visibility := cmdUsagePorts(reader)
	return employeeUsageService("listEmployeeUsage", authority, visibility, reader,
		directory), reader, authority
}

// 员工报表按 ID 升序唯一分组，缺 ID 不分组；指标与显示名按本域已验真事实绑定。
func TestEmployeeUsageServiceProjection(t *testing.T) {
	directory := &cmdEmployeeDirectory{names: map[string]string{
		"emp-a": "员工甲", "emp-b": "员工乙"}}
	service, reader, _ := cmdEmployeeService(cmdEmployeeFacts(), directory)
	result := usageCmdCall(service, usageCmdQuery())
	if result.Code != specconst.CodeSuccess || result.Status != specconst.StatusOK {
		t.Fatalf("result=%+v", result)
	}
	page, ok := result.Data.(transport.EmployeeUsageList)
	if !ok || len(page.Items) != 2 || page.NextCursor != nil ||
		page.AsOf != "2026-12-30T00:00:00Z" {
		t.Fatalf("page=%+v", result.Data)
	}
	if page.Items[0].EmployeeID != "emp-a" || page.Items[1].EmployeeID != "emp-b" ||
		page.Items[0].DisplayName == nil || *page.Items[0].DisplayName != "员工甲" ||
		page.Items[0].Metrics.Costs == nil || page.Items[0].Metrics.Tokens != nil ||
		page.Items[0].Metrics.InvocationCount != 1 {
		t.Fatalf("items=%+v", page.Items)
	}
	if reader.reads != 1 {
		t.Fatalf("reads=%d", reader.reads)
	}
	encoded, err := json.Marshal(page)
	if err != nil || !strings.Contains(string(encoded), `"costs":[]`) ||
		strings.Contains(string(encoded), `"cost_state":"PARTIAL"`) {
		t.Fatalf("encoded=%s err=%v", encoded, err)
	}
}

// 无可信目录或合法筛选无权威数据源时 503003，不返回空页或扩大范围。
func TestEmployeeUsageServiceFailClosed(t *testing.T) {
	for _, tc := range []struct {
		name      string
		directory application.EmployeeDirectory
		mutate    func(*url.Values)
	}{
		{"no directory", nil, func(*url.Values) {}},
		{"model ref", &cmdEmployeeDirectory{}, func(v *url.Values) {
			v.Set("model_ref", "model-1")
		}},
		{"org ref", &cmdEmployeeDirectory{}, func(v *url.Values) {
			v.Set("org_ref", "org-1")
		}},
		{"channel", &cmdEmployeeDirectory{}, func(v *url.Values) {
			v.Set("channel", "GATEWAY")
		}},
		{"provider ref", &cmdEmployeeDirectory{}, func(v *url.Values) {
			v.Set("provider_ref", "provider-1")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := usageCmdQuery()
			tc.mutate(&query)
			service, reader, _ := cmdEmployeeService(cmdEmployeeFacts(), tc.directory)
			result := usageCmdCall(service, query)
			if result.Code != specconst.CodeDependency || result.Data != nil ||
				reader.reads != 0 {
				t.Fatalf("result=%+v reads=%d", result, reader.reads)
			}
		})
	}
}

// 员工游标只在独立签名域内续页，其他端点的令牌不得用于员工报表。
func TestEmployeeUsageServiceCursorDomain(t *testing.T) {
	service, _, _ := cmdEmployeeService(cmdEmployeeFacts(), &cmdEmployeeDirectory{})
	query := usageCmdQuery()
	query.Set("limit", "1")
	first := usageCmdCall(service, query)
	page, ok := first.Data.(transport.EmployeeUsageList)
	if !ok || page.NextCursor == nil || len(page.Items) != 1 ||
		page.Items[0].EmployeeID != "emp-a" {
		t.Fatalf("first=%+v", first)
	}
	secondQuery := usageCmdQuery()
	secondQuery.Set("limit", "1")
	secondQuery.Set("cursor", *page.NextCursor)
	second := usageCmdCall(service, secondQuery)
	secondPage, ok := second.Data.(transport.EmployeeUsageList)
	if !ok || second.Code != specconst.CodeSuccess ||
		len(secondPage.Items) != 1 || secondPage.Items[0].EmployeeID != "emp-b" ||
		secondPage.NextCursor != nil {
		t.Fatalf("second=%+v", second)
	}
	parsed, err := application.ParseUsageQuery("listEmployeeUsage", query)
	if err != nil {
		t.Fatal(err)
	}
	listBinding := application.UsageCursorBinding(usageCmdCaller(), parsed, "rev-1")
	forged := application.UsageCursorNext(listBinding, "water", 1)
	crossQuery := usageCmdQuery()
	crossQuery.Set("limit", "1")
	crossQuery.Set("cursor", forged)
	if result := usageCmdCall(service, crossQuery); result.Code != specconst.CodeBadValue {
		t.Fatalf("cross-domain cursor accepted: %+v", result)
	}
}

// M-07 开关默认关闭；诊断入口不在 18 项业务操作中，且报表不输出 PARTIAL 或账务正文。
func TestEnhancedReportingSwitchAndDiagnosticsBoundary(t *testing.T) {
	cfg := Config{}
	for _, branch := range candidateBranches(cfg) {
		if branch.Name == "enhanced-reporting" && branch.Enabled {
			t.Fatal("enhanced reporting must default to false")
		}
	}
	if _, ok := transport.Lookup("diagnostic-links"); ok || len(transport.Operations) != 18 {
		t.Fatalf("diagnostics must not join the 18 baseline operations")
	}
	_, err := application.DecodeUsageMeasurement([]byte(
		`{"result_status":"SUCCESS","token_state":"UNKNOWN","cost_state":"PARTIAL",` +
			`"tokens":null,"costs":[]}`))
	if code, _ := application.Describe(err); code != specconst.CodeInternal {
		t.Fatalf("PARTIAL cost state must fail closed: %v", err)
	}
	service, _, _ := cmdEmployeeService(cmdEmployeeFacts(), &cmdEmployeeDirectory{})
	result := usageCmdCall(service, usageCmdQuery())
	encoded, err := json.Marshal(result.Data)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"ledger_refs", "vendor_text", "provider_payload",
		`"cost_state":"PARTIAL"`, "raw_receipt"} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("report leaked %s: %s", forbidden, encoded)
		}
	}
}
