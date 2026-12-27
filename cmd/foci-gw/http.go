package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/pprof"
	"strings"
	"sync/atomic"
	"time"

	"foci/internal/agent"
	"foci/internal/app"
	"foci/internal/config"
	"foci/internal/configapprove"
	"foci/internal/defersend"
	"foci/internal/evals"
	"foci/internal/log"
	"foci/internal/platform"
	"foci/internal/route"
	"foci/internal/session"
	"foci/internal/turnevent"
	"foci/internal/voice"
)

// httpHandlerDeps holds shared state needed by HTTP endpoint handlers.
type httpHandlerDeps struct {
	agents            *agentRegistry // read per request: covers an agent hot-added by /agents new (#963)
	sessionIndex      *session.SessionIndex
	sessions          *session.Store
	cfg               *config.Config
	ctx               context.Context
	tts               *ttsRegistry
	stt               *sttRegistry
	connMgr           platform.ConnectionManager
	reloadCredentials func() error
	pprofGate         *atomic.Bool // live-toggle gate for /debug/pprof/*
	deferStore        *defersend.Store
	// createDefault is the route.Resolver's CreateDefault hook: mint (or reuse)
	// one visible conversation for an agent whose default rung finds nothing
	// non-archived. Production wires app.CreateDefaultConversation. It is
	// injected only into the delivery resolver (resolveTargetSession — /send,
	// /branch, /webhook, and /command's optional session selector, #2296);
	// resolveDefaultSession (/status and a selector-less /command) leaves it
	// nil so those never mint a conversation (#1859).
	createDefault func(agentID string) (string, error)
	// openSessionChat gives a session a conversation in the app (or keeps the
	// one it has), as if the user had opened a chat on it. /send calls it for
	// a NEW named session unless the request asks for background-only (#3097).
	// Production wires app.OpenSessionConversation; nil = never open one.
	openSessionChat func(agentID, sessionKey string) (created bool, err error)
	// rubrics is the evals registry (nil when it failed to load): /score
	// validates against it, /evals/rubrics lists it.
	rubrics *evals.Registry
}

// checkActivityGate evaluates the four activity gate conditions and returns
// false if the request should be skipped (response already written).
//
// Two domains of activity are tracked separately:
//
//   - **User attention** — `last_user_activity` written by primary
//     Telegram/Discord inbound paths. Reflects a real user reaching out to
//     the agent. Read via isUserActive(agentID, within). Used by
//     --if-user-active / --if-user-inactive.
//   - **Session activity** — `last_activity` written by OrchestrateFullTurn
//     for every turn-init path (user, cron, CLI, webhook, agent-to-agent,
//     system-injected). Read via isSessionActive(sessionBase, within). Used
//     by --if-active / --if-inactive together with the in-flight
//     short-circuit.
//
// **In-flight short-circuit applies to both gates.** A turn currently
// executing on the target session counts as "active" for both --if-active
// and --if-user-active evaluations. The principle is "never queue a
// duplicate when something is already running" — keepalive crons piling up
// behind a long-running turn are exactly the bug this fixes (TODO #753).
//
// Returns true if the request should proceed, false if it has been
// short-circuited (response already written).
func checkActivityGate(w http.ResponseWriter, in activityGateInputs,
	isUserActive userActivityChecker, isSessionActive sessionActivityChecker) bool {

	// The in-flight short-circuit (a running turn counts as active) is applied
	// inside activityProbes, shared with the wait evaluator.
	userActiveWithin, sessionActiveWithin := activityProbes(in, isUserActive, isSessionActive)

	// The four if_(user_)?(in)?active gates share one shape: parse the duration,
	// 400 on a bad value, else skip (with a canned JSON reply) when the activity
	// state matches. They differ only in which activity check applies, whether
	// "active" or "inactive" triggers the skip, and the skip message. Evaluated
	// in declaration order; the first gate that says skip wins.
	gates := []struct {
		value          string
		label          string
		subject        string
		skipResp       string
		active         func(time.Duration) bool
		skipWhenActive bool
	}{
		{in.IfUserActive, "if_user_active", in.SessionBase, "skipped: no recent user activity", userActiveWithin, false},
		{in.IfUserInactive, "if_user_inactive", in.SessionBase, "skipped: user recently active", userActiveWithin, true},
		{in.IfActive, "if_active", in.SessionBase, "skipped: no recent activity", sessionActiveWithin, false},
		{in.IfInactive, "if_inactive", in.SessionBase, "skipped: session recently active", sessionActiveWithin, true},
	}
	for _, g := range gates {
		if g.value == "" {
			continue
		}
		dur, err := time.ParseDuration(g.value)
		if err != nil {
			http.Error(w, fmt.Sprintf("bad %s duration: %v", g.label, err), http.StatusBadRequest)
			return false
		}
		if g.active(dur) == g.skipWhenActive {
			log.NewComponentLogger(in.LogTag).Debugf("POST %s: skipping %s=%s (subject %s)", in.Endpoint, g.label, g.value, g.subject)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"response": g.skipResp})
			return false
		}
	}
	return true
}

