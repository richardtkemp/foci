package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
	"foci/internal/provider"
	"foci/internal/tools"
	"foci/shared/prompts"
)

// delegatedCompactTimeout bounds runDelegatedCompact's wait for a delegated
// backend to finish compacting. It is a hang guard, not an expected duration:
// a codex compaction of a 379k-token context took 5m18s (work Mac,
// 2026-11-07), so the earlier 5-minute budget reported real successes as
// failures (#2947).
const delegatedCompactTimeout = 20 * time.Minute

// markCompacting / clearCompacting / IsCompacting latch whether a compaction
// is in flight for a session, so /status can show "compacting" instead of
// "idle" (#725). The stored deadline is a self-heal backstop: if a compaction
// errors between mark and clear (so the defer-clear is skipped only on a
// panic that unwinds past it), the latch expires rather than wedging forever.
func (a *Agent) markCompacting(sessionKey string) {
	a.compacting.Store(sessionKey, time.Now().Add(delegatedCompactTimeout))
}

func (a *Agent) clearCompacting(sessionKey string) {
	a.compacting.Delete(sessionKey)
}

// IsCompacting reports whether a compaction is currently in flight for the
// session. Expired latches self-heal on read.
func (a *Agent) IsCompacting(sessionKey string) bool {
	v, ok := a.compacting.Load(sessionKey)
	if !ok {
		return false
	}
	if time.Now().After(v.(time.Time)) {
		a.compacting.Delete(sessionKey)
		return false
	}
	return true
}

// CompactResult holds the outcome of a compaction operation.
type CompactResult struct {
	OldMessageCount int
	Summary         string
}

// doCompact executes the core compaction sequence: resolve prompts, resolve
// call site, run Compactor.Compact (which archives the old content in place),
// fire hooks.
//
// Callers are responsible for pre-compaction actions (threshold checks,
// memory formation) and post-compaction cleanup (bootstrap reload, cache
// invalidation) since those differ between auto-compaction and manual compaction.
func (a *Agent) doCompact(ctx context.Context, sessionKey string, system []provider.SystemBlock, oldCount int, dryRun bool) (CompactResult, error) {
	if !dryRun {
		a.markCompacting(sessionKey)
		defer a.clearCompacting(sessionKey)
	}
	if dryRun {
		a.compactionStarted(sessionKey, "⏳ Running compaction dry-run...")
	} else {
		a.compactionStarted(sessionKey, "⏳ Compacting context...")
	}

	summaryPrompt := a.compactionSummaryPrompt()
	handoffMsg := a.compactionHandoffMsg()
	if handoffMsg == "" {
		handoffMsg = prompts.ResolvePrompt("", "compaction-handoff.md", prompts.CompactionHandoff(), a.PromptSearchDirs...)
	}

	compactClient, compactModel, compactFormat := a.ResolveCallSite(config.CallCompaction, sessionKey)
	summary, err := a.Compactor.Compact(ctx, compactClient, sessionKey, compactModel, compactFormat, system, summaryPrompt, handoffMsg, dryRun)
	if err != nil {
		// The ⏳ is already out: resolve it, or the chat shows "in progress"
		// forever (#2947). Dry-run too: it sent its own ⏳.
		label := "Compaction"
		if dryRun {
			label = "Compaction dry-run"
		}
		a.resolveCompactionNotice(sessionKey, fmt.Sprintf("❌ %s failed: %v", label, err))
		return CompactResult{OldMessageCount: oldCount}, &CompactionNoticeShownError{Err: fmt.Errorf("compaction failed: %w", err)}
	}

	result := CompactResult{OldMessageCount: oldCount, Summary: summary}

	if dryRun {
		if summary != "" {
			a.compactionDebug(sessionKey, summary)
		}
		a.compactionNotify(sessionKey, fmt.Sprintf("✅ Dry-run complete — %d messages would be summarised. Summary sent.", oldCount), summary)
	} else {
		accounting.NoteCacheReset(sessionKey) // a new conversation: its next call is no bust (#2930)
		a.noteJITCompaction(sessionKey)
		a.compactionNotify(sessionKey, fmt.Sprintf("✅ Context compacted — %d messages summarised.", oldCount), summary)
		if summary != "" {
			a.compactionDebug(sessionKey, summary)
		}
	}

	return result, nil
}

