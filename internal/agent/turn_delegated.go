package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
	"foci/internal/log"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/tools"
	"foci/internal/turnevent"
)

// systemInjectRetryInterval bounds each WaitForTurn cycle in RunInference's
// SourceSystem dispatch loop. Turn completion normally wakes the waiter
// immediately; the timeout is purely a lost-signal backstop, after which the
// loop re-checks by retrying the atomic Inject. Not config: an internal
// resilience detail, not a deployment-tunable behaviour.
const systemInjectRetryInterval = 5 * time.Second

// ErrKeepaliveSkipped is RunInference's result for a keepalive whose exclusive
// begin the backend refused (ErrTurnInFlight: a turn is running, or one just
// ended inside the post-run grace). The keepalive is dropped, not retried: a
// turn that is active or just ended has already warmed the prompt cache, so
// nothing is lost — while retrying would park the session WORKER in the
// SourceSystem wait loop for the whole of a run CC chains in that window,
// head-of-line-blocking user messages behind a cache-warming pass (#2233
// review N1). Callers treat it as a skip, not a failure.
var ErrKeepaliveSkipped = errors.New("agent: keepalive skipped: a turn is in flight")

// ---------------------------------------------------------------------------
// DelegatedTransport — TurnContract implementations for the delegated transport
// path. Methods that are genuinely no-ops return zero values with a comment
// explaining why. The transport explicitly opts out rather than silently skipping.
// ---------------------------------------------------------------------------

// --- Phase 1: No-ops (CC handles these internally) ---

func (t *DelegatedTransport) RateLimitGate(ts *TurnState) error    { return nil }       // CC has its own rate limiting
func (t *DelegatedTransport) AcquireTurnLock(ts *TurnState) func() { return func() {} } // CC serializes internally

// logger returns a component logger scoped to this transport's agent, producing
// a component of the form "delegated:<agentID>" (e.g. "delegated:clutch") so
// every delegated log line names the agent it belongs to.
func (t *DelegatedTransport) logger() *log.ComponentLogger {
	return log.NewComponentLogger("delegated:" + t.agent.AgentID)
}

// RegisterTurn adds a TurnDetail so shutdown diagnostics (logBusyAgents) can
// report in-flight delegated turns by session/trigger/tool, same as the API
// path. Per-session in-flight tracking itself is handled by markInFlight in
// the orchestrator.
func (t *DelegatedTransport) RegisterTurn(ts *TurnState) func() {
	td := &TurnDetail{
		SessionKey: ts.SessionKey,
		Trigger:    ts.Trigger,
		StartTime:  time.Now(),
	}
	ts.TurnDetail = td
	ts.TurnID = t.agent.registerTurn(td)
	return func() { t.agent.unregisterTurn(ts.TurnID) }
}

// --- Phase 2: Turn preparation ---

// ResolveModelEffort uses the actual model learned from the JSONL watcher
// (stored in sessionMeta by UpdateSessionMeta), falling back to the
// agent-level model name before the first turn completes.
func (t *DelegatedTransport) ResolveModelEffort(ts *TurnState) {
	if m := t.agent.SessionModel(ts.SessionKey); m != "" {
		ts.TurnModel = m
		return
	}
	ts.TurnModel = t.agent.Model
}

// ComposePrompt builds a flat text prompt via composeTurnText + JoinPrompt.
// Extracted from the original backend_turn.go.
func (t *DelegatedTransport) ComposePrompt(ts *TurnState) error {
	a := t.agent

	// A batch run's prompt is a self-contained task written for a fresh
	// session (consolidation, nudge extraction, a summary). It goes out
	// verbatim: no [meta]/[state] header, and it must not consume the
	// first-run onboarding message or a branch orientation meant for a real
	// conversation (#1962).
	if ts.Purpose != "" {
		ts.Prompt = strings.Join(ts.Texts, "\n\n")
		return nil
	}

	// A redelivery re-sends an input exactly as it was first composed — its
	// [meta] header, nudges and any onboarding/orientation are already in the
	// text — under a one-line redelivered tag (#2050).
	if r := redeliveryFromContext(ts.Ctx); r != nil {
		ts.Prompt = redeliveryPrompt(r)
		return nil
	}

	parts := a.composeTurnText(ts.Ctx, ts.SessionKey, ts.TurnModel, ts.Texts, ts.Attachments)
	ts.Prompt = parts.JoinPrompt()

	// Attachments get the API path's normalisation (#2095): converted
	// documents lead the prompt as text, as they lead the API path's content
	// blocks; only images and PDFs travel as binary attachments.
	var docTexts []string
	for _, pa := range a.prepareAttachments(ts.SessionKey, ts.Attachments) {
		if pa.Text != "" {
			docTexts = append(docTexts, pa.Text)
			continue
		}
		ts.delegatedAttachments = append(ts.delegatedAttachments, delegator.Attachment{MimeType: pa.MimeType, Data: pa.Data})
	}
	if len(docTexts) > 0 {
		ts.Prompt = strings.Join(docTexts, "\n\n") + "\n\n" + ts.Prompt
	}

	// First-run onboarding: prepend as a delimited block, then clear. The API
	// path does the equivalent in prepareUserMessage; without this the
	// claude-code backend never delivered onboarding at all (#853).
	if frm := a.consumeFirstRunMessage(); frm != "" {
		ts.Prompt = frm + "\n\n" + ts.Prompt
		t.logger().Infof("session=%s injected first-run onboarding (%d chars)", ts.SessionKey, len(frm))
	}

	// Consume branch orientation. ConsumeOrientation is atomic — returns the
	// orientation once and marks it consumed in the DB, same as API transport.
	if a.Sessions != nil {
		if orient := a.Sessions.ConsumeOrientation(ts.SessionKey, a.SessionIndex); orient != "" {
			ts.Prompt = orient + "\n\n" + ts.Prompt
			t.logger().Infof("session=%s injected branch orientation (%d chars)", ts.SessionKey, len(orient))
		}
	}

	return nil
}

// LoadAndRepairSession is a no-op — CC owns its session file.
func (t *DelegatedTransport) LoadAndRepairSession(ts *TurnState) error { return nil }

// BuildSystemAndTools is a no-op — system prompt and tools are set at Start time.
func (t *DelegatedTransport) BuildSystemAndTools(ts *TurnState) {}

// InjectNudges prepends behavioral nudge reminders to the prompt string.
func (t *DelegatedTransport) InjectNudges(ts *TurnState) {
	a := t.agent
	// Returning before StartTurn means non-user turns (reflection, keepalive,
	// etc.) do not advance the every_n_turns lifetime counter — so the cadence
	// tracks user turns only, and no nudge fires on a system turn. (#815)
	if a.Nudger == nil || len(ts.Texts) == 0 || !nudgesAllowed(ts) {
		return
	}
	a.Nudger.StartTurn(ts.Texts[0])

	var nudges []string
	// Only the first reminder in the batch opens the <system-reminder> region
	// (via wrapBundledNudge's preamble) — later ones in the same batch are
	// bare text, so two+ simultaneous triggers (e.g. regex + turn-interval)
	// don't each re-open the tag. nudgeUserBoundary below closes it once.
	addBundled := func(r string) {
		if len(nudges) == 0 {
			nudges = append(nudges, a.wrapBundledNudge(r))
			return
		}
		nudges = append(nudges, r)
	}
	for _, r := range a.Nudger.CheckTurnInterval() {
		addBundled(r)
	}
	for _, r := range a.Nudger.CheckRegex() {
		addBundled(r)
	}
	if len(nudges) > 0 {
		// Close the nudge region with a single delimiter so the agent can
		// distinguish where the background nudge ends and the user's text
		// begins. Emitted once after the last nudge, not per-nudge.
		ts.Prompt = strings.Join(nudges, "\n") + "\n" + a.nudgeUserBoundary() + "\n\n" + ts.Prompt
	}
}

