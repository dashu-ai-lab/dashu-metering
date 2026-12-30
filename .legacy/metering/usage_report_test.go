package metering

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"
)

// 通过显式接口替换授权权威，不在测试中绕过真实数据库查询。
type usageTestAuthority struct {
	query func(UsageReadQuery, string) error
	fact  func(Principal, string, UsageFact) (bool, error)
}

func (a usageTestAuthority) AuthorizeUsageQuery(_ context.Context, q UsageReadQuery, action string) error {
	return a.query(q, action)
}

func (a usageTestAuthority) AuthorizeUsageFact(_ context.Context, p Principal, action string,
	f UsageFact) (bool, error) {
	return a.fact(p, action, f)
}

func TestUsageMetrics(t *testing.T) {
	max, zero := int64(math.MaxInt64), int64(0)
	measurement := &UsageMeasurement{TokenState: "PARTIAL", Tokens: &TokenMeasurement{Input: &max, Output: &zero}}
	for _, tc := range []struct {
		name                                   string
		facts                                  []UsageFact
		calls, physical, unknown, tokenUnknown int
		input                                  string
	}{
		{"deduplicate and retain partial", []UsageFact{
			{InvocationID: "a", Employee: "e", LogicalModel: "m", PhysicalEvidence: true, Measurement: measurement},
			{InvocationID: "a", Employee: "e", LogicalModel: "m", PhysicalEvidence: true, Measurement: measurement},
			{InvocationID: "b", Employee: "e", LogicalModel: "m", State: "PENDING"},
			{InvocationID: "system", LogicalModel: "m"},
		}, 2, 1, 1, 2, "9223372036854775807"},
		{"arbitrary precision", []UsageFact{
			{InvocationID: "a", Employee: "e", LogicalModel: "m", Measurement: measurement},
			{InvocationID: "b", Employee: "e", LogicalModel: "m", Measurement: measurement},
		}, 2, 0, 0, 2, "18446744073709551614"},
		{"tool has no token usage", []UsageFact{{InvocationID: "a", Employee: "e"}}, 1, 0, 0, 0, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := aggregateEmployees(tc.facts)
			if len(got) != 1 || got[0].EmployeeID != "e" {
				t.Fatal(got)
			}
			m := got[0].Metrics
			if m.InvocationCount != tc.calls || m.PhysicalCallCount != tc.physical ||
				m.UnknownCount != tc.unknown || m.TokenUnknownCount != tc.tokenUnknown ||
				m.CostUnknownCount != tc.calls || m.Costs == nil || len(m.Costs) != 0 {
				t.Fatal(m)
			}
			if tc.input == "" {
				if m.Tokens != nil {
					t.Fatal("tool token data fabricated")
				}
			} else if m.Tokens == nil || m.Tokens.Input == nil || *m.Tokens.Input != tc.input ||
				m.Tokens.Output == nil || *m.Tokens.Output != "0" || m.Tokens.Total != nil {
				t.Fatal("partial token data lost or fabricated", m.Tokens)
			}
		})
	}
}

// 真实 PostgreSQL：同一调用命中两个账户，只统计一次；另一个预占不能算作出站。
// 同时覆盖其他租户/环境、项目权限、对象拒绝、授权故障和默认本人。
func TestPostgresEmployeeUsage(t *testing.T) {
	ctx, a, b := postgresMeteringFixture(t)
	writer, reader := PostgresReservations{DB: a}, PostgresReservations{DB: b}
	c := pgTaskCommand(t, ctx, a, "report-tenant")
	c.Request.Bound.Units = 10
	settleReportCall(t, ctx, writer, c)
	pending := c
	pending.InvocationRef = "pending-call"
	if _, err := writer.ReserveTask(ctx, pending); err != nil {
		t.Fatal(err)
	}
	other := pgTaskCommand(t, ctx, a, "another-tenant")
	if _, err := writer.ReserveTask(ctx, other); err != nil {
		t.Fatal(err)
	}
	q := UsageReadQuery{Principal: c.Principal, From: time.Now().Add(-time.Hour), To: time.Now().Add(time.Hour)}
	for _, tc := range []struct {
		name, environment, employee string
		deny, fail                  bool
		want                        int
	}{
		{"all visible", "test", "", false, false, 2},
		{"other environment", "other", "", false, false, 0},
		{"other employee", "test", "missing", false, false, 0},
		{"object forbidden", "test", "", true, false, 1},
		{"authority unavailable", "test", "", false, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := q
			query.Environment, query.Employee = tc.environment, tc.employee
			auth := reportAuthority(t, tc.deny, tc.fail)
			items, asOf, err := reader.ReadEmployeeUsage(ctx, query, auth)
			if tc.fail {
				if !errors.Is(err, PolicyDown) || items != nil || !asOf.IsZero() {
					t.Fatal(items, asOf, err)
				}
				return
			}
			if err != nil || asOf.IsZero() {
				t.Fatal(items, asOf, err)
			}
			assertReportMetrics(t, items, tc.want)
		})
	}
	if _, _, err := reader.ReadEmployeeUsage(ctx, q, nil); !errors.Is(err, PolicyDown) {
		t.Fatal("missing authorization dependency allowed", err)
	}
	checkDefaultUsageSubject(t, ctx, reader, q)
}

