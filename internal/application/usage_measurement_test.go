package application

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

func measurementRaw(t *testing.T, tokenState, tokens, costState, costs string) []byte {
	t.Helper()
	return []byte(`{"result_status":"SUCCESS","token_state":"` + tokenState +
		`","tokens":` + tokens + `,"cost_state":"` + costState + `","costs":` + costs + `}`)
}

func measurementFact(t *testing.T, id, tokenState, tokens, costState, costs string) UsageFact {
	t.Helper()
	fact := projFact(id, domain.StateSettled)
	settled := "0"
	fact.Settled, fact.TerminalEvidence = &settled, true
	fact.MeasurementRaw = measurementRaw(t, tokenState, tokens, costState, costs)
	return fact
}

type usageDecodeCase struct {
	name, tokenState, tokens, costState, costs string
	want                                       int
}

func runUsageDecodeCases(t *testing.T, cases []usageDecodeCase) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeUsageMeasurement(measurementRaw(t, tc.tokenState, tc.tokens,
				tc.costState, tc.costs))
			if projCode(err) != tc.want {
				t.Fatalf("err=%v code=%d want=%d", err, projCode(err), tc.want)
			}
		})
	}
}

// 解码只在已验真载荷上通过；CONFIRMED ⇔ Total、NOT_APPLICABLE 与分项／总量冲突逐项拒绝。
func TestUsageMeasurementDecodeInvariants(t *testing.T) {
	zeroTokens := `{"input_tokens":"0","output_tokens":"0","total_tokens":"0",` +
		`"cached_input_tokens":"0","reasoning_tokens":"0"}`
	coreTokens := `{"input_tokens":"8000","output_tokens":"2000","total_tokens":"10000"}`
	confirmedCNY := `[{"currency":"CNY","confirmed_amount":"0.26","estimated_amount":null}]`
	estimatedUSD := `[{"currency":"USD","confirmed_amount":null,"estimated_amount":"0.03"}]`
	runUsageDecodeCases(t, []usageDecodeCase{
		{"confirmed token and cost", "CONFIRMED", coreTokens, "CONFIRMED", confirmedCNY,
			specconst.CodeSuccess},
		{"zero usage evidence", "CONFIRMED", zeroTokens, "NOT_APPLICABLE", `[]`,
			specconst.CodeSuccess},
		{"not applicable without token", "NOT_APPLICABLE", `null`, "NOT_APPLICABLE", `[]`,
			specconst.CodeSuccess},
		{"unknown without currency evidence", "UNKNOWN", `null`, "UNKNOWN", `[]`,
			specconst.CodeSuccess},
		{"partial keeps trusted subitems", "PARTIAL",
			`{"input_tokens":"8000","cached_input_tokens":"1000"}`, "ESTIMATED",
			estimatedUSD, specconst.CodeSuccess},
		{"confirmed without total", "CONFIRMED",
			`{"input_tokens":"8000","output_tokens":"2000"}`, "CONFIRMED", confirmedCNY,
			specconst.CodeInternal},
		{"total without confirmed", "PARTIAL", coreTokens, "CONFIRMED", confirmedCNY,
			specconst.CodeInternal},
		{"not applicable with nonzero token", "NOT_APPLICABLE", coreTokens,
			"NOT_APPLICABLE", `[]`, specconst.CodeInternal},
		{"not applicable with zero token", "NOT_APPLICABLE", zeroTokens,
			"NOT_APPLICABLE", `[]`, specconst.CodeInternal},
		{"input output conflicts total", "CONFIRMED",
			`{"input_tokens":"120","output_tokens":"0","total_tokens":"0"}`, "CONFIRMED",
			confirmedCNY, specconst.CodeInternal},
		{"cached exceeds input", "CONFIRMED",
			`{"input_tokens":"8000","output_tokens":"2000","total_tokens":"10000",` +
				`"cached_input_tokens":"9000"}`, "CONFIRMED", confirmedCNY,
			specconst.CodeInternal},
		{"reasoning exceeds output", "CONFIRMED",
			`{"input_tokens":"8000","output_tokens":"2000","total_tokens":"10000",` +
				`"reasoning_tokens":"3000"}`, "CONFIRMED", confirmedCNY,
			specconst.CodeInternal},
	})
}

