package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"foci/internal/agent"
	"foci/internal/app"
	"foci/internal/command"
	"foci/internal/config"
	"foci/internal/defersend"
	"foci/internal/platform"
	"foci/internal/route"
	"foci/internal/session"
	"foci/internal/tools"
	"foci/internal/voice"
	"foci/shared/prompts"
)

// logBodyPreviewChars bounds how much of a prompt body previewForLog keeps.
const logBodyPreviewChars = 120

// previewForLog returns a short, bounded, single-line preview of a prompt
// body for a service-log line — never the full text. #1838: the "[http]
// send" INFO line used to write the entire body inline, unbounded; a routine
// window-grep of foci.log (the standard first move in almost every
// investigation) could pull KBs of private prompt content into an unrelated
// agent's context purely by substring coincidence. Keeping a short prefix
// plus the total byte length preserves greppability/auditability without
// turning the service log into a message store — the full text still lives
// wherever payloads are already logged (e.g. conversation.db).
func previewForLog(body string) string {
	if utf8.RuneCountInString(body) <= logBodyPreviewChars {
		return fmt.Sprintf("%dB %q", len(body), body)
	}
	runes := []rune(body)
	return fmt.Sprintf("%dB %q…", len(body), string(runes[:logBodyPreviewChars]))
}

// agentResolver returns the agent instance for the given ID, or the first agent if empty.
type agentResolver func(agentID string) (*agentInstance, bool)

// userActivityChecker reports whether a real user has interacted with the agent
// within the given duration. Reads the derived max of session_index
// last_user_activity_at (written only on real-time interactive turns —
// telegram/app/discord/voice — or an HTTP request declared human). This is
// the narrow signal used by --if-user-active / --if-user-inactive —
// independent of any agent turns triggered by /send, cron, webhook, or the
// agent itself.
type userActivityChecker func(agentID string, within time.Duration) bool

// sessionActivityChecker reports whether the session at the given base has had
// its cached context touched by any turn within the given duration. Reads
// session_index.last_cache_touch, bumped by OrchestrateFullTurn on every
// turn-init path (memory turns included — they warm the cache). This is the
// broad cache-freshness signal used by --if-active / --if-inactive together
// with the in-flight short-circuit applied at the gate site.
type sessionActivityChecker func(sessionBase string, within time.Duration) bool

// activityGateInputs bundles the per-request facts the gate needs to evaluate
// the four activity conditions. AgentID and SessionBase scope the lookups;
// InFlight is the runtime "doing something now" signal computed by the
// handler (Agent.IsTurnInFlight(SessionBase)). The four If* strings are
// duration values from the request body or query string ("" = condition not
// applied).
type activityGateInputs struct {
	AgentID     string
	SessionBase string
	InFlight    bool
	// LastTurnEnd is the wall-clock moment the most recent turn on SessionBase
	// finished (Agent.LastTurnEnd) — zero if none since process start. Together
	// with InFlight it measures CONTINUOUS dead time: a session whose last turn
	// ended within the wait window still counts as active, so a deferred send is
	// not released into the gap between back-to-back turns. Zero value is
	// ignored (falls back to the durable last_cache_touch signal).
	LastTurnEnd    time.Time
	IfUserActive   string
	IfUserInactive string
	IfActive       string
	IfInactive     string
	LogTag         string
	Endpoint       string
}

// gateEvaluator evaluates an activity gate against inputs and writes the
// skip response if the gate trips. Returns true if the request should
// proceed, false if it has been short-circuited (response already written).
type gateEvaluator func(w http.ResponseWriter, in activityGateInputs) bool

// buildResolvers creates the resolveAgent and gate helpers from handler deps.
// The returned gate closure captures both activity checkers and applies the
// four-condition gate logic; handlers compute SessionBase + InFlight and
// pass them in via activityGateInputs.
func buildResolvers(d httpHandlerDeps) (agentResolver, gateEvaluator) {
	resolveAgent := func(agentID string) (*agentInstance, bool) {
		if agentID == "" {
			if inst, ok := d.agents.Default(); ok {
				return inst, true
			}
		}
		return d.agents.Get(agentID)
	}

	isUserActive, isSessionActive := buildActivityCheckers(d)
	gate := func(w http.ResponseWriter, in activityGateInputs) bool {
		return checkActivityGate(w, in, isUserActive, isSessionActive)
	}

	return resolveAgent, gate
}

// buildActivityCheckers returns the user- and session-activity probes used by
// both the one-shot if-gate and the wait evaluator. Both are scoped to the
// RESOLVED target session (not the agent-wide max): "did a human/turn touch
// THIS session recently", matching what the caller is about to send to.
func buildActivityCheckers(d httpHandlerDeps) (userActivityChecker, sessionActivityChecker) {
	isUserActive := func(sessionKey string, within time.Duration) bool {
		if d.sessionIndex == nil {
			return true
		}
		if sessionKey == "" {
			return false
		}
		last, ok := d.sessionIndex.LastUserActivity(sessionKey)
		if !ok {
			return false
		}
		return time.Since(last) <= within
	}
	isSessionActive := func(sessionBase string, within time.Duration) bool {
		if d.sessionIndex == nil || sessionBase == "" {
			return false
		}
		touched, ok := d.sessionIndex.LastCacheTouch(sessionBase)
		if !ok {
			return false
		}
		return time.Since(touched) <= within
	}
	return isUserActive, isSessionActive
}

// notifyHumanInteraction stamps the agent's in-process interaction receipt for
// a human-declared HTTP request (#1130) — the same stamp the platforms'
// OnUserMessage hook leaves — so the request counts as attention for the
// periodic idle checks even when its turn is queued behind in-flight work or
// it starts no turn at all. It belongs to the DISPATCH boundary: call it only
// once the request is actually running or queued, never while a gate or a
// validation error can still refuse it — a request that fails to dispatch is
// not user attention. No-op when the agent has no periodic runner
// (inst.kaRunner == nil — e.g. an agent whose keepalive/periodic runner is
// not configured).
func notifyHumanInteraction(inst *agentInstance) {
	if inst.kaRunner != nil {
		inst.kaRunner.NotifyInteraction()
	}
}

// stampHumanCommandDispatch stamps BOTH user-activity receipts for a
// human-declared request whose dispatch starts no turn — a /command dispatch,
// or a /send whose text is a slash command (#1130): no turn ever runs for
// them, so nothing else would write last_user_activity_at for the session,
// and the in-process receipt mirrors what a platform slash command leaves
// (the app's command path fires OnUserMessage too). Call it only once a
// command actually HANDLED the request — a name the registry answers still
// counts, a registered command that fails to dispatch does not. No-op with
// no session index or an empty key.
func stampHumanCommandDispatch(d httpHandlerDeps, inst *agentInstance, sessionKey string) {
	notifyHumanInteraction(inst)
	if d.sessionIndex != nil && sessionKey != "" {
		d.sessionIndex.TouchUserActivity(sessionKey, time.Now())
	}
}