// runDelegatedCompact sends "/compact $instructions" to a delegated backend
// and waits for the compact_boundary signal. Fires start and notify hooks,
// reloads nudge rules. Shared by manual /compact (CompactSession) and the
// auto-compaction path (DelegatedTransport.RunCompaction). Callers own their
// own pre/post work (memory formation, threshold checks, session meta cleanup).
//
// The input ctx is wrapped with delegatedCompactTimeout. Auto-compaction
// passes context.Background because the turn context is already cancelled;
// manual compaction passes the user command context so /stop can interrupt.
//
// force ("/compact force") makes the post-compaction reload bounce restart CC
// at once even while background subagents run (killing them); otherwise the
// bounce waits for that work to finish (#1539).
func (a *Agent) runDelegatedCompact(ctx context.Context, be delegator.Delegator, sessionKey string, force bool) error {
	summaryPrompt := a.compactionSummaryPrompt()
	if summaryPrompt == "" {
		return fmt.Errorf("compaction summary prompt is empty")
	}

	// Latch compaction-in-flight for /status; cleared on every return path
	// (success, error, timeout). The defer is the load-bearing clear — the
	// deadline stored by markCompacting is only a backstop (#725).
	a.markCompacting(sessionKey)
	defer a.clearCompacting(sessionKey)

	cctx, cancel := context.WithTimeout(ctx, delegatedCompactTimeout)
	defer cancel()
	// /stop ends this wait through CancelSession, whatever ctx the caller
	// passed: the auto path passes context.Background, which nothing else
	// can cancel (#3172).
	cctx, run := a.registerCompactionRun(cctx, sessionKey)
	defer a.unregisterCompactionRun(sessionKey, run)

	// Arm waiters before sending so stream events are never missed.
	if cw, ok := delegator.As[delegator.CompactionWaiter](be); ok {
		cw.ArmCompactionWait()
	}
	if csw, ok := delegator.As[delegator.CompactionStartWaiter](be); ok {
		csw.ArmCompactionStartWait()
	}

	if err := be.ImmediateInject(cctx, delegator.Inject{
		Source: delegator.SourceCompact,
		Text:   fmt.Sprintf("/compact %s", summaryPrompt),
	}); err != nil {
		// opencode compacts inside this call (a synchronous /summarize), so
		// a /stop lands here. No ⏳ is out yet: nothing to resolve.
		if run.stopped(cctx) {
			a.logger().Infof("session=%s delegated compaction stopped before it started: %v", sessionKey, err)
			return fmt.Errorf("send /compact: %w", delegator.ErrCompactionStopped)
		}
		return fmt.Errorf("send /compact: %w", err)
	}

	// Wait for CC to confirm compaction is underway before notifying the user.
	// This prevents the ⏳ from racing ahead of buffered content messages.
	// Timeout/error here is non-fatal: send the notification anyway and
	// continue waiting for completion below.
	if csw, ok := delegator.As[delegator.CompactionStartWaiter](be); ok {
		_ = csw.WaitForCompactionStart(cctx)
	}
	a.compactionStarted(sessionKey, "⏳ Compacting context...")

	var waitErr error
	if cw, ok := delegator.As[delegator.CompactionWaiter](be); ok {
		waitErr = cw.WaitForCompaction(cctx)
	} else {
		waitErr = be.WaitForTurn(cctx)
	}
	if waitErr != nil && (errors.Is(waitErr, delegator.ErrCompactionStopped) || run.stopped(cctx)) {
		// Stopped, by the backend's report or by /stop ending the wait: not
		// a timeout and not a failure (#3172). Checked before the decline:
		// an interrupted compaction can read as one (CC goes idle without a
		// boundary). The threshold check runs again after the next turn, as
		// for any compaction that did not run.
		a.logger().Infof("session=%s delegated compaction stopped: %v", sessionKey, waitErr)
		a.resolveCompactionNotice(sessionKey, compactionStoppedNotice(waitErr))
		return &CompactionNoticeShownError{Err: fmt.Errorf("wait for compaction: %w", delegator.ErrCompactionStopped)}
	}
	if errors.Is(waitErr, delegator.ErrCompactionNoBoundary) {
		// The backend declined to compact (e.g. too few messages). Benign
		// no-op: the /compact run already finished, so return promptly (the
		// deferred clearCompacting unblocks the held inbox — #1267) and skip
		// the "compacted" notification and the session bounce, since nothing
		// changed. Callers distinguish this via errors.Is.
		a.logger().Debugf("session=%s delegated compaction declined by backend (no boundary)", sessionKey)
		a.resolveCompactionNotice(sessionKey, "ℹ️ Nothing to compact — session too short.")
		return &CompactionNoticeShownError{Err: delegator.ErrCompactionNoBoundary}
	}
	if waitErr != nil {
		// The ⏳ notice is already out: resolve it, or the chat shows
		// "in progress" forever (#2947).
		a.resolveCompactionNotice(sessionKey, compactionWaitFailedNotice(waitErr))
		return &CompactionNoticeShownError{Err: fmt.Errorf("wait for compaction: %w", waitErr)}
	}
	// The conversation is a new one now: its next call reads only what the
	// summary shares with the old prefix, which is no bust (#2930).
	accounting.NoteCacheReset(sessionKey)
	a.noteJITCompaction(sessionKey)
	// From here every launch uses the model name, also after a gateway
	// restart that comes before the next turn (#3508).
	a.DelegatedManager.followModelName(sessionKey)

	// The backend compacted internally; recover its summary where it can so
	// the notice gets a tappable summary chit (#1390). A missing summary only
	// costs the chit, never the notice.
	var summary string
	if cs, ok := delegator.As[delegator.CompactionSummarizer](be); ok {
		s, err := cs.CompactionSummary(cctx)
		if err != nil {
			a.logger().Warnf("session=%s delegated compaction summary unavailable: %v", sessionKey, err)
		}
		summary = s
	}
	a.compactionNotify(sessionKey, "✅ Context compacted (delegated).", summary)

	if a.NudgeReloadFunc != nil {
		a.NudgeReloadFunc()
	}

	// #828 Part B: bounce the CC session (close, keep resume ID) so the next
	// message respawns with --resume — rebuilding the system prompt from disk
	// via StartOptions.SystemPromptFunc while resuming the now-compacted
	// conversation, so character/skill edits reload. Per-agent gated
	// (reload_on_compact, default on). The SystemPromptFunc closure re-reads
	// Bootstrap itself, so no Bootstrap.Reload() is needed here.
	// Bounce only when the on-disk system prompt actually changed (character
	// edits or a skill added/removed); an unchanged prompt means the running
	// session is already current, so the restart would interrupt the flow for
	// nothing. The resume nudge is gated on an actual bounce: with no restart
	// there is no interruption to recover from (pre-#828 compaction is seamless).
	// The restart kills background subagents running inside CC, so unless
	// forced it is deferred until they finish (#1539); a deferred bounce
	// returns false here and sends no nudge (the session is idle by then).
	bounced := a.reloadOnCompact() && a.DelegatedManager != nil && a.DelegatedManager.BounceAfterCompaction(sessionKey, force)
	// A process that stays goes to the model its name means now (#3508),
	// without a restart; one whose restart is deferred goes there meanwhile.
	bounced = a.followNamedModelAfterCompaction(ctx, sessionKey, bounced) || bounced
	if bounced {
		a.maybeInjectCompactionResume(ctx, sessionKey)
	}
	return nil
}

