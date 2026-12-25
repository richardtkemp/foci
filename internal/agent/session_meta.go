package agent

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
	"foci/internal/modelcaps"
	"foci/internal/modelinfo"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/session"
)

// sessionMeta tracks per-session state for metadata injection.
//
// Every field is guarded by Agent.metaMu: a turn holds the pointer, but keepalive
// scans, the app's meta frames, forks and an adopted turn's completion goroutine
// reach the same value from other goroutines, so the turn lock does not cover it
// (#2912).
type sessionMeta struct {
	// lastMessageTime is the received-time of the message that triggered the
	// PREVIOUS turn (ts.UserMessageTime — ReceivedAt, or StartedAt for system
	// turns). Its sole consumer is the [meta] gap= display (time since the last
	// message). Read during ComposePrompt (previous value), rewritten after.
	// NOT a user-only signal; see #1116.
	lastMessageTime time.Time

	// prevRequestTime is the last_cache_touch value captured at THIS turn's
	// entry — i.e. the PREVIOUS turn's request time. Cache-bust idle detection
	// reads it mid-inference to tell whether a cache_read drop is explained by
	// the prompt-cache TTL lapsing (idle) vs an unexpected bust. Distinct from
	// lastMessageTime: it tracks request time (when the cache was refreshed),
	// not message-received time. See #1116.
	prevRequestTime time.Time
	prevCost        float64
	prevInput       int
	prevOutput      int
	prevCacheRead   int
	prevCacheWrite  int
	effort          string                 // per-session effort override (empty = use agent default)
	thinking        string                 // per-session thinking override (empty = use agent default)
	speed           string                 // per-session speed override (empty = use agent default)
	model           string                 // per-session model override; non-empty makes this session the OWNER of its model tuple (see SessionModelTuple)
	modelEndpoint   string                 // per-session endpoint override, read only when this session owns the tuple (empty = agent default)
	modelFormat     string                 // per-session format override, read only when this session owns the tuple (empty = agent default)
	permissionMode  string                 // per-session CC permission mode (empty = ccstream default "default")
	client          provider.Client        // per-session client override, read only when this session owns the tuple (nil = a.Client)
	reportedModel   string                 // the exact model the backend last reported running (delegated); shown and launched as the session's model, but no override (empty = none reported since the model was last set)
	modelGen        uint64                 // counts SetSessionModel writes; a turn loaded under an older value reports a model chosen before the latest write (see TurnState.modelGenAtLoad)
	contextLimit    int                    // override from backend get_context_usage; 0 = use model default
	noCompact       bool                   // per-session no_compact flag (sticky across async operations)
	compactRequest  bool                   // the agent asked to compact this session after its current turn (compact_session tool, #3040); in memory only
	compactWake     string                 // the request's wake message, injected as a wake turn once the compaction finishes (#3041); "" = none
	nearFullWarned  bool                   // the context near-full notice was sent for the current crossing of 95% of the window (#1306); cleared by a turn that ends below it; in memory only
	systemBlocks    []provider.SystemBlock // per-session system prompt snapshot (nil = rebuild from bootstrap)
	apiSeqNum       int                    // per-session incrementing counter for payload log entries

	// lastCallCached is the cache read plus write of this session's last model
	// response with cache evidence (recordCacheEvidence): the size of its
	// newest cached prefix, which a fork of it must read to refresh it (#2929).
	lastCallCached int

	// Display overrides (empty = use agent/config default)
	showToolCalls    string // "off"/"preview"/"full"
	displayShowThink string // "off"/"compact"/"true" — distinct from API thinking mode
	streamOutput     string // "true"/"false"
	displayWidth     string // numeric string (e.g. "80")
}

// sessionStringSetting describes a string field in sessionMeta for table-driven access.
type sessionStringSetting struct {
	prefix string                     // session_metadata key (session.MetaKey* constant)
	getter func(*sessionMeta) string  // read field value
	setter func(*sessionMeta, string) // write field value
}

var (
	settingEffort = sessionStringSetting{
		prefix: session.MetaKeyEffort,
		getter: func(sm *sessionMeta) string { return sm.effort },
		setter: func(sm *sessionMeta, v string) { sm.effort = v },
	}
	settingThinking = sessionStringSetting{
		prefix: session.MetaKeyThinking,
		getter: func(sm *sessionMeta) string { return sm.thinking },
		setter: func(sm *sessionMeta, v string) { sm.thinking = v },
	}
	settingSpeed = sessionStringSetting{
		prefix: session.MetaKeySpeed,
		getter: func(sm *sessionMeta) string { return sm.speed },
		setter: func(sm *sessionMeta, v string) { sm.speed = v },
	}
	// The model tuple (model/endpoint/format) stays in this table so restore,
	// /overrides and clear iterate over it, but its RESOLUTION is not
	// per-field: SessionModelTuple resolves all four legs (client included)
	// from one owning session.
	settingModel = sessionStringSetting{
		prefix: session.MetaKeyModel,
		getter: func(sm *sessionMeta) string { return sm.model },
		setter: func(sm *sessionMeta, v string) { sm.model = v },
	}
	settingModelEndpoint = sessionStringSetting{
		prefix: session.MetaKeyModelEndpoint,
		getter: func(sm *sessionMeta) string { return sm.modelEndpoint },
		setter: func(sm *sessionMeta, v string) { sm.modelEndpoint = v },
	}
	settingModelFormat = sessionStringSetting{
		prefix: session.MetaKeyModelFormat,
		getter: func(sm *sessionMeta) string { return sm.modelFormat },
		setter: func(sm *sessionMeta, v string) { sm.modelFormat = v },
	}
	settingShowToolCalls = sessionStringSetting{
		prefix: session.MetaKeyShowToolCalls,
		getter: func(sm *sessionMeta) string { return sm.showToolCalls },
		setter: func(sm *sessionMeta, v string) { sm.showToolCalls = v },
	}
	settingDisplayShowThinking = sessionStringSetting{
		prefix: session.MetaKeyDisplayShowThinking,
		getter: func(sm *sessionMeta) string { return sm.displayShowThink },
		setter: func(sm *sessionMeta, v string) { sm.displayShowThink = v },
	}
	settingStreamOutput = sessionStringSetting{
		prefix: session.MetaKeyStreamOutput,
		getter: func(sm *sessionMeta) string { return sm.streamOutput },
		setter: func(sm *sessionMeta, v string) { sm.streamOutput = v },
	}
	settingDisplayWidth = sessionStringSetting{
		prefix: session.MetaKeyDisplayWidth,
		getter: func(sm *sessionMeta) string { return sm.displayWidth },
		setter: func(sm *sessionMeta, v string) { sm.displayWidth = v },
	}
	settingPermissionMode = sessionStringSetting{
		prefix: session.MetaKeyPermissionMode,
		getter: func(sm *sessionMeta) string { return sm.permissionMode },
		setter: func(sm *sessionMeta, v string) { sm.permissionMode = v },
		// CC's intrinsic default is "default"; we
		// surface "" as that in the UI rather than persisting it.
	}
)

