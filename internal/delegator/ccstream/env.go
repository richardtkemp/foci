package ccstream

import (
	"os"
	"strings"

	"foci/internal/ccaccount"
	"foci/internal/procx"
)

// bashMaxTimeoutMS raises the ceiling the CC model may request for a single
// foreground Bash tool call, from CC's built-in 600000 ms (10 min) to 20
// minutes. It is a CEILING, not a default: BASH_DEFAULT_TIMEOUT_MS is
// deliberately left alone, so a Bash call that doesn't ask for a longer
// timeout still gets CC's 120000 ms default and nothing gets slower.
//
// Why we need the higher ceiling: a CC *subagent* is never woken by a
// background-task completion notification (open upstream bug,
// anthropics/claude-code #78782 / #77578 / #76594). A subagent therefore has
// to finish long work inside ONE foreground Bash call, and the 10-minute
// ceiling makes that impossible for slow builds/tests — forcing a parent
// agent to poll and poke the subagent instead of letting it run independently.
//
// Kept as a constant rather than a [cc_backend] config field on purpose:
//   - it costs nothing when unused (raising a ceiling changes no default), so
//     there is no trade-off for an operator to tune;
//   - it is a workaround pinned to a specific upstream bug — when that bug is
//     fixed the right move is to delete this, not to retune it;
//   - an escape hatch already exists without new config surface: buildEnv
//     applies StartOptions.Env last, so a per-agent
//     [agents.backend_config] env = { BASH_MAX_TIMEOUT_MS = "…" } overrides
//     it. That is exactly how CLAUDE_CODE_EMIT_SESSION_STATE_EVENTS is
//     handled.
//
// See https://code.claude.com/docs/en/env-vars.
const bashMaxTimeoutMS = "1200000"

// ccMaxRetries is CC's API retry budget (CLAUDE_CODE_MAX_RETRIES), raised
// from CC's default 10 to 15 so a subagent rides out a longer 529 Overloaded
// spell instead of dying with "API Error: 529 Overloaded" and leaving the
// orchestrating agent to resume it by hand (#2186).
//
// Verified against the CC 2.1.289 binary, not docs:
//   - backoff is 500ms doubling, capped at 32s, plus 0-25% jitter, so 10
//     retries wait ~160-200s and 15 wait ~320-400s;
//   - a subagent's query source ("agent:*") is treated as foreground, so its
//     529s are retried under this same budget (only true background sources
//     drop a 529 immediately);
//   - 15 is the ceiling CC honours: a higher value is clamped to 15 with a
//     warning unless CLAUDE_CODE_RETRY_WATCHDOG is set.
//
// With ccRetryWatchdog set (below), this cap no longer applies to 529 and
// 429; it still bounds the other retryable errors.
//
// The budget covers every retryable error (5xx, 408/409, connection drops),
// not only 529; all of those are transient, and a 529-rejected request costs no
// tokens. Non-retryable errors still fail at once. Same constant-not-config
// reasoning as bashMaxTimeoutMS: a per-agent backend_config.env overrides it.
const ccMaxRetries = "15"

// ccRetryWatchdog sets CLAUDE_CODE_RETRY_WATCHDOG, which makes CC retry 529
// Overloaded and 429 with no attempt cap: each wait is up to 5 min, and a
// quota 429 waits up to 6 h for the reset (constants read from the CC 2.1.289
// binary; Anthropic's own remote runner sets it too). Dick 2026-10-05 chose
// this over a bounded budget: an agent waits out an overload or a used-up
// plan silently instead of dying and needing a manual resume. The trade-off
// is accepted: total retry time is unbounded, so a long outage shows as a
// slow turn, not an error. A per-agent backend_config.env can set it to "".
const ccRetryWatchdog = "1"

// autoCompactWindowEnv is Claude Code's environment override of its
// auto-compact window (the window it compacts against, ~33K under it).
const autoCompactWindowEnv = "CLAUDE_CODE_AUTO_COMPACT_WINDOW"

// autoCompactWindowCeiling is the auto-compact window foci gives every CC
// process: above any model's window, so CC clamps it to the model's own
// window and compacts only near the real limit, never before foci's own
// threshold (Dick 2026-12-03, #3350: foci overrides CC's lower window).
//
// Why the environment, not settings.json: measured on CC 2.1.325 with
// get_context_usage (throwaway config dir, #3350), the variable beats every
// settings source: a project .claude/settings.json modelSettings
// autoCompactWindow of 600000 and a --settings value both lose to it
// (autocompactSource "env"). A value written into the account's settings.json
// loses to a project or local settings file and to this variable, and would
// have to name every model a session may switch to. CC clamps the value to
// the model's window (10M gives 1M on opus-5-5 and 200K on sonnet-4-5, and
// a set_model to opus-5-5 mid-session gets 1M) and prints no warning.
//
// A per-agent backend_config.env that sets the variable keeps its value
// (applied after this default); CC's reported window is then treated as
// reduced (GetContextWindow).
const autoCompactWindowCeiling = "10000000"

