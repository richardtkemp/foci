package configcheck

import (
	"os"

	"foci/internal/config"
	"foci/internal/execguard"
)

// ApplySubstitutabilityMode resolves [permissions] substitutability_check
// against this binary and installs the verdict, so every execguard.Live() view
// built afterwards — the startup drop, the built-in report, the match-time veto
// and foci check config's preview — sees the same answer. Call it before the first
// of those. When the check ends up off, logf gets one line saying why.
func ApplySubstitutabilityMode(cfg *config.Config, logf func(format string, args ...any)) {
	applySubstitutabilityMode(cfg, config.RootInstalled(), logf)
}

func applySubstitutabilityMode(cfg *config.Config, rootInstalled bool, logf func(format string, args ...any)) {
	if m := config.DerefStr(cfg.Permissions.SubstitutabilityCheck); rootInstalled && m != execguard.ModeOn && m != execguard.ModeOff {
		// Root's gateway cannot be replaced, but that is not what auto asks for:
		// agents are still the user, and can rewrite the allowlist (#3597).
		execguard.SetEnforced(false)
		logf("[permissions] executable substitutability check is OFF: agents run as the gateway's user on this Mac, so they could rewrite the allowlist itself. Set [permissions] substitutability_check = \"on\" to enforce it anyway")
		return
	}
	self, err := os.Executable()
	if err != nil {
		self = ""
	}
	on, why := execguard.Resolve(config.DerefStr(cfg.Permissions.SubstitutabilityCheck), self, execguard.Live())
	execguard.SetEnforced(on)
	if !on {
		logf("[permissions] executable substitutability check is OFF: %s", why)
	}
}