// resolveTargetSession resolves an endpoint's (agent, session-selector) pair
// through the single route.Resolver ladder, writing the appropriate HTTP error
// on failure. Every endpoint that takes a session selector resolves here, so
// /send, /branch, /webhook and /command's optional session selector (#2296)
// behave identically (only a selector-less /command targets the default
// session directly, via resolveDefaultSession — the same ladder minus
// CreateDefault minting): exact key → named session → chat
// alias → create-named — an unknown-but-valid name resolves to a NEW, empty
// named key (Ruling #2284, Dick 2026-10-09: keep); empty selector → the
// agent's default session. Returns ok=false after an error response has been
// written.
func resolveTargetSession(d httpHandlerDeps, w http.ResponseWriter, agentID, selector, policy, endpoint string) (route.Resolution, route.Receipt, bool) {
	// CreateDefault is set here and nowhere else in the HTTP layer: /send,
	// /branch, /webhook and /command's session selector are delivery paths,
	// so an agent whose every conversation is archived gets one minted
	// rather than a 412 (#1859).
	r := &route.Resolver{Index: d.sessionIndex, PreferredPlatform: d.cfg.DefaultPlatformFor, CreateDefault: d.createDefault}
	t := route.Target{Agent: agentID, Rest: selector, Create: true, Policy: route.PolicyFallback}
	if strings.Contains(selector, "?") {
		// Selector may carry embedded params (create=/policy=) — parse the
		// full canonical target form. A selector that literally names a chat
		// alias keeps its '?' (#2158).
		parsed, err := r.ParseTarget(agentID + "/" + selector)
		if err != nil {
			httpLog.Warnf("POST %s: %v", endpoint, err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return route.Resolution{}, route.Receipt{}, false
		}
		t = parsed
	}
	if policy != "" {
		// An explicit request-level policy field overrides.
		p, err := route.ParsePolicy(policy)
		if err != nil {
			httpLog.Warnf("POST %s: %v", endpoint, err)
			http.Error(w, err.Error(), http.StatusBadRequest)
			return route.Resolution{}, route.Receipt{}, false
		}
		t.Policy = p
	}
	res, err := r.Resolve(t)
	if err == nil && d.sessionIndex != nil && d.sessionIndex.SessionArchived(res.SessionKey) {
		// A session whose app conversation is archived is refused with 409
		// before any gate or turn, as send_to_session refuses it (#3024): a
		// turn there is delivered where nobody sees it. Every HTTP entry point
		// that names a target resolves here (/send, /branch, /webhook,
		// /command's selector). The default rung never resolves to an archived
		// chat, so only a named session is refused.
		aerr := &session.ArchivedSessionError{SessionKey: res.SessionKey}
		httpLog.Warnf("POST %s: %v", endpoint, aerr)
		http.Error(w, aerr.Error(), http.StatusConflict)
		return route.Resolution{}, route.Receipt{}, false
	}
	if err == nil {
		rcpt := res.ReceiptFor(t)
		if t.Policy != route.PolicyFallback {
			rcpt.Policy = string(t.Policy)
		}
		return res, rcpt, true
	}
	httpLog.Warnf("POST %s: %v", endpoint, err)
	switch {
	case errors.Is(err, route.ErrNoSession):
		http.Error(w, "no active session — send a message to the bot first", http.StatusPreconditionFailed)
	case errors.Is(err, session.ErrAliasAmbiguous):
		http.Error(w, fmt.Sprintf("chat alias %q matches multiple chats — rename to disambiguate", selector), http.StatusConflict)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
	return route.Resolution{}, route.Receipt{}, false
}

// openNewSessionChat opens an app chat for the session a /send just created by
// name (#3097). selector is the request's session selector: the create rung
// with an empty selector is the default rung's own mint, never this. A failure
// (no app provider, an agent with no app connection) leaves the send to run in
// the background, as before this feature, and is logged.
func openNewSessionChat(d httpHandlerDeps, agentID, selector string, res route.Resolution, background bool) {
	if res.Rung != route.RungCreated || selector == "" || d.openSessionChat == nil {
		return
	}
	if background {
		httpLog.Infof("send: new session %s stays background-only (no app chat)", res.SessionKey)
		return
	}
	if _, err := d.openSessionChat(agentID, res.SessionKey); err != nil {
		httpLog.Infof("send: new session %s has no app chat: %v", res.SessionKey, err)
	}
}

// handleSend returns the handler for POST /send.
func handleSend(d httpHandlerDeps, resolveAgent agentResolver, gate gateEvaluator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Agent          string `json:"agent"`
			Session        string `json:"session"`
			Policy         string `json:"policy"` // strict | fallback | broadcast (delivery policy)
			Text           string `json:"text"`
			Model          string `json:"model"`
			Human          bool   `json:"human"` // #1130: caller declares a human sent this
			Steer          string `json:"steer"` // #1318: "steer" | "queue" | "" (unknown → default)
			IfUserActive   string `json:"if_user_active"`
			IfUserInactive string `json:"if_user_inactive"`
			IfActive       string `json:"if_active"`
			IfInactive     string `json:"if_inactive"`
			waitRequest
			Async bool `json:"async"`
			// Background keeps a session this send creates by name out of
			// the app; without it the new session gets an app chat (#3097).
			Background bool `json:"background"`
			// Account names the account of the agent's pool the session
			// must run on (#3492, http_account.go): its folder, email or
			// key. "" = the session keeps its account, or takes the pick.
			Account string `json:"account"`
		}
		if !decodeCappedJSON(w, r, &req) {
			return
		}
		if req.Text == "" {
			http.Error(w, "bad request: need {\"text\": \"...\"}", http.StatusBadRequest)
			return
		}

		inst, ok := resolveAgent(req.Agent)
		if !ok {
			httpLog.Warnf("POST /send: unknown agent %q", req.Agent)
			http.Error(w, fmt.Sprintf("unknown agent: %q", req.Agent), http.StatusBadRequest)
			return
		}
		if !checkRequestAccount(w, inst, req.Account, "/send") {
			return
		}

		// Resolve session before gating so the activity gate can consult
		// last_activity / IsTurnInFlight for the session this request
		// actually targets (TODO #753 — per-session granularity).
		res, rcpt, ok := resolveTargetSession(d, w, inst.id, req.Session, req.Policy, "/send")
		if !ok {
			return
		}
		sessionKey := res.SessionKey

		sessionBase := sessionKey
		if !gate(w, activityGateInputs{
			AgentID:        inst.id,
			SessionBase:    sessionBase,
			InFlight:       inst.ag.IsTurnInFlight(sessionBase),
			LastTurnEnd:    inst.ag.LastTurnEnd(sessionBase),
			IfUserActive:   req.IfUserActive,
			IfUserInactive: req.IfUserInactive,
			IfActive:       req.IfActive,
			IfInactive:     req.IfInactive,
			LogTag:         "http",
			Endpoint:       "/send",
		}) {
			return
		}

		// The account the caller named (#3492): bound now, after the skip
		// gates (a skipped send binds nothing) and before the defer gates,
		// so a deferred send's turn finds its session on that account (the
		// deferred record carries only the session key).
		if !pinRequestAccount(w, inst, sessionKey, req.Account, "/send") {
			return
		}

		// A NEW named session gets a chat in the app, as if the user had
		// opened one on it, unless the caller asked for background-only
		// (#3097, Dick 2026-11-13). It runs after the skip gates, so a skipped
		// send leaves no empty chat, and before the defer gates, so a deferred
		// send's chat is there when its turn runs (the deferred record carries
		// only the session key). Only the create-named rung qualifies: an
		// existing session keeps whatever chat it has or lacks, and the
		// default rung already mints its own (createDefault).
		openNewSessionChat(d, inst.id, req.Session, res, req.Background)

		// Wait/defer gate. Unless the caller opts out (wait_none) or the caller
		// gave no gate flag at all — in which case /send defaults to wait_cold=1m
		// to avoid interleaving with an active session — a wait condition that
		// does not hold now enqueues the send for later delivery by the sweep
		// (persisted, restart-surviving) instead of blocking or dropping.
		// This default is /send-only: /branch and /command run now when no
		// wait field is given (#1272). A per-message steer choice skips only
		// this implicit default (#1318): a running turn counts as active, so
		// the default would defer every --steer until turn-end + 1m idle and
		// the choice could not do the one thing it exists for. Explicit
		// --if-*/--wait-* gates still apply verbatim to choice-carrying sends.
		pref := platform.SteerPreferenceFromWire(req.Steer)
		wc := req.conds()
		noIfGate := req.IfActive == "" && req.IfInactive == "" && req.IfUserActive == "" && req.IfUserInactive == ""
		if !wc.none && !wc.any() && noIfGate && pref == platform.SteerDefault {
			wc.cold = "1m"
		}
		deferredRec := defersend.Record{
			Kind: defersend.KindSend, AgentID: inst.id, SessionKey: sessionKey,
			Text: req.Text, Policy: string(res.Policy), Model: req.Model,
			Steer: req.Steer,
		}

		// Rate-limit gate (#1417): a session whose endpoint is currently
		// rate-limited must never be dispatched now — that would be a
		// guaranteed-fail API call and, for an async send, a silently dropped
		// message (deliverBufferedQueued just logs "async error" and returns).
		// Unlike the activity conditions below, this is a hard capacity
		// constraint rather than a scheduling preference, so it applies even
		// under wait_none/--no-gate. It folds into the SAME persisted
		// defer-then-sweep mechanism as the activity wait gates
		// (enqueueDeferred / deferSweeper.sweep, which independently
		// withholds delivery while the gate stays closed) — the existing 10s
		// sweep tick becomes the "dispatch one at a time once the gate opens"
		// replay for /send, mirroring the rate limit gate's own per-endpoint
		// queue used for system-triggered work.
		if limited, reason := inst.ag.SessionRateLimited(sessionKey); limited {
			if d.deferStore != nil {
				enqueueDeferred(w, d, deferredRec, wc, rcpt)
				return
			}
			// Store unavailable: degrade to immediate send (a user-trigger
			// recovery probe) rather than failing outright.
			deferLog.Warnf("%s but defer store unavailable — sending now (agent=%s session=%s)", reason, inst.id, sessionKey)
		}

		if deferUnmetWait(w, d, activityGateInputs{
			AgentID:     inst.id,
			SessionBase: sessionBase,
			InFlight:    inst.ag.IsTurnInFlight(sessionBase),
			LastTurnEnd: inst.ag.LastTurnEnd(sessionBase),
		}, wc, deferredRec, rcpt) {
			return
		}

		if req.Model != "" {
			if err := applyModelOverride(inst, sessionKey, req.Model, inst.modelsOf(d.cfg)); err != nil {
				http.Error(w, fmt.Sprintf("bad model: %v", err), http.StatusBadRequest)
				return
			}
		}

		// #1130: a human declaration's receipts start here, at the dispatch
		// boundary — every gate has passed and the request runs now. Every
		// earlier return (skip, defer, rate limit, bad model) records
		// nothing, so a request's own declaration can never satisfy or block
		// its own if_user_*/wait_user_* gate, which was read earlier in this
		// same invocation. A request refused before its turn starts (full
		// inbox) records nothing. A turn that starts and then fails has
		// already stamped the durable last_user_activity_at at turn entry
		// (recordTurnActivity, before inference); only the in-process receipt
		// below is skipped (#2237).

		httpLog.Infof("send (agent=%s, session=%s): %s", inst.id, sessionKey, previewForLog(req.Text))

		if strings.HasPrefix(req.Text, "/") {
			cmdReq := command.RequestFromText(req.Text, sessionKey, "", 0)
			cmdReq.Source = command.SourceHTTP
			cmdCtx := tools.WithSessionKey(d.ctx, sessionKey)
			if result, ok, _ := inst.cmds.Dispatch(cmdCtx, cmdReq, inst.cc); ok {
				// A dispatched slash command starts no turn, so nothing else
				// would stamp either receipt — write both here (#1130).
				if req.Human {
					stampHumanCommandDispatch(d, inst, sessionKey)
				}
				writeJSONReceipt(w, result.DisplayText(), rcpt)
				return
			}
		}

		app.DeliverExternalPrompt(sessionKey, req.Text)

		// Per-message delivery choice (#1318): dispatch as a USER envelope so
		// Inbox.Enqueue's existing routing honours the choice. Two shapes keep
		// today's paths because the choice cannot matter there:
		//   - policy=broadcast — the fan-out contract returns the reply in the
		//     body AND to every live surface; a user envelope has no such
		//     contract, so the mode is inert (documented exception);
		//   - sync + idle session — the blocking reply is preserved; with
		//     nothing in flight the choice is inert (a pending foci_ask holds
		//     the turn like today instead of consuming it as an answer).
		// Sync + a turn in flight returns the 202 accepted receipt immediately:
		// the reply belongs to the in-flight/following turn, and blocking on it
		// could hang on a raced fold.
		if steerChoiceRoutes(pref, res.Policy) && (req.Async || inst.ag.IsTurnInFlight(sessionKey)) {
			ok := enqueueSteerChoice(inst, d, sessionKey, req.Text, pref, req.Human, res.Policy)
			writeSteerChoiceReceipt(w, ok, rcpt)
			if ok && req.Human {
				// #1130: stamp the in-process receipt only once the request
				// is actually queued — the durable timestamp is the turn's
				// own entry write via Envelope.Human.
				notifyHumanInteraction(inst)
			}
			return
		}

		sendCtx := agent.WithTrigger(d.ctx, "user")
		if req.Human {
			// The turn's entry write (recordTurnActivity) reads this marker
			// and bumps last_user_activity_at on the turn's own session key —
			// for sync AND async sends alike, both derive from sendCtx.
			sendCtx = agent.WithHumanSource(sendCtx)
		}
		// NOTE (#1385): this is the sync/async fork for /send delivery shape.
		// async → asyncDispatch → deliverBufferedQueued streams to the resolved
		// chat AS THE TURN RUNS (typing indicator + StreamingSink/SessionSink —
		// see deliverBufferedQueued's doc comment in http.go). sync (below) →
		// runAgentQueued stays on the buffered path: it returns the turn's
		// FinalText as this HTTP call's response body and does NOT also push it
		// to the chat (no PolicyBroadcast) — a blocking API caller is asking for
		// a value back, not asking the chat to show anything, so there's no
		// live surface to stream into here by default. If we ever want sync to
		// BOTH return the text to the caller AND stream/show it in chat, the way
		// to do that is a tee sink (a BufferSink for the return value +
		// StreamingSink/SessionSink for chat delivery, run off the same turn) —
		// deliberately not built now (Dick, #1385: skip the tee).
		if req.Async {
			// #1130: stamp the in-process receipt only once the request is
			// actually queued — a full inbox refused it and nothing ran. The
			// durable timestamp stays the queued turn's own entry write.
			if asyncDispatch(w, inst, d.connMgr, sendCtx, sessionKey, req.Text, "http", false, res.Policy, rcpt) && req.Human {
				notifyHumanInteraction(inst)
			}
			return
		}

		resp, err := runAgentQueued(sendCtx, inst.ag, sessionKey, req.Text)
		if err != nil {
			httpLog.Errorf("send error: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		// #1130: the turn ran — its entry write already stamped the durable
		// timestamp via the marker; stamp the in-process receipt alongside.
		if req.Human {
			notifyHumanInteraction(inst)
		}
		// PolicyBroadcast: the caller gets the response in the body AND every
		// live surface for the agent gets it delivered.
		if res.Policy == route.PolicyBroadcast {
			if cleaned := platform.StripSilencingSuffix(platform.StripSpuriousPrefix(resp)); cleaned != "" {
				broadcastResponse(d.connMgr, inst.id, sessionKey, cleaned, "http")
			}
		}
		writeJSONReceipt(w, resp, rcpt)
	}
}

// handleStatus returns the handler for GET /status.
func handleStatus(d httpHandlerDeps, resolveAgent agentResolver) http.HandlerFunc { // nolint:unparam
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		agentID := r.URL.Query().Get("agent")
		inst, ok := resolveAgent(agentID)
		if !ok {
			httpLog.Warnf("GET /status: unknown agent %q", agentID)
			http.Error(w, fmt.Sprintf("unknown agent: %q", agentID), http.StatusBadRequest)
			return
		}
		sk := defaultSessionKey(d, inst.id)
		cmdReq := command.RequestFromText("/status", sk, "", 0)
		result, ok, _ := inst.cmds.Dispatch(tools.WithSessionKey(r.Context(), sk), cmdReq, inst.cc)
		if !ok {
			http.Error(w, "status command not available", http.StatusInternalServerError)
			return
		}
		writeJSONResponse(w, result.Text)
	}
}

// runAgentCommand runs one slash command through an agent's command
// registry — the single dispatch core shared by handleCommand (immediate),
// the deferred sweep (delivery time), and the suggestion button press (#1321),
// DocPath platform send included. ok is false only for a registered command
// with no Execute function; unknown names are answered by the registry
// itself (found=true, "Unknown command" text).
func runAgentCommand(ctx context.Context, cmds *command.Registry, cc command.CommandContext, connMgr platform.ConnectionManager, agentID, sessionKey, text string) (command.Response, bool) {
	cmdReq := command.RequestFromText(text, sessionKey, "", 0)
	cmdReq.Source = command.SourceHTTP
	result, ok, _ := cmds.Dispatch(tools.WithSessionKey(ctx, sessionKey), cmdReq, cc)
	if !ok {
		return result, false
	}
	if err := sendCommandDoc(connMgr, agentID, sessionKey, result.DocPath); err != nil {
		result = withUndeliveredDocNote(result, err)
	}
	return result, true
}

// sendCommandDoc delivers a command's temp document to the asking session's
// chat through the one outbound cascade, removes it, and logs where it went. A
// fallback to the primary keeps the session's own chat when the key names one;
// only a chatless key lands in the primary's default chat, and that is a WARN.
func sendCommandDoc(connMgr platform.ConnectionManager, agentID, sessionKey, path string) error {
	if path == "" {
		return nil
	}
	conn, outcome := route.ConnFor(connMgr, agentID, sessionKey, route.PolicyFallback)
	chatID := attachmentChatID(conn, promptToSessionChat, sessionKey)
	err := platform.SendDocAndRemove(conn, chatID, path, "")
	logf := httpLog.Infof
	if err != nil || (outcome == route.DeliveredViaPrimary && session.ChatIDFromKey(sessionKey) == 0) {
		logf = httpLog.Warnf
	}
	logf("command dispatch: document for session %s: outcome=%s chat=%d err=%v", sessionKey, outcome, chatID, err)
	return err
}

// withUndeliveredDocNote makes the reply say the document did not go out: the
// command's own text can claim that it did ("Diff for X sent"). Parts is copied,
// because it belongs to the command.
func withUndeliveredDocNote(result command.Response, err error) command.Response {
	note := fmt.Sprintf("⚠️ The document was not delivered and has been removed: %v", err)
	switch {
	case len(result.Parts) > 0:
		result.Parts = append(result.Parts[:len(result.Parts):len(result.Parts)], note)
	case strings.TrimSpace(result.Text) == "":
		result.Text = note
	default:
		result.Text += "\n\n" + note
	}
	return result
}

// dispatchAgentCommand adapts runAgentCommand to the HTTP layer's agent
// instance and handler deps (dispatch contract: see runAgentCommand).
func dispatchAgentCommand(d httpHandlerDeps, inst *agentInstance, ctx context.Context, sessionKey, text string) (command.Response, bool) {
	return runAgentCommand(ctx, inst.cmds, inst.cc, d.connMgr, inst.id, sessionKey, text)
}

// handleCommand returns the handler for POST /command.
func handleCommand(d httpHandlerDeps, resolveAgent agentResolver, gate gateEvaluator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Agent          string `json:"agent"`
			Session        string `json:"session"`
			Command        string `json:"command"`
			Human          bool   `json:"human"` // #1130: caller declares a human sent this
			IfUserActive   string `json:"if_user_active"`
			IfUserInactive string `json:"if_user_inactive"`
			IfActive       string `json:"if_active"`
			IfInactive     string `json:"if_inactive"`
			waitRequest
		}
		if !decodeCappedJSON(w, r, &req) {
			return
		}
		if req.Command == "" {
			http.Error(w, "bad request: need {\"command\": \"/ping\"}", http.StatusBadRequest)
			return
		}
		inst, ok := resolveAgent(req.Agent)
		if !ok {
			httpLog.Warnf("POST /command: unknown agent %q", req.Agent)
			http.Error(w, fmt.Sprintf("unknown agent: %q", req.Agent), http.StatusBadRequest)
			return
		}

		// Session target (#2296): a non-empty selector resolves through the
		// one ladder — identically to /send and /branch, embedded
		// create=/policy= params included — BEFORE the activity gate, so the
		// gate, the defer record, the dispatch and the human stamp all act
		// on the session the caller named. An empty selector keeps the plain
		// default key: /command with no selector is a control path, so no
		// CreateDefault minting (#1859). Either arm's receipt comes from the
		// resolver's own result — the same envelope /send's slash-command
		// path uses — so the immediate dispatch answers with it and a
		// mistyped selector says where the command ran (resolved_via
		// "created") instead of landing silently on a fresh empty session.
		var res route.Resolution
		var rcpt route.Receipt
		if req.Session != "" {
			var ok bool
			res, rcpt, ok = resolveTargetSession(d, w, inst.id, req.Session, "", "/command")
			if !ok {
				return
			}
		} else {
			res, rcpt = resolveDefaultSession(d, inst.id)
		}
		sk := res.SessionKey

		// Activity gate (TODO #753): a gated command — e.g. an overnight
		// `/reset` cron with --if-inactive — is skipped when the target
		// session ran a turn recently or has one in flight. Gating here, on
		// the session this command actually targets, keeps it from
		// interrupting active or mid-turn work.
		if !gate(w, activityGateInputs{
			AgentID:        inst.id,
			SessionBase:    sk,
			InFlight:       inst.ag.IsTurnInFlight(sk),
			LastTurnEnd:    inst.ag.LastTurnEnd(sk),
			IfUserActive:   req.IfUserActive,
			IfUserInactive: req.IfUserInactive,
			IfActive:       req.IfActive,
			IfInactive:     req.IfInactive,
			LogTag:         "http",
			Endpoint:       "/command",
		}) {
			return
		}

		// Wait/defer gate (#1272): unlike /send there is NO default — a
		// command with no wait field dispatches now, exactly as before. An
		// unmet wait defers the command (persisted, restart-surviving) for
		// the sweep to dispatch once the condition holds; the caller gets the
		// 202 deferred receipt instead of a dispatch — the resolution's
		// receipt when a selector was given, so it names where the deferred
		// command will land (#2296).
		if deferUnmetWait(w, d, activityGateInputs{
			AgentID:     inst.id,
			SessionBase: sk,
			InFlight:    inst.ag.IsTurnInFlight(sk),
			LastTurnEnd: inst.ag.LastTurnEnd(sk),
		}, req.conds(), defersend.Record{
			Kind: defersend.KindCommand, AgentID: inst.id, SessionKey: sk, Text: req.Command,
		}, rcpt) {
			return
		}

		result, ok := dispatchAgentCommand(d, inst, r.Context(), sk, req.Command)
		if !ok {
			http.Error(w, "unknown command", http.StatusNotFound)
			return
		}

		// #1130: a command starts no turn, so a human declaration stamps both
		// receipts itself. Only now: after every gate passed AND a command
		// actually handled the request, so a skipped, deferred or
		// unexecutable command records nothing.
		if req.Human {
			stampHumanCommandDispatch(d, inst, sk)
		}
		// The receipt envelope /send's slash-command path uses: the command's
		// reply plus where it landed, so `foci command -s <typo>` says the
		// session was created instead of resetting a fresh empty one unseen.
		writeJSONReceipt(w, result.DisplayText(), rcpt)
	}
}