// answerPendingBackendPrompt routes typed text to a pending backend prompt —
// a CC AskUserQuestion or an MCP elicitation free-text field — returning true
// when the text was consumed as the answer. Both prompt kinds share one
// capture semantics, mirroring foci_ask's typed-answer capture where the
// mechanics allow: the batch's first text, whitespace-trimmed; empty text
// falls through to a normal turn; only foldable input is eligible (the caller
// gates on that — system turns and explicitly-queued messages wait instead).
//
// Unlike the foci_ask capture points there is deliberately NO app carve-out
// here: foci_ask is async (the asking turn already ended), so an uncaptured
// message can safely run as a turn — but these prompts block CC mid-turn, and
// anything written to CC while it is asking is taken as the answer anyway.
// Skipping capture would just deliver the same answer with worse bookkeeping.
//
// A refused answer (#2762) has two outcomes, decided by whether the prompt still
// waits. Still waiting (a value the field rejects, a failed opencode POST): the
// text is consumed and refused carries the reason for the user. It must not fall
// through: the worker would park in WaitForPermission behind this prompt, and the
// user's corrected answer would queue behind the worker and never reach it. No
// longer waiting (a button click won the race, or the backend claimed the prompt
// and the write failed): consumed is false and the text runs as ordinary input.
func answerPendingBackendPrompt(lg *log.ComponentLogger, be delegator.Delegator, sessionKey string, texts []string) (consumed bool, refused error) {
	if len(texts) == 0 {
		return false, nil
	}
	text := strings.TrimSpace(texts[0])
	if text == "" {
		return false, nil
	}
	answer := func(kind, reqID string, respond func(string, string) error, pending func() string) (bool, error) {
		lg.Debugf("session=%s intercepting text as %s answer: %q", sessionKey, kind, text)
		err := respond(reqID, text)
		switch {
		case err == nil:
			return true, nil
		case pending() == reqID:
			lg.Warnf("session=%s %s %s refused the typed answer and is still waiting: %v", sessionKey, kind, reqID, err)
			return true, err
		default:
			lg.Warnf("session=%s %s %s did not take the typed answer and is no longer waiting: %v (running the text as normal input)", sessionKey, kind, reqID, err)
			return false, nil
		}
	}
	if qr, ok := delegator.As[delegator.QuestionResponder](be); ok {
		if reqID := qr.HasPendingQuestion(); reqID != "" {
			return answer("question", reqID, qr.RespondToQuestion, qr.HasPendingQuestion)
		}
	}
	if er, ok := delegator.As[delegator.ElicitationResponder](be); ok {
		if reqID := er.HasPendingElicitation(); reqID != "" {
			return answer("elicitation", reqID, er.RespondToElicitation, er.HasPendingElicitation)
		}
	}
	return false, nil
}

// promptAnswerRefusedNotice is the chat notice for a typed answer that the
// backend refused while its prompt keeps waiting (#2762).
func promptAnswerRefusedNotice(refused error) string {
	return fmt.Sprintf("⚠️ Your answer did not reach the waiting prompt: %v. The prompt is still waiting. Send the answer again, or use its buttons.", refused)
}

// --- Phase 3: Core execution ---

// backendFor returns the session's backend for this turn. A turn whose trigger
// is interactive (a platform message or voice) is a user turn: if its backend
// has to be created while a live-session cap is full and nothing is idle, it
// waits for a place (#2280). Every other turn's creation goes ahead.
func (t *DelegatedTransport) backendFor(ts *TurnState) (delegator.Delegator, error) {
	if isInteractiveTrigger(ts.Trigger) {
		return t.agent.DelegatedManager.GetForUserTurn(ts.Ctx, ts.SessionKey)
	}
	return t.agent.DelegatedManager.Get(ts.Ctx, ts.SessionKey)
}

