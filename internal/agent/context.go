package agent

import (
	"context"
	"sync"
	"time"

	"foci/internal/convo"
	"foci/internal/delegator"
	"foci/internal/epdispatch"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/tools"
	"foci/internal/turnevent"
)

var platformTriggers sync.Map // trigger string → true

// RegisterPlatformTrigger registers a trigger as a messaging platform trigger.
// Platform triggers are identity-mapped (trigger == platform name) and are
// always user-initiated. Called from platform package init() functions.
func RegisterPlatformTrigger(trigger string) {
	platformTriggers.Store(trigger, true)
}

// IsPlatformTrigger reports whether trigger names a registered messaging
// platform (see RegisterPlatformTrigger) — the read side of the registration
// every messaging provider performs in its init().
func IsPlatformTrigger(trigger string) bool {
	_, ok := platformTriggers.Load(trigger)
	return ok
}

// turnMetadataKey is the context key for TurnMetadata.
type turnMetadataKey struct{}

// TurnMetadata carries platform-specific identity information through the agent turn.
// Set by the platform layer so the agent can log conversation entries without
// coupling to platform-specific types.
type TurnMetadata struct {
	UserID   string // platform-specific user identifier (e.g. Telegram user ID)
	Username string // display name / username
	ChatID   int64  // from platform message or session key
}

// WithTurnMetadata attaches TurnMetadata to a context.
func WithTurnMetadata(ctx context.Context, meta *TurnMetadata) context.Context {
	return context.WithValue(ctx, turnMetadataKey{}, meta)
}

// TurnMetadataFromContext extracts TurnMetadata from context (nil if absent).
func TurnMetadataFromContext(ctx context.Context) *TurnMetadata {
	meta, _ := ctx.Value(turnMetadataKey{}).(*TurnMetadata)
	return meta
}

// batchPurposeKey is the context key marking a turn as a batch run.
type batchPurposeKey struct{}

// withBatchPurpose marks ctx's turn as a batch run for purpose
// (delegator.BatchPurpose*). Set only by Agent.RunBatchTurn.
func withBatchPurpose(ctx context.Context, purpose string) context.Context {
	return context.WithValue(ctx, batchPurposeKey{}, purpose)
}

// batchPurposeFromContext returns the batch purpose, or "" for a normal turn.
func batchPurposeFromContext(ctx context.Context) string {
	s, _ := ctx.Value(batchPurposeKey{}).(string)
	return s
}

// triggerKey is the context key for the turn trigger type.
type triggerKey struct{}

// WithTrigger attaches a trigger label (e.g. "user", "keepalive") to a context.
func WithTrigger(ctx context.Context, trigger string) context.Context {
	return context.WithValue(ctx, triggerKey{}, trigger)
}

// TriggerFromContext extracts the trigger label from context (empty if absent).
func TriggerFromContext(ctx context.Context) string {
	s, _ := ctx.Value(triggerKey{}).(string)
	return s
}

// inSessionTurnKey marks a context whose caller runs inside the session's own
// turn: the post-turn phase of OrchestrateFullTurn (threshold compaction, the
// agent's compact_session request). The session is quiescent there (its turn
// has completed) and nothing else can start a turn on it, so a nested system
// turn runs by calling HandleMessage directly. A caller outside it (/compact,
// quiet-hours compaction, the usage hold) must go through the session's inbox
// to serialise with a user turn. See FireCompactionMemory (#3088).
type inSessionTurnKey struct{}

// WithInSessionTurn marks ctx as running inside the session's own turn.
func WithInSessionTurn(ctx context.Context) context.Context {
	return context.WithValue(ctx, inSessionTurnKey{}, true)
}

// InSessionTurn reports whether ctx was marked by WithInSessionTurn.
func InSessionTurn(ctx context.Context) bool {
	v, _ := ctx.Value(inSessionTurnKey{}).(bool)
	return v
}

// steerPrefKey is the context key for the sender's per-message steer/queue
// preference (Envelope.Steer). Set by RunTurn from the batch's first envelope
// so the turn transport can honour SteerNever: an explicitly-queued message
// must not fold into an in-flight turn and must not be consumed by the
// backend's typed-answer intercepts.
type steerPrefKey struct{}