// buildEnv assembles the environment for the `claude` subprocess: the
// OPERATOR population (procx.Env — the daemon's env overlaid with the
// operator's captured shell env, never the daemon's mutated global), then
// foci's CC-specific defaults, then the
// per-session extras from StartOptions.Env (BASH_ENV / FOCI_SOCK from the
// exec bridge, FOCI_SESSION_KEY, and any per-agent backend_config.env).
//
// Order matters — later entries win in execve — so every foci default here is
// placed BEFORE extra, keeping per-agent backend_config.env authoritative.
//
// This lives in ccstream (not in DelegatedManager's shared per-session env)
// precisely so the CC-only vars reach ONLY the Claude Code subprocess: the
// opencode, codex and api backends build their environments in their own
// packages and never see these.
func buildEnv(extra, hookRules map[string]string) []string {
	env := procx.Env(procx.Operator)

	// Turn completion is keyed to CC's session_state_changed running/idle SDK
	// events (see OnSystem / onSessionIdle) — opt-in in CC, so the backend
	// enables them itself. A per-agent backend_config.env can override for
	// debugging (the backend then falls back to complete-on-result with a
	// Warnf).
	env = append(env, "CLAUDE_CODE_EMIT_SESSION_STATE_EVENTS=1")

	// Raise (only) the max Bash timeout the model may request per call.
	env = append(env, "BASH_MAX_TIMEOUT_MS="+bashMaxTimeoutMS)

	// Longer bounded retry window for 529 Overloaded (and other transient
	// API errors), main thread and subagents alike.
	env = append(env, "CLAUDE_CODE_MAX_RETRIES="+ccMaxRetries)
	// Uncapped retry of 529/429 (see ccRetryWatchdog).
	env = append(env, "CLAUDE_CODE_RETRY_WATCHDOG="+ccRetryWatchdog)

	// CC's "the user hasn't heard from you in a while" reminder does not fit
	// foci: text before a tool call may not reach the user, and spawned and
	// background sessions have no user (Dick 2026-11-07, #2908). Undocumented.
	env = append(env, "CLAUDE_CODE_SILENT_TURN_REMINDER=0")

	// CC must not auto-compact a session before foci's own threshold
	// (#3350): give it a window above every model's, which it clamps to the
	// model's own.
	env = append(env, autoCompactWindowEnv+"="+autoCompactWindowCeiling)

	// The Bash tool must run bash: foci's foci_* shell functions reach it
	// through BASH_ENV, which only bash reads. CC runs the Bash tool in the
	// user's login shell ($SHELL) unless CLAUDE_CODE_SHELL names one, and on
	// macOS $SHELL is zsh — measured on the work Mac, every foci_* call failed
	// with "(eval):1: command not found". An operator env or a per-agent
	// backend_config.env that sets CLAUDE_CODE_SHELL keeps its value.
	if sh := claudeCodeShell(env); sh != "" {
		env = append(env, "CLAUDE_CODE_SHELL="+sh)
	}
	// SHLVL must be present for CC's Bash tool to see BASH_ENV's functions on
	// macOS. launchd starts foci with no SHLVL (a shell-launched process always
	// has one), and with it absent every foci_* call fails "command not found"
	// under both /bin/bash 3.2 and Homebrew bash 5; adding SHLVL=1 to the
	// otherwise identical environment fixes it (measured on the work Mac,
	// CC 2.1.310, 2026-10-24, by replaying foci's exact CC environment). The
	// Linux CC processes run without SHLVL and are unaffected; setting it when
	// absent is what any shell would have done, so it is harmless there.
	if !envHas(env, "SHLVL") {
		env = append(env, "SHLVL=1")
	}

	for k, v := range extra {
		env = append(env, k+"="+v)
	}
	// An agent with its own CLAUDE_CONFIG_DIR gets its own login: the
	// gateway's forced empty CLAUDE_SECURESTORAGE_CONFIG_DIR does not apply
	// to it (#3104 Q12). ccaccount.Env applies the same rule, so the folder
	// and account foci reads are the ones this process uses.
	env = ccaccount.OwnLogin(env, extra)
	// Hook rules come last so no per-agent env can displace them (#2414).
	for k, v := range hookRules {
		env = append(env, k+"="+v)
	}
	return env
}

// claudeCodeShell returns the bash CLAUDE_CODE_SHELL should name, or "" when
// env already sets it or no bash resolves. It resolves bash on the OPERATOR
// PATH, the PATH the CC subprocess and its tool shells search.
func claudeCodeShell(env []string) string {
	if envHas(env, "CLAUDE_CODE_SHELL") {
		return ""
	}
	p, err := lookBash()
	if err != nil {
		return ""
	}
	return p
}

// lookBash is overridable for tests.
var lookBash = func() (string, error) {
	p, err := procx.LookPath(procx.Operator, "bash")
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(p); err != nil {
		return "", err
	}
	return p, nil
}

// envHas reports whether a KEY=VALUE list sets key.
func envHas(env []string, key string) bool {
	prefix := key + "="
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

// envLast returns the value execve's last KEY= entry in env gives key (later
// entries win, as buildEnv relies on), and whether any entry sets it.
func envLast(env []string, key string) (string, bool) {
	prefix := key + "="
	val, ok := "", false
	for _, kv := range env {
		if v, found := strings.CutPrefix(kv, prefix); found {
			val, ok = v, true
		}
	}
	return val, ok
}