// RunInference sends the composed prompt to the backend with a per-turn
// completion handler that closes CompletionChan and captures results.
//
// Interactive turns (platform message, voice) with a turn already in-flight
// fold into it: the prompt is injected without registering a new callback,
// CC treats both messages as part of one turn, and the original turn's
// handler captures the combined result (this turn's CompletionChan is closed
// immediately so runPostTurn skips it).
//
// A user-input turn (an foci_ask answer, #2233) folds and begins like
// interactive input — it is the user's own action — but never answers a
// pending backend prompt (answerPendingBackendPrompt): the answer was meant
// for the ask, and a CC AskUserQuestion or elicitation must keep waiting for
// its own reply.
//
// System-initiated turns (foci send / HTTP /send, cron, notifications,
// error/restart injections) NEVER fold — they must not steer running work.
// They dispatch as Inject(SourceSystem), and when the backend reports a turn
// in flight they wait gracefully for it to complete before beginning a
// fresh, fully-tracked turn of their own.
func (t *DelegatedTransport) RunInference(ts *TurnState) error {
	a := t.agent
	// answersPrompts = may this turn's text be consumed as the answer to a
	// pending backend prompt (a CC AskUserQuestion or MCP elicitation field)?
	// Only real-time interactive input — and even then the sender can opt out
	// per message (SteerNever, the app's explicit "queue" choice), which gets
	// the full system-turn dispatch guarantees: never folds, never consumed as
	// an answer, waits for backend idle. A user-input turn (an ask answer)
	// deliberately does NOT qualify: it must never answer a backend prompt.
	answersPrompts := isInteractiveTrigger(ts.Trigger) && SteerPreferenceFromContext(ts.Ctx) != platform.SteerNever
	// foldable = may this turn's text merge into an in-flight turn or begin as
	// SourceUser? Interactive input, plus the user's own ask answers (#2233):
	// they arrive from the user and take the user path and timing.
	foldable := answersPrompts || UserInputFromContext(ts.Ctx)

	// A redelivery whose input was dropped while it queued (a /reset of the
	// session) must not reach the fresh session (#2050).
	if r := redeliveryFromContext(ts.Ctx); r != nil && !a.DelegatedManager.stillUndelivered(ts.SessionKey, r.Input.ID) {
		t.logger().Infof("session=%s redelivery of input %s skipped: no longer pending (session reset since)", ts.SessionKey, r.Input.ID)
		close(ts.CompletionChan)
		return nil
	}

	t.logger().Debugf("RunInference: Get backend start sk=%s", ts.SessionKey)
	be, err := t.backendFor(ts)
	if err != nil {
		return err
	}
	t.logger().Debugf("RunInference: Get backend done sk=%s", ts.SessionKey)
	ts.Backend = be

	// Typed-answer intercepts apply to interactive input only: a user can
	// answer a pending AskUserQuestion / elicitation field by typing instead
	// of clicking buttons. System text (keepalive, notification, foci send),
	// explicitly-queued messages (SteerNever) and ask answers (#2233 — the
	// answer belongs to the ask, not to a backend prompt) must never be
	// consumed as an answer — they wait below (WaitForPermission + the
	// SourceSystem retry loop) until the prompt resolves and the turn
	// completes.
	if answersPrompts {
		if consumed, refused := answerPendingBackendPrompt(t.logger(), be, ts.SessionKey, ts.Texts); consumed {
			// The answer resumes the backend's running turn; a refused answer
			// reached nothing, so this turn did not run (#2446, #2762).
			ts.inputDelivered = refused == nil
			if refused == nil {
				a.reportDelivery(ts.SessionKey, InputRefsFromContext(ts.Ctx), DeliveryJoined, a.LiveTurnID(ts.SessionKey))
			}
			// That turn owns the run's delivery, as with a folded follow-up
			// below. So the refusal goes out as a notice: a turn error here
			// would finalize that turn's sink mid-run (#2366).
			ts.foldedFollowUp = true
			if refused != nil && a.PromptAnswerRefusedNotifyFunc != nil {
				go a.PromptAnswerRefusedNotifyFunc(ts.SessionKey, promptAnswerRefusedNotice(refused))
			}
			close(ts.CompletionChan)
			return nil
		}
	}

	// Wait for any outstanding permission prompt to resolve before sending
	// new input. The backend cannot process messages while blocked on a
	// permission decision. Messages queue naturally in the platform's
	// MessageQueue channel while the worker goroutine blocks here.
	t.logger().Debugf("RunInference: WaitForPermission start sk=%s", ts.SessionKey)
	if err := a.DelegatedManager.WaitForPermission(ts.Ctx, ts.SessionKey); err != nil {
		// The shutdown closed the backend this turn was waiting on (#3231): the
		// turn never began, so it is refused, not failed. Its messages stay
		// queued for the next process (settleDrivenQueuedInput).
		if errors.Is(err, delegator.ErrBackendClosed) && a.ShuttingDown() {
			t.logger().Infof("session=%s turn (trigger=%q) not dispatched: its backend closed for shutdown while it waited for a permission prompt", ts.SessionKey, ts.Trigger)
			return ErrShuttingDown
		}
		return err
	}
	t.logger().Debugf("RunInference: WaitForPermission done sk=%s", ts.SessionKey)

	// Follow-up: a turn is already in-flight. Send the text to CC without
	// creating a new turn pipeline. CC queues it after the current turn,
	// and the backend's SendCommand auto-arms the rearm cascade so the
	// queued response reaches the original handler. Close CompletionChan
	// immediately so runPostTurn exits without doing any post-turn work
	// (the original turn's handler will handle usage, compaction, etc.).
	//
	// Foldable input only (interactive user input, and ask answers as the
	// user's own action — both fold as SourceUser, #2233): system turns and
	// explicitly-queued messages (SteerNever) skip this and wait via the
	// SourceSystem retry loop below — folding a keepalive / notification /
	// foci send / "queue this" message into running work would steer it.
	//
	// Note: urgent steers (steer_mode=true) on CC backends don't reach
	// this path — they're dispatched immediately by the agent.Inbox
	// (Backend.ImmediateInject(SourceSteer)) so they abort the in-flight turn
	// rather than queuing behind it. This path handles the steer_mode=false
	// case where messages flow through the channel normally and stack as
	// follow-ups.
	//
	// A running PROTECTED system turn is the exception (#2591, Dick's ruling
	// 2026-10-31): user input never folds into a keepalive, reflection, cron
	// or notification turn. It waits here for that turn to end, then runs as
	// its own turn (or folds into a user turn that began meanwhile). A work
	// turn (#3120: a spawn result, inter-session reply, remind wake or
	// compaction wake) is not protected: input folds into it.
	if foldable {
		if err := t.waitOutSystemTurn(ts, be); err != nil {
			return err
		}
	}
	if foldable && be.IsTurnInFlight() {
		t.logger().Infof("session=%s follow-up message queued behind in-flight turn", ts.SessionKey)
		t.logger().Debugf("RunInference: Inject(SourceUser, follow-up) start sk=%s", ts.SessionKey)
		// User input folding into the running turn: its reply shows typing
		// (#2320) — the turn it joins is a user turn, a work turn or an
		// adopted run, never a protected turn (waitOutSystemTurn above).
		a.DelegatedManager.SetTypingAllowed(ts.SessionKey, true)
		err := be.ImmediateInject(ts.Ctx, delegator.Inject{
			Source:                   delegator.SourceUser,
			Text:                     ts.Prompt,
			Refs:                     InputRefsFromContext(ts.Ctx),
			PromptSuggestion:         a.wantsPromptSuggestion(true, ts.SessionKey),
			PromptSuggestionMaxUsage: a.promptSuggestionMaxUsage(),
		})
		if err != nil && errors.Is(err, delegator.ErrBackendClosed) && !be.IsRunning() {
			// The process died between the in-flight check and the write, and
			// refused it (#2050). Its turn is over: start a fresh one on the
			// respawned backend instead of losing the message.
			t.logger().Infof("session=%s follow-up refused by an exited backend — starting a fresh turn instead", ts.SessionKey)
			if be, err = t.backendFor(ts); err != nil {
				close(ts.CompletionChan)
				return err
			}
			ts.Backend = be
			return t.beginTurn(ts, be, foldable)
		}
		if err != nil {
			close(ts.CompletionChan)
			return err
		}
		t.logger().Debugf("RunInference: Inject(SourceUser, follow-up) done sk=%s", ts.SessionKey)
		a.noteUserInputDelivered(ts.SessionKey)
		// The in-flight turn owns the run and the router's registration; this
		// turn folds into it and delivers nothing of its own (see TurnState.
		// foldedFollowUp — Phase 3.5 skips its registration for exactly the
		// reason RunTurn's fold branch does, #1274/#2233).
		ts.foldedFollowUp = true
		ts.inputDelivered = true
		a.markTurnDispatched(ts.TurnDetail)
		a.reportDelivery(ts.SessionKey, InputRefsFromContext(ts.Ctx), DeliveryJoined, a.LiveTurnID(ts.SessionKey))
		// Backend has received the message — signal the inbox so steer
		// routing opens for any further follow-ups arriving on the heels
		// of this one. See WithOnPrimaryWritten / TODO #777.
		OnPrimaryWrittenFromContext(ts.Ctx)()
		close(ts.CompletionChan)
		return nil
	}

	err = t.beginTurn(ts, be, foldable)
	if err != nil && errors.Is(err, delegator.ErrBackendClosed) && !be.IsRunning() {
		// The backend stopped between Get and the begin and refused the turn
		// before sending it: codex retires an idle app-server after a codex
		// upgrade (#3233), and a process can die in that gap too. Begin the
		// turn once more on the respawned backend instead of failing it, as
		// the follow-up path above does (#2050).
		t.logger().Infof("session=%s turn refused by a stopped backend (%v) — beginning it on the respawned backend", ts.SessionKey, err)
		if be, err = t.backendFor(ts); err != nil {
			return err
		}
		ts.Backend = be
		return t.beginTurn(ts, be, foldable)
	}
	return err
}

// waitOutSystemTurn blocks while a protected system turn is in flight on ts's
// session (#2591): user input must not fold into it. It returns once that turn has
// ended, so RunInference then begins a fresh turn, or folds into a user turn
// or adopted run that is in flight by then. The timeout bounds a lost
// completion signal, as in beginTurn's SourceSystem retry loop. Once shutdown
// starts it stops waiting and leaves the input to today's path, so the input
// is never stranded behind a turn that shutdown is ending. Returns ts.Ctx's
// error if the turn is cancelled while it waits.
func (t *DelegatedTransport) waitOutSystemTurn(ts *TurnState, be delegator.Delegator) error {
	a := t.agent
	for waited := false; a.DelegatedManager.ProtectedTurnInFlight(ts.SessionKey); waited = true {
		if a.ShuttingDown() {
			return nil
		}
		if !waited {
			t.logger().Infof("session=%s user input (trigger=%q) waiting for the in-flight system turn to end; it will not fold into it (#2591)", ts.SessionKey, ts.Trigger)
		}
		wctx, cancel := context.WithTimeout(ts.Ctx, systemInjectRetryInterval)
		stopOnShutdown := cancelOnClose(a.shutdown.done(), cancel)
		werr := be.WaitForTurn(wctx)
		stopOnShutdown()
		cancel()
		if werr != nil && ts.Ctx.Err() != nil {
			return ts.Ctx.Err()
		}
	}
	return nil
}

