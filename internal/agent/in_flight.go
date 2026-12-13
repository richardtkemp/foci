package agent

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"

	"foci/internal/delegator"
	"foci/internal/platform"
	"foci/internal/session"
	"foci/internal/telemetry"
	"foci/internal/turn"
	"foci/internal/turnevent"
)

// IsTurnInFlight returns true if any turn is currently executing under
// OrchestrateFullTurn for the in-flight identity of the given session key —
// covers both API and delegated transports. Distinct from IsProcessing, which
// only reflects the API path's internal counter and is per-agent rather than
// per-session.
//
// Session keys are stable identities: a root session and its post-compaction
// content share one key, while a facet/branch (a 'b' child on its own backend)
// has its own key and tracks separately — coupling a facet to the parent would
// wrongly couple two independent conversations (TODO #719). Root-injected
// periodic turns (reflection/keepalive/memory) run under the parent key, so
// they register under the root identity as the #760/#767 gates expect.
//
// This is the runtime signal used by the activity gate to short-circuit
// keepalive sends while a turn is mid-flight (e.g. blocked waiting for a
// permission decision in the delegated path).
func (a *Agent) IsTurnInFlight(key string) bool {
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	return a.inFlight[key] > 0
}

// LastTurnEnd returns the wall-clock moment the most recent turn under key
// finished (the last time inFlight dropped to 0), or the zero time if none is
// recorded (e.g. since process start — no turn has completed under this key
// yet). It is the in-memory turn-END counterpart to last_cache_touch, which is
// stamped at turn ENTRY: measuring "dead time" from the entry stamp makes a
// turn older than the window read cold the instant it ends, so the activity
// gate consults this to require CONTINUOUS silence instead. Zero on restart,
// where last_cache_touch is the durable fallback signal.
func (a *Agent) LastTurnEnd(key string) time.Time {
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	return a.lastTurnEndAt[key] // zero value if absent — callers treat zero as "unknown"
}

// IsAnyTurnInFlight reports whether any session under this agent currently has
// a turn executing. This is the one place that genuinely needs an agent-wide
// aggregate rather than a per-session check: graceful shutdown drains all
// in-flight work before exit. Everything else should ask IsTurnInFlight(base).
func (a *Agent) IsAnyTurnInFlight() bool {
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	for _, n := range a.inFlight {
		if n > 0 {
			return true
		}
	}
	return false
}

// SetTurnInFlightForTest marks a session's base as in-flight (inFlight=true) or
// clears it, so tests can exercise the in-flight guards without driving a real
// turn. Test-only.
func (a *Agent) SetTurnInFlightForTest(sessionKey string, inFlight bool) {
	base := sessionKey
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	if a.inFlight == nil {
		a.inFlight = make(map[string]int32)
	}
	if inFlight {
		a.inFlight[base] = 1
	} else {
		delete(a.inFlight, base)
	}
	a.notifyInFlightChangedLocked(base)
}

// SetInFlightDeliveringForTest marks a session's base as having an in-flight
// DELIVERING turn (an adopted autonomous run's half of the pending-work
// predicate, #2233) or clears it — so tests outside this package (the async
// /send receipt's held field) can exercise held reporting without driving a
// real delivering turn. Test-only.
func (a *Agent) SetInFlightDeliveringForTest(sessionKey string, delivering bool) {
	base := sessionKey
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	if a.inFlightDelivering == nil {
		a.inFlightDelivering = make(map[string]int32)
	}
	if delivering {
		a.inFlightDelivering[base] = 1
	} else {
		delete(a.inFlightDelivering, base)
	}
	a.notifyInFlightChangedLocked(base)
}

