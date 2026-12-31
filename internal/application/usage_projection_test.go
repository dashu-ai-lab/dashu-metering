package application

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

type projRevisionFake struct {
	revisions []string
	err       error
	calls     int
}

func (f *projRevisionFake) Revision(context.Context, Caller, Scope) (string, error) {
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

type projVisibilityFake struct {
	allow map[string]bool
	err   error
	calls int
}

func (f *projVisibilityFake) Visible(_ context.Context, _ Caller, _ Scope,
	id string) (bool, error) {
	f.calls++
	return f.allow[id], f.err
}

type projReaderFake struct {
	items  []UsageFact
	detail UsageFact
	found  bool
	more   bool
	err    error
	reads  int
}

func (f *projReaderFake) Read(context.Context, Scope, UsageQuery,
	int) ([]UsageFact, bool, error) {
	f.reads++
	return f.items, f.more, f.err
}

func (f *projReaderFake) Detail(context.Context, Scope,
	string) (UsageFact, bool, error) {
	f.reads++
	return f.detail, f.found, f.err
}

func projFact(id, state string) UsageFact {
	return UsageFact{InvocationID: id, EmployeeRef: "employee-1",
		ExecutionSubjectRef: "employee-1", ResourceID: "res-1", EnvironmentRef: "prod",
		Unit: "amount", Reserved: "10", ReservationState: state,
		OccurredAtUTC: "2026-12-20T00:00:00Z", AsOfUTC: "2026-12-30T00:00:00Z",
		MeasurementRaw: []byte(`{"result_status":"UNKNOWN","token_state":"UNKNOWN",` +
			`"cost_state":"UNKNOWN"}`)}
}

func projQuery() UsageQuery {
	return UsageQuery{Operation: listUsageOp, FromUTC: "2026-12-01T00:00:00Z",
		ToUTC: "2026-12-02T00:00:00Z", Limit: specconst.DefaultEmployeePage}
}

func projCode(err error) int {
	code, _ := Describe(err)
	return code
}

// 受众、动作、作用域、权威与逐对象验权都在聚合前收口；失败不返回空列表。
func TestCollectUsageAuthorizationGates(t *testing.T) {
	fact := projFact("inv-1", domain.StateReserved)
	for _, tc := range []struct {
		name       string
		caller     Caller
		authority  *projRevisionFake
		visibility *projVisibilityFake
		reader     *projReaderFake
		want       int
		reads      int
	}{
		{"accepted", usageCaller(), &projRevisionFake{revisions: []string{"rev-1"}},
			&projVisibilityFake{allow: map[string]bool{"inv-1": true}},
			&projReaderFake{items: []UsageFact{fact}}, specconst.CodeSuccess, 1},
		{"wrong audience", Caller{Action: "meter:usage-list", Tenant: "tenant-1",
			Environment: "prod", Audience: specconst.AudienceRuntime},
			&projRevisionFake{revisions: []string{"rev-1"}},
			&projVisibilityFake{allow: map[string]bool{"inv-1": true}},
			&projReaderFake{items: []UsageFact{fact}}, specconst.CodePolicy, 0},
		{"missing action", Caller{Audience: specconst.AudienceRead,
			Tenant: "tenant-1", Environment: "prod"},
			&projRevisionFake{revisions: []string{"rev-1"}},
			&projVisibilityFake{allow: map[string]bool{"inv-1": true}},
			&projReaderFake{items: []UsageFact{fact}}, specconst.CodePolicy, 0},
		{"authority error", usageCaller(), &projRevisionFake{err: errors.New("down")},
			&projVisibilityFake{allow: map[string]bool{"inv-1": true}},
			&projReaderFake{items: []UsageFact{fact}}, specconst.CodePolicy, 0},
		{"empty revision", usageCaller(), &projRevisionFake{revisions: []string{""}},
			&projVisibilityFake{allow: map[string]bool{"inv-1": true}},
			&projReaderFake{items: []UsageFact{fact}}, specconst.CodePolicy, 0},
		{"missing visibility", usageCaller(),
			&projRevisionFake{revisions: []string{"rev-1"}}, nil,
			&projReaderFake{items: []UsageFact{fact}}, specconst.CodePolicy, 0},
		{"missing reader", usageCaller(), &projRevisionFake{revisions: []string{"rev-1"}},
			&projVisibilityFake{allow: map[string]bool{"inv-1": true}}, nil,
			specconst.CodeDependency, 0},
		{"object invisible", usageCaller(), &projRevisionFake{revisions: []string{"rev-1"}},
			&projVisibilityFake{}, &projReaderFake{items: []UsageFact{fact}},
			specconst.CodeNotFound, 1},
		{"visibility error", usageCaller(), &projRevisionFake{revisions: []string{"rev-1"}},
			&projVisibilityFake{err: errors.New("down")},
			&projReaderFake{items: []UsageFact{fact}}, specconst.CodePolicy, 1},
		{"reader error", usageCaller(), &projRevisionFake{revisions: []string{"rev-1"}},
			&projVisibilityFake{allow: map[string]bool{"inv-1": true}},
			&projReaderFake{err: ErrUsageProjectionDown}, specconst.CodeDependency, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var visibility UsageVisibility
			if tc.visibility != nil {
				visibility = tc.visibility
			}
			var reader UsageFactReader
			if tc.reader != nil {
				reader = tc.reader
			}
			out, err := CollectUsage(context.Background(), tc.authority, visibility, reader,
				tc.caller, projQuery(), "", 0)
			if projCode(err) != tc.want || tc.reader != nil && tc.reader.reads != tc.reads {
				t.Fatalf("err=%v code=%d want=%d", err, projCode(err), tc.want)
			}
			if tc.want != specconst.CodeSuccess {
				if len(out.Items) != 0 || out.Revision != "" {
					t.Fatalf("failure must not return partial objects: %+v", out)
				}
				return
			}
			if tc.authority.calls != 2 || tc.visibility.calls != 1 {
				t.Fatalf("authority=%d visibility=%d want=2/1", tc.authority.calls,
					tc.visibility.calls)
			}
		})
	}
}