// authMiddleware returns an HTTP middleware that requires a valid API key on
// all endpoints including /voice.
// Checks Authorization: Bearer header first, then falls back to an api_key query
// param — but ONLY on /voice, where the browser WebSocket API can't set request
// headers. A credential in the URL leaks via proxy logs, browser history, and
// access logs, so it is not accepted on the JSON endpoints. Uses constant-time
// comparison.
func authMiddleware(apiKey string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// /app/* endpoints self-authenticate against per-device tokens (the app hub's
		// for the JSON handlers, ServeWS for the socket), each with its own
		// per-IP rate limiting. The outer http.api_key gate would shadow them:
		// app device tokens != http.api_key, so every app bearer would 403 here before
		// reaching the handler (and never log). Skip the outer gate for /app/.
		if strings.HasPrefix(r.URL.Path, "/app/") {
			httpLog.Debugf("auth: %s %s from %s — /app/ self-authenticates downstream, skipping outer gate", r.Method, r.URL.Path, r.RemoteAddr)
			next.ServeHTTP(w, r)
			return
		}

		// Check Authorization: Bearer header
		token := ""
		if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
			token = auth[len("Bearer "):]
		}

		// Fallback: api_key query param — WebSocket compat only (/voice).
		if token == "" && r.URL.Path == "/voice" {
			token = r.URL.Query().Get("api_key")
		}

		// Per-request trace at DEBUG. NEVER log the token value — only its
		// presence and length, enough to tell "no credential" from "wrong
		// credential" (the distinction that made the /app/ 403 hard to diagnose).
		if token == "" {
			httpLog.Debugf("auth: %s %s from %s — no credential, 401", r.Method, r.URL.Path, r.RemoteAddr)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}

		if subtle.ConstantTimeCompare([]byte(token), []byte(apiKey)) != 1 {
			httpLog.Debugf("auth: %s %s from %s — bearer (len %d) does not match http.api_key, 403", r.Method, r.URL.Path, r.RemoteAddr, len(token))
			http.Error(w, "invalid credentials", http.StatusForbidden)
			return
		}

		httpLog.Debugf("auth: %s %s from %s — http.api_key OK", r.Method, r.URL.Path, r.RemoteAddr)
		next.ServeHTTP(w, r)
	})
}

// newTCPGatewayHandler returns the handler the gateway serves on its TCP
// listener: the route mux behind authMiddleware. One constructor shared
// by main and the tests, so a test asserts the wrap the served handler
// actually carries (the unix socket serves the mux raw — same-user peer
// credentials — and never goes through here).
func newTCPGatewayHandler(apiKey string, mux *http.ServeMux) http.Handler {
	return authMiddleware(apiKey, mux)
}

