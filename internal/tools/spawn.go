package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"foci/internal/account"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
	"foci/internal/display"
	"foci/internal/modelinfo"
	"foci/internal/platform"
	"foci/internal/procx"
	"foci/internal/provider"
	"foci/internal/secrets"
	"foci/internal/session"
	"foci/internal/tempdir"
	"foci/internal/turnevent"
)

// BranchOptions configures optional behavior for a new branch session (tools-side mirror).
// BranchOptions configures a new branch session.
type BranchOptions struct {
	Persistent          bool
	NoResetHook         bool
	BranchType          string
	OrientationTemplate string
	// Opening is what the fork ends on before its first turn (#2617, depth
	// leaves); see session.BranchOpening.
	Opening *session.BranchOpening
}

// SessionBrancher is the session ops needed by spawn inherit mode.
type SessionBrancher interface {
	ForkSession(ctx context.Context, parentKey string, opts BranchOptions) (branchKey string, ok bool, err error)
	SessionPath(key string) (string, error)
}

// SpawnAgent is the agent interface needed by spawn inherit mode.
type SpawnAgent interface {
	HandleMessage(ctx context.Context, sessionKey string, texts []string, attachments []platform.Attachment) error
}

// SpawnTurnInterrupter is the optional agent side of ending a background
// spawn's run early (#2821): spawn_stop and /stop only
// cancel the run's ctx, and a delegated agent's turn waits for its backend
// and never for ctx. InterruptTurn interrupts the backend turn on sessionKey,
// as /stop does. *agent.Agent implements it (a no-op without a delegated
// backend, whose API loop ends on the ctx itself).
type SpawnTurnInterrupter interface {
	InterruptTurn(sessionKey string) error
}

// SpawnCacheReporter is the optional agent side of spawn_send's cold-cache
// rule: when the session's prompt cache expires (or expired). A zero time
// means no cache. *agent.Agent implements it (Agent.CacheExpiry).
type SpawnCacheReporter interface {
	CacheExpiry(sessionKey string, at time.Time) time.Time
}

// UsageHoldRefuser is the optional agent side of the usage hold (#2491): a
// non-empty reason while the account of sessionKey holds or stops, when it
// may start no spawn and spawn_send may not reach one of its spawns. *agent.Agent implements it.
type UsageHoldRefuser interface {
	UsageHoldRefusal(sessionKey string) string
}

// UsageHoldPauser is the optional agent side of a spawn's pause in a usage
// hold (#2491 requirement 3, H9). *agent.Agent implements it.
type UsageHoldPauser interface {
	// UsageHoldTurn registers one turn on key that a hold start interrupts
	// (key then enters the paused set as kind); done reports whether it did.
	UsageHoldTurn(ctx context.Context, key, kind string) (context.Context, func() (interrupted bool))
	// UsageHoldActive reports whether key's account holds or stops now.
	UsageHoldActive(key string) bool
	// WaitUsageLift blocks until key's account is open (false: ctx ended).
	WaitUsageLift(ctx context.Context, key string) bool
	// UsageHoldPause adds key to (on) or removes it from the paused set the
	// keepalive warm set reads.
	UsageHoldPause(key, kind string, on bool)
}

// UsageHoldLifter is the optional pauser side that tells when key's usage
// hold lifts (zero: open, or no lift time known) (#3256). *agent.Agent
// implements it.
type UsageHoldLifter interface {
	UsageHoldLiftAt(key string) time.Time
}

// agentOrNil is the spawner's agent, nil when it has no agent getter.
func (s *Spawner) agentOrNil() SpawnAgent {
	if s == nil || s.agentFn == nil {
		return nil
	}
	return s.agentFn()
}

// SpawnAccountPicker is the optional agent side of the usage-hold gate of a
// new spawn of the agent's own that copies no transcript (raw, character,
// explore) (#3292, Dick 2026-11-27 16:14: "It doesn't matter about the hold
// on the parent's account. If there is a valid target, spawns should be
// permitted"), and of a spawn as another agent, asked of the target (#3297).
// Such a spawn runs on a session of its own, which takes the pool's pick
// (#3246), so the gate asks about that account, never about the spawner's
// (nor, for a spawn as another agent, the target's cross-agent root's).
// *agent.Agent implements it.
type SpawnAccountPicker interface {
	// SpawnAccount is the account a new spawn would run on now (the pick)
	// and why no spawn may start there now ("" when it may: the account is
	// open). The reason names every account the spawn could run on. A nil
	// account with "" is an agent with no account (always open).
	SpawnAccount() (*account.Account, string)
	// BindSpawnAccount puts sessionKey, the new spawn's own session, on
	// acct before anything uses it, so the spawn runs on the account the
	// gate approved and no second pick moves it.
	BindSpawnAccount(sessionKey string, acct *account.Account) error
}

type spawnAccountKey struct{}

// withSpawnAccount carries the account the gate approved for a new spawn to
// where its session is made (bindSpawnAccount) and to its allowance check.
func withSpawnAccount(ctx context.Context, acct *account.Account) context.Context {
	return context.WithValue(ctx, spawnAccountKey{}, acct)
}

// SpawnAccountFrom is the account the usage-hold gate approved for the spawn
// ctx starts (#3292; for a spawn as another agent, one of the target's
// accounts, #3297), nil when none was chosen (a clone, an agent with no
// account or no SpawnAccountPicker): the spawn then runs on its spawner's
// account or the target root's. The allowance check reads this account's
// usage.
func SpawnAccountFrom(ctx context.Context) *account.Account {
	a, _ := ctx.Value(spawnAccountKey{}).(*account.Account)
	return a
}

// bindSpawnAccount puts sessionKey, a new spawn's own session, on the account
// the gate approved for it (SpawnAccountFrom), when one was. A failure is
// logged: the session then takes the pool's pick when it is first used.
func (s *Spawner) bindSpawnAccount(ctx context.Context, sessionKey string) {
	acct := SpawnAccountFrom(ctx)
	if acct == nil {
		return
	}
	p, ok := s.agentOrNil().(SpawnAccountPicker)
	if !ok {
		return
	}
	if err := p.BindSpawnAccount(sessionKey, acct); err != nil {
		spawnLog.Warnf("agent=%s spawn session %s: put it on account %s, which its usage-hold gate approved: %v", s.deps.AgentID, sessionKey, acct.Key(), err)
	}
}

// crossAgentHeld is the refusal of a spawn as agentID whose account(s) hold:
// the target's hold, not the caller's (#3220 problem 4).
func crossAgentHeld(agentID, msg string) error {
	return fmt.Errorf("NOT started: the agent you asked to spawn, %s, is held (its account's hold, not yours): %s", agentID, msg)
}

// usageHoldRefusal is the hold reason of sessionKey on agent, "" when it may
// spawn.
func usageHoldRefusal(agent SpawnAgent, sessionKey string) string {
	if r, ok := agent.(UsageHoldRefuser); ok && agent != nil {
		return r.UsageHoldRefusal(sessionKey)
	}
	return ""
}

// SpawnSteerer is the optional agent side of spawn_send (#2523): fold text
// into the turn running on sessionKey now, as a typed mid-turn message does.
// False when it could not (no turn in flight, or a backend without live
// steering); the message then waits for the spawn's next step.
type SpawnSteerer interface {
	SteerTurn(ctx context.Context, sessionKey, text string) bool
}

// spawnRawBlacklist lists tools excluded from "raw" mode spawns.
// No character context means no awareness of communication conventions.
// exec and tmux are excluded because they bypass file tool sandboxing —
// the isolated file tools enforce path containment, but shell access
// allows arbitrary filesystem access and symlink creation.
// whoami is excluded because a one-shot spawn has no session of its own:
// its tool calls run on the parent's context, so whoami would report the
// parent's session key, chat and model as if they were the spawn's (#2226).
// close_session is excluded for the same reason (#2573): on the parent's
// context it would close the PARENT's chat on a throwaway sub-call's say-so.
// compact_session likewise (#3040): it would compact the PARENT's session.
// secrets likewise (#3090): the outcome would reach the PARENT's session.
var spawnRawBlacklist = map[string]bool{
	"shell":           true,
	"tmux":            true,
	"send_to_chat":    true,
	"send_to_session": true,
	"broadcast":       true,
	"scratchpad":      true,
	"todo":            true,
	"whoami":          true,
	"close_session":   true,
	"compact_session": true,
	"secrets":         true,
}

// spawnCharacterBlacklist lists tools excluded from an API agent's "character"
// mode one-shot: the same as a delegated character batch leaves out
// (parentBatchExcluded), so the two paths match (#2676). close_session is
// excluded because its tool calls run on the parent's context, so it would
// close the parent's chat (#2573). ask is excluded because nobody is there to
// answer a character spawn (#2643). whoami and send_to_session stay: they
// report and send from the spawn's own identity, not the parent's
// (spawnSelf).
var spawnCharacterBlacklist = parentBatchExcluded

// exploreRolePrompt is the backend-neutral part of the explore system prompt:
// the read-only role and how to shape the answer. A delegated explore batch
// adds its shell whitelist (delegatedExplorePrompt); the API explore spawn
// adds exploreAPIToolsPrompt for foci's tools.
const exploreRolePrompt = `You are a read-only code explorer. You have access to tools but must NOT write, edit, create, or delete anything.

Match your response to the question type:
- "Where is X defined?" → file paths and line numbers only
- "Where is X used/called?" → file paths, line numbers, and the calling context (one line)
- "How does X work?" → trace the call chain, summarise the logic, quote key sections
- "What does X depend on?" → list imports, function calls, config references
- "Find all X" → list matches, grouped by file

Keep responses concise. Quote code when it clarifies; don't dump entire files. If the codebase is large, start with directory structure before diving in.`

// exploreMissingToolPrompt invites an API explore spawn to name a tool it
// lacked (#2702). A delegated explore spawn gets the same invitation at the
// end of ExploreShellPrompt.
const exploreMissingToolPrompt = `If a tool you needed is missing and you believe you and other explore agents would benefit from it, say so at the end of your answer: name the tool and what you would have used it for.`

// exploreAPIToolsPrompt names the foci tools an API explore spawn has.
const exploreAPIToolsPrompt = `Use grep for searching file contents. Use find for locating files. Use read for examining files. Use git for commit history, diffs, and blame. Use todo to read the todo list (list, search and get).
Use stat, file, wc, head, tail, tree, du for filesystem inspection. Use jq/yq/mdq for structured data queries. Use sqlite for read-only database queries. Use docker, systemctl, crontab, id for system inspection. Not all tools are available in every environment.`

// spawnRawUserMessage is a delegated raw spawn's user message: its task is
// the system prompt (#2643), so the turn needs only a go-ahead.
const spawnRawUserMessage = "Go."

// exploreSystemPrompt is the system prompt for an API explore spawn.
const exploreSystemPrompt = exploreRolePrompt + "\n\n" + exploreAPIToolsPrompt + "\n\n" + exploreMissingToolPrompt

// delegatedExplorePrompt is a delegated explore batch's system prompt: the
// role, then the shell whitelist its commands are decided by, generated from
// the same rules (ExploreShellPrompt; the foci functions are those of the
// read-only exec bridge reg yields, RegistryForAccess).
func delegatedExplorePrompt(reg *Registry) string {
	return exploreRolePrompt + "\n\n" + ExploreShellPrompt(readOnlyFociFuncs(reg))
}

// spawnExploreAllowed is the explicit allowlist of registry tools for explore mode.
// New tools do NOT leak into this mode — they must be explicitly opted in.
var spawnExploreAllowed = map[string]bool{
	"send_to_spawner": true, // #2662: every spawn can message its spawner
	"read":            true,
	"memory_search":   true,
	"web_search":      true,
	"web_fetch":       true,
	"todo":            true,
}

