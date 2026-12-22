package modelinfo

import (
	"math"
	"testing"
	"time"
)

// CC 2.1.354 points the opus/sonnet aliases at the 5.6 models (#3506). Each
// needs its own row: without one, a call is family-priced from 5.5 with a
// WARN. Rates are from the Anthropic pricing page, 2026-12-22.
func TestClaude56Rows(t *testing.T) {
	at, _ := time.Parse(time.RFC3339, "2026-12-22T12:00:00Z")
	for _, tc := range []struct {
		model string
		rates map[Class]float64
	}{
		{"claude-opus-5-6", map[Class]float64{ClassInput: 4, ClassOutput: 20, ClassCacheRead: 0.2, ClassCacheWrite5m: 5, ClassCacheWrite1h: 8}},
		{"claude-sonnet-5-6", map[Class]float64{ClassInput: 2, ClassOutput: 10, ClassCacheRead: 0.1, ClassCacheWrite5m: 2.5, ClassCacheWrite1h: 4}},
	} {
		registryMu.RLock()
		_, exact := registryLookup(tc.model)
		registryMu.RUnlock()
		if !exact {
			t.Errorf("%s: no exact row", tc.model)
		}
		if got := ContextWindow(tc.model); got != 1_000_000 {
			t.Errorf("%s: context window %d, want 1000000", tc.model, got)
		}
		for class, want := range tc.rates {
			usd, priced := CostAsOf(tc.model, at, Tokens{class: 1_000_000})
			if !priced || math.Abs(usd-want) > 1e-9 {
				t.Errorf("%s %s: 1M tokens = $%v (priced=%v), want $%v", tc.model, class, usd, priced, want)
			}
		}
	}
}
