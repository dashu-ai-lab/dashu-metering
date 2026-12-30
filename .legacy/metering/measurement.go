package metering

// TokenMeasurement 保存已验证的 Token 分项，指针区分缺失证据和实际零值。
// 缓存及推理计数可能是输入/输出子集，不参与总量推算。
type TokenMeasurement struct {
	Input     *int64 `json:"input_tokens,string"`
	Output    *int64 `json:"output_tokens,string"`
	Total     *int64 `json:"total_tokens,string"`
	Cached    *int64 `json:"cached_input_tokens,string"`
	Reasoning *int64 `json:"reasoning_tokens,string"`
}

// UsageMeasurement 只保存计量元数据，不保存模型输入输出正文。
// 金额不能由预算单位推断；现金成本需独立的已确认币种和报价证据。
type UsageMeasurement struct {
	TokenState   string            `json:"token_state"`
	Tokens       *TokenMeasurement `json:"tokens"`
	LatencyMS    *int64            `json:"latency_ms"`
	ResultStatus string            `json:"result_status"`
}

// 保存已有账本计量字段并附加可选的可信分项。历史记录无需迁移重写。
type settlementRecord struct {
	Settlement
	Measurement *UsageMeasurement `json:"measurement,omitempty"`
}

// 将验真的供应商计量投影为持久事实，不接受请求方提供的费用或推算总量。
func measurementFromVerified(o OriginalPricing, u VerifiedConsumption) (*UsageMeasurement, error) {
	if (o.LogicalModel == "") == (o.Tool == "") {
		return nil, Conflict
	}
	result := u.ResultStatus
	if result == "" {
		result = "UNKNOWN"
	}
	m := &UsageMeasurement{TokenState: "NOT_APPLICABLE", LatencyMS: u.LatencyMS, ResultStatus: result}
	if o.LogicalModel != "" {
		m.TokenState = "PARTIAL"
		m.Tokens = &TokenMeasurement{
			Input: &u.InputTokens, Output: &u.OutputTokens, Total: u.TotalTokens,
			Cached: u.CachedInputTokens, Reasoning: u.ReasoningTokens,
		}
		// 仅终态零使用证明允许直接表达为零；一般回执没有总量时仍留空。
		if u.ZeroUse && u.TotalTokens == nil {
			zero := int64(0)
			m.Tokens.Total = &zero
		}
		if m.Tokens.Total != nil {
			m.TokenState = "CONFIRMED"
		}
	} else if u.TotalTokens != nil || u.CachedInputTokens != nil || u.ReasoningTokens != nil {
		return nil, Conflict
	}
	if err := m.validate(u.ZeroUse); err != nil {
		return nil, err
	}
	return m, nil
}

// 校验可选计数和状态；不要求缓存、推理计数可加，也不推断厂商口径。
func (m UsageMeasurement) validate(zeroUse bool) error {
	switch m.ResultStatus {
	case "SUCCESS", "FAILED", "CANCELED", "UNKNOWN":
	default:
		return Conflict
	}
	if m.LatencyMS != nil && *m.LatencyMS < 0 {
		return Conflict
	}
	switch m.TokenState {
	case "NOT_APPLICABLE":
		if m.Tokens != nil {
			return Conflict
		}
		return nil
	case "CONFIRMED", "PARTIAL":
		if m.Tokens == nil || m.Tokens.Input == nil || m.Tokens.Output == nil ||
			(m.TokenState == "CONFIRMED") != (m.Tokens.Total != nil) {
			return Conflict
		}
	default:
		return Conflict
	}
	// 可选分项必须独立验证，任何已确认负数或非零零使用证据均拒绝结算。
	counts := []*int64{m.Tokens.Input, m.Tokens.Output, m.Tokens.Total, m.Tokens.Cached, m.Tokens.Reasoning}
	for _, value := range counts {
		if value != nil && (*value < 0 || (zeroUse && *value != 0)) {
			return Conflict
		}
	}
	return nil
}
