package metering

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type usageDetailFixture struct {
	target               UsageDetailTarget
	decisionErr, factErr error
	denyFact, rotate     bool
	checks, objects      int
}

func (a *usageDetailFixture) AuthorizeUsageDetail(_ context.Context, t UsageDetailTarget,
	action string) (string, error) {
	a.checks++
	if t != a.target || action != "usage.read" {
		return "", Forbidden
	}
	if a.rotate && a.checks > 1 {
		return "revision-after", a.decisionErr
	}
	return "revision-before", a.decisionErr
}

func (a *usageDetailFixture) AuthorizeUsageFact(_ context.Context, p Principal, action string,
	fact UsageFact) (bool, error) {
	a.objects++
	if p != a.target.Principal || action != "usage.read" || fact.InvocationID != a.target.InvocationID ||
		fact.Measurement != nil {
		return false, Internal
	}
	return !a.denyFact, a.factErr
}

func TestUsageDetailFailsBeforeDatabase(t *testing.T) {
	target := UsageDetailTarget{Principal: Principal{Scope: Scope{"test-tenant", "test"},
		Client: "control-plane", Subject: "employee", Project: "project"},
		InvocationID: "a0000000-0000-0000-0000-000000000001"}
	for _, tc := range []struct {
		name      string
		id        string
		authority UsageDetailAuthority
		want      error
	}{
		{"requires UUID", "logical-ref", nil, Invalid},
		{"missing policy", target.InvocationID, nil, PolicyDown},
		{"action denied", target.InvocationID,
			&usageDetailFixture{target: target, decisionErr: Forbidden}, Forbidden},
		{"authority unavailable", target.InvocationID, &usageDetailFixture{target: target,
			decisionErr: errors.New("authority offline")}, PolicyDown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := target
			q.InvocationID = tc.id
			f, err := (PostgresReservations{}).ReadUsageDetail(context.Background(), q, tc.authority)
			if !errors.Is(err, tc.want) || f != (UsageFact{}) {
				t.Fatalf("fact=%+v, error=%v, want=%v", f, err, tc.want)
			}
		})
	}
}

// 隔离数据库中生成真实预占与结算事实，按员工汇总并从调用列表取得下钻 UUID。
// 测试授权显式区分三个读动作，不写入生产授权、组织数据或账本。
func reportDrilldownTarget(t *testing.T, ctx context.Context, reader PostgresReservations,
	p Principal) UsageDetailTarget {
	t.Helper()
	q := UsageReadQuery{Principal: p, From: time.Now().Add(-time.Hour), To: time.Now().Add(time.Hour)}
	items, _, err := reader.ReadEmployeeUsage(ctx, q, reportAuthority(t, false, false))
	if err != nil {
		t.Fatal(err)
	}
	assertReportMetrics(t, items, 1)
	q.Employee = items[0].EmployeeID
	a := usageTestAuthority{
		query: func(got UsageReadQuery, action string) error {
			if action != "usage.list" || got.Employee != q.Employee || got.Subject != p.Subject {
				return Forbidden
			}
			return nil
		},
		fact: func(_ Principal, action string, f UsageFact) (bool, error) {
			return action == "usage.list" && f.Employee == q.Employee && f.Project == p.Project, nil
		},
	}
	facts, _, err := reader.ReadUsageFacts(ctx, q, a)
	if err != nil || len(facts) != 1 {
		t.Fatalf("facts: %d, error: %v", len(facts), err)
	}
	return UsageDetailTarget{Principal: p, InvocationID: facts[0].InvocationID}
}

