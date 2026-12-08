// jit_memory.go — just-in-time memory search on chat messages (#3175).
//
// Dick 2026-11-19: on every user message and every agent message to the
// user's chat, foci searches the agent's memory; the fast model judges the
// hits; the relevant notes go to the agent. The search itself is
// internal/jitmemory; this file decides WHEN it runs and HOW its result
// reaches the agent. It runs in every root session, a chat's own or a named
// one (#3421), never in a branch or spawn:
//
//   - a user message (an interactive turn: a platform message or voice) starts
//     its run when the turn starts and waits at most [jit_memory] wait for it
//     (Q110). A result in time is appended to the turn's prompt as labelled
//     foci-added context. A later one is sent as for an agent message;
//   - a user message steered into a running turn has no turn start to wait
//     at, so its result is sent as for an agent message;
//   - an agent message on a root session (its text reaching the chat) runs
//     only on a backend that steers mid-turn (CapMidTurnSteer, Q109); its
//     result goes to the agent at once through JITDeliverFn, a SkipHolds
//     injection under trigger jit_memory: it steers into a running turn,
//     else runs as a work turn of its own. On a backend that does not steer
//     (opencode) a late user-message result is dropped (logged as
//     late_dropped), and agent messages are only recorded as context.
//
// A message from a jit_memory turn is never searched, so a result cannot
// start a chain. Every failure is one WARN inside the engine; the message
// flows unchanged.

package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"foci/internal/config"
	"foci/internal/jitmemory"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/session"
)

// TriggerJITMemory is the trigger of a JIT memory result sent to the agent.
const TriggerJITMemory = "jit_memory"

// jitRunCtx is the context of one run: bounded by [jit_memory] run_timeout
// (two model calls, the searches, and any wait behind other calls to the
// endpoint; #3348), or config's default when the settings carry none.
func jitRunCtx(s jitmemory.Settings) (context.Context, context.CancelFunc) {
	d := s.RunTimeout
	if d <= 0 {
		d = config.DefaultJITRunTimeout
	}
	return context.WithTimeout(context.Background(), d)
}

// jitSettings returns the live [jit_memory] settings and whether the
// feature is on for this agent.
func (a *Agent) jitSettings() (jitmemory.Settings, bool) {
	if a.JIT == nil || a.LiveConfigFn == nil {
		return jitmemory.Settings{}, false
	}
	r := a.LiveConfigFn().JITMemory
	s := jitmemory.Settings{
		Enabled: r.Enabled, SkipChars: r.SkipChars, ContextChars: r.ContextChars, ContextMessages: r.ContextMessages,
		TopN: r.TopN, Wait: r.Wait, RunTimeout: r.RunTimeout, DedupeCompactions: r.DedupeCompactions, InjectMaxChars: r.InjectMaxChars,
		SectionMaxChars: r.SectionMaxChars, QueryStrategy: r.QueryStrategy, QueryModel: r.QueryModel, JudgeModel: r.JudgeModel,
		JudgeReasoningEffort: r.JudgeReasoningEffort, JudgeMaxTokens: r.JudgeMaxTokens, JudgeProvider: r.JudgeProvider,
		JudgeNoFallbacks: !r.JudgeAllowFallbacks, RecentDatedDays: r.RecentDatedDays,
		CheapJudgeFirst: jitCheapJudgeFirst(r),
	}
	return s, s.Enabled
}

// jitCheapJudgeFirst resolves [jit_memory] cheap_judge_first (#3402, Dick
// 2026-12-07 23:01: "cheap judge first should have settings
// true/false/auto"). auto is true if and only if judge_model or the
// fast-summary model (platforms.app.pin_summary_model) is set in the config
// (Dick 22:56: "default enabled IFF the judge model (or cheap summary model
// fallback) is set in config"): an explicit value, not what resolves.
func jitCheapJudgeFirst(r config.ResolvedJITMemory) bool {
	switch r.CheapJudgeFirst {
	case config.JITCheapFirstTrue:
		return true
	case config.JITCheapFirstFalse:
		return false
	}
	return strings.TrimSpace(r.JudgeModel) != "" || r.SummaryModelSet
}