// SpawnDeps holds the dependencies for the spawn tool, wired at registration time.
type SpawnDeps struct {
	Client         provider.Client
	ClientProvider provider.ClientProvider // provides access to clients for different endpoint:format pairs
	// SystemPrompt returns the system prompt an API agent's character
	// spawn runs on, for the spawn's own session key: the agent's
	// main-session prompt (environment block, character files, skills),
	// as a delegated agent's character batch gets (#2981). Nil = none.
	SystemPrompt func(sessionKey string) []provider.SystemBlock
	Registry     *Registry // tool registry for one-shot tool access
	Sessions     SessionBrancher
	// Conversations keeps an API one-shot's conversation in the session
	// store's append-only JSONL files (#2984), so a restart resumes it from
	// there (#2979). Nil = not kept: a restart resumes it from its task.
	Conversations  SpawnConversations
	AgentID        string
	GroupResolver  *config.GroupResolver // resolves model groups for spawn modes
	FallbackFunc   provider.FallbackFunc // nil disables automatic model fallback on transient errors
	FallbackModel  string                // agent's default model (developer/model_id) for single-model mode fallback
	FallbackFormat string                // agent's default format for single-model mode fallback
	// ProviderRoutingFor returns the [models.*.provider] routing
	// configured for a canonical developer/model_id, or nil. It stamps
	// every request of a one-shot's tool loop (and its fallback hops) with
	// the model's own routing. Nil = no routing, today's behaviour.
	ProviderRoutingFor func(model string) *provider.ProviderRouting
	MaxInherit         int        // initial slot count (from config); SetMaxConcurrent changes it live (#2722)
	MaxToolLoops       func() int // max tool loops for raw/character spawns, read fresh per call
	ExploreMaxDepth    func() int // max tool loops for explore spawns, read fresh per call
	// ExploreRead replaces the registry's read tool in an API explore spawn
	// (#3100): the same read, but area-confined only when
	// tools.explore_confine_reads is on. Nil = the registry's read as is.
	ExploreRead         *Tool
	Notifier            *AsyncNotifier // async result delivery for inherit mode
	OrientationTemplate string         // orientation template for branch sessions ({branch_key}, {parent_key}, {branch_type} resolved at creation)
	FileMode            os.FileMode    // permission bits for files created by spawned sessions
	Store               *secrets.Store // secrets store for blocked-path enforcement in isolated tools
	// Tracker registers each background clone spawn so /stop can stop it
	// (#2139). Nil = untracked (a nil tracker's methods are no-ops).
	Tracker *SpawnTracker
	// Observer is told each spawn's start, text and end, background or direct
	// (#2683), so the app lists it beside the agent's subagents (#2139). Nil =
	// not shown.
	Observer SpawnObserver
	// ModelFor returns the model a branch session runs on, for the observer.
	ModelFor func(sessionKey string) string
	// Delegated is set for an agent on a delegated backend (Claude Code,
	// opencode, codex). Its one-shot modes then run as batches on its own
	// backend (DelegatedSpawn.Runner), never through the API one-shot loop:
	// model groups are an API-backend concept, so Client, ClientProvider,
	// GroupResolver, FallbackFunc/Model/Format and ProviderRoutingFor stay
	// unset and no code path reads them. Nil = an API agent.
	Delegated *DelegatedSpawn
	// CanResume reports whether a branch session still has a conversation a
	// run can continue (a delegated backend's saved resume id; an API
	// session's history), for a spawn a restart interrupted (#2589). Nil =
	// assume it can.
	CanResume func(branchKey string) bool
	// TakeUndelivered returns, and forgets, the inputs written to a branch's
	// backend that it never consumed before foci stopped (#2050), so a resumed
	// spawn gets them in its resume turn instead of a redelivery turn whose
	// reply would land in no spawn. Nil = none.
	TakeUndelivered func(branchKey string) []string
	// Notice shows the user a line in a session's chat without running a turn
	// (which spawns a restart resumed, which it could not). Nil = log only.
	Notice func(sessionKey, text string)
	// Route says who owns the spawns a session started (#2624): a depth
	// leaf's pass up its tree once its report has reached its parent's
	// fan-in, and are held until then. Nil = the starting session owns its
	// spawns, never held.
	Route func(parent string) SpawnRoute
	// CharacterBranch creates the branch a background character spawn runs
	// on (#2643): a FRESH child session of parent (none of its conversation),
	// which runs with the agent's own system prompt, tools and permission
	// rules, its asks going up to the spawner (#2684), on model ("" = the
	// character default) at effort ("" = the model's default, #3317). Nil =
	// no background character on this agent.
	CharacterBranch func(ctx context.Context, parent, model, effort string) (branchKey string, err error)
	// PrepareCharacterBranch makes an existing character branch run as one
	// again (its launch settings live in memory), before a run a restart
	// resumed. Nil = nothing to prepare.
	PrepareCharacterBranch func(branchKey, model, effort string)
	// EffortLevels says which effort levels model takes on this agent's
	// backend, for the check of a spawn's effort (#3317). Nil = the agent
	// takes no effort level: a spawn that names one is refused.
	EffortLevels func(model string) SpawnEffortLevels
	// Usage reads the plan allowance of this agent's backend, cached
	// (SpawnUsageReader), for the check every spawn on it makes (#2662). Nil
	// = the backend has no usage source: spawns run unchecked.
	Usage UsageReader
	// ReservePercent is the allowance a spawn by this agent leaves untouched
	// (tools.spawn_reserve_percent): a spawn whose backend has less left in
	// any window is refused unless it passes use_reserve. Read per call. Nil
	// = defaultSpawnReservePercent.
	ReservePercent func() int
	// TurnUnattended reports whether the turn in flight on a session has
	// nobody to answer a permission prompt (Agent.TurnUnattended), read when
	// a spawn starts (#2684): the spawn of such a turn runs unattended too;
	// every other spawn's asks go up to its spawner. Nil = never unattended.
	TurnUnattended func(sessionKey string) bool
	// ClearPrompts takes down the permission prompts and questions still
	// waiting for an answer from a session (Agent.ClearSessionPrompts), when
	// a background spawn's run ends on it (#2684): nothing can answer them
	// any more. Nil = nothing to clear.
	ClearPrompts func(sessionKey string)

	// CloseBranch closes the backend of a background spawn's branch once a
	// run of it has ended, so the branch holds no process (and, on codex, no
	// loaded thread) until a spawn_send resumes it. It keeps the conversation
	// to resume, and leaves a backend with work still in progress alone. Nil
	// on an API agent.
	CloseBranch func(branchKey string)
	// CloseBranchNow closes it even when it is not idle (background work in
	// it is ended with it): a spawn paused by the usage hold that went cold
	// (#3143). nil falls back to CloseBranch.
	CloseBranchNow func(branchKey string)
	// KillBranch ends the backend of a killed spawn's branch at once: its
	// process gets no grace to run input it had queued, and that input is
	// dropped (#3303), and every process it started ends (#3401); it names
	// those. Called by spawn_kill and by a stop of a spawn being stopped
	// already (#3372). Nil on an API agent: its spawn turns end with their
	// ctx.
	KillBranch func(branchKey string) []string
	// QuietBranch is a stopped spawn's gentle stop on its branch (#3372):
	// it interrupts the backend's turn, and every turn the backend starts
	// after it, until the backend is idle, and returns then. Called by the
	// first spawn_stop or /stop, before EndBranch. Nil on an API agent.
	QuietBranch func(branchKey string)
	// EndBranch ends a stopped spawn's branch once QuietBranch has
	// returned (#3401, Dick 2026-12-16: "Shells die, whole tree, stop names
	// them"): its backend closes, idle or not, and every process it started
	// ends, descendants included; it names those. It keeps the
	// conversation to resume. Nil falls back to CloseBranch.
	EndBranch func(branchKey string) []string
	// BranchProcesses names the processes a branch's backend started that
	// run now, descendants included: what a stop of its spawn ends (#3401).
	// Nil = none to name.
	BranchProcesses func(branchKey string) []string
	// BackgroundWork describes the work a branch's backend runs in the
	// background (subagents, background shell commands, or the run their
	// end is about to start), or "" when none (Agent.BackgroundWork). A
	// background spawn whose turn ends while it is not "" stays running
	// and delivers its result only when that work has ended (#2728). Nil
	// on an API agent: its own background work is foci's (Notifier).
	BackgroundWork func(branchKey string) string

	// LiveTurn returns the ledger id of the turn running on a session
	// (Agent.LiveTurnID), read when a spawn starts: the spawn is recorded
	// against it (#2992). Nil or "" = the spawn is recorded under no turn.
	LiveTurn func(sessionKey string) string

	// ShellJobs returns what shell_job needs to check, approve and run a
	// command (#3286, shell_job.go), or nil when the agent cannot run one
	// (yet: the gateway sets it once the agent's rules are built). Read at
	// each call.
	ShellJobs func() *ShellJobEnv
	// InDepthLeaf reports whether a session is a depth leaf, where
	// shell_job runs (Dick 2026-11-26), as it does in a background spawn
	// (#3401, Spawner.shellJobRefusal). Nil = InDepthLeaf.
	InDepthLeaf func(sessionKey string) bool
}

// turnUnattended calls d.TurnUnattended, false when unset.
func (d SpawnDeps) turnUnattended(sessionKey string) bool {
	return d.TurnUnattended != nil && d.TurnUnattended(sessionKey)
}

// apiOneShotField names the first API one-shot field d sets (the clients,
// model groups, fallbacks, routing and API tool-loop budgets that only
// runAPIOneShot reads), or "" when none is set.
func (d SpawnDeps) apiOneShotField() string {
	switch {
	case d.Client != nil:
		return "Client"
	case d.ClientProvider != nil:
		return "ClientProvider"
	case d.GroupResolver != nil:
		return "GroupResolver"
	case d.FallbackFunc != nil:
		return "FallbackFunc"
	case d.FallbackModel != "" || d.FallbackFormat != "":
		return "FallbackModel/FallbackFormat"
	case d.ProviderRoutingFor != nil:
		return "ProviderRoutingFor"
	case d.SystemPrompt != nil:
		return "SystemPrompt"
	case d.MaxToolLoops != nil || d.ExploreMaxDepth != nil:
		return "MaxToolLoops/ExploreMaxDepth"
	}
	return ""
}

// maxToolLoops is the tool-loop budget of a raw or character one-shot:
// d.MaxToolLoops(), or config.DefaultMaxToolLoops when that is unset or not
// positive, as the API turn loop reads it. A 0 here ran the loop no times and
// the spawn answered "Max tool call depth reached." with no model call
// (#2977).
func (d SpawnDeps) maxToolLoops() int {
	if d.MaxToolLoops == nil {
		return config.DefaultMaxToolLoops
	}
	if n := d.MaxToolLoops(); n > 0 {
		return n
	}
	return config.DefaultMaxToolLoops
}

// exploreMaxDepth is an explore one-shot's budget: d.ExploreMaxDepth(), or
// config.DefaultExploreMaxDepth when that is unset or not positive (#2977).
func (d SpawnDeps) exploreMaxDepth() int {
	if d.ExploreMaxDepth == nil {
		return config.DefaultExploreMaxDepth
	}
	if n := d.ExploreMaxDepth(); n > 0 {
		return n
	}
	return config.DefaultExploreMaxDepth
}

// Spawner owns what the spawn tools share: the dependencies, the lazy agent
// getter and the semaphore that bounds concurrent background runs, so a
// follow-up run started by spawn_send counts against the same limit as spawn's
// own (#2523).
type Spawner struct {
	deps    SpawnDeps
	agentFn func() SpawnAgent
	slots   *spawnSlots

	// restorePlan is what AdoptSpawns found, for RestoreSpawns (#3163).
	restoreMu   sync.Mutex
	restorePlan *spawnRestorePlan

	// directEndGrace overrides directRunEndGrace (tests); 0 = the default.
	directEndGrace time.Duration
	// awaitPoll overrides spawnAwaitPoll (tests); 0 = the default.
	awaitPoll time.Duration
}

// directRunEndGrace is how long a direct spawn's run may take to end once it
// is cancelled (spawn_stop, /stop, or its call's caller gone) before the
// spawn is marked ended without it (#3166).
const directRunEndGrace = 30 * time.Second

// NewSpawner builds the shared state of spawn, spawn_send and spawn_status.
// agentFn is a lazy getter for the agent (resolved at call time, since the
// agent struct is assigned after tool registration).
//
// It panics on a delegated agent's deps that carry any API one-shot field:
// model groups and API clients are an API-backend concept, and a delegated
// spawn must have no way to reach them (DelegatedSpawn).
func NewSpawner(deps SpawnDeps, agentFn func() SpawnAgent) *Spawner {
	if deps.Delegated != nil {
		if f := deps.apiOneShotField(); f != "" {
			panic("tools.NewSpawner: a delegated agent's spawn deps set " + f + ", an API one-shot field")
		}
	}
	// Every app event of a spawn goes to its current owner's chat (#3206).
	if deps.Observer != nil && deps.Tracker != nil {
		deps.Observer = ownedObserver{inner: deps.Observer, t: deps.Tracker}
	}
	s := &Spawner{deps: deps, agentFn: agentFn, slots: newSpawnSlots(deps.MaxInherit)}
	// The tracker asks this Spawner who owns its agent's sessions' spawns
	// (#3206, spawn_reparent.go).
	deps.Tracker.setRouteResolver(deps.AgentID, s.liveRoute)
	// A kill ends the backend of the spawn at once (#3303); a gentle stop
	// interrupts it until idle (#3372).
	deps.Tracker.setStopKiller(deps.AgentID, s.killStoppedBranch)
	deps.Tracker.setStopQuieter(deps.AgentID, s.quietStoppedBranch)
	return s
}

