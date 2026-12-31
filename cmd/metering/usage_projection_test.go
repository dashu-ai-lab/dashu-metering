package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/application"
	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
	"github.com/dashu-ai-lab/dashu-metering/internal/transport"
)

type cmdUsageVisibility struct {
	allow map[string]bool
	err   error
	calls int
}

func (v *cmdUsageVisibility) Visible(_ context.Context, _ application.Caller,
	_ application.Scope, id string) (bool, error) {
	v.calls++
	return v.allow[id], v.err
}

type cmdUsageReader struct {
	items  []application.UsageFact
	detail application.UsageFact
	found  bool
	more   bool
	err    error
	reads  int
}

func (r *cmdUsageReader) Read(context.Context, application.Scope,
	application.UsageQuery, int) ([]application.UsageFact, bool, error) {
	r.reads++
	return r.items, r.more, r.err
}

func (r *cmdUsageReader) Detail(context.Context, application.Scope,
	string) (application.UsageFact, bool, error) {
	r.reads++
	return r.detail, r.found, r.err
}

func cmdUsageFact(id, state string) application.UsageFact {
	return application.UsageFact{InvocationID: id, EmployeeRef: "employee-1",
		ExecutionSubjectRef: "employee-1", ResourceID: "res-1", EnvironmentRef: "prod",
		Unit: "amount", Reserved: "10", ReservationState: state,
		OccurredAtUTC: "2026-12-20T00:00:00Z", AsOfUTC: "2026-12-30T00:00:00Z"}
}

func cmdUsagePorts(reader *cmdUsageReader) (*usageRevisionFake, *cmdUsageVisibility) {
	allow := make(map[string]bool)
	for _, fact := range reader.items {
		allow[fact.InvocationID] = true
	}
	if reader.found {
		allow[reader.detail.InvocationID] = true
	}
	// 逐对象在线判权按获准集合给出结论，不由历史回执或旧委托放行。
	visibility := &cmdUsageVisibility{allow: allow}
	return &usageRevisionFake{revision: "rev-1"}, visibility
}

// 逐对象验权失败统一 404001，且不解码分项；授权不可用不返回成功空列表。
func TestUsageServiceAuthorizationIntersection(t *testing.T) {
	fact := cmdUsageFact("inv-1", domain.StateReserved)
	for _, tc := range []struct {
		name       string
		authority  *usageRevisionFake
		visibility *cmdUsageVisibility
		want       int
		reads      int
	}{
		{"visible", &usageRevisionFake{revision: "rev-1"},
			&cmdUsageVisibility{allow: map[string]bool{"inv-1": true}},
			specconst.CodeSuccess, 1},
		{"invisible", &usageRevisionFake{revision: "rev-1"},
			&cmdUsageVisibility{}, specconst.CodeNotFound, 1},
		{"visibility down", &usageRevisionFake{revision: "rev-1"},
			&cmdUsageVisibility{allow: map[string]bool{"inv-1": true},
				err: errors.New("down")}, specconst.CodePolicy, 1},
		{"authority down", &usageRevisionFake{err: errors.New("down")},
			&cmdUsageVisibility{allow: map[string]bool{"inv-1": true}},
			specconst.CodePolicy, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := &cmdUsageReader{items: []application.UsageFact{fact}}
			result := usageCmdCall(usageService("listUsage", tc.authority,
				tc.visibility, reader), usageCmdQuery())
			if result.Code != tc.want || reader.reads != tc.reads {
				t.Fatalf("code=%d reads=%d want=%d/%d result=%+v", result.Code,
					reader.reads, tc.want, tc.reads, result)
			}
			if tc.want != specconst.CodeSuccess && result.Data != nil {
				t.Fatalf("failure must not return data: %+v", result)
			}
		})
	}
}

// 四项操作共用授权交集：员工目录未装配时 503003，其余按本域事实绑定响应 Schema。
func TestUsageServiceProjectionMapping(t *testing.T) {
	first := cmdUsageFact("inv-1", domain.StateReconciling)
	settled := "5"
	second := cmdUsageFact("inv-2", domain.StateSettled)
	second.Settled, second.TerminalEvidence = &settled, true
	reader := &cmdUsageReader{items: []application.UsageFact{first, second},
		detail: first, found: true}
	authority, visibility := cmdUsagePorts(reader)
	for _, tc := range []struct {
		name string
		op   string
	}{
		{"list", "listUsage"},
		{"detail", "getUsage"},
		{"summary", "getUsageSummary"},
		{"employee directory", "listEmployeeUsage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			query := usageCmdQuery()
			if tc.op == "getUsageSummary" {
				query.Set("unit", "amount")
			}
			if tc.op == "getUsage" {
				query = nil
			}
			result := usageCmdCall(usageService(tc.op, authority, visibility, reader), query)
			if tc.op == "listEmployeeUsage" {
				if result.Code != specconst.CodeDependency || result.Data != nil ||
					authority.calls == 0 {
					t.Fatalf("result=%+v authority=%d", result, authority.calls)
				}
				return
			}
			if result.Code != specconst.CodeSuccess || result.Status != specconst.StatusOK {
				t.Fatalf("result=%+v", result)
			}
			switch data := result.Data.(type) {
			case transport.UsageList:
				if len(data.Items) != 2 || data.Items[0].State != "UNKNOWN" ||
					data.Items[0].Settled != nil || data.Items[0].OccurredAt == "" ||
					data.NextCursor != nil {
					t.Fatalf("list=%+v", data)
				}
			case transport.UsageDetail:
				if data.InvocationID != "inv-1" || data.Settled != nil ||
					data.State != "UNKNOWN" {
					t.Fatalf("detail=%+v", data)
				}
			case transport.UsageSummary:
				if data.UnknownCount != 1 || data.AsOf != "2026-12-30T00:00:00Z" ||
					data.Reserved != "20.000000000000" ||
					data.Settled != "5.000000000000" {
					t.Fatalf("summary=%+v", data)
				}
			default:
				t.Fatalf("unexpected schema %T", result.Data)
			}
		})
	}
}