// CompactionNoticeShownError marks a compaction error whose outcome the chat
// has already been told: the ⏳ notice was edited to ❌ or "nothing to
// compact" through CompactionNotifyFunc. /compact uses it to drop its own
// reply where that notice shows, so the user sees one message, not two
// (#2891, #2947). It unwraps to the underlying error, so errors.Is checks
// such as delegator.ErrCompactionNoBoundary still match.
type CompactionNoticeShownError struct {
	Err error
}

func (e *CompactionNoticeShownError) Error() string { return e.Err.Error() }
func (e *CompactionNoticeShownError) Unwrap() error { return e.Err }

// CompactionNoticeShown reports whether err is (or wraps) a
// CompactionNoticeShownError.
func CompactionNoticeShown(err error) bool {
	var shown *CompactionNoticeShownError
	return errors.As(err, &shown)
}

// resolveCompactionNotice edits the ⏳ "Compacting context..." notice to msg
// through the notify hooks, for an outcome that is not "compacted". It is
// called only after the ⏳ was sent, so it never posts a stray message for a
// compaction that was never shown as started.
func (a *Agent) resolveCompactionNotice(sessionKey, msg string) {
	a.compactionNotify(sessionKey, msg, "")
}

// compactionWaitFailedNotice is the ❌ text for a failed wait. On a timeout or
// a cancel foci only stopped waiting: the backend may still finish the
// compaction (#2947 saw codex finish 18s after foci gave up), so the text says
// so rather than claiming the compaction failed.
func compactionWaitFailedNotice(err error) string {
	var failed *delegator.CompactionFailedError
	switch {
	case errors.As(err, &failed):
		// The backend tried and failed (#3281): say so, in its words.
		if failed.Reason == "" {
			return "❌ Compaction failed; the backend gave no reason."
		}
		return "❌ Compaction failed: " + failed.Reason
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Sprintf("❌ Compaction did not finish within %s; foci stopped waiting. The backend may still complete it.", delegatedCompactTimeout)
	case errors.Is(err, context.Canceled):
		return "❌ Compaction cancelled; foci stopped waiting. The backend may still complete it."
	default:
		return fmt.Sprintf("❌ Compaction failed: %v", err)
	}
}

