package agent

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/session"
	"foci/internal/workspace"
)

// These tests (#3508) run real turns, compactions and gateway restarts against
// a fake Claude Code whose model names move when its release changes.

const (
	opus55 = "claude/claude-opus-5-5"
	opus56 = "claude/claude-opus-5-6"
	opus48 = "claude/claude-opus-4-8"
)

// fakeRelease is the installed backend release: what each model name means to
// a process launched now, and which models no longer exist.
type fakeRelease struct {
	mu          sync.Mutex
	names       map[string]string // model name → exact model
	unlaunch    map[string]string // model → how a launch on it fails: "start" or "init"
	resolveErr  error
	setModelErr error
	launches    []delegator.StartOptions
	resolved    []string // names asked about (ResolveModelName)
	live        map[string]*movingModelBackend
	compactedOn []string // the model each /compact ran on
	nextID      int
}

func (r *fakeRelease) exact(name string) string {
	bare := strings.TrimPrefix(name, "claude/")
	if m, ok := r.names[bare]; ok {
		return m
	}
	return "claude/" + bare
}

func (r *fakeRelease) set(name, model string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names[name] = model
}

// movingModelBackend is one process of that release.
type movingModelBackend struct {
	*mockBackendDM
	rel *fakeRelease

	own, liveNow string
	switches     []string // SetModelRequests
	refuse       bool     // the next turn's model refuses; CC answers on opus48 from then on
	background   []delegator.RunningSubagent
}

func (b *movingModelBackend) Start(ctx context.Context, opts delegator.StartOptions) error {
	b.rel.mu.Lock()
	b.rel.launches = append(b.rel.launches, opts)
	how := b.rel.unlaunch[b.rel.exact(opts.Model)]
	b.own = b.rel.exact(opts.Model)
	b.liveNow = b.own
	b.mu.Lock()
	b.sessionID = opts.ResumeSessionID
	if b.sessionID == "" {
		b.rel.nextID++
		b.sessionID = fmt.Sprintf("uuid-%d", b.rel.nextID)
	}
	b.mu.Unlock()
	if how == "" {
		b.rel.live[opts.SessionKey] = b
	}
	b.rel.mu.Unlock()
	switch how {
	case "start":
		return errors.New("no such model")
	case "init":
		b.running = false
		b.waitReadyErr = errors.New("exited before init")
	}
	return b.mockBackendDM.Start(ctx, opts)
}

func (b *movingModelBackend) SessionID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sessionID
}

func (b *movingModelBackend) OwnModel() string {
	b.rel.mu.Lock()
	defer b.rel.mu.Unlock()
	return b.own
}

func (b *movingModelBackend) LiveModel() string {
	b.rel.mu.Lock()
	defer b.rel.mu.Unlock()
	return b.liveNow
}

func (b *movingModelBackend) ModelNameCovers(name, model string) bool {
	name, model = strings.TrimPrefix(name, "claude/"), strings.TrimPrefix(model, "claude/")
	return name != "" && model != "" && (name == model || slices.Contains(strings.Split(model, "-"), name))
}

func (b *movingModelBackend) ResolveModelName(_ context.Context, name string) (string, error) {
	b.rel.mu.Lock()
	defer b.rel.mu.Unlock()
	b.rel.resolved = append(b.rel.resolved, name)
	return b.rel.exact(name), b.rel.resolveErr
}

func (b *movingModelBackend) SendControl(_ context.Context, req delegator.ControlRequest) error {
	set, ok := req.(*delegator.SetModelRequest)
	if !ok {
		return nil
	}
	b.rel.mu.Lock()
	defer b.rel.mu.Unlock()
	if b.rel.setModelErr != nil {
		return b.rel.setModelErr
	}
	b.switches = append(b.switches, set.Model)
	b.own = b.rel.exact(set.Model)
	b.liveNow = b.own
	return nil
}

func (b *movingModelBackend) RunningSubagents() []delegator.RunningSubagent {
	b.rel.mu.Lock()
	defer b.rel.mu.Unlock()
	return b.background
}

func (b *movingModelBackend) setBackground(bg ...delegator.RunningSubagent) {
	b.rel.mu.Lock()
	b.background = bg
	b.rel.mu.Unlock()
}