// handleBranch returns the handler for POST /branch.
func handleBranch(d httpHandlerDeps, resolveAgent agentResolver, gate gateEvaluator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		var req struct {
			Agent          string `json:"agent"`
			Text           string `json:"text"`
			Model          string `json:"model"`
			Session        string `json:"session"`
			Human          bool   `json:"human"` // #1130: caller declares a human sent this
			NoCompact      bool   `json:"no_compact"`
			NoResetHook    bool   `json:"no_reset_hook"`
			Persistent     bool   `json:"persistent"`
			IfUserActive   string `json:"if_user_active"`
			IfUserInactive string `json:"if_user_inactive"`
			IfActive       string `json:"if_active"`
			IfInactive     string `json:"if_inactive"`
			waitRequest
			Async  bool `json:"async"`
			Silent bool `json:"silent"`
			// Account names the account the branch must run on (#3492,
			// http_account.go).
			Account string `json:"account"`
		}
		if r.ContentLength > 0 {
			if !decodeCappedJSON(w, r, &req) {
				return
			}
		}

		inst, ok := resolveAgent(req.Agent)
		if !ok {
			httpLog.Warnf("POST /branch: unknown agent %q", req.Agent)
			http.Error(w, fmt.Sprintf("unknown agent: %q", req.Agent), http.StatusBadRequest)
			return
		}

		if req.Text == "" {
			req.Text = "[BRANCH]"
		}
		if !checkRequestAccount(w, inst, req.Account, "/branch") {
			return
		}

		// Resolve parent session before gating so the activity gate can
		// consult the parent's last_activity / IsTurnInFlight. Branch turns
		// record last_activity against their parent root, so a turn running
		// in any branch correctly registers as activity under the parent.
		branchRes, branchRcpt, ok := resolveTargetSession(d, w, inst.id, req.Session, "", "/branch")
		if !ok {
			return
		}
		parentKey := branchRes.SessionKey

		parentBase := parentKey
		gateIn := activityGateInputs{
			AgentID:        inst.id,
			SessionBase:    parentBase,
			InFlight:       inst.ag.IsTurnInFlight(parentBase),
			LastTurnEnd:    inst.ag.LastTurnEnd(parentBase),
			IfUserActive:   req.IfUserActive,
			IfUserInactive: req.IfUserInactive,
			IfActive:       req.IfActive,
			IfInactive:     req.IfInactive,
			LogTag:         "branch",
			Endpoint:       "/branch",
		}
		if !gate(w, gateIn) {
			return
		}

		// R1 (option B): the cannot-branch send fallback is for the agent's
		// DEFAULT session only — the key an EMPTY selector resolves to. With
		// no selector that is parentKey by definition, including a
		// CreateDefault-minted main key (#1859: resolveTargetSession resolved
		// THROUGH the create hook, and re-resolving must never mint a
		// conversation just for the comparison). A named selector must name
		// that key itself to keep the fallback. Computed before the wait
		// gates: the #2301 refusal below needs the same oracle runBranchTurn
		// gets.
		parentIsDefault := req.Session == "" || parentKey == defaultSessionKey(d, inst.id)

		// #2301: a wait-carrying branch of a NAMED parent on a backend that
		// cannot branch is refused at ENQUEUE — the same 422, from the same
		// shared refusal, the request would get without the wait (Dick,
		// 2026-10-10): its delivery could only ever end in that refusal, so
		// a 202 "deferred" would hide it until the sweep dropped the record,
		// and the caller would never learn nothing ran. The gate asks wait
		// PRESENCE (the same test deferUnmetWait uses), not unmet-ness — a
		// condition that holds now skips the deferral below and meets the
		// same refusal in runBranchTurn (so a malformed duration on this
		// shape answers the 422, not deferUnmetWait's 400). Nothing is
		// stored: the return precedes the defer store entirely. Everything
		// else still defers below — the default parent (its delivery ends in
		// the allowed send fallback), an API agent and a branching backend.
		wc := req.conds()
		if wc.present() && backendCannotBranch(inst) && !parentIsDefault {
			writeUnbranchableParent(w, refuseBranchOnNamedParent(inst, parentKey, true))
			return
		}

		// Wait/defer gate (#1272): unlike /send there is NO default — a
		// branch with no wait field runs now, exactly as before. An unmet
		// wait (evaluated against the resolved PARENT session) stores the
		// request and the sweep creates the branch once the condition holds —
		// forking from the parent's state at DELIVERY time. Deferred requests
		// are inherently async: --sync callers get the 202 deferred receipt
		// now too.
		if deferUnmetWait(w, d, gateIn, wc, defersend.Record{
			Kind: defersend.KindBranch, AgentID: inst.id, SessionKey: parentKey, Text: req.Text,
			Model: req.Model, NoCompact: req.NoCompact, NoResetHook: req.NoResetHook, Persistent: req.Persistent, Silent: req.Silent,
			Account: req.Account,
		}, branchRcpt) {
			return
		}

		// #1130: a human declaration takes effect only now — every gate has
		// passed and the branch runs. The durable timestamp is written by the
		// branch turn's own entry write (runBranchTurn carries the human flag
		// to the turn context), landing on the NEW branch session key; the
		// in-process receipt waits for the run below, so a bad model, fork
		// error or full inbox stamps nothing.
		result, err := runBranchTurn(d, inst, parentKey, parentIsDefault, branchRcpt, branchTurnOptions{
			Text: req.Text, Model: req.Model,
			NoCompact: req.NoCompact, NoResetHook: req.NoResetHook, Persistent: req.Persistent, Silent: req.Silent,
			Account: req.Account,
		}, !req.Async, req.Human)
		if err == nil {
			if req.Human {
				notifyHumanInteraction(inst)
			}
			if result.AccountNotice != "" {
				w.Header().Set(accountNoticeHeader, result.AccountNotice)
			}
			if req.Async {
				writeAccepted(w, result.Receipt, "")
				return
			}
			writeJSONReceipt(w, result.Resp, result.Receipt)
			return
		}
		switch {
		case errors.Is(err, errBranchBadModel):
			http.Error(w, err.Error(), http.StatusBadRequest)
		case errors.Is(err, errBranchUnbranchableParent):
			writeUnbranchableParent(w, err)
		case errors.Is(err, errBranchInboxFull):
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		case errors.Is(err, errBranchAccount):
			http.Error(w, err.Error(), accountErrorStatus(err))
		default:
			// createBranchSession / runBranchTurn already logged the cause.
			http.Error(w, "internal error", http.StatusInternalServerError)
		}
	}
}

