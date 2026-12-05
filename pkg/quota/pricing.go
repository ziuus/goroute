package quota

import "strings"

// EstimateCost prices a completion with the ledger's model table. The provider
// prefix of a routed model name is ignored. ok is false when no price row
// matches, which callers report as an unpriced request rather than a zero.
func EstimateCost(model string, promptTokens, completionTokens int) (usd float64, ok bool) {
	name := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(name, "/"); i >= 0 && i < len(name)-1 {
		name = name[i+1:]
	}
	pricing, matched := DefaultPricing[name]
	if !matched {
		longest := ""
		for candidate := range DefaultPricing {
			if strings.Contains(name, candidate) && len(candidate) > len(longest) {
				longest = candidate
			}
		}
		if longest == "" {
			return 0, false
		}
		pricing = DefaultPricing[longest]
	}
	return float64(promptTokens)*pricing.PromptPer1M/1e6 +
		float64(completionTokens)*pricing.CompletionPer1M/1e6, true
}