// userInputKey is the context key marking a turn as carrying the user's own
// action through a non-interactive surface — a foci_ask answer (#2233).
// Unlike the human-source marker it changes ROUTING, not just bookkeeping: the
// delivery takes the user path and timing (steers a running turn, never held
// behind background work, folds as SourceUser), while the trigger stays
// "ask_grader" so the model still sees via=ask-grader.
type userInputKey struct{}

// WithUserInput marks ctx's message as the user's own input (an ask answer,
// #2233). Attached by the ask tool's user-input delivery route; read by the
// turn transport (RunInference) and the injection wiring (asUserInput).
func WithUserInput(ctx context.Context) context.Context {
	return context.WithValue(ctx, userInputKey{}, true)
}

// skipHoldsKey is the context key marking an injected message as one that
// skips the injection holds (#3114): a message within one agent (spawn to
// parent, spawn to spawn, send_to_session between the agent's own sessions,
// [SPAWN RESULT], [DEPTH RESULTS]) or an async tool result. Read by the
// injection wiring (cmd/foci-gw deliverToSessionChatThen), which sets
// InjectMeta.SkipHolds.
type skipHoldsKey struct{}

// WithSkipHolds marks ctx's injected message as one that skips the injection
// holds (#3114, see InjectMeta.SkipHolds).
func WithSkipHolds(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipHoldsKey{}, true)
}

// SkipHoldsFromContext reports whether ctx carries the skip-holds marker.
func SkipHoldsFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(skipHoldsKey{}).(bool)
	return v
}

// UserInputFromContext reports whether the turn's ctx carries the user-input
// marker (false if absent).
func UserInputFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(userInputKey{}).(bool)
	return v
}

// WithSteerPreference attaches a per-message steer preference to a context.
func WithSteerPreference(ctx context.Context, p platform.SteerPreference) context.Context {
	return context.WithValue(ctx, steerPrefKey{}, p)
}

// SteerPreferenceFromContext extracts the steer preference (SteerDefault if absent).
func SteerPreferenceFromContext(ctx context.Context) platform.SteerPreference {
	p, _ := ctx.Value(steerPrefKey{}).(platform.SteerPreference)
	return p
}

// humanSourceKey is the context key marking a turn as dispatched by a human
// through a surface that is not real-time interactive — the HTTP API's
// `"human": true` declaration (foci send/branch/command --human, #1130). It
// widens ONLY the user-activity write (recordTurnActivity): the trigger stays
// "user"/"branch", so the turn still does not steer an in-flight turn
// (isInteractiveTrigger is unchanged) and is still refused during shutdown
// drain. Absent = automated, exactly as before.
type humanSourceKey struct{}

// WithHumanSource marks ctx's turn as human-sent despite its non-interactive
// trigger. Attached by the HTTP send/branch handlers for requests that
// declared a human sender, and by RunTurn when any envelope in the batch
// carries Envelope.Human (a choice-carrying /send dispatches as a user
// envelope, #1318); see humanSourceKey.
func WithHumanSource(ctx context.Context) context.Context {
	return context.WithValue(ctx, humanSourceKey{}, true)
}

// HumanSourceFromContext reports whether the turn's ctx carries the
// human-source marker (false if absent).
func HumanSourceFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(humanSourceKey{}).(bool)
	return v
}

// receivedAtKey is the context key for the user-message receipt time.
type receivedAtKey struct{}

// WithReceivedAt attaches the platform receipt time to a context. Platform
// workers set this from the first message of the batched turn so the meta
// header reflects when the user actually sent the message, not the time it
// was drained out of the queue.
func WithReceivedAt(ctx context.Context, t time.Time) context.Context {
	return context.WithValue(ctx, receivedAtKey{}, t)
}

// ReceivedAtFromContext extracts the receipt time (zero Time if absent).
func ReceivedAtFromContext(ctx context.Context) time.Time {
	t, _ := ctx.Value(receivedAtKey{}).(time.Time)
	return t
}

// isUserTrigger returns true if the trigger represents a human-initiated message
// (typed via a messaging platform, spoken via voice, or sent via HTTP /send).
// Returns false for system-initiated triggers (keepalive, branch, cron, warnings, etc.).
func isUserTrigger(trigger string) bool {
	if IsPlatformTrigger(trigger) {
		return true
	}
	switch trigger {
	case "", "user", "voice":
		return true
	default:
		return false
	}
}