// compactionStoppedNotice is the ⏹️ text for a stopped compaction. When the
// backend itself reported the compaction turn interrupted, the context is
// known to be unchanged; when only foci's wait ended, the backend may still
// finish, so the text claims no more than that.
func compactionStoppedNotice(err error) string {
	if errors.Is(err, delegator.ErrCompactionStopped) {
		return "⏹️ Compaction stopped. The context was not compacted."
	}
	return "⏹️ Compaction stopped; foci stopped waiting. The backend may still complete it."
}

// errCompactionStopRequested is the cancel cause /stop gives a compaction
// wait (CancelSession → stopCompaction).
var errCompactionStopRequested = errors.New("compaction stopped by /stop")

// compactionRun is one delegated compaction's wait, registered so /stop can
// end it (#3172).
type compactionRun struct {
	cancel context.CancelCauseFunc
	// stopping is set by MarkCompactionStopping before /stop interrupts the
	// backend. A backend can settle the wait in the gap before CancelSession
	// cancels it (CC goes idle without a boundary), and that outcome is a
	// stop, not a decline.
	stopping atomic.Bool
}

// stopped reports whether /stop asked to end this compaction.
func (r *compactionRun) stopped(ctx context.Context) bool {
	return r.stopping.Load() || errors.Is(context.Cause(ctx), errCompactionStopRequested)
}

func (a *Agent) registerCompactionRun(ctx context.Context, sessionKey string) (context.Context, *compactionRun) {
	cctx, cancel := context.WithCancelCause(ctx)
	run := &compactionRun{cancel: cancel}
	a.compactRuns.Store(sessionKey, run)
	return cctx, run
}