func TestPostgresUsageDrilldown(t *testing.T) {
	ctx, writeDB, readDB := postgresMeteringFixture(t)
	c := pgTaskCommand(t, ctx, writeDB, "detail-tenant")
	c.Request.Bound.Units = 10
	settleReportCall(t, ctx, PostgresReservations{DB: writeDB}, c)
	reader := PostgresReservations{DB: readDB}
	target := reportDrilldownTarget(t, ctx, reader, c.Principal)
	for _, tc := range []struct {
		name    string
		alter   func(*usageDetailFixture)
		want    error
		queried bool
	}{
		{name: "settled invocation", queried: true},
		{"another tenant", func(a *usageDetailFixture) { a.target.Tenant = "other" }, NotFound, false},
		{"another environment", func(a *usageDetailFixture) {
			a.target.Environment = "other"
		}, NotFound, false},
		{"another project", func(a *usageDetailFixture) { a.target.Project = "other" }, NotFound, false},
		{"invisible object", func(a *usageDetailFixture) { a.denyFact = true }, NotFound, true},
		{"revision changed", func(a *usageDetailFixture) { a.rotate = true }, NotFound, true},
		{"object policy offline", func(a *usageDetailFixture) { a.factErr = PolicyDown }, PolicyDown, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &usageDetailFixture{target: target}
			if tc.alter != nil {
				tc.alter(a)
			}
			f, err := reader.ReadUsageDetail(ctx, a.target, a)
			if !errors.Is(err, tc.want) || (a.objects == 1) != tc.queried {
				t.Fatalf("error=%v want=%v, object checks=%d", err, tc.want, a.objects)
			}
			if tc.want != nil {
				if f != (UsageFact{}) {
					t.Fatal("denied request disclosed a fact")
				}
				return
			}
			assertUsageDrilldown(t, f, target.InvocationID, a.checks)
		})
	}
}

// 通过报表 HTTP 路由读回双账户调用：同一条消费只返回 5 个额度单位，不返回 10。
// 测试同时验证证据缺失投影、业务拒绝以及员工委托要求。
func TestPostgresUsageDetailHTTP(t *testing.T) {
	ctx, writeDB, readDB := postgresMeteringFixture(t)
	c := pgTaskCommand(t, ctx, writeDB, "detail-http-tenant")
	c.Request.Bound.Units = 10
	settleReportCall(t, ctx, PostgresReservations{DB: writeDB}, c)
	reader := PostgresReservations{DB: readDB}
	target := reportDrilldownTarget(t, ctx, reader, c.Principal)
	for _, tc := range []struct {
		name, delegation, suffix string
		deny                     bool
		status                   int
	}{
		{"two account settlement", "delegated", "", false, 200},
		{"no delegation", "", "", false, 401},
		{"invisible", "delegated", "", true, 404},
		{"unexpected query", "delegated", "?subject_ref=other", false, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Service{policy: employeeHTTPTestPolicy{principal: c.Principal}}
			a := &usageDetailFixture{target: target, denyFact: tc.deny}
			mux := http.NewServeMux()
			if err := s.MountUsageReportDetail(mux, reader, a); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest(http.MethodGet, invocations+target.InvocationID+tc.suffix, nil)
			r.Header.Set("Authorization", "Bearer valid")
			if tc.delegation != "" {
				r.Header.Set("X-Task-Delegation", tc.delegation)
			}
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, r)
			if w.Code != tc.status || w.Header().Get("Cache-Control") != "no-store" {
				t.Fatalf("status=%d response=%s", w.Code, w.Body.String())
			}
			if tc.status == http.StatusOK {
				assertDetailHTTP(t, w)
			} else if !strings.Contains(w.Body.String(), `"data":null`) {
				t.Fatal(w.Body.String())
			}
		})
	}
}

func assertDetailHTTP(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	var out struct {
		Data usageDetailResponse `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	d, m := out.Data, out.Data.Measurement
	if d.Settled == nil || *d.Settled != "5" || d.Reserved == nil || *d.Reserved != "0" ||
		d.Unit == nil || *d.Unit != "TOKEN" || d.Model != nil || d.Channel != nil ||
		m.CostState != "UNKNOWN" || m.Costs == nil || len(m.Costs) != 0 || m.Tokens == nil ||
		m.Tokens.Total == nil || *m.Tokens.Total != 5 || m.Ledger != nil || m.Receipt != nil ||
		strings.Contains(w.Body.String(), "upstream-report") {
		t.Fatal(w.Body.String())
	}
}

func assertUsageDrilldown(t *testing.T, f UsageFact, invocationID string, checks int) {
	t.Helper()
	if checks != 2 || f.InvocationID != invocationID || f.State != "SETTLED" || !f.PhysicalEvidence ||
		f.Measurement == nil || f.Measurement.Tokens == nil || f.Measurement.Tokens.Total == nil ||
		*f.Measurement.Tokens.Total != 5 || f.Unit != "TOKEN" {
		t.Fatalf("unexpected detail: %+v, revision checks: %d", f, checks)
	}
}
