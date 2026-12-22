package config

import (
	"testing"
	"time"
)

// TestUsageResetWarnBefore (#3519): unset is 48 hours, 0 or less is never.
func TestUsageResetWarnBefore(t *testing.T) {
	h := func(n int) *int { return &n }
	for _, c := range []struct {
		in   *int
		want time.Duration
	}{{nil, 48 * time.Hour}, {h(0), 0}, {h(-1), 0}, {h(12), 12 * time.Hour}} {
		if got := resolveNotify(NotifyConfig{UsageResetWarnHours: c.in}).UsageResetWarn; got != c.want {
			t.Errorf("%v: %v, want %v", c.in, got, c.want)
		}
	}
}