// allSessionStringSettings lists every string-based session setting.
// Used by RestoreSessionOverrides and RotateSession to iterate without hardcoded prefix lists.
var allSessionStringSettings = []sessionStringSetting{
	settingEffort, settingThinking, settingSpeed,
	settingModel, settingModelEndpoint, settingModelFormat,
	settingShowToolCalls, settingDisplayShowThinking,
	settingStreamOutput, settingDisplayWidth,
	settingPermissionMode,
}

// setSessionString sets a per-session string override and persists it.
func (a *Agent) setSessionString(sessionKey, prefix, value string, setter func(*sessionMeta, string)) {
	a.setMetaLocked(sessionKey, func(sm *sessionMeta) { setter(sm, value) })
	a.persistSessionString(sessionKey, prefix, value)
}

// getStringSetting returns the session's own stored value for a string
// setting, "" when it has none: a config default is the caller's to apply. The
// model tuple (model/endpoint/format/client) is NOT read this way — its
// one-owner rule, which inherits the root's whole tuple for a model-less child,
// lives in SessionModelTuple.
func (a *Agent) getStringSetting(sessionKey string, s sessionStringSetting) string {
	return a.readSessionString(sessionKey, s.getter)
}

// readSessionString reads a single string field from a session's meta under lock.
func (a *Agent) readSessionString(sessionKey string, getter func(*sessionMeta) string) string {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	return getter(sm)
}

// rootKeyIfChild returns the root session key string and true when sessionKey is
// a non-root (branch/independent) child; ok is false for root keys or unparseable
// input.
func rootKeyIfChild(sessionKey string) (string, bool) {
	sk, err := session.ParseSessionKey(sessionKey)
	if err != nil || sk.IsRoot() {
		return "", false
	}
	return sk.Root().String(), true
}

// setStringSetting sets a per-session string setting and persists it.
func (a *Agent) setStringSetting(sessionKey, value string, s sessionStringSetting) {
	a.setSessionString(sessionKey, s.prefix, value, s.setter)
}

// SessionEffort returns the effective effort for the session.
func (a *Agent) SessionEffort(sessionKey string) string {
	return a.getStringSetting(sessionKey, settingEffort)
}

// turnEffort is the effort level ts ran at, as reported on TurnComplete
// (#2992): the API path's resolved TurnEffort, else (delegated, which leaves
// TurnEffort unset) the session override, else the model's default. ""
// when none of them names one.
func (a *Agent) turnEffort(ts *TurnState) string {
	if ts.TurnEffort != "" {
		return ts.TurnEffort
	}
	if e := a.SessionEffort(ts.SessionKey); e != "" {
		return e
	}
	if a.ModelDefaultsFn != nil {
		model := ts.TurnModel
		if model == "" {
			model = ts.FinalModel
		}
		if model != "" {
			return a.ModelDefaultsFn(model).Effort
		}
	}
	return ""
}

// SetSessionEffort sets the per-session effort override and persists it. For a
// delegated (ccstream) session it also pushes the level to the live CC process
// via apply_flag_settings so the next turn runs at the new effort with no
// session bounce — mirroring SetPermissionMode's optimistic fire-and-forget.
// API-loop sessions apply effort at turn time via the request output_config, so
// no control is sent (SendBackendControl is a no-op without a delegated
// backend). Concrete levels only: clear/off ("" / "off") skip the live push and
// take effect on the next launch (see launch-time effort injection).
func (a *Agent) SetSessionEffort(sessionKey, value string) {
	a.setStringSetting(sessionKey, value, settingEffort)
	if value == "" || value == "off" {
		return
	}
	if a.DelegatedManager == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := a.SendBackendControl(ctx, sessionKey, &delegator.ApplyFlagSettingsRequest{
			Settings: map[string]any{"effortLevel": value},
		}); err != nil {
			a.logger().Warnf("session=%s apply_flag_settings effortLevel=%q failed: %v", sessionKey, value, err)
		}
	}()
}

// SessionThinking returns the effective thinking mode for the session.
func (a *Agent) SessionThinking(sessionKey string) string {
	return a.getStringSetting(sessionKey, settingThinking)
}

// SetSessionThinking sets the per-session thinking override and persists it.
func (a *Agent) SetSessionThinking(sessionKey, value string) {
	a.setStringSetting(sessionKey, value, settingThinking)
}

// SessionSpeed returns the effective speed mode for the session.
func (a *Agent) SessionSpeed(sessionKey string) string {
	return a.getStringSetting(sessionKey, settingSpeed)
}

// SetSessionSpeed sets the per-session speed override and persists it.
func (a *Agent) SetSessionSpeed(sessionKey, value string) {
	a.setStringSetting(sessionKey, value, settingSpeed)
}

// SyntheticModel is Claude Code's sentinel model name on results served
// without an API call (error turns, no-op replies). It is never a launchable
// model: nothing records it as a session's model, and SessionModel filters any
// value persisted before that guard existed.
const SyntheticModel = "<synthetic>"

// ModelTuple is a session's effective provider setup: which model to run, on
// which endpoint and wire format, through which client. The four legs are one
// fact — which session owns the provider setup — and are resolved together by
// SessionModelTuple, never field by field. Consumers that need more than one
// leg must take ONE snapshot of the whole tuple, never call a leg accessor
// twice: a SetSessionModel on the session or its root between two reads would
// mix legs from two owners.
type ModelTuple struct {
	Model    string
	Endpoint string
	Format   string
	Client   provider.Client
}

// SessionModelTuple returns the effective model tuple for a session, resolved
// from ONE owning session — never a mix of two:
//   - the session itself, when it has its own model override;
//   - otherwise, for a branch/independent child (rootKeyIfChild), the root,
//     when the root has its own model override;
//   - otherwise the agent-wide defaults.
//
// Endpoint, format and client are read from the owning session only; an empty
// endpoint/format or nil client on the owner falls to the agent default
// (a.Endpoint / a.Format / a.Client), never to another session. An owner
// whose model is the unlaunchable SyntheticModel sentinel (pre-guard
// pollution) resolves to the agent default tuple — no leg of a synthetic
// tuple is used.
//
// This is the one accessor for the whole tuple: a turn resolves it once into
// TurnState (TurnModel/TurnClient/TurnEndpoint/TurnFormat), a call site once
// in ResolveCallSite; the leg methods (SessionModel, SessionFormat,
// SessionClient, resolveEndpoint) are thin wrappers for one-leg callers.
//
// Model is the exact model where one is known: a delegated backend reports
// what the owner's name resolved to (sessionMeta.reportedModel), and a
// conversation's model outlives the process (conversation_model.go, #3508).
func (a *Agent) SessionModelTuple(sessionKey string) ModelTuple {
	t, reported, rootReported := a.namedModelTuple(sessionKey)
	if reported != "" {
		t.Model = reported
	} else if m := a.DelegatedManager.conversationModelFor(sessionKey, t.Model); m != "" {
		t.Model = m
	} else if rootReported != "" && !a.DelegatedManager.keepsConversationModels() {
		// Where conversations keep their own model, a child without one is a
		// new conversation: it launches on the name, not on its root's model.
		t.Model = rootReported
	}
	return t
}