// writeUnbranchableParent answers a branch refusal with
// errBranchUnbranchableParent over HTTP — the #2284 run-time refusal and the
// #2301 enqueue gate share it, so status and body cannot drift. 422: the
// request was well-formed and resolvable, but the agent's backend cannot
// branch and the named parent must not be interrupted. No other /branch
// cause uses this code, so a caller can tell this refusal from a bad
// model/body/selector (400), an ambiguous alias (409), no default session
// (412) or a full inbox (503).
func writeUnbranchableParent(w http.ResponseWriter, err error) {
	http.Error(w, err.Error(), http.StatusUnprocessableEntity)
}

// buildVoiceConfig creates the voice.HandlerConfig from handler deps.
func buildVoiceConfig(d httpHandlerDeps) voice.HandlerConfig {
	return voice.HandlerConfig{
		ListAgents: func() []voice.AgentInfo {
			var infos []voice.AgentInfo
			for _, inst := range d.agents.All() {
				infos = append(infos, voice.AgentInfo{
					ID:    inst.id,
					Name:  inst.agentCfg.Name,
					Emoji: inst.agentCfg.Emoji,
				})
			}
			return infos
		},
		HandleMessage: func(msgCtx context.Context, agentID, sessionKey, text string) (string, error) {
			inst, ok := d.agents.Get(agentID)
			if !ok {
				return "", fmt.Errorf("unknown agent: %q", agentID)
			}
			return runAgentBuffered(agent.WithTrigger(msgCtx, "voice"), inst.ag, sessionKey, text)
		},
		SessionExists: func(key string) bool {
			msgs, err := d.sessions.Load(key)
			return err == nil && msgs != nil
		},
		STT: d.stt.Live(nil, d.cfg.Voice.STTReplacements),
		AgentTTS: func(agentID string) voice.TTS {
			inst, ok := d.agents.Get(agentID)
			if !ok {
				return d.tts.Resolve(nil, 0, d.cfg.Voice.TTSReplacements)
			}
			vc := inst.LiveConfig().Voice
			ttsRepls := voice.MergeReplacements(d.cfg.Voice.TTSReplacements, inst.agentCfg.Voice.TTSReplacements)
			return d.tts.Resolve(vc.TTSPreference(), vc.TTSRate, ttsRepls)
		},
		MaxFrameBytes:      int64(intPtrOr(d.cfg.Voice.MaxFrameBytes, config.DefaultVoiceMaxFrameBytes)),
		MaxAudioBytes:      intPtrOr(d.cfg.Voice.MaxAudioBytes, config.DefaultVoiceMaxAudioBytes),
		MaxConcurrentTurns: intPtrOr(d.cfg.Voice.MaxConcurrentTurns, config.DefaultVoiceMaxConcurrentTurns),
	}
}