// jitJudgeMode resolves [jit_memory] judge_mode (#3402): set, it is used as
// written; unset, fork where the agent's sessions can be forked with their
// tools blocked (JITForkCapable), external otherwise.
func (a *Agent) jitJudgeMode() string {
	mode := ""
	if a.LiveConfigFn != nil {
		mode = a.LiveConfigFn().JITMemory.JudgeMode
	}
	if mode != "" {
		return mode
	}
	if a.JITForkCapable() {
		return config.JITJudgeFork
	}
	return config.JITJudgeExternal
}

// jitForkJudge returns the fork judge of a run on session sk for a message
// of role, or nil when the run is judged externally (judge_mode). Under
// [jit_memory] fork_scope new_turn the fork judges only a result that would
// start a turn of its own: an agent message's, found while no turn runs on
// sk (checked when the judge step starts). Any other result folds into a
// running turn and is left to the external judge (ErrForkUnavailable).
// Dick 2026-12-07 Q39: "configurable, default fork for all".
func (a *Agent) jitForkJudge(sk string, role jitmemory.Role) jitmemory.ForkJudgeFunc {
	if a.jitJudgeMode() != config.JITJudgeFork {
		return nil
	}
	scope := config.JITForkScopeAll
	if a.LiveConfigFn != nil {
		scope = a.LiveConfigFn().JITMemory.ForkScope
	}
	return func(ctx context.Context, prompt string) (string, jitmemory.CallReport, error) {
		if scope == config.JITForkScopeNewTurn {
			if role != jitmemory.RoleAgent {
				return "", jitmemory.CallReport{}, fmt.Errorf("%w: fork_scope new_turn, and a user-message result folds into its turn", jitmemory.ErrForkUnavailable)
			}
			if a.IsTurnInFlight(sk) {
				return "", jitmemory.CallReport{}, fmt.Errorf("%w: fork_scope new_turn, and a turn is running on the session", jitmemory.ErrForkUnavailable)
			}
		}
		return a.runJITJudgeFork(ctx, sk, prompt)
	}
}

// jitRootSession reports whether sk is a root session: a chat's own session
// or a named/independent one (foci send -s), not a branch or spawn under
// either. #3421 (Dick 2026-12-08, "mine and agent's"): JIT runs in every root
// session, not only chat roots; #3175 asked for "user's chat" runs and the
// chat-only gate was the implementer's choice, not a ruling.
func jitRootSession(sk string) bool {
	k, err := session.ParseSessionKey(sk)
	return err == nil && k.IsRoot()
}

// jitPending is one user message's run, which the turn waits for.
type jitPending struct {
	a    *Agent
	sk   string
	done chan struct{}

	mu    sync.Mutex
	out   jitmemory.Outcome
	ready bool // out is set
	taken bool // the turn attached the result
	late  bool // the turn stopped waiting: the result goes as an injection
}

// startUserJIT starts the run for ts's user message, or returns nil when the
// feature is off or the turn is not a user message on a root session.
func (a *Agent) startUserJIT(ts *TurnState) *jitPending {
	s, on := a.jitSettings()
	if !on || !isInteractiveTrigger(ts.Trigger) || !jitRootSession(ts.SessionKey) {
		return nil
	}
	text := strings.TrimSpace(strings.Join(ts.Texts, "\n"))
	if text == "" {
		return nil
	}
	p := &jitPending{a: a, sk: ts.SessionKey, done: make(chan struct{})}
	go func() {
		ctx, cancel := jitRunCtx(s)
		defer cancel()
		out := a.JIT.Run(ctx, jitmemory.Request{SessionKey: ts.SessionKey, Role: jitmemory.RoleUser, Text: text, Settings: s,
			ForkJudge: a.jitForkJudge(ts.SessionKey, jitmemory.RoleUser)})
		p.mu.Lock()
		p.out, p.ready = out, true
		late := p.late
		close(p.done)
		p.mu.Unlock()
		if late {
			a.deliverLateJIT(p.sk, out)
		}
	}()
	return p
}

