package configcheck

import (
	"testing"

	"foci/internal/config"
	"foci/internal/execguard"
)

// A gateway that root installed on a Mac cannot be replaced, which is what auto
// looks at, but agents there can still rewrite the allowlist. So auto must stay
// off: else the install would start to ask for approval of every command from
// Homebrew. An explicit "on" still counts.
func TestRootInstalledKeepsAutoOff(t *testing.T) {
	t.Cleanup(func() { execguard.SetEnforced(true) })
	for mode, off := range map[string]bool{"": true, execguard.ModeAuto: true, execguard.ModeOff: true, execguard.ModeOn: false} {
		execguard.SetEnforced(true)
		cfg := &config.Config{}
		cfg.Permissions.SubstitutabilityCheck = &mode
		lines := 0
		applySubstitutabilityMode(cfg, true, func(string, ...any) { lines++ })
		if got := execguard.Live().Off; got != off || (lines == 1) != off {
			t.Errorf("mode %q: off = %v with %d lines, want %v", mode, got, lines, off)
		}
	}
}
