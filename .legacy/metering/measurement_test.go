package metering

import (
	"encoding/json"
	"errors"
	"testing"
)

// 覆盖回执缺失、零用量、非模型调用及异常分项的独立语义。
func TestVerifiedMeasurement(t *testing.T) {
	zero, total, invalid := int64(0), int64(55), int64(-1)
	model := OriginalPricing{LogicalModel: "model-a"}
	tool := OriginalPricing{Tool: "tool-a"}
	cases := []struct {
		name      string
		original  OriginalPricing
		usage     VerifiedConsumption
		state     string
		wantTotal *int64
		wantErr   error
	}{
		{"missing-total", model, VerifiedConsumption{InputTokens: 42, OutputTokens: 13}, "PARTIAL", nil, nil},
		{"explicit-total", model, VerifiedConsumption{InputTokens: 42, OutputTokens: 13, TotalTokens: &total}, "CONFIRMED", &total, nil},
		{"verified-zero", model, VerifiedConsumption{ZeroUse: true}, "CONFIRMED", &zero, nil},
		{"tool", tool, VerifiedConsumption{ToolCalls: 1}, "NOT_APPLICABLE", nil, nil},
		{"negative", model, VerifiedConsumption{CachedInputTokens: &invalid}, "", nil, Conflict},
		{"zero-conflict", model, VerifiedConsumption{ZeroUse: true, TotalTokens: &total}, "", nil, Conflict},
		{"tool-token-conflict", tool, VerifiedConsumption{TotalTokens: &total}, "", nil, Conflict},
		{"invalid-outcome", model, VerifiedConsumption{ResultStatus: "OK"}, "", nil, Conflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m, err := measurementFromVerified(tc.original, tc.usage)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if m.TokenState != tc.state {
				t.Fatalf("state = %q, want %q", m.TokenState, tc.state)
			}
			if tc.state == "NOT_APPLICABLE" {
				if m.Tokens != nil {
					t.Fatal("tool call has token measurement")
				}
				return
			}
			if tc.wantTotal == nil {
				if m.Tokens.Total != nil {
					t.Fatal("missing total was invented")
				}
			} else if m.Tokens.Total == nil || *m.Tokens.Total != *tc.wantTotal {
				t.Fatal("verified total was lost")
			}
		})
	}
}

// 历史结算命令摘要需保持稳定；旧行不附加伪造的计量分项。
func TestMeasurementJSONCompatibility(t *testing.T) {
	old := TerminalCommand{ActualUnits: 55}
	data, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err = json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if _, exists := fields["Measurement"]; exists {
		t.Fatal("legacy digest changed")
	}
	m, err := measurementFromVerified(OriginalPricing{LogicalModel: "model"}, VerifiedConsumption{InputTokens: 42, OutputTokens: 13})
	if err != nil {
		t.Fatal(err)
	}
	data, err = json.Marshal(settlementRecord{Settlement: Settlement{ActualUnits: 55}, Measurement: m})
	if err != nil {
		t.Fatal(err)
	}
	var out settlementRecord
	if err = json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	if out.ActualUnits != 55 || out.Measurement == nil || *out.Measurement.Tokens.Input != 42 || out.Measurement.Tokens.Total != nil {
		t.Fatal("settlement and measurement failed to round trip")
	}
}