// isInteractiveTrigger reports whether a turn originates from real-time user
// input on an interactive surface: a registered messaging platform (telegram,
// discord, slack, app) or voice. Only these turns may steer — fold into an
// in-flight turn via the backend's mid-turn drain. Every other trigger is
// system-initiated — HTTP /send (foci send, cron), webhooks, wakes,
// inter-session notifies, error/restart injections, memory passes — and must
// wait gracefully for the in-flight turn to complete instead (the
// Inject(SourceSystem) retry loop in turn_delegated.go RunInference).
//
// Deliberately narrower than isUserTrigger: "user" (HTTP /send) and ""
// count as user-initiated for nudges and logging, but they are not
// real-time input and must never steer running work.
func isInteractiveTrigger(trigger string) bool {
	if IsPlatformTrigger(trigger) {
		return true
	}
	return trigger == "voice"
}

// typingAllowedFor reports whether a turn may drive the typing indicator.
// Dick's ruling (#2320): "typing should not be sent for turns that no user
// message started", so keepalive, reflection, memory passes, wakes, webhooks,
// notifies and error/restart injects run without one. Allowed: real-time
// interactive input (a platform trigger or voice, including a message the
// sender marked "queue"), the user's own ask answers, and the redelivery of a
// platform message a dead backend never read (it carries the message's refs;
// redelivered system input carries none).
func typingAllowedFor(ctx context.Context, trigger string) bool {
	if isInteractiveTrigger(trigger) || UserInputFromContext(ctx) {
		return true
	}
	if r := redeliveryFromContext(ctx); r != nil && len(r.Input.Refs) > 0 {
		return true
	}
	// DECISION POINT (chosen by Clutch, not yet ruled by Dick): foci send /
	// HTTP /send (trigger "user") and cron sends show no typing unless the
	// envelope carries the Human marker (a choice-carrying /send, #1318).
	// isUserTrigger counts "user" as human for nudges and logging, but no user
	// message started such a turn. To show typing for every foci send, return
	// true for trigger "user" here.
	return HumanSourceFromContext(ctx)
}

// workTurnTriggers are the triggers of the system turns that carry the user's
// own work (#3120, Dick 2026-11-14 Q57, "Work turns steer"): "user messages
// steer into turns started by a spawn result, inter-session reply, remind wake
// or compaction wake; keepalive, reflection and cron stay protected". The keys
// are the triggers those turns actually run under:
//   - async_notify: a [SPAWN RESULT], an async tool result, send_to_spawner,
//     and a send_to_session reply_to=caller message and its [SESSION RESPONSE]
//     relay (newAsyncNotifier);
//   - depth_results: a fanout's [DEPTH RESULTS], the spawn result of a
//     fanout tree;
//   - scheduled_wake: a foci_remind wake and the compaction wake
//     (compactionWakeTrigger);
//   - compaction-resume: the nudge that resumes the work a compaction cut
//     when no compaction wake follows (#845);
//   - jit_memory: memory notes foci found for a chat message (#3175). Its
//     turn delivers to the chat like the turn it follows; it must not hide
//     that chat's flow from the user, so user input steers into it.
//
// A turn under one of these is a work turn only while its output reaches the
// session's chat (isWorkTurn): the reply_to=caller target turn, whose output
// is captured for the caller, stays protected, or a message folded into it
// would be answered to the caller instead of the user.
var workTurnTriggers = map[string]bool{
	"async_notify":        true,
	"depth_results":       true,
	"scheduled_wake":      true,
	TriggerScheduledCheck: true,
	"compaction-resume":   true,
	TriggerJITMemory:      true,
}

// isWorkTurn reports whether ts is a work turn (workTurnTriggers): a system
// turn that user input and messages within the agent may steer into, like a
// user turn. Its sink must deliver to a platform chat.
func isWorkTurn(ts *TurnState) bool {
	return workTurnTriggers[ts.Trigger] && turnevent.SinkFromContext(ts.Ctx).DeliversToPlatform()
}

// TriggerKeepalive is the trigger label of a keepalive pass. An in-place
// delegated keepalive injects under the periodic branch type of the same name
// (injectInPlace → EnqueueInjectWait("keepalive")), so one constant identifies
// it at both the inbox gate and the backend's exclusive begin. The pending-work
// exemptions key on the trigger, never on prompt text (#2233).
const TriggerKeepalive = "keepalive"