func (b *movingModelBackend) wasSwitchedTo() []string {
	b.rel.mu.Lock()
	defer b.rel.mu.Unlock()
	return slices.Clone(b.switches)
}

func (b *movingModelBackend) ForkSession(context.Context, delegator.ForkRequest) (delegator.ForkResult, error) {
	b.rel.mu.Lock()
	defer b.rel.mu.Unlock()
	b.rel.nextID++
	return delegator.ForkResult{SessionID: fmt.Sprintf("fork-%d", b.rel.nextID)}, nil
}

func (b *movingModelBackend) CleanupSession(context.Context, delegator.CleanupRequest) error {
	return nil
}

// modelRig is a gateway with one agent; restart replaces its process state.
type modelRig struct {
	t      *testing.T
	rel    *fakeRelease
	idx    *session.SessionIndex
	store  *session.Store
	model  string // the agent's configured model name
	prompt string // the system prompt on disk
	caps   map[delegator.Capability]delegator.Support
	ag     *Agent
	dm     *DelegatedManager
}

const modelChat = "test-agent/c1"

func newModelRig(t *testing.T) *modelRig {
	t.Helper()
	r := &modelRig{t: t, idx: newTestSessionIndex(t), store: session.NewStore(t.TempDir()), model: "opus", prompt: "v1",
		rel: &fakeRelease{names: map[string]string{"opus": opus55, "sonnet": "claude/claude-sonnet-5-5", "fable": "claude/claude-fable-5-1"},
			unlaunch: map[string]string{}, live: map[string]*movingModelBackend{}},
		caps: map[delegator.Capability]delegator.Support{
			delegator.CapConversationModel: delegator.Yes(), delegator.CapLiveModel: delegator.Yes(),
			delegator.CapControlModel: delegator.Yes(), delegator.CapBranch: delegator.Yes(),
		}}
	r.start()
	return r
}

func (r *modelRig) start() {
	r.t.Helper()
	dm := &DelegatedManager{
		NewBackend: func() (delegator.Delegator, error) {
			be := &movingModelBackend{rel: r.rel}
			be.mockBackendDM = &mockBackendDM{running: true}
			be.sendToPaneFn = func(_ context.Context, _ string, h *mockHandler) (*delegator.TurnResult, error) {
				r.rel.mu.Lock()
				if be.refuse {
					be.refuse, be.liveNow = false, opus48
				}
				model := be.liveNow
				r.rel.mu.Unlock()
				res := &delegator.TurnResult{Text: "ok", Model: model, Usage: &delegator.TurnUsage{InputTokens: 5, CacheReadInputTokens: 1000, OutputTokens: 5}}
				h.OnTurnComplete(res)
				return res, nil
			}
			be.sendCommandFn = func(_ context.Context, cmd string) error {
				if strings.HasPrefix(cmd, "/compact") {
					r.rel.mu.Lock()
					r.rel.compactedOn = append(r.rel.compactedOn, be.liveNow)
					r.rel.mu.Unlock()
				}
				return nil
			}
			return be, nil
		},
		Spec:               delegator.Spec{Caps: r.caps},
		SessionIndex:       r.idx,
		AgentID:            "test-agent",
		IdleTimeout:        time.Hour,
		DeferredBouncePoll: 5 * time.Millisecond,
	}
	ag := &Agent{
		Model:            r.model,
		Sessions:         r.store,
		SessionIndex:     r.idx,
		Bootstrap:        workspace.NewBootstrap(r.t.TempDir(), []string{}),
		DelegatedManager: dm,
		ReloadOnCompact:  true,
	}
	dm.StartOpts = delegator.StartOptions{WorkDir: r.t.TempDir(), Model: r.model, ModelFunc: ag.LaunchModelName,
		SystemPromptFunc: func(string) string { return r.prompt }}
	dm.AttachDelivery = ag.AttachDelivery
	r.ag, r.dm = ag, dm
	r.t.Cleanup(dm.Close)
	keys, err := r.idx.AgentSessionKeysWithMetadata("test-agent")
	if err != nil {
		r.t.Fatal(err)
	}
	for _, sk := range keys {
		ag.RestoreSessionOverrides(sk)
	}
}