// SetMaxConcurrent changes how many spawn runs may go at once, effective for
// the next slot acquisitions (#2722): a raise starts queued runs at once; a
// lower limit stops none that run, it only holds new ones back.
func (s *Spawner) SetMaxConcurrent(n int) {
	s.slots.setLimit(n)
}

// MaxConcurrent reports the current limit on concurrent spawn runs.
func (s *Spawner) MaxConcurrent() int {
	_, _, limit := s.slots.counts()
	return limit
}

// DelegatedSpawn is what a delegated agent's spawn needs beyond the common
// SpawnDeps: the batch runner its one-shot modes run on, and its backend's
// Spec, which decides the modes it offers (DelegatedSpawnModes).
type DelegatedSpawn struct {
	// Runner resolves the agent's DelegatedManager at call time (the exec
	// registry is built before the manager exists). Nil result = not wired.
	Runner func() BatchRunner
	Spec   delegator.Spec
}

// Spawn modes ("context").
const (
	spawnModeRaw       = "raw"
	spawnModeCharacter = "character"
	spawnModeClone     = "clone"
	spawnModeExplore   = "explore"
)

// apiSpawnModes are the modes an API agent's spawn offers, in schema order.
var apiSpawnModes = []string{spawnModeRaw, spawnModeCharacter, spawnModeClone, spawnModeExplore}

// DelegatedSpawnModes returns the modes a delegated agent's spawn offers, in
// schema order, from what its backend declares: raw needs an isolated batch
// (CapIsolatedBatch), clone a fork (CapBranch), explore a read-only batch
// (CapReadOnlyBatch). character runs with the agent's own access, which every
// delegated backend can.
func DelegatedSpawnModes(spec delegator.Spec) []string {
	var modes []string
	if spec.Supports(delegator.CapIsolatedBatch) {
		modes = append(modes, spawnModeRaw)
	}
	modes = append(modes, spawnModeCharacter)
	if spec.Supports(delegator.CapBranch) {
		modes = append(modes, spawnModeClone)
	}
	if spec.Supports(delegator.CapReadOnlyBatch) {
		modes = append(modes, spawnModeExplore)
	}
	return modes
}

// modes returns the modes this agent's spawn offers.
func (s *Spawner) modes() []string {
	if d := s.deps.Delegated; d != nil {
		return DelegatedSpawnModes(d.Spec)
	}
	return apiSpawnModes
}

// defaultMode is the mode a spawn with no context runs: character, which
// every agent offers (Dick 2026-10-29, #2643: clone only when the task needs
// so much of the conversation that it cannot be written into a prompt).
func defaultMode(modes []string) string {
	if slices.Contains(modes, spawnModeCharacter) {
		return spawnModeCharacter
	}
	return modes[0]
}

// spawnModeDocs describes each mode, for the tool and its context parameter.
// api is the API agent's wording (foci's own tools and model groups);
// delegated is a delegated agent's (its backend's own tools and models).
//
// The wording is Dick's approved text (2026-10-29, #2643), the same for API
// and delegated agents; each sentence must stay true of what the mode does
// on both. A per-transport detail goes in the parameter docs, not here.
var spawnModeDocs = map[string]string{
	// #2684 sends a character spawn's permission requests up to its spawner
	// (#2686: say so, and when they stay unattended).
	spawnModeCharacter: "'character' (default): your prompt plus your full system prompt, with your own tools and permission rules. It cannot use ask. Runs in the background with background=true; otherwise it returns its result directly.",
	spawnModeClone:     "'clone': a fork of this session that starts from a copy of your conversation. Always runs in the background. The result arrives as [SPAWN RESULT]; steer it with spawn_send and check on it with spawn_status. Use it only when the context can't be written down.",
	spawnModeRaw:       "'raw': just your prompt, with no other context or prompt provided.",
	spawnModeExplore:   "'explore': read-only. Reads and searches files and the web, and queries them with read-only commands (jq, sqlite3 -readonly -safe, find, …), and changes nothing. Returns directly.",
}

// spawnModeOrder is the order the context parameter describes the modes in:
// the default first, as the approved text has it.
var spawnModeOrder = []string{spawnModeCharacter, spawnModeClone, spawnModeRaw, spawnModeExplore}

// spawnParams builds the spawn tool's parameter schema for these modes.
func spawnParams(modes []string, delegated bool) json.RawMessage {
	docs := make([]string, 0, len(modes))
	for _, m := range spawnModeOrder {
		if slices.Contains(modes, m) {
			docs = append(docs, "- "+spawnModeDocs[m])
		}
	}
	modelDoc := "Model group to use: 'powerful', 'fast', 'cheap'. Empty uses the mode's default group. Ignored for clone and explore modes."
	if delegated {
		modelDoc = "Model for a raw, character or explore spawn, named as your backend names models; passed to it as written. Empty = your own model. Ignored for clone (a fork runs on your session's model)."
	}
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"prompt": map[string]any{"type": "string", "description": "The task. Write it to carry everything the spawn needs: only a clone sees this conversation. From the shell, piped stdin (e.g. a quoted heredoc) populates it when no prompt is given."},
			"name":   map[string]any{"type": "string", "description": spawnNameDoc},
			"model":  map[string]any{"type": "string", "description": modelDoc},
			"effort": map[string]any{"type": "string", "description": spawnEffortDoc},
			"context": map[string]any{
				"type":        "string",
				"enum":        modes,
				"description": "Mode:\n" + strings.Join(docs, "\n"),
			},
			"persistent": map[string]any{"type": "boolean", "description": "Clone only: save backend conversation for restart/resume instead of a disposable in-memory fork. Other spawn modes are persistent already."},
			"background": map[string]any{
				"type":        "boolean",
				"description": "Character only: run in the background (the result arrives as [SPAWN RESULT]; steer it with spawn_send, check on it with spawn_status) instead of returning the result directly. Default false. A clone always runs in the background.",
			},
			"agent": map[string]any{
				"type":        "string",
				"description": spawnAgentDoc,
			},
			"use_reserve": map[string]any{
				"type":        "boolean",
				"description": spawnUseReserveDoc,
			},
			"work_dir": map[string]any{
				"type":        "string",
				"description": spawnWorkDirDoc,
			},
		},
		"required": []string{"prompt", "name"},
	}
	out, err := json.Marshal(schema)
	if err != nil {
		panic(fmt.Sprintf("spawn schema: %v", err)) // a static map of strings: cannot fail
	}
	return out
}

// reservedSpawnName is the one name a spawn may not take: spawn_stop all
// already means every spawn of the session.
const reservedSpawnName = "all"

// validSpawnName checks a spawn call's name (#2721) and returns it trimmed:
// it is required, and may be anything but blank, reservedSpawnName, or a name
// the one-line display would alter (#2810). Lookup matches a name exactly, so
// a name shown as 'ci watcher' but stored as 'ci  watcher' could not be found
// by what the user and the agent see.
func validSpawnName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name == "" {
		return "", fmt.Errorf("name is required: give the spawn a short name, unique among this session's spawns (spawn_status lists them)")
	}
	if name == reservedSpawnName {
		return "", fmt.Errorf("a spawn cannot be named %q: spawn_stop %s already means every spawn of this session", reservedSpawnName, reservedSpawnName)
	}
	if shown := oneLine(name); shown != name {
		return "", fmt.Errorf("a spawn name cannot hold a run of spaces, a tab or a line break, because it is shown on one line and looked up exactly: use %q", shown)
	}
	return name, nil
}

// spawnNameDoc is the name parameter's doc (#2721).
const spawnNameDoc = "Required. A short name for this spawn, e.g. 'reviewer'. It must be unique among this session's spawns that spawn_status lists (running, or finished and still remembered); 'all' is reserved. The user sees it in place of the prompt, in the app and in the chat; you see it in [SPAWN RESULT] and spawn_status; spawn_send, spawn_status and spawn_stop take it in place of the spawn's id."

// spawnAgentDoc and spawnUseReserveDoc are the agent and use_reserve
// parameter docs (#2662); new text for Dick to approve.
const (
	spawnAgentDoc      = "Another agent's id: the spawn runs as that agent, with its own character, tools, workspace, permission rules and model, and its result comes back to you. Naming an agent implies character mode: leave context unset. Empty = yourself."
	spawnUseReserveDoc = "Run even when the backend the spawn runs on has less than its reserve (default 10%) left in its 5-hour or weekly allowance. Without it, such a spawn is refused and you are told which window is low and when it resets. Default false."
)

// spawnToolDescription is the spawn tool's description for these modes.
// It is Dick's approved headline (2026-10-29, #2643); a sentence about a
// mode this agent does not offer is left out, so the text stays true.
func spawnToolDescription(modes []string) string {
	var b strings.Builder
	b.WriteString("Spawn a sub-call to a model. Modes: " + strings.Join(modes, ", ") + ".\n")
	b.WriteString("Default to 'character' for any task you hand off, including long multi-step work such as a bugfix or feature. " +
		"It gets your system prompt, tools and permission rules, but not this conversation, so write the prompt to carry everything the task needs: the ticket id, file paths, what done means.")
	if slices.Contains(modes, spawnModeClone) {
		b.WriteString("\nUse 'clone' only when the task needs so much of this conversation that you could not reasonably write it into a prompt. " +
			"A clone copies the whole conversation, which costs far more.")
	}
	var rest []string
	if slices.Contains(modes, spawnModeRaw) {
		rest = append(rest, "'raw' for a question that needs no context of yours")
	}
	if slices.Contains(modes, spawnModeExplore) {
		rest = append(rest, "'explore' for read-only research")
	}
	if len(rest) > 0 {
		b.WriteString("\nUse " + strings.Join(rest, ", and ") + ".")
	}
	b.WriteString("\nWith agent=<id>, the spawn runs as another agent, in character mode. spawn_status lists your spawns while they run, and spawn_stop stops one.")
	// #3235: the limit was undocumented, and a spawn at it blocked the call
	// with no message.
	b.WriteString("\nAt most [tools] max_concurrent_spawns background spawns of this agent run at once (default 20). A background spawn started at the limit returns at once saying it is queued, shows as queued in spawn_status, and starts by itself when one finishes.")
	// #3081, Dick 2026-11-13: "foreground is blocking and therefore only for
	// short-ish tasks or special occasions, OR if the spawning session is
	// itself in the background. principle here is that we should keep
	// user-facing sessions interactive, and fg spawns block that".
	b.WriteString("\nA foreground spawn (not in the background) blocks you until it returns: you cannot talk to the user meanwhile. " +
		"Keep a session the user talks to interactive: use a foreground spawn only for a short task or a special case, or when you are yourself in the background. " +
		"A foreground spawn cannot start a spawn of its own, so give a task that needs one to a background spawn.")
	return b.String()
}

