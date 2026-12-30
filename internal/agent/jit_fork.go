// jit_fork.go — the JIT memory fork judge (#3402).
//
// Dick 2026-12-07: "If we're starting a new opus turn anyway, we could inject
// the candidate jit items into a session fork, and let it judge itself. At
// least that way it will always be correct about whether the info is useful."
// The fork "must be ephemeral (e.g. no compaction, rollout cleaned up
// rapidly), and it's process stopped immediately after answering."
//
// One judge run (runJITJudgeFork):
//
//  1. ForkSession forks the chat session's backend conversation into a new
//     branch key (branch type jit-judge), on the parent's account, launching
//     with the parent's prompt and tool list, so the fork reads the parent's
//     prompt cache;
//  2. the branch is marked a judge fork (StartOptions.NoTools: the backend
//     refuses every tool call before it runs; and a failed resume of the copy
//     fails the launch, never a fresh session, #3499) and no-compact;
//  3. one turn runs on it with the judge prompt, sent verbatim (purpose
//     jit_judge: no [meta] header, nudges or orientation), its answer
//     captured in a BufferSink, never delivered. A tool call stops the fork
//     at once and fails the run;
//  4. the fork's backend is closed and its transcript deleted as soon as the
//     turn returns (discardJITJudgeFork), not left for the daily GC.
//
// The trigger jit_judge is no activity (countsAsActivity), is not recorded in
// the conversation DB, is unattended, and runs on a branch key, which no JIT,
// keepalive or reflection pass targets.

package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"foci/internal/delegator"
	"foci/internal/jitmemory"
	"foci/internal/session"
	"foci/internal/turnevent"
)

// TriggerJITJudge is the trigger (and batch purpose) of a JIT judge fork's
// turn.
const TriggerJITJudge = delegator.BatchPurposeJITJudge

// jitJudgeBranchType is the branch type of a JIT judge fork.
const jitJudgeBranchType = "jit-judge"

// errJITForkToolCall fails a fork judge run whose fork tried a tool.
var errJITForkToolCall = errors.New("the fork called a tool; it was stopped")

// JITForkCapable reports whether this agent's sessions can be judged by a
// fork (#3402): a delegated backend that can fork a session and enforces
// StartOptions.NoTools (lists it in its Spec.StartFields). An API agent, or
// a backend that cannot block a fork's tools, has external judging only.
func (a *Agent) JITForkCapable() bool {
	m := a.DelegatedManager
	return m != nil && m.BackendCanBranch() && slices.Contains(m.Spec.StartFields, "NoTools")
}

// errJudgeForkNotResumed: a judge fork's backend could not resume its copy of
// the parent's conversation. No fresh session replaces it (#3499): a judge
// without the conversation has nothing to judge with.
var errJudgeForkNotResumed = errors.New("the judge fork could not resume the conversation it copied")

// setJudgeFork marks (or unmarks) sessionKey as a JIT judge fork: its backend
// launches with StartOptions.NoTools, and only by resuming its copy of the
// parent's conversation (errJudgeForkNotResumed otherwise).
func (m *DelegatedManager) setJudgeFork(sessionKey string, on bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !on {
		delete(m.judgeForks, sessionKey)
		return
	}
	if m.judgeForks == nil {
		m.judgeForks = make(map[string]bool)
	}
	m.judgeForks[sessionKey] = true
}

// isJudgeFork reports whether sessionKey is a live JIT judge fork.
func (m *DelegatedManager) isJudgeFork(sessionKey string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.judgeForks[sessionKey]
}

// jitToolWatch is the fork turn's watch sink: at the first tool call it
// marks the run failed and stops the fork. The backend's deny rule has
// already refused the call; stopping saves the rest of the turn.
type jitToolWatch struct {
	used atomic.Bool
	stop func()
}

func (w *jitToolWatch) DeliversToPlatform() bool { return false }

func (w *jitToolWatch) Emit(_ context.Context, ev turnevent.Event) {
	if _, ok := ev.(turnevent.ToolCall); !ok {
		return
	}
	if w.used.CompareAndSwap(false, true) {
		go w.stop() // never stop the backend from inside its own event dispatch
	}
}