// restart ends the gateway and starts a new one on the same databases.
func (r *modelRig) restart() {
	r.t.Helper()
	r.dm.Close()
	r.start()
}

func (r *modelRig) turn(sk string) {
	r.t.Helper()
	if err := r.ag.HandleMessage(context.Background(), sk, []string{"hi"}, nil); err != nil {
		r.t.Fatalf("turn on %s: %v", sk, err)
	}
}

func (r *modelRig) compact(sk string) {
	r.t.Helper()
	if _, err := r.ag.CompactSession(context.Background(), sk, false); err != nil {
		r.t.Fatalf("compact %s: %v", sk, err)
	}
}

// launches returns the launches since the last call.
func (r *modelRig) launches() []delegator.StartOptions {
	r.rel.mu.Lock()
	defer r.rel.mu.Unlock()
	l := r.rel.launches
	r.rel.launches = nil
	return l
}

// wantLaunch checks the one launch since the last look: its model and whether
// it resumed a conversation.
func (r *modelRig) wantLaunch(model string, resumed bool) {
	r.t.Helper()
	l := r.launches()
	if len(l) != 1 {
		r.t.Fatalf("%d launches, want 1: %+v", len(l), l)
	}
	if l[0].Model != model {
		r.t.Errorf("launched on %q, want %q", l[0].Model, model)
	}
	if got := l[0].ResumeSessionID != ""; got != resumed {
		r.t.Errorf("launch resumed = %v, want %v", got, resumed)
	}
}

func (r *modelRig) proc(sk string) *movingModelBackend {
	r.t.Helper()
	mb, ok := r.dm.getManaged(sk)
	if !ok {
		r.t.Fatalf("%s has no live backend", sk)
	}
	return mb.be.(*movingModelBackend)
}

// Requirement 1: a chat that resumes after a gateway restart launches on the
// exact model it last ran on although the name now means another one, and
// keeps doing so restart after restart.
func TestConversationModel_ResumesOnItsExactModel(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.wantLaunch("opus", false)

	r.rel.set("opus", opus56)
	for range 2 {
		r.restart()
		r.turn(modelChat)
		r.wantLaunch(opus55, true)
	}
	if got := r.ag.SessionModel(modelChat); got != opus55 {
		t.Errorf("SessionModel = %q, want %q", got, opus55)
	}
}

// Requirement 1, children: after a restart a fork of a chat that has not run
// yet launches on the chat's model, whose prompt cache it reads, and keeps it
// after the chat itself moved on. A spawn without the chat's history is a new
// conversation, so it launches on the model name while the chat stays.
func TestConversationModel_ForksShareItSpawnsDoNot(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.rel.set("opus", opus56)
	r.restart()
	r.launches()

	fork, ok, err := r.ag.ForkSession(context.Background(), modelChat, session.BranchOptions{BranchType: "spawn"})
	if err != nil || !ok {
		t.Fatalf("ForkSession: ok=%v err=%v", ok, err)
	}
	r.turn(fork)
	r.wantLaunch(opus55, true)
	const spawn = modelChat + "/b99"
	r.turn(modelChat)
	r.wantLaunch(opus55, true)
	if got := r.ag.SessionModel(spawn); got != "opus" {
		t.Errorf("SessionModel of a spawn that has not run = %q, want the name", got)
	}
	r.turn(spawn)
	r.wantLaunch("opus", false)
	if got := r.ag.SessionModel(spawn); got != opus56 {
		t.Errorf("SessionModel of the spawn = %q, want %q", got, opus56)
	}

	r.turn(modelChat)
	r.compact(modelChat)
	r.turn(modelChat)
	r.launches()
	r.restart()
	r.turn(fork)
	r.wantLaunch(opus55, true)
	r.turn(modelChat)
	r.wantLaunch(opus56, true)
}

// A session-end reflection takes over a chat's conversation with /reset: with
// no live process to hand over it resumes the chat's history, so it launches
// on the chat's model.
func TestConversationModel_RemapTakesItAlong(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.rel.set("opus", opus56)
	r.restart()
	r.launches()
	const branch = modelChat + "/b7"
	r.dm.RemapSession(modelChat, branch)
	r.ag.ClearSessionState(modelChat)
	r.turn(branch)
	r.wantLaunch(opus55, true)
	r.turn(modelChat)
	r.wantLaunch("opus", false)
}