// registerHTTPHandlers registers all HTTP endpoints (/send, /status, /in-flight, /command, /todo/done, /run, /branch, /webhook, /lockscreen, /voice).
func registerHTTPHandlers(mux *http.ServeMux, d httpHandlerDeps) {
	resolveAgent, gate := buildResolvers(d)

	mux.HandleFunc("/send", handleSend(d, resolveAgent, gate))
	mux.HandleFunc("/status", handleStatus(d, resolveAgent))
	mux.HandleFunc("/in-flight", handleInFlight(d)) // #3331: what a restart would kill
	mux.HandleFunc("/score", handleScore(d, resolveAgent))
	mux.HandleFunc("/evals/rubrics", handleEvalsRubrics(d))
	mux.HandleFunc("/command", handleCommand(d, resolveAgent, gate))
	mux.HandleFunc("/todo/done", handleTodoDone(resolveAgent))
	mux.HandleFunc("/run", handleRun(resolveAgent)) // #3558: a script's foci_* functions
	mux.HandleFunc("/branch", handleBranch(d, resolveAgent, gate))
	mux.HandleFunc("/webhook/", handleWebhook(d, resolveAgent, gate))
	mux.HandleFunc("/lockscreen", handleLockScreen(defaultLockScreenAPI))              // #3365: start (POST) / status (GET)
	mux.HandleFunc("/lockscreen/cancel", handleLockScreenCancel(defaultLockScreenAPI)) // #3365
	mux.HandleFunc("/config/request", handleConfigRequest(
		func() *configapprove.Service { return gwConfigApprove },
		func(id string) bool { _, ok := d.agents.Get(id); return ok },
	))

	endpointList := "/send, /status, /in-flight, /command, /todo/done, /run, /branch, /webhook/{agent}/{hookid}, /config/request, /lockscreen, /lockscreen/cancel"
	if d.cfg.HTTP.WSEnabled && d.stt != nil {
		// Registered whenever the WebSocket is on: [[stt]] is live (#3042),
		// so an STT provider can appear or go after startup. Each connection
		// is refused while none is configured.
		voiceCfg := buildVoiceConfig(d)
		voiceWS := voice.Handler(voiceCfg)
		mux.HandleFunc("/voice", func(w http.ResponseWriter, r *http.Request) {
			if !voice.STTConfigured(voiceCfg.STT) {
				http.Error(w, "no speech-to-text configured", http.StatusServiceUnavailable)
				return
			}
			voiceWS(w, r)
		})
		endpointList += ", /voice (ws)"
		httpLog.Infof("/voice WebSocket endpoint enabled")
	}

	// App provider WebSocket (FAP v1). Self-authenticating (Bearer device token);
	// registered whenever the app provider is configured with a key.
	if app.Enabled() {
		mux.HandleFunc("/app/ws", app.WSHandler())
		mux.HandleFunc("/app/blob", app.BlobUploadHandler())              // POST: upload
		mux.HandleFunc("/app/blob/", app.BlobDownloadHandler())           // GET /app/blob/<id>
		mux.HandleFunc("/app/pair", app.PairHandler())                    // POST: mint device token (single-use pairing key)
		mux.HandleFunc("/app/pair/revoke", app.RevokeHandler())           // POST: revoke a device (device token)
		mux.HandleFunc("/app/devices", app.DevicesHandler())              // GET: list devices (device token)
		mux.HandleFunc("/app/push/register", app.PushRegisterHandler())   // POST: refresh FCM token
		mux.HandleFunc("/app/history", app.HistoryHandler())              // GET: restart reconciliation
		mux.HandleFunc("/app/replay", app.ReplayHandler())                // GET: durable content backfill
		mux.HandleFunc("/app/stt", app.STTHandler())                      // GET: direct-call STT credential (#2315)
		mux.HandleFunc("/app/stt/stream", app.STTStreamHandler())         // GET (ws): hands-free voice relay to streaming STT (#3018)
		mux.HandleFunc("/app/call", app.LiveCallHandler())                // GET (ws): live voice call (#3465)
		mux.HandleFunc("/app/speech", app.SpeechHandler())                // POST: text -> audio, read a message aloud (#2858)
		mux.HandleFunc("/app/avatar/", app.AvatarHandler())               // GET /app/avatar/<agentId>: agent avatar image
		mux.HandleFunc("/app/skill/", app.SkillFileHandler())             // GET /app/skill/<agentId>?path=: current skill file text (#2392)
		mux.HandleFunc("/app/render/mermaid", app.MermaidHandler())       // POST: mermaid source -> PNG
		mux.HandleFunc("/app/shell/runnable", app.ShellRunnableHandler()) // POST: is this word an executable for the conversation's agent? (#2878)
		endpointList += ", /app/ws (ws), /app/blob, /app/pair, /app/devices, /app/push/register, /app/history, /app/replay, /app/stt, /app/stt/stream (ws), /app/speech, /app/avatar, /app/skill, /app/render/mermaid, /app/shell/runnable"
		httpLog.Infof("/app/ws + /app/blob + /app/pair + /app/devices + /app/push/register + /app/history + /app/replay + /app/stt + /app/stt/stream + /app/speech + /app/avatar + /app/skill + /app/render/mermaid + /app/shell/runnable endpoints enabled")
	}

	if d.reloadCredentials != nil {
		mux.HandleFunc("/-/reload-credentials", handleReloadCredentials(d))
		endpointList += ", /-/reload-credentials"
	}

	// pprof endpoints are always registered but gated by a live-toggleable
	// atomic bool (seeded from [debug] enable_pprof at startup). This avoids
	// the ServeMux limitation that handlers can't be unregistered — the gate
	// is checked per-request, so toggling is instant without a mux rebuild.
	ppGate := d.pprofGate
	if ppGate == nil {
		ppGate = &atomic.Bool{}
	}
	gated := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if !ppGate.Load() {
				http.NotFound(w, r)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/debug/pprof/", gated(pprof.Index))
	mux.HandleFunc("/debug/pprof/cmdline", gated(pprof.Cmdline))
	mux.HandleFunc("/debug/pprof/profile", gated(pprof.Profile))
	mux.HandleFunc("/debug/pprof/symbol", gated(pprof.Symbol))
	mux.HandleFunc("/debug/pprof/trace", gated(pprof.Trace))
	mux.HandleFunc("/-/pprof", handlePprofToggle(ppGate))
	endpointList += ", /debug/pprof/* (gated), /-/pprof"

	httpLog.Infof("registered endpoints: %s", endpointList)
}

// runAgentBuffered attaches a BufferSink to ctx, calls HandleMessage, and
// returns the captured FinalText. Used by sync HTTP callers (runAgentQueued),
// voice, and the silent/PolicyBroadcast carve-outs of deliverBufferedQueued
// (http.go) — callers that need the final response text back rather than a
// streamed chat delivery. The alternative is repeating the
// buf-sink-handle-finaltext four-line dance at every site, which makes
// adding a new caller error-prone.
func runAgentBuffered(ctx context.Context, ag *agent.Agent, sessionKey, text string) (string, error) {
	buf := turnevent.NewBufferSink()
	ctx = turnevent.WithSink(ctx, buf)
	if err := ag.HandleMessage(ctx, sessionKey, []string{text}, nil); err != nil {
		return "", err
	}
	return buf.FinalText(), nil
}

// runAgentQueued routes a system-initiated turn through the session's inbox
// worker (Envelope.Inject) and blocks for the buffered response. Unlike
// runAgentBuffered — which drives the turn on the calling goroutine and can
// therefore race an in-flight turn — the queued turn serialises with the
// session's platform turns and defers behind a pending foci_ask: system
// input (HTTP /send without a per-message steer choice, branch fall-through,
// webhook) never steers running work, it waits gracefully for turn
// completion. A choice-carrying /send never comes through here — it
// dispatches as a user envelope (http_steer.go, #1318). The InjectMeta
// trigger is taken from the ctx trigger label.
//
// Callers already running on the session's inbox worker (Inject.Run
// closures) must keep using runAgentBuffered — see Agent.EnqueueInjectWait.
func runAgentQueued(ctx context.Context, ag *agent.Agent, sessionKey, text string) (string, error) {
	var resp string
	var runErr error
	if err := ag.EnqueueInjectWait(ctx, sessionKey, agent.TriggerFromContext(ctx), func() {
		resp, runErr = runAgentBuffered(ctx, ag, sessionKey, text)
	}); err != nil {
		return "", err
	}
	return resp, runErr
}

// writeJSONResponse writes a {"response": text} JSON envelope to w. Encoding
// errors are logged but not returned because by this point the status line
// has already been committed and there is nothing the caller can do.
func writeJSONResponse(w http.ResponseWriter, text string) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]string{"response": text}); err != nil {
		httpLog.Errorf("encode response: %v", err)
	}
}