// SpawnTool is the unified spawn tool (it replaced request_model).
func (s *Spawner) SpawnTool() *Tool {
	modes := s.modes()
	return &Tool{
		Name:        "spawn",
		ExecExport:  true,
		Positional:  []string{"prompt"},
		StdinParam:  "prompt", // piped stdin is the prompt when none is given, e.g. a quoted heredoc (#3107)
		Description: spawnToolDescription(modes),
		Parameters:  spawnParams(modes, s.deps.Delegated != nil),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			p, err := UnmarshalParams[struct {
				Prompt     string `json:"prompt"`
				Name       string `json:"name"`
				Model      string `json:"model"`
				Effort     string `json:"effort"`
				Context    string `json:"context"`
				Background bool   `json:"background"`
				Persistent bool   `json:"persistent"`
				Agent      string `json:"agent"`
				UseReserve bool   `json:"use_reserve"`
				WorkDir    string `json:"work_dir"`
			}](params)
			if err != nil {
				return ToolResult{}, err
			}
			if p.Prompt == "" {
				return ToolResult{}, fmt.Errorf("prompt is required")
			}
			name, err := validSpawnName(p.Name)
			if err != nil {
				return ToolResult{}, err
			}
			host, err := s.hostFor(strings.TrimSpace(p.Agent))
			if err != nil {
				return ToolResult{}, err
			}
			if host != s {
				// Dick 2026-10-30: it runs with the target's own character, so
				// naming an agent implies character mode (12:06 ruling: the
				// caller need not give a mode); any other mode is refused.
				if p.Context != "" && p.Context != spawnModeCharacter {
					return ToolResult{}, fmt.Errorf("a spawn as another agent always runs in character mode (it runs with %s's own character, tools and permissions): leave context unset, not %s", host.deps.AgentID, p.Context)
				}
				p.Context = spawnModeCharacter
			}
			if p.Context == "" {
				p.Context = defaultMode(modes)
			}
			if !slices.Contains(modes, p.Context) {
				return ToolResult{}, fmt.Errorf("invalid context: %q (use %s)", p.Context, strings.Join(modes, ", "))
			}
			if p.Background && p.Context != spawnModeCharacter && p.Context != spawnModeClone {
				return ToolResult{}, fmt.Errorf("background: only a character spawn can run in the background (a clone always does); %s returns its result directly", p.Context)
			}
			// A working directory (#3349): its task opens with the cd and the
			// directory's instruction files. A raw spawn has no context of
			// yours by definition, and a delegated one runs isolated in a
			// temp dir, so it takes none.
			workDir, err := checkSpawnWorkDir(p.WorkDir)
			if err != nil {
				return ToolResult{}, err
			}
			if workDir != "" && p.Context == spawnModeRaw {
				return ToolResult{}, fmt.Errorf("work_dir: a raw spawn gets just your prompt and runs isolated; use character or explore to work in %s", workDir)
			}
			p.Prompt = withSpawnWorkDir(workDir, p.Prompt)
			// The effort level (#3317), checked against the model the spawn
			// runs on, on the backend of the agent it runs as.
			effortOwner := SessionKeyFromContext(ctx)
			if host != s {
				effortOwner = session.CrossAgentSpawnRoot(host.deps.AgentID)
			}
			effort, effortNote, err := s.checkSpawnEffort(host, p.Context, p.Model, effortOwner, p.Effort)
			if err != nil {
				return ToolResult{}, err
			}
			// Nesting: a foreground spawn starts none (#3081); any other
			// session is held to the spawn depth limit (#3061).
			if err := checkDirectSpawnCaller(ctx); err != nil {
				return ToolResult{}, err
			}
			if err := s.checkSpawnDepth(ctx); err != nil {
				return ToolResult{}, err
			}
			// The usage hold (#2491): no new spawn while the account it runs
			// on holds. A spawn as another agent runs on the TARGET's account
			// (Dick 2026-11-21, #3220 Q-3220a: "The target agent's hold"):
			// on a session of its own under the target's cross-agent root,
			// which takes the target pool's pick (#3246), so the target is
			// asked for that pick, and the spawn's session is put on it
			// (#3297); never about the caller's session, which is in another
			// agent's pool (asking moved it onto the target's account).
			// A clone copies the caller's transcript, so it runs on the
			// caller's account (#3246) and is asked about the caller's
			// session. Any other spawn of the agent's own runs on a session
			// of its own, on the pool's pick: it is asked about that account,
			// and its session is put on it (#3292).
			switch {
			case host != s:
				target := host.agentOrNil()
				if picker, ok := target.(SpawnAccountPicker); ok {
					acct, msg := picker.SpawnAccount()
					if msg != "" {
						return ToolResult{}, crossAgentHeld(host.deps.AgentID, msg)
					}
					if acct != nil {
						ctx = withSpawnAccount(ctx, acct)
					}
					break
				}
				if msg := usageHoldRefusal(target, session.CrossAgentSpawnRoot(host.deps.AgentID)); msg != "" {
					return ToolResult{}, crossAgentHeld(host.deps.AgentID, msg)
				}
			case p.Context != spawnModeClone:
				if picker, ok := s.agentOrNil().(SpawnAccountPicker); ok {
					acct, msg := picker.SpawnAccount()
					if msg != "" {
						return ToolResult{}, fmt.Errorf("NOT started: %s", msg)
					}
					if acct != nil {
						ctx = withSpawnAccount(ctx, acct)
					}
					break
				}
				fallthrough
			default:
				if msg := usageHoldRefusal(s.agentOrNil(), SessionKeyFromContext(ctx)); msg != "" {
					return ToolResult{}, fmt.Errorf("NOT started: %s", msg)
				}
			}
			background := p.Context == spawnModeClone || p.Background

			// The name is held from here until the spawn is registered under
			// it, so a concurrent spawn call cannot take it meanwhile.
			if caller := SessionKeyFromContext(ctx); caller != "" {
				release, err := s.claimSpawnName(caller, name)
				if err != nil {
					return ToolResult{}, err
				}
				defer release()
			}

			// The allowance of the backend the spawn runs on: the target's for a
			// spawn as another agent, against the caller's reserve. The
			// reader reads the account the gate approved (SpawnAccountFrom,
			// #3297), else the account of the session it is asked about: for
			// a spawn as another agent the target's cross-agent root, never
			// the caller's session, which is in another agent's pool, where
			// it is on no account (#3296).
			// The usage read's log line names the caller's session (#3299).
			allowCtx := withUsageAsker(ctx, SessionKeyFromContext(ctx))
			if host != s {
				allowCtx = WithSessionKey(allowCtx, session.CrossAgentSpawnRoot(host.deps.AgentID))
			}
			note, err := host.checkAllowance(allowCtx, s.reservePercent(), p.UseReserve)
			if err != nil {
				return ToolResult{}, err
			}
			// Recorded against the caller's running turn (#2992).
			ctx = s.recordSpawnLink(ctx, SessionKeyFromContext(ctx), name, p.Context)
			var res ToolResult
			switch {
			case p.Context == spawnModeClone:
				res, err = s.startClone(ctx, name, p.Prompt, p.Persistent)
			case background:
				res, err = s.startBackgroundCharacter(ctx, host, name, p.Prompt, p.Model, effort)
			default:
				res, err = s.runDirect(ctx, host, p.Context, name, p.Prompt, p.Model, func(runCtx context.Context) (ToolResult, error) {
					return s.runDirectAs(runCtx, host, p.Context, p.Prompt, p.Model, effort)
				})
			}
			if err == nil {
				res.Text += note + effortNote
			}
			return res, err
		},
	}
}