// IsInFlightDelivering returns true if at least one in-flight turn under base
// has a sink that reports DeliversToPlatform=true (i.e. routes output to a
// user-facing platform). Kept distinct from IsTurnInFlight so that combining
// logic — "in flight AND NOT delivering = block before dispatch" — is visible
// at the call site rather than hidden in a single overloaded predicate.
//
// Counts mirror inFlight: a turn is delivering iff its sink reports true at
// markInFlight time; the bookkeeping is exact across nested/concurrent turns
// on the same base.
func (a *Agent) IsInFlightDelivering(key string) bool {
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	return a.inFlightDelivering[key] > 0
}

// InFlightWaitCh returns a channel that closes the next time the in-flight
// state for base changes (any markInFlight increment or decrement closure
// for that base). Callers re-check state after the channel closes — the
// channel signals "something changed," not "your wait condition is now met."
//
// The channel is created lazily on first call per base and replaced with a
// fresh open channel after each close, so a single waiter can loop:
//
//	for a.IsTurnInFlight(base) && !a.IsInFlightDelivering(base) {
//	    wait := a.InFlightWaitCh(base)
//	    select {
//	    case <-ctx.Done(): return
//	    case <-wait:       // state changed, re-check
//	    }
//	}
//
// Safe under concurrent waiters and concurrent state changes: close-and-replace
// happens under inFlightMu, so every waiter that fetched the channel before
// the change observes the close. When an idle session is evicted (#2283) its
// channel is closed and removed (dropInFlightChanged, only with nothing in
// flight): a waiter wakes, re-checks and gets a fresh channel from here.
func (a *Agent) InFlightWaitCh(key string) <-chan struct{} {
	base := key
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	if a.inFlightChanged == nil {
		a.inFlightChanged = make(map[string]chan struct{})
	}
	ch, ok := a.inFlightChanged[base]
	if !ok {
		ch = make(chan struct{})
		a.inFlightChanged[base] = ch
	}
	return ch
}

// notifyInFlightChangedLocked closes base's change-channel and installs a
// fresh open channel for future waiters. Must be called with inFlightMu held.
// Safe to call when no channel has been created yet (no-op).
func (a *Agent) notifyInFlightChangedLocked(base string) {
	if a.inFlightChanged == nil {
		return
	}
	ch, ok := a.inFlightChanged[base]
	if !ok {
		return
	}
	close(ch)
	a.inFlightChanged[base] = make(chan struct{})
}

// markInFlight increments the in-flight counter for the given session base
// and returns a one-shot decrement closure. The closure is safe to call
// exactly once; subsequent calls are no-ops via the local guard.
//
// delivering reports whether the turn's sink ultimately routes to a
// user-facing platform (see turnevent.Sink.DeliversToPlatform). A separate
// counter tracks delivering turns so callers can distinguish "any turn in
// flight" from "an in-flight turn whose output reaches the user."
//
// Usage at call sites:
//
//	delivering := turnevent.SinkFromContext(ctx).DeliversToPlatform()
//	done := a.markInFlight(ts.SessionKey, delivering)
//	defer done()
//
// The orchestrator pairs this with touchCacheFreshness at turn entry so that
// both signals — runtime "doing something now" and persistent "cache warmed
// at time T" — track every turn-init path through the single chokepoint.
//
// Both increment and decrement notify InFlightWaitCh listeners by
// close-and-replace, so the inbox's wait loop wakes on any state change and
// re-evaluates its predicate.
func (a *Agent) markInFlight(key string, delivering bool) func() {
	base := key
	a.inFlightMu.Lock()
	if a.inFlight == nil {
		a.inFlight = make(map[string]int32)
	}
	if a.inFlightDelivering == nil {
		a.inFlightDelivering = make(map[string]int32)
	}
	a.inFlight[base]++
	if delivering {
		a.inFlightDelivering[base]++
	}
	a.notifyInFlightChangedLocked(base)
	a.inFlightMu.Unlock()

	var done bool
	return func() {
		if done {
			return
		}
		done = true
		a.inFlightMu.Lock()
		defer a.inFlightMu.Unlock()
		if a.inFlight == nil {
			return
		}
		a.inFlight[base]--
		if a.inFlight[base] <= 0 {
			delete(a.inFlight, base)
			delete(a.rateLimitRetry, base) // a retry sleep ends with its turn (#3044)
			// Record the turn-END moment (the counterpart to recordTurnActivity's
			// turn-ENTRY receipt) so the activity gate can measure
			// CONTINUOUS dead time. Without this, a turn that started >window ago
			// reads "cold" the instant inFlight drops — releasing a deferred send
			// into the brief gap between back-to-back turns (#753 follow-up).
			if a.lastTurnEndAt == nil {
				a.lastTurnEndAt = make(map[string]time.Time)
			}
			a.lastTurnEndAt[base] = time.Now()
		}
		if delivering {
			a.inFlightDelivering[base]--
			if a.inFlightDelivering[base] <= 0 {
				delete(a.inFlightDelivering, base)
			}
		}
		a.notifyInFlightChangedLocked(base)
	}
}