// Requirement 2: chats made before foci recorded a model have a resume id and
// no record. The backfill gives each one from the ledger, once, and it holds
// only for a name that can stand for that model.
func TestConversationModel_BackfillsOlderChats(t *testing.T) {
	r := newModelRig(t)
	for sk, override := range map[string]string{"test-agent/c1": "", "test-agent/c2": "", "test-agent/c3": "sonnet", "test-agent/c4": "", "test-agent/c5": ""} {
		if err := r.idx.SetSessionMetadata(sk, session.MetaKeyCCResumeID, "old-"+sk); err != nil {
			t.Fatal(err)
		}
		if override != "" {
			if err := r.idx.SetSessionMetadata(sk, session.MetaKeyModel, override); err != nil {
				t.Fatal(err)
			}
		}
	}
	r.rel.set("opus", opus56)
	r.rel.set("sonnet", "claude/claude-sonnet-5-6")
	r.restart()
	lastModels := map[string]string{
		"test-agent/c1": "claude-opus-5-5",
		"test-agent/c2": "", // compacted since its last call, or never ran
		"test-agent/c3": "claude-sonnet-5-5",
		"test-agent/c4": "claude-fable-5-1", // the config said fable then
		"test-agent/c5": "claude-opus-5-5",
	}
	last := func(sk string) (string, error) { return lastModels[sk], nil }
	if n, err := r.dm.BackfillConversationModels(last); err != nil || n != 5 {
		t.Fatalf("backfill = %d, %v; want 5", n, err)
	}
	for sk, want := range map[string]string{
		"test-agent/c1": "claude-opus-5-5", "test-agent/c2": "opus", "test-agent/c3": "claude-sonnet-5-5", "test-agent/c4": "opus",
	} {
		r.launches()
		r.turn(sk)
		r.wantLaunch(want, true)
	}

	// Run again it changes nothing, whatever the ledger says by then.
	lastModels["test-agent/c5"] = "claude-opus-4-8"
	r.restart()
	if n, err := r.dm.BackfillConversationModels(last); err != nil || n != 0 {
		t.Errorf("second backfill = %d, %v; want 0", n, err)
	}
	r.launches()
	r.turn("test-agent/c5")
	r.wantLaunch("claude-opus-5-5", true)
}

// Requirement 3: a new chat, and a chat after /reset (soft or hard, with or
// without a live process), launches on the configured name.
func TestConversationModel_NewAndResetChatsFollowTheName(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset func(*Agent) error
		live  bool
	}{
		{"reset", func(a *Agent) error { _, err := a.ResetSession(context.Background(), modelChat); return err }, true},
		{"reset without a process", func(a *Agent) error { _, err := a.ResetSession(context.Background(), modelChat); return err }, false},
		{"hard reset", func(a *Agent) error { return a.ResetSessionHard(context.Background(), modelChat) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newModelRig(t)
			r.turn(modelChat)
			r.rel.set("opus", opus56)
			r.restart()
			if tc.live {
				r.turn(modelChat)
			}
			r.launches()

			r.turn("test-agent/c2")
			r.wantLaunch("opus", false)

			if err := tc.reset(r.ag); err != nil {
				t.Fatal(err)
			}
			r.turn(modelChat)
			r.wantLaunch("opus", false)
		})
	}
}

// A hard reset interrupts the turn, and Claude Code then runs the input it had
// queued: it reports its session id again while it closes (#3513). A message
// that arrives meanwhile starts a new chat on the model name. It must not
// resume the history the user just dropped, and on another model than the one
// that history is cached for.
func TestConversationModel_MessageDuringHardResetStartsFresh(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.rel.set("opus", opus56)
	r.restart()
	r.turn(modelChat)
	r.launches()

	p := r.proc(modelChat)
	id := p.SessionID()
	p.closeFn = func() error {
		p.onSessionReady(id)
		r.turn(modelChat)
		r.wantLaunch("opus", false)
		return nil
	}
	if err := r.ag.ResetSessionHard(context.Background(), modelChat); err != nil {
		t.Fatal(err)
	}
	if !p.wasClosed() {
		t.Fatal("the reset did not close the process")
	}
}

