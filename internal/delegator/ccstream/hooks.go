package ccstream

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"

	"foci/internal/delegator"
	"foci/internal/delegator/hookbin"
	"foci/internal/delegator/pretool"
	"foci/internal/delegator/stoprule"
	"foci/internal/log"
)

// ---------------------------------------------------------------------------
// CC hook integration
//
// Claude Code can't surface tool_result blocks on its stdout stream directly —
// tool execution happens internally and only the next assistant message (with
// the model's reaction) is emitted. To get per-tool completion signals foci
// installs PostToolUse and PostToolUseFailure hooks on each CC session that
// point at the bin/foci-cc-hook helper binary. CC invokes the hook after each
// tool execution, pipes a JSON envelope (tool_use_id, tool_name, response,
// error, agent_id, ...) into the binary's stdin, and captures the binary's
// stdout into a system/hook_response message on its stream-json output.
//
// Foci receives that hook_response message in OnSystem, parses the stdout
// field as the compact JSON our helper wrote, and dispatches to the current
// turns SessionEvents.OnToolEnd with the tool_use_id / tool_name / output /
// is_error fields. Sub-agent tool calls are filtered out by checking agent_id
// (non-empty = subagent) before dispatch.
//
// Install mechanism: CC accepts a `--settings <file-or-json>` CLI flag
// (claude-code/src/main.tsx:1000) that loads an additional settings source
// called "flagSettings". flagSettings is always enabled regardless of any
// --setting-sources filter (constants.ts:159), and hooks from multiple
// sources merge rather than replace, so foci can pass its hook config as
// a JSON string on CC's command line and it coexists automatically with
// the user's own settings.json / settings.local.json hooks.
//
// This is significantly simpler than mutating the user's settings.local.json
// would be: no read-modify-write cycle, no mutex for concurrent backends, no
// multi-backend file race, no user-hook merge logic, no crash orphans, no
// uninstall step. Each CC process gets its own --settings argv, so two foci
// backends running in the same workdir have no shared state at all.
//
// Multi-backend safety: each backend generates a unique install ID, bakes
// it into the hook command string (`"<path>" --install <id>`), and filters
// incoming hook_response events by install_id. Even though foci backends
// share a workdir and might race-observe each other's events in the
// presence of user-installed hooks, each backend only acts on events it
// originated. This is also the path that keeps user-authored PostToolUse
// hooks out of foci's tracker: they fire, CC emits hook_response messages,
// but the install_id filter drops them cleanly.
//
// PreToolUse rules (#2028): the same helper also enforces foci's configurable
// pretool rules (internal/delegator/pretool). The PreToolUse entry's matcher
// widens from "Agent" to "Agent|<every ruled tool>", and its command line
// gets the encoded rules via $FOCI_CC_PRETOOL_RULES on the CC process (#2414:
// CC logs each hook command line into the transcript, and the env is out of
// the agent's reach). A matching rule makes the helper emit
// hookSpecificOutput.permissionDecision="deny"; CC then skips the tool and
// hands the reason to the model as the tool's error result. The helper never
// emits "allow". The deny still reaches foci as a hook_response (with
// denied_rule set), which handleHookResponse logs.
//
// Stop rules (#2089): when the agent has stop rules, the same helper is also
// installed as a Stop hook with the rules in $FOCI_CC_STOP_RULES. It blocks the end
// of a turn whose final text announces work while nothing was launched (see
// internal/delegator/stoprule), and reports every verdict in its stdout, which
// handleHookResponse logs as stop_rule_eval. No rules, no Stop hook.
// ---------------------------------------------------------------------------

// hookCommandName is the binary filename foci looks for alongside foci-gw or
// on $PATH.
const hookCommandName = "foci-cc-hook"

// installIDFlag must match cmd/foci-cc-hook/main.go installIDFlag — it's
// the flag the helper binary parses from its own argv to extract the ID
// foci passes in. Kept as a constant in both places so rename refactors
// surface as build errors in the tests.
const installIDFlag = "--install"

// rulesEnv must match cmd/foci-cc-hook/main.go rulesEnv.
const rulesEnv = "FOCI_CC_PRETOOL_RULES"

