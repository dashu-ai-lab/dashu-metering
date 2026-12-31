package application

import (
	"bytes"
	"encoding/json"
	"math/big"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
	"github.com/dashu-ai-lab/dashu-metering/internal/platform/specconst"
)

// 测量分项状态与结果状态登记取值；成本侧不输出 M-07 未会签的 PARTIAL。
const (
	UsageTokenConfirmed = "CONFIRMED"
	UsageTokenPartial   = "PARTIAL"
	UsageTokenUnknown   = "UNKNOWN"
	UsageCostConfirmed  = "CONFIRMED"
	UsageCostEstimated  = "ESTIMATED"
	UsageCostUnknown    = "UNKNOWN"
	UsageNotApplicable  = "NOT_APPLICABLE"
	usageResultUnknown  = "UNKNOWN"
	usageCurrencyLength = 3
	usageCostFieldCount = 3
)

var (
	usageTokenStates = map[string]bool{UsageTokenConfirmed: true, UsageTokenPartial: true,
		UsageTokenUnknown: true, UsageNotApplicable: true}
	usageCostStates = map[string]bool{UsageCostConfirmed: true, UsageCostEstimated: true,
		UsageCostUnknown: true, UsageNotApplicable: true}
	usageResultStates = map[string]bool{"SUCCESS": true, "FAILED": true,
		"CANCELED": true, usageResultUnknown: true}
	usageMeasurementKeys = map[string]bool{"result_status": true, "token_state": true,
		"cost_state": true, "tokens": true, "costs": true}
	usageTokenKeys = map[string]bool{"input_tokens": true, "output_tokens": true,
		"total_tokens": true, "cached_input_tokens": true, "reasoning_tokens": true}
	usageCostKeys = map[string]bool{"currency": true, "confirmed_amount": true,
		"estimated_amount": true}
)

// UsageTokenFacts 是已验真的 Token 分项；nil 表示证据缺失，不填零、不推算总量。
type UsageTokenFacts struct {
	InputTokens, OutputTokens, TotalTokens *string
	CachedInputTokens, ReasoningTokens     *string
}

// UsageCostFacts 是单币种的确认与估算金额；确认后不再并入同币种估算。
type UsageCostFacts struct {
	Currency                         string
	ConfirmedAmount, EstimatedAmount *string
}

// UsageMeasurement 是已验权后才允许解码的测量状态与分项，不含账本或供应商正文。
type UsageMeasurement struct {
	ResultStatus string
	TokenState   string
	CostState    string
	Tokens       *UsageTokenFacts
	Costs        []UsageCostFacts
}

// usageMeasurementWire 用原始载荷区分显式 null、缺失与未知字段。
type usageMeasurementWire struct {
	ResultStatus string          `json:"result_status"`
	TokenState   string          `json:"token_state"`
	CostState    string          `json:"cost_state"`
	Tokens       json.RawMessage `json:"tokens"`
	Costs        json.RawMessage `json:"costs"`
}

// DecodeUsageMeasurement 只在对象验权后调用；空载荷表示证据缺失而非零值分项。
func DecodeUsageMeasurement(raw []byte) (UsageMeasurement, error) {
	if len(raw) == 0 {
		return UsageMeasurement{ResultStatus: usageResultUnknown,
			TokenState: UsageTokenUnknown, CostState: UsageCostUnknown,
			Costs: []UsageCostFacts{}}, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return UsageMeasurement{}, specconst.Fail(specconst.CodeInternal, "用量事实不自洽", err)
	}
	if fields == nil || !usageKeysValid(fields, usageMeasurementKeys) ||
		!usageStatesPresent(fields) {
		return UsageMeasurement{}, ErrUsageFactInconsistent
	}
	var wire usageMeasurementWire
	if err := json.Unmarshal(raw, &wire); err != nil {
		return UsageMeasurement{}, specconst.Fail(specconst.CodeInternal, "用量事实不自洽", err)
	}
	out := UsageMeasurement{ResultStatus: wire.ResultStatus,
		TokenState: wire.TokenState, CostState: wire.CostState}
	tokens, err := decodeUsageTokens(wire.Tokens)
	if err != nil {
		return UsageMeasurement{}, err
	}
	costs, err := decodeUsageCosts(wire.Costs)
	if err != nil {
		return UsageMeasurement{}, err
	}
	out.Tokens, out.Costs = tokens, costs
	if !usageMeasurementValid(out) {
		return UsageMeasurement{}, ErrUsageFactInconsistent
	}
	return out, nil
}

