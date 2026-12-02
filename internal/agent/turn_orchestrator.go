package agent

import (
	"context"
	"strings"
	"time"

	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
	"foci/internal/provider"
	"foci/internal/telemetry"
	"foci/internal/turnevent"
)

// OrchestrateFullTurn executes a complete turn through the TurnContract pipeline.
// It calls all 20 concern methods in the canonical order, handling errors
// and cleanup at each step. The ctx is stored on ts.Ctx for use by
// contract methods that need it. FinalText, Usage, Cost, and Model accumulate
// on ts and are surfaced to the caller's sink via the TurnComplete event
// emitted by HandleMessage.
func (a *Agent) OrchestrateFullTurn(ctx context.Context, tc TurnContract, ts *TurnState) (string, error) {
	ts.Ctx = ctx

	// Derive context fields once — avoids repeated extraction in each method.
	ts.Meta = TurnMetadataFromContext(ctx)
	if ts.Meta == nil {
		ts.Meta = &TurnMetadata{}
	}
	ts.Trigger = TriggerFromContext(ctx)
	ts.Purpose = batchPurposeFromContext(ctx)
	ts.StartedAt = time.Now()
	ts.ReceivedAt = ReceivedAtFromContext(ctx)
	if ts.ReceivedAt.IsZero() {
		ts.ReceivedAt = ts.StartedAt
	}
	// The trace's root span opens the instant the turn has an identity
	// (RowID needs StartedAt), before any gate can fail — so a rate-limited
	// or stale turn is still a (short, errored) trace.
	a.traceBegin(ctx, ts)
	// The live turn (#2992) is set where the turn's input goes to the model
	// (APITransport.RegisterTurn, DelegatedTransport.beginTurn); a folded
	// turn never sets it, and this clears only its own id.
	defer a.clearLiveTurn(ts.SessionKey, ts.RowID())
	// The turn's work carries the turn: a direct-API helper call it makes (a
	// summary or spawn from a tool, the compaction after it) is booked on it
	// (#2111). Only the API transport makes such calls — a delegated agent
	// summarises through a batch turn and compacts inside its backend.
	if a.DelegatedManager == nil {
		ts.Ctx = accounting.WithTurn(ts.Ctx, a.ledgerTurn(ts))
	}

	// Phase 1: Pre-lock
	if err := tc.RateLimitGate(ts); err != nil {
		return "", err
	}
	unlock := tc.AcquireTurnLock(ts)
	defer unlock()
	// Drain gate (#2059), checked after the lock so a system turn that queued
	// behind the lock while shutdown began is refused rather than started.
	if err := a.refuseSystemTurn(ts.Trigger); err != nil {
		a.logger().Infof("session=%s system turn (trigger=%q) not started: shutting down", ts.SessionKey, ts.Trigger)
		return "", err
	}
	// Usage hold backstop (#2491): a periodic turn that reaches the backend
	// directly (a fork-mode branch never passes the inbox) does not start in
	// a hold unless the hold started it; a keepalive does not start in a stop.
	if err := a.usageHoldRefusesTurn(ts); err != nil {
		a.logger().Infof("session=%s %s turn not started: %v", ts.SessionKey, ts.Trigger, err)
		return "", err
	}
	// Model block (#3106): the session's model needs usage credits, so no
	// turn reaches the backend until the model changes. A user turn gets the
	// refusal as its error reply; the one notice was posted at the block.
	if err := a.modelBlockRefusesTurn(ts); err != nil {
		if isUserTrigger(ts.Trigger) {
			a.logger().Infof("session=%s %s turn not started: model blocked", ts.SessionKey, ts.Trigger)
		} else {
			a.logger().Debugf("session=%s %s turn not started: model blocked", ts.SessionKey, ts.Trigger)
		}
		return "", err
	}
	// markInFlight is the sole in-flight tracker; it covers both API and
	// delegated transports. Session keys are stable identities: a facet/branch
	// (a 'b' child on its own backend, an independent conversation) has its own
	// key and tracks separately rather than wrongly coupling to the parent root
	// (TODO #719). Root-injected periodic turns (reflection/keepalive/memory)
	// run under the parent key, so they register under the root identity — the
	// granularity the activity gate cares about. Released when
	// OrchestrateFullTurn returns, which for delegated turns is after
	// runPostTurn unblocks on CompletionChan. A permission-blocked CC turn
	// keeps inFlight=1 until the user decides; that's exactly the gate
	// signal we want (TODO #753).
	//
	// The delivering bit is sourced from the sink on ctx — if the sink
	// routes to a user-facing platform (Telegram, Discord), the in-flight
	// turn is delivering and Telegram follow-ups can safely fold into it
	// via the existing inject path. If the sink is NopSink/BufferSink (e.g.
	// reflection's no-sink ctx, see TODO #767), the in-flight turn is
	// non-delivering and the inbox worker waits for it to clear before
	// dispatching a new envelope, avoiding the discarded-response bug.
	delivering := turnevent.SinkFromContext(ctx).DeliversToPlatform()
	doneInFlight := a.markInFlight(ts.SessionKey, delivering)
	defer doneInFlight()
	defer a.markUnattendedTurn(ts.SessionKey, a.turnUnattended(ts))()
	unreg := tc.RegisterTurn(ts)
	defer unreg()
	if err := tc.CheckStaleContext(ts); err != nil {
		return "", err
	}
	// A background spawn whose context is over its threshold compacts now,
	// before this turn's prompt goes out (#3316, #3333, spawn_compaction.go).
	a.compactSpawnBeforeTurn(ts)
	// JIT memory (#3175): a user message's search starts now and is waited
	// for (at most [jit_memory] wait) after the prompt is composed.
	jitP := a.startUserJIT(ts)
	defer jitP.abandon()

	// Phase 1b: Logging & tracking
	tc.LogConversationRecv(ts)
	tc.TouchActivity(ts)
	// The entry writes record that input ARRIVED, so they run for every turn
	// that gets this far: the recv row above, the OnActivity hooks, and
	// recordTurnActivity's upsert — the prior request time captured (for
	// cache-bust and the resume-missed notice), last_activity_at (not for
	// memory-formation or keepalive turns, countsAsActivity) and
	// last_user_activity_at (only real-time interactive input —
	// telegram/app/discord/voice — or an HTTP request declared human, NOT plain
	// /send/cron/webhook/agent/memory).
	//
	// The writes that claim the turn RAN — last_cache_touch with the warmth
	// push, and lastMessageTime — are made here on the API transport, where a
	// turn that gets this far always runs. On the delegated transport they wait
	// for the backend to accept the input (recordTurnRan after RunInference),
	// because the input can still be refused or abandoned first: a skipped
	// keepalive, a system turn abandoned in the begin loop, a failed write, a
	// stale redelivery (#2446).
	delegated := a.DelegatedManager != nil
	a.recordTurnActivity(ts)

	// Phase 2: Preparation
	tc.LoadSessionMeta(ts)
	if err := tc.LoadAndRepairSession(ts); err != nil {
		return "", err
	}
	tc.ResolveModelEffort(ts)
	if err := tc.ComposePrompt(ts); err != nil {
		return "", err
	}
	// lastMessageTime feeds the [meta] gap= display only (cache-bust reads
	// prevRequestTime instead). Update it after ComposePrompt read the previous
	// value for this turn's gap, so the NEXT turn measures from this message:
	// here on the API transport, in recordTurnRan on the delegated one (see
	// Phase 1b).
	if !delegated && ts.SessionMeta != nil {
		a.stampLastMessageTime(ts)
	}
	tc.BuildSystemAndTools(ts)
	tc.InjectNudges(ts)
	a.attachUserJIT(ts, jitP)
	a.traceInput(ctx, ts)

	// Phase 3: Execution
	// From the moment its input reaches the backend, a turn on a
	// user-facing session holds a cut_turn record until it ends, so a
	// restart that cuts it resumes the session (#2999, restart_resume.go).
	defer a.trackCutTurn(ts)()
	err := tc.RunInference(ts)
	// A registration the backend made as it claimed the turn (Phase 3.5,
	// #3067) is released when the turn ends, as the one below is; and on a
	// failed RunInference too, whose turn never ran.
	defer ts.beganSink.releaseNow()
	if delegated && ts.inputDelivered {
		a.recordTurnRan(ts)
	}
	if err != nil {
		// Flush accumulated messages — post-turn won't run.
		if len(ts.NewMessages) > 0 {
			_ = tc.SaveSession(ts)
		}
		return "", err
	}

	// Phase 3.5: register this turn's delivery sink on the session router, for
	// system turns only. A platform turn already registered its streaming sink in
	// RunTurn (its ctx sink IS the router); a system turn (reflection/keepalive/
	// memory) reaches here with a NopSink/BufferSink ctx sink and must register it
	// so its output is suppressed/captured rather than falling through to the
	// router's late-delivery fallback (which would leak reflection text to chat).
	// Registering HERE — after RunInference's exclusive begin was accepted, not
	// before dispatch — is what stops a mid-wait system turn from clobbering a
	// concurrent autonomous run's delivery (the #1068 poison). The release (not
	// a bare Clear) runs after post-turn's completion wait: it clears only
	// while this turn's registration is still current, so an autonomous run
	// adopted while this turn ran keeps its own sink registered (#2233).
	//
	// A FOLDED follow-up never registers at all (ts.foldedFollowUp, set by
	// RunInference's fold branch): the in-flight turn it folded into owns the
	// run and the registration — an ask answer arriving during an adopted
	// autonomous run (steer mode off) takes this path, and registering over
	// the run's sink would divert the rest of the run to the late-delivery
	// fallback when the answer's release clears it. The typed-message twin
	// of this guard is RunTurn's fold branch (#1274, #2233).
	//
	// "Is the router" must see through decorators: HandleMessage wraps the ctx
	// sink for tracing, so on a platform turn the ctx sink is a turnSink whose
	// inner is the router. A plain identity compare registered that wrapper
	// INTO the router and the first event recursed to a stack overflow (#1944).
	//
	// A recorded non-delivered turn (reflection, session-end memory, background,
	// consolidation, /branch) registers its sink wrapped for conversation-DB
	// logging, so its text and its subagents are recorded without being
	// delivered (#2060; recordingSystemSink).
	//
	// A non-delivered turn's sink also stamps its tool calls with the turn's
	// kind, so background work that outlives the turn (and CC's reaction to its
	// result) stays out of the chat after the Clear below (#2093, bg_origin.go).
	//
	// The registration normally happens earlier than here: the delegated
	// transport hands it to the backend as TurnEvents.OnBegin, which fires
	// the moment the exclusive begin accepts the turn and before its input is
	// written (#3067). Registering only after RunInference returned left a
	// window in which the turn's first text, emitted as soon as the input
	// landed, found no sink and went to the delivering fallback: reflection
	// text in the chat. A begin that is refused never fires OnBegin, so a
	// waiting system turn still cannot take a running turn's sink. The
	// registration below stays for a turn whose backend did not fire OnBegin
	// (the API transport, test backends).
	if !ts.beganSink.registered() {
		if router, sink := a.systemTurnSink(ts); sink != nil {
			defer router.Register(sink)()
		}
	}

	// Phase 4: Post-turn (sync for API, async for delegated)
	a.runPostTurn(tc, ts)
	// A turn its backend ended mid-way (process death, EOF, a Close under
	// it) ran post-turn like any other, keeping its partial text, but it did
	// not finish: it ends with the backend's error, so its consumers do not
	// take it for a success. A background spawn cut this way during a
	// shutdown is then kept for resume, as a ctx cancel would keep it
	// (#3070, #2589).
	if err := ts.interruptedErr(); err != nil {
		a.logger().Warnf("session=%s turn interrupted: %v", ts.SessionKey, err)
		return ts.FinalText, err
	}
	return ts.FinalText, nil
}