// stopRulesEnv must match cmd/foci-cc-hook/main.go stopRulesEnv.
const stopRulesEnv = "FOCI_CC_STOP_RULES"

// maxRulesEnvBytes bounds one rules variable. Linux caps a single environment
// string at 128 KiB (MAX_ARG_STRLEN); past it execve fails with E2BIG and the
// CC process would not start, so an oversize rule set is truncated to fit.
const maxRulesEnvBytes = 120 * 1024

// hookTimeoutSeconds is the CC hook-script timeout foci configures. 10
// seconds is comfortable for the helper binary's ~10ms startup cost while
// still protecting against a pathological hang.
const hookTimeoutSeconds = 10

// Hook event names foci installs under.
const (
	eventPreToolUse         = "PreToolUse"
	eventPostToolUse        = "PostToolUse"
	eventPostToolUseFailure = "PostToolUseFailure"
	eventPermissionDenied   = "PermissionDenied"
	eventStop               = "Stop"
)

// agentToolMatcher scopes the PreToolUse hook to the Agent (subagent-spawn) tool
// plus any tool a pretool rule names, so ordinary tool calls don't each spawn
// an extra hook process.
const agentToolMatcher = "Agent"

// preToolMatcher is the PreToolUse matcher: Agent plus each ruled tool, joined
// with "|". CC treats a matcher of only [A-Za-z0-9_|] as an exact name list
// (verified live, CC 2.1.280: "Agent|Bash" fired for Bash), and
// pretool.ValidateLayer holds tool names to that alphabet.
func preToolMatcher(rules []pretool.Rule) string {
	if pretool.HasAnyTool(rules) {
		return "*" // a rule matches every tool (#3402)
	}
	names := []string{agentToolMatcher}
	for _, t := range pretool.ToolNames(rules) {
		if t != agentToolMatcher {
			names = append(names, t)
		}
	}
	return strings.Join(names, "|")
}

// newInstallID generates a short random identifier used to distinguish one
// backend's hook events from another's when multiple backends share a
// workdir or when the user has independently configured PostToolUse hooks.
// 8 bytes → 16 hex chars is plenty — collision risk is negligible compared
// to the probability of two backends installing in the same nanosecond, and
// even a collision only causes one backend to mis-filter (harmless with
// idempotent tracker updates).
func newInstallID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// buildHookCommand composes the shell command string foci writes into the
// hook settings JSON. The binary path is double-quoted so paths containing
// spaces survive bash parsing; the install ID is appended as an argv pair.
func buildHookCommand(hookPath, installID string) string {
	return fmt.Sprintf("%q %s %s", hookPath, installIDFlag, installID)
}

// ---------------------------------------------------------------------------
// Hook settings JSON build
// ---------------------------------------------------------------------------

// hooksConfig mirrors the "hooks" sub-tree of CC's settings schema. Event
// name → list of matcher entries; each matcher has one or more hook
// commands. Unknown fields in individual hook entries are preserved via
// Extras so foci round-trips any existing shape without data loss. (foci
// no longer parses the user's settings.local.json, so this is only used
// to emit foci's own entries.)
type hooksConfig map[string][]hookMatcher

type hookMatcher struct {
	Matcher string     `json:"matcher,omitempty"`
	Hooks   []hookSpec `json:"hooks"`
}

type hookSpec struct {
	Type    string `json:"type"`
	Command string `json:"command,omitempty"`
	Prompt  string `json:"prompt,omitempty"`
	Shell   string `json:"shell,omitempty"`
	Timeout int    `json:"timeout,omitempty"`
	Async   bool   `json:"async,omitempty"`
}

// fociHookSpec builds the hookSpec foci installs for an event. hookCmd is
// the full command string (path + --install <id>) so every backend's spec
// is uniquely identifiable by its embedded install ID. Identical shape for
// both PostToolUse and PostToolUseFailure — the helper binary branches on
// hook_event_name internally.
func fociHookSpec(hookCmd string) hookSpec {
	return hookSpec{
		Type:    "command",
		Command: hookCmd,
		Timeout: hookTimeoutSeconds,
	}
}