// writeJSONReceipt writes a {"response", "session", "resolved_via"} envelope:
// the response text plus the routing receipt, so external senders (cron,
// scripts) can verify WHERE their message actually landed instead of trusting
// silent fallbacks.
func writeJSONReceipt(w http.ResponseWriter, text string, rcpt route.Receipt) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]string{
		"response":     text,
		"target":       rcpt.Target,
		"session":      rcpt.SessionKey,
		"resolved_via": string(rcpt.Via),
	}); err != nil {
		httpLog.Errorf("encode response: %v", err)
	}
}

// policyOrFallback normalises an unset policy to the default.
func policyOrFallback(p route.Policy) route.Policy {
	if p == "" {
		return route.PolicyFallback
	}
	return p
}

// broadcastResponse delivers a turn's response text for PolicyBroadcast. Two
// shapes, decided by the session's confinement (platform.SessionConfinesReplies:
// its live connection, or — decisive when none is live — its owning platform):
//
//   - A confining session (Slack, #2459 req 5) keeps the text in the
//     session's own conversation ONLY: its conversations are private
//     per-user, so fanning the reply out to other platforms would hand one
//     user's traffic to a different audience. Nothing else is addressed —
//     with no live connection for the session the reply is dropped and
//     logged, never fanned out.
//   - Every other session is served by the agent-wide fan-out alone
//     (route.Broadcast): the session's own stored connection — identity-equal
//     to a fan-out member for Telegram/Discord — is addressed via
//     SendToSession, every other carrying connection (the app's unbound conn,
//     routing to its default conversation) via SendText. Droppers are not in
//     the set at all.
func broadcastResponse(connMgr platform.ConnectionManager, agentID, sessionKey, text, logTag string) {
	// The broadcast fan-out runs its turn behind a BufferSink, which emits no
	// TextBlock, so the sink wrapper used everywhere else has nothing to
	// intercept — record here instead, once, before delivery (#1784). This is
	// the choke point for both broadcast callers: async /send
	// (deliverBufferedQueued) and sync /send (handleSend).
	agent.RecordConversationSent(sessionKey, text)
	logger := log.NewComponentLogger(logTag)

	sessionConn := connMgr.ForSession(sessionKey)
	if platform.SessionConfinesReplies(connMgr, sessionKey) {
		if sessionConn == nil {
			// Confinement holds without a live connection (the session's
			// owning platform declares it): falling back to the fan-out
			// would hand one user's reply to other platforms' chats.
			logger.Errorf("broadcast response for session %s dropped: replies are confined to its own conversation and no live connection serves it", sessionKey)
			return
		}
		if err := sessionConn.SendToSession(sessionKey, text); err != nil {
			logger.Errorf("broadcast delivery to session %s via %s: %v", sessionKey, sessionConn.PlatformName(), err)
			return
		}
		logger.Infof("broadcast response for session %s delivered to its own conversation on %s (replies confined; no fan-out)", sessionKey, sessionConn.PlatformName())
		return
	}
	delivered := 0
	for _, conn := range route.Broadcast(connMgr, agentID) {
		var err error
		if conn == sessionConn {
			err = conn.SendToSession(sessionKey, text)
		} else {
			err = conn.SendText(text)
		}
		if err != nil {
			logger.Errorf("broadcast delivery via %s: %v", conn.PlatformName(), err)
			continue
		}
		delivered++
	}
	logger.Infof("broadcast response for session %s delivered to %d connection(s)", sessionKey, delivered)
}