// systemTurnSink returns ts's session router and the sink ts registers on it
// (Phase 3.5 of OrchestrateFullTurn). The sink is nil when ts needs no
// registration: a folded follow-up, or a platform turn whose ctx sink already
// is (a decoration of) the router.
func (a *Agent) systemTurnSink(ts *TurnState) (*sessionRouter, turnevent.Sink) {
	router := a.sessionRouter(ts.SessionKey)
	ctxSink := turnevent.SinkFromContext(ts.Ctx)
	if ts.foldedFollowUp || router.routesTo(ctxSink) {
		return router, nil
	}
	return router, a.withOriginStamp(a.recordingSystemSink(ctxSink, ts), ts.SessionKey,
		nonDeliveredOriginKind(ts.Trigger, ctxSink))
}

// streamIdleTimeout is how long runPostTurn tolerates silence on the CC
// stream before declaring the backend hung. This is a last-resort safety net
// for orphaned goroutines — not a liveness check. Normal backend death is
// detected by process exit / stream EOF, not by this timeout.
//
// Set high (24h) because legitimate silence happens during permission prompts
// (CC emits nothing while waiting for user approval in pipe mode — keep_alive
// frames are WebSocket-only). A short timeout here causes false warnings on
// every permission wait longer than the threshold.
const streamIdleTimeout = 24 * time.Hour