// buildHookSettingsJSON returns a JSON string encoding a settings object
// containing PreToolUse, PostToolUse, PostToolUseFailure and PermissionDenied
// hook entries
// pointing at the given hook command. rules (may be empty) widen the PreToolUse
// matcher; stopRules, when present, add a Stop entry. The rules themselves
// travel in hookRulesEnv, never in the command (#2414). CC accepts this string via
// `--settings <json>` and loads it as an additional merged-in settings source.
// No filesystem I/O happens here — the caller passes the returned JSON as an
// argv to the claude subprocess.
func buildHookSettingsJSON(hookCmd string, rules []pretool.Rule, stopRules []stoprule.Rule) (string, error) {
	spec := fociHookSpec(hookCmd)
	allTools := []hookMatcher{{
		Matcher: "*",
		Hooks:   []hookSpec{spec},
	}}
	hooks := hooksConfig{
		// PreToolUse for the Agent tool (a precise subagent start) and the
		// tools pretool rules police.
		eventPreToolUse:         {{Matcher: preToolMatcher(rules), Hooks: []hookSpec{spec}}},
		eventPostToolUse:        allTools,
		eventPostToolUseFailure: allTools,
		// An auto-mode classifier denial fires neither Post hook, only this
		// one (#2184). It is rare, so "*" costs nothing on ordinary calls.
		eventPermissionDenied: allTools,
	}
	if len(stopRules) > 0 {
		// Stop takes no matcher.
		hooks[eventStop] = []hookMatcher{{Hooks: []hookSpec{spec}}}
	}
	top := map[string]any{"hooks": hooks}
	body, err := json.Marshal(top)
	if err != nil {
		return "", fmt.Errorf("marshal hook settings: %w", err)
	}
	return string(body), nil
}

// rulesEnvResult is hookRulesEnv's outcome: the environment to set, the rules
// that made it in (the settings JSON must be built from these, not the
// originals), and the names of rules dropped to fit the size limit.
type rulesEnvResult struct {
	env         map[string]string
	rules       []pretool.Rule
	stopRules   []stoprule.Rule
	droppedPre  []string
	droppedStop []string
}

// fitRules keeps rules, in order, while the base64(JSON array) encoding stays
// within max bytes, and skips (drops) any rule that would push it over. A
// smaller later rule can still fit after a large one is skipped, so as many
// rules as possible survive (#2416). Sizes are computed incrementally from each
// rule's own JSON; the caller re-encodes the kept set for the real value.
func fitRules[T any](rules []T, max int, name func(T) string) (kept []T, dropped []string, err error) {
	jsonLen := 2 // "[]"
	for _, r := range rules {
		body, merr := json.Marshal(r)
		if merr != nil {
			return nil, nil, merr
		}
		add := len(body)
		if len(kept) > 0 {
			add++ // comma
		}
		if (jsonLen+add)*4/3+2 > max {
			dropped = append(dropped, name(r))
			continue
		}
		jsonLen += add
		kept = append(kept, r)
	}
	return kept, dropped, nil
}

// hookRulesEnv encodes the pretool and stop rules into the environment
// variables foci-cc-hook reads. They go on the CC process env, not the hook
// command line, so CC's transcript logging of the command stays small and the
// agent's Bash cannot rewrite its parent's env. Empty rule sets set nothing.
// A set over maxRulesEnvBytes is truncated to the rules that fit (config order,
// skipping any that do not) rather than refused; the dropped names are
// reported in the result so the caller can fail loudly (#2416).
func hookRulesEnv(rules []pretool.Rule, stopRules []stoprule.Rule) (rulesEnvResult, error) {
	res := rulesEnvResult{env: map[string]string{}}
	var err error
	if res.rules, res.droppedPre, err = fitRules(rules, maxRulesEnvBytes, func(r pretool.Rule) string { return r.Name }); err != nil {
		return res, fmt.Errorf("encode pretool rules: %w", err)
	}
	if res.stopRules, res.droppedStop, err = fitRules(stopRules, maxRulesEnvBytes, func(r stoprule.Rule) string { return r.Name }); err != nil {
		return res, fmt.Errorf("encode stop rules: %w", err)
	}
	if len(res.rules) > 0 {
		enc, err := pretool.Encode(res.rules)
		if err != nil {
			return res, fmt.Errorf("encode pretool rules: %w", err)
		}
		res.env[rulesEnv] = enc
	}
	if len(res.stopRules) > 0 {
		enc, err := stoprule.Encode(res.stopRules)
		if err != nil {
			return res, fmt.Errorf("encode stop rules: %w", err)
		}
		res.env[stopRulesEnv] = enc
	}
	for k, v := range res.env {
		if len(v) > maxRulesEnvBytes { // fitRules' estimate is exact-or-high; this is the backstop
			return res, fmt.Errorf("%s is %d bytes after truncation, over the %d byte environment limit", k, len(v), maxRulesEnvBytes)
		}
	}
	return res, nil
}

