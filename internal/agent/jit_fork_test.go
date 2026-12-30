package agent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/jitmemory"
	"foci/internal/session"
)

// jitForkBackend is a forking mock backend for the JIT judge fork (#3402):
// it records each launch's options, every close and every transcript
// cleanup, and answers each turn with answer (after a tool call when
// toolCall is set).
type jitForkBackend struct {
	*mockBackendDT
	mu       sync.Mutex
	started  []delegator.StartOptions
	closed   int
	cleaned  []string
	prompts  []string
	answer   string
	toolCall bool
	// startErr fails every Start; dies makes a started process exit before it
	// is ready (Claude Code's answer to a --resume it does not find).
	startErr error
	dies     bool
}

func (b *jitForkBackend) WaitReady(context.Context) error {
	if b.dies {
		return errors.New("process exited before initialize")
	}
	return nil
}

func (b *jitForkBackend) IsRunning() bool { return !b.dies }

func (b *jitForkBackend) Start(_ context.Context, opts delegator.StartOptions) error {
	b.mu.Lock()
	b.started = append(b.started, opts)
	b.mu.Unlock()
	return b.startErr
}

func (b *jitForkBackend) Close() error {
	b.mu.Lock()
	b.closed++
	b.mu.Unlock()
	return nil
}

func (b *jitForkBackend) ForkSession(_ context.Context, req delegator.ForkRequest) (delegator.ForkResult, error) {
	return delegator.ForkResult{SessionID: "fork-of-" + req.ParentSessionID}, nil
}

func (b *jitForkBackend) CleanupSession(_ context.Context, req delegator.CleanupRequest) error {
	b.mu.Lock()
	b.cleaned = append(b.cleaned, req.SessionID)
	b.mu.Unlock()
	return nil
}

const jitForkParent = "helen/c1"

// newJITForkAgent builds a delegated agent whose backend can fork, declaring
// NoTools in its StartFields when enforces is set. The parent session has a
// backend conversation ("parent-session").
func newJITForkAgent(t *testing.T, enforces bool) (*Agent, *jitForkBackend) {
	t.Helper()
	be := &jitForkBackend{mockBackendDT: &mockBackendDT{}, answer: "2"}
	be.sendToPaneFn = func(_ context.Context, prompt string, h *mockHandler) (*delegator.TurnResult, error) {
		be.mu.Lock()
		be.prompts = append(be.prompts, prompt)
		tool := be.toolCall
		be.mu.Unlock()
		if tool && h.OnToolStart != nil {
			h.OnToolStart("t1", "Bash", `{"command":"ls"}`)
		}
		if h.OnTurnComplete != nil {
			h.OnTurnComplete(&delegator.TurnResult{Text: be.answer, Model: "opus",
				Usage: &delegator.TurnUsage{InputTokens: 3, OutputTokens: 2, CacheReadInputTokens: 90000}})
		}
		return nil, nil
	}
	spec := delegator.Spec{Caps: map[delegator.Capability]delegator.Support{delegator.CapBranch: delegator.Yes()}}
	if enforces {
		spec.StartFields = []string{"NoTools"}
	}
	idx := newTestSessionIndex(t)
	mgr := &DelegatedManager{
		AgentID:      "helen",
		StartOpts:    delegator.StartOptions{AgentID: "helen", WorkDir: t.TempDir(), Model: "opus"},
		NewBackend:   func() (delegator.Delegator, error) { return be, nil },
		Spec:         spec,
		SessionIndex: idx,
	}
	a := &Agent{AgentID: "helen", Model: "opus", DelegatedManager: mgr, Sessions: session.NewStore(t.TempDir()),
		SessionIndex: idx, injectGatePoll: testGatePoll}
	mgr.AttachDelivery = a.AttachDelivery
	mgr.RunBatchTurn = a.RunBatchTurn
	mgr.saveResumeID(jitForkParent, "parent-session")
	return a, be
}