// namedModelTuple is SessionModelTuple with the model as it was named (the
// override, else the agent default), beside the exact model the session's
// backend last reported and, for a child with no override of its own, its
// root's.
func (a *Agent) namedModelTuple(sessionKey string) (t ModelTuple, reported, rootReported string) {
	t, reported = a.readModelTuple(sessionKey)
	if t.Model == "" {
		if rootKey, ok := rootKeyIfChild(sessionKey); ok {
			t, rootReported = a.readModelTuple(rootKey)
		}
	}
	def := a.defaultModelTuple()
	if t.Model == "" || t.Model == SyntheticModel {
		return def, reported, rootReported
	}
	if t.Endpoint == "" {
		t.Endpoint = def.Endpoint
	}
	if t.Format == "" {
		t.Format = def.Format
	}
	if t.Client == nil {
		t.Client = def.Client
	}
	return t, reported, rootReported
}

// readModelTuple snapshots one session's own model-tuple fields, and the
// model its backend last reported, under the meta lock.
func (a *Agent) readModelTuple(sessionKey string) (t ModelTuple, reported string) {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	return ModelTuple{Model: sm.model, Endpoint: sm.modelEndpoint, Format: sm.modelFormat, Client: sm.client}, sm.reportedModel
}

// SessionModel returns the effective model for the session: the model leg of
// the one-owner tuple — see SessionModelTuple.
func (a *Agent) SessionModel(sessionKey string) string {
	return a.SessionModelTuple(sessionKey).Model
}

// ReportedSessionModel returns the model this session runs as its backend
// reports it: the live backend's own last-learned model id (the resolved,
// provider-qualified value TurnResult will carry, available before the first
// turn completes) when one is running and knows one; else SessionModel — the
// one-owner tuple, which until the first turn completes may still be the
// configured alias (e.g. "opus"). Read-only: writes no sessionMeta value,
// nothing to the session index or ledger, and starts no backend (#2252).
func (a *Agent) ReportedSessionModel(sessionKey string) string {
	if a.DelegatedManager != nil {
		if m := a.DelegatedManager.BackendLiveModel(sessionKey); m != "" {
			return m
		}
	}
	return a.SessionModel(sessionKey)
}

// CacheExpiry returns the wall-clock time at which the session's prompt cache
// goes cold if untouched: `at` plus the session's cache TTL. TTL resolution, in
// order: an explicit [models.*] cache_ttl override; else the live backend's own
// reported TTL (delegator.CacheTTLProvider — ccstream reports CC's 1h); else the
// Anthropic 5-minute default. Read by the app provider for the per-session
// cache-warmth indicator.
func (a *Agent) CacheExpiry(sessionKey string, at time.Time) time.Time {
	ttl := a.cacheTTLFor(sessionKey)
	// The truthful expiry is last_cache_touch + TTL — the cache was last warmed
	// at the touch, not "now". Absent a touch (never warmed, or cleared on
	// reset) there is no cache, reported as the zero time. Without an index
	// (degenerate/test agents) fall back to at+TTL, the pre-touch behaviour.
	if a.SessionIndex != nil {
		touch, ok := a.SessionIndex.LastCacheTouch(sessionKey)
		if !ok {
			// A saved backend resume id means the session DID build a cache
			// (reset clears the id along with the touch), so the missing touch
			// is lost warmth, not "never cached" — report it long expired
			// rather than as no-cache, which the client renders WARM (#2061).
			if id, err := a.SessionIndex.GetSessionMetadata(sessionKey, session.MetaKeyCCResumeID); err == nil && id != "" {
				return expiredLongAgo
			}
			return time.Time{}
		}
		return touch.Add(ttl)
	}
	return at.Add(ttl)
}

// expiredLongAgo is the expiry reported for a session known to have had a
// cache whose last touch is unknown: a positive past instant, so it reaches
// the wire as a small positive unix ms (COLD), never the 0 of "no cache".
var expiredLongAgo = time.UnixMilli(1)

// cacheTTLFor resolves the prompt-cache TTL for a session: config override
// (ModelDefaultsFn) first, then the session's LIVE backend TTL, then the
// backend TYPE's static TTL (no live session required), else 5m.
//
// The live-vs-static distinction matters right after a gateway restart: no
// session has a running backend yet, so DelegatedManager.CacheTTL (which only
// consults an already-running backend) reports 0 for every session — even a
// delegated (CC) one whose real TTL is a constant 1h known independent of any
// live process. Falling straight to the 5m default in that gap understated CC
// sessions' TTL and made the app's cache-warmth indicator (avatar grayscale)
// report a still-warm session as cold until its next touch (#1446).
// StaticCacheTTL closes that gap the same way periodic_setup.go already does
// for the keepalive-interval sanity check at startup: it builds a throwaway
// backend (never started) purely to read its constant CacheTTL().
func (a *Agent) cacheTTLFor(sessionKey string) time.Duration {
	if d, ok := a.SessionCacheTTL(sessionKey); ok {
		return d
	}
	return 5 * time.Minute
}

// CacheTTL is THE prompt-cache lifetime for model on this agent — the one
// resolution both the keepalive runner and the app's warmth indicator use, so
// the two cannot disagree about when a cache goes cold. Order:
//  1. an explicit [models.<model>] cache_ttl;
//  2. the delegated backend's declared lifetime (delegator.Spec.CacheTTL:
//     CC 1h, codex 1h, ...).
//
// ok is false when neither source knows. Callers decide what unknown means:
// the warmth indicator shows the Anthropic 5-minute default (cacheTTLFor),
// keepalive treats it as "no ceiling" and quiet compaction as "warmth
// unprovable" (periodic.Runner). Spec.CacheTTL is static per backend type, so
// whether the session's backend is currently running does not change it.
func (a *Agent) CacheTTL(model string) (time.Duration, bool) {
	if a.ModelDefaultsFn != nil {
		if d, err := time.ParseDuration(a.ModelDefaultsFn(model).CacheTTL); err == nil && d > 0 {
			return d, true
		}
	}
	if a.DelegatedManager != nil {
		if d := a.DelegatedManager.StaticCacheTTL(); d > 0 {
			return d, true
		}
	}
	return 0, false
}