// emitLiveModel tells the turn's sink the model be reports, when it can name one
// before the turn ends. A spawn whose agent has no configured model and whose
// session has no finished turn has no other way to name it while it runs (#2879).
func emitLiveModel(ctx context.Context, be delegator.Delegator) {
	lr, ok := delegator.As[delegator.LiveModelReporter](be)
	if !ok {
		return
	}
	if m := lr.LiveModel(); m != "" {
		turnevent.Emit(ctx, turnevent.ModelKnown{Model: m})
	}
}

// beginTurn is RunInference's begin-turn half: dispatch ts.Prompt as a fresh,
// fully-tracked turn on be (in-flight folding and answer capture have already
// been ruled out).
func (t *DelegatedTransport) beginTurn(ts *TurnState, be delegator.Delegator, foldable bool) error {
	a := t.agent
	var err error

	// Cache session file path BEFORE SendToPane — the OnTurnComplete callback
	// may fire inside ensureWatcher (which holds b.mu), and SessionFilePath()
	// also needs b.mu, causing a deadlock.
	ts.sessionFilePath = be.SessionFilePath()

	// Voice mode (#1445): a turn tagged trigger=="voice" (any envelope in the
	// batch was produced by transcribing a spoken message, #1436) runs at low
	// effort on backends that opt in via VoiceModer, scoped to exactly this
	// begin-turn dispatch — the fold/answer-capture paths above already
	// returned, so reaching here means a genuinely new turn is about to
	// start. voiceMode stays nil (every use below is then a no-op) when the
	// trigger isn't "voice", the backend doesn't implement VoiceModer
	// (opencode has no effort knob at all), or EnterVoiceMode itself failed.
	var voiceMode delegator.VoiceModer
	if ts.Trigger == "voice" {
		if vm, ok := delegator.As[delegator.VoiceModer](be); ok {
			if err := vm.EnterVoiceMode(ts.Ctx); err != nil {
				t.logger().Warnf("session=%s voice mode enter failed: %v", ts.SessionKey, err)
			} else {
				voiceMode = vm
			}
		}
	}

	emitLiveModel(ts.Ctx, be)

	// Per-turn bookkeeping callbacks (nudge hooks + OnTurnComplete). Extracted so
	// adopted autonomous turns build the identical completion accounting.
	turnEvents := t.buildTurnEvents(ts, be)
	// A turn that registers its own sink (a system turn: reflection,
	// keepalive, memory) registers it the moment the backend claims the turn,
	// before the input is written, so its first text cannot fall through to
	// the delivering fallback (#3067; OrchestrateFullTurn Phase 3.5). A
	// refused begin does not fire OnBegin, so this turn never takes the sink
	// of a turn still running.
	if router, sink := a.systemTurnSink(ts); sink != nil {
		turnEvents.OnBegin = func() { ts.beganSink.set(router.Register(sink)) }
	}
	// A turn holding a cut_turn record counts output from the claim on, so
	// an answer that beats primary-written still marks the record (#3148).
	if began := ts.cutTurnBegan; began != nil {
		prevBegin := turnEvents.OnBegin
		turnEvents.OnBegin = func() {
			if prevBegin != nil {
				prevBegin()
			}
			began()
		}
	}
	if voiceMode != nil {
		// The turn is async (delegated backends stream OnTurnComplete later,
		// not on RunInference's return), so restoring effort has to hang off
		// the same completion callback the rest of post-turn bookkeeping
		// uses — not off RunInference returning, which happens as soon as
		// the prompt is handed to the backend.
		orig := turnEvents.OnTurnComplete
		turnEvents.OnTurnComplete = func(result *delegator.TurnResult) {
			if orig != nil {
				orig(result)
			}
			t.exitVoiceMode(ts.SessionKey, voiceMode)
		}
	}

	// The binary attachments ComposePrompt prepared (empty when none);
	// Inject's begin-turn path honors attachments only at idle+SourceUser,
	// and backends that don't support structured content blocks silently
	// drop them with a debug log. The agent layer no longer
	// type-asserts AttachmentSender — the capability decision lives in the
	// backend.
	atts := ts.delegatedAttachments

	// Foldable turns (interactive user input, and ask answers as the user's
	// own action) begin as SourceUser (idle here — the in-flight case folded
	// above). System turns and explicitly-queued messages begin as
	// SourceSystem: the backend's exclusive begin rejects with
	// ErrTurnInFlight instead of folding, so the prompt can never steer
	// running work. The session inbox worker is the primary serialisation
	// (system entry points enqueue Inject envelopes); the retry loop below
	// is a backstop for turns the worker can't see — backend-only runs
	// (opencode shadow turns) and nested same-session system turns invoked
	// from a turn's post-phase (compaction_memory, session_end_memory)
	// racing one.
	src := delegator.SourceUser
	if !foldable {
		src = delegator.SourceSystem
	}
	typingAllowed := typingAllowedFor(ts.Ctx, ts.Trigger)
	// A system turn is one no human started: the #2320 definition the typing
	// gate uses. A protected one is any system turn but a work turn (#3120,
	// isWorkTurn): while it runs, user input waits instead of folding
	// (#2591). A work turn (a spawn result, inter-session reply, remind wake
	// or compaction wake) takes folds like a user turn.
	protectedTurn := !typingAllowed && !isWorkTurn(ts)
	var prevSystem, systemMarked bool
	if protectedTurn {
		// The mark clears when the turn completes, so a later run foci did
		// not begin (an adopted autonomous run) is not mistaken for it.
		orig := turnEvents.OnTurnComplete
		turnEvents.OnTurnComplete = func(result *delegator.TurnResult) {
			a.DelegatedManager.SetProtectedTurn(ts.SessionKey, false)
			if orig != nil {
				orig(result)
			}
		}
	}

	t.logger().Debugf("RunInference: Inject(%s, begin-turn) start sk=%s attachments=%d", src, ts.SessionKey, len(atts))
	// Live before the write (#2992): a spawn the model starts at once must
	// find its parent turn. Cleared below if the turn never began.
	a.setLiveTurn(ts.SessionKey, ts.RowID())
	// A system turn refused for pending background work retries below; it
	// stops waiting for that work once it has waited maxPendingHold, the same
	// limit the inbox gate applies (#2792). An inject whose inbox hold
	// already ran out (pendingHoldExpiredRun) is exempt from its first begin.
	pendingWaitStart := time.Now()
	for waited := false; ; waited = true {
		// Drain gate (#2059): a system turn waiting here for an in-flight turn
		// must not begin once shutdown has started, however long it waited.
		if src == delegator.SourceSystem && a.ShuttingDown() {
			err = ErrShuttingDown
			t.logger().Infof("session=%s system turn (trigger=%q) not dispatched: shutting down", ts.SessionKey, ts.Trigger)
			break
		}
		inj := delegator.Inject{
			Source:      src,
			Text:        ts.Prompt,
			Attachments: atts,
			Turn:        turnEvents,
			Refs:        InputRefsFromContext(ts.Ctx),

			PromptSuggestion:         a.wantsPromptSuggestion(typingAllowed, ts.SessionKey),
			PromptSuggestionMaxUsage: a.promptSuggestionMaxUsage(),
		}
		if src == delegator.SourceSystem && !isKeepaliveTrigger(ts.Trigger) &&
			(a.pendingHoldExpiredRun(ts.SessionKey) || time.Since(pendingWaitStart) >= a.pendingHoldLimit()) {
			// Background work has held this turn for maxPendingHold (#2792,
			// Dick: "5 minutes of waiting then delivery anyway"): begin it
			// past the pending-work refusal. The active-turn refusal and the
			// post-run grace still apply, so it never interrupts a turn that
			// is actually running.
			inj.PendingWorkExempt = true
		}
		if src == delegator.SourceSystem && tools.IsSpawnSendRun(ts.Ctx) {
			// A parent's spawn_send resumed this spawn (#3399, Dick
			// 2026-12-16): it runs at once, not after the spawn's own
			// background work, as spawn_send tells the parent. The
			// active-turn refusal and the post-run grace still apply.
			inj.PendingWorkExempt = true
		}
		if src == delegator.SourceSystem && isKeepaliveTrigger(ts.Trigger) {
			// A keepalive's whole purpose is to keep the prompt cache warm
			// (#2233): it may begin while background work is pending, or a
			// two-hour hold would defeat it. The turnActive refusal and the
			// post-run grace still apply inside the backend's exclusive
			// begin — and a keepalive they refuse is skipped below, never
			// retried (ErrKeepaliveSkipped). Identified by trigger, never by
			// prompt text.
			inj.PendingWorkExempt = true
		}
		if r := redeliveryFromContext(ts.Ctx); r != nil {
			inj.ID = r.Input.ID
			inj.Refs = r.Input.Refs
			inj.Attachments = r.Input.Attachments
			inj.Redeliveries = r.Input.Redeliveries
		}
		// The turn's typing permission is set just before its begin, never
		// earlier: a system turn waits here while another turn runs, and must
		// not silence that turn's indicator meanwhile (#2320). A refused begin
		// hands the permission back to the turn still running.
		prevTyping := a.DelegatedManager.SetTypingAllowed(ts.SessionKey, typingAllowed)
		// Likewise the protected-turn mark (#2591): set just before the
		// begin, handed back if the begin is refused or fails.
		prevSystem, systemMarked = a.DelegatedManager.SetProtectedTurn(ts.SessionKey, protectedTurn), true
		err = be.ImmediateInject(ts.Ctx, inj)
		if !errors.Is(err, delegator.ErrTurnInFlight) {
			break
		}
		a.DelegatedManager.SetTypingAllowed(ts.SessionKey, prevTyping)
		a.DelegatedManager.SetProtectedTurn(ts.SessionKey, prevSystem)
		systemMarked = false
		if isKeepaliveTrigger(ts.Trigger) {
			// Never wait on the worker for a keepalive (ErrKeepaliveSkipped).
			t.logger().Infof("session=%s keepalive skipped: a turn is in flight (the cache is already warm)", ts.SessionKey)
			err = ErrKeepaliveSkipped
			break
		}
		// Only SourceSystem returns ErrTurnInFlight: a turn is running and
		// system input must not steer it. Wait for completion, then retry
		// the exclusive begin. The timeout bounds a lost completion signal
		// (WaitForTurn wakes a single waiter per completion) — on timeout the loop
		// simply re-checks via another atomic Inject.
		if !waited {
			t.logger().Infof("session=%s system turn (trigger=%q) waiting for in-flight turn to complete before dispatch", ts.SessionKey, ts.Trigger)
		}
		wctx, cancel := context.WithTimeout(ts.Ctx, systemInjectRetryInterval)
		stopOnShutdown := cancelOnClose(a.shutdown.done(), cancel)
		werr := be.WaitForTurn(wctx)
		stopOnShutdown()
		cancel()
		if werr != nil && ts.Ctx.Err() != nil {
			if voiceMode != nil {
				t.exitVoiceMode(ts.SessionKey, voiceMode)
			}
			return ts.Ctx.Err()
		}
	}
	t.logger().Debugf("RunInference: Inject(%s, begin-turn) done sk=%s err=%v", src, ts.SessionKey, err)
	if err != nil && systemMarked {
		// The begin failed after the mark was set: no completion will clear
		// it, so hand back the previous setting.
		a.DelegatedManager.SetProtectedTurn(ts.SessionKey, prevSystem)
	}
	if err != nil {
		a.clearLiveTurn(ts.SessionKey, ts.RowID())
	}
	if err == nil {
		ts.inputDelivered = true
		a.markTurnDispatched(ts.TurnDetail)
		a.reportDelivery(ts.SessionKey, InputRefsFromContext(ts.Ctx), DeliveryStarted, ts.RowID())
		if typingAllowed {
			a.noteUserInputDelivered(ts.SessionKey)
		}
		// Primary has reached the backend. Signal the inbox so turnActive
		// flips true and any further follow-ups can safely steer via
		// Inject(SourceSteer) instead of racing the primary's write. See
		// WithOnPrimaryWritten / TODO #777.
		OnPrimaryWrittenFromContext(ts.Ctx)()
		// An injection's turn has begun: the messages within the agent
		// queued right behind it fold into it instead of each running a
		// turn of its own (#3120 Q60, foldQueuedInjects).
		a.foldQueuedInjects(ts.SessionKey)
	} else if voiceMode != nil {
		// The turn never began, so CC will never fire OnTurnComplete — the
		// wrapped exit installed above would otherwise never run, leaving
		// the session stuck at low effort. Undo the switch now.
		t.exitVoiceMode(ts.SessionKey, voiceMode)
	}
	return err
}