// 有下一页时游标绑定首读水位与本页偏移，验签通过后才作为下一页入参。
func TestUsageServiceNextCursorBinding(t *testing.T) {
	fact := cmdUsageFact("inv-1", domain.StateReserved)
	reader := &cmdUsageReader{items: []application.UsageFact{fact}, more: true}
	authority, visibility := cmdUsagePorts(reader)
	result := usageCmdCall(usageService("listUsage", authority, visibility, reader),
		usageCmdQuery())
	list, ok := result.Data.(transport.UsageList)
	if !ok || list.NextCursor == nil {
		t.Fatalf("result=%+v", result)
	}
	parsed, err := application.ParseUsageQuery("listUsage", usageCmdQuery())
	if err != nil {
		t.Fatal(err)
	}
	binding := application.UsageCursorBinding(usageCmdCaller(), parsed, "rev-1")
	offset, waterMark, err := application.VerifyUsageCursor(binding, *list.NextCursor)
	if err != nil || offset != 1 || waterMark == "" {
		t.Fatalf("offset=%d watermark=%s err=%v", offset, waterMark, err)
	}
}

// 详情只披露已验真分项；无货币证据保持 costs:[] 与 tokens:null，不填零值。
func TestUsageDetailMeasurementProjection(t *testing.T) {
	confirmed := `{"result_status":"SUCCESS","token_state":"CONFIRMED",` +
		`"tokens":{"input_tokens":"8000","output_tokens":"2000","total_tokens":"10000"},` +
		`"cost_state":"CONFIRMED","costs":[{"currency":"CNY",` +
		`"confirmed_amount":"0.26","estimated_amount":null}]}`
	unknown := `{"result_status":"UNKNOWN","token_state":"NOT_APPLICABLE",` +
		`"tokens":null,"cost_state":"UNKNOWN","costs":[]}`
	for _, tc := range []struct {
		name, raw, tokenState, costState, total string
		costs                                   int
	}{
		{"confirmed subitems", confirmed, "CONFIRMED", "CONFIRMED", "10000", 1},
		{"no currency evidence", unknown, "NOT_APPLICABLE", "UNKNOWN", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fact := cmdUsageFact("inv-1", domain.StateSettled)
			settled := "0"
			fact.Settled = &settled
			fact.MeasurementRaw = []byte(tc.raw)
			reader := &cmdUsageReader{detail: fact, found: true}
			authority, visibility := cmdUsagePorts(reader)
			result := usageCmdCall(usageService("getUsage", authority, visibility, reader), nil)
			if result.Code != specconst.CodeSuccess {
				t.Fatalf("result=%+v", result)
			}
			detail, ok := result.Data.(transport.UsageDetail)
			if !ok || detail.Measurement == nil {
				t.Fatalf("detail=%+v", result.Data)
			}
			measurement := detail.Measurement
			if measurement.TokenState != tc.tokenState || measurement.CostState != tc.costState ||
				len(measurement.Costs) != tc.costs || measurement.Costs == nil {
				t.Fatalf("measurement=%+v", measurement)
			}
			if tc.total == "" {
				if measurement.Tokens != nil {
					t.Fatalf("tokens must stay null: %+v", measurement.Tokens)
				}
			} else if measurement.Tokens == nil || measurement.Tokens.TotalTokens == nil ||
				*measurement.Tokens.TotalTokens != tc.total {
				t.Fatalf("tokens=%+v", measurement.Tokens)
			}
			encoded, err := json.Marshal(measurement)
			if err != nil || strings.Contains(string(encoded), `"cost_state":"PARTIAL"`) ||
				tc.costs == 0 && !strings.Contains(string(encoded), `"costs":[]`) {
				t.Fatalf("encoded=%s err=%v", encoded, err)
			}
		})
	}
}