func (a *Agent) unregisterCompactionRun(sessionKey string, run *compactionRun) {
	a.compactRuns.CompareAndDelete(sessionKey, run)
	run.cancel(nil)
}

// MarkCompactionStopping records that /stop is about to interrupt sk's
// backend, so whatever the in-flight compaction wait then reads is reported
// as a stop. It does not end the wait: CancelSession does, after the
// backend has been told to stop. Reports whether a compaction was waiting.
func (a *Agent) MarkCompactionStopping(sk string) bool {
	v, ok := a.compactRuns.Load(sk)
	if !ok {
		return false
	}
	v.(*compactionRun).stopping.Store(true)
	return true
}

// stopCompaction ends sk's in-flight compaction wait, if any, so the
// session's held input is released at once (#3172). Reports whether one was
// waiting.
func (a *Agent) stopCompaction(sk string) bool {
	v, ok := a.compactRuns.Load(sk)
	if !ok {
		return false
	}
	run := v.(*compactionRun)
	run.stopping.Store(true)
	run.cancel(errCompactionStopRequested)
	a.logger().Infof("session=%s /stop ended the compaction wait", sk)
	return true
}

// compactionResumePrompt is the self-injected nudge sent after a compaction
// bounce (#845). The bounce closes the CC session (keeping the resume ID) so
// the next message respawns it — but a mid-task flow has no next message and
// would silently stall. This synthesises one: the agent resumes if it was
// mid-task, or emits the no-response sentinel if it was idle.
const compactionResumePrompt = "[system: your context was just compacted and your CC session restarted, interrupting any work in progress. If you were in the middle of a task when this happened, resume it now from where you left off. If you were NOT mid-task (idle, or the previous turn fully completed), reply with " + NoResponseSentinel + " and nothing else — do not narrate this message.]"

// compactionResumePromptToolFirst is compactionResumePrompt for a backend whose
// Spec sets PostCompactNeedsToolCall (Claude Code, #3093). This nudge is the
// first request after the compaction. If its reply is text only, no later
// request (the next real turn, a keepalive fork) can read the cache entry it
// wrote, and each one rewrites ~50k tokens (#3086). A reply with a tool call
// keeps the entry readable, so the idle branch makes one trivial, always
// auto-approved tool call before the sentinel.
const compactionResumePromptToolFirst = "[system: your context was just compacted and your CC session restarted, interrupting any work in progress. If you were in the middle of a task when this happened, resume it now from where you left off. If you were NOT mid-task (idle, or the previous turn fully completed), first run `foci_whoami` with the Bash tool (one call, ignore its output; it keeps the prompt cache readable), then reply with " + NoResponseSentinel + " and nothing else — do not narrate this message, and write no text before the tool call.]"

// compactionResumeText picks the resume nudge for this agent's backend.
func (a *Agent) compactionResumeText() string {
	if a.DelegatedManager != nil && a.DelegatedManager.Spec.PostCompactNeedsToolCall {
		return compactionResumePromptToolFirst
	}
	return compactionResumePrompt
}