// TestJITForkJudge_EphemeralAndToolless (#3402 req 4): the fork judge runs
// one turn on a fork launched with NoTools, sends the prompt verbatim,
// returns the answer with cost and cache tokens, then closes the fork's
// backend and deletes its transcript at once. The parent is untouched.
func TestJITForkJudge_EphemeralAndToolless(t *testing.T) {
	a, be := newJITForkAgent(t, true)
	answer, rep, err := a.runJITJudgeFork(context.Background(), jitForkParent, "JUDGE-PROMPT")
	if err != nil || answer != "2" {
		t.Fatalf("answer %q, err %v", answer, err)
	}
	if rep.CacheReadTokens != 90000 || rep.Model != "opus" {
		t.Fatalf("report = %+v", rep)
	}
	be.mu.Lock()
	defer be.mu.Unlock()
	if len(be.started) != 1 || !be.started[0].NoTools || !strings.Contains(be.started[0].SessionKey, "/b") {
		t.Fatalf("launches = %+v, want one NoTools launch of a branch", be.started)
	}
	if be.started[0].ResumeSessionID != "fork-of-parent-session" {
		t.Fatalf("the fork resumed %q, want its clone", be.started[0].ResumeSessionID)
	}
	if len(be.prompts) != 1 || be.prompts[0] != "JUDGE-PROMPT" {
		t.Fatalf("prompts = %q, want the judge prompt verbatim", be.prompts)
	}
	branchKey := be.started[0].SessionKey
	if be.closed != 1 {
		t.Fatalf("fork closes = %d, want 1 (its process stopped after the answer)", be.closed)
	}
	if _, managed := a.DelegatedManager.getManaged(branchKey); managed {
		t.Fatal("the fork's backend is still managed after the answer")
	}
	if a.DelegatedManager.isJudgeFork(branchKey) {
		t.Fatal("the fork is still marked no-tools")
	}
	if strings.Join(be.cleaned, ",") != "fork-of-parent-session" {
		t.Fatalf("transcripts deleted = %q, want only the fork's clone (the parent's is held by the parent)", be.cleaned)
	}
	if left := a.SessionIndex.UnsweptResumes(branchKey); len(left) != 0 {
		t.Fatalf("the fork's transcripts still await the GC: %q", left)
	}
	if id := a.DelegatedManager.loadResumeID(jitForkParent); id != "parent-session" {
		t.Fatalf("parent resume id = %q", id)
	}
}

// TestJITForkJudge_ToolCallFailsTheRun: a tool call stops the fork and the
// run returns an error (no answer is used).
func TestJITForkJudge_ToolCallFailsTheRun(t *testing.T) {
	a, be := newJITForkAgent(t, true)
	be.toolCall = true
	_, _, err := a.runJITJudgeFork(context.Background(), jitForkParent, "JUDGE-PROMPT")
	if !errors.Is(err, errJITForkToolCall) {
		t.Fatalf("err = %v, want errJITForkToolCall", err)
	}
	be.mu.Lock()
	defer be.mu.Unlock()
	if len(be.cleaned) != 1 {
		t.Fatalf("transcripts deleted = %q", be.cleaned)
	}
}

// TestJITForkJudge_UnavailableCases: an agent that cannot block a fork's
// tools, and a parent with no backend conversation, give
// ErrForkUnavailable (the run falls back to the external judge), and make
// no fork.
func TestJITForkJudge_UnavailableCases(t *testing.T) {
	a, be := newJITForkAgent(t, false)
	if _, _, err := a.runJITJudgeFork(context.Background(), jitForkParent, "p"); !errors.Is(err, jitmemory.ErrForkUnavailable) {
		t.Fatalf("no NoTools support: err = %v", err)
	}
	a2, _ := newJITForkAgent(t, true)
	if _, _, err := a2.runJITJudgeFork(context.Background(), "helen/c9", "p"); !errors.Is(err, jitmemory.ErrForkUnavailable) {
		t.Fatalf("no parent conversation: err = %v", err)
	}
	if len(be.started) != 0 {
		t.Fatalf("a fork launched: %+v", be.started)
	}
}