// fixedPostTurnTimeout is the hard safety ceiling for backends that don't
// implement ActivityChecker (e.g. API turns where CompletionChan is already
// closed).
const fixedPostTurnTimeout = 24 * time.Hour

// runPostTurn waits for the turn to complete, then runs post-turn concerns.
//
// API path: CompletionChan is already closed when RunInference returns —
// the select completes immediately.
//
// Delegated path: blocks until CC signals turn completion via OnTurnComplete
// (which closes CompletionChan). Uses activity-based timeout: if the backend
// implements ActivityChecker, the timeout resets on every stream event. A
// genuinely long turn (CC actively processing) keeps emitting events and
// is never killed. A hung backend (no events) times out after streamIdleTimeout.
//
// Steered follow-up (delegated): CompletionChan is already closed by
// RunInference (no callback registered). Falls through immediately and
// post-turn no-ops (FinalUsage is nil).
func (a *Agent) runPostTurn(tc TurnContract, ts *TurnState) {
	a.logger().Debugf("runPostTurn: enter sk=%s", ts.SessionKey)
	// Check if the backend supports activity tracking.
	var ac delegator.ActivityChecker
	if ts.Backend != nil {
		ac, _ = delegator.As[delegator.ActivityChecker](ts.Backend)
	}

	if ac != nil {
		// Activity-based wait: poll LastActivity and only timeout when the
		// stream goes silent for streamIdleTimeout.
		ticker := time.NewTicker(10 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ts.CompletionChan:
				a.logger().Debugf("runPostTurn: CompletionChan closed sk=%s", ts.SessionKey)
				goto done
			case <-ticker.C:
				last := ac.LastActivity()
				if !last.IsZero() && time.Since(last) > streamIdleTimeout {
					a.logger().Warnf("session=%s post-turn timeout: no stream activity for %s",
						ts.SessionKey, time.Since(last).Round(time.Second))
					return
				}
			}
		}
	} else {
		// Fixed timeout fallback for backends without activity tracking.
		ctx, cancel := context.WithTimeout(context.Background(), fixedPostTurnTimeout)
		defer cancel()
		select {
		case <-ts.CompletionChan:
			a.logger().Debugf("runPostTurn: CompletionChan closed (no-activity-checker) sk=%s", ts.SessionKey)
		case <-ctx.Done():
			a.logger().Warnf("session=%s post-turn timeout waiting for completion", ts.SessionKey)
			return
		}
	}