// exitVoiceMode restores the effort level a matching VoiceModer.EnterVoiceMode
// saved. Uses a fresh background context with its own short timeout rather
// than ts.Ctx: this runs either from the OnTurnComplete callback (which fires
// after the turn's own context may already be done) or from a dispatch-error
// path where the turn never truly began — in both cases ts.Ctx is the wrong
// lifetime to depend on. Mirrors Agent.SetSessionEffort's own fire-and-forget
// live push (internal/agent/session_meta.go).
func (t *DelegatedTransport) exitVoiceMode(sessionKey string, vm delegator.VoiceModer) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := vm.ExitVoiceMode(ctx); err != nil {
		t.logger().Warnf("session=%s voice mode exit failed: %v", sessionKey, err)
	}
}

// buildTurnEvents constructs the per-turn bookkeeping callbacks (nudge hooks +
// OnTurnComplete completion accounting) for a delegated turn. Extracted from
// RunInference so adopted autonomous turns — which CC initiates with no foci
// send — build the IDENTICAL completion path (capture FinalText/Usage/Model,
// pre-answer round handling, thinking log, LogUsage, close CompletionChan).
// Closures capture ts and per-turn counters, so a fresh TurnEvents is built per
// turn. Requires ts.sessionFilePath already set (the OnTurnComplete callback may
// fire inside ensureWatcher, which holds b.mu, so SessionFilePath must be cached
// before the turn begins).
func (t *DelegatedTransport) buildTurnEvents(ts *TurnState, be delegator.Delegator) *delegator.TurnEvents {
	a := t.agent
	bt := t

	// Pre-answer gate state: when PreAnswerNudgeFunc returns a follow-up,
	// the backend re-dispatches the turn for a second round. preAnswerFired
	// flips to true on first return so the second round's call yields "" and
	// breaks the loop. Usage is not stashed here:
	// the backend keeps accumulating across the re-dispatch, so the round-2
	// result already carries the whole turn (#1856).
	var (
		preAnswerFired     bool
		preAnswerFirstText string
	)

	// Session-scoped delivery (SessionEvents) is attached once at backend
	// acquisition (setBackendCallbacks → Agent.AttachDelivery), bound around the
	// session router — not rebuilt here per turn. Rebuilding it from the ctx sink
	// was the #1068 poison. This turn's thinking deltas accumulate into the
	// session buffer AttachDelivery installed; DrainThinking empties it below.
	//
	// Discard any deltas already in that buffer: a between-turns autonomous run
	// streams thinking into the same session-scoped buffer but has no turn of its
	// own to drain it, so without this reset its thinking would be misattributed
	// to this turn's conversation-DB entry.
	a.DrainThinking(ts.SessionKey)

	// This turn's tool calls, counted once from the per-call SessionEvents
	// every backend emits (#2193). Reset here for the same reason as the
	// thinking buffer above; NOT reset between pre-answer rounds, so a
	// re-dispatch keeps accumulating.
	tools := a.resetToolTally(ts.SessionKey)

	// Per-turn bookkeeping callbacks via TurnEvents. These hold per-turn
	// state (preAnswerFired, tools, ts) and may legitimately be nil
	// between turns; the backend tolerates that.
	//
	// Gate the mid-turn callbacks on the backend's declared capabilities
	// (its delegator.Spec). A backend that declares neither gets neither: a
	// capability is declared, never assumed (#2154). Turn-start nudges
	// (every_n_turns, regex) are unaffected — they're prepended to the prompt
	// in InjectNudges.
	spec := a.delegatedSpec()

	var postToolNudgeFunc func(toolName, toolInput string, isError bool) []string
	if spec.Supports(delegator.CapPostToolNudge) {
		postToolNudgeFunc = func(toolName, toolInput string, isError bool) []string {
			if a.Nudger == nil || !nudgesAllowed(ts) {
				return nil
			}
			// The backend has already delivered this tool's OnToolEnd, so the
			// count includes it.
			toolCount := tools.completed()
			// Record before evaluating so tool_pattern rules see this tool
			// in the ring buffer when shouldFire walks the recent events.
			a.Nudger.RecordToolCall(toolName, toolInput)
			reminders := a.Nudger.CheckAfterTools(toolCount, isError)
			if len(reminders) == 0 {
				return nil
			}
			out := make([]string, 0, len(reminders))
			for _, r := range reminders {
				out = append(out, a.wrapStandaloneNudge(r))
			}
			a.logger().Debugf("nudge: injected %d reminder(s) after tool %q (count=%d, err=%v) for session %s",
				len(out), toolName, toolCount, isError, ts.SessionKey)
			return out
		}
	}

	var preAnswerNudgeFunc func(result *delegator.TurnResult) string
	if spec.Supports(delegator.CapPreAnswerNudge) {
		preAnswerNudgeFunc = func(result *delegator.TurnResult) string {
			if preAnswerFired || a.Nudger == nil || !a.Nudger.PreAnswerGate() || !nudgesAllowed(ts) {
				return ""
			}
			toolCount := tools.calls()
			if toolCount < a.Nudger.PreAnswerMinTools() {
				return ""
			}
			reminder := a.Nudger.CheckPreAnswer()
			if reminder == "" {
				return ""
			}
			preAnswerFired = true
			// Keep the round-1 text: the original answer has already streamed
			// to the user (OnText delivered PhaseIntermediate), so the sink
			// treats the round-2 result as the authoritative final text.
			if result != nil {
				preAnswerFirstText = result.Text
			}
			a.logger().Infof("nudge: pre-answer gate fired for session %s (tool_count=%d)",
				ts.SessionKey, toolCount)
			return a.wrapStandaloneNudge(reminder)
		}
	}

	turnEvents := &delegator.TurnEvents{
		TurnID: ts.RowID(),
		// An unattended turn (unattendedTriggers: keepalive, reflection,
		// memory passes, webhook, ...) has nobody to answer a permission ask,
		// so the backend answers it from foci's auto-approve rules instead of
		// prompting (TurnEvents.Unattended; 2026-10-27 incident). Every other
		// turn prompts as before. Trigger labels the backend's log lines.
		// An unattended batch session (foci's own batches; a spawn whose
		// spawner was unattended, #2684) has nobody to answer whatever
		// triggered the turn: codex reads no SkipPermissions, so this is what
		// keeps its asks out of a chat.
		Trigger:            ts.Trigger,
		Unattended:         a.turnUnattended(ts),
		PostToolNudgeFunc:  postToolNudgeFunc,
		PreAnswerNudgeFunc: preAnswerNudgeFunc,
		// Each model call's usage is the evidence that stamps cache warmth
		// (#2509); sawModelUsage tells OnTurnComplete not to stamp again.
		OnModelUsage: func(u delegator.TurnUsage) {
			ts.sawModelUsage.Store(true)
			a.recordCacheEvidence(ts.SessionKey, u.CacheReadInputTokens, u.CacheCreationInputTokens)
			a.DelegatedManager.noteModelInUse(ts.SessionKey, be)
		},
	}
	// The backend books its own calls and names this turn on each of them, so
	// the turn's facts must be in the ledger before the first can complete.
	if spec.LedgerKey != "" {
		a.recordDelegatedTurn(ts, spec, false)
	}
	turnEvents.OnTurnComplete = func(result *delegator.TurnResult) {
		// Guard the whole completion with sync.Once: the delegated backend's
		// normal-result path and its process-exit finalize path can both fire
		// OnTurnComplete for the same turn. Running the body — and the final
		// close(CompletionChan) — at most once makes the loser a no-op instead
		// of a close-of-closed-channel panic that would crash the gateway
		// (P1-8). The first caller wins, so a real result is not clobbered by a
		// late "process exited" finalize.
		ts.completeOnce.Do(func() {
			if result != nil {
				ts.FinalText = result.Text
				ts.FinalNotice = result.Notice // the backend's own notice (#3352)
				ts.FinalModel = result.Model
				// Before CompletionChan closes, so the caller reads it once
				// the turn has returned (#3355).
				recordTurnOutcome(ts.Ctx, result)
				if result.Interrupted != nil {
					err := result.Interrupted
					// The idle reaper closed the backend while this turn
					// waited on an unanswered prompt: its end must not be
					// reported anywhere as a turn (#3149).
					if waited, ok := a.DelegatedManager.takePromptReaped(be); ok {
						err = delegator.PromptReaped(err, waited)
					}
					ts.interrupted.Store(&err)
				}
				if result.Usage != nil {
					ts.FinalUsage = &provider.Usage{
						InputTokens:              result.Usage.InputTokens,
						OutputTokens:             result.Usage.OutputTokens,
						CacheCreationInputTokens: result.Usage.CacheCreationInputTokens,
						CacheReadInputTokens:     result.Usage.CacheReadInputTokens,
					}
					// Fallback evidence for a backend that reported no
					// per-call usage (#2509).
					if !ts.sawModelUsage.Load() {
						a.recordCacheEvidence(ts.SessionKey, result.Usage.CacheReadInputTokens, result.Usage.CacheCreationInputTokens)
						if *ts.FinalUsage != (provider.Usage{}) { // a turn with no usage called no model
							a.DelegatedManager.noteModelInUse(ts.SessionKey, be)
						}
					}
				}
			}
			// If the model chose to echo the sentinel the API path uses to
			// mean "my original answer stands", replace the final text with
			// the round-1 answer so the platform delivery reflects the
			// user-visible intent. Otherwise the round-2 revised answer wins.
			if preAnswerFirstText != "" && strings.TrimSpace(ts.FinalText) == NoResponseSentinel {
				ts.FinalText = preAnswerFirstText
			}
			// The notice names the end of FinalText; a replaced text no
			// longer ends with it.
			if !strings.HasSuffix(ts.FinalText, ts.FinalNotice) {
				ts.FinalNotice = ""
			}
			a.noteTurnReply(ts.SessionKey, ts.FinalText)
			// Log accumulated thinking to conversation DB.
			if thinking := a.DrainThinking(ts.SessionKey); thinking != "" {
				a.logConversationThinking(ts, thinking)
			}
			bt.LogUsage(ts)
			// Set conversation alias from backend-generated thread name
			// (e.g. Codex auto-names threads). Overwrites a prior auto-set
			// alias but never a user-set one (tracked via alias_auto flag).
			if result != nil && result.ThreadName != "" && a.SessionIndex != nil && ts.ConvChatID != 0 {
				platform := a.SessionIndex.PlatformForChat(a.AgentID, ts.ConvChatID)
				if platform != "" {
					existing, _ := a.SessionIndex.GetChatMetadata(a.AgentID, platform, ts.ConvChatID, "alias")
					isAuto, _ := a.SessionIndex.GetChatMetadata(a.AgentID, platform, ts.ConvChatID, "alias_auto")
					if existing == "" || isAuto == "1" {
						if err := a.SessionIndex.SetChatAliasUnique(a.AgentID, platform, ts.ConvChatID, result.ThreadName); err == nil {
							if e := a.SessionIndex.SetChatMetadata(a.AgentID, platform, ts.ConvChatID, "alias_auto", "1"); e != nil {
								a.logger().Debugf("auto-alias: set alias_auto flag: %v", e)
							}
							a.logger().Infof("auto-alias: set %s chat %d → %q", platform, ts.ConvChatID, result.ThreadName)
							if a.onAliasChanged != nil {
								a.onAliasChanged(a.AgentID, platform, ts.ConvChatID)
							}
							// The backend (e.g. Codex) never resets its cached
							// auto-generated name on its own — without this, the
							// two reads + write above re-run every subsequent
							// turn even though the alias is already set. Tell it
							// the name has been durably applied.
							if tnc, ok := delegator.As[delegator.ThreadNameConsumer](be); ok {
								tnc.ConsumeThreadName()
							}
						} else {
							// Previously swallowed with no log at all: a unique-alias
							// collision (or any other write failure) silently retried
							// (and re-failed) this same read+write path every turn
							// forever, with no visibility. threadName is left
							// un-consumed so it keeps retrying — a transient failure
							// can still succeed on a later turn — but it's now at
							// least visible.
							a.logger().Debugf("auto-alias: SetChatAliasUnique failed for %s chat %d alias %q: %v",
								platform, ts.ConvChatID, result.ThreadName, err)
						}
					}
				}
			}
			close(ts.CompletionChan)
		})
	}
	return turnEvents
}

