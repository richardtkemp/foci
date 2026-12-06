package delegator

import "testing"

// allowance is a codex allowance of one bucket with a window at each pct.
func allowance(fresh bool, reached string, pcts ...int) *Allowance {
	bk := AllowanceBucket{LimitReached: reached}
	for _, p := range pcts {
		bk.Windows = append(bk.Windows, AllowanceWindow{Percent: p})
	}
	return &Allowance{Fresh: fresh, Buckets: []AllowanceBucket{bk}}
}

func TestUsageInfoAvailable(t *testing.T) {
	win := func(pct int) UsageWindow { return UsageWindow{Percent: pct, Reported: true} }
	cases := []struct {
		name string
		info *UsageInfo
		want bool
	}{
		{"both under", &UsageInfo{RateLimitsAvailable: true, FiveHour: win(10), SevenDay: win(97)}, true},
		{"five hour at threshold", &UsageInfo{RateLimitsAvailable: true, FiveHour: win(98), SevenDay: win(10)}, false},
		{"weekly reached", &UsageInfo{RateLimitsAvailable: true, FiveHour: win(1), SevenDay: win(100)}, false},
		{"one reported, under", &UsageInfo{RateLimitsAvailable: true, FiveHour: win(5)}, true},
		{"none reported", &UsageInfo{RateLimitsAvailable: true}, false},
		{"rate limits not available", &UsageInfo{FiveHour: win(1), SevenDay: win(1)}, false},
		{"codex allowance, no windows", &UsageInfo{RateLimitsAvailable: true, FiveHour: win(1), Allowance: &Allowance{Fresh: true}}, false},
		{"codex fresh, windows under", &UsageInfo{Allowance: allowance(true, "", 10, 97)}, true},
		{"codex fresh, one window at threshold", &UsageInfo{Allowance: allowance(true, "", 98, 10)}, false},
		{"codex fresh, limit reached", &UsageInfo{Allowance: allowance(true, "workspace out of credits", 10, 10)}, false},
		{"codex stale, windows under", &UsageInfo{Allowance: allowance(false, "", 10, 10)}, false},
		{"nil", nil, false},
	}
	for _, c := range cases {
		if got := c.info.Available(98); got != c.want {
			t.Errorf("%s: Available(98) = %v, want %v", c.name, got, c.want)
		}
	}
}