// usageKeysValid 拒绝未知字段，避免把旧版或供应商正文当成本域分项。
func usageKeysValid(fields map[string]json.RawMessage, allowed map[string]bool) bool {
	for key := range fields {
		if !allowed[key] {
			return false
		}
	}
	return true
}

// usageStatesPresent 要求三个状态字段显式给出，未知不得由缺省值反推。
func usageStatesPresent(fields map[string]json.RawMessage) bool {
	for _, key := range []string{"result_status", "token_state", "cost_state"} {
		if _, ok := fields[key]; !ok {
			return false
		}
	}
	return true
}

// decodeUsageTokens 逐项校验非负整数十进制字符串；null 或缺省保留为 nil。
func decodeUsageTokens(raw json.RawMessage) (*UsageTokenFacts, error) {
	if usageNull(raw) {
		return nil, nil
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil || fields == nil ||
		!usageKeysValid(fields, usageTokenKeys) {
		return nil, ErrUsageFactInconsistent
	}
	out := &UsageTokenFacts{}
	targets := map[string]**string{"input_tokens": &out.InputTokens,
		"output_tokens": &out.OutputTokens, "total_tokens": &out.TotalTokens,
		"cached_input_tokens": &out.CachedInputTokens,
		"reasoning_tokens":    &out.ReasoningTokens}
	for key, value := range fields {
		text, err := usageNullableDecimal(value, true)
		if err != nil {
			return nil, err
		}
		*targets[key] = text
	}
	return out, nil
}

// decodeUsageCosts 按 ISO 4217 三字母币种去重，金额按非负定点十进制校验。
func decodeUsageCosts(raw json.RawMessage) ([]UsageCostFacts, error) {
	out := []UsageCostFacts{}
	if usageNull(raw) {
		return out, nil
	}
	var rows []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil || rows == nil {
		return nil, ErrUsageFactInconsistent
	}
	seen := make(map[string]bool, len(rows))
	for _, row := range rows {
		if len(row) != usageCostFieldCount || !usageKeysValid(row, usageCostKeys) {
			return nil, ErrUsageFactInconsistent
		}
		var currency string
		if err := json.Unmarshal(row["currency"], &currency); err != nil ||
			!usageCurrencyValid(currency) || seen[currency] {
			return nil, ErrUsageFactInconsistent
		}
		seen[currency] = true
		confirmed, err := usageNullableDecimal(row["confirmed_amount"], false)
		if err != nil {
			return nil, err
		}
		estimated, err := usageNullableDecimal(row["estimated_amount"], false)
		if err != nil {
			return nil, err
		}
		out = append(out, UsageCostFacts{Currency: currency,
			ConfirmedAmount: confirmed, EstimatedAmount: estimated})
	}
	return out, nil
}

// usageNull 把显式 null 与字段缺省等同为缺证据，不把 "0" 当未知。
func usageNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// usageNullableDecimal 校验字符串形态并复用 domain 的定点解析，拒绝科学计数与负值。
func usageNullableDecimal(raw json.RawMessage, integer bool) (*string, error) {
	if usageNull(raw) {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, ErrUsageFactInconsistent
	}
	if !usageDecimalText(text, integer) {
		return nil, ErrUsageFactInconsistent
	}
	if _, err := domain.FixedDecimal(text); err != nil {
		return nil, ErrUsageFactInconsistent
	}
	return &text, nil
}

// usageDecimalText 只接受纯十进制字符串；integer 为真时不含小数点。
func usageDecimalText(text string, integer bool) bool {
	if text == "" {
		return false
	}
	digits, dot := 0, false
	for _, char := range text {
		if char >= '0' && char <= '9' {
			digits++
			continue
		}
		if char == '.' && !integer && !dot && digits > 0 {
			dot = true
			continue
		}
		return false
	}
	return digits > 0 && text[len(text)-1] != '.'
}

// usageCurrencyValid 只接受 ISO 4217 三字母大写代码，不推断预算单位。
func usageCurrencyValid(currency string) bool {
	if len(currency) != usageCurrencyLength {
		return false
	}
	for _, char := range currency {
		if char < 'A' || char > 'Z' {
			return false
		}
	}
	return true
}

// usageMeasurementValid 同时校验登记枚举、状态与分项／总量／币种的不变量。
func usageMeasurementValid(out UsageMeasurement) bool {
	return usageTokenStates[out.TokenState] && usageCostStates[out.CostState] &&
		usageResultStates[out.ResultStatus] &&
		usageTokenStateValid(out.TokenState, out.Tokens) &&
		usageCostStateValid(out.CostState, out.Costs)
}

// usageTokenStateValid 落实 CONFIRMED ⇔ Total，并拒绝 NOT_APPLICABLE 携带分项。
func usageTokenStateValid(state string, tokens *UsageTokenFacts) bool {
	switch state {
	case UsageTokenConfirmed:
		return tokens != nil && tokens.InputTokens != nil && tokens.OutputTokens != nil &&
			tokens.TotalTokens != nil && usageTokenSumValid(tokens)
	case UsageTokenPartial:
		return tokens != nil && tokens.TotalTokens == nil &&
			!usageTokenFactsEmpty(tokens) && usageTokenSubsetValid(tokens)
	case UsageTokenUnknown, UsageNotApplicable:
		return usageTokenFactsEmpty(tokens)
	default:
		return false
	}
}

// usageTokenSumValid 只按输入＋输出核对总量；缓存／推理是子集，不重复并入。
func usageTokenSumValid(tokens *UsageTokenFacts) bool {
	input, okInput := usageTokenRat(tokens.InputTokens)
	output, okOutput := usageTokenRat(tokens.OutputTokens)
	total, okTotal := usageTokenRat(tokens.TotalTokens)
	if !okInput || !okOutput || !okTotal {
		return false
	}
	return new(big.Rat).Add(input, output).Cmp(total) == 0 &&
		usageTokenSubsetValid(tokens)
}

// usageTokenSubsetValid 拒绝缓存／推理子项超过对应核心分项的分项与总量冲突。
func usageTokenSubsetValid(tokens *UsageTokenFacts) bool {
	if tokens.CachedInputTokens != nil && tokens.InputTokens != nil {
		cached, okCached := usageTokenRat(tokens.CachedInputTokens)
		input, okInput := usageTokenRat(tokens.InputTokens)
		if !okCached || !okInput || cached.Cmp(input) > 0 {
			return false
		}
	}
	if tokens.ReasoningTokens != nil && tokens.OutputTokens != nil {
		reasoning, okReasoning := usageTokenRat(tokens.ReasoningTokens)
		output, okOutput := usageTokenRat(tokens.OutputTokens)
		if !okReasoning || !okOutput || reasoning.Cmp(output) > 0 {
			return false
		}
	}
	return true
}

func usageTokenRat(text *string) (*big.Rat, bool) {
	if text == nil {
		return nil, false
	}
	value, err := domain.FixedDecimal(*text)
	return value, err == nil && value.IsInt()
}

// usageTokenFactsEmpty 把全 null 分项视为无证据，不把零值当证据缺失。
func usageTokenFactsEmpty(tokens *UsageTokenFacts) bool {
	return tokens == nil || (tokens.InputTokens == nil && tokens.OutputTokens == nil &&
		tokens.TotalTokens == nil && tokens.CachedInputTokens == nil &&
		tokens.ReasoningTokens == nil)
}

// usageCostStateValid 保证 UNKNOWN 且 costs:[] 不被解释为零成本。
func usageCostStateValid(state string, costs []UsageCostFacts) bool {
	confirmed, estimated := false, false
	for _, cost := range costs {
		confirmed = confirmed || cost.ConfirmedAmount != nil
		estimated = estimated || cost.EstimatedAmount != nil
	}
	switch state {
	case UsageCostConfirmed:
		return confirmed && !estimated
	case UsageCostEstimated:
		return estimated && !confirmed
	case UsageCostUnknown:
		return !confirmed && !estimated
	case UsageNotApplicable:
		return len(costs) == 0
	default:
		return false
	}
}