// isKeepaliveTrigger reports whether trigger names a keepalive pass.
func isKeepaliveTrigger(trigger string) bool {
	return trigger == TriggerKeepalive
}

// unattendedTriggers is THE list of triggers whose turns run with nobody to
// answer a permission ask (Dick 2026-10-27). The backend answers such an ask
// itself from foci's auto-approve rules: allowed when a rule permits it,
// denied otherwise (delegator.TurnEvents.Unattended). The keys are the trigger
// values that actually reach the turn:
//   - the periodic self-maintenance passes, dispatched under their branch type
//     (buildBranchFunc → WithTrigger(branchType)): keepalive, background,
//     reflection, consolidation (also a batch purpose);
//   - the memory passes: compaction_memory (FireCompactionMemory) and
//     session_end_memory (RunSessionEndMemory);
//   - webhook: an inbound webhook POST, authenticated by its API key;
//   - foci's own batch purposes (RunBatchTurn triggers a batch turn as its
//     purpose). ccstream and opencode already treat a batch session as
//     unattended via SkipPermissions, but codex does not read SkipPermissions,
//     so without these entries a codex batch ask would land in the owner's
//     chat. The spawn purposes are not listed (#2684): a spawn's asks go up to
//     its spawner, unless the spawner itself was unattended
//     (DelegatedManager.isUnattendedSession).
//
// Deliberately an allowlist, not "every non-user trigger": a turn someone may
// be watching must keep prompting. Not listed, so they prompt as before:
// platform/voice/HTTP-send input, redelivery (the user's own message re-sent
// after a crash), branch (foci branch / HTTP /branch), autonomous runs,
// async_notify, session_notify and the other inter-session injections.
var unattendedTriggers = map[string]bool{
	TriggerKeepalive:                      true,
	"background":                          true,
	"reflection":                          true,
	delegator.BatchPurposeConsolidation:   true,
	"compaction_memory":                   true,
	"session_end_memory":                  true,
	"webhook":                             true,
	delegator.BatchPurposeNudgeExtraction: true,
	delegator.BatchPurposeSummary:         true,
	delegator.BatchPurposePromptDiff:      true,
	delegator.BatchPurposeJITJudge:        true, // a JIT judge fork runs no tool (#3402)
}

// backgroundCallTriggers are the triggers of agent turns nobody waits for:
// the lowest tier on a local endpoint (#3019, Dick's ruling Q60: "Lowest:
// they wait behind summaries" for keepalive, reflection, memory
// consolidation and similar background agent work). They are the periodic
// self-maintenance passes (buildBranchFunc's branch types), the memory passes
// and the nudge extraction batch.
var backgroundCallTriggers = map[string]bool{
	TriggerKeepalive:                      true,
	"background":                          true,
	"reflection":                          true,
	delegator.BatchPurposeConsolidation:   true,
	"compaction_memory":                   true,
	"session_end_memory":                  true,
	delegator.BatchPurposeNudgeExtraction: true,
}

// mediumCallTriggers are the triggers of agent turns that automation, not a
// person at a chat, started: the middle tier on a local endpoint (#3023,
// Dick 2026-11-10: "Cron and webhook should be medium priority"; "Messages
// and reminders: medium"; #3025, "Cron branch medium"). They are an HTTP
// /send (foci send, cron; trigger "user"), an HTTP /branch (foci branch, cron;
// trigger "branch"), an inbound webhook, an agent-to-agent message
// (send_to_session, "session_notify") and a reminder wake (foci_remind wake,
// "scheduled_wake"). A /send with a delivery choice runs with trigger "" and
// is marked by withHTTPSend instead. A /send or /branch that declares a human
// sender (--human, the human-source marker) stays High. A Medium agent call has no replacement
// key: it is never dropped or replaced while it waits, unlike a chat-name or
// section check.
var mediumCallTriggers = map[string]bool{
	"user":                true,
	"branch":              true,
	"webhook":             true,
	"session_notify":      true,
	"scheduled_wake":      true,
	TriggerScheduledCheck: true,
}