// openAutonomousTurn adopts a CC-initiated run — one foci did not open with a
// send (a background-agent completion, task-notification, or back-to-back
// continuation) — as a FIRST-CLASS foci turn (#1261). Wired to the delegated
// backend's onAutonomousOpen and fired from the running-edge callback on the
// backend's reader goroutine, so the streaming sink is registered before the
// run's first delta is read (no lost events). It builds the platform per-turn
// sink, a minimal TurnState, and the turn's bookkeeping (buildTurnEvents),
// begins the turn via AdoptRunningTurn (no send), marks it in flight, and spawns
// the owning goroutine that awaits completion then runs the post-turn accounting
// and emits the meta frame — the same lifecycle a foci-initiated turn gets.
//
// Making the run turnActive is what gives first-classness for free: fold-in of a
// user message (IsTurnInFlight → true), the system-inject hold, the pre-answer
// nudge gate, api.db usage rows, and the meta frame all key on the normal turn
// path rather than the old whole-message late-delivery fallback.
//
// triggers are the group keys of the background tasks whose results CC opened
// the run to react to. When every one was started by a non-delivered turn
// (takeBgOriginKind), the run is that turn's follow-up: by ruling it is
// recorded tagged with the turn's kind and not delivered, and is not counted
// as a delivering turn (#2093). Otherwise it delivers, as before.
func (a *Agent) OpenAutonomousTurn(sessionKey string, be delegator.Delegator, triggers []string) {
	adopter, ok := delegator.As[delegator.TurnAdopter](be)
	if !ok {
		return // backend cannot adopt a running turn (opencode, tests)
	}

	autoMeta := &TurnMetadata{}
	chatID := session.ChatIDFromKey(sessionKey)
	var sink turnevent.Sink
	var cleanup func()
	recordOnly := false
	kind := a.takeBgOriginKind(sessionKey, triggers)
	var spawnSink turnevent.Sink
	if a.SpawnBranchTurn != nil {
		spawnSink, _ = a.SpawnBranchTurn(sessionKey, func() {
			if err := be.Interrupt(context.Background()); err != nil {
				a.logger().Infof("autonomous run sk=%s: interrupt for a spawn stop: %v", sessionKey, err)
			}
		})
	}
	if spawnSink != nil {
		// A background spawn's branch (#2729): the run reports to the spawn's
		// spawner, like the spawn's own turns, and reaches no chat.
		recordOnly = true
		a.logger().Infof("autonomous run sk=%s on a background spawn's branch (triggers=%v): reported to its spawner, not delivered", sessionKey, triggers)
		sink = newLoggingSink(spawnSink, a, chatID, autoMeta, sessionKey)
	} else if kind != "" {
		recordOnly = true
		a.logger().Infof("autonomous run sk=%s reacts to background work of a %s turn (triggers=%v): recorded, not delivered", sessionKey, kind, triggers)
		// Record-only, and stamped like its originating turn, so background
		// work this run starts in turn stays undelivered too.
		sink = a.withOriginStamp(newTurnKindLoggingSink(turnevent.NopSink{}, a, chatID, autoMeta, sessionKey, kind), sessionKey, kind)
	} else {
		var conn platform.Connection
		if a.ResolveLateConn != nil {
			conn = a.ResolveLateConn(sessionKey)
		}
		sink, cleanup = a.autonomousTurnSink(conn, sessionKey)

		// Wrap the sink so intermediate TextBlock events are logged to the
		// conversation DB (parity with foci-initiated turns, which wrap their
		// per-turn sink in newLoggingSink). Autonomous runs have no incoming
		// message, so the chat ID is resolved from the session key rather than
		// TurnMetadata. Without this the reply streams/delivers but is never
		// persisted to conversation.db (#1261 follow-up).
		sink = newLoggingSink(sink, a, chatID, autoMeta, sessionKey)
	}
	sink, tspan := telemetry.NewTurnSink(sink)

	router := a.sessionRouter(sessionKey)
	// The release (not a bare Clear) clears only while this registration is
	// still current: something may legitimately register over it later in the
	// run's life, and the completion path must not wipe that (#2233).
	releaseRegistration := router.Register(sink) // synchronous — registered before the run's first delta

	t := &DelegatedTransport{sharedTurnOps{agent: a}}
	ctx := turnevent.WithSink(WithTrigger(context.Background(), "autonomous"), sink)
	ctx = telemetry.WithTurn(ctx, tspan)
	ts := NewTurnState(ctx, sessionKey, nil, nil)
	ts.StartedAt = time.Now()
	ts.Meta = autoMeta
	ts.ConvChatID = chatID // conv-DB logging (thinking + wrapped sink) needs it
	ts.Trigger = "autonomous"
	ts.Backend = be
	a.traceBegin(ctx, ts)
	t.LoadSessionMeta(ts)
	ts.sessionFilePath = be.SessionFilePath()
	turnEvents := t.buildTurnEvents(ts, be)

	// DECISION POINT (chosen by Clutch, not yet ruled by Dick; #2320): no user
	// message started an autonomous run, but one that delivers continues the
	// user's work (a subagent they asked for finished) and shows typing, as
	// #1257 made the app show activity for it. A record-only run — the follow-up
	// of a keepalive's or reflection's background work — shows none. To
	// suppress typing for every autonomous run, pass false here.
	prevTyping := a.DelegatedManager.SetTypingAllowed(sessionKey, !recordOnly)
	if !adopter.AdoptRunningTurn(turnEvents) {
		// A foci-initiated turn raced this open and now owns the run — unwind,
		// handing the typing permission back to it.
		a.DelegatedManager.SetTypingAllowed(sessionKey, prevTyping)
		releaseRegistration()
		if cleanup != nil {
			cleanup()
		}
		return
	}

	sink.Emit(ctx, turnevent.TurnStart{})
	markDone := a.markInFlight(sessionKey, sink.DeliversToPlatform())
	// The adopted run is the session's live turn (#2992) until it completes.
	a.setLiveTurn(sessionKey, ts.RowID())

	// Owning goroutine: OnTurnComplete (built into turnEvents) closes
	// CompletionChan at idle / process exit. Post-turn accounting runs OFF the
	// reader goroutine; the TurnComplete event emits the meta frame.
	go func() {
		<-ts.CompletionChan
		a.clearLiveTurn(sessionKey, ts.RowID())
		t.UpdateSessionMeta(ts)
		a.warnIfContextNearFull(ts)
		t.RunCompaction(ts)
		sink.Emit(ctx, turnevent.TurnComplete{
			FinalText: ts.FinalText,
			Notice:    ts.FinalNotice,
			Usage:     ts.FinalUsage,
			Cost:      ts.FinalCost,
			Model:     ts.FinalModel,
			TurnID:    ts.RowID(),
			Trigger:   ts.Trigger,
			Via:       triggerToPlatform(ts.Trigger),
			Effort:    a.turnEffort(ts),
			// A run its backend ended mid-way reports so, as a foci-begun
			// turn does (#3070).
			Err: ts.interruptedErr(),
		})
		if cleanup != nil {
			cleanup()
		}
		releaseRegistration()
		markDone()
	}()
}