// resolveDefaultSession resolves an agent's default session through the same
// resolver ladder resolveTargetSession runs for an empty selector, minus the
// CreateDefault hook — control paths (/status, a selector-less /command)
// never mint a conversation (#1859). The receipt is the resolver's own result
// (Resolution.ReceiptFor), so its rung and canonical target are exactly what
// /send answers for the same empty selector, never re-derived by the caller.
// An agent with no default session yet resolves to the zero values — callers
// that dispatch commands tolerate that as an empty key.
func resolveDefaultSession(d httpHandlerDeps, agentID string) (route.Resolution, route.Receipt) {
	r := &route.Resolver{Index: d.sessionIndex, PreferredPlatform: d.cfg.DefaultPlatformFor}
	// The same target resolveTargetSession builds for an empty selector
	// (Create included: it is the canonical form ReceiptFor renders, and the
	// default rung never consults it — minting is the Resolver's absent
	// CreateDefault hook, not this flag).
	t := route.Target{Agent: agentID, Create: true, Policy: route.PolicyFallback}
	res, err := r.Resolve(t)
	if err != nil {
		return route.Resolution{}, route.Receipt{}
	}
	return res, res.ReceiptFor(t)
}

// defaultSessionKey resolves an agent's default session, tolerating "no
// session yet" as an empty key (handlers that dispatch commands accept that).
func defaultSessionKey(d httpHandlerDeps, agentID string) string {
	res, _ := resolveDefaultSession(d, agentID)
	return res.SessionKey
}

