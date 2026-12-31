package application

import (
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

func usageCaller() Caller {
	return Caller{Service: "adapter-1", Action: "meter:usage-list", Subject: "employee-1",
		Tenant: "tenant-1", Environment: "prod", Mode: specconst.ModeCurrentFact,
		Audience: specconst.AudienceRead}
}

func usageWindow(from, to string) map[string][]string {
	return map[string][]string{"from": {from}, "to": {to}}
}

func usageQueryCode(err error) int {
	code, _ := Describe(err)
	return code
}

// UTC 左闭右开账期：缺参、非 UTC、逆序、超 31 天都不归一化或压缩时间窗。
func TestUsageQueryWindow(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values map[string][]string
		want   int
	}{
		{"31 days", usageWindow("2026-12-01T00:00:00Z", "2027-01-01T00:00:00Z"),
			specconst.CodeSuccess},
		{"32 days", usageWindow("2026-12-01T00:00:00Z", "2027-01-02T00:00:00Z"),
			specconst.CodeBadValue},
		{"missing from", map[string][]string{"to": {"2026-12-02T00:00:00Z"}},
			specconst.CodeBadValue},
		{"missing to", map[string][]string{"from": {"2026-12-01T00:00:00Z"}},
			specconst.CodeBadValue},
		{"equal bounds", usageWindow("2026-12-01T00:00:00Z", "2026-12-01T00:00:00Z"),
			specconst.CodeBadValue},
		{"reversed bounds", usageWindow("2026-12-02T00:00:00Z", "2026-12-01T00:00:00Z"),
			specconst.CodeBadValue},
		{"non UTC offset", usageWindow("2026-12-01T08:00:00+08:00", "2026-12-02T00:00:00Z"),
			specconst.CodeBadValue},
		{"duplicate bounds", map[string][]string{"from": {"2026-12-01T00:00:00Z", "x"},
			"to": {"2026-12-02T00:00:00Z"}}, specconst.CodeBadValue},
		{"unknown parameter", map[string][]string{"from": {"2026-12-01T00:00:00Z"},
			"to": {"2026-12-02T00:00:00Z"}, "extra": {"1"}}, specconst.CodeBadValue},
		{"summary missing unit", usageWindow("2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z"),
			specconst.CodeBadValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			op := listUsageOp
			if tc.name == "summary missing unit" {
				op = getUsageSummaryOp
			}
			_, err := ParseUsageQuery(op, tc.values)
			if usageQueryCode(err) != tc.want {
				t.Fatalf("err=%v want=%d", err, tc.want)
			}
		})
	}
}

// 多字节 employee_query 按字符数校验；128/129/256 正常，257 不静默截断。
func TestUsageEmployeeQueryCharacterBoundary(t *testing.T) {
	char := "员"
	for _, tc := range []struct {
		name  string
		count int
		want  int
	}{
		{"128 characters", 128, specconst.CodeSuccess},
		{"129 characters", 129, specconst.CodeSuccess},
		{"256 characters", 256, specconst.CodeSuccess},
		{"257 characters", 257, specconst.CodeBadValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := usageWindow("2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
			values["employee_query"] = []string{strings.Repeat(char, tc.count)}
			query, err := ParseUsageQuery(listEmployeeUsageOp, values)
			if usageQueryCode(err) != tc.want {
				t.Fatalf("err=%v want=%d", err, tc.want)
			}
			if tc.want != specconst.CodeSuccess {
				return
			}
			if query.EmployeeQuery != strings.Repeat(char, tc.count) {
				t.Fatalf("employee query truncated at %d characters", tc.count)
			}
		})
	}
}

