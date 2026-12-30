package metering

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

const usageTestQuery = "from=2026-12-20T00:00:00Z&to=2026-12-21T00:00:00Z&limit=1"

type employeePageFixture struct {
	usageTestAuthority
	items                []EmployeeUsage
	clock, asOf          time.Time
	rev                  string
	revisionErr, readErr error
	changeOnRead         bool
	reads                int
}

func (f *employeePageFixture) UsageScopeRevision(_ context.Context, _ UsageReadQuery, action string) (string, error) {
	if action != employeeUsageAction {
		return "", Forbidden
	}
	return f.rev, f.revisionErr
}

func (f *employeePageFixture) ReadEmployeeUsage(ctx context.Context, q UsageReadQuery,
	a UsageReadAuthority) ([]EmployeeUsage, time.Time, error) {
	f.reads++
	if err := a.AuthorizeUsageQuery(ctx, q, employeeUsageAction); err != nil {
		return nil, time.Time{}, err
	}
	if f.changeOnRead {
		f.rev += "-changed"
	}
	return f.items, f.asOf, f.readErr
}

func mountEmployeeFixture(t *testing.T) (*http.ServeMux, *employeePageFixture) {
	t.Helper()
	clock := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	f := &employeePageFixture{clock: clock, asOf: clock, rev: "v1",
		items: []EmployeeUsage{{EmployeeID: "alice"}, {EmployeeID: "bob"}}}
	f.query = func(q UsageReadQuery, action string) error {
		if action != employeeUsageAction || q.Subject != "alice" || q.ProjectRef != "project-a" {
			return Forbidden
		}
		return nil
	}
	s := &Service{policy: &reportHTTPTestAdapters{}, now: func() time.Time { return f.clock }}
	mux := http.NewServeMux()
	if err := s.MountEmployeeUsage(mux, f, f, bytes.Repeat([]byte{42}, 32)); err != nil {
		t.Fatal(err)
	}
	return mux, f
}

func employeeRequest(mux *http.ServeMux, query, bearer, delegation string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, employeeUsagePath+"?"+query, nil)
	r.Header.Set("Authorization", "Bearer "+bearer)
	if delegation != "" {
		r.Header.Set("X-Task-Delegation", delegation)
	}
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, r)
	return w
}

func checkedEmployeePage(t *testing.T, w *httptest.ResponseRecorder) employeeUsagePage {
	t.Helper()
	var out struct {
		Data employeeUsagePage `json:"data"`
	}
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" ||
		json.Unmarshal(w.Body.Bytes(), &out) != nil {
		t.Fatalf("HTTP %d: %s", w.Code, w.Body.String())
	}
	return out.Data
}

func TestEmployeeUsageCursor(t *testing.T) {
	for _, tc := range []struct {
		name  string
		alter func(*employeePageFixture, string) (string, string)
		want  int
	}{
		{"continue", func(f *employeePageFixture, q string) (string, string) {
			f.asOf = f.asOf.Add(time.Second)
			return q, "valid"
		}, 200},
		{"tampered", func(_ *employeePageFixture, q string) (string, string) { return q + "x", "valid" }, 400},
		{"other tenant", func(_ *employeePageFixture, q string) (string, string) {
			return q, "other-tenant"
		}, 400},
		{"other filter", func(_ *employeePageFixture, q string) (string, string) {
			return q + "&subject_ref=bob", "valid"
		}, 400},
		{"new revision", func(f *employeePageFixture, q string) (string, string) {
			f.rev = "v2"
			return q, "valid"
		}, 400},
		{"changed during read", func(f *employeePageFixture, q string) (string, string) {
			f.changeOnRead = true
			return q, "valid"
		}, 403},
		{"late usage", func(f *employeePageFixture, q string) (string, string) {
			f.items[0].Metrics.InvocationCount++
			return q, "valid"
		}, 400},
		{"expired", func(f *employeePageFixture, q string) (string, string) {
			f.clock = f.clock.Add(employeeCursorTTL)
			return q, "valid"
		}, 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux, f := mountEmployeeFixture(t)
			first := checkedEmployeePage(t, employeeRequest(mux, usageTestQuery, "valid", "delegated"))
			if len(first.Items) != 1 || first.Items[0].EmployeeID != "alice" || first.Next == nil {
				t.Fatalf("first page = %+v", first)
			}
			query, bearer := tc.alter(f, usageTestQuery+"&cursor="+url.QueryEscape(*first.Next))
			w := employeeRequest(mux, query, bearer, "delegated")
			if w.Code != tc.want {
				t.Fatalf("HTTP %d want %d: %s", w.Code, tc.want, w.Body.String())
			}
			if tc.want == 200 {
				second := checkedEmployeePage(t, w)
				if len(second.Items) != 1 || second.Items[0].EmployeeID != "bob" ||
					second.Next != nil || !second.AsOf.Equal(first.AsOf) || f.reads != 2 {
					t.Fatalf("second page = %+v, reads=%d", second, f.reads)
				}
			} else if !strings.Contains(w.Body.String(), `"data":null`) {
				t.Fatal(w.Body.String())
			}
		})
	}
}