// deliverBufferedQueued queues a turn on the session's inbox and streams its
// output to the resolved connection AS THE TURN RUNS — the same
// turnSinkForConn selection deliverToSessionChat (agents_notify.go) uses for
// every other injected delivery (wakes, restart changelogs, send_to_session):
// a StreamingSink-equivalent for connections whose Driver can build one (the
// app), or a SessionSink (typing indicator + per-block delivery) otherwise.
//
// Telegram/Discord land on SessionSink, not true per-token StreamingSink,
// because neither platform's Bot.NewTurnSink can build one for an injected
// turn: both require a live env.Original platform message (*gotgbot.Message /
// *discordgo.Message) to seed the renderer — used only to read its chat/
// channel ID — and an HTTP-injected /send, /branch, /webhook, or
// deferred-send has no such originating message to attach. Closing that gap
// (letting NewTurnSink build a renderer from a bare chat/channel ID) is
// platform-driver surgery, flagged here rather than done speculatively as
// part of this fix (#1385).
//
// #1385: before this, the async path ran the turn behind a bare
// turnevent.BufferSink (internal/turnevent/sinks.go — discards every
// event but TurnComplete) and did exactly one flat SendToSession call at the
// end: no typing indicator ever fired and nothing was visible until the
// whole turn finished — the "basic sink / fallback" the bug report described.
//
// Two cases deliberately keep the old buffer-then-forward-once shape:
//   - silent (branch --silent): no chat delivery happens at all, so there is
//     nothing to stream into.
//   - PolicyBroadcast: the same final text fans out to every live connection
//     for the agent — there's no single chat to stream into, and teeing a
//     capture sink alongside a delivery sink was explicitly ruled out (Dick,
//     #1385) rather than built for this one case.
//
// Both still use runAgentBuffered/BufferSink, whose FinalText() is the only
// thing they need — Usage/Cost/Model were never captured or used by any
// caller of this function (async /send and async /branch return their HTTP
// response before the turn runs; the deferred-send sweep discards the return
// value outright — verified at every call site), so dropping the capture
// costs nothing for the streamed case either.
//
// Returns false if the inbox is full. Shared by the async /send path,
// /branch (both the backend-fork success and send-fallback branches),
// /webhook, and the deferred-send sweep (wait_defer.go); the caller owns any
// HTTP reply.
func deliverBufferedQueued(inst *agentInstance, connMgr platform.ConnectionManager,
	ctx context.Context, sessionKey, text, logTag string, silent bool, policy route.Policy) bool {
	track := deferDeliveryFromContext(ctx)
	if track != nil {
		// The hooks belong to THIS delivery only: nothing the turn starts
		// under ctx may inherit them.
		ctx = withDeferDelivery(ctx, nil)
	}
	run := func() {
		var err error
		if track != nil {
			track.started()
			defer func() { track.done(err) }()
		}
		if silent || policy == route.PolicyBroadcast {
			var resp string
			resp, err = runAgentBuffered(ctx, inst.ag, sessionKey, text)
			if err != nil {
				log.NewComponentLogger(logTag).Errorf("async error: %v", err)
				return
			}
			if silent || connMgr == nil {
				return
			}
			cleaned := platform.StripSilencingSuffix(platform.StripSpuriousPrefix(resp))
			if cleaned == "" {
				return
			}
			broadcastResponse(connMgr, inst.id, sessionKey, cleaned, logTag)
			return
		}

		turnCtx := ctx
		var cleanup func()
		if connMgr != nil {
			if conn, outcome := route.ConnFor(connMgr, inst.id, sessionKey, policyOrFallback(policy)); conn != nil {
				if outcome == route.DeliveredViaPrimary {
					log.NewComponentLogger(logTag).Infof("session %s has no live connection — delivering via agent %s primary", sessionKey, inst.id)
				}
				var sink turnevent.Sink
				sink, cleanup = turnSinkForConn(inst.ag, conn, sessionKey, logTag)
				turnCtx = turnevent.WithSink(ctx, sink)
			} else {
				log.NewComponentLogger(logTag).Warnf("no connection for session %s (policy=%s), async response not delivered", sessionKey, policyOrFallback(policy))
			}
		}
		if cleanup != nil {
			defer cleanup()
		}
		if err = inst.ag.HandleMessage(turnCtx, sessionKey, []string{text}, nil); err != nil {
			log.NewComponentLogger(logTag).Errorf("async error: %v", err)
		}
	}
	env := agent.Envelope{
		SessionKey: sessionKey,
		Inject:     &agent.InjectMeta{Trigger: agent.TriggerFromContext(ctx), Run: run, Durable: httpAsyncDurable(ctx, text, logTag, silent, policy)},
	}
	// The caller is told "queued" (writeAccepted) and keeps no record of its
	// own, so the stored form is kept until the turn runs: a send the shutdown
	// drain declines runs in the next process (#3343).
	env.Inject.KeepUntilRun = env.Inject.Durable != nil
	if track != nil {
		env.Inject.Refused = track.refused
	}
	if id := usageHeldIDFromContext(ctx); id != "" {
		env.SetUsageHeldID(id)
	}
	return inst.ag.Enqueue(env)
}