// intPtrOr dereferences p, falling back to def when p is nil. Used to resolve
// optional pointer config values that ApplyTagDefaults normally fills but a
// directly-constructed config may leave unset.
func intPtrOr(p *int, def int) int {
	if p != nil {
		return *p
	}
	return def
}

// webhookMaxBodyBytes is the maximum request body size for webhook payloads (1 MB).
const webhookMaxBodyBytes = 1 << 20

// jsonMaxBodyBytes caps the request body of the JSON control endpoints
// (/send, /command, /branch). These carry short control messages, so 1 MB is
// generous; the cap stops an unbounded body from being buffered into memory.
const jsonMaxBodyBytes = 1 << 20

// bodyTooLarge reports whether err is the http.MaxBytesReader overflow error,
// so a handler can answer 413 instead of a generic 400.
func bodyTooLarge(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe)
}

// decodeCappedJSON caps r.Body at jsonMaxBodyBytes and decodes one JSON value
// into v, writing the error response itself: 413 "request body too large" for
// an over-cap body, 400 "bad request: <err>" for any other decode failure —
// encoding/json's error names the offending field and type (e.g. `json:
// cannot unmarshal string into Go struct field .human of type bool`), so a
// mistyped body is no longer misreported as a missing field (#2296). An empty
// body is a decode failure like any other (io.EOF → "bad request: EOF").
// Returns false once a response has been written; the caller keeps only the
// required-field check for a body that decodes cleanly. Routes whose bodies
// are legitimately larger (POST /todo/done; see todoDoneMaxBodyBytes) call
// decodeCappedJSONAt with their own cap.
func decodeCappedJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	return decodeCappedJSONAt(w, r, v, jsonMaxBodyBytes)
}