// CallTier is the dispatch tier of a model call made under ctx on a local
// endpoint (internal/epdispatch): Low for a background agent turn
// (backgroundCallTriggers), Medium for an automated one (mediumCallTriggers),
// High for everything else: the user's messages (platform, voice, a
// human-declared /send or /branch, an ask answer) and the triggers listed in
// neither (async_notify, redelivery, depth, autonomous runs, restart and
// warning injections, the compaction summary and prompt diff batches, spawns).
func CallTier(ctx context.Context) epdispatch.Tier {
	trigger := TriggerFromContext(ctx)
	switch {
	case backgroundCallTriggers[trigger]:
		return epdispatch.Low
	case (mediumCallTriggers[trigger] || httpSendFromContext(ctx)) && !HumanSourceFromContext(ctx) && !UserInputFromContext(ctx):
		return epdispatch.Medium
	}
	return epdispatch.High
}

// httpSendKey is the context key marking a turn as an HTTP /send that runs
// as a user envelope (a delivery choice, #1318; RunTurn via SendDriver). Its
// trigger is "", so CallTier reads this marker instead.
type httpSendKey struct{}

func withHTTPSend(ctx context.Context) context.Context {
	return context.WithValue(ctx, httpSendKey{}, true)
}

func httpSendFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(httpSendKey{}).(bool)
	return v
}

// isUnattendedTrigger reports whether a turn with this trigger has nobody to
// answer a permission ask (see unattendedTriggers).
func isUnattendedTrigger(trigger string) bool {
	return unattendedTriggers[trigger]
}

// turnUnattended reports whether the turn has nobody to answer a permission
// ask: its trigger is unattended, or its session is (an unattended batch,
// DelegatedManager.isUnattendedSession; or any spawn, a clone included, whose
// spawner's turn was unattended, #2684). It is TurnEvents.Unattended, and
// what TurnUnattended reports while the turn runs.
func (a *Agent) turnUnattended(ts *TurnState) bool {
	if isUnattendedTrigger(ts.Trigger) || a.DelegatedManager.isUnattendedSession(ts.SessionKey) {
		return true
	}
	sp, ok := tools.SpawnOfSession(ts.SessionKey)
	return ok && sp.SpawnerUnattended
}

// isMemoryTrigger reports whether a turn is a memory-formation pass —
// reflection, end-of-session memory or pre-compaction memory — rather than
// substantive activity.
//
// On delegated (CC) agents these passes inject into the *main* session, so a
// turn running them bumps that session's last_activity_at. Counting them as
// activity would defeat the reflection-skip guard
// (Agent.SessionIndex.ReflectionRedundant): a reflection would forever look
// like "new activity since the last reflection", so the next /reset would
// always fire a redundant reflection. These triggers are therefore excluded
// from last_activity_at bumps (see countsAsActivity).
//
// Note: this is deliberately narrow. Background work, branch, and cron turns
// DO count as activity — autonomous work is worth reflecting on. Only the
// reflection/memory passes themselves are excluded here, because only they
// would self-trigger the guard. Keepalive is excluded separately, by
// countsAsActivity.
func isMemoryTrigger(trigger string) bool {
	switch trigger {
	case "reflection", "session_end_memory", "compaction_memory":
		return true
	default:
		return false
	}
}

// countsAsActivity reports whether a turn with this trigger is session
// activity: whether it may advance last_activity_at and fire the OnActivity
// hooks. Memory-formation passes are not (isMemoryTrigger), and neither is a
// keepalive: it is cache maintenance, not work, and an in-place keepalive runs
// on the parent session itself, where counting it would make an idle session
// look active to the reflection guard and the activity gate (Dick 2026-10-22,
// #2446). A keepalive's model response still stamps last_cache_touch —
// warming the cache is its whole purpose (#2509: from the response, not the
// turn).
//
// A JIT judge fork's turn (#3402) is not activity either: it is foci's own
// check on a throwaway fork, so it must not make anything look active to the
// reflection guard or any other session machinery.
func countsAsActivity(trigger string) bool {
	return !isMemoryTrigger(trigger) && !isKeepaliveTrigger(trigger) && trigger != delegator.BatchPurposeJITJudge
}