// autonomousTurnSink builds the per-turn delivery sink for an adopted autonomous
// turn: the app's streaming appSink (text.delta + activity) when the connection
// is a streaming Driver, a whole-message SessionSink for Telegram/Discord when a
// connection resolved some other way, or — when ResolveLateConn found nothing at
// all — DurableTurnSink's last-resort fallback (clutch #1350 follow-up), which
// still persists the turn's output against the session's platform binding even
// with no connection currently up, instead of the total-discard NopSink.
func (a *Agent) autonomousTurnSink(conn platform.Connection, sessionKey string) (turnevent.Sink, func()) {
	if driver, ok := conn.(Driver); ok {
		if sink, cleanup := driver.NewTurnSink(Envelope{SessionKey: sessionKey}); sink != nil {
			return sink, cleanup
		}
	}
	if conn != nil {
		return turn.NewSessionSink(conn, sessionKey, "autonomous"), nil
	}
	if a.DurableTurnSink != nil {
		if sink := a.DurableTurnSink(sessionKey); sink != nil {
			return sink, nil
		}
	}
	return turnevent.NopSink{}, nil
}

// recordTurnActivity performs a turn's per-turn timestamp write at turn ENTRY.
// It first captures the PREVIOUS request time (last_cache_touch as of turn
// entry) onto the session meta — read by cache-bust idle detection and, inside
// DelegatedManager.Get, by the resume-missed notice (LastUseFunc), so it must
// run before the backend is fetched — then issues one upsert that sets
// last_activity_at (unless countsAsActivity says no) and last_user_activity_at
// (only interactive human turns — a platform/voice trigger, or an HTTP request
// declared human via the human-source marker).
//
// It does NOT write last_cache_touch, on either transport: that is evidence
// of a model response that read or wrote the cache, and only
// recordCacheEvidence writes it (#2509). A turn that arrives here can still
// fail before its model call answers.
func (a *Agent) recordTurnActivity(ts *TurnState) {
	if a.SessionIndex == nil || ts.SessionKey == "" {
		return
	}
	// Capture prior request time before the bump (cache-bust reads it mid-inference).
	prev, ok := a.SessionIndex.LastCacheTouch(ts.SessionKey)
	sm := a.getSessionMeta(ts.SessionKey)
	a.metaMu.Lock()
	if ok {
		sm.prevRequestTime = prev
	} else {
		sm.prevRequestTime = time.Time{}
	}
	a.metaMu.Unlock()

	filePath := a.indexFilePath(ts.SessionKey)
	bumpUser := isInteractiveTrigger(ts.Trigger) || HumanSourceFromContext(ts.Ctx)
	entry := session.SessionIndexEntry{
		SessionKey:  ts.SessionKey,
		FilePath:    filePath,
		CreatedAt:   time.Now(),
		SessionType: session.ClassifySessionKey(ts.SessionKey),
		Status:      session.SessionStatusActive,
	}
	a.SessionIndex.RecordTurnReceipt(entry, countsAsActivity(ts.Trigger), bumpUser)
}