// 逐操作参数集合、分页边界与枚举值不允许跨接口混用。
func TestUsageQueryPerOperationBoundaries(t *testing.T) {
	base := usageWindow("2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z")
	for _, tc := range []struct {
		name  string
		op    string
		param string
		value string
		want  int
	}{
		{"summary unit", getUsageSummaryOp, "unit", "amount", specconst.CodeSuccess},
		{"summary rejects limit", getUsageSummaryOp, "limit", "50", specconst.CodeBadValue},
		{"summary rejects cursor", getUsageSummaryOp, "cursor", "abc", specconst.CodeBadValue},
		{"detail rejects from", getUsageOp, "from", "2026-12-01T00:00:00Z", specconst.CodeBadValue},
		{"list accepts cursor", listUsageOp, "cursor", strings.Repeat("x", specconst.MaxCursor),
			specconst.CodeSuccess},
		{"list rejects long cursor", listUsageOp, "cursor",
			strings.Repeat("x", specconst.MaxCursor+1), specconst.CodeBadValue},
		{"list limit lower bound", listUsageOp, "limit", "1", specconst.CodeSuccess},
		{"list limit upper bound", listUsageOp, "limit", "100", specconst.CodeSuccess},
		{"list limit over bound", listUsageOp, "limit", "101", specconst.CodeBadValue},
		{"list limit zero", listUsageOp, "limit", "0", specconst.CodeBadValue},
		{"list bad channel", listUsageOp, "channel", "UNKNOWN_CHANNEL", specconst.CodeBadValue},
		{"list good channel", listUsageOp, "channel", "HARNESS", specconst.CodeSuccess},
		{"list bad state", listUsageOp, "state", "RECONCILING", specconst.CodeBadValue},
		{"list good state", listUsageOp, "state", "SETTLED", specconst.CodeSuccess},
		{"employee rejects state", listEmployeeUsageOp, "state", "SETTLED",
			specconst.CodeBadValue},
		{"employee accepts org_ref", listEmployeeUsageOp, "org_ref", "org-1",
			specconst.CodeSuccess},
		{"employee bad provider_ref", listEmployeeUsageOp, "provider_ref", "bad/id",
			specconst.CodeBadValue},
		{"unknown operation", "unknownOp", "limit", "1", specconst.CodeBadValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string][]string{}
			for name, list := range base {
				values[name] = list
			}
			if tc.op == getUsageSummaryOp && tc.param != "unit" {
				values["unit"] = []string{"amount"}
			}
			if tc.op == getUsageOp {
				values = map[string][]string{}
			}
			if tc.param != "" {
				values[tc.param] = []string{tc.value}
			}
			_, err := ParseUsageQuery(tc.op, values)
			if usageQueryCode(err) != tc.want {
				t.Fatalf("err=%v want=%d", err, tc.want)
			}
		})
	}
}

// invocation_id 是不透明标识：拒绝完整路径段、非法形状与越界长度，不限定 UUID。
func TestValidInvocationID(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		want     bool
	}{
		{"opaque ref", "ref_001", true},
		{"uuid", "81818181-8181-8181-8181-818181818181", true},
		{"colon ref", "task:inv:1", true},
		{"128 characters", strings.Repeat("a", specconst.MaxInvocationID), true},
		{"129 characters", strings.Repeat("a", specconst.MaxInvocationID+1), false},
		{"dot segment", ".", false},
		{"double dot segment", "..", false},
		{"slash", "bad/id", false},
		{"empty", "", false},
		{"unicode", "调用-1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ValidInvocationID(tc.id); got != tc.want {
				t.Fatalf("id=%q valid=%v want=%v", tc.id, got, tc.want)
			}
		})
	}
}

// 游标绑定身份、修订与完整筛选；验签前不按载荷偏移取他人范围的数据。
func TestUsageCursorBinding(t *testing.T) {
	query, err := ParseUsageQuery(listUsageOp,
		usageWindow("2026-12-01T00:00:00Z", "2026-12-02T00:00:00Z"))
	if err != nil {
		t.Fatal(err)
	}
	binding := UsageCursorBinding(usageCaller(), query, "rev-1")
	cursor := UsageCursorNext(binding, "2026-12-30T00:00:00Z", 50)
	offset, waterMark, err := VerifyUsageCursor(binding, cursor)
	if err != nil || offset != 50 || waterMark != "2026-12-30T00:00:00Z" {
		t.Fatalf("offset=%d watermark=%s err=%v", offset, waterMark, err)
	}
	other := usageCaller()
	other.Subject = "employee-2"
	changed := query
	changed.ProjectRef = "project-2"
	for _, tc := range []struct {
		name   string
		caller Caller
		query  UsageQuery
		rev    string
		cursor string
		want   int
	}{
		{"same binding", usageCaller(), query, "rev-1", cursor, specconst.CodeSuccess},
		{"other subject", other, query, "rev-1", cursor, specconst.CodeBadValue},
		{"other revision", usageCaller(), query, "rev-2", cursor, specconst.CodeBadValue},
		{"other filters", usageCaller(), changed, "rev-1", cursor, specconst.CodeBadValue},
		{"forged digest", usageCaller(), query, "rev-1", "a|b|0", specconst.CodeBadValue},
		{"huge offset without signature", other, query, "rev-1",
			"a|b|999999999999999999999999", specconst.CodeBadValue},
		{"bad offset after signature", usageCaller(), query, "rev-1",
			UsageCursorNext(binding, "water", -1), specconst.CodeBadValue},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := UsageCursorBinding(tc.caller, tc.query, tc.rev)
			_, _, err := VerifyUsageCursor(got, tc.cursor)
			if usageQueryCode(err) != tc.want {
				t.Fatalf("err=%v want=%d", err, tc.want)
			}
		})
	}
}