// runDirect runs a spawn that returns its result directly, registered with
// the tracker while its call waits (#2656): spawn_status lists it, and
// spawn_stop or /stop cancels it. Its run ends with the call's ctx too: an
// exec-bridge call whose caller has gone is cancelled (ExecBridge).
//
// The observer shows it as a background spawn is shown (#2683): the app lists
// it as a subagent while it runs, with its text, and "/stop subagents" stops
// it. A delegated batch's text arrives as it is written (the batch turn's tee);
// an API one-shot streams none, so its answer is shown when it ends. Its
// entry names the model it runs on (directModel, #2685), and the shell call it
// was started from (CallerShell), whose own entry the app hides meanwhile.
func (s *Spawner) runDirect(ctx context.Context, host *Spawner, mode, name, prompt, model string, run func(context.Context) (ToolResult, error)) (ToolResult, error) {
	parent := SessionKeyFromContext(ctx)
	if parent == "" {
		return run(ctx)
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	info := RunningSpawn{ID: spawnIDFor(ctx), Name: name, Description: spawnDescription(prompt), Started: time.Now(), Mode: mode, Direct: true,
		CallerShell: callerShell(CallerPIDFromContext(ctx)), SpawnerUnattended: s.deps.turnUnattended(parent),
		Depth: s.callerSpawnDepth(ctx) + 1}
	owner := parent
	if host != s {
		info.Agent = host.deps.AgentID
		owner = session.CrossAgentSpawnRoot(host.deps.AgentID)
	}
	info.Model = host.directModel(mode, model, owner)
	tr, obs := s.deps.Tracker, s.deps.Observer
	tr.addDirect(parent, info, cancel, prompt)
	if obs != nil {
		obs.SpawnStarted(parent, info, prompt)
	}
	// name= lets a spawn name a user quotes grep straight to its id (#3167).
	spawnLog.Infof("direct spawn=%s name=%q mode=%s agent=%q parent=%s prompt=%d chars", info.ID, oneLine(info.Name), mode, info.Agent, parent, len(prompt))
	// Its send_to_spawner finds it through this (#2662).
	runCtx = withSpawnLink(runCtx, spawnLink{s: s, parent: parent, id: info.ID, info: info})
	tee := &spawnTextSink{BufferSink: turnevent.NewBufferSink(), obs: obs, tracker: tr, parent: parent, id: info.ID}
	res, later, err := s.awaitDirectRun(runCtx, info.ID, tee, run)
	outcome, detail := "completed", ""
	switch {
	case err != nil:
		outcome, detail = "failed", err.Error()
	default:
		detail = res.Text
		if obs != nil && res.Text != "" && !tee.sawText.Load() {
			obs.SpawnText(parent, info.ID, res.Text)
		}
	}
	by, kept, resumes := tr.endDirect(parent, info.ID, outcome, detail)
	if obs != nil {
		obs.SpawnEnded(parent, info.ID)
	}
	head := keptMessagesHead(info.ID, kept)
	if by != "" {
		// Stopped (spawn_stop, /stop): its kept messages and output go
		// only to a caller still waiting, never late (Dick 2026-11-18,
		// #3168: "Drop on stop").
		return ToolResult{}, fmt.Errorf("%sspawn %s was stopped by %s before it finished", head, info.ID, by)
	}
	if ctx.Err() != nil {
		// The call itself ended (its caller is gone): nobody reads what it
		// returns, so the spawn's kept messages and result go to its
		// spawner as a late report (#3168), unless a restart resumes it
		// and delivers them itself.
		if !resumes {
			s.deliverLateDirect(parent, info, kept, res, err, tee, later)
		}
		if err != nil {
			return ToolResult{}, err
		}
		return ToolResult{}, ctx.Err()
	}
	if err != nil {
		if head != "" {
			return ToolResult{}, fmt.Errorf("%s%w", head, err)
		}
		return res, err
	}
	res.Text = head + res.Text
	return res, nil
}

// awaitDirectRun runs a direct spawn's run and waits for it, but once runCtx
// is cancelled (spawn_stop, /stop, or the call's caller gone) for at most
// directRunEndGrace more (#3166). A run that ignores its cancellation (a
// backend whose close left its turn open) must not leave the spawn 'running'
// for good, with spawn_stop saying it is not: past the grace the spawn ends,
// failed, and the run is left to finish alone, its later output detached from
// the spawn's entry. later is then the channel its end arrives on (nil when
// the run ended in time), for a late report (#3168).
func (s *Spawner) awaitDirectRun(runCtx context.Context, id string, tee *spawnTextSink, run func(context.Context) (ToolResult, error)) (ToolResult, <-chan directRunEnd, error) {
	type ended = directRunEnd
	done := make(chan ended, 1)
	started := time.Now()
	go func() {
		res, err := run(turnevent.WithTee(runCtx, tee))
		if tee.detached.Load() {
			spawnLog.Infof("direct spawn=%s: its run ended %s after it started, after the spawn was marked ended (err=%v)",
				id, time.Since(started).Round(time.Second), err)
		}
		done <- ended{res, err}
	}()
	select {
	case r := <-done:
		return r.res, nil, r.err
	case <-runCtx.Done():
	}
	grace := s.directEndGrace
	if grace <= 0 {
		grace = directRunEndGrace
	}
	t := time.NewTimer(grace)
	defer t.Stop()
	select {
	case r := <-done:
		return r.res, nil, r.err
	case <-t.C:
	}
	tee.detached.Store(true)
	spawnLog.Warnf("direct spawn=%s: its run did not end within %s of being cancelled (%v); marking the spawn ended without it",
		id, grace, context.Cause(runCtx))
	return ToolResult{}, done, fmt.Errorf("its run did not end within %s of being cancelled (%v)", grace, context.Cause(runCtx))
}

// directRunEnd is how a direct spawn's run ended.
type directRunEnd struct {
	res ToolResult
	err error
}

// inSpawnTempDir runs a raw spawn in a fresh temp dir and appends a list of
// the files it left there to its result; an empty dir is removed.
func inSpawnTempDir(run func(dir string) (string, error)) (ToolResult, error) {
	tempDir, err := tempdir.SpawnMkdir("foci-spawn-*")
	if err != nil {
		return ToolResult{}, fmt.Errorf("create temp dir: %w", err)
	}
	result, err := run(tempDir)
	if err != nil {
		return ToolResult{}, err
	}
	filesCreated := listCreatedFiles(tempDir)
	if filesCreated != "" {
		// tempDir is now durably quoted in conversation history (same
		// class of reference as a tool-results/ path or an app blob's
		// path), but — unlike those — it is NOT excluded from
		// cleanStaleRoot's unconditional wipe of spawn/'s children
		// (internal/tempdir/cleanup.go). That's a deliberate choice,
		// not an oversight (#1506): a later turn re-reading this path
		// across a gateway restart is rare in practice, and excluding
		// it would need a new age-based sweep to avoid an unbounded
		// leak (no session-end hook retires a raw spawn's tempDir).
		// So a raw-mode spawn's created files do not survive a restart.
		result += "\n\n---\nFiles created in " + tempDir + "/:\n" + filesCreated
	} else {
		_ = os.Remove(tempDir) // clean up empty spawn dir
	}
	return TextResult(result), nil
}

// runBatchOneShot runs a delegated agent's raw, character or explore spawn
// as a batch on its own backend (DelegatedManager.RunBatch): synchronous,
// its answer returned as the tool result. The model string goes to the
// backend as written; empty = the agent's own. effort is the launch effort
// level (#3317, checked by the caller); empty = the model's default. Nothing here reads a model
// group or an API client.
//
//   - raw: AccessIsolated in a fresh temp dir (file tools confined to it, no
//     commands, no foci tools), with the caller's prompt as its system prompt
//     too, replacing the backend's own default (Dick 2026-10-29, #2643: the
//     caller's prompt is a raw spawn's only prompt). A blank system prompt is
//     not possible: Claude Code — the one backend that can isolate a session
//     (CapIsolatedBatch) — rejects one (API 400 "system: text content blocks
//     must contain non-whitespace text", claude 2.1.311), and an empty one
//     means its long default. What Claude Code still adds of its own to a
//     custom system prompt (probed 2026-10-29, #2643): the one-line SDK
//     identity "You are a Claude agent, built on Anthropic's Claude Agent
//     SDK." before it, and an account-context system-reminder.
//   - character: AccessParent with the agent's own composed system prompt:
//     the agent's tools and rules; what would prompt is refused.
//   - explore: AccessReadOnly with the read-only explorer prompt and the
//     shell whitelist its every command is decided by (#2702).
//
// owner is the session the batch runs for: the caller's, or for a spawn as
// this agent from another one, this agent's cross-agent root (#2662).
func (s *Spawner) runBatchOneShot(ctx context.Context, mode, prompt, model, effort string, owner string) (ToolResult, error) {
	runner := s.deps.Delegated.Runner()
	if runner == nil {
		return ToolResult{}, fmt.Errorf("spawn %s: no batch runner (delegated manager not configured)", mode)
	}
	req := delegator.BatchRequest{
		Prompt:          prompt,
		Model:           model,
		Effort:          effort,
		OwnerSessionKey: owner,
	}
	caller := crossAgentCallerFrom(ctx)
	link, linked := spawnLinkFrom(ctx)
	// The batch runs on a session of its own: its spend's home (#2992), on
	// the account the usage-hold gate approved (#3292).
	req.OnSession = func(k string) {
		s.bindSpawnAccount(ctx, k)
		noteSpawnBooking(ctx, k, "", false)
	}
	if caller != "" || linked {
		// The batch's tool calls come back over the exec bridge with only
		// its session key (#2662): map it, while it runs, to the caller
		// for a cross-agent spawn's send_to_chat, and to the spawn for its
		// send_to_spawner.
		var batchKey string
		req.OnSession = func(k string) {
			s.bindSpawnAccount(ctx, k)
			noteSpawnBooking(ctx, k, "", false)
			batchKey = k
			if caller != "" {
				crossAgentBatches.Store(k, caller)
			}
			if linked {
				directSpawnBatches.Store(k, link)
			}
		}
		defer func() {
			if batchKey != "" {
				crossAgentBatches.Delete(batchKey)
				directSpawnBatches.Delete(batchKey)
			}
		}()
	}
	run := func() (string, error) {
		text, err := runner.RunBatch(ctx, req)
		if err != nil {
			return "", fmt.Errorf("spawn %s: %w", mode, err)
		}
		return text, nil
	}
	switch mode {
	case spawnModeRaw:
		req.Access = delegator.BatchAccessIsolated
		req.SystemPrompt = prompt
		// The task is already the system prompt: a short go-ahead as the
		// user message stops it being sent twice (Dick 2026-10-29).
		req.Prompt = spawnRawUserMessage
		req.Purpose = delegator.BatchPurposeSpawnRaw
		return inSpawnTempDir(func(dir string) (string, error) {
			req.WorkDir = dir
			return run()
		})
	case spawnModeCharacter:
		req.Access = delegator.BatchAccessParent
		req.AgentPrompt = true
		req.Purpose = delegator.BatchPurposeSpawnCharacter
	case spawnModeExplore:
		req.Access = delegator.BatchAccessReadOnly
		req.SystemPrompt = delegatedExplorePrompt(s.deps.Registry)
		req.Purpose = delegator.BatchPurposeSpawnExplore
	default:
		return ToolResult{}, fmt.Errorf("spawn: %q is not a one-shot mode", mode)
	}
	text, err := run()
	if err != nil {
		return ToolResult{}, err
	}
	return TextResult(text), nil
}

// resolveAPISpawn resolves the client, model and format an API one-shot of
// mode runs on: the named model group, else the mode's call site, else the
// agent's own model. An explore spawn takes no group.
func (s *Spawner) resolveAPISpawn(mode, modelGroup string) (provider.Client, string, string) {
	deps := s.deps
	call := config.CallSpawnCharacter
	switch mode {
	case spawnModeRaw:
		call = config.CallSpawnRaw
	case spawnModeExplore:
		call, modelGroup = config.CallSpawnExplore, ""
	}
	return resolveSpawnGroup(deps.GroupResolver, modelGroup, call, deps.ClientProvider, deps.Client, deps.FallbackModel, deps.FallbackFormat)
}

// backgroundModel is the model a background spawn's app entry names when it
// starts, until its backend reports one (spawnTextSink.noteModel). A delegated
// character branch has no model of its own before its first turn ends, so
// ModelFor reads its root's: the parent's model, not the one the caller asked
// for and the backend was launched with (#3380). So on a delegated backend
// the asked model wins, as in directModel; an API branch already holds its
// resolved model (setAPICharacterModel), which ModelFor reads.
func (s *Spawner) backgroundModel(running RunningSpawn) string {
	if s.deps.Delegated != nil && running.SpawnModel != "" {
		return running.SpawnModel
	}
	if s.deps.ModelFor == nil {
		return ""
	}
	return s.deps.ModelFor(running.BranchKey)
}

// directModel is the model a direct spawn of mode runs on, for its app entry
// (#2685): what runDirectAs will run it on. A delegated agent's batch runs on
// the model asked for, else on its session's own model (SessionModel of the
// batch key, which reads the owner's root); an API one-shot on its resolved
// group. "" = not known.
func (s *Spawner) directModel(mode, model, owner string) string {
	if s.deps.Delegated != nil {
		if model != "" {
			return model
		}
		if s.deps.ModelFor == nil {
			return ""
		}
		key := owner
		if sk, err := session.ParseSessionKey(owner); err == nil {
			key = sk.Root().String()
		}
		return s.deps.ModelFor(key)
	}
	_, m, _ := s.resolveAPISpawn(mode, model)
	return m
}

// runAPIOneShot runs an API agent's raw, character or explore spawn through
// foci's own one-shot tool loop (spawnOneShot), on the model its group
// resolves to. Run as a direct spawn (runDirect), it is persisted so a
// restart resumes it (#2979): character and explore from their saved
// conversation; raw is reported lost, its sandbox being gone.
func (s *Spawner) runAPIOneShot(ctx context.Context, mode, prompt, modelGroup, effort string) (ToolResult, error) {
	deps := s.deps
	switch mode {
	case spawnModeRaw:
		client, model, format := s.resolveAPISpawn(spawnModeRaw, modelGroup)
		p := oneShotParams{
			client:         client,
			model:          model,
			format:         format,
			effort:         effort,
			prompt:         prompt,
			sessions:       deps.Sessions,
			maxResultChars: spawnMaxResultChars,
			maxLoops:       deps.maxToolLoops(),
			fallbackFn:     deps.FallbackFunc,
			clientProvider: deps.ClientProvider,
			routingFor:     deps.ProviderRoutingFor,
		}
		// Its own session, as every API one-shot's (#2988); a restart
		// still reports it lost (its sandbox is gone).
		trackOneShot(ctx, &oneShotRecord{Mode: spawnModeRaw, Group: modelGroup, Effort: effort}, &p)
		return inSpawnTempDir(func(tempDir string) (string, error) {
			p.toolDefs, p.tools = spawnIsolatedToolSet(deps.Registry, spawnRawBlacklist, deps.Store, tempDir, deps.FileMode)
			return spawnOneShot(ctx, p)
		})

	case spawnModeCharacter, spawnModeExplore:
		rec := &oneShotRecord{Mode: mode, Group: modelGroup, Effort: effort}
		if mode == spawnModeCharacter {
			// Its own identity, minted as a delegated batch's key is (#2676).
			rec.Self, _ = session.NewBatchKey(SessionKeyFromContext(ctx), deps.AgentID)
		} else {
			rec.Group = "" // an explore spawn takes no group
		}
		runCtx, p, err := s.apiOneShotRun(ctx, rec, prompt)
		if err != nil {
			return ToolResult{}, err
		}
		trackOneShot(ctx, rec, &p)
		result, err := spawnOneShot(runCtx, p)
		if err != nil {
			return ToolResult{}, err
		}
		return TextResult(result), nil
	}
	return ToolResult{}, fmt.Errorf("spawn: %q is not a one-shot mode", mode)
}

// spawnToolSet builds an API one-shot's tool definitions and a name→Tool map
// from the registry, excluding any tools in the blacklist. Returns nil slices
// if registry is nil.
//
// A one-shot never gets the spawn family (#3081): it is a foreground spawn,
// which may start no spawn (checkDirectSpawnCaller), and its tool calls run
// on its spawner's session key, so spawn_send, spawn_status and spawn_stop
// would reach its spawner's other spawns.
func spawnToolSet(reg *Registry, blacklist map[string]bool) ([]provider.ToolDef, map[string]*Tool) {
	if reg == nil {
		return nil, nil
	}
	all := reg.All()
	defs := make([]provider.ToolDef, 0, len(all))
	tools := make(map[string]*Tool, len(all))
	for _, t := range all {
		if blacklist[t.Name] || spawnToolNames[t.Name] {
			continue
		}
		defs = append(defs, provider.NewCustomTool(t.Name, t.Description, t.Parameters))
		tools[t.Name] = t
	}
	return defs, tools
}

func spawnIsolatedToolSet(reg *Registry, blacklist map[string]bool, store *secrets.Store, baseDir string, fileMode os.FileMode) ([]provider.ToolDef, map[string]*Tool) {
	if reg == nil {
		return nil, nil
	}
	all := reg.All()
	defs := make([]provider.ToolDef, 0, len(all))
	tools := make(map[string]*Tool, len(all))
	for _, t := range all {
		if blacklist[t.Name] {
			continue
		}
		// A raw spawn starts no spawn (#3061): it runs isolated in its
		// sandbox, as a delegated raw batch, which has no foci tools at all.
		if spawnToolNames[t.Name] {
			continue
		}
		defs = append(defs, provider.NewCustomTool(t.Name, t.Description, t.Parameters))
		switch t.Name {
		case "read":
			tools[t.Name] = NewIsolatedReadTool(store, baseDir)
		case "write":
			tools[t.Name] = NewIsolatedWriteTool(store, baseDir, fileMode)
		case "edit":
			tools[t.Name] = NewIsolatedEditTool(store, baseDir, fileMode)
		case "http_request":
			tools[t.Name] = NewIsolatedHTTPRequestTool(t, store, baseDir)
		case "summary", "client":
			tools[t.Name] = NewIsolatedFileArgTool(t, store, baseDir)
		default:
			tools[t.Name] = t
		}
	}
	return defs, tools
}

// optionalExploreTool maps a binary name to a tool constructor for conditional explore tools.
type optionalExploreTool struct {
	binary string
	create func(binPath string) *Tool
}

// optionalExploreTools lists tools conditionally added to explore mode if their binary exists.
var optionalExploreTools = []optionalExploreTool{
	{"file", func(p string) *Tool { return newPathTool("file", p, "Identify file type.", true, nil) }},
	{"stat", func(p string) *Tool { return newPathTool("stat", p, "Display file status/metadata.", true, nil) }},
	{"wc", func(p string) *Tool { return newPathTool("wc", p, "Count lines, words, and characters.", true, nil) }},
	{"head", func(p string) *Tool { return newPathTool("head", p, "Display first lines of a file.", true, nil) }},
	{"tail", func(p string) *Tool {
		return newPathTool("tail", p, "Display last lines of a file. --follow/-f/-F is blocked.", true, tailValidate)
	}},
	{"tree", func(p string) *Tool { return newPathTool("tree", p, "Display directory tree structure.", false, nil) }},
	{"du", func(p string) *Tool { return newPathTool("du", p, "Estimate disk usage.", false, nil) }},
	{"jq", func(p string) *Tool { return newFilterTool("jq", p, "Query and filter JSON data.", "filter") }},
	{"yq", func(p string) *Tool { return newFilterTool("yq", p, "Query and filter YAML data.", "expression") }},
	{"mdq", func(p string) *Tool { return newFilterTool("mdq", p, "Query and filter Markdown.", "query") }},
	{"docker", func(p string) *Tool {
		return newSubcmdTool("docker", p, "Run read-only docker commands. Allowed: images, inspect, logs, network, ps, stats, volume.", dockerAllowedSubcommands)
	}},
	{"systemctl", func(p string) *Tool {
		return newSubcmdTool("systemctl", p, "Run read-only systemctl commands. Allowed: is-active, is-enabled, list-timers, list-units, status.", systemctlAllowedSubcommands)
	}},
	{"sqlite3", NewSQLiteTool},
	{"crontab", NewCrontabTool},
	{"id", NewIDTool},
}

// spawnExploreToolSet builds a tool set for explore spawn mode.
// It creates ls/find/grep/git tools fresh (not in the registry), adds
// conditional tools if their binary is in PATH, and pulls allowed tools
// from the registry via the explicit allowlist. exploreRead, when non-nil,
// stands in for the registry's read (#3100); a registry without read (denied
// by config) still gets none.
func spawnExploreToolSet(reg *Registry, exploreRead *Tool) ([]provider.ToolDef, map[string]*Tool) {
	defs := make([]provider.ToolDef, 0, 16)
	tools := make(map[string]*Tool, 16)

	// Create core exploration tools (not in the main registry).
	lsTool := NewLsTool()
	findTool := NewFindTool()
	grepBin, grepName := resolveGrepBinary()
	grepTool := NewGrepTool(grepBin, grepName)
	gitTool := NewGitTool()

	for _, t := range []*Tool{lsTool, findTool, grepTool, gitTool} {
		defs = append(defs, provider.NewCustomTool(t.Name, t.Description, t.Parameters))
		tools[t.Name] = t
	}

	// Add conditional tools if their binary is available.
	for _, opt := range optionalExploreTools {
		// Operator: optional explore tools are agent-facing.
		if binPath, err := procx.LookPath(procx.Operator, opt.binary); err == nil {
			t := opt.create(binPath)
			defs = append(defs, provider.NewCustomTool(t.Name, t.Description, t.Parameters))
			tools[t.Name] = t
		}
	}

	// Pull allowed tools from the registry.
	if reg != nil {
		for _, t := range reg.All() {
			if spawnExploreAllowed[t.Name] {
				if t.Name == "read" && exploreRead != nil {
					t = exploreRead
				}
				t = readOnlyTool(t)
				defs = append(defs, provider.NewCustomTool(t.Name, t.Description, t.Parameters))
				tools[t.Name] = t
			}
		}
	}

	return defs, tools
}

func listCreatedFiles(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	if len(entries) == 0 {
		return ""
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	var out strings.Builder
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			continue
		}
		fmt.Fprintf(&out, "  %s (%s)\n", e.Name(), display.FormatBytes(info.Size()))
	}
	return out.String()
}

