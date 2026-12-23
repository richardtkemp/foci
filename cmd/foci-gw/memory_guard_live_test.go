package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"foci/internal/config"
	"foci/internal/resources"
)

// TestMemoryGuardSettingsApplyLive: every [resources] memory guard setting
// has a live applier once the guard is set up, also when it starts disabled,
// and reaches the guard's config (#3525).
func TestMemoryGuardSettingsApplyLive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "foci.toml")
	if err := os.WriteFile(path, []byte(`
[resources]
memory_guard_enabled = false
memory_guard_interval = "7m"
memory_warn_percent = 51
memory_kill_percent = 61
memory_kill_after = "3m"
memory_kill_min_percent = 12
memory_pressure_threshold = 77
`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadGatewayConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	want := resources.MemoryGuardConfig{Interval: 7 * time.Minute, WarnPercent: 51, KillPercent: 61,
		KillAfter: 3 * time.Minute, KillMinPercent: 12, PressureThreshold: 77}
	if got := memoryGuardConfig(cfg); got != want {
		t.Errorf("memoryGuardConfig = %+v, want %+v", got, want)
	}

	old := gwLiveApply
	gwLiveApply = newLiveApply(path, nil)
	defer func() { gwLiveApply = old }()
	stop := setupMemoryGuard(newAgentRegistry(), &config.Config{}, func() []string { return nil }, context.Background())
	defer stop()
	for _, key := range []string{"memory_guard_enabled", "memory_guard_interval", "memory_warn_percent", "memory_kill_percent",
		"memory_kill_after", "memory_kill_min_percent", "memory_pressure_threshold"} {
		if live, err := gwLiveApply.Apply("resources", key); !live || err != nil {
			t.Errorf("Apply(resources.%s) = (%v, %v), want applied live", key, live, err)
		}
	}
}