// TestJITForkJudge_FailedResumeStartsNoFreshJudge (#3499): when the fork's
// backend cannot resume its copy (Start fails, or the process dies during
// init), no second launch without the conversation happens, no prompt is
// sent, no notice goes to a chat, the copy is deleted, and the run falls back
// to the external judge (ErrForkUnavailable).
func TestJITForkJudge_FailedResumeStartsNoFreshJudge(t *testing.T) {
	for name, fail := range map[string]func(*jitForkBackend){
		"start fails":      func(b *jitForkBackend) { b.startErr = errors.New("no such session") },
		"dies during init": func(b *jitForkBackend) { b.dies = true },
	} {
		t.Run(name, func(t *testing.T) {
			a, be := newJITForkAgent(t, true)
			fail(be)
			var notices []string
			a.DelegatedManager.SystemNoticeFunc = func(sk, text string) { notices = append(notices, sk+": "+text) }

			answer, _, err := a.runJITJudgeFork(context.Background(), jitForkParent, "JUDGE-PROMPT")
			if !errors.Is(err, jitmemory.ErrForkUnavailable) || !errors.Is(err, errJudgeForkNotResumed) || answer != "" {
				t.Fatalf("answer %q, err %v; want none and ErrForkUnavailable", answer, err)
			}
			be.mu.Lock()
			defer be.mu.Unlock()
			if len(be.started) != 1 || be.started[0].ResumeSessionID != "fork-of-parent-session" {
				t.Fatalf("launches = %+v, want only the one resuming the copy", be.started)
			}
			if len(be.prompts) != 0 {
				t.Fatalf("prompts sent to a fork that did not resume: %q", be.prompts)
			}
			if len(notices) != 0 {
				t.Fatalf("notices sent to a chat: %q", notices)
			}
			if _, managed := a.DelegatedManager.getManaged(be.started[0].SessionKey); managed {
				t.Fatal("the dead fork is still managed")
			}
			if strings.Join(be.cleaned, ",") != "fork-of-parent-session" {
				t.Fatalf("transcripts deleted = %q, want the fork's copy", be.cleaned)
			}
		})
	}
}

// TestGet_JudgeForkNeedsAConversation (#3499): a session marked as a judge
// fork with no resume id is refused, not launched as a fresh session.
func TestGet_JudgeForkNeedsAConversation(t *testing.T) {
	a, be := newJITForkAgent(t, true)
	a.DelegatedManager.setJudgeFork("helen/c1/b5", true)
	if _, err := a.DelegatedManager.Get(context.Background(), "helen/c1/b5"); !errors.Is(err, errJudgeForkNotResumed) {
		t.Fatalf("err = %v, want errJudgeForkNotResumed", err)
	}
	if len(be.started) != 0 {
		t.Fatalf("launches = %+v, want none", be.started)
	}
}

// TestJITJudgeMode_DefaultByBackend (#3402 req 3): unset judge_mode is fork
// on a backend that can fork with tools blocked, external otherwise (an
// API agent, a backend without CapBranch, one without NoTools); a set mode
// is used as written.
func TestJITJudgeMode_DefaultByBackend(t *testing.T) {
	live := func(mode string) func() *config.ResolvedAgentConfig {
		return func() *config.ResolvedAgentConfig {
			return &config.ResolvedAgentConfig{JITMemory: config.ResolvedJITMemory{JudgeMode: mode}}
		}
	}
	capable, _ := newJITForkAgent(t, true)
	noNoTools, _ := newJITForkAgent(t, false)
	noBranch := &Agent{DelegatedManager: &DelegatedManager{Spec: delegator.Spec{StartFields: []string{"NoTools"}}}}
	api := &Agent{}
	cases := []struct {
		name string
		a    *Agent
		mode string
		want string
	}{
		{"capable unset", capable, "", config.JITJudgeFork},
		{"no NoTools unset", noNoTools, "", config.JITJudgeExternal},
		{"no branch unset", noBranch, "", config.JITJudgeExternal},
		{"api unset", api, "", config.JITJudgeExternal},
		{"capable external", capable, config.JITJudgeExternal, config.JITJudgeExternal},
		{"api fork", api, config.JITJudgeFork, config.JITJudgeFork},
	}
	for _, c := range cases {
		c.a.LiveConfigFn = live(c.mode)
		if got := c.a.jitJudgeMode(); got != c.want {
			t.Errorf("%s: mode %q, want %q", c.name, got, c.want)
		}
		if (c.a.jitForkJudge(jitForkParent, jitmemory.RoleAgent) != nil) != (c.want == config.JITJudgeFork) {
			t.Errorf("%s: fork judge presence does not match mode %q", c.name, c.want)
		}
	}
}