// SessionCacheTTL is CacheTTL for the model sessionKey is running.
func (a *Agent) SessionCacheTTL(sessionKey string) (time.Duration, bool) {
	return a.CacheTTL(a.SessionModel(sessionKey))
}

// CacheExpiryMs returns the session's truthful prompt-cache expiry as unix ms,
// normalizing the zero time (no cache: never warmed, or cleared on reset — a
// session with a lost touch but a saved resume id is NOT zero, see CacheExpiry) to 0
// rather than the raw ~-6.2e13 that time.Time{}.UnixMilli() yields. This is the
// single "expiry → wire ms" conversion, shared by emitCacheExpiry (the hook) and
// the app sink's cacheExpiryFn, so every no-cache signal is an identical 0 — the
// client treats 0/absent as WARM (no prefix to re-warm), distinct from a
// genuinely cold cache (a positive PAST expiry).
func (a *Agent) CacheExpiryMs(sessionKey string, at time.Time) int64 {
	exp := a.CacheExpiry(sessionKey, at)
	if exp.IsZero() {
		return 0
	}
	return exp.UnixMilli()
}

// emitCacheExpiry pushes the session's current truthful cache expiry to the
// onCacheExpiry hook (if wired). Called after any last_cache_touch write so the
// client's warmth indicator refreshes on every (re)warm, and to 0 (no cache) on
// a cleared touch. Cheap no-op when no hook is set.
func (a *Agent) emitCacheExpiry(sessionKey string) {
	if a.onCacheExpiry == nil || sessionKey == "" {
		return
	}
	a.onCacheExpiry(sessionKey, a.CacheExpiryMs(sessionKey, time.Now()))
}

// BackendType returns the modelcaps key for this agent's configured transport.
// Capability catalogues are backend-scoped: Codex model/list must not leak into
// API or Claude Code agents that happen to use the same model id.
func (a *Agent) BackendType() string {
	return modelcaps.BackendKey(a.Backend)
}

// ModelCaps returns the live capabilities for a model on this agent's backend,
// read from the per-backend record. ok=false on a cache miss — callers fall
// back to the static modelinfo registry.
func (a *Agent) ModelCaps(model string) (modelcaps.Caps, bool) {
	return modelcaps.LookupFor(a.BackendType(), model)
}

// EffortUnsupported says why this agent's backend takes no effort level, or
// "" when it takes one (#3317). An API agent sets effort on each request; a
// delegated backend takes one when its Spec declares control_effort.
func (a *Agent) EffortUnsupported() string {
	if a.DelegatedManager == nil {
		return ""
	}
	spec := a.delegatedSpec()
	if spec.Supports(delegator.CapControlEffort) {
		return ""
	}
	name := spec.DisplayName
	if name == "" {
		name = spec.Name
	}
	if reason := spec.Caps[delegator.CapControlEffort].Reason; reason != "" {
		return name + " has no effort setting (" + reason + ")"
	}
	return name + " has no effort setting"
}

// BackendEffortLevels is every effort level some model in this agent's
// backend catalogue takes, in catalogue order of the first model naming each;
// nil on a cold catalogue (#3317).
func (a *Agent) BackendEffortLevels() []string {
	var out []string
	for _, m := range a.BackendModels() {
		caps, ok := a.ModelCaps(m)
		if !ok {
			continue
		}
		for _, level := range caps.Effort {
			if !slices.Contains(out, level) {
				out = append(out, level)
			}
		}
	}
	return out
}

// ModelCapabilities merges static modelinfo capabilities with this backend's
// live catalogue. Live non-empty capability lists are authoritative evidence
// that a setting is supported; static data remains the cold-cache fallback.
func (a *Agent) ModelCapabilities(model string) config.ModelCaps {
	caps := config.ModelCapabilities(model)
	if live, ok := a.ModelCaps(model); ok {
		caps.Effort = caps.Effort || len(live.Effort) > 0
		caps.Thinking = caps.Thinking || len(live.Thinking) > 0
	}
	return caps
}

// BackendModels returns the model ids this agent's backend catalogue advertises,
// sorted. Empty on a cold cache — callers fall back to typing the model name.
func (a *Agent) BackendModels() []string {
	return modelcaps.ModelsFor(a.BackendType())
}

// SessionContextLimitKnown reports whether SessionContextLimit already has a
// backend-reported window to use: this session's own (sm.contextLimit), or
// one reported for its account and model within contextWindowTTL (#3540).
// Used to decide whether a lazy refreshContextFromBackend is worth doing: the
// report costs Claude Code about 27 token-count API calls.
func (a *Agent) SessionContextLimitKnown(sessionKey string) bool {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	known := sm.contextLimit > 0
	a.metaMu.Unlock()
	if known {
		return true
	}
	ttl := a.contextWindowTTL()
	return ttl > 0 && a.storedContextWindowSince(sessionKey, time.Now().Add(-ttl)) > 0
}

// contextWindowTTL is sessions.context_window_ttl, read live (#3540).
func (a *Agent) contextWindowTTL() time.Duration {
	if a.LiveConfigFn != nil {
		return a.LiveConfigFn().Compaction.ContextWindowTTL
	}
	return config.DefaultContextWindowTTL
}

// contextWindowTimeout is sessions.context_window_timeout, read live (#3540).
func (a *Agent) contextWindowTimeout() time.Duration {
	if a.LiveConfigFn != nil {
		if d := a.LiveConfigFn().Compaction.ContextWindowTimeout; d > 0 {
			return d
		}
	}
	return config.DefaultContextWindowTimeout
}

// LearnContextLimit learns sessionKey's context window from its live backend
// when foci does not know it yet (SessionContextLimitKnown), as a turn's end
// does. The usage hold's compaction asks before it judges a session (#3143
// S1). A no-op without a live backend.
func (a *Agent) LearnContextLimit(ctx context.Context, sessionKey string) {
	if !a.SessionContextLimitKnown(sessionKey) {
		a.refreshContextFromBackend(ctx, sessionKey)
	}
}

// SessionContextLimit returns the context window size for the session's model,
// the one window foci's compaction threshold is cut from (#3350). Checks the
// backend-reported context limit first (from get_context_usage, in memory),
// then the window a backend last reported for the session's account and model
// (stored in the session index, so it survives a restart: #3333 Q10), then
// ModelMetaFn (config-defined), then the backend's model catalogue, and falls
// back to the modelinfo registry.
//
// A reported window is used only when it is the model's own window: a window
// the backend lowered for its own auto-compaction (ContextWindow.Reduced,
// e.g. Claude Code's 400K rollout default or a /autocompact value) is never
// held or stored, so foci never cuts its threshold from an already-cut
// number. An unreduced report keeps precedence over foci's catalogue because
// it is the window the backend actually serves: Claude Code runs
// claude-sonnet-4-6 at 200K (autocompactSource "model-default", CC 2.1.325
// and 2.1.335) where the catalogue lists 1M.
func (a *Agent) SessionContextLimit(sessionKey string) int {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	override := sm.contextLimit
	a.metaMu.Unlock()
	if override > 0 {
		return override
	}
	if stored := a.storedContextWindow(sessionKey); stored > 0 {
		return stored
	}
	model := a.SessionModel(sessionKey)
	if a.ModelMetaFn != nil {
		if meta := a.ModelMetaFn(model); meta.ContextWindow > 0 {
			return meta.ContextWindow
		}
	}
	if c, ok := a.ModelCaps(model); ok && c.ContextWindow > 0 {
		return c.ContextWindow
	}
	return modelinfo.ContextWindow(model)
}