// 成本状态、币种与畸形载荷在聚合前拒绝，不进入统计或按零值补齐。
func TestUsageMeasurementDecodeRejections(t *testing.T) {
	coreTokens := `{"input_tokens":"8000","output_tokens":"2000","total_tokens":"10000"}`
	confirmedCNY := `[{"currency":"CNY","confirmed_amount":"0.26","estimated_amount":null}]`
	estimatedUSD := `[{"currency":"USD","confirmed_amount":null,"estimated_amount":"0.03"}]`
	runUsageDecodeCases(t, []usageDecodeCase{
		{"confirmed cost without amount", "CONFIRMED", coreTokens, "CONFIRMED", `[]`,
			specconst.CodeInternal},
		{"confirmed cost with estimate", "CONFIRMED", coreTokens, "CONFIRMED", estimatedUSD,
			specconst.CodeInternal},
		{"estimated cost with confirmation", "CONFIRMED", coreTokens, "ESTIMATED",
			confirmedCNY, specconst.CodeInternal},
		{"unknown cost with confirmation", "CONFIRMED", coreTokens, "UNKNOWN",
			confirmedCNY, specconst.CodeInternal},
		{"not applicable cost with rows", "CONFIRMED", coreTokens, "NOT_APPLICABLE",
			confirmedCNY, specconst.CodeInternal},
		{"enhanced partial cost disabled", "CONFIRMED", coreTokens, "PARTIAL",
			confirmedCNY, specconst.CodeInternal},
		{"duplicate currency", "CONFIRMED", coreTokens, "CONFIRMED",
			`[{"currency":"CNY","confirmed_amount":"0.26","estimated_amount":null},` +
				`{"currency":"CNY","confirmed_amount":"0.01","estimated_amount":null}]`,
			specconst.CodeInternal},
		{"lowercase currency", "CONFIRMED", coreTokens, "CONFIRMED",
			`[{"currency":"cny","confirmed_amount":"0.26","estimated_amount":null}]`,
			specconst.CodeInternal},
		{"negative token", "CONFIRMED",
			`{"input_tokens":"-1","output_tokens":"1","total_tokens":"0"}`, "CONFIRMED",
			confirmedCNY, specconst.CodeInternal},
		{"negative amount", "CONFIRMED", coreTokens, "CONFIRMED",
			`[{"currency":"CNY","confirmed_amount":"-0.26","estimated_amount":null}]`,
			specconst.CodeInternal},
		{"scientific notation", "CONFIRMED", coreTokens, "CONFIRMED",
			`[{"currency":"CNY","confirmed_amount":"1e-2","estimated_amount":null}]`,
			specconst.CodeInternal},
		{"unknown key", "CONFIRMED", coreTokens, "CONFIRMED",
			`[{"currency":"CNY","confirmed_amount":"0.26","estimated_amount":null,` +
				`"vendor_text":"secret"}]`, specconst.CodeInternal},
		{"malformed json", "CONFIRMED", `not-json`, "CONFIRMED", `[]`,
			specconst.CodeInternal},
	})
}