// ---------------------------------------------------------------------------
// Backend lifecycle
// ---------------------------------------------------------------------------

// prepareHooks resolves the helper binary, generates a unique install ID,
// and returns the JSON settings string to pass to CC via `--settings`.
// The second return value is the rules environment for the CC process. The last is false when hook install should be skipped
// entirely (binary not found on sibling or PATH, or JSON marshal failure);
// callers omit the `--settings` argv in that case and CC launches without
// foci's hooks. A Warn-level log explains the skip so operators running
// stripped builds can diagnose missing tool-result display in ccstream.
func (b *Backend) prepareHooks() (string, map[string]string, bool) {
	hookPath, err := hookbin.Resolve(hookCommandName)
	if err != nil {
		b.logger().Warnf("CC hook install skipped: %v (ccstream OnToolEnd events will not fire)", err)
		return "", nil, false
	}
	installID := newInstallID()
	hookCmd := buildHookCommand(hookPath, installID)
	var rules []pretool.Rule
	if b.preToolRules != nil {
		rules = b.preToolRules()
	}
	if b.depthLeaf {
		// First, so the size limit below never drops them (#2625).
		rules = append(depthLeafRules(), rules...)
	}
	if b.noTools {
		// First of all, for the same reason (#3402).
		rules = append(noToolsRules(), rules...)
	}
	var stopRules []stoprule.Rule
	if b.stopRules != nil {
		stopRules = b.stopRules()
	}
	// Rules over the env limit are truncated, not refused: the tracking hooks
	// and as many rules as fit still install, and the drop is an ERROR (which
	// the warnings queue forwards to the user) naming every rule lost (#2416).
	res, err := hookRulesEnv(rules, stopRules)
	if err != nil {
		b.logger().Errorf("CC hook install skipped, rules not enforced: %v", err)
		return "", nil, false
	}
	if len(res.droppedPre) > 0 || len(res.droppedStop) > 0 {
		b.logger().Errorf("CC hook rules exceed the %d byte env limit; truncated, NOT enforced: pretool rules %v (kept %d of %d), stop rules %v (kept %d of %d)",
			maxRulesEnvBytes, res.droppedPre, len(res.rules), len(rules), res.droppedStop, len(res.stopRules), len(stopRules))
	}
	rules, stopRules = res.rules, res.stopRules
	settingsJSON, err := buildHookSettingsJSON(hookCmd, rules, stopRules)
	if err != nil {
		b.logger().Warnf("CC hook install skipped: %v", err)
		return "", nil, false
	}
	rulesEnvVars := res.env

	b.mu.Lock()
	b.hookCmd = hookCmd
	b.hookInstallID = installID
	b.mu.Unlock()
	b.logger().Infof("CC hooks installed via --settings (install_id=%s pretool_rules=%d stop_rules=%d)", installID, len(rules), len(stopRules))
	return settingsJSON, rulesEnvVars, true
}

// ---------------------------------------------------------------------------
// hook_response stream dispatch
// ---------------------------------------------------------------------------

// hookResponseEnvelope is the system/hook_response message CC emits when a
// hook script completes. Stdout is the verbatim bytes the hook script wrote
// to its stdout — foci-cc-hook writes a compact hookScriptOutput JSON
// object there which we parse below. See claude-code src/cli/print.ts:655
// for the envelope's authoritative shape.
type hookResponseEnvelope struct {
	HookEvent string `json:"hook_event"`
	Stdout    string `json:"stdout"`
	ExitCode  int    `json:"exit_code"`
	Outcome   string `json:"outcome"`
}

