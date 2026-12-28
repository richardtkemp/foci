package modelinfo

import (
	"math"
	"testing"
	"time"
)

// codex used gpt-6.3-astra on 2026-12-28 before models.jsonl had a row for it,
// so its calls were booked with a NULL cost (foci_todo #3576).
func TestGPT63AstraRates(t *testing.T) {
	at := time.Date(2026, 12, 28, 23, 17, 33, 0, time.UTC)
	for _, tc := range []struct {
		id     string
		prompt int
		want   map[Class]float64
	}{
		{"codex/gpt-6.3-astra", 272_000, map[Class]float64{ClassInput: 8, ClassOutput: 40, ClassCacheRead: 0.4, ClassCacheWrite: 10}},
		{"codex/gpt-6.3-astra", 272_001, map[Class]float64{ClassInput: 16, ClassOutput: 60, ClassCacheRead: 0.8, ClassCacheWrite: 20}},
		{"gpt-6.3-astra:batch", 272_000, map[Class]float64{ClassInput: 4, ClassOutput: 20, ClassCacheRead: 0.2, ClassCacheWrite: 5}},
	} {
		for class, want := range tc.want {
			usd, priced := CostAsOfPrompt(tc.id, at, Tokens{class: 1_000_000}, tc.prompt)
			if !priced || math.Abs(usd-want) > 1e-9 {
				t.Errorf("%s prompt %d: 1M %s = $%v (priced=%v), want $%v", tc.id, tc.prompt, class, usd, priced, want)
			}
		}
	}
}
