package application

import (
	"math/big"
	"sort"

	"github.com/dashu-ai-lab/dashu-metering/internal/domain"
)

// usageDecimalSum 用 big.Rat 精确累加十进制值；seen 区分「无证据」与「证据为零」。
type usageDecimalSum struct {
	value *big.Rat
	seen  bool
}

func (s *usageDecimalSum) add(text *string) {
	if text == nil {
		return
	}
	value, err := domain.FixedDecimal(*text)
	if err != nil {
		return
	}
	if s.value == nil {
		s.value = new(big.Rat)
	}
	s.value.Add(s.value, value)
	s.seen = true
}

// text 输出精确到可表示小数位的定点字符串，不用 float64 或固定 12 位截断。
func (s *usageDecimalSum) text() (*string, bool) {
	if !s.seen {
		return nil, true
	}
	out, ok := domain.DecimalString(s.value)
	if !ok {
		return nil, false
	}
	return &out, true
}

// usageTokenSums 逐分项独立累加；缓存／推理不重复并入总量。
type usageTokenSums struct {
	input, output, total, cached, reasoning usageDecimalSum
}

type usageCostSums struct {
	confirmed, estimated usageDecimalSum
}

// usageAccumulateTokens 只在已验真分项上累加，缺证据的分项保持 null。
func usageAccumulateTokens(sums *usageTokenSums, tokens *UsageTokenFacts) {
	if tokens == nil {
		return
	}
	sums.input.add(tokens.InputTokens)
	sums.output.add(tokens.OutputTokens)
	sums.total.add(tokens.TotalTokens)
	sums.cached.add(tokens.CachedInputTokens)
	sums.reasoning.add(tokens.ReasoningTokens)
}

// usageAccumulateCosts 按币种分列，确认与估算分别累加，不跨币种求和。
func usageAccumulateCosts(costs map[string]*usageCostSums, facts []UsageCostFacts) {
	for _, fact := range facts {
		entry := costs[fact.Currency]
		if entry == nil {
			entry = &usageCostSums{}
			costs[fact.Currency] = entry
		}
		entry.confirmed.add(fact.ConfirmedAmount)
		entry.estimated.add(fact.EstimatedAmount)
	}
}

// usageTokenResult 无任何可信分项时返回 null，不输出全零分项。
func usageTokenResult(sums *usageTokenSums) (*UsageTokenFacts, error) {
	out := &UsageTokenFacts{}
	targets := []struct {
		dst **string
		sum *usageDecimalSum
	}{
		{&out.InputTokens, &sums.input}, {&out.OutputTokens, &sums.output},
		{&out.TotalTokens, &sums.total}, {&out.CachedInputTokens, &sums.cached},
		{&out.ReasoningTokens, &sums.reasoning},
	}
	seen := false
	for _, target := range targets {
		text, ok := target.sum.text()
		if !ok {
			return nil, ErrUsageFactInconsistent
		}
		*target.dst = text
		seen = seen || text != nil
	}
	if !seen {
		return nil, nil
	}
	return out, nil
}

// usageCostResult 按币种升序稳定输出；无货币证据时保持空数组而非零成本。
func usageCostResult(costs map[string]*usageCostSums) ([]UsageCostFacts, error) {
	keys := make([]string, 0, len(costs))
	for key := range costs {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]UsageCostFacts, 0, len(keys))
	for _, key := range keys {
		confirmed, ok := costs[key].confirmed.text()
		if !ok {
			return nil, ErrUsageFactInconsistent
		}
		estimated, ok := costs[key].estimated.text()
		if !ok {
			return nil, ErrUsageFactInconsistent
		}
		out = append(out, UsageCostFacts{Currency: key,
			ConfirmedAmount: confirmed, EstimatedAmount: estimated})
	}
	return out, nil
}