// durableHTTPAsync is the DurableInject kind of an async HTTP send or webhook
// (deliverBufferedQueued); Args carry its log tag, silence and route policy.
const durableHTTPAsync = "http_async"

// httpAsyncDurable is the serialisable form of an async /send or /webhook
// turn, so a usage hold that parks it keeps it across a restart (#2491). A
// branch turn runs on a fork that does not outlive the process, and a
// deferred send keeps its own sweep row until its turn has run (#3063):
// neither gets one.
func httpAsyncDurable(ctx context.Context, text, logTag string, silent bool, policy route.Policy) *agent.DurableInject {
	if logTag != "http" {
		return nil
	}
	args := map[string]string{"log_tag": logTag, "policy": string(policy)}
	if silent {
		args["silent"] = "true"
	}
	return &agent.DurableInject{Kind: durableHTTPAsync, Trigger: agent.TriggerFromContext(ctx), Text: text, Args: args}
}

// deferDelivery follows a deferred record's turn through the session inbox
// (#3063): deliverBufferedQueued calls started as the turn begins, done with
// the turn's error when it ends, and refused (as InjectMeta.Refused) when the
// inbox declines to run it. Built by deferSweeper.trackDelivery.
type deferDelivery struct {
	started func()
	done    func(err error)
	refused func()
}