// TestJITCheapJudgeFirst (#3402 req 5, Dick 23:01 "true/false/auto"; #3452):
// auto is on iff the judge's model can be called, as JITJudgeReady answers
// for the agent's judge_model; true and false do not ask.
func TestJITCheapJudgeFirst(t *testing.T) {
	only := func(want string) func(string) bool { return func(m string) bool { return m == want } }
	cases := []struct {
		name, setting, judgeModel string
		ready                     func(string) bool
		want                      bool
	}{
		{"auto, callable", config.JITCheapFirstAuto, "", only(""), true},
		{"auto, judge_model callable", config.JITCheapFirstAuto, "x", only("x"), true},
		{"auto, judge_model set but not callable", config.JITCheapFirstAuto, "x", only(""), false},
		{"auto, not wired", config.JITCheapFirstAuto, "x", nil, false},
		{"true", config.JITCheapFirstTrue, "", nil, true},
		{"false", config.JITCheapFirstFalse, "x", only("x"), false},
	}
	for _, c := range cases {
		rc := &config.ResolvedAgentConfig{JITMemory: config.ResolvedJITMemory{Enabled: true, CheapJudgeFirst: c.setting, JudgeModel: c.judgeModel}}
		a := &Agent{JIT: jitmemory.New(jitmemory.Deps{}), JITJudgeReady: c.ready, LiveConfigFn: func() *config.ResolvedAgentConfig { return rc }}
		if s, _ := a.jitSettings(); s.CheapJudgeFirst != c.want {
			t.Errorf("%s: CheapJudgeFirst = %v, want %v", c.name, s.CheapJudgeFirst, c.want)
		}
	}
}

// TestJITForkJudge_NewTurnScope (#3402 req 8): under fork_scope new_turn
// the fork judges only an agent-message result while no turn runs; under
// all (the default, Dick Q39) it judges every result.
func TestJITForkJudge_NewTurnScope(t *testing.T) {
	a, be := newJITForkAgent(t, true)
	scope := config.JITForkScopeNewTurn
	a.LiveConfigFn = func() *config.ResolvedAgentConfig {
		return &config.ResolvedAgentConfig{JITMemory: config.ResolvedJITMemory{ForkScope: scope}}
	}
	ctx := context.Background()
	if _, _, err := a.jitForkJudge(jitForkParent, jitmemory.RoleUser)(ctx, "p"); !errors.Is(err, jitmemory.ErrForkUnavailable) {
		t.Fatalf("new_turn, user message: err = %v", err)
	}
	a.SetTurnInFlightForTest(jitForkParent, true)
	if _, _, err := a.jitForkJudge(jitForkParent, jitmemory.RoleAgent)(ctx, "p"); !errors.Is(err, jitmemory.ErrForkUnavailable) {
		t.Fatalf("new_turn, turn running: err = %v", err)
	}
	if len(be.started) != 0 {
		t.Fatalf("a fork launched under new_turn: %+v", be.started)
	}
	a.SetTurnInFlightForTest(jitForkParent, false)
	if ans, _, err := a.jitForkJudge(jitForkParent, jitmemory.RoleAgent)(ctx, "p"); err != nil || ans != "2" {
		t.Fatalf("new_turn, agent message, idle: %q, %v", ans, err)
	}
	scope = config.JITForkScopeAll
	a.SetTurnInFlightForTest(jitForkParent, true)
	if ans, _, err := a.jitForkJudge(jitForkParent, jitmemory.RoleUser)(ctx, "p"); err != nil || ans != "2" {
		t.Fatalf("all, user message, turn running: %q, %v", ans, err)
	}
}