// spawnMaxResultChars is the threshold for writing oversize tool results
// to a temp file instead of including them inline. Applied in spawnOneShot
// to prevent large tool outputs from bloating the spawn's context window.
const spawnMaxResultChars = 15000

// spawnExploreMaxResultChars is the threshold for explore mode (4x normal).
// Explore agents read more raw output since they're doing research.
const spawnExploreMaxResultChars = spawnMaxResultChars * 4

// spawnGuardResult checks if a tool result exceeds the given limit.
// If so, writes the full result to a temp file and returns a guard message
// with the file path. No summarisation — the spawn agent reads the file itself.
func spawnGuardResult(toolName, result string, limit int) string {
	if len(result) <= limit {
		return result
	}
	f, err := tempdir.CreateKept(tempdir.ClassSpawnResults, "spawn-result-"+toolName+"-*.txt")
	if err != nil {
		return result // fallback: return original
	}
	if _, err := f.WriteString(result); err != nil {
		_ = f.Close() // #nosec G104 - best effort cleanup
		return result
	}
	_ = f.Close() // #nosec G104 - file already written successfully
	return fmt.Sprintf("Result too large (%d chars). Full output saved to %s. Use the read tool to inspect it.", len(result), f.Name())
}

// oneShotParams carries everything a one-shot spawn needs, named. The
// three call modes (raw/character/explore) differ in almost every field,
// so a positional parameter list left every call site a same-typed wall.
type oneShotParams struct {
	client         provider.Client
	model          string
	format         string
	effort         string // effort level of each request ("" = the model's default, #3317)
	system         []provider.SystemBlock
	prompt         string
	toolDefs       []provider.ToolDef
	tools          map[string]*Tool
	sessions       SessionBrancher
	maxResultChars int
	maxLoops       int
	fallbackFn     provider.FallbackFunc
	clientProvider provider.ClientProvider
	routingFor     func(model string) *provider.ProviderRouting
	// history, when set, is the conversation to go on from instead of
	// prompt (a one-shot resumed after a restart, #2979), and startLoop the
	// loop rounds it has already used.
	history   []provider.Message
	startLoop int
	// checkpoint, when set, is given the conversation so far after each
	// round of tool calls, so a restart can resume it (#2979), and once more
	// with the final answer at its end. Its saver writes only the messages
	// it has not written yet (#2984).
	checkpoint func(msgs []provider.Message)
	// ownSession, when set, is the spawn's own session (its conversation
	// file, #2984): every call is booked on it, on a turn of its own started
	// at ownTurnStart (zero: at this run's start), whatever turn invoked it
	// (#2988). Unset: booked on the invoking turn, else on a turn of its own
	// on the session ctx names.
	ownSession   string
	ownTurnStart time.Time
}

// spawnOneShot makes API calls with optional tool access (raw/character/explore modes).
//
// Its progress goes to the tee on ctx (turnevent.WithTee), as a batch turn's
// does (#2978): the model each response came from, the text between tool
// calls, its thinking (#3509), each tool call and its result, and at the end
// its answer (TurnComplete). A direct
// spawn's tee (runDirect) shows them in the app, in spawn_status and in the
// Stop view's summary, as it does a Claude Code spawn's. Its tool calls run
// without the tee, so a nested run does not report into it.
func spawnOneShot(ctx context.Context, p oneShotParams) (answer string, runErr error) {
	// Model clients enforce the normal per-request/stream-idle limits.
	// Do not put a deadline around the whole multi-request spawn loop.

	tee := turnevent.TeeFromContext(ctx)
	emit := func(ev turnevent.Event) {
		if tee != nil {
			tee.Emit(ctx, ev)
		}
	}
	lastModel := p.model
	defer func() {
		emit(turnevent.TurnComplete{FinalText: answer, Model: lastModel, Err: runErr})
	}()
	toolCtx := turnevent.WithoutTee(ctx)

	sessionKey := SessionKeyFromContext(ctx)
	spawnLog.Infof("session=%s one-shot model=%s system_blocks=%d tools=%d prompt=%d chars", sessionKey, p.model, len(p.system), len(p.toolDefs), len(p.prompt))

	messages := []provider.Message{
		{Role: "user", Content: provider.TextContent(p.prompt)},
	}
	if len(p.history) > 0 {
		messages = p.history
	}
	spawnStart := time.Now()
	// The agent whose spend it is: the one ctx's session belongs to (a
	// cross-agent spawn's target), even when its own session is a branch of
	// the caller's (#2988).
	agentID := session.AgentIDFromKey(sessionKey)
	bookKey, turnStart := sessionKey, spawnStart
	if p.ownSession != "" {
		bookKey = p.ownSession
		if !p.ownTurnStart.IsZero() {
			turnStart = p.ownTurnStart
		}
	}
	turnID := accounting.MintTurnID(bookKey, accounting.KindSpawn, turnStart)

	// The spawn model is loop-invariant, so resolve its [models.*.provider]
	// routing once; every loop request carries it, plus the lookup so any
	// fallback hop lands on the hop model's own routing. The primary triple
	// is loop-invariant the same way — each loop's booking pairs with the
	// tuple that served that request (ServedTuple).
	var routing *provider.ProviderRouting
	if p.routingFor != nil {
		routing = p.routingFor(p.model)
	}
	primary := provider.ModelTuple{Model: p.model, Format: p.format}

	for i := p.startLoop; i < p.maxLoops; i++ {
		req := &provider.MessageRequest{
			Model:           p.model,
			MaxTokens:       16384,
			System:          p.system,
			Messages:        messages,
			Tools:           p.toolDefs,
			ProviderRouting: routing,
			RoutingFor:      p.routingFor,
			SessionKey:      bookKey,
		}
		if p.effort != "" {
			req.Output = &provider.OutputConfig{Effort: p.effort}
		}

		start := time.Now()
		resp, err := provider.Send(ctx, p.client, req, nil,
			p.fallbackFn, p.clientProvider, func(f string, args ...any) {
				spawnLog.Errorf(f, args...)
			})
		if err != nil {
			return "", fmt.Errorf("spawn %s: %w", p.model, err)
		}

		duration := time.Since(start)
		served := provider.ServedTuple(primary, resp)
		lastModel = served.Model
		emit(turnevent.ModelKnown{Model: served.Model})
		cost, _ := modelinfo.CostOnEndpoint(served.Endpoint, served.Model, time.Now(), resp.Usage.Tokens())

		spawnLog.Infof("session=%s model=%s input=%d output=%d cost=$%.4f stop=%s",
			sessionKey, served.Model, resp.Usage.InputTokens, resp.Usage.OutputTokens, cost, resp.StopReason)
		var sessionFile string
		if p.sessions != nil {
			if path, err := p.sessions.SessionPath(bookKey); err == nil {
				sessionFile = path
			}
		}
		// Each loop is one direct-API call. With a session of its own, all
		// are booked on one system turn of the spawn's own on it; the spawn
		// link names that session (trackOneShot, #2988). Without one, on the
		// turn whose tool call spawned it, or, spawned by no turn, all on one
		// system turn of the spawn's own.
		own := accounting.OwnTurn(turnID, bookKey, agentID, accounting.SourceSystem, turnStart, time.Now())
		turn := own
		if p.ownSession == "" {
			turn = accounting.TurnFor(ctx, own)
			// Where a recorded spawn's spend goes (#2992): the turn that
			// spawned it, or this turn of its own.
			if _, invoked := accounting.InvokingTurn(ctx); invoked {
				noteSpawnBooking(ctx, "", "", true)
			} else {
				noteSpawnBooking(ctx, "", turn.TurnID, false)
			}
		}
		if err := accounting.Record(turn,
			accounting.APIResponse{
				ID: resp.ID, Kind: accounting.KindSpawn, Provider: served.Format, Model: served.Model, Endpoint: served.Endpoint,
				Session: bookKey, AgentID: agentID, TurnID: turn.TurnID,
				Start: start, Duration: duration, Tokens: resp.Usage.Tokens(), StopReason: resp.StopReason,
				SessionFile: sessionFile,
			}.Call()); err != nil {
			spawnLog.Errorf("session=%s book spawn call: %v", sessionKey, err)
		}

		for _, block := range resp.Content {
			if block.Type == "thinking" && block.Thinking != "" {
				emit(turnevent.ThinkingBlock{Text: block.Thinking})
			}
		}

		// If no tool use, return text. The answer is the conversation's
		// last message, so its saver writes it too (#2984).
		if resp.StopReason != "tool_use" {
			if p.checkpoint != nil {
				p.checkpoint(append(messages, provider.Message{Role: "assistant", Content: resp.Content}))
			}
			text := provider.TextOf(resp.Content)
			if text == "" {
				return "(empty response)", nil
			}
			return text, nil
		}

		// The text it wrote before its tool calls.
		for _, block := range resp.Content {
			if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
				emit(turnevent.TextBlock{Text: block.Text, Phase: turnevent.PhaseIntermediate})
			}
		}

		// Append assistant response.
		messages = append(messages, provider.Message{
			Role:    "assistant",
			Content: resp.Content,
		})

		// Execute tool calls.
		var toolResults []provider.ContentBlock
		for _, block := range resp.Content {
			if block.Type != "tool_use" {
				continue
			}
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			emit(turnevent.ToolCall{Name: block.Name, ID: block.ID, Args: block.Input})
			addResult := func(text string, isError bool) {
				toolResults = append(toolResults, provider.ToolResultBlock(block.ID, text, isError))
				emit(turnevent.ToolResult{Name: block.Name, ID: block.ID, Output: text, IsError: isError})
			}
			tool, ok := p.tools[block.Name]
			if !ok {
				addResult(fmt.Sprintf("Unknown tool: %s", block.Name), true)
				continue
			}
			spawnLog.Debugf("session=%s tool_use: %s", sessionKey, block.Name)
			result, err := tool.Call(toolCtx, block.Input)
			if err != nil {
				addResult(fmt.Sprintf("Error: %s", err), true)
				continue
			}
			addResult(spawnGuardResult(block.Name, result.Text, p.maxResultChars), false)
			toolResults = append(toolResults, result.ExtraBlocks...)
		}

		messages = append(messages, provider.Message{
			Role:    "user",
			Content: toolResults,
		})
		if p.checkpoint != nil {
			p.checkpoint(messages)
		}
	}

	return "Max tool call depth reached.", nil
}

