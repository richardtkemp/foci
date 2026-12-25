package config

import (
	"strings"
	"testing"
	"time"
)

// TestResolveContextWindowReport (#3540): unset keeps 24h/30s, a ttl of 0
// stays 0 (reuse off), and an agent value overrides the global one.
func TestResolveContextWindowReport(t *testing.T) {
	for _, tc := range []struct {
		name          string
		global, agent CompactionConfig
		ttl, timeout  time.Duration
	}{
		{"unset", CompactionConfig{}, CompactionConfig{}, 24 * time.Hour, 30 * time.Second},
		{"ttl 0", CompactionConfig{ContextWindowTTL: Ptr("0")}, CompactionConfig{}, 0, 30 * time.Second},
		{"agent wins",
			CompactionConfig{ContextWindowTTL: Ptr("2h"), ContextWindowTimeout: Ptr("10s")},
			CompactionConfig{ContextWindowTTL: Ptr("1h")}, time.Hour, 10 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := resolveCompaction(Merge(tc.agent, tc.global))
			if got.ContextWindowTTL != tc.ttl || got.ContextWindowTimeout != tc.timeout {
				t.Errorf("ttl %v timeout %v, want %v %v", got.ContextWindowTTL, got.ContextWindowTimeout, tc.ttl, tc.timeout)
			}
		})
	}
}

func TestValidateContextWindowReport(t *testing.T) {
	for _, tc := range []struct {
		c       CompactionConfig
		wantErr string
	}{
		{CompactionConfig{ContextWindowTTL: Ptr("0"), ContextWindowTimeout: Ptr("1m")}, ""},
		{CompactionConfig{ContextWindowTTL: Ptr("-1h")}, "context_window_ttl"},
		{CompactionConfig{ContextWindowTimeout: Ptr("0s")}, "context_window_timeout"},
	} {
		err := validateQuietCompaction("[sessions]", tc.c)
		if (err == nil) != (tc.wantErr == "") || (err != nil && !strings.Contains(err.Error(), tc.wantErr)) {
			t.Errorf("got %v, want error containing %q", err, tc.wantErr)
		}
	}
}