// CompactionLimitTokens returns the token count at which this session's next
// turn will trigger auto-compaction — the session's threshold
// (compactionThreshold: the spawn curve for a background spawn, #3316) applied
// to [SessionContextLimit] — or 0 if no Compactor is wired (auto-
// compaction disabled), the caller's signal to omit the wire field entirely.
// Mirrors the same computation the /context command uses for its "Compaction
// at:" line, so the app's live context-usage bar and the text command agree.
func (a *Agent) CompactionLimitTokens(sessionKey string) int64 {
	if a.Compactor == nil {
		return 0
	}
	limit := a.SessionContextLimit(sessionKey)
	if limit <= 0 {
		return 0
	}
	return int64(a.compactionThreshold(sessionKey, limit))
}

// SetSessionModel sets the per-session model, endpoint, format, and client
// override and persists it. client may be nil to fall back to the agent's
// default client. Persistence is symmetric (delete-on-empty, like
// persistSessionString): a non-empty model with empty legs DELETES the
// endpoint/format rows, so a later clear cannot be resurrected by
// RestoreSessionOverrides from a stale row.
func (a *Agent) SetSessionModel(sessionKey, value, endpoint, format string, client provider.Client) {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	changed := value != "" || sm.model != ""
	sm.model = value
	sm.reportedModel = ""
	sm.modelEndpoint = endpoint
	sm.modelFormat = format
	sm.client = client
	sm.modelGen++
	a.metaMu.Unlock()
	// Any change of model ends a model block (#3106): the block is on the
	// model the session had.
	a.liftModelBlock(sessionKey)
	if changed {
		// The next launch uses the name just set, even one that means the
		// model the conversation is held to (/model opus on an older opus).
		a.DelegatedManager.followModelName(sessionKey)
	}

	if a.SessionIndex == nil {
		return
	}
	if value == "" {
		_ = a.SessionIndex.DeleteSessionMetadata(sessionKey, session.MetaKeyModel)
		_ = a.SessionIndex.DeleteSessionMetadata(sessionKey, session.MetaKeyModelEndpoint)
		_ = a.SessionIndex.DeleteSessionMetadata(sessionKey, session.MetaKeyModelFormat)
		return
	}
	a.persistSessionString(sessionKey, session.MetaKeyModel, value)
	a.persistSessionString(sessionKey, session.MetaKeyModelEndpoint, endpoint)
	a.persistSessionString(sessionKey, session.MetaKeyModelFormat, format)
}

// setModelResolveTimeout bounds the backend's model-catalogue lookup in
// SetModel.
const setModelResolveTimeout = 10 * time.Second

// setModelControlTimeout bounds the wait for the backend's set_model reply.
// CC 2.1.307+ holds that reply until the API confirms the model, for up to
// 15 s. Probe on CC 2.1.314 (#2466, delaying proxy): a confirm delayed 12 s
// got "success" at 12.7 s and CC ran the new model; a 20 s delay got
// check_failed at 15.0 s and CC kept the old one. A bound under 15 s reports
// failure for a switch CC made, and foci never records the new model. 30 s
// leaves margin for CC's other pre-switch work (hooks, settings write).
const setModelControlTimeout = 30 * time.Second

// SetModel is the high-level orchestrator for /model. It tells the delegated
// backend (if any) to switch models FIRST, and only records foci's own
// session metadata once that's confirmed. Catalogue-backed backends may first
// resolve rawModel (the user's input, e.g. "opus" or "luna") to a backend id
// and a canonical developer-qualified id for foci's own tracking.
func (a *Agent) SetModel(ctx context.Context, sessionKey string, model, endpoint, format string, client provider.Client, rawModel string) error {
	// Tell the backend, if one exists and supports control requests, BEFORE
	// touching foci's own metadata. set_model (unlike set_permission_mode/
	// apply_flag_settings) now waits for the backend's confirmation, so a
	// rejected model (e.g. unrecognized id) must not leave foci's session
	// metadata claiming a model the backend never actually switched to.
	// Bound each wait so a wedged backend can't hang the /model command. The
	// catalogue lookup and the set_model confirmation get separate bounds:
	// the confirmation needs the longer one (see setModelControlTimeout), and
	// a slow lookup must not borrow it.
	resolveCtx, cancelResolve := context.WithTimeout(ctx, setModelResolveTimeout)
	defer cancelResolve()
	backendModel := rawModel
	trackedModel := model
	if resolved, ok, err := a.ResolveBackendModel(resolveCtx, sessionKey, rawModel); err != nil {
		a.logger().Warnf("session=%s backend model resolution failed: %v", sessionKey, err)
		return fmt.Errorf("backend model resolution failed: %w", err)
	} else if ok {
		backendModel = resolved.BackendModel
		trackedModel = resolved.Model
	}
	controlCtx, cancelControl := context.WithTimeout(ctx, setModelControlTimeout)
	defer cancelControl()
	handled, err := a.SendBackendControl(controlCtx, sessionKey, &delegator.SetModelRequest{Model: backendModel})
	if err != nil {
		a.logger().Warnf("session=%s backend set_model failed: %v", sessionKey, err)
		return fmt.Errorf("backend model switch failed: %w", err)
	}
	if handled {
		a.logger().Infof("session=%s model switched via backend to %q", sessionKey, backendModel)
	}

	// The backend confirmed the switch (or there was none to confirm with,
	// e.g. plain API-mode agents) — safe to record foci's own tracking now.
	a.SetSessionModel(sessionKey, trackedModel, endpoint, format, client)
	if handled {
		a.DelegatedManager.noteModelSwitched(sessionKey)
	}

	// Query context usage to get the real context window size and resolved
	// model name. This makes no model call and resolves aliases
	// immediately instead of waiting for the next turn's FinalModel.
	a.refreshContextFromBackend(ctx, sessionKey)

	return nil
}

// SessionPermissionMode returns the effective CC permission mode for the
// session. Returns "" if never set — callers should display "default" in
// that case (CC's intrinsic baseline).
func (a *Agent) SessionPermissionMode(sessionKey string) string {
	return a.getStringSetting(sessionKey, settingPermissionMode)
}