// decodeCappedJSONAt is decodeCappedJSON with the caller's body cap.
func decodeCappedJSONAt(w http.ResponseWriter, r *http.Request, v any, maxBytes int64) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		if bodyTooLarge(err) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return false
		}
		http.Error(w, fmt.Sprintf("bad request: %v", err), http.StatusBadRequest)
		return false
	}
	return true
}

// handleWebhook returns the handler for POST /webhook/{agent}/{hookid}.
// The hookid must be declared in the agent's webhooks config map, which maps
// hook IDs to prompt file paths. The prompt is resolved via ResolvePrompt,
// the request body is read as a webhook payload, and the combined message
// is sent to the agent. Async (202) by default; ?sync=true for synchronous.
func handleWebhook(d httpHandlerDeps, resolveAgent agentResolver, gate gateEvaluator) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		// Parse /webhook/{agent}/{hookid} from the URL path.
		parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/webhook/"), "/", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			http.Error(w, "bad request: path must be /webhook/{agent}/{hookid}", http.StatusBadRequest)
			return
		}
		agentID, hookID := parts[0], parts[1]

		inst, ok := resolveAgent(agentID)
		if !ok {
			httpLog.Warnf("POST /webhook: unknown agent %q", agentID)
			http.Error(w, fmt.Sprintf("unknown agent: %q", agentID), http.StatusBadRequest)
			return
		}

		// Look up hookID in the agent's configured webhooks.
		hook, ok := inst.LiveConfig().Webhooks[hookID]
		if !ok {
			http.Error(w, fmt.Sprintf("unknown webhook: %q", hookID), http.StatusNotFound)
			return
		}
		promptPath := hook.Prompt

		q := r.URL.Query()

		// Resolve session before gating so the activity gate can consult
		// last_activity / IsTurnInFlight for the targeted session.
		webhookRes, webhookRcpt, ok := resolveWebhookSession(d, w, inst.id, hookID, hook, q)
		if !ok {
			return
		}
		webhookSessionKey := webhookRes.SessionKey

		webhookSessionBase := webhookSessionKey
		if !gate(w, activityGateInputs{
			AgentID:        inst.id,
			SessionBase:    webhookSessionBase,
			InFlight:       inst.ag.IsTurnInFlight(webhookSessionBase),
			LastTurnEnd:    inst.ag.LastTurnEnd(webhookSessionBase),
			IfUserActive:   q.Get("if_user_active"),
			IfUserInactive: q.Get("if_user_inactive"),
			IfActive:       q.Get("if_active"),
			IfInactive:     q.Get("if_inactive"),
			LogTag:         "http",
			Endpoint:       "/webhook",
		}) {
			return
		}

		// Resolve the prompt file. Absolute paths read directly; bare filenames
		// search agent workspace/prompts then shared/prompts.
		var resolvedPath, resolvedFilename string
		if filepath.IsAbs(promptPath) {
			resolvedPath = promptPath
			resolvedFilename = filepath.Base(promptPath)
		} else {
			resolvedFilename = promptPath
		}
		promptText := prompts.ResolvePrompt(resolvedPath, resolvedFilename, "", inst.promptSearchDirs...)
		if promptText == "" {
			http.Error(w, fmt.Sprintf("prompt file not found for webhook %q", hookID), http.StatusNotFound)
			return
		}

		// Read webhook payload from request body (capped at 1 MB).
		body, err := io.ReadAll(io.LimitReader(r.Body, webhookMaxBodyBytes))
		if err != nil {
			http.Error(w, "failed to read request body", http.StatusBadRequest)
			return
		}

		// Combine prompt + payload.
		var combined string
		payload := strings.TrimSpace(string(body))
		if payload != "" {
			combined = promptText + "\n\n## Webhook Payload\n\n" + payload
		} else {
			combined = promptText
		}

		// Reuse the session resolved before the gate.
		sessionKey := webhookSessionKey

		httpLog.Infof("webhook (agent=%s, hook=%s, payload=%d bytes)", inst.id, hookID, len(payload))

		sendCtx := agent.WithTrigger(d.ctx, "webhook")
		sync := q.Get("sync") == "true"
		if !sync {
			asyncDispatch(w, inst, d.connMgr, sendCtx, sessionKey, combined, "http", false, route.PolicyFallback, webhookRcpt)
			return
		}

		resp, err := runAgentQueued(sendCtx, inst.ag, sessionKey, combined)
		if err != nil {
			httpLog.Errorf("webhook error: %v", err)
			http.Error(w, "internal error", http.StatusInternalServerError)
			return
		}
		writeJSONReceipt(w, resp, webhookRcpt)
	}
}