// deferDeliveryKey carries a *deferDelivery into deliverBufferedQueued.
type deferDeliveryKey struct{}

func withDeferDelivery(ctx context.Context, d *deferDelivery) context.Context {
	return context.WithValue(ctx, deferDeliveryKey{}, d)
}

func deferDeliveryFromContext(ctx context.Context) *deferDelivery {
	d, _ := ctx.Value(deferDeliveryKey{}).(*deferDelivery)
	return d
}

// usageHeldIDKey carries the id of restored held input into
// deliverBufferedQueued (#2491).
type usageHeldIDKey struct{}

func withUsageHeldIDContext(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, usageHeldIDKey{}, id)
}

func usageHeldIDFromContext(ctx context.Context) string {
	id, _ := ctx.Value(usageHeldIDKey{}).(string)
	return id
}

// heldReasonBackgroundWork is the async 202 receipt's "held" value: the target
// session is held behind background work, so the queued message waits for that
// work to finish before its turn runs (#2233).
const heldReasonBackgroundWork = "background_work"

// writeAccepted writes the async 202 receipt: status "queued" plus the
// routing receipt, so a fire-and-forget caller can still verify where its
// request landed. held, when non-empty, adds a "held" field naming why the
// message will wait before its turn runs (currently only background work);
// empty omits the field, so an unheld receipt is byte-identical to the old
// form. Shared by asyncDispatch, handleBranch's async path and the
// choice-carrying user-envelope receipt (the latter two pass "" — a user
// envelope and a branch turn are never held behind background work).
func writeAccepted(w http.ResponseWriter, rcpt route.Receipt, held string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	resp := map[string]string{
		"status":       "queued",
		"target":       rcpt.Target,
		"session":      rcpt.SessionKey,
		"resolved_via": string(rcpt.Via),
	}
	if held != "" {
		resp["held"] = held
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// asyncDispatch handles async fire-and-forget requests: queues the agent
// message on the session's inbox worker, writes a 202 response, and
// delivers the result via platform. Queueing (rather than a detached
// goroutine) means the turn serialises with the session's platform turns and
// waits behind any in-flight turn — system input never steers running work.
// Returns whether the request was queued —
// false means the session inbox was full, a 503 has been written, and the
// caller must not treat the request as dispatched (the #1130 human receipt
// stamps only on true).
//
// The receipt reports held=background_work when the target session is held
// behind background work at the moment of acceptance (#2233): the message is
// queued all the same, it just waits for that work to clear first.
func asyncDispatch(w http.ResponseWriter, inst *agentInstance, connMgr platform.ConnectionManager,
	ctx context.Context, sessionKey, text, logTag string, silent bool, policy route.Policy, rcpt route.Receipt) bool {
	if !deliverBufferedQueued(inst, connMgr, ctx, sessionKey, text, logTag, silent, policy) {
		http.Error(w, "session inbox full", http.StatusServiceUnavailable)
		return false
	}
	held := ""
	if inst.ag.SystemInputHeld(sessionKey) {
		held = heldReasonBackgroundWork
	}
	writeAccepted(w, rcpt, held)
	return true
}