func checkDefaultUsageSubject(t *testing.T, ctx context.Context, reader PostgresReservations, q UsageReadQuery) {
	t.Helper()
	auth := usageTestAuthority{
		query: func(got UsageReadQuery, action string) error {
			if action != "usage.list" || got.Employee != q.Subject || got.ProjectRef != q.Project {
				t.Fatal(got, action)
			}
			return nil
		},
		fact: func(p Principal, action string, f UsageFact) (bool, error) {
			return action == "usage.list" && p.Subject == f.Employee, nil
		},
	}
	facts, _, err := reader.ReadUsageFacts(ctx, q, auth)
	if err != nil || len(facts) != 2 {
		t.Fatal(facts, err)
	}
	q.ProjectRef = "forbidden-project"
	if _, _, err = reader.ReadUsageFacts(ctx, q, auth); !errors.Is(err, Forbidden) {
		t.Fatal("project scope widened", err)
	}
}

func settleReportCall(t *testing.T, ctx context.Context, writer PostgresReservations, c TaskReservationCommand) {
	t.Helper()
	r, err := writer.ReserveTask(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	admit := pgAdmission(c, r, "report-dispatch", 2)
	if _, err = writer.AdmitTask(ctx, admit); err != nil {
		t.Fatal(err)
	}
	evidence := SettlementEvidence{Scope: c.Principal.Scope, InvocationRef: c.InvocationRef, ReservationID: r.ID,
		DispatchRef: admit.DispatchRef, Key: "settle-report", EvidenceRef: "report-receipt"}
	verify := func(context.Context, SettlementEvidence, OriginalPricing) (VerifiedConsumption, error) {
		total := int64(5)
		return VerifiedConsumption{ExternalCallRef: "upstream-report", OccurredAt: time.Now().UTC(),
			InputTokens: 3, OutputTokens: 2, TotalTokens: &total}, nil
	}
	verifier := settlementVerifierFunc(verify)
	pricer := historicalPricerFunc(func(context.Context, OriginalPricing, VerifiedConsumption) (int64, error) {
		return 5, nil
	})
	if state, err := writer.ResolveTaskUsage(ctx, evidence, verifier, pricer); err != nil || state != Settled {
		t.Fatal(state, err)
	}
}

func reportAuthority(t *testing.T, deny, fail bool) usageTestAuthority {
	return usageTestAuthority{
		query: func(q UsageReadQuery, action string) error {
			if action != "usage.employees.list" || q.ProjectRef != "project" {
				t.Fatal(q, action)
			}
			return nil
		},
		fact: func(_ Principal, action string, f UsageFact) (bool, error) {
			if action != "usage.employees.list" {
				t.Fatal(action)
			}
			if fail {
				return false, PolicyDown
			}
			return !deny || f.InvocationRef != "pending-call", nil
		},
	}
}

func assertReportMetrics(t *testing.T, items []EmployeeUsage, want int) {
	t.Helper()
	if want == 0 {
		if len(items) != 0 || items == nil {
			t.Fatal(items)
		}
		return
	}
	if len(items) != 1 || items[0].EmployeeID != "employee" {
		t.Fatal(items)
	}
	m := items[0].Metrics
	if m.InvocationCount != want || m.PhysicalCallCount != 1 || m.UnknownCount != want-1 ||
		m.TokenUnknownCount != want-1 || m.Tokens == nil || m.Tokens.Total == nil || *m.Tokens.Total != "5" ||
		m.CostUnknownCount != want || len(m.Costs) != 0 {
		t.Fatal(m)
	}
}