type reportHTTPTestAdapters struct{ adapters }

func (a *reportHTTPTestAdapters) Authenticate(ctx context.Context, c Credentials) (Principal, error) {
	if c.Audience != ReportAudience {
		return Principal{}, Unauthorized
	}
	c.Audience = Audience
	return a.adapters.Authenticate(ctx, c)
}

type employeeHTTPTestPolicy struct {
	Policy
	principal Principal
}

func (a employeeHTTPTestPolicy) Authenticate(_ context.Context, c Credentials) (Principal, error) {
	if c != (Credentials{Bearer: "valid", Delegation: "delegated", Audience: ReportAudience}) {
		return Principal{}, Unauthorized
	}
	return a.principal, nil
}

func TestPostgresEmployeeUsageHTTP(t *testing.T) {
	ctx, writeDB, readDB := postgresMeteringFixture(t)
	c := pgTaskCommand(t, ctx, writeDB, "report-tenant")
	c.Request.Bound.Units = 10
	settleReportCall(t, ctx, PostgresReservations{DB: writeDB}, c)
	f := &employeePageFixture{rev: "v1", usageTestAuthority: reportAuthority(t, false, false)}
	s := &Service{policy: employeeHTTPTestPolicy{principal: c.Principal}, now: time.Now}
	mux := http.NewServeMux()
	reader := PostgresReservations{DB: readDB}
	if err := s.MountEmployeeUsage(mux, reader, f, bytes.Repeat([]byte{42}, 32)); err != nil {
		t.Fatal(err)
	}
	values := url.Values{
		"from": {time.Now().Add(-time.Hour).UTC().Format(time.RFC3339)},
		"to":   {time.Now().Add(time.Hour).UTC().Format(time.RFC3339)},
	}
	page := checkedEmployeePage(t, employeeRequest(mux, values.Encode(), "valid", "delegated"))
	assertReportMetrics(t, page.Items, 1)
	if page.Next != nil || page.AsOf.IsZero() || page.Items[0].Metrics.Costs == nil {
		t.Fatalf("unexpected report: %+v", page)
	}
}

func TestEmployeeUsageRejectsUnverifiedRequests(t *testing.T) {
	for _, tc := range []struct {
		name, query, delegation string
		lookup, read            error
		code                    int
	}{
		{"no delegation", usageTestQuery, "", nil, nil, 401001},
		{"duplicate", usageTestQuery + "&limit=2", "delegated", nil, nil, 400003},
		{"identity query", usageTestQuery + "&tenant_id=other", "delegated", nil, nil, 400003},
		{"outside project", usageTestQuery + "&project_ref=project-b", "delegated", nil, nil, 403001},
		{"invalid limit", usageTestQuery + "0x", "delegated", nil, nil, 400003},
		{"actual model unavailable", usageTestQuery + "&model_ref=model-a", "delegated", nil, nil, 503003},
		{"policy unavailable", usageTestQuery, "delegated", PolicyDown, nil, 503002},
		{"metering unavailable", usageTestQuery, "delegated", nil, DependencyDown, 503003},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux, f := mountEmployeeFixture(t)
			f.revisionErr, f.readErr = tc.lookup, tc.read
			w := employeeRequest(mux, tc.query, "valid", tc.delegation)
			var out struct {
				Code int             `json:"code"`
				Data json.RawMessage `json:"data"`
			}
			if w.Code != tc.code/1000 || json.Unmarshal(w.Body.Bytes(), &out) != nil ||
				out.Code != tc.code || string(out.Data) != "null" {
				t.Fatalf("HTTP %d want code %d: %s", w.Code, tc.code, w.Body.String())
			}
		})
	}
}