// hookScriptOutput is the compact JSON foci-cc-hook writes to its stdout.
// Must stay in sync with cmd/foci-cc-hook/main.go's hookOutput type — they
// are the two sides of a stable contract.
//
// InstallID is echoed back from the hook command's argv (see
// buildHookCommand) so handleHookResponse can filter events belonging to
// this backend from events belonging to user-installed hooks or other
// foci backends in the same process.
type hookScriptOutput struct {
	HookEvent    string `json:"hook_event"`
	InstallID    string `json:"install_id,omitempty"`
	ToolUseID    string `json:"tool_use_id"`
	ToolName     string `json:"tool_name"`
	ToolInput    string `json:"tool_input,omitempty"`
	ToolResponse string `json:"tool_response,omitempty"`
	Error        string `json:"error,omitempty"`
	AgentID      string `json:"agent_id,omitempty"`
	IsError      bool   `json:"is_error"`
	DeniedRule   string `json:"denied_rule,omitempty"`
	// WhenErrors are pretool when-checks that failed open (#2034).
	WhenErrors []string `json:"when_errors,omitempty"`
	// DurationMS is CC's tool runtime; RuntimeShown means foci-cc-hook handed
	// it to the model as additionalContext (#2125).
	DurationMS   int64 `json:"duration_ms,omitempty"`
	RuntimeShown bool  `json:"runtime_shown,omitempty"`
	// HookSpecificOutput is read only for a deny's reason.
	HookSpecificOutput struct {
		PermissionDecisionReason string `json:"permissionDecisionReason"`
	} `json:"hookSpecificOutput"`
}