// startClone creates a branch session and runs the prompt on it. When a
// notifier is available, the spawn runs asynchronously in a background
// goroutine and delivers its result via the notifier. When notifier is nil, it
// falls back to synchronous execution (for tests).
func (s *Spawner) startClone(ctx context.Context, name, prompt string, persistent bool) (ToolResult, error) {
	deps := s.deps
	parentSession := SessionKeyFromContext(ctx)
	// Nesting is decided by the spawn depth limit, checked by the spawn tool
	// (#3061).
	if parentSession == "" {
		return ToolResult{}, fmt.Errorf("spawn inherit: no parent session in context")
	}

	// Create branch with NoResetHook (ephemeral session).
	branchKey, ok, err := deps.Sessions.ForkSession(ctx, parentSession, BranchOptions{
		NoResetHook:         true,
		BranchType:          "spawn",
		Persistent:          persistent,
		OrientationTemplate: deps.OrientationTemplate,
	})
	if err != nil {
		return ToolResult{}, fmt.Errorf("spawn inherit: fork: %w", err)
	}
	if !ok {
		return ToolResult{}, fmt.Errorf("spawn inherit: backend cannot fork this session")
	}

	// The branch is not no_compact: a background spawn compacts on its own
	// curve, lazily, with its notices in the log only (#3316,
	// agent/spawn_compaction.go).

	agent := s.agentFn()
	if agent == nil {
		return ToolResult{}, fmt.Errorf("spawn inherit: agent not available")
	}

	spawnLog.Infof("inherit branch=%s parent=%s prompt=%d chars",
		branchKey, parentSession, len(prompt))

	// Async path: launch goroutine, return immediately.
	if deps.Notifier != nil {
		return s.launchBackground(ctx, agent, parentSession, RunningSpawn{BranchKey: branchKey, Name: name}, prompt)
	}

	// Synchronous fallback (nil notifier — for tests).
	if err := s.slots.acquire(ctx); err != nil {
		return ToolResult{}, err
	}
	defer s.slots.release()

	spawnCtx, cancel := buildSpawnContext(ctx, branchKey, false)
	defer cancel()

	buf := turnevent.NewBufferSink()
	spawnCtx = turnevent.WithSink(spawnCtx, buf)
	if err := agent.HandleMessage(spawnCtx, branchKey, []string{prompt}, nil); err != nil {
		return ToolResult{}, fmt.Errorf("spawn inherit: %w", err)
	}
	if buf.FinalText() == "" {
		return TextResult("(empty response)"), nil
	}
	return TextResult(buf.FinalText()), nil
}

// launchBackground registers a background spawn on its branch (running holds
// the branch key and, for a character spawn, Character and SpawnModel) and
// starts its first run; the tool returns at once with where it runs.
//
// At the spawn limit ([tools] max_concurrent_spawns) it does not wait for a
// slot (#3235): it registers the spawn as queued, returns at once saying so,
// and starts the run when its slot comes (startWhenSlotFree).
func (s *Spawner) launchBackground(ctx context.Context, agent SpawnAgent, parent string, running RunningSpawn, prompt string) (ToolResult, error) {
	deps := s.deps
	wait := s.slots.reserve() // nil: it holds a slot now
	// Registered before the goroutine starts, so a /stop that lands at
	// once still finds it (#2139).
	spawnCtx, cancel := s.runContext(ctx, running, true)
	noteSpawnBooking(ctx, running.BranchKey, "", false) // its branch holds its spend (#2992)
	running.ID = spawnIDFor(ctx)
	running.Description = spawnDescription(prompt)
	running.Started = time.Now()
	if running.Mode == "" {
		running.Mode = spawnModeClone
	}
	running.SpawnerUnattended = deps.turnUnattended(parent)
	running.Depth = s.callerSpawnDepth(ctx) + 1
	if h := s.hostOf(running); h != nil {
		running.Model = h.backgroundModel(running)
	}
	deps.Tracker.addWithPrompt(parent, running, cancel, prompt)
	// The start line naming both its id and its name: a spawn name a user
	// quotes greps straight to the id its lifecycle lines carry (#3167).
	spawnLog.Infof("background spawn=%s name=%q mode=%s agent=%q branch=%s parent=%s prompt=%d chars",
		running.ID, oneLine(running.Name), running.Mode, running.Agent, running.BranchKey, parent, len(prompt))
	if wait != nil {
		deps.Tracker.setQueued(parent, running.ID, true)
	}
	deps.Tracker.appendLog(parent, running.ID, "prompt", prompt)
	if deps.Observer != nil {
		deps.Observer.SpawnStarted(parent, running, prompt)
		if wait != nil {
			s.showQueued(parent, running.ID, true)
		}
	}
	kind := "Spawn"
	if running.Character {
		kind = "Character spawn"
	}
	if running.Agent != "" {
		kind += " as " + running.Agent
	}
	// The model gets the label first (#3357), then the task; the tracker,
	// log and app keep what the parent wrote.
	texts := []string{spawnMessageLabel(parent) + s.hostOf(running).withSteerNotice(prompt)}
	if wait != nil {
		held, waiting, limit := s.slots.counts()
		spawnLog.Infof("spawn=%s branch=%s parent=%s queued: %d running, limit %d, %d queued (itself included)",
			running.ID, running.BranchKey, parent, held, limit, waiting)
		deps.Tracker.appendLog(parent, running.ID, "message", fmt.Sprintf("(queued: %d spawn runs going, limit %d)", held, limit))
		go s.startWhenSlotFree(wait, agent, parent, running, texts, spawnCtx, cancel, true) //nolint:gosec // G118: a background spawn is detached from the tool call by design (runContext)
		queued := fmt.Sprintf("%s QUEUED, not started: %d spawn runs are going and the limit ([tools] max_concurrent_spawns) is %d; %d spawn(s) queued, this one included. It starts by itself when a slot frees.\nName: %s\nSpawn: %s\nBranch: %s\nPrompt: %s\nResults will be delivered when complete. spawn_status shows it as queued until it starts; spawn_send queues a message for it; spawn_stop takes it off the queue.\nBackground ID: %s",
			kind, held, limit, waiting, running.Label(), running.ID, running.BranchKey, truncatePromptPreview(prompt), spawnBackgroundID(running))
		return TextResult(queued), nil
	}
	pending := fmt.Sprintf("%s started in background.\nName: %s\nSpawn: %s\nBranch: %s\nPrompt: %s\nResults will be delivered when complete. Send it more with spawn_send; check on it with spawn_status (by its name or id).",
		kind, running.Label(), running.ID, running.BranchKey, truncatePromptPreview(prompt))
	return s.runBackground(ctx, agent, parent, running, texts, spawnCtx, cancel, pending)
}

// startWhenSlotFree runs a queued background spawn (#3235) once wait grants
// its slot: from then on it runs, and reports, as one that started at once.
// firstRun: its first run; false for a finished spawn spawn_send resumed at
// the limit (#3244), which keeps its start time.
// A stop while it waits ends the wait: the spawn ends stopped and reports so,
// without a run. A shutdown leaves it, and its persisted record, for the next
// process to resume.
func (s *Spawner) startWhenSlotFree(wait func(context.Context) error, agent SpawnAgent, parent string, running RunningSpawn,
	texts []string, spawnCtx context.Context, cancel context.CancelFunc, firstRun bool) {
	tr, id := s.deps.Tracker, running.ID
	if err := wait(spawnCtx); err != nil {
		cancel()
		end := tr.finishOrNext(parent, id, true)
		if end.interrupted {
			spawnLog.Infof("spawn=%s branch=%s cut short by shutdown while queued — left for the next process to resume", id, running.BranchKey)
			return
		}
		if end.handedOff != nil {
			// A run on its branch took it over; that run reports.
			end.handedOff.tookOver()
			return
		}
		if end.stopped {
			tr.setOutcome(parent, id, "stopped")
		} else {
			tr.setOutcome(parent, id, "failed")
			tr.appendLog(parent, id, "error", err.Error())
		}
		if s.deps.Observer != nil {
			s.deps.Observer.SpawnEnded(parent, id)
		}
		s.deliver(parent, id, s.resultMessage(parent, id, running.BranchKey, end.stopped, err, "", end.dropped))
		s.startWake(parent, id)
		s.closeBranch(running)
		return
	}
	tr.startQueued(parent, id, firstRun)
	s.showQueued(parent, id, false)
	tr.appendLog(parent, id, "message", "(started: a spawn slot freed)")
	spawnLog.Infof("spawn=%s branch=%s parent=%s got a spawn slot: starting", id, running.BranchKey, parent)
	// Messages sent while it was queued go with its task, in order.
	texts = append(texts, tr.drainPending(parent, id)...)
	_, _ = s.runBackground(context.Background(), agent, parent, running, texts, spawnCtx, cancel, "")
}

// withSteerNotice adds to a background spawn's task the paragraph its backend
// declares for how a mid-turn spawn_send looks (#2833). It goes to the model
// only: the tracker, the log and the app keep what the parent wrote. nil
// receiver: the spawn's agent is gone, so there is no backend to ask.
func (s *Spawner) withSteerNotice(task string) string {
	if s == nil || s.deps.Delegated == nil || s.deps.Delegated.Spec.SpawnSteerNotice == "" {
		return task
	}
	return task + "\n\n" + s.deps.Delegated.Spec.SpawnSteerNotice
}

// startBackgroundCharacter runs a character spawn in the background (#2643):
// on a fresh branch of the caller (SpawnDeps.CharacterBranch: the agent's own
// prompt, tools and permission rules, none of this conversation, nobody to
// answer an ask), run, steered, checked on, resumed and persisted exactly
// as a clone is.
//
// host runs it: s, or for a spawn as another agent (#2662) that agent's
// Spawner, whose agent runs the turns on a fresh branch of its cross-agent
// root. The caller (s) tracks it and gets its result.
func (s *Spawner) startBackgroundCharacter(ctx context.Context, host *Spawner, name, prompt, model, effort string) (ToolResult, error) {
	parent := SessionKeyFromContext(ctx)
	// Nesting is decided by the spawn depth limit, checked by the spawn tool
	// (#3061).
	if parent == "" {
		return ToolResult{}, fmt.Errorf("spawn character: no parent session in context")
	}
	if host.deps.CharacterBranch == nil || s.deps.Notifier == nil {
		return ToolResult{}, fmt.Errorf("spawn character: %s cannot run a character spawn in the background", host.deps.AgentID)
	}
	agent := host.agentFn()
	if agent == nil {
		return ToolResult{}, fmt.Errorf("spawn character: agent %s not available", host.deps.AgentID)
	}
	running := RunningSpawn{Name: name, Character: true, SpawnModel: model, SpawnEffort: effort, Mode: spawnModeCharacter}
	branchParent := parent
	if host != s {
		running.Agent = host.deps.AgentID
		branchParent = session.CrossAgentSpawnRoot(host.deps.AgentID)
	}
	branchKey, err := host.deps.CharacterBranch(ctx, branchParent, model, effort)
	if err != nil {
		return ToolResult{}, fmt.Errorf("spawn character: create branch: %w", err)
	}
	running.BranchKey = branchKey
	// The account its gate approved, on the agent that runs it (#3292;
	// the target's pool for a spawn as another agent, #3297).
	host.bindSpawnAccount(ctx, branchKey)
	spawnLog.Infof("background character branch=%s parent=%s agent=%q model=%q effort=%q prompt=%d chars",
		branchKey, parent, running.Agent, model, effort, len(prompt))
	return s.launchBackground(ctx, agent, parent, running, prompt)
}