// SetSessionPermissionMode sets the per-session permission mode override
// and persists it. Optimistic: caller is responsible for actually pushing
// the change to the backend via SetPermissionMode.
func (a *Agent) SetSessionPermissionMode(sessionKey, value string) {
	a.setStringSetting(sessionKey, value, settingPermissionMode)
}

// SetPermissionMode is the high-level orchestrator for /mode. It tells the
// delegated backend to switch permission mode (fire-and-forget — CC's
// control_response is logged but not awaited) and optimistically updates
// foci's session metadata. No persistence across CC restarts: if CC
// restarts, the mode reverts to the --permission-mode flag (currently
// "default"). Returns ErrModeUnsupported if the backend doesn't implement
// ControlSender.
func (a *Agent) SetPermissionMode(ctx context.Context, sessionKey, mode string) error {
	// Tell the backend first so we can refuse early for unsupported backends.
	handled, err := a.SendBackendControl(ctx, sessionKey, &delegator.SetPermissionModeRequest{Mode: mode})
	if err != nil {
		return fmt.Errorf("backend set_permission_mode failed: %w", err)
	}
	if !handled {
		return ErrModeUnsupported
	}

	// Optimistic update — fire-and-forget means we don't wait for CC's
	// control_response to confirm. Bad mode values are validated by the
	// command layer before we get here.
	a.SetSessionPermissionMode(sessionKey, mode)
	a.logger().Infof("session=%s permission mode switched to %q", sessionKey, mode)
	return nil
}

// ErrModeUnsupported is returned by SetPermissionMode when the session's
// backend doesn't implement runtime control requests. The command layer surfaces this as a user-facing
// "mode switch requires ccstream backend" message.
var ErrModeUnsupported = fmt.Errorf("permission mode switching requires the ccstream backend")

// refreshContextFromBackend queries the backend's context window and updates
// the session's context limit and model name. No-op if the backend doesn't
// implement ContextWindowQuerier.
//
// Non-creating: it asks only an already-running backend. It is a read, and a
// read must not launch a process — post-turn compaction calls it, and for an
// abandoned batch the backend is already reset by then, so the creating Get
// used to start a fresh claude process for a dead session (#2705).
func (a *Agent) refreshContextFromBackend(ctx context.Context, sessionKey string) {
	a.refreshContextFromBackendAfter(ctx, sessionKey, "")
}

// refreshContextFromBackendAfter is refreshContextFromBackend; a non-empty
// expectedFailure says why the query may go unanswered (the turn just ended
// cancelled or in an API retry loop), and a failure then logs at INFO with
// that reason, not WARN (#3353).
func (a *Agent) refreshContextFromBackendAfter(ctx context.Context, sessionKey, expectedFailure string) {
	if a.DelegatedManager == nil {
		return
	}
	mb, ok := a.DelegatedManager.getManaged(sessionKey)
	if !ok || !mb.be.IsRunning() {
		a.logger().Debugf("session=%s context-window refresh skipped: no live backend", sessionKey)
		return
	}
	cwq, ok := delegator.As[delegator.ContextWindowQuerier](mb.be)
	if !ok {
		return
	}

	queryCtx, cancel := context.WithTimeout(ctx, a.contextWindowTimeout())
	defer cancel()

	wnd, err := cwq.GetContextWindow(queryCtx)
	if err != nil {
		if expectedFailure != "" {
			a.logger().Infof("session=%s get_context_window failed: %v (%s)", sessionKey, err, expectedFailure)
			return
		}
		a.logger().Warnf("session=%s get_context_window failed: %v", sessionKey, err)
		return
	}

	// The model the session asked for, read before the report overwrites it
	// below: after a restart SessionModel can be this name again (only a
	// conversation's own model is persisted, #3508), so the stored window is
	// keyed by it too.
	requested := a.SessionModel(sessionKey)

	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	switch {
	case wnd.Reduced:
		// The backend's own lowered window (#3350): cutting foci's threshold
		// from it would cut twice. SessionContextLimit falls through to
		// foci's own definition of the model's window.
		sm.contextLimit = 0
	case wnd.MaxTokens > 0:
		sm.contextLimit = wnd.MaxTokens
	}
	// Resolve the model alias immediately (e.g. "sonnet" → "claude-sonnet-4-6").
	if wnd.Model != "" && wnd.Model != SyntheticModel {
		sm.reportedModel = wnd.Model
	}
	a.metaMu.Unlock()

	if wnd.Reduced {
		a.logger().Infof("session=%s context_window: %d tokens is the backend's own lowered window, not used; model=%s",
			sessionKey, wnd.MaxTokens, wnd.Model)
		return
	}
	a.logger().Infof("session=%s context_window: %d tokens, model=%s",
		sessionKey, wnd.MaxTokens, wnd.Model)
	a.saveReportedContextWindow(sessionKey, wnd.MaxTokens, wnd.Model, requested)
}

// saveReportedContextWindow persists the context window the backend
// reported for sessionKey, keyed by the session's account and each model
// name the session may be looked up by after a restart (#3333 Q10): the
// reported model and the requested one (SessionModel before the report).
// A no-op without a session index, an account, or a window.
func (a *Agent) saveReportedContextWindow(sessionKey string, tokens int, models ...string) {
	if a.SessionIndex == nil || tokens <= 0 {
		return
	}
	acct := a.AccountFor(sessionKey).Key()
	if acct == "" {
		return
	}
	now := time.Now()
	seen := map[string]bool{}
	for _, m := range models {
		if m == "" || seen[m] {
			continue
		}
		seen[m] = true
		if err := a.SessionIndex.SaveReportedContextWindow(acct, m, tokens, now); err != nil {
			a.logger().Warnf("session=%s save reported context window: %v", sessionKey, err)
		}
	}
}

// storedContextWindow is the context window a backend last reported for a
// session on sessionKey's account running its model (#3333 Q10), or 0 when
// none is stored. It is what SessionContextLimit uses after a restart,
// before the backend reports again.
func (a *Agent) storedContextWindow(sessionKey string) int {
	return a.storedContextWindowSince(sessionKey, time.Time{})
}

// storedContextWindowSince is storedContextWindow, limited to a window
// reported at or after since.
func (a *Agent) storedContextWindowSince(sessionKey string, since time.Time) int {
	if a.SessionIndex == nil {
		return 0
	}
	// The session's stored account only: AccountFor would pick and bind an
	// account for a session that has none yet, and this read sits under
	// SessionContextLimit, which display paths call before a first turn.
	acct, err := a.SessionIndex.GetSessionMetadata(sessionKey, session.MetaKeyAccount)
	if err != nil || acct == "" {
		return 0
	}
	models := []string{a.ReportedSessionModel(sessionKey), a.SessionModel(sessionKey)}
	for i, m := range models {
		if m == "" || (i > 0 && m == models[0]) {
			continue
		}
		n, err := a.SessionIndex.ReportedContextWindowSince(acct, m, since)
		if err != nil {
			a.logger().Warnf("session=%s read reported context window: %v", sessionKey, err)
			return 0
		}
		if n > 0 {
			return n
		}
	}
	return 0
}

