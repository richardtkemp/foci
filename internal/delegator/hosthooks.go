package delegator

import (
	"time"

	"foci/internal/delegator/pretool"
	"foci/internal/delegator/stoprule"
	"foci/internal/ratelimit"
	"foci/internal/usagehold"
)

// HostHooks are the gateway's callbacks into a delegated backend: what the
// backend reports up (auth failures, rate limits) and the host policy it
// enforces (pretool and stop rules). The gateway builds one set per agent,
// with no backend-specific branching, and hands it to every backend instance
// that declares CapHostHooks (#2154 Phase 3, Dick's Q6). Each backend uses the
// fields its capabilities say it honours and ignores the rest; a nil field
// means "not wired".
type HostHooks struct {
	// OnAuthFailure is fired when the backend's credentials are rejected. The
	// gateway runs the Claude Code re-login on a backend declaring CapRelogin,
	// and logs elsewhere.
	OnAuthFailure func(detail string)

	// OnLoginExpiry reports when the sign-in ends, each time the backend learns
	// the date (#2864). Set only for a backend declaring CapRelogin, and it may
	// be called from a path that reads the backend's output, so it must not
	// block. Claude Code reports it from the startup probe and every result.
	OnLoginExpiry func(expiresAt time.Time)

	// OnLoginEmail reports the email the agent's Claude Code account is
	// signed in with, when the backend learns it, so login and expiry
	// messages can name the account by it (#3104, Q15). Set only for a
	// backend declaring CapRelogin; Claude Code reports it from the startup
	// probe. Must not block.
	OnLoginEmail func(email string)

	// OnRateLimitNotice delivers a human-facing utilisation notice (Claude
	// Code's rate_limit_event past the "allowed" threshold; codex's
	// account/rateLimits/updated crossing a usage threshold or reaching a
	// limit) to the session's chat. Informational: it does not gate work.
	OnRateLimitNotice func(sessionKey, notice string)

	// OnModelFallbackNotice delivers a human-facing notice to the session's
	// chat when the backend's model refused and it fell back to another model
	// (Claude Code's model_refusal_fallback, #2200). Informational.
	OnModelFallbackNotice func(sessionKey, notice string)

	// EngageRateLimit engages the agent's rate-limit gate on a hard limit
	// (Claude Code's session limit, opencode's rejected usage limit).
	EngageRateLimit func(signal ratelimit.Signal)

	// ReleaseRateLimit reopens the gate EngageRateLimit closed, before its
	// deadline, when the backend reports the limit has cleared (#3239: codex's
	// account/rateLimits/updated with no rateLimitReachedType left, e.g. after
	// credits were added). Opening an open gate does nothing. Honoured by
	// codex; Claude Code and opencode report no such signal.
	ReleaseRateLimit func()

	// OnModelBlocked reports that the session's model needs usage credits the
	// account does not have (Claude Code's "Fable 5 requires usage credits.
	// Switch to another model… to continue.", #3106). It has no reset time;
	// switching model ends it. The agent sends the session no more turns on
	// that model and posts one notice. Must not block.
	OnModelBlocked func(sessionKey, detail string)

	// OnUsageWindow reports one usage window of the account (#2491): its use,
	// whether its limit is reached, and when it resets. The agent feeds it to
	// the account-wide usage hold (internal/usagehold). Claude Code reports
	// its rate_limit_event windows, codex its primary and secondary windows.
	OnUsageWindow func(ev usagehold.Event)

	// UsageWarningLevels is the live source of [notify] usage_warning_levels
	// (#3145): the percents of a usage window at which OnRateLimitNotice
	// announces a warning, sorted, read at each usage event. Honoured by
	// Claude Code (rate_limit_event) and codex (account/rateLimits/updated).
	// nil = DefaultUsageWarningLevels. A reached limit is announced whatever
	// the levels.
	UsageWarningLevels func() []int

	// PreToolRules is the live source of the PreToolUse deny rules, read at
	// every session start. Honoured by a backend declaring CapPreToolRules.
	PreToolRules func() []pretool.Rule

	// StopRules is the live source of the Stop-hook rules, read at every
	// session start. Honoured by a backend declaring CapStopRules.
	StopRules func() []stoprule.Rule

	// ClaudeAISkills is the live source of backend_config.claude_ai_skills
	// (#2953), read at every session start: whether the claude.ai account's
	// synced skills are listed. Honoured by the Claude Code backend
	// (ConfigFamilyClaudeCode); nil = false (hidden).
	ClaudeAISkills func() bool

	// AddDirs is the live source of backend_config.add_dirs (#3123), read at
	// every session start: the extra working directories passed to Claude
	// Code as --add-dir. Honoured by the Claude Code backend
	// (ConfigFamilyClaudeCode); nil = none.
	AddDirs func() []string
}

// HostHooksAcceptor is implemented by backends that take HostHooks
// (CapHostHooks). The gateway calls SetHostHooks once per instance, before
// Start.
type HostHooksAcceptor interface {
	SetHostHooks(h HostHooks)
}

// LimitResetAcceptor is implemented by a backend that keeps its own state
// about a limit it reported (codex: the deadline of the gate it closed, which
// stops it closing the gate again until it passes). The host calls
// LimitReset when it force-lifts the limit (/limit_reset, or /usage on a read
// that finds usage available, #3379), so the backend reports a limit that
// still holds again at its next update, as it would after a natural reopen.
// It may be called on any live backend of the agent, more than once.
type LimitResetAcceptor interface {
	LimitReset()
}