// nonDeliveredTurnKinds is THE rule for which turns the conversation DB
// records (#2060, Dick 2026-09-28; applied at every record site by #2094). It
// lists the triggers of turns whose output is not delivered to a chat:
//   - true: recorded, each row tagged turn_kind=<trigger> so search can tell it
//     from chat;
//   - false: not recorded at all, neither the prompt (recv), the text nor the
//     thinking. Keepalive and compaction memory by ruling; the batch utility
//     purposes because they are one-shot helper calls, not the agent's work.
//
// A trigger absent from the map is an ordinary turn (platform message, /send,
// cron, webhook, agent inject, ...) and is recorded untagged. The keys are the
// trigger values that actually reach the turn: the branch types the periodic
// runner passes (buildBranchFunc → WithTrigger(branchType)), "session_end_memory"
// (RunSessionEndMemory), "compaction_memory" (FireCompactionMemory), the batch
// purpose (RunBatchTurn triggers a batch as its purpose; consolidation is also
// a periodic branch type) and "branch" (the /branch endpoint).
var nonDeliveredTurnKinds = map[string]bool{
	"reflection":                          true,
	"session_end_memory":                  true,
	"background":                          true,
	delegator.BatchPurposeConsolidation:   true,
	"branch":                              true,
	"keepalive":                           false,
	"compaction_memory":                   false,
	delegator.BatchPurposeNudgeExtraction: false,
	delegator.BatchPurposeSummary:         false,
	delegator.BatchPurposePromptDiff:      false,
	delegator.BatchPurposeJITJudge:        false, // a throwaway fork's check (#3402)
}

// turnRecorded reports whether a turn with this trigger is recorded in the
// conversation DB at all (see nonDeliveredTurnKinds).
func turnRecorded(trigger string) bool {
	recorded, listed := nonDeliveredTurnKinds[trigger]
	return !listed || recorded
}

// recordedTurnKind returns trigger when it names a recorded non-delivered turn
// kind (nonDeliveredTurnKinds), else "". The result is the conversation row's
// turn_kind tag.
func recordedTurnKind(trigger string) string {
	if nonDeliveredTurnKinds[trigger] {
		return trigger
	}
	return ""
}

// recordTurnEntry writes e to the conversation DB for a turn with this
// trigger, applying nonDeliveredTurnKinds: nothing for an unrecorded kind,
// otherwise e tagged with the turn's kind. Every row a turn writes from its
// TurnState goes through here, so the rule has one enforcement point.
// loggingSink rows need no check: that sink is only attached to delivered
// turns and, via recordedTurnKind, to recorded non-delivered kinds.
func recordTurnEntry(trigger string, e convo.Entry) {
	if !turnRecorded(trigger) {
		return
	}
	e.TurnKind = recordedTurnKind(trigger)
	convo.Record(e)
}

// nudgesAllowed reports whether automatic nudges should fire on this turn.
// Nudges (turn-interval, regex, after-tools, pre-answer) exist to shape the
// agent's user-facing reply. System-internal turns — reflection, keepalive,
// consolidation, session-end memory — produce no user-facing answer, so every
// nudge path is suppressed for them. Without this gate the pre-answer gate
// fires "verify before answering" on reflection turns that wrote memory files,
// and system turns inflate the every_n_turns lifetime counter. (#815)
func nudgesAllowed(ts *TurnState) bool {
	return isUserTrigger(ts.Trigger)
}

// triggerToPlatform maps a trigger label to a platform name for the [meta] header.
// Platform tells the agent which transport/source delivered the message:
//   - telegram/app/discord/slack: a messaging platform (registered, identity-mapped)
//   - voice: voice (speech-to-text)
//   - external: HTTP /send endpoint (foci send CLI + raw API callers)
//   - agent: an inter-agent send_to_session
//   - ask-grader: the ask tool's answer/grader result delivery
//   - webhook: an inbound webhook POST
//   - branch: an external branch turn (foci branch CLI / HTTP /branch)
//   - wake: a self-scheduled wakeup (remind wake=true)
//   - check: the report of a scheduled check that went red or failed (a todo's check, #3505)
//   - background: a periodic self-maintenance tick (keepalive/reflection/consolidation)
//   - memory: a memory-maintenance write (post-compaction, session-end)
//   - jit-memory: memory notes foci found for a chat message (#3175)
//   - voice-call: a live voice call's handoff, or the record of a call that ended (#3465)
//   - system: a system-initiated notification (restart changelog, proactive warning,
//     background commands a restart killed)
//   - tmux: tmux watch inactivity detection
//   - async: async tool result (shell, http_request, etc.)
//   - depth: a depth-mode leaf's first turn, the feed's Ack, or a fan-in (#2588)
//   - cron: fallback for a genuinely-unclassified trigger (should not normally appear)
func triggerToPlatform(trigger string) string {
	if IsPlatformTrigger(trigger) {
		return trigger
	}
	switch trigger {
	case "voice":
		return "voice"
	case "android":
		return "android"
	case "", "user":
		return "external"
	case "tmux_watch":
		return "tmux"
	case "async_notify":
		return "async"
	case "session_notify":
		return "agent"
	case "ask_grader":
		return "ask-grader"
	case "webhook":
		return "webhook"
	case "branch":
		return "branch"
	case "scheduled_wake":
		return "wake"
	case TriggerScheduledCheck:
		return "check"
	case "depth", "depth_ack", "depth_results":
		return "depth"
	case "keepalive", "reflection", "consolidation", "background":
		return "background"
	case "compaction_memory", "session_end_memory", "compaction-memory", "session-end-memory":
		return "memory"
	case "restart", "proactive_warning", TriggerBgKilled:
		return "system"
	case TriggerJITMemory:
		return "jit-memory"
	case TriggerVoiceCall:
		return "voice-call"
	default:
		return "cron"
	}
}