// resolveWebhookSession picks the session a webhook call runs in (#1134).
// A webhook is an external event source, not a human conversation, so its
// turns never land in the user's chat by default. Precedence:
//
//  1. A non-empty ?session= value, resolved like /send's session selector. It
//     always means the session it names, even if it reads like a config
//     keyword ("new", "persistent").
//  2. ?new_session=true: a fresh independent session for this call only, on
//     any hook. It is a separate parameter so it can never collide with a
//     session name; combining it with ?session= is a 400.
//  3. The hook's configured session setting: a fixed selector (resolved like
//     ?session=), new-per-call (a fresh independent session each call), or
//     persistent.
//  4. Persistent (the default): the per-hook independent session
//     agent/i<hookID>, created lazily.
func resolveWebhookSession(d httpHandlerDeps, w http.ResponseWriter, agentID, hookID string, hook config.WebhookConfig, q url.Values) (route.Resolution, route.Receipt, bool) {
	sel := q.Get("session")
	newSession := false
	if v := q.Get("new_session"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			http.Error(w, fmt.Sprintf("bad request: new_session must be true or false, got %q", v), http.StatusBadRequest)
			return route.Resolution{}, route.Receipt{}, false
		}
		newSession = b
	}
	if sel != "" && newSession {
		http.Error(w, "bad request: session and new_session=true are mutually exclusive", http.StatusBadRequest)
		return route.Resolution{}, route.Receipt{}, false
	}
	if sel == "" && !newSession {
		fixed, perCall := hook.SessionPolicy()
		switch {
		case perCall:
			newSession = true
		case fixed != "":
			sel = fixed
		default:
			sel = hookID
		}
	}
	if !newSession {
		return resolveTargetSession(d, w, agentID, sel, "", "/webhook")
	}
	key, name, err := freshWebhookSessionKey(d.sessionIndex, agentID, hookID)
	if err != nil {
		httpLog.Errorf("POST /webhook: fresh session for %s/%s: %v", agentID, hookID, err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return route.Resolution{}, route.Receipt{}, false
	}
	// The key is built directly, not resolved through the ladder: a fresh
	// name must never be read as an existing chat alias.
	t := route.Target{Agent: agentID, Rest: name, Create: true, Policy: route.PolicyFallback}
	res := route.Resolution{SessionKey: key, Rung: route.RungCreated, Policy: route.PolicyFallback}
	return res, res.ReceiptFor(t), true
}