// runJITJudgeFork runs one fork judge for parentKey (the chat session) with
// prompt and returns the fork's answer. An error wrapping
// jitmemory.ErrForkUnavailable means no fork could be made (the agent cannot
// fork, or the session has no backend conversation or no message yet), or
// that the backend could not resume it: the run falls back to the external
// judge.
func (a *Agent) runJITJudgeFork(ctx context.Context, parentKey, prompt string) (string, jitmemory.CallReport, error) {
	var rep jitmemory.CallReport
	if !a.JITForkCapable() {
		return "", rep, fmt.Errorf("%w: the backend cannot fork a session with its tools blocked", jitmemory.ErrForkUnavailable)
	}
	start := time.Now()
	branchKey, ok, err := a.ForkSession(ctx, parentKey, session.BranchOptions{NoResetHook: true, BranchType: jitJudgeBranchType})
	if err != nil {
		return "", rep, fmt.Errorf("fork %s: %w", parentKey, err)
	}
	if !ok {
		return "", rep, fmt.Errorf("%w: %s has no backend conversation to fork", jitmemory.ErrForkUnavailable, parentKey)
	}
	m := a.DelegatedManager
	m.setJudgeFork(branchKey, true)
	a.SetSessionNoCompact(branchKey, true)
	defer a.discardJITJudgeFork(branchKey)

	// A turn waits for its backend, not for ctx: a run past run_timeout
	// closes the fork, which ends the turn (as RunBatch does).
	stopOnCtx := context.AfterFunc(ctx, func() { m.ResetSession(branchKey) })
	defer stopOnCtx()
	watch := &jitToolWatch{stop: func() {
		if err := m.StopSession(context.Background(), branchKey); err != nil {
			a.logger().Infof("jit-memory: stop fork %s after a tool call: %v", branchKey, err)
		}
	}}
	buf, err := a.runBufferedTurn(ctx, branchKey, prompt, TriggerJITJudge, watch)
	rep.Duration = time.Since(start)
	if buf != nil {
		rep.Model, rep.CostUSD = buf.Model(), buf.Cost()
		if u := buf.Usage(); u != nil {
			rep.InputTokens, rep.OutputTokens = u.InputTokens, u.OutputTokens
			rep.CacheReadTokens, rep.CacheWriteTokens = u.CacheReadInputTokens, u.CacheCreationInputTokens
		}
	}
	switch {
	case watch.used.Load():
		return "", rep, errJITForkToolCall
	case errors.Is(err, errJudgeForkNotResumed) && ctx.Err() == nil:
		return "", rep, fmt.Errorf("%w: %w", jitmemory.ErrForkUnavailable, err)
	case err != nil:
		return "", rep, err
	case ctx.Err() != nil:
		return "", rep, ctx.Err()
	}
	a.logger().Infof("jit-memory: fork judge %s of %s answered in %s ($%.4f)", branchKey, parentKey, rep.Duration.Round(time.Millisecond), rep.CostUSD)
	return strings.TrimSpace(buf.FinalText()), rep, nil
}

// discardJITJudgeFork ends a fork judge's branch at once: its backend
// process is closed, and every transcript it wrote is deleted (the clone,
// and any later id the backend moved to), each marked swept, so neither the
// idle reaper nor the daily ephemeral GC has anything left of it.
func (a *Agent) discardJITJudgeFork(branchKey string) {
	m := a.DelegatedManager
	ids := []string{m.parentSessionID(branchKey)} // live id first: the backend may have moved
	if a.SessionIndex != nil {
		ids = append(ids, a.SessionIndex.UnsweptResumes(branchKey)...)
	}
	m.ResetSession(branchKey)
	m.setJudgeFork(branchKey, false)
	seen := map[string]bool{}
	for _, id := range ids {
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		if a.SessionIndex != nil && a.SessionIndex.ResumeHeldElsewhere(branchKey, id) {
			a.SessionIndex.MarkResumeSwept(branchKey, id) // another session's transcript: not ours to delete
			continue
		}
		if err := m.CleanupBackendSession(context.Background(), branchKey, id); err != nil {
			a.logger().Warnf("jit-memory: delete fork transcript %s (%s): %v", branchKey, id, err)
			continue
		}
		if a.SessionIndex != nil {
			a.SessionIndex.MarkResumeSwept(branchKey, id)
		}
	}
}