// 权限修订在读取期间变化时整次拒绝，不返回已读到的部分对象。
func TestCollectUsageRevisionChanged(t *testing.T) {
	fact := projFact("inv-1", domain.StateReserved)
	authority := &projRevisionFake{revisions: []string{"rev-1", "rev-2"}}
	visibility := &projVisibilityFake{allow: map[string]bool{"inv-1": true}}
	reader := &projReaderFake{items: []UsageFact{fact}}
	out, err := CollectUsage(context.Background(), authority, visibility, reader,
		usageCaller(), projQuery(), "", 0)
	if projCode(err) != specconst.CodeConflict || len(out.Items) != 0 {
		t.Fatalf("err=%v out=%+v", err, out)
	}
	if reader.reads != 1 || visibility.calls != 1 || authority.calls != 2 {
		t.Fatalf("reads=%d visibility=%d authority=%d", reader.reads,
			visibility.calls, authority.calls)
	}
}

// 对象验权失败不得反序列化分项；通过后按唯一调用聚合，不因多账户分录放大计数。
func TestCollectUsageUniqueInvocationAggregation(t *testing.T) {
	first := projFact("inv-1", domain.StateReconciling)
	first.MeasurementRaw = []byte(`{"result_status":"UNKNOWN","token_state":"UNKNOWN",` +
		`"cost_state":"UNKNOWN"}`)
	duplicate := first
	duplicate.Reserved = "20"
	second := projFact("inv-2", domain.StateSettled)
	settled := "5"
	second.Settled, second.TerminalEvidence = &settled, true
	second.MeasurementRaw = []byte(`{"result_status":"SUCCESS","token_state":"CONFIRMED",` +
		`"tokens":{"input_tokens":"8000","output_tokens":"2000","total_tokens":"10000"},` +
		`"cost_state":"CONFIRMED","costs":[{"currency":"CNY","confirmed_amount":"0.26",` +
		`"estimated_amount":null}]}`)
	authority := &projRevisionFake{revisions: []string{"rev-1"}}
	visibility := &projVisibilityFake{allow: map[string]bool{"inv-1": true, "inv-2": true}}
	reader := &projReaderFake{items: []UsageFact{first, duplicate, second}}
	out, err := CollectUsage(context.Background(), authority, visibility, reader,
		usageCaller(), projQuery(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	confirmed, input, output, total := "0.26", "8000", "2000", "10000"
	want := UsageMetricsFacts{InvocationCount: 2, PhysicalCallCount: 1, UnknownCount: 1,
		TokenUnknownCount: 1, CostUnknownCount: 1, ReservedTotal: "20.000000000000",
		SettledTotal: "5.000000000000",
		Tokens: &UsageTokenFacts{InputTokens: &input, OutputTokens: &output,
			TotalTokens: &total},
		Costs: []UsageCostFacts{{Currency: "CNY", ConfirmedAmount: &confirmed}}}
	if !reflect.DeepEqual(out.Metrics, want) || len(out.Items) != 2 || out.AsOfUTC == "" {
		t.Fatalf("metrics=%+v items=%d asOf=%s want=%+v", out.Metrics, len(out.Items),
			out.AsOfUTC, want)
	}
	if out.Items[0].Settled != nil || out.Items[0].Reserved != "10" {
		t.Fatalf("RECONCILING must keep original hold and null settled: %+v", out.Items[0])
	}
	if state, ok := MapUsageState(out.Items[0].ReservationState); !ok || state != UsageStateUnknown {
		t.Fatalf("state=%s want UNKNOWN", state)
	}
}

// 对象不可见时，畸形分项载荷不得被解码；可见时才按内部约束违反拒绝。
func TestUsageMeasurementDecodeAfterVisibility(t *testing.T) {
	fact := projFact("inv-1", domain.StateReserved)
	fact.MeasurementRaw = []byte(`not-json`)
	reader := &projReaderFake{items: []UsageFact{fact}}
	for _, tc := range []struct {
		name  string
		allow bool
		want  int
	}{
		{"invisible skips decode", false, specconst.CodeNotFound},
		{"visible decodes", true, specconst.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := CollectUsage(context.Background(),
				&projRevisionFake{revisions: []string{"rev-1"}},
				&projVisibilityFake{allow: map[string]bool{"inv-1": tc.allow}}, reader,
				usageCaller(), projQuery(), "", 0)
			if projCode(err) != tc.want {
				t.Fatalf("err=%v want=%d", err, tc.want)
			}
		})
	}
}

// 状态映射与必填字段不变量：RECONCILING→UNKNOWN，未确认状态不得带 settled。
func TestUsageStateMappingAndInvariants(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  string
		ok    bool
	}{
		{domain.StateReserved, UsageStateReserved, true},
		{domain.StateReconciling, UsageStateUnknown, true},
		{domain.StateSettled, UsageStateSettled, true},
		{domain.StateReleased, UsageStateReleased, true},
		{"RECONCILING_UNKNOWN", "", false},
	} {
		got, ok := MapUsageState(tc.state)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("state=%s got=%s ok=%v", tc.state, got, ok)
		}
	}
	settled := "5"
	for _, tc := range []struct {
		name   string
		mutate func(*UsageFact)
		want   bool
	}{
		{"reconciling with null settled", nil, true},
		{"reserved with settled", func(f *UsageFact) {
			f.ReservationState, f.Settled = domain.StateReserved, &settled
		}, false},
		{"reconciling with settled", func(f *UsageFact) { f.Settled = &settled }, false},
		{"settled without settlement", func(f *UsageFact) {
			f.ReservationState = domain.StateSettled
		}, false},
		{"settled with settlement", func(f *UsageFact) {
			f.ReservationState, f.Settled = domain.StateSettled, &settled
		}, true},
		{"missing occurred_at", func(f *UsageFact) { f.OccurredAtUTC = "" }, false},
		{"bad reserved decimal", func(f *UsageFact) { f.Reserved = "-1" }, false},
		{"illegal invocation id", func(f *UsageFact) { f.InvocationID = "bad/id" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fact := projFact("inv-1", domain.StateReconciling)
			if tc.mutate != nil {
				tc.mutate(&fact)
			}
			if got := ValidUsageFact(fact); got != tc.want {
				t.Fatalf("valid=%v want=%v fact=%+v", got, tc.want, fact)
			}
		})
	}
	if _, err := DecodeUsageMeasurement([]byte(`{"token_state":"BAD"}`)); err == nil {
		t.Fatal("invalid measurement state must fail closed")
	}
	absent, err := DecodeUsageMeasurement(nil)
	if err != nil || absent.TokenState != UsageTokenUnknown ||
		absent.CostState != UsageCostUnknown {
		t.Fatalf("absent measurement=%+v err=%v", absent, err)
	}
}