// freshWebhookSessionKey mints a new independent session key
// agent/i<hookID>-<unix-nanos>-<random hex> that no existing session uses.
// The nanosecond clock plus 32 random bits keeps two calls in the same second
// (or the same nanosecond) apart; the index check guards the rest.
func freshWebhookSessionKey(idx *session.SessionIndex, agentID, hookID string) (key, name string, err error) {
	for range 8 {
		var rnd [4]byte
		if _, err := rand.Read(rnd[:]); err != nil {
			return "", "", err
		}
		name = fmt.Sprintf("%s-%d-%s", hookID, time.Now().UnixNano(), hex.EncodeToString(rnd[:]))
		key, err = session.NamedIndependentSessionKey(agentID, name)
		if err != nil {
			return "", "", err
		}
		if idx == nil || !idx.SessionExists(key) {
			return key, name, nil
		}
	}
	return "", "", fmt.Errorf("could not mint an unused session name")
}

// applyModelOverride resolves a model value (group name, alias, or developer/model_id)
// and sets it as a per-session override on the agent instance.
func applyModelOverride(inst *agentInstance, sessionKey, value string, models map[string]config.ModelConfig) error {
	set, err := resolveModelOverride(inst, sessionKey, value, models)
	if err != nil {
		return err
	}
	set()
	return nil
}

// checkModelOverride reports whether value resolves exactly as
// applyModelOverride would resolve it, without applying anything — the
// enqueue-time check for a deferred request that carries a model (#2220),
// so a model the immediate path would refuse is refused before the request
// is stored, with the same error.
func checkModelOverride(inst *agentInstance, sessionKey, value string, models map[string]config.ModelConfig) error {
	_, err := resolveModelOverride(inst, sessionKey, value, models)
	return err
}

// resolveModelOverride is the ONE model-override resolution shared by
// applyModelOverride and checkModelOverride: it resolves value and returns
// the side effect that installs it on sessionKey, or the refusal. Resolving
// has no side effect; only calling the returned func does.
func resolveModelOverride(inst *agentInstance, sessionKey, value string, models map[string]config.ModelConfig) (func(), error) {
	// Per-session model override is an API-agent feature: it resolves through the
	// model groups / aliases and swaps the provider client. Delegated
	// (claude-code) agents route all LLM work through the backend, have no
	// GroupResolver, and carry no resolvable models — so the override has no
	// meaning for them. Reject cleanly rather than fall through to a confusing
	// "model not found" resolver error.
	if inst.ag.DelegatedManager != nil {
		httpLog.Infof("model override rejected for delegated agent %q (session=%s, value=%q): not supported for claude-code backends", inst.id, sessionKey, value)
		return nil, fmt.Errorf("per-session model override is not supported for claude-code (delegated) agents")
	}

	// Check if value is a group name (built-in or user-defined).
	if inst.ag.GroupResolver != nil {
		if resolved := inst.ag.GroupResolver.ResolveGroup(value); resolved != nil {
			return func() {
				client := inst.ag.ClientProvider.ResolveEndpointClient(resolved.Endpoint, resolved.Format)
				model := resolved.Developer + "/" + resolved.ModelID
				inst.ag.SetSessionModel(sessionKey, model, resolved.Endpoint, resolved.Format, client)
			}, nil
		}
	}

	// Resolve as alias or developer/model_id
	resolved, err := config.ResolveModel(value, "", models)
	if err != nil {
		return nil, err
	}
	return func() {
		model := resolved.Developer + "/" + resolved.ModelID
		client := inst.ag.ClientProvider.ResolveEndpointClient(resolved.Endpoint, resolved.Format)
		inst.ag.SetSessionModel(sessionKey, model, resolved.Endpoint, resolved.Format, client)
	}, nil
}

// handleReloadCredentials returns the handler for POST /-/reload-credentials.
func handleReloadCredentials(d httpHandlerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := d.reloadCredentials(); err != nil {
			httpLog.Errorf("POST /-/reload-credentials: %v", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"status": "credentials reloaded"})
	}
}

// handlePprofToggle returns the handler for GET/POST /-/pprof.
// GET returns the current state; POST {"enabled": true/false} toggles it.
func handlePprofToggle(gate *atomic.Bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"enabled": gate.Load()})
		case http.MethodPost:
			var body struct {
				Enabled *bool `json:"enabled"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "invalid JSON body", http.StatusBadRequest)
				return
			}
			if body.Enabled != nil {
				gate.Store(*body.Enabled)
				httpLog.Infof("pprof gate toggled: %v", *body.Enabled)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]bool{"enabled": gate.Load()})
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}