// --- Phase 4: Post-turn ---

// LogConversationSent is a no-op — the delegated path logs each intermediate
// text individually in the OnText callback. The shared implementation would
// log a single concatenated blob of all text from the turn, which is both
// redundant and incorrect (it concatenates separate messages into one row).
func (t *DelegatedTransport) LogConversationSent(ts *TurnState) {}

// SaveSession is a no-op — CC owns its session file.
func (t *DelegatedTransport) SaveSession(ts *TurnState) error { return nil }

// UpdateSessionMeta updates per-session token tracking from the
// JSONL-extracted usage. Cost calculation is not available for delegated
// turns (no logAPIResponse), so prevCost stays zero.
func (t *DelegatedTransport) UpdateSessionMeta(ts *TurnState) {
	if ts.SessionMeta == nil || ts.FinalUsage == nil {
		return
	}
	a := t.agent
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	ts.SessionMeta.prevInput = ts.FinalUsage.InputTokens
	ts.SessionMeta.prevOutput = ts.FinalUsage.OutputTokens
	ts.SessionMeta.prevCacheRead = ts.FinalUsage.CacheReadInputTokens
	ts.SessionMeta.prevCacheWrite = ts.FinalUsage.CacheCreationInputTokens

	// Record the actual model reported by the backend so that
	// SessionContextLimit uses the real context window. A turn loaded before the
	// latest SetSessionModel reports a model older than that choice, so it does
	// not record it, wherever its end lands relative to the switch (#2914). The
	// next turn was loaded after the choice, so it resolves the alias to its
	// full name (e.g. "sonnet" → "claude-sonnet-4-5-...").
	// CC's "<synthetic>" sentinel (a result served without an API call — error
	// turns, no-op replies) must never become the session's live model: branches
	// launch on the root's live model, so recording it locks the session into
	// `--model <synthetic>` → CC model error → another synthetic result,
	// self-perpetuating (broke keepalive overnight 2026-07-13).
	if ts.FinalModel != "" && ts.FinalModel != SyntheticModel && ts.SessionMeta.modelGen == ts.modelGenAtLoad {
		ts.SessionMeta.reportedModel = ts.FinalModel
	}
}