// handleHookResponse parses a system/hook_response envelope and dispatches
// to the sessions SessionEvents.OnToolEnd for PostToolUse and
// PostToolUseFailure events.
//
// Three filter layers before dispatch:
//  1. Hook event must be PreToolUse, PostToolUse, PostToolUseFailure or
//     PermissionDenied (Stop is diverted first to logStopVerdict) —
//     lifecycle hooks are silently ignored.
//  2. Install ID must match this backend's install ID. When user hooks
//     coexist with foci's via flagSettings + userSettings merging, each
//     fires its own hook_response; we only act on our own.
//  3. Sub-agent tool calls (agent_id non-empty) are filtered out — their
//     tool results belong to the sub-agent's own transcript rather than
//     the parent turn. A nested Agent PreToolUse is inspected first, to
//     record its parentage (#1554).
//
// Malformed stdout (parse failure) degrades gracefully: log at debug and
// drop the event, keeping the rest of the turn flowing.
func (b *Backend) handleHookResponse(raw json.RawMessage) {
	var env hookResponseEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return
	}
	if env.HookEvent == eventStop {
		b.logStopVerdict(env.Stdout)
		return
	}
	switch env.HookEvent {
	case eventPreToolUse, eventPostToolUse, eventPostToolUseFailure, eventPermissionDenied:
	default:
		return
	}
	if env.Stdout == "" {
		return
	}

	var parsed hookScriptOutput
	if err := json.Unmarshal([]byte(env.Stdout), &parsed); err != nil {
		b.logger().Debugf("hook_response: unparseable stdout: %v", err)
		return
	}
	if parsed.ToolUseID == "" {
		return
	}

	// Multi-source filter: only events emitted by a hook we installed
	// (carrying our install ID in their echoed stdout) belong to us.
	// Events from user-configured hooks — which coexist with foci's via
	// CC's source-merging — and hook events that arrive when foci never
	// installed a hook at all (prepareHooks skipped because the helper
	// binary wasn't found) are both dropped here. Requires exact match:
	// an empty ourInstallID means no match is ever possible, so every
	// hook event is correctly ignored when foci's install is inactive.
	b.mu.Lock()
	ourInstallID := b.hookInstallID
	b.mu.Unlock()
	if ourInstallID == "" || parsed.InstallID != ourInstallID {
		return
	}

	// A when-check failed open: the call was not denied by that rule. Logged
	// before the sidechain filter so a subagent's call is covered too.
	for _, e := range parsed.WhenErrors {
		b.logger().Warnf("pretool_when_error tool=%s tuid=%s agent_id=%s: %s",
			parsed.ToolName, parsed.ToolUseID, parsed.AgentID, e)
	}

	// A pretool rule refused this call. Checked before the sidechain filter so
	// a subagent's denied call is logged too.
	if parsed.DeniedRule != "" {
		b.logger().Infof("pretool_rule_deny rule=%s tool=%s tuid=%s agent_id=%s",
			parsed.DeniedRule, parsed.ToolName, parsed.ToolUseID, parsed.AgentID)
		if parsed.AgentID == "" {
			b.endDeniedCall(parsed.ToolUseID, parsed.ToolName, parsed.HookSpecificOutput.PermissionDecisionReason)
		}
		return
	}

	// CC's auto-mode classifier refused the call (#2184). Unlike a pretool
	// deny, the PreToolUse has already run, so a denied Agent's group is open.
	if env.HookEvent == eventPermissionDenied {
		b.logger().Infof("classifier_deny tool=%s tuid=%s agent_id=%s reason=%q",
			parsed.ToolName, parsed.ToolUseID, parsed.AgentID, parsed.Error)
		if parsed.AgentID == "" {
			b.endDeniedCall(parsed.ToolUseID, parsed.ToolName, parsed.Error)
		}
		return
	}

	// The model was told this call's runtime (#2125). Logged before the
	// sidechain filter so a subagent's slow calls are counted too; the log is
	// what measures the note's effect.
	if parsed.RuntimeShown {
		b.logger().Infof("tool_runtime_shown tool=%s tuid=%s agent_id=%s duration_ms=%d",
			parsed.ToolName, parsed.ToolUseID, parsed.AgentID, parsed.DurationMS)
	}

	// A Workflow run's agents are read for the ledger from the directory its
	// PostToolUse names (#2130), whoever invoked it: before the sidechain
	// filter, so a subagent's run books on that subagent's turn.
	if env.HookEvent == eventPostToolUse && parsed.ToolName == "Workflow" && !parsed.IsError {
		b.startWorkflowTail(parsed)
	}

	// Sidechain filter: sub-agent tool calls have a non-empty agent_id per
	// claude-code src/utils/hooks.ts:createBaseHookInput. Skip so they
	// don't fire OnToolEnd on the parent turn's tracker.
	//
	// One is read before it is dropped: a PreToolUse for an Agent call made BY a
	// subagent is a nested spawn (#1554), and its agent_id is the SPAWNER's task_id
	// (verified live, CC 2.1.280). Record the parentage so the grandchild's task_*
	// events, which carry none, are recognised later. It still returns: a nested
	// spawn opens no chit of its own and must not touch the parent turn's tracker.
	if parsed.AgentID != "" {
		if env.HookEvent == eventPreToolUse && parsed.ToolName == "Agent" {
			b.registerNestedAgent(parsed.ToolUseID, b.groupKeyForTask(parsed.AgentID))
		}
		return
	}

	se := b.sessionEvents.Load()

	// PreToolUse (installed only for the Agent tool) is the PRIMARY subagent START
	// signal — its tool_use id is the run's group key. This was originally
	// designed symmetrically with END (commit 1e1890e3: "a missing/broken hook
	// yields NEITHER"), but END was later moved off PostToolUse onto the native
	// task_notification stream event (a background Agent tool_use's PostToolUse
	// fires at launch, not completion — see verify-cc-stream-hooks/SKILL.md), and
	// text was always native too. That left START as the ONLY hook-only signal,
	// so a dropped/racing hook (~7% of background subagents under concurrent/
	// bursty dispatch, #1423) now uniquely orphans text+end with no start. #1425
	// restores the safety net with a fallback start at the first task_started
	// (handlers.go) — markSubagentStarted dedups so exactly one start goes out
	// regardless of which signal (hook or fallback) wins the race.
	if env.HookEvent == eventPreToolUse {
		if se != nil && se.OnSubagentStart != nil && parsed.ToolName == "Agent" {
			if !b.markSubagentStarted(parsed.ToolUseID) {
				// The initial Agent spawn is always run 1; carry its prompt so the app
				// can show what was asked at the top of the run view (#1355). Prefer the
				// stash (populated from the COMPLETE assistant-message tool_use block in
				// OnAssistant) over this hook payload's own prompt: the latter can arrive
				// BLANK for a large prompt that outraces the tool_use stream, which then
				// wins the start race and — via markSubagentStarted — suppresses the
				// fallback that would have carried the real prompt, silently orphaning it
				// (the client drops an empty prompt). The stash is authoritative and is
				// what the #1425 fallback already trusts. Fall back to the hook payload
				// only if the stash is somehow unset.
				input := json.RawMessage(parsed.ToolInput)
				prompt := b.getAgentPrompt(parsed.ToolUseID)
				if prompt == "" {
					prompt = delegator.ExtractAgentPrompt(input)
				}
				b.logger().Infof("subagent_start signal=agent_pre_tool_use group=%s", parsed.ToolUseID)
				se.OnSubagentStart(parsed.ToolUseID, delegator.ExtractToolDescription(input), prompt, 1)
				// Foreground transcript tailing is armed earlier, at the Agent
				// tool_use detection in OnAssistant (race-free vs task_started).
			}
		}
		return
	}

	// Tool delivery (OnToolEnd) goes through SessionEvents — always-live so
	// late tool results from a stacked turn don't drop. Post-tool nudges
	// are bookkeeping (require knowledge of the active turn's nudge
	// scheduler), so they read TurnEvents which may legitimately be nil
	// between turns.
	if se != nil && se.OnToolEnd != nil {
		output := parsed.ToolResponse
		if parsed.IsError && parsed.Error != "" {
			output = parsed.Error
		}
		se.OnToolEnd(parsed.ToolUseID, parsed.ToolName, output, parsed.IsError)
	}

	// The top-level Agent tool resolving. Only a DEPTH-1 Agent call gets here:
	// agent_id is empty only when the main thread made the call, and the sidechain
	// filter above returned for a nested one (whose agent_id names its spawner).
	if parsed.ToolName == "Agent" {
		// THIS HOOK NEVER STOPS A TAIL (#1934). Only the pending foreground
		// expectation is cleared. A BACKGROUND Agent tool_use resolves the instant
		// the task is launched (+0.03s, measured on CC 2.1.261), so anything
		// stopped here dies before CC has written the transcript; a FOREGROUND one
		// resolves ~30ms AFTER the subagent has genuinely ended, by which time
		// task_notification:completed is already stopping it. One stop site, both
		// kinds, in handlers.go.
		//
		// Two earlier attempts stopped the tail here. The first called finalize()
		// unconditionally under a comment claiming it was a "No-op for background /
		// untailed subagents" — untrue from 85f5ffb8, which began tailing every
		// subagent for its usage. The second (#1924) made it foreground-only, which
		// looked correct and was inert: the Agent tool backgrounds by default, so
		// every ordinary subagent was labelled foreground and killed anyway.
		b.subagentTails().clearPendingForeground(parsed.ToolUseID)
		if parsed.IsError && !b.taskBoundForGroup(parsed.ToolUseID) {
			b.endUnlaunchedAgent(parsed.ToolUseID)
		} else {
			b.logger().Infof("subagent_tool_resolved tuid=%s (NOT an end signal)", parsed.ToolUseID)
		}
	}

	// Fire any post-tool nudges the caller wants to inject for this tool.
	// Sends as a plain user message at the default queue priority "next".
	// CC's mid-turn drain at the next tool boundary
	// (claude-code's query.ts:1570-1589) folds the message as an
	// attachment to the current turn's tool_results — the model responds
	// in the same ask(), so the nudge response reaches OnText through
	// SessionEvents. No separate OnResult cycle.
	b.turnMu.Lock()
	turn := b.turnEvents
	b.turnMu.Unlock()
	if turn != nil && turn.PostToolNudgeFunc != nil {
		for _, text := range turn.PostToolNudgeFunc(parsed.ToolName, parsed.ToolInput, parsed.IsError) {
			if text == "" {
				continue
			}
			preview := text
			if len(preview) > 80 {
				preview = preview[:80] + "..."
			}
			if err := b.sendFold(trackedInput{text: "[user] " + text, source: "posttool-nudge"}, ""); err != nil {
				b.logger().Warnf("post-tool nudge SendUser failed: tool=%q err=%v preview=%q",
					parsed.ToolName, err, preview)
			} else {
				b.logger().Debugf("post-tool nudge sent: tool=%q is_error=%v bytes=%d preview=%q",
					parsed.ToolName, parsed.IsError, len(text)+len("[user] "), preview)
			}
		}
	}
}