// maybeInjectCompactionResume self-injects the resume nudge after a compaction
// bounce so an interrupted flow continues autonomously (#845). It is suppressed
// when:
//   - async self-injection is unavailable (AsyncNotifier nil), or
//   - the user already queued a follow-up message — that message will respawn
//     CC and drive continuation with the user's actual intent, so our generic
//     nudge would be redundant (and could race a second turn), or
//   - the compaction is a compact_session request with a wake message
//     (#3041): that wake is the next turn and says what to do, or
//   - the session is a background spawn's branch (#3143): its spawner owns
//     how the spawn goes on (a usage hold's lift resumes it or ends it), and
//     a nudge would start a run on the branch that nobody asked for.
//
// Runs from the post-turn worker goroutine (auto-compaction) or the command
// handler (manual /compact); both serialise with the inbox check below.
func (a *Agent) maybeInjectCompactionResume(ctx context.Context, sessionKey string) {
	if a.AsyncNotifier == nil {
		return
	}
	if compactionWakeFollows(ctx) {
		// The compact_session request's own wake follows and restarts the
		// agent (#3041); a nudge as well would run a second turn.
		a.logger().Debugf("session=%s skip compaction-resume nudge: the request's wake follows", sessionKey)
		return
	}
	if a.InboxHasPendingInput(sessionKey) {
		a.logger().Debugf("session=%s skip compaction-resume nudge: user input already queued", sessionKey)
		return
	}
	if sp, ok := tools.SpawnOfSession(sessionKey); ok && !sp.Direct {
		a.logger().Infof("session=%s skip compaction-resume nudge: a background spawn's branch (spawn %s); its spawner resumes it", sessionKey, sp.ID)
		return
	}
	a.AsyncNotifier.InjectToAgent(sessionKey, a.compactionResumeText(), "", "compaction-resume")
}

// maybeCompact checks whether context compaction is needed and performs it.
// Triggers: (1) main threshold, (2) user /compact. It reports whether it ran one.
func (a *Agent) maybeCompact(ctx context.Context, sessionKey string, messages []provider.Message, system []provider.SystemBlock, usage *provider.Usage, sm *sessionMeta) bool {
	if a.Compactor == nil {
		return false
	}

	totalTokens := usage.InputTokens + usage.CacheReadInputTokens + usage.CacheCreationInputTokens
	ctxLimit := a.SessionContextLimit(sessionKey)

	if isSpawnSession(sessionKey) {
		// A background spawn's own curve (#3316).
		if totalTokens <= a.compactionThreshold(sessionKey, ctxLimit) {
			return false
		}
	} else if !a.Compactor.ShouldCompactWithLimit(sessionKey, messages, usage, ctxLimit) {
		return false
	}

	if a.SessionNoCompact(sessionKey) {
		percent := int(float64(totalTokens) / float64(ctxLimit) * 100)
		a.logger().Infof("session=%s context at %d%% capacity for no_compact session", sessionKey, percent)
		return false
	}
	// A background spawn does not compact at a turn's end: its next turn decides at its start (#3316, #3333).
	if a.skipPostTurnSpawnCompaction(sessionKey, totalTokens, a.compactionThreshold(sessionKey, ctxLimit)) {
		return false
	}

	for _, fn := range a.CompactionMemoryFunc {
		fn(WithInSessionTurn(ctx), sessionKey)
	}

	oldCount := len(messages)
	if _, err := a.doCompact(ctx, sessionKey, system, oldCount, false); err != nil {
		a.logger().Errorf("session=%s %v", sessionKey, err)
	}

	// Reload system prompt — compaction may have changed memory files.
	// Only invalidate THIS session's cached system blocks so other sessions
	// keep their byte-identical prompts and don't suffer cache busts.
	a.Bootstrap.Reload()
	if a.NudgeReloadFunc != nil {
		a.NudgeReloadFunc()
	}
	a.resetAfterCompaction(sm)
	return true
}

// summarizeServerToolResult extracts a brief text summary from a server tool result block.
// Server tool result blocks (web_search_tool_result, web_fetch_tool_result) contain
// structured data in their Raw JSON. We extract a human-readable snippet for observers.
func summarizeServerToolResult(block provider.ContentBlock) string {
	// Try to extract content from the raw JSON
	if len(block.Raw) > 0 {
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(block.Raw, &raw); err == nil {
			// web_search_tool_result has a "content" array with search results
			if content, ok := raw["content"]; ok {
				var items []json.RawMessage
				if json.Unmarshal(content, &items) == nil && len(items) > 0 {
					return fmt.Sprintf("%d results", len(items))
				}
			}
		}
	}
	return block.Type
}