// SessionFormat returns the effective wire format for the session: the format
// leg of the one-owner model tuple (see SessionModelTuple) — the owning
// session's override, else the agent default.
func (a *Agent) SessionFormat(sessionKey string) string {
	return a.SessionModelTuple(sessionKey).Format
}

// SessionClient returns the effective client for the session: the client leg
// of the one-owner model tuple (see SessionModelTuple) — the owning session's
// override, else the agent default.
func (a *Agent) SessionClient(sessionKey string) provider.Client {
	return a.SessionModelTuple(sessionKey).Client
}

// SessionNoCompact returns the effective no_compact setting for the session.
func (a *Agent) SessionNoCompact(sessionKey string) bool {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	return sm.noCompact
}

// SetSessionNoCompact sets the per-session no_compact override and persists it.
func (a *Agent) SetSessionNoCompact(sessionKey string, value bool) {
	a.setMetaLocked(sessionKey, func(sm *sessionMeta) {
		sm.noCompact = value
	})
	val := ""
	if value {
		val = "true"
	}
	a.persistSessionString(sessionKey, session.MetaKeyNoCompact, val)
}

// SessionShowToolCalls returns the per-session show_tool_calls override (empty = not overridden).
// It never falls back to config: read as a per-chat choice, a config value hid
// each app device's choice (#3484) and the platform's own value (#3485). The
// value in effect is effectiveShowToolCalls.
func (a *Agent) SessionShowToolCalls(sessionKey string) string {
	return a.getStringSetting(sessionKey, settingShowToolCalls)
}

// SetSessionShowToolCalls sets the per-session show_tool_calls override and persists it.
func (a *Agent) SetSessionShowToolCalls(sessionKey, value string) {
	a.setStringSetting(sessionKey, value, settingShowToolCalls)
}

// SessionDisplayShowThinking returns the per-session display show_thinking override (empty = not overridden).
func (a *Agent) SessionDisplayShowThinking(sessionKey string) string {
	return a.getStringSetting(sessionKey, settingDisplayShowThinking)
}

// SetSessionDisplayShowThinking sets the per-session display show_thinking override and persists it.
func (a *Agent) SetSessionDisplayShowThinking(sessionKey, value string) {
	a.setStringSetting(sessionKey, value, settingDisplayShowThinking)
}

// SessionStreamOutput returns the per-session stream_output override (empty = not overridden).
func (a *Agent) SessionStreamOutput(sessionKey string) string {
	return a.getStringSetting(sessionKey, settingStreamOutput)
}

// SetSessionStreamOutput sets the per-session stream_output override and persists it.
func (a *Agent) SetSessionStreamOutput(sessionKey, value string) {
	a.setStringSetting(sessionKey, value, settingStreamOutput)
}

// SessionDisplayWidth returns the per-session display_width override (empty = not overridden).
func (a *Agent) SessionDisplayWidth(sessionKey string) string {
	return a.getStringSetting(sessionKey, settingDisplayWidth)
}

// SetSessionDisplayWidth sets the per-session display_width override and persists it.
func (a *Agent) SetSessionDisplayWidth(sessionKey, value string) {
	a.setStringSetting(sessionKey, value, settingDisplayWidth)
}

// SessionDisplaySettings returns the session's stored display overrides, as
// every platform reads them (platform.AgentConnectionParams.DisplayOverrideFn).
// An empty field means the session stores none: the platform's own resolved
// config applies.
func (a *Agent) SessionDisplaySettings(sessionKey string) platform.DisplaySettings {
	return platform.DisplaySettings{
		ShowToolCalls: a.SessionShowToolCalls(sessionKey),
		ShowThinking:  a.SessionDisplayShowThinking(sessionKey),
		StreamOutput:  a.SessionStreamOutput(sessionKey),
		DisplayWidth:  a.SessionDisplayWidth(sessionKey),
	}
}

// ClearSessionDisplayOverrides removes all per-session display overrides.
func (a *Agent) ClearSessionDisplayOverrides(sessionKey string) {
	a.SetSessionShowToolCalls(sessionKey, "")
	a.SetSessionDisplayShowThinking(sessionKey, "")
	a.SetSessionStreamOutput(sessionKey, "")
	a.SetSessionDisplayWidth(sessionKey, "")
}

// SessionOverrides returns a map of prefix→value for all non-empty session overrides.
func (a *Agent) SessionOverrides(sessionKey string) map[string]string {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	defer a.metaMu.Unlock()

	overrides := make(map[string]string)
	for _, s := range allSessionStringSettings {
		if v := s.getter(sm); v != "" {
			overrides[s.prefix] = v
		}
	}
	if sm.noCompact {
		overrides[session.MetaKeyNoCompact] = "true"
	}
	return overrides
}

// ClearAllSessionOverrides removes all per-session overrides (string settings + no_compact).
func (a *Agent) ClearAllSessionOverrides(sessionKey string) {
	// The model goes first, whole: what the backend reported for it and the
	// conversation's record go with an override, and stay without one.
	if _, set := a.SessionOverrides(sessionKey)[session.MetaKeyModel]; set {
		a.SetSessionModel(sessionKey, "", "", "", nil)
	}
	for _, s := range allSessionStringSettings {
		a.setStringSetting(sessionKey, "", s)
	}
	a.SetSessionNoCompact(sessionKey, false)

	// Clear model client overrides
	a.setMetaLocked(sessionKey, func(sm *sessionMeta) {
		sm.client = nil
	})
}

// RestoreSessionOverrides loads per-session effort/thinking/model/no_compact from session metadata.
func (a *Agent) RestoreSessionOverrides(sessionKey string) {
	if a.SessionIndex == nil {
		return
	}
	var restored []string

	// Restore all string settings from session metadata.
	for _, s := range allSessionStringSettings {
		setter := s.setter
		val, err := a.SessionIndex.GetSessionMetadata(sessionKey, s.prefix)
		if err != nil {
			a.logger().Warnf("session=%s restore %s: %v", sessionKey, s.prefix, err)
			continue
		}
		if val != "" {
			a.setMetaLocked(sessionKey, func(sm *sessionMeta) { setter(sm, val) })
			restored = append(restored, s.prefix+"="+val)
		}
	}

	// Resolve client for restored model+endpoint+format.
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	model, ep, format := sm.model, sm.modelEndpoint, sm.modelFormat
	a.metaMu.Unlock()

	if model != "" {
		if ep != "" && format != "" && a.ClientProvider != nil {
			if c := a.ClientProvider.GetClient(ep, format); c != nil {
				a.setMetaLocked(sessionKey, func(sm *sessionMeta) { sm.client = c })
			}
		}
	}

	// Restore no_compact (bool, not string).
	val, err := a.SessionIndex.GetSessionMetadata(sessionKey, session.MetaKeyNoCompact)
	if err != nil {
		a.logger().Warnf("session=%s restore no_compact: %v", sessionKey, err)
	}
	if val != "" {
		a.setMetaLocked(sessionKey, func(sm *sessionMeta) { sm.noCompact = (val == "true") })
		restored = append(restored, "no_compact")
	}

	if len(restored) > 0 {
		a.logger().Infof("restored session overrides for %s: %s", sessionKey, strings.Join(restored, ", "))
	}
}