// stopVerdict is the part of foci-cc-hook's Stop stdout (stopOutput in
// cmd/foci-cc-hook/main.go) that foci logs.
type stopVerdict struct {
	InstallID string `json:"install_id"`
	Decision  string `json:"decision"`
	Result    string `json:"stop_result"`
	Rule      string `json:"stop_rule"`
	Excerpt   string `json:"stop_excerpt"`
	Launches  int    `json:"stop_launches"`
	Error     string `json:"stop_error"`
}

// logStopVerdict logs one Stop-rule evaluation (#2089): every fire and every
// pass, so the rules' hit rate can be measured before they are tightened. A
// Stop hook_response from anyone else's hook is dropped by the install ID.
func (b *Backend) logStopVerdict(stdout string) {
	var v stopVerdict
	if stdout == "" || json.Unmarshal([]byte(stdout), &v) != nil {
		return
	}
	b.mu.Lock()
	ours := b.hookInstallID != "" && v.InstallID == b.hookInstallID
	b.mu.Unlock()
	if !ours {
		return
	}
	if v.Error != "" {
		b.logger().Warnf("stop_rule_eval result=%s rule=%s error=%q excerpt=%q", v.Result, v.Rule, v.Error, v.Excerpt)
		return
	}
	b.logger().Infof("stop_rule_eval result=%s rule=%s blocked=%t launches=%d excerpt=%q",
		v.Result, v.Rule, v.Decision == "block", v.Launches, v.Excerpt)
}