// Requirement 4: after a compaction the next turn runs on what the name means
// now, in the same process: the prompt did not change and foci did not
// restart. The compaction itself ran on the old model, and running background
// work is not killed.
func TestConversationModel_CompactionMovesTheChat(t *testing.T) {
	for _, background := range []bool{false, true} {
		t.Run(fmt.Sprintf("background work %v", background), func(t *testing.T) {
			r := newModelRig(t)
			r.turn(modelChat)
			r.rel.set("opus", opus56)
			r.restart()
			r.turn(modelChat)
			r.launches()
			p := r.proc(modelChat)
			if background {
				p.setBackground(delegator.RunningSubagent{ID: "t1", Kind: delegator.SubagentKindCommand})
			}

			r.compact(modelChat)
			if !slices.Equal(r.rel.compactedOn, []string{opus55}) {
				t.Errorf("compacted on %v, want %s", r.rel.compactedOn, opus55)
			}
			r.turn(modelChat)
			if l := r.launches(); len(l) != 0 || p.wasClosed() {
				t.Fatalf("the compaction restarted the process: %d launches, closed=%v", len(l), p.wasClosed())
			}
			if got := p.wasSwitchedTo(); !slices.Equal(got, []string{opus56}) {
				t.Errorf("switched to %v, want %s once", got, opus56)
			}
			if got := r.ag.SessionModel(modelChat); got != opus56 {
				t.Errorf("SessionModel after the move = %q, want %q", got, opus56)
			}

			// The new model is the one it now resumes on.
			p.setBackground()
			r.rel.set("opus", "claude/claude-opus-6")
			r.restart()
			r.turn(modelChat)
			r.wantLaunch(opus56, true)
		})
	}
}

// Requirement 4: a compaction that changes neither the model nor the prompt
// leaves the process alone. An exact configured model needs no question.
func TestConversationModel_CompactionWithoutChangeKeepsTheProcess(t *testing.T) {
	for name, asks := range map[string]int{"opus": 1, "claude-opus-5-5": 0} {
		t.Run(name, func(t *testing.T) {
			r := newModelRig(t)
			r.model = name
			r.restart()
			r.turn(modelChat)
			r.launches()
			p := r.proc(modelChat)
			r.compact(modelChat)
			r.turn(modelChat)
			if l := r.launches(); len(l) != 0 || p.wasClosed() || len(p.wasSwitchedTo()) != 0 {
				t.Errorf("launches=%d closed=%v switches=%v, want none", len(l), p.wasClosed(), p.wasSwitchedTo())
			}
			if len(r.rel.resolved) != asks {
				t.Errorf("asked the release %d times what %q means, want %d", len(r.rel.resolved), name, asks)
			}
		})
	}
}

// Requirement 4 over 1: a chat compacted, then a gateway restart before its
// next turn. That turn runs on the configured name, also when the model had
// not moved yet at the compaction.
func TestConversationModel_CompactedThenRestartedFollowsTheName(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.compact(modelChat)
	r.rel.set("opus", opus56)
	r.restart()
	r.launches()
	r.turn(modelChat)
	r.wantLaunch("opus", true)
	if got := r.ag.SessionModel(modelChat); got != opus56 {
		t.Errorf("SessionModel = %q, want %q", got, opus56)
	}
}

// A changed prompt still restarts the process, once, and the launch follows
// the name. With background work the restart waits, and the model moves
// without waiting.
func TestConversationModel_CompactionWithPromptChange(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.rel.set("opus", opus56)
	r.prompt = "v2"
	r.launches()
	r.compact(modelChat)
	r.turn(modelChat)
	r.wantLaunch("opus", true)

	r.rel.set("opus", "claude/claude-opus-6")
	r.prompt = "v3"
	p := r.proc(modelChat)
	p.setBackground(delegator.RunningSubagent{ID: "t1", Kind: delegator.SubagentKindCommand})
	if err := r.dm.compactKeepingWork(r.ag, modelChat); err != nil {
		t.Fatal(err)
	}
	if p.wasClosed() || !slices.Equal(p.wasSwitchedTo(), []string{"claude/claude-opus-6"}) {
		t.Errorf("closed=%v switches=%v; want the live process moved", p.wasClosed(), p.wasSwitchedTo())
	}
	p.setBackground()
	r.waitClosed(p)
}

