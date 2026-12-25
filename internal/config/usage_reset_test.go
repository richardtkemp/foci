package config

import (
	"strings"
	"testing"
)

// TestUsageResetConfig (#3530): global only (the resets are the
// account's), and a bad duration fails the load.
func TestUsageResetConfig(t *testing.T) {
	f, ok := LookupField("usage_reset.auto_use_before")
	if !ok || f.Default != "2h" {
		t.Fatalf("field = %+v (found %v), want default 2h", f, ok)
	}
	const agent = "[[agents]]\nid = \"a\"\n"
	if _, err := loadTOML(t, "[usage_reset]\nauto_use_before = \"0\"\n\n"+agent); err != nil {
		t.Errorf("0: %v", err)
	}
	if _, err := loadTOML(t, "[usage_reset]\nauto_use_before = \"soon\"\n\n"+agent); err == nil {
		t.Error("a bad duration loaded")
	}
	if _, err := loadTOML(t, agent+"[agents.usage_reset]\nauto_use_before = \"1h\"\n"); err == nil || !strings.Contains(err.Error(), "global only") {
		t.Errorf("agent-level: err %v, want it refused as global only", err)
	}
}
