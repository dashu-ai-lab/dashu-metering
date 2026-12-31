package transport

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

const usageTestWindow = "from=2026-12-01T00:00:00Z&to=2026-12-02T00:00:00Z"

var usageTestOps = map[string]bool{
	usageSummaryOp: true, usageListOp: true, usageDetailOp: true, usageEmployeeOp: true,
}

type usageFakeService struct {
	result UsageResult
	calls  int
	query  url.Values
	id     string
}

func (s *usageFakeService) call(_ context.Context, _ application.Caller, id string,
	query url.Values) UsageResult {
	s.calls++
	s.query, s.id = query, id
	return s.result
}

func usageCallerFixture() application.Caller {
	return application.Caller{Service: "adapter-1", Subject: "employee-1",
		Tenant: "tenant-1", Environment: "prod"}
}

func usageTestRouter(t *testing.T, h *UsageHandlers, audience string) *Router {
	t.Helper()
	handlers := make(map[string]http.HandlerFunc, len(Operations))
	for _, op := range Operations {
		if usageTestOps[op.ID] {
			handlers[op.ID] = h.Handler(op.ID)
		} else {
			handlers[op.ID] = func(http.ResponseWriter, *http.Request) {}
		}
	}
	guard := func(op Operation, next http.HandlerFunc) http.HandlerFunc {
		caller := usageCallerFixture()
		caller.Audience = op.Audience
		if audience != "" {
			caller.Audience = audience
		}
		caller.Action, caller.Mode = op.Action, op.Mode
		return testAuthorizer(fakeIdentity{caller: caller}, fakeAuthority{ok: true}).Guard(op, next)
	}
	router, err := NewRouter(handlers, guard)
	if err != nil {
		t.Fatal(err)
	}
	return router
}

func usageTarget(op string) string {
	switch op {
	case usageSummaryOp:
		return specconst.PrefixInternalV1 + "/usage/summary"
	case usageListOp:
		return specconst.PrefixInternalV1 + "/usage/invocations"
	case usageEmployeeOp:
		return specconst.PrefixInternalV1 + "/usage/employees"
	default:
		return specconst.PrefixInternalV1 + "/usage/invocations/inv-1"
	}
}

func usageDo(router *Router, op, query, body string,
	mutate func(*http.Request)) *httptest.ResponseRecorder {
	target := usageTarget(op)
	if query != "" {
		target += "?" + query
	}
	r := httptest.NewRequest(http.MethodGet, target, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer signed")
	r.Header.Set(specconst.HeaderTaskDelegation, "delegated")
	r.TLS = &tls.ConnectionState{VerifiedChains: [][]*x509.Certificate{{{Raw: []byte("leaf")}}}}
	r.SetPathValue("invocation_id", "inv-1")
	if mutate != nil {
		mutate(r)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	return w
}

func usageEnvelope(t *testing.T, w *httptest.ResponseRecorder) (Envelope, map[string]any) {
	t.Helper()
	var envelope Envelope
	if err := json.Unmarshal(w.Body.Bytes(), &envelope); err != nil {
		t.Fatalf("decode envelope: %v body=%s", err, w.Body.String())
	}
	data, _ := envelope.Data.(map[string]any)
	return envelope, data
}

// 四项读取的必填委托、调用号、账期、分页边界与受众逐项按已登记码失败关闭。
func TestUsageContractRejections(t *testing.T) {
	for _, tc := range []struct {
		name, op, audience, query, body string
		mutate                          func(*http.Request)
		want                            int
	}{
		{"missing delegation", usageEmployeeOp, "", usageTestWindow, "", func(r *http.Request) {
			r.Header.Del(specconst.HeaderTaskDelegation)
		}, specconst.CodeMissingInput},
		{"duplicate delegation", usageEmployeeOp, "", usageTestWindow, "", func(r *http.Request) {
			r.Header.Add(specconst.HeaderTaskDelegation, "second")
		}, specconst.CodeBadValue},
		{"detail with limit", usageDetailOp, "", "limit=1", "", nil, specconst.CodeBadValue},
		{"detail with cursor", usageDetailOp, "", "cursor=abc", "", nil, specconst.CodeBadValue},
		{"summary with cursor", usageSummaryOp, "", usageTestWindow + "&unit=amount&cursor=abc",
			"", nil, specconst.CodeBadValue},
		{"summary missing unit", usageSummaryOp, "", usageTestWindow, "", nil,
			specconst.CodeBadValue},
		{"read with body", usageListOp, "", usageTestWindow, `{}`, nil, specconst.CodeBadFormat},
		{"unknown parameter", usageListOp, "", usageTestWindow + "&extra=1", "", nil,
			specconst.CodeBadValue},
		{"ledger text request", usageEmployeeOp, "",
			usageTestWindow + "&ledger_refs=ledger-1", "", nil, specconst.CodeBadValue},
		{"vendor text request", usageListOp, "",
			usageTestWindow + "&provider_payload=secret", "", nil, specconst.CodeBadValue},
		{"32 day window", usageListOp, "",
			"from=2026-12-01T00:00:00Z&to=2027-01-02T00:00:00Z", "", nil,
			specconst.CodeBadValue},
		{"missing window", usageListOp, "", "", "", nil, specconst.CodeBadValue},
		{"overlong employee query", usageEmployeeOp, "",
			usageTestWindow + "&employee_query=" + strings.Repeat("员", specconst.MaxEmployeeQuery+1),
			"", nil, specconst.CodeBadValue},
		{"limit over bound", usageListOp, "", usageTestWindow + "&limit=101", "", nil,
			specconst.CodeBadValue},
		{"overlong cursor", usageListOp, "",
			usageTestWindow + "&cursor=" + strings.Repeat("x", specconst.MaxCursor+1), "", nil,
			specconst.CodeBadValue},
		{"wrong audience", usageListOp, specconst.AudienceRuntime, usageTestWindow, "", nil,
			specconst.CodeForbidden},
		{"missing service", usageListOp, "", usageTestWindow, "", nil, specconst.CodeDependency},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router := usageTestRouter(t, &UsageHandlers{}, tc.audience)
			w := usageDo(router, tc.op, tc.query, tc.body, tc.mutate)
			envelope, _ := usageEnvelope(t, w)
			if envelope.Code != tc.want || w.Code != specconst.StatusOf(tc.want) ||
				envelope.Data != nil {
				t.Fatalf("code=%d status=%d data=%v want=%d", envelope.Code, w.Code,
					envelope.Data, tc.want)
			}
		})
	}
}