// --- sink-based event emission ---
//
// The per-turn event stream replaces the old TurnCallbacks struct. Producers
// emit events via the sink attached to ctx (turnevent.SinkFromContext). The
// helpers below are thin wrappers that match the pre-refactor call shapes so
// existing producer code does not need to reach into turnevent on every line.

// emitIntermediateText sends an intermediate assistant text block through the
// sink attached to ctx. No-op for empty text — matches the old
// sendIntermediateCtx shape.
func emitIntermediateText(ctx context.Context, text string) {
	if text == "" {
		return
	}
	turnevent.Emit(ctx, turnevent.TextBlock{Text: text, Phase: turnevent.PhaseIntermediate})
}

// emitActivity fires a heartbeat event — sinks use this to refresh
// typing-indicator state between content events.
func emitActivity(ctx context.Context) {
	turnevent.Emit(ctx, turnevent.Activity{})
}

// emitToolCall announces a tool invocation on the event stream.
func emitToolCall(ctx context.Context, name, id string, params []byte) {
	turnevent.Emit(ctx, turnevent.ToolCall{Name: name, ID: id, Args: params})
}

// emitToolResult announces a tool execution outcome.
func emitToolResult(ctx context.Context, name, id, result string, isError bool) {
	turnevent.Emit(ctx, turnevent.ToolResult{Name: name, ID: id, Output: result, IsError: isError})
}

// emitThinkingBlock delivers a full extended-thinking block.
func emitThinkingBlock(ctx context.Context, text string) {
	if text == "" {
		return
	}
	turnevent.Emit(ctx, turnevent.ThinkingBlock{Text: text})
}

// emitTextDelta delivers a streaming text fragment.
func emitTextDelta(ctx context.Context, delta string) {
	if delta == "" {
		return
	}
	turnevent.Emit(ctx, turnevent.TextDelta{Delta: delta})
}

// emitThinkingDelta delivers a streaming thinking fragment.
func emitThinkingDelta(ctx context.Context, delta string) {
	if delta == "" {
		return
	}
	turnevent.Emit(ctx, turnevent.ThinkingDelta{Delta: delta})
}

// emitRetryNotice announces the first retry of an upstream API call.
func emitRetryNotice(ctx context.Context, endpoint string) {
	turnevent.Emit(ctx, turnevent.RetryNotice{Endpoint: endpoint})
}

// emitRetrySuccess announces that a retry succeeded (clears retry notice UI).
func emitRetrySuccess(ctx context.Context) {
	turnevent.Emit(ctx, turnevent.RetrySuccess{})
}

// steerBlocks drains pending steer messages via the context-attached Steerer
// and returns them as [user] content blocks for injection into the next prompt.
// Returns nil when no steerer is set or no text is pending.
func steerBlocks(ctx context.Context) []provider.ContentBlock {
	st := turnevent.SteererFromContext(ctx)
	if st == nil {
		return nil
	}
	steers := st.PendingSteers()
	if len(steers) == 0 {
		return nil
	}
	blocks := make([]provider.ContentBlock, len(steers))
	for i, s := range steers {
		blocks[i] = provider.ContentBlock{Type: "text", Text: "[user] " + s}
	}
	return blocks
}