// compactKeepingWork is the agent's own compact_session: it compacts while
// background work runs, which a plain /compact refuses on a changed prompt.
func (m *DelegatedManager) compactKeepingWork(a *Agent, sk string) error {
	_, err := a.compactSession(context.Background(), sk, false, compactDeferRestart)
	return err
}

func (r *modelRig) waitClosed(p *movingModelBackend) {
	r.t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !p.wasClosed(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatal("the backend never restarted")
		}
	}
}

// A process that refuses the switch restarts instead, but not under running
// background work, and a turn it runs meanwhile does not hold the chat to the
// old model again.
func TestConversationModel_RefusedMoveRestartsWhenIdle(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.rel.set("opus", opus56)
	r.restart()
	r.turn(modelChat)
	r.launches()
	p := r.proc(modelChat)
	p.setBackground(delegator.RunningSubagent{ID: "t1", Kind: delegator.SubagentKindCommand})
	r.rel.mu.Lock()
	r.rel.setModelErr = errors.New("check_failed")
	r.rel.mu.Unlock()

	r.compact(modelChat)
	r.turn(modelChat)
	if p.wasClosed() {
		t.Fatal("the restart killed the background work")
	}
	p.setBackground()
	r.waitClosed(p)
	r.turn(modelChat)
	r.wantLaunch("opus", true)

	// Idle: at once.
	r.rel.set("opus", "claude/claude-opus-6")
	r.compact(modelChat)
	r.turn(modelChat)
	r.wantLaunch("opus", true)
}

// When the installed release cannot say what the name means, the process is
// asked to switch to the name as it knows it.
func TestConversationModel_UnresolvedNameGoesToTheProcess(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.rel.set("opus", opus56)
	r.restart()
	r.turn(modelChat)
	r.rel.mu.Lock()
	r.rel.resolveErr = errors.New("timed out")
	r.rel.mu.Unlock()
	r.compact(modelChat)
	if got := r.proc(modelChat).wasSwitchedTo(); !slices.Equal(got, []string{"opus"}) {
		t.Errorf("switched to %v, want the name", got)
	}
}

// Requirement 5: when the agent's configured model changes, its open chats
// follow the new setting on their next launch, also from an exact id back to
// the family name.
func TestConversationModel_ConfigChangeWins(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{"opus", "fable"}, {"opus", "claude-opus-5-6"}, {"claude-opus-5-5", "opus"},
	} {
		t.Run(tc.from+" to "+tc.to, func(t *testing.T) {
			r := newModelRig(t)
			r.model = tc.from
			r.restart()
			r.turn(modelChat)
			r.rel.set("opus", opus56)
			r.model = tc.to
			r.restart()
			r.launches()
			r.turn(modelChat)
			r.wantLaunch(tc.to, true)
		})
	}
}

// Requirement 6: a /model override wins over the conversation's model, and
// survives compaction and restart. Clearing it returns the chat to the
// configured name, never to the model the override ran on, not even to one of
// the configured family that its live process still runs a turn on.
func TestConversationModel_OverrideWins(t *testing.T) {
	for _, override := range []string{"claude-fable-5-1", "claude-opus-4-8"} {
		t.Run(override, func(t *testing.T) {
			r := newModelRig(t)
			r.turn(modelChat)
			r.launches()
			if err := r.ag.SetModel(context.Background(), modelChat, override, "", "", nil, override); err != nil {
				t.Fatal(err)
			}
			r.restart() // before any turn on it
			r.turn(modelChat)
			r.wantLaunch(override, true)
			r.compact(modelChat)
			r.restart()
			r.turn(modelChat)
			r.wantLaunch(override, true)
			if got := r.ag.SessionOverrides(modelChat)[session.MetaKeyModel]; got != override {
				t.Errorf("override = %q after a compaction and a restart", got)
			}

			r.ag.SetSessionModel(modelChat, "", "", "", nil)
			r.turn(modelChat) // still the override's live process
			r.restart()
			r.launches()
			r.turn(modelChat)
			r.wantLaunch("opus", true)
		})
	}
}