done:

	// OnTurnDone is subsumed by the sink's TurnComplete handler (which is
	// emitted from HandleMessage's defer). No additional platform notification
	// is needed here.
	if err := tc.SaveSession(ts); err != nil {
		a.logger().Errorf("session=%s post-turn save: %v", ts.SessionKey, err)
	}
	tc.UpdateSessionMeta(ts)
	// A compaction begun while draining runs against a backend that is about
	// to be closed under it (#2059). The threshold is re-evaluated after the
	// next turn, so skipping here defers it rather than losing it.
	if a.ShuttingDown() {
		a.logger().Infof("session=%s post-turn compaction skipped: shutting down", ts.SessionKey)
	} else {
		a.warnIfContextNearFull(ts)
		a.logger().Debugf("runPostTurn: entering RunCompaction sk=%s", ts.SessionKey)
		tc.RunCompaction(ts)
		a.logger().Debugf("runPostTurn: RunCompaction returned sk=%s", ts.SessionKey)
	}
	tc.LogConversationSent(ts)
	tc.TouchActivityPost(ts)
	a.logger().Debugf("runPostTurn: exit sk=%s", ts.SessionKey)
}

// traceBegin opens the turn's root span with everything known at this point.
// Nil-safe: with tracing off, TurnFromContext is nil and every Turn method
// is a no-op.
func (a *Agent) traceBegin(ctx context.Context, ts *TurnState) {
	t := telemetry.TurnFromContext(ctx)
	if t == nil {
		return
	}
	backend := "api"
	if a.DelegatedManager != nil {
		backend = "delegated"
		if a.DelegatedManager.BackendType != "" {
			backend = a.DelegatedManager.BackendType
		}
	}
	info := telemetry.TurnInfo{
		TurnID:     ts.RowID(),
		SessionKey: ts.SessionKey,
		AgentID:    a.AgentID,
		Trigger:    ts.Trigger,
		Via:        triggerToPlatform(ts.Trigger),
		Backend:    backend,
		StartedAt:  ts.StartedAt,
		Purpose:    ts.Purpose,
	}
	if ts.ReceivedAt != ts.StartedAt {
		info.ReceivedAt = ts.ReceivedAt
	}
	if ts.Meta != nil {
		info.ChatID, info.UserID, info.Username = ts.Meta.ChatID, ts.Meta.UserID, ts.Meta.Username
	}
	t.Begin(info)
}

// traceInput attaches the prompt as sent (delegated: the flat composed
// prompt; API: the user message text) and the resolved model, and registers
// the API path's system blocks — the delegated path registers its prompt at
// backend launch (DelegatedManager.Get), where it is actually sent.
func (a *Agent) traceInput(ctx context.Context, ts *TurnState) {
	t := telemetry.TurnFromContext(ctx)
	if t == nil {
		return
	}
	prompt := ts.Prompt
	if prompt == "" {
		prompt = provider.TextOf(ts.UserMsg.Content)
	}
	t.SetInput(prompt, ts.TurnModel)
	if len(ts.System) > 0 {
		texts := make([]string, 0, len(ts.System))
		for _, b := range ts.System {
			texts = append(texts, b.Text)
		}
		telemetry.RegisterSystemPrompt(ts.SessionKey, strings.Join(texts, "\n\n"), "api")
	}
}