// indexFilePath is the backend transcript path a turn records in the
// session index row (file_path), which startup's PruneOrphans stats: a row
// whose file is gone is purged with its metadata and resume history.
//
// The row keeps the path it already holds when the backend names none (no
// backend is running yet: a turn's entry after a restart) or names one that
// is not on disk yet. The backend can name such a path before it has written
// anything there: Claude Code's path is inferred from the resume id before CC
// reports its session (#2469), and after an agent's CC config folder changes
// (#3104) that inferred path is in the new folder, where the old session
// never was. Recording it would let a restart in that window purge a chat
// whose transcript still exists. Once the backend writes the file, the next
// turn or round records it.
func (a *Agent) indexFilePath(sessionKey string) string {
	if a.DelegatedManager == nil {
		return ""
	}
	path := a.DelegatedManager.SessionFilePath(sessionKey)
	if path != "" {
		if _, err := os.Stat(path); !errors.Is(err, fs.ErrNotExist) {
			return path
		}
	}
	if e, err := a.SessionIndex.Get(sessionKey); err == nil {
		return e.FilePath
	}
	return ""
}

// recordTurnRan performs the write that claims a delegated turn RAN, once its
// input reached the backend (TurnState.inputDelivered): lastMessageTime (the
// next turn's [meta] gap=). ComposePrompt has already read the old
// lastMessageTime for this turn's own gap. A turn whose input never reached
// the backend skips it (#2446). Cache warmth is not claimed here: input
// reaching the backend is not a model response (#2509, recordCacheEvidence).
func (a *Agent) recordTurnRan(ts *TurnState) {
	if ts.SessionMeta != nil {
		a.stampLastMessageTime(ts)
	}
}