// 完整路径段与非法规形状在读取数据源之前拒绝；不受 ServeMux 路径清洗影响。
func TestUsageDetailInvalidInvocationID(t *testing.T) {
	caller := usageCallerFixture()
	caller.Audience, caller.Action = specconst.AudienceRead, "meter:usage-detail"
	caller.Mode = specconst.ModeCurrentFact
	h := &UsageHandlers{}
	for _, tc := range []struct {
		name, id string
	}{
		{"dot segment", "."},
		{"double dot segment", ".."},
		{"slash in id", "bad/id"},
		{"129 characters", strings.Repeat("a", specconst.MaxInvocationID+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet,
				specconst.PrefixInternalV1+"/usage/invocations/inv-1", nil)
			r.SetPathValue("invocation_id", tc.id)
			r = r.WithContext(context.WithValue(r.Context(), callerContextKey{}, caller))
			w := httptest.NewRecorder()
			Begin(w, r)
			h.Handler(usageDetailOp)(w, r)
			envelope, _ := usageEnvelope(t, w)
			if envelope.Code != specconst.CodeBadValue ||
				w.Code != specconst.StatusOf(specconst.CodeBadValue) {
				t.Fatalf("id=%q code=%d status=%d", tc.id, envelope.Code, w.Code)
			}
		})
	}
}

type usageSchemaCase struct {
	name   string
	op     string
	result UsageResult
	want   int
}

func runUsageSchemaCases(t *testing.T, cases []usageSchemaCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			service := &usageFakeService{result: tc.result}
			h := &UsageHandlers{Services: map[string]UsageService{tc.op: service.call}}
			router := usageTestRouter(t, h, "")
			query := usageTestWindow
			if tc.op == usageSummaryOp {
				query += "&unit=amount"
			}
			if tc.op == usageDetailOp {
				query = ""
			}
			w := usageDo(router, tc.op, query, "", nil)
			envelope, _ := usageEnvelope(t, w)
			if envelope.Code != tc.want || w.Code != specconst.StatusOf(tc.want) ||
				service.calls != 1 {
				t.Fatalf("code=%d status=%d calls=%d want=%d", envelope.Code, w.Code,
					service.calls, tc.want)
			}
		})
	}
}