// An override given as a name keeps its chat on the exact model too, and
// follows the name at the compaction. /model with the configured name moves a
// held chat at once.
func TestConversationModel_OverrideByName(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	if err := r.ag.SetModel(context.Background(), modelChat, "sonnet", "", "", nil, "sonnet"); err != nil {
		t.Fatal(err)
	}
	r.turn(modelChat)
	r.rel.set("sonnet", "claude/claude-sonnet-5-6")
	r.rel.set("opus", opus56)
	r.restart()
	r.launches()
	r.turn(modelChat)
	r.wantLaunch("claude/claude-sonnet-5-5", true)
	r.compact(modelChat)
	r.turn(modelChat)
	if got := r.ag.SessionModel(modelChat); got != "claude/claude-sonnet-5-6" {
		t.Errorf("model after the compaction = %q, want sonnet 5.6", got)
	}

	const held = "test-agent/c2"
	r.rel.set("opus", opus55)
	r.turn(held)
	r.rel.set("opus", opus56)
	if err := r.ag.SetModel(context.Background(), held, "opus", "", "", nil, "opus"); err != nil {
		t.Fatal(err)
	}
	r.restart()
	r.launches()
	r.turn(held)
	r.wantLaunch("opus", true)
}

// Requirement 6: the model a chat runs on is never shown or stored as an
// override, neither in the process that saw it nor after a restart.
func TestConversationModel_IsNoOverride(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	for range 2 {
		if o := r.ag.SessionOverrides(modelChat); len(o) != 0 {
			t.Errorf("overrides = %v, want none", o)
		}
		if v, err := r.idx.GetSessionMetadata(modelChat, session.MetaKeyModel); err != nil || v != "" {
			t.Errorf("stored override = %q, %v; want none", v, err)
		}
		if got := r.ag.SessionModel(modelChat); got != opus55 {
			t.Errorf("SessionModel = %q, want %q", got, opus55)
		}
		r.restart()
	}
	// Clearing overrides that do not include a model keeps the chat's model.
	r.ag.SetSessionThinking(modelChat, "on") // not effort: that starts a backend on a goroutine
	r.ag.ClearAllSessionOverrides(modelChat)
	r.rel.set("opus", opus56)
	r.launches()
	r.turn(modelChat)
	r.wantLaunch(opus55, true)
}

// Requirement 7: a model the backend itself fell back to after a refusal is
// kept while the gateway runs, by the chat and its forks, but not across a
// gateway restart, also when a process was relaunched on it meanwhile.
func TestConversationModel_FallbackIsTemporary(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.rel.set("opus", opus56)
	p := r.proc(modelChat)
	r.rel.mu.Lock()
	p.refuse = true
	r.rel.mu.Unlock()
	r.turn(modelChat)
	if got := r.ag.SessionModel(modelChat); got != opus48 {
		t.Fatalf("SessionModel = %q, want the fallback %q", got, opus48)
	}
	r.launches()

	fork, ok, err := r.ag.ForkSession(context.Background(), modelChat, session.BranchOptions{BranchType: "spawn"})
	if err != nil || !ok {
		t.Fatalf("ForkSession: ok=%v err=%v", ok, err)
	}
	r.turn(fork)
	r.wantLaunch(opus48, true)

	r.dm.BounceSession(modelChat)
	r.turn(modelChat)
	r.wantLaunch(opus48, true)

	r.restart()
	r.turn(modelChat)
	r.wantLaunch(opus55, true)
	r.turn(fork)
	r.wantLaunch(opus55, true)
}

// Requirement 7: the <synthetic> sentinel is no model.
func TestConversationModel_SyntheticIsNotRecorded(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	p := r.proc(modelChat)
	p.sendToPaneFn = func(_ context.Context, _ string, h *mockHandler) (*delegator.TurnResult, error) {
		res := &delegator.TurnResult{Text: "API error", Model: SyntheticModel, Usage: &delegator.TurnUsage{}}
		h.OnTurnComplete(res)
		return res, nil
	}
	r.turn(modelChat)
	r.rel.set("opus", opus56)
	r.restart()
	r.launches()
	r.turn(modelChat)
	r.wantLaunch(opus55, true)
}

