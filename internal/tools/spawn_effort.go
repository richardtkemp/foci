package tools

import (
	"fmt"
	"slices"
	"strings"
)

// A spawn's effort level (#3317): the caller of spawn may name the effort the
// spawn's model runs at. It is checked when the spawn is asked for, against
// what the backend the spawn runs on says the model takes, so a level the
// model cannot take is an error then, never a silent default.

// SpawnEffortLevels is what an agent's backend says about the effort levels
// one model takes (SpawnDeps.EffortLevels).
type SpawnEffortLevels struct {
	// Unsupported, when set, says why the backend takes no effort level at
	// all (opencode). The other fields are then unused.
	Unsupported string
	// Known reports that the backend's model catalogue lists the model;
	// Levels are then the levels it takes (none: it takes no effort level).
	Known  bool
	Levels []string
	// Any is every level some model of the backend takes: the check for a
	// model the catalogue does not list (an alias such as "haiku", which the
	// backend resolves itself). Empty = fallbackEffortLevels.
	Any []string
}

// fallbackEffortLevels are the levels checked for a model the catalogue does
// not list when the catalogue lists none at all (a cold cache): Claude Code's
// --effort levels (claude --help, 2.1.325).
var fallbackEffortLevels = []string{"low", "medium", "high", "xhigh", "max"}

// spawnEffortDoc is the effort parameter's doc (#3317).
const spawnEffortDoc = "Effort level the spawn's model runs at, e.g. 'low', 'medium', 'high', 'xhigh', 'max': the levels the model takes. Empty = the model's default. A level the model does not take is refused. Not for clone (a fork runs at your session's effort)."

// checkSpawnEffort checks effort for a spawn of mode that host runs on model
// ("" = the default model of the mode, as directModel resolves it for owner),
// and returns the level to launch with ("" = the model's default) and a note
// for the caller when the level could not be checked against the model.
func (s *Spawner) checkSpawnEffort(host *Spawner, mode, model, owner, effort string) (level, note string, err error) {
	level = strings.ToLower(strings.TrimSpace(effort))
	if level == "" {
		return "", "", nil
	}
	if mode == spawnModeClone {
		return "", "", fmt.Errorf("effort: a clone runs at your session's effort (it is a fork of this session); leave effort unset")
	}
	if host.deps.EffortLevels == nil {
		return "", "", fmt.Errorf("effort: %s's backend has no effort setting; leave effort unset", host.deps.AgentID)
	}
	resolved := host.directModel(mode, model, owner)
	info := host.deps.EffortLevels(resolved)
	if info.Unsupported != "" {
		return "", "", fmt.Errorf("effort: %s; leave effort unset", info.Unsupported)
	}
	shown := resolved
	if shown == "" {
		shown = "the default model"
	}
	if info.Known {
		if len(info.Levels) == 0 {
			return "", "", fmt.Errorf("effort: model %s takes no effort level; leave effort unset", shown)
		}
		if !slices.Contains(info.Levels, level) {
			return "", "", fmt.Errorf("effort: model %s does not take %q (it takes %s)", shown, level, strings.Join(info.Levels, ", "))
		}
		return level, "", nil
	}
	known := info.Any
	if len(known) == 0 {
		known = fallbackEffortLevels
	}
	if !slices.Contains(known, level) {
		return "", "", fmt.Errorf("effort: %q is not an effort level (the levels are %s)", level, strings.Join(known, ", "))
	}
	return level, fmt.Sprintf("\n\n(effort %s applied; could not confirm model %s supports it: the model is not in the backend's model catalogue, e.g. an alias)", level, shown), nil
}