// LogUsage closes a delegated turn in the cost ledger. Every delegated backend
// books its own calls there as each one's usage is final (#2111 P2,
// Spec.LedgerKey), so the turn records only its end, and FinalCost (the
// sink header's figure) is the ledger's price of the turn.
//
// Self-invoked from the post-turn path after FinalUsage is populated.
func (t *DelegatedTransport) LogUsage(ts *TurnState) {
	if ts.FinalUsage == nil {
		return
	}
	spec := t.agent.delegatedSpec()
	if spec.LedgerKey == "" {
		t.agent.logger().Errorf("session=%s backend %T declares no Spec.LedgerKey: this turn's spend is not recorded",
			ts.SessionKey, ts.Backend)
		return
	}
	t.agent.closeLedgerTurn(ts, spec)
}

// closeLedgerTurn ends a turn of a backend that books its own calls: every
// call it made is already in the ledger, so the turn records only its end, and
// FinalCost (the sink header's figure) is the ledger's price of the whole turn.
func (a *Agent) closeLedgerTurn(ts *TurnState, spec delegator.Spec) {
	a.recordDelegatedTurn(ts, spec, true)
	u := ts.FinalUsage
	var unpriced int
	if l := accounting.Live(); l != nil && ts.RowID() != "" {
		cost, n, err := l.TurnCost(ts.RowID())
		if err != nil {
			a.logger().Errorf("session=%s turn cost: %v", ts.SessionKey, err)
		}
		ts.FinalCost, unpriced = cost, n
	}
	a.logger().Infof("session=%s model=%s input=%d output=%d cache_read=%d cache_write=%d cost=$%.4f unpriced_calls=%d (delegated, last-call size; cost is the ledger's turn total)",
		ts.SessionKey, ts.FinalModel, u.InputTokens, u.OutputTokens,
		u.CacheReadInputTokens, u.CacheCreationInputTokens, ts.FinalCost, unpriced)
}