// take waits up to wait for the result and returns it for attaching; ok is
// false when the wait ran out (the result, when it comes, is then sent as an
// injection).
func (p *jitPending) take(wait time.Duration) (jitmemory.Outcome, bool) {
	if p == nil {
		return jitmemory.Outcome{}, false
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-p.done:
	case <-t.C:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ready && !p.late {
		p.taken = true
		return p.out, true
	}
	p.late = true
	return jitmemory.Outcome{}, false
}

// abandon hands the result to the injection path when the turn ended before
// it attached one (an error before the attach point). Deferred by the turn.
func (p *jitPending) abandon() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.taken || p.late {
		p.mu.Unlock()
		return
	}
	p.late = true
	ready, out := p.ready, p.out
	p.mu.Unlock()
	if ready {
		p.a.deliverLateJIT(p.sk, out)
	}
}

// attachUserJIT waits for p (at most [jit_memory] wait from now; the run
// started earlier in the turn, so most of its time overlaps the turn's
// preparation) and appends a result that arrived in time to the turn's
// input, after the user's own text.
func (a *Agent) attachUserJIT(ts *TurnState, p *jitPending) {
	if p == nil {
		return
	}
	s, _ := a.jitSettings()
	out, ok := p.take(s.Wait)
	if !ok {
		a.logger().Infof("jit-memory: session=%s result not ready within %s; the message goes alone", ts.SessionKey, s.Wait)
		return
	}
	if out.Injection == "" {
		return
	}
	if a.DelegatedManager != nil {
		ts.Prompt = ts.Prompt + "\n\n" + out.Injection
	} else if len(ts.Messages) > 0 && len(ts.NewMessages) > 0 {
		ts.UserMsg.Content = append(ts.UserMsg.Content, provider.ContentBlock{Type: "text", Text: out.Injection})
		ts.Messages[len(ts.Messages)-1] = ts.UserMsg
		ts.NewMessages[len(ts.NewMessages)-1] = ts.UserMsg
	} else {
		a.deliverLateJIT(ts.SessionKey, out)
		return
	}
	a.JIT.SetDelivery(out.RunID, jitmemory.DeliveryAttached)
	a.logger().Infof("jit-memory: session=%s attached %d chars to the user message (run %d)", ts.SessionKey, len(out.Injection), out.RunID)
}

// deliverLateJIT sends a user-message result that missed its turn to the
// agent, on a backend that takes a message mid-turn; on others it is dropped
// (Q109: there the feature covers user messages only, attached).
func (a *Agent) deliverLateJIT(sk string, out jitmemory.Outcome) {
	if out.Injection == "" {
		return
	}
	if !a.backendSteersMidTurn() || a.JITDeliverFn == nil {
		a.JIT.SetDelivery(out.RunID, jitmemory.DeliveryLateDropped)
		a.logger().Infof("jit-memory: session=%s late result dropped: the backend takes no message mid-turn (run %d)", sk, out.RunID)
		return
	}
	a.JITDeliverFn(sk, out.Injection)
	a.JIT.SetDelivery(out.RunID, jitmemory.DeliveryLateInjected)
}

// jitOnSteeredUserMessage runs a user message that steered into a running
// turn: there is no turn start to attach at, so the result is sent as an
// injection (it steers into the same turn when that is still running).
func (a *Agent) jitOnSteeredUserMessage(sk, text string) {
	s, on := a.jitSettings()
	if !on || !jitRootSession(sk) || strings.TrimSpace(text) == "" {
		return
	}
	go func() {
		ctx, cancel := jitRunCtx(s)
		defer cancel()
		out := a.JIT.Run(ctx, jitmemory.Request{SessionKey: sk, Role: jitmemory.RoleUser, Text: text, Settings: s,
			ForkJudge: a.jitForkJudge(sk, jitmemory.RoleUser)})
		a.deliverLateJIT(sk, out)
	}()
}