// runBackground runs texts on the spawn's branch in a goroutine, holding a
// semaphore slot the caller already took, and delivers ONE [SPAWN RESULT] to
// the parent when the run ends (#2523 keeps that push as the only one). The
// spawn is already registered with the tracker under spawnCtx's cancel.
//
// Parent messages (spawn_send) that its turn did not take — the API turn
// drains them at tool boundaries through the Steerer below; a delegated turn
// gets them folded in by SteerTurn instead, or not at all if its turn had not
// started — run as a follow-up turn on the same branch before the result is
// delivered. A stopped, failed or timed-out run takes no follow-up.
func (s *Spawner) runBackground(ctx context.Context, agent SpawnAgent, parent string, running RunningSpawn,
	texts []string, spawnCtx context.Context, cancel context.CancelFunc, pendingResult string) (ToolResult, error) {
	tr, obs := s.deps.Tracker, s.deps.Observer
	id, branchKey := running.ID, running.BranchKey

	var result string
	var runErr error
	var stopped, interrupted, holdCold bool
	var quiet bool // its backend was closed on an expiring unanswered prompt: no result (#3149)
	var dropped int
	var handedOff *spawnAutonomousSink // a run on the branch took the spawn over (#3143)
	var handedOffAtLift bool           // ... at a usage hold's lift, the step cut by the hold
	var adriftAnswer string            // a paused spawn gone cold: what ran meanwhile
	var awaiting *spawnAwait           // its turn ended with background work running (#2728)
	signal := make(chan struct{})
	go func() {
		defer cancel()
		runCtx := turnevent.WithSteerer(spawnCtx, turnevent.SteererFunc(func() []string {
			return tr.drainPending(parent, id)
		}))
		pauser, _ := agent.(UsageHoldPauser)
		for {
			step := s.runSpawnStep(agent, pauser, runCtx, spawnCtx, parent, id, branchKey, texts)
			if step.resume {
				texts = step.texts
				continue
			}
			if step.handedOff != nil {
				// At a usage hold's lift: the step was cut by the hold
				// and has no result of its own.
				handedOff, handedOffAtLift = step.handedOff, true
				break
			}
			runErr, result, holdCold, adriftAnswer = step.err, step.result, step.cold, step.adriftAnswer
			force := runErr != nil || spawnCtx.Err() != nil || holdCold
			work := ""
			if !force {
				work = s.backgroundWork(running)
			}
			end := tr.finishRun(parent, id, force, work, result)
			if end.done {
				stopped, interrupted, dropped, handedOff, awaiting = end.stopped, end.interrupted, end.dropped, end.handedOff, end.awaiting
				break
			}
			for _, t := range end.next {
				tr.appendLog(parent, id, "message", "(follow-up turn) "+t)
			}
			texts = end.next
		}
		if handedOff != nil {
			// The spawn stays running: the run that took it over reports the
			// next result, and the prompts on the branch are that run's.
			handedOff.tookOver()
			close(signal)
			return
		}
		if awaiting != nil {
			// The spawn stays running until its background work ends
			// (#2728); the prompts on the branch may be that work's. The
			// wait holds the spawner's pending mark before this run's goes.
			s.startAwait(parent, running, awaiting)
			close(signal)
			return
		}
		// A prompt the run left unanswered (a stop cut the turn
		// while it waited) can no longer be answered: take it down from the
		// spawner's chat (#2684).
		if h := s.hostOf(running); h != nil && h.deps.ClearPrompts != nil {
			h.deps.ClearPrompts(branchKey)
		}
		switch {
		case interrupted:
			// foci is shutting down: the persisted record stays as it is
			// and the next process resumes the spawn (#2589).
			spawnLog.Infof("spawn=%s branch=%s cut short by shutdown — left for the next process to resume", id, branchKey)
			close(signal)
			return
		case holdCold:
			tr.setOutcome(parent, id, "stopped")
			tr.appendLog(parent, id, "error", spawnHoldColdText)
		case stopped:
			tr.setOutcome(parent, id, "stopped")
		case runErr != nil:
			tr.setOutcome(parent, id, "failed")
			tr.appendLog(parent, id, "error", runErr.Error())
			if quiet = promptReaped(runErr); quiet {
				s.endQuietly(parent, id, branchKey)
			}
		default:
			tr.setOutcome(parent, id, "completed")
		}
		if obs != nil {
			obs.SpawnEnded(parent, id)
		}
		close(signal)
		// After the result is on its way: the branch's backend is no longer
		// needed until a spawn_send resumes it. A paused spawn gone cold has
		// nothing in flight: its process is closed even with background work
		// in it (#3143 Q1, Dick 2026-11-16: "only in-flight work counts").
		// A stopped spawn's stop ends its branch itself, with the processes
		// it started (#3401).
		switch {
		case stopped && s.stopEndsBranch(running):
		case holdCold:
			s.closeBranchNow(running)
		default:
			s.closeBranch(running)
		}
	}()

	return RunInBackground(ctx, BackgroundParams{
		SessionKey:    parent,
		Notifier:      s.deps.Notifier,
		ThresholdSecs: 0, // always async
		Done:          signal,
		NotifyMessage: func() string {
			if interrupted || handedOffAtLift || quiet || awaiting != nil {
				return ""
			}
			if holdCold {
				return spawnHoldColdResult(spawnResultHead(running.Label(), branchKey, id), adriftAnswer)
			}
			return s.resultMessage(parent, id, branchKey, stopped, runErr, result, dropped)
		},
		Deliver: func(msg string) {
			s.deliver(parent, id, msg)
			// Reports from its own spawns that could not wake it while it
			// was being stopped, or arrived as it ended, go now (#3163).
			s.startWake(parent, id)
		},
		Cleanup:       s.slots.release,
		ID:            spawnBackgroundID(running),
		PendingResult: TextResult(pendingResult),
	})
}

// closeBranch closes the backend of a background spawn's branch whose run has
// ended (SpawnDeps.CloseBranch), on the agent that runs it.
func (s *Spawner) closeBranch(running RunningSpawn) {
	if h := s.hostOf(running); h != nil && h.deps.CloseBranch != nil {
		h.deps.CloseBranch(running.BranchKey)
	}
}

// closeBranchNow closes the backend of a background spawn's branch whose run
// has ended even when it is not idle (SpawnDeps.CloseBranchNow), or as
// closeBranch when that is not wired.
func (s *Spawner) closeBranchNow(running RunningSpawn) {
	if h := s.hostOf(running); h != nil && h.deps.CloseBranchNow != nil {
		h.deps.CloseBranchNow(running.BranchKey)
		return
	}
	s.closeBranch(running)
}

// promptReaped reports whether err ended a spawn's run because foci closed
// its branch while the turn waited on an unanswered prompt about to expire
// (delegator.ErrPromptReaped, #3149). Dick 2026-11-17: "reap in such a way
// that does not trigger a turn": such a run delivers no [SPAWN RESULT].
func promptReaped(err error) bool { return errors.Is(err, delegator.ErrPromptReaped) }

// endQuietly finishes the record of a spawn whose run promptReaped ended: no
// result is delivered, so none is kept for a restart to deliver either (the
// persisted row goes); spawn_status still shows it failed, with the reason in
// its log (#3149).
func (s *Spawner) endQuietly(parent, id, branchKey string) {
	spawnLog.Infof("spawn=%s branch=%s ended by closing its backend on an expiring unanswered prompt: no result delivered", id, branchKey)
	s.deps.Tracker.persist(parent, id)
}

// spawnBackgroundID is the Background ID a background spawn prints: its name,
// which spawn_send, spawn_status and spawn_stop accept (#2807). A spawn with
// no name (a record from before names, #2721) or a name the one-line ID
// cannot carry as typed (a line break or a run of spaces, which lookup
// matches exactly; only a record from before #2810 can hold one) prints its id
// instead: every printed ID resolves.
func spawnBackgroundID(running RunningSpawn) string {
	if running.Name != "" && oneLine(running.Name) == running.Name {
		return running.Name
	}
	return running.ID
}

// spawnResultHead opens every [SPAWN RESULT]: the spawn's name (label), its
// branch and its id.
func spawnResultHead(label, branchKey, id string) string {
	if branchKey == "" {
		// A one-shot resumed after a restart (#2979) has no branch.
		return fmt.Sprintf("[SPAWN RESULT] %s (spawn %s)", label, id)
	}
	return fmt.Sprintf("[SPAWN RESULT] %s — Branch %s (spawn %s)", label, branchKey, id)
}

// resultMessage is the [SPAWN RESULT] for one run of a background spawn that
// ended (not cut short by a shutdown): stopped, failed (runErr) or completed
// with result. The messages it kept for its spawner head it.
func (s *Spawner) resultMessage(parent, id, branchKey string, stopped bool, runErr error, result string, dropped int) string {
	tr := s.deps.Tracker
	info, _ := tr.spawnInfo(parent, id)
	head := spawnResultHead(info.Label(), branchKey, id)
	var msg string
	switch {
	case stopped:
		msg = fmt.Sprintf("%s was stopped by %s.", head, tr.stopper(parent, id))
	case runErr != nil:
		msg = fmt.Sprintf("%s failed:\n\n%v", head, runErr)
	default:
		if result == "" {
			result = "(empty response)"
		}
		msg = fmt.Sprintf("%s completed:\n\n%s", head, result)
	}
	// Messages to its spawner that had to wait (#2662) head it.
	if head := keptMessagesHead(id, tr.takeKept(parent, id)); head != "" {
		msg = head + msg
	}
	if dropped > 0 {
		msg += fmt.Sprintf("\n\n(%d message(s) sent with spawn_send arrived too late and were not delivered.)", dropped)
	}
	if n := tr.resumeCount(parent, id); n > 0 {
		msg += fmt.Sprintf("\n\n(This spawn was resumed %d time(s) after a foci restart.)", n)
	}
	return msg
}

// resolveSpawnGroup resolves a spawn call to (client, model, format) using the group resolver.
// The returned model is in developer/model_id format (e.g. "openrouter/stepfun/step-3.5-flash")
// so that buildParams can strip exactly one prefix level.
// userGroup is the user-provided group name (may be empty). defaultCallSite is the call site
// constant that determines the default group.
func resolveSpawnGroup(gr *config.GroupResolver, userGroup, defaultCallSite string, clientProvider provider.ClientProvider, fallbackClient provider.Client, fallbackModel, fallbackFormat string) (provider.Client, string, string) {
	var resolved *config.ResolvedModel
	if gr != nil {
		if userGroup != "" {
			resolved = gr.ResolveGroup(userGroup)
		}
		if resolved == nil {
			resolved = gr.ResolveCall(defaultCallSite)
		}
	}
	if resolved == nil {
		// Ungrouped call or nil resolver: use agent's model (keep developer/model_id
		// format so buildParams strips exactly once).
		return fallbackClient, fallbackModel, fallbackFormat
	}
	client := fallbackClient
	if clientProvider != nil {
		if c := clientProvider.GetClient(resolved.Endpoint, resolved.Format); c != nil {
			client = c
		}
	}
	return client, resolved.Developer + "/" + resolved.ModelID, resolved.Format
}

// runContext is buildSpawnContext for one run of a background spawn, marked
// as a character spawn's when it is one (WithSpawnCharacter).
func (s *Spawner) runContext(ctx context.Context, running RunningSpawn, detached bool) (context.Context, context.CancelFunc) {
	spawnCtx, cancel := buildSpawnContext(ctx, running.BranchKey, detached)
	if running.Character {
		spawnCtx = WithSpawnCharacter(spawnCtx)
	}
	return spawnCtx, cancel
}

// buildSpawnContext creates a cancellable spawn context on the branch's session.
func buildSpawnContext(ctx context.Context, branchKey string, detached bool) (context.Context, context.CancelFunc) {
	var baseCtx context.Context
	if detached {
		baseCtx = context.Background()
	} else {
		baseCtx = ctx
	}
	spawnCtx, cancel := context.WithCancel(baseCtx)
	spawnCtx = WithSessionKey(spawnCtx, branchKey)
	return spawnCtx, cancel
}

// truncatePromptPreview returns a truncated preview of the prompt (max 100 chars with ellipsis).
func truncatePromptPreview(prompt string) string {
	if len(prompt) > 100 {
		return prompt[:100] + "..."
	}
	return prompt
}