// 无货币证据只计一次未知，且 costs 保持空数组；币种分列与任意精度累加不丢尾数。
func TestUsageMeasurementAggregationByCurrency(t *testing.T) {
	first := strings.Repeat("1234567890", 3) + ".12345678901234567890123456789012345678"
	second := "0.00000000000000000000000000000000000001"
	wantCNY := strings.Repeat("1234567890", 3) + ".12345678901234567890123456789012345679"
	confirmedFacts := []UsageFact{
		measurementFact(t, "inv-1", "CONFIRMED",
			`{"input_tokens":"9007199254740993","output_tokens":"2",`+
				`"total_tokens":"9007199254740995"}`, "CONFIRMED",
			`[{"currency":"CNY","confirmed_amount":"`+first+`","estimated_amount":null}]`),
		measurementFact(t, "inv-2", "CONFIRMED",
			`{"input_tokens":"1","output_tokens":"2","total_tokens":"3"}`, "CONFIRMED",
			`[{"currency":"CNY","confirmed_amount":"`+second+`","estimated_amount":null},`+
				`{"currency":"USD","confirmed_amount":"0.03","estimated_amount":null}]`),
		measurementFact(t, "inv-3", "UNKNOWN", `null`, "UNKNOWN", `[]`),
	}
	duplicate := confirmedFacts[2]
	duplicate.Reserved = "99"
	items := append(confirmedFacts, duplicate)
	authority := &projRevisionFake{revisions: []string{"rev-1"}}
	allow := map[string]bool{}
	for _, fact := range items {
		allow[fact.InvocationID] = true
	}
	out, err := CollectUsage(context.Background(), authority,
		&projVisibilityFake{allow: allow}, &projReaderFake{items: items},
		usageCaller(), projQuery(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	metrics := out.Metrics
	if metrics.InvocationCount != 3 || metrics.CostUnknownCount != 1 ||
		metrics.TokenUnknownCount != 1 || metrics.PhysicalCallCount != 3 {
		t.Fatalf("counts=%+v", metrics)
	}
	wantTokens := &UsageTokenFacts{InputTokens: ptr("9007199254740994"),
		OutputTokens: ptr("4"), TotalTokens: ptr("9007199254740998")}
	if !reflect.DeepEqual(metrics.Tokens, wantTokens) {
		t.Fatalf("tokens=%+v want=%+v", metrics.Tokens, wantTokens)
	}
	wantCosts := []UsageCostFacts{{Currency: "CNY", ConfirmedAmount: &wantCNY},
		{Currency: "USD", ConfirmedAmount: ptr("0.03")}}
	if !reflect.DeepEqual(metrics.Costs, wantCosts) {
		t.Fatalf("costs=%+v want=%+v", metrics.Costs, wantCosts)
	}
}

// 无货币证据的整次投影仍保留 costs:[]，且不把预算单位推断为币种。
func TestUsageMeasurementNoCurrencyEvidence(t *testing.T) {
	fact := measurementFact(t, "inv-1", "NOT_APPLICABLE", `null`, "UNKNOWN", `[]`)
	items := []UsageFact{fact, fact}
	out, err := CollectUsage(context.Background(),
		&projRevisionFake{revisions: []string{"rev-1"}},
		&projVisibilityFake{allow: map[string]bool{"inv-1": true}},
		&projReaderFake{items: items}, usageCaller(), projQuery(), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if out.Metrics.CostUnknownCount != 1 || out.Metrics.InvocationCount != 1 ||
		out.Metrics.Tokens != nil || len(out.Metrics.Costs) != 0 || out.Metrics.Costs == nil {
		t.Fatalf("metrics=%+v", out.Metrics)
	}
	if out.Items[0].Measurement == nil || out.Items[0].Measurement.Costs == nil ||
		out.Items[0].Measurement.Tokens != nil {
		t.Fatalf("measurement=%+v", out.Items[0].Measurement)
	}
}

// 分项与总量冲突的回执只在逐对象验权通过后拒绝，不可见时不得反序列化。
func TestUsageMeasurementConflictAfterVisibility(t *testing.T) {
	fact := measurementFact(t, "inv-1", "CONFIRMED",
		`{"input_tokens":"120","output_tokens":"0","total_tokens":"0"}`, "CONFIRMED",
		`[{"currency":"CNY","confirmed_amount":"0","estimated_amount":null}]`)
	reader := &projReaderFake{items: []UsageFact{fact}}
	for _, tc := range []struct {
		name  string
		allow bool
		want  int
	}{
		{"invisible skips decode", false, specconst.CodeNotFound},
		{"visible rejects conflict", true, specconst.CodeInternal},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := CollectUsage(context.Background(),
				&projRevisionFake{revisions: []string{"rev-1"}},
				&projVisibilityFake{allow: map[string]bool{"inv-1": tc.allow}}, reader,
				usageCaller(), projQuery(), "", 0)
			if projCode(err) != tc.want || len(out.Items) != 0 {
				t.Fatalf("err=%v items=%d want=%d", err, len(out.Items), tc.want)
			}
		})
	}
}

func ptr(text string) *string { return &text }