func (a *Agent) getSessionMeta(key string) *sessionMeta {
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	if a.meta == nil {
		a.meta = make(map[string]*sessionMeta)
	}
	m, ok := a.meta[key]
	if !ok {
		m = &sessionMeta{}
		// Hydrate lastMessageTime from the session index so the [meta] gap=
		// and cache-bust idle detection have a sane baseline after a restart
		// (in-memory meta is empty). last_cache_touch is the matching signal —
		// last turn of any trigger, which is what lastMessageTime tracks at
		// runtime. This runs before the first post-restart turn's gap is read.
		if a.SessionIndex != nil {
			if t, ok := a.SessionIndex.LastCacheTouch(key); ok {
				m.lastMessageTime = t
			}
		}
		a.meta[key] = m
	}
	return m
}

// setMetaLocked sets the session meta value while holding metaMu.
// Caller must NOT hold metaMu.
func (a *Agent) setMetaLocked(sessionKey string, setter func(*sessionMeta)) {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	setter(sm)
	a.metaMu.Unlock()
}

// persistSessionString persists a string key-value pair to SessionIndex.
// Deletes the key if value is empty.
func (a *Agent) persistSessionString(sessionKey, prefix, value string) {
	if a.SessionIndex == nil {
		return
	}
	if value == "" {
		_ = a.SessionIndex.DeleteSessionMetadata(sessionKey, prefix)
	} else if err := a.SessionIndex.SetSessionMetadata(sessionKey, prefix, value); err != nil {
		a.logger().Errorf("session=%s persist %s: %v", sessionKey, prefix, err)
	}
}

// ClearSessionState drops all per-session runtime and persisted state for a
// session after its history is reset: the meta map entry (model/effort
// overrides, cache baselines), the turn lock, and all session_metadata rows
// (cc_resume_id, no_compact, orientation_consumed, last_activity, …) except
// the named account (account_pin, #3492), which it writes back. The
// session key is a stable identity — a reset session keeps its key but starts
// from a clean slate.
func (a *Agent) ClearSessionState(sessionKey string) {
	accounting.NoteCacheReset(sessionKey) // a deliberate reset starts a new cache lineage (#2930)
	a.DelegatedManager.forgetConversationModel(sessionKey)
	a.metaMu.Lock()
	delete(a.meta, sessionKey)
	a.metaMu.Unlock()

	// Kept while held: removing a held mutex would let the next turn take a
	// fresh one and run beside the holder (#2283, dropTurnLock).
	a.dropTurnLock(sessionKey)

	if a.SessionIndex != nil {
		// The account a caller named for the session (#3492) outlives the
		// reset: the session's next binding goes to it, not to the pick.
		pin := a.Accounts().PinOf(sessionKey)
		if err := a.SessionIndex.DeleteAllSessionMetadata(sessionKey); err != nil {
			a.logger().Errorf("clear session metadata %s: %v", sessionKey, err)
		}
		// The stored account went with the rest: the session starts again as
		// a new one (#3186).
		a.Accounts().Forget(sessionKey)
		if pin != "" {
			a.persistSessionString(sessionKey, session.MetaKeyAccountPin, pin)
		}
		// last_cache_touch is a session_index COLUMN, not session_metadata, so
		// DeleteAllSessionMetadata leaves it stale. Null it so keepalive treats
		// the reset session as having no live cache to warm.
		a.SessionIndex.ClearCacheTouch(sessionKey)
		a.emitCacheExpiry(sessionKey) // emits 0 (no cache) → client shows WARM, nothing to re-warm
	}
	// A branch made before the reset must not stamp it warm again (#2967).
	a.forgetBranchRootWarmsFor(sessionKey)

	a.logger().Infof("session state cleared %s", sessionKey)
}

// ResetCacheBaseline clears the cache-read baseline for a session so that the
// next API call won't trigger a false cache-bust warning. Call this after any
// operation that changes the message prefix (e.g. manual compaction).
func (a *Agent) ResetCacheBaseline(sessionKey string) {
	accounting.NoteCacheReset(sessionKey) // and the cache watch's (#2930)
	a.setMetaLocked(sessionKey, func(sm *sessionMeta) { sm.prevCacheRead = 0 })
}

// resetAfterCompaction drops what a compaction made stale on sm: its cached
// system prompt (compaction may have changed memory files; only this session's
// goes, so other sessions keep their byte-identical prompts) and its cache
// baseline (the next request has a different prefix).
func (a *Agent) resetAfterCompaction(sm *sessionMeta) {
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	sm.systemBlocks = nil
	sm.prevCacheRead = 0
}

// stampLastMessageTime records the turn's message time, the base of the next
// turn's [meta] gap=.
func (a *Agent) stampLastMessageTime(ts *TurnState) {
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	ts.SessionMeta.lastMessageTime = ts.UserMessageTime()
}

// snapshotSessionMeta returns a copy of the session's meta, for a reader that
// uses several fields or holds them across slow work. The copy shares
// systemBlocks and client with the original: it is for reading only.
func (a *Agent) snapshotSessionMeta(sessionKey string) sessionMeta {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	return *sm
}

// formatCost formats a dollar cost, trimming unnecessary trailing zeros.
// $0.0000 → "$0", $1.2300 → "$1.23", $0.0016 → "$0.0016".
func formatCost(cost float64) string {
	if cost == 0 {
		return "$0"
	}
	s := fmt.Sprintf("$%.4f", cost)
	// Trim trailing zeros after the decimal point, but keep at least
	// two decimal places for non-zero values (e.g. $1.20 not $1.2).
	if i := len(s) - 1; s[i] == '0' {
		for i > 0 && s[i] == '0' {
			i--
		}
		if s[i] == '.' {
			i-- // drop the dot too if all decimals were zero
		}
		s = s[:i+1]
	}
	return s
}

// PrevRequestTime reports when the session last ran a turn BEFORE the one in
// flight — prevRequestTime, the last_cache_touch captured at turn entry (the
// index itself already holds this turn's time by the time inference starts).
// ok=false when no earlier turn is known.
func (a *Agent) PrevRequestTime(sessionKey string) (time.Time, bool) {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	t := sm.prevRequestTime
	a.metaMu.Unlock()
	return t, !t.IsZero()
}