// endDeniedCall closes out a main-thread tool call that was refused: by a
// pretool rule, by CC's auto-mode classifier (#2184), or by foci's own answer
// to can_use_tool (#2187, endFociDeniedCall). CC fires NO
// PostToolUse or PostToolUseFailure for a denied call (verified live for a
// PreToolUse deny, CC 2.1.280; the classifier deny writes its tool_result
// directly, CC 2.1.289 bundle), so this is the call's only end signal: without
// it the tool display opened by OnToolStart never resolves, and a denied Agent
// or background Bash stays counted as pending work until the tracker's prune.
//
// A pretool deny preempts the Agent's PreToolUse start, so it has no group to
// end. A classifier or can_use_tool deny comes after it, so its group was
// opened and is ended here: no task ever starts, so no task_notification will.
func (b *Backend) endDeniedCall(toolUseID, toolName, reason string) {
	b.agents.Remove(toolUseID)
	if toolName == "Agent" {
		b.subagentTails().clearPendingForeground(toolUseID)
	}
	se := b.sessionEvents.Load()
	if se != nil && se.OnToolEnd != nil {
		se.OnToolEnd(toolUseID, toolName, reason, true)
	}
	if toolName == "Agent" && b.subagentStartEmitted(toolUseID) {
		b.logger().Infof("subagent_end signal=permission_denied group=%s run=1", toolUseID)
		if se != nil && se.OnSubagentEnd != nil {
			se.OnSubagentEnd(toolUseID, 1)
		}
	}
}

// endUnlaunchedAgent closes out a main-thread Agent call that errored before
// any task started (#2104), e.g. CC's "Concurrent subagent limit reached"
// refusal. Its PreToolUse already opened the group and OnAssistant tracked it,
// but with no task there is no task_notification to end either, so this
// errored result is the only end the group will get.
func (b *Backend) endUnlaunchedAgent(groupKey string) {
	b.agents.Remove(groupKey)
	if !b.subagentStartEmitted(groupKey) {
		b.logger().Infof("subagent_end suppressed=never_started signal=agent_error_no_task group=%s", groupKey)
		return
	}
	b.logger().Infof("subagent_end signal=agent_error_no_task group=%s run=1", groupKey)
	if se := b.sessionEvents.Load(); se != nil && se.OnSubagentEnd != nil {
		se.OnSubagentEnd(groupKey, 1)
	}
}

// logger returns a component-scoped logger for hook-related messages.
// Delegates to the backend's standard logger shape.
func (b *Backend) logger() *log.ComponentLogger {
	return log.NewComponentLogger(b.logComponent())
}