// recordDelegatedTurn records a delegated turn's facts in the ledger: at its
// start (before any call can name it), and at its end. A backend whose spend
// can outlive the turn (Claude Code's background subagents,
// Spec.ClosesTurnActivity) closes the turn's activity itself when that
// spend stops; for any other the activity closes with the turn. That holds
// for opencode, whose subagents finish inside the turn that spawned them. A
// codex child can outlive its turn: its later calls still book on the
// spawning turn, but after activity_closed_at, so turn_costs.still_running
// reads false early for such a turn (codex is disabled; closing on the child's
// end is left for its re-enable).
func (a *Agent) recordDelegatedTurn(ts *TurnState, spec delegator.Spec, end bool) {
	t := a.ledgerTurn(ts)
	if t.TurnID == "" {
		return
	}
	t.Backend = spec.LedgerKey
	if end {
		now := time.Now()
		model := ts.FinalModel
		if model == "" {
			model = ts.TurnModel
		}
		t.EndedAt, t.StopReason, t.FinalModel = now, "end_turn", model
		if !spec.ClosesTurnActivity {
			t.ActivityClosedAt = now
		}
	}
	if err := accounting.RecordTurn(t); err != nil {
		a.logger().Errorf("session=%s record turn: %v", ts.SessionKey, err)
	}
}

// RunCompaction checks whether context compaction is needed and dispatches
// to the shared runDelegatedCompact primitive when the standard threshold
// (e.g. 80% of context window) is hit. The watcher's TurnUsage provides the
// token counts; the context window comes from model metadata.
func (t *DelegatedTransport) RunCompaction(ts *TurnState) {
	a := t.agent
	if ts.FinalUsage == nil {
		return
	}
	// The pre-compaction reflection's own turn never compacts: it runs just
	// before a compaction that is already under way (nested inside its
	// post-turn phase, or queued by /compact), and compacting from inside it
	// would compact twice and fire the reflection again, recursively (#3088).
	if ts.Trigger == compactionMemoryTrigger {
		a.logger().Debugf("session=%s post-turn compaction skipped: this is the pre-compaction reflection's turn", ts.SessionKey)
		return
	}
	// Compaction acts on the backend that ran this turn. If that backend is
	// gone (an abandoned batch is reset while its turn finishes; a /reset; a
	// crash), there is nothing to compact and no memory to form for it. The
	// threshold is re-evaluated after the next turn of a live session, so
	// this defers rather than loses a real compaction (#2705).
	if a.DelegatedManager != nil && !a.DelegatedManager.IsLiveBackend(ts.SessionKey, ts.Backend) {
		a.logger().Infof("session=%s post-turn compaction skipped: the turn's backend is closed", ts.SessionKey)
		return
	}
	// The agent asked for this compaction during the turn (#3040): it runs
	// now, whatever the threshold, and also while background work runs.
	if a.runRequestedCompaction(ts) {
		return
	}
	if a.Compactor == nil {
		return
	}

	// Last-cycle context size, NOT turn-total: FinalUsage's input/cache are
	// the final cycle's fill (latest-wins across every cycle of the turn,
	// pre-answer re-dispatch included). Per-cycle sums live in
	// FinalUsage.Turn and are for pricing only — summing cumulative
	// cache_read across cycles would double-count the same context here.
	totalTokens := ts.FinalUsage.InputTokens + ts.FinalUsage.CacheReadInputTokens + ts.FinalUsage.CacheCreationInputTokens

	// Lazily learn the real context window from the backend if we don't have
	// it yet. Backends that implement ContextWindowQuerier (CC's
	// get_context_usage; opencode's /config/providers lookup) report the true
	// window; without it we'd fall back to modelinfo's generic 200k, which is
	// wrong by up to 5× for non-Anthropic models (e.g. glm-5.2 = 1M) and fires
	// compaction far too early. Guarded so it runs at most once per session,
	// and not at all while a window stored for the account and model is fresh
	// (#3540), and uses a fresh context — ts.Ctx may be
	// cancelled by the time the post-turn hook runs.
	if !a.SessionContextLimitKnown(ts.SessionKey) {
		a.refreshContextFromBackendAfter(context.Background(), ts.SessionKey, a.turnEndQueryExcuse(ts))
	}

	ctxLimit := a.SessionContextLimit(ts.SessionKey)
	if ctxLimit <= 0 {
		return
	}

	// Delegated transport has no messages slice — use usage-only check.
	threshold := a.compactionThreshold(ts.SessionKey, ctxLimit)
	if totalTokens <= threshold {
		return
	}
	a.logger().Infof("session=%s hit threshold: %d/%d tokens (%d%%, delegated)",
		ts.SessionKey, totalTokens, ctxLimit, int(float64(totalTokens)/float64(ctxLimit)*100))
	// A background spawn does not compact at a turn's end: its next turn decides at its start (#3316, #3333).
	if a.skipPostTurnSpawnCompaction(ts.SessionKey, totalTokens, threshold) {
		return
	}

	// Defer compaction while background work is in flight. Compaction sends CC's
	// /compact, which rewrites the transcript and restarts the context — running
	// it while an Agent-tool subagent (or a run_in_background Bash, or the
	// autonomous run its completion triggers) is still active would sever that
	// work from the session it reports back into. backendAwaitingAutonomousRun is
	// true from a subagent spawn through the resulting autonomous run's grace
	// window (spec §4), so this holds across the whole background-work lifetime.
	// The threshold check re-fires every turn, so compaction simply runs on the
	// next turn once the work has drained — deferred, not skipped. Placed before
	// memory formation so a deferred compaction doesn't prematurely form memory.
	if a.backendAwaitingAutonomousRun(ts.SessionKey) {
		a.logger().Infof("session=%s compaction deferred: background work (subagent/autonomous run) in flight (delegated)", ts.SessionKey)
		return
	}

	if a.SessionNoCompact(ts.SessionKey) {
		percent := int(float64(totalTokens) / float64(ctxLimit) * 100)
		a.logger().Infof("session=%s context at %d%% capacity for no_compact session (delegated)", ts.SessionKey, percent)
		return
	}

	// Memory formation before the window shrinks. This is the post-turn
	// phase of the session's own turn, so the hook may run a nested turn on
	// the session directly (InSessionTurn); it returns once that pass ends,
	// and only then does /compact go out (#3088). ts.Ctx may be cancelled by
	// now: keep its values, drop the cancellation.
	hookCtx := context.Background()
	if ts.Ctx != nil {
		hookCtx = context.WithoutCancel(ts.Ctx)
	}
	for _, fn := range a.CompactionMemoryFunc {
		fn(WithInSessionTurn(hookCtx), ts.SessionKey)
	}

	// Background — not ts.Ctx which may be cancelled (post-turn runs after
	// processAgentMessage returns and the turn context is done).
	if err := a.runDelegatedCompact(context.Background(), ts.Backend, ts.SessionKey, false); err != nil {
		if errors.Is(err, delegator.ErrCompactionNoBoundary) {
			// Backend declined (too few messages) — a benign no-op, not a
			// failure. Nothing changed, so skip the post-compact cache reset.
			a.logger().Debugf("session=%s auto-compaction declined by backend (no boundary)", ts.SessionKey)
			return
		}
		if errors.Is(err, delegator.ErrCompactionStopped) {
			// /stop ended it: not a failure (#3172). The threshold check
			// runs again after the next turn, as today.
			a.logger().Infof("session=%s auto-compaction stopped: %v", ts.SessionKey, err)
			return
		}
		a.logger().Warnf("session=%s delegated compaction failed: %v", ts.SessionKey, err)
		return
	}

	// Turn-specific post-compact state: per-turn session meta caches are
	// stale now that CC has rewritten the transcript.
	if ts.SessionMeta != nil {
		a.resetAfterCompaction(ts.SessionMeta)
	}
}