// touchTurnActivity is the per-ROUND heartbeat counterpart to
// recordTurnActivity's single turn-ENTRY write. recordTurnActivity stamps the
// timestamps once, before inference; a turn that then runs for minutes leaves
// last_activity_at frozen at entry, so the session reads idle the moment
// inFlight drops between back-to-back turns. Calling this on each mid-turn
// round (a completed message, a tool result, the Activity heartbeat) advances
// last_activity_at (when countsAsActivity) to track the turn's PROGRESS, but
// NOT last_user_activity_at: a round is session progress, not a fresh human
// interaction.
//
// It does not write last_cache_touch: a round is not usage evidence. Each
// model call's usage stamps that through recordCacheEvidence (#2509). Own key
// only, mirroring recordTurnActivity. Safe when SessionIndex is nil or the
// key is empty.
func (a *Agent) touchTurnActivity(sessionKey, trigger string) {
	if a.SessionIndex == nil || sessionKey == "" {
		return
	}
	filePath := a.indexFilePath(sessionKey)
	a.SessionIndex.RecordTurnReceipt(session.SessionIndexEntry{
		SessionKey:  sessionKey,
		FilePath:    filePath,
		CreatedAt:   time.Now(),
		SessionType: session.ClassifySessionKey(sessionKey),
		Status:      session.SessionStatusActive,
	}, countsAsActivity(trigger), false) // bumpUser=false: a mid-turn round is not new user activity
}

// markUnattendedTurn counts an unattended turn (turnUnattended) in flight on
// key, for TurnUnattended, and returns its release; an attended turn is not
// counted and its release does nothing.
func (a *Agent) markUnattendedTurn(key string, unattended bool) func() {
	if !unattended {
		return func() {}
	}
	a.inFlightMu.Lock()
	if a.unattendedTurns == nil {
		a.unattendedTurns = make(map[string]int32)
	}
	a.unattendedTurns[key]++
	a.inFlightMu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.inFlightMu.Lock()
			defer a.inFlightMu.Unlock()
			if a.unattendedTurns[key]--; a.unattendedTurns[key] <= 0 {
				delete(a.unattendedTurns, key)
			}
		})
	}
}

// TurnUnattended reports whether a turn nobody attends (keepalive,
// reflection, a webhook, an unattended batch: turnUnattended) is in flight on
// sessionKey. A spawn started from such a turn runs unattended too (#2684,
// tools.SpawnDeps.TurnUnattended); any other spawn's asks go up to its
// spawner.
func (a *Agent) TurnUnattended(sessionKey string) bool {
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	return a.unattendedTurns[sessionKey] > 0
}