// jitOnAgentMessage runs one agent message that reached the user's chat (a
// root session's, #3421).
// delivers is whether the sink carrying the text delivers to a platform chat,
// and trigger is the trigger of the turn that wrote it ("" = unknown). Both
// come from the caller, not from a ctx: on a delegated backend the text
// reaches the logging sink through the session router with
// context.Background(), which carries neither (#3176).
func (a *Agent) jitOnAgentMessage(sk, text string, delivers bool, trigger string) {
	s, run := a.jitAgentMessageRuns(sk, text, delivers, trigger)
	if !run {
		return
	}
	go func() {
		ctx, cancel := jitRunCtx(s)
		defer cancel()
		out := a.JIT.Run(ctx, jitmemory.Request{SessionKey: sk, Role: jitmemory.RoleAgent, Text: text, Settings: s,
			ForkJudge: a.jitForkJudge(sk, jitmemory.RoleAgent)})
		if out.Injection == "" {
			return
		}
		a.JITDeliverFn(sk, out.Injection)
		a.JIT.SetDelivery(out.RunID, jitmemory.DeliveryInjected)
	}()
}

// Why an agent message on a root session was not searched (runs.skipped of
// its row; #3176: every such skip is recorded, so a gate that drops every
// message shows in jit_memory.db instead of passing unseen).
const (
	jitSkipSilent     = "agent: silent reply"
	jitSkipJITTurn    = "agent: reply in a jit_memory turn"
	jitSkipNoDelivery = "agent: not delivered to a chat"
	jitSkipNoSteer    = "agent: backend takes no message mid-turn"
	jitSkipNoDeliver  = "agent: no JIT delivery wired"
)

// jitAgentMessageRuns decides whether an agent message is searched, and
// returns the settings for the run. Never a message from a jit_memory turn (no
// chains), a silent one, or one that reaches no chat. On a backend without
// mid-turn steer (Q109) the message is only kept as context for the next
// short user message. Each of these skips writes a skipped row with its
// reason. The feature off, empty text or a session that is not a root (a
// spawn, a branch) returns without a row: those are not messages to the
// user's chat.
func (a *Agent) jitAgentMessageRuns(sk, text string, delivers bool, trigger string) (jitmemory.Settings, bool) {
	s, on := a.jitSettings()
	if !on || !jitRootSession(sk) || strings.TrimSpace(text) == "" {
		return s, false
	}
	skip := ""
	switch {
	case platform.IsSilent(text):
		skip = jitSkipSilent
	case trigger == TriggerJITMemory:
		skip = jitSkipJITTurn
	case !delivers:
		skip = jitSkipNoDelivery
	case !a.backendSteersMidTurn():
		skip = jitSkipNoSteer
	case a.JITDeliverFn == nil:
		skip = jitSkipNoDeliver
	}
	if skip == "" {
		return s, true
	}
	if skip == jitSkipNoSteer || skip == jitSkipNoDeliver {
		a.JIT.Observe(sk, jitmemory.RoleAgent, text)
	}
	a.JIT.RecordSkip(sk, jitmemory.RoleAgent, text, skip)
	a.logger().Debugf("jit-memory: session=%s agent message not searched: %s", sk, skip)
	return s, false
}

// noteJITCompaction counts a compaction of sk for the dedupe lifetime
// ([jit_memory] dedupe_compactions) and for the own-material window of the
// shared memory search (#3185; it also prunes the family's tool lines older
// than the window). Counted whether or not the feature is on now, so turning
// it on later starts from the true count.
func (a *Agent) noteJITCompaction(sk string) {
	if a.JIT != nil {
		a.JIT.NoteCompaction(sk)
	}
	if a.OwnMemory != nil {
		keep := 0
		if a.LiveConfigFn != nil {
			keep = a.LiveConfigFn().JITMemory.DedupeCompactions
		}
		a.OwnMemory.NoteCompaction(sk, keep)
	}
}