// Requirement 8: a remembered model that no longer launches, whether Start
// fails or the process dies before it is ready, costs the chat that model and
// not its history: it resumes on the configured name.
func TestConversationModel_RetiredModelKeepsTheHistory(t *testing.T) {
	for _, how := range []string{"start", "init"} {
		t.Run(how, func(t *testing.T) {
			r := newModelRig(t)
			r.turn(modelChat)
			r.rel.set("opus", opus56)
			r.rel.unlaunch[opus55] = how
			var notices []string
			r.restart()
			r.dm.SystemNoticeFunc = func(_, text string) { notices = append(notices, text) }
			r.launches()
			r.turn(modelChat)
			l := r.launches()
			if len(l) != 2 || l[0].Model != opus55 || l[1].Model != "opus" {
				t.Fatalf("launches = %+v, want %s then opus", l, opus55)
			}
			if l[1].ResumeSessionID == "" || l[1].ResumeSessionID != l[0].ResumeSessionID {
				t.Errorf("second launch resumes %q, want %q", l[1].ResumeSessionID, l[0].ResumeSessionID)
			}
			if len(notices) != 0 {
				t.Errorf("the chat was told its history is gone: %q", notices)
			}
			r.restart()
			r.turn(modelChat)
			r.wantLaunch(opus56, true)
		})
	}
}

// A transcript that is gone starts a new conversation, which follows the name.
func TestConversationModel_LostTranscriptFollowsTheName(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.rel.set("opus", opus56)
	r.restart()
	r.launches()
	newBackend := r.dm.NewBackend
	r.dm.NewBackend = func() (delegator.Delegator, error) {
		be, err := newBackend()
		return &noTranscriptBackend{be.(*movingModelBackend)}, err
	}
	r.turn(modelChat)
	l := r.launches()
	if last := l[len(l)-1]; last.Model != "opus" || last.ResumeSessionID != "" {
		t.Errorf("last launch: model %q resume %q, want opus and none", last.Model, last.ResumeSessionID)
	}
}

type noTranscriptBackend struct{ *movingModelBackend }

func (b *noTranscriptBackend) Start(ctx context.Context, opts delegator.StartOptions) error {
	err := b.movingModelBackend.Start(ctx, opts)
	if opts.ResumeSessionID != "" {
		return errors.New("no conversation found")
	}
	return err
}

// Requirement 9: a backend that does not declare the capability launches as
// before: on the model it reported while the gateway runs, on the configured
// name after a restart; a compaction switches nothing.
func TestConversationModel_OtherBackendsUnchanged(t *testing.T) {
	r := newModelRig(t)
	r.caps[delegator.CapConversationModel] = delegator.No("test")
	r.restart()
	r.turn(modelChat)
	r.rel.set("opus", opus56)
	r.launches()
	r.dm.BounceSession(modelChat)
	r.turn(modelChat)
	r.wantLaunch(opus55, true)
	p := r.proc(modelChat)
	r.compact(modelChat)
	if got := p.wasSwitchedTo(); len(got) != 0 || p.wasClosed() {
		t.Errorf("compaction switched %v, closed=%v; want nothing", got, p.wasClosed())
	}
	r.restart()
	r.turn(modelChat)
	r.wantLaunch("opus", true)
	if v, _ := r.idx.GetSessionMetadata(modelChat, session.MetaKeyConversationModel); v != "" {
		t.Errorf("recorded %q for a backend without the capability", v)
	}
}

// A spawn given its own model resumes on what that name meant when it ran,
// and never on the chat's model.
func TestConversationModel_SpawnWithItsOwnModel(t *testing.T) {
	r := newModelRig(t)
	r.turn(modelChat)
	r.launches()
	const spawn = modelChat + "/b5"
	r.dm.SetCharacterSpawnBranch(spawn, "sonnet", "")
	r.turn(spawn)
	r.wantLaunch("sonnet", false)
	r.rel.set("sonnet", "claude/claude-sonnet-5-6")
	r.restart()
	r.dm.SetCharacterSpawnBranch(spawn, "sonnet", "")
	r.turn(spawn)
	r.wantLaunch("claude/claude-sonnet-5-5", true)
}