// 合法查询按原参数调用窄端口；四项响应 Schema 逐操作绑定，畸形结果失败关闭。
func TestUsageServiceResponseSchemas(t *testing.T) {
	cursor := application.CanonicalDigest("meter:usage-list", "employee-1", nil) +
		"|2026-12-30T00:00:00Z|50"
	runUsageSchemaCases(t, []usageSchemaCase{
		{"summary", usageSummaryOp, UsageResult{Data: UsageSummary{Unit: "amount"},
			Status: specconst.StatusOK}, specconst.CodeSuccess},
		{"list", usageListOp, UsageResult{Data: UsageList{Items: []Usage{},
			NextCursor: &cursor}, Status: specconst.StatusOK}, specconst.CodeSuccess},
		{"detail", usageDetailOp, UsageResult{Data: UsageDetail{},
			Status: specconst.StatusOK}, specconst.CodeSuccess},
		{"detail with measurement", usageDetailOp, UsageResult{Data: UsageDetail{
			Measurement: &InvocationMeasurement{ResultStatus: "SUCCESS",
				TokenState: "CONFIRMED", CostState: "CONFIRMED",
				Costs: []UsageCost{{Currency: "CNY", ConfirmedAmount: &[]string{"0.26"}[0]}}}},
			Status: specconst.StatusOK}, specconst.CodeSuccess},
		{"enhanced partial cost", usageDetailOp, UsageResult{Data: UsageDetail{
			Measurement: &InvocationMeasurement{ResultStatus: "SUCCESS",
				TokenState: "CONFIRMED", CostState: "PARTIAL", Costs: []UsageCost{}}},
			Status: specconst.StatusOK}, specconst.CodeInternal},
		{"nil costs array", usageDetailOp, UsageResult{Data: UsageDetail{
			Measurement: &InvocationMeasurement{ResultStatus: "SUCCESS",
				TokenState: "UNKNOWN", CostState: "UNKNOWN"}},
			Status: specconst.StatusOK}, specconst.CodeInternal},
		{"not applicable with tokens", usageDetailOp, UsageResult{Data: UsageDetail{
			Measurement: &InvocationMeasurement{ResultStatus: "SUCCESS",
				TokenState: "NOT_APPLICABLE", CostState: "UNKNOWN", Costs: []UsageCost{},
				Tokens: &UsageTokens{TotalTokens: &[]string{"10"}[0]}}},
			Status: specconst.StatusOK}, specconst.CodeInternal},
		{"wrong schema", usageListOp, UsageResult{Data: UsageSummary{},
			Status: specconst.StatusOK}, specconst.CodeInternal},
		{"nil items", usageListOp, UsageResult{Data: UsageList{},
			Status: specconst.StatusOK}, specconst.CodeInternal},
		{"forged cursor", usageEmployeeOp, UsageResult{Data: EmployeeUsageList{
			Items: []EmployeeUsage{}, NextCursor: &[]string{"a|b|0"}[0]},
			Status: specconst.StatusOK}, specconst.CodeInternal},
		{"wrong status", usageSummaryOp, UsageResult{Data: UsageSummary{},
			Status: specconst.StatusCreated}, specconst.CodeInternal},
	})
}

// 员工聚合要求 ID 升序唯一且非空，costs 必须是数组；畸形分组一律失败关闭。
func TestUsageEmployeeSchemaConstraints(t *testing.T) {
	runUsageSchemaCases(t, []usageSchemaCase{
		{"employees", usageEmployeeOp, UsageResult{Data: EmployeeUsageList{
			Items: []EmployeeUsage{}}, Status: specconst.StatusOK}, specconst.CodeSuccess},
		{"sorted employees", usageEmployeeOp, UsageResult{Data: EmployeeUsageList{
			Items: []EmployeeUsage{
				{EmployeeID: "emp-a", Metrics: UsageMetrics{Costs: []UsageCost{}}},
				{EmployeeID: "emp-b", Metrics: UsageMetrics{Costs: []UsageCost{}}}}},
			Status: specconst.StatusOK}, specconst.CodeSuccess},
		{"unsorted employees", usageEmployeeOp, UsageResult{Data: EmployeeUsageList{
			Items: []EmployeeUsage{
				{EmployeeID: "emp-b", Metrics: UsageMetrics{Costs: []UsageCost{}}},
				{EmployeeID: "emp-a", Metrics: UsageMetrics{Costs: []UsageCost{}}}}},
			Status: specconst.StatusOK}, specconst.CodeInternal},
		{"duplicate employee", usageEmployeeOp, UsageResult{Data: EmployeeUsageList{
			Items: []EmployeeUsage{
				{EmployeeID: "emp-a", Metrics: UsageMetrics{Costs: []UsageCost{}}},
				{EmployeeID: "emp-a", Metrics: UsageMetrics{Costs: []UsageCost{}}}}},
			Status: specconst.StatusOK}, specconst.CodeInternal},
		{"empty employee id", usageEmployeeOp, UsageResult{Data: EmployeeUsageList{
			Items: []EmployeeUsage{{Metrics: UsageMetrics{Costs: []UsageCost{}}}}},
			Status: specconst.StatusOK}, specconst.CodeInternal},
		{"nil costs in metrics", usageEmployeeOp, UsageResult{Data: EmployeeUsageList{
			Items: []EmployeeUsage{{EmployeeID: "emp-a"}}},
			Status: specconst.StatusOK}, specconst.CodeInternal},
	})
}

// 四项用量操作与恢复读取按受众／动作分流，同 URI 不共用 Schema 或覆盖注册。
func TestUsageRoutesAndAudiences(t *testing.T) {
	for _, tc := range []struct {
		id, path, action string
	}{
		{usageSummaryOp, "/usage/summary", "meter:usage-summary"},
		{usageListOp, "/usage/invocations", "meter:usage-list"},
		{usageDetailOp, "/usage/invocations/{invocation_id}", "meter:usage-detail"},
		{usageEmployeeOp, "/usage/employees", "meter:employee-usage"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			op, ok := Lookup(tc.id)
			if !ok || op.Audience != specconst.AudienceRead || op.Action != tc.action ||
				op.Path != specconst.PrefixInternalV1+tc.path || op.Method != http.MethodGet {
				t.Fatalf("op=%+v ok=%v", op, ok)
			}
		})
	}
	reservation, ok := Lookup("readReservation")
	if !ok || reservation.Audience != specconst.AudienceBearer ||
		reservation.Path != specconst.PrefixInternalV1+"/usage/invocations/{invocation_id}/reservation" {
		t.Fatalf("reservation op=%+v ok=%v", reservation, ok)
	}
}
