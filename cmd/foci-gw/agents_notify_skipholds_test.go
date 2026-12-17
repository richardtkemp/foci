package main

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"foci/internal/agent"
	"foci/internal/session"
	"foci/internal/tools"
	"foci/internal/workspace"
)

// envRecorder records the envelopes an agent's Enqueue sees (by session).
type envRecorder struct {
	mu   sync.Mutex
	envs []agent.Envelope
}

func (r *envRecorder) observe(env agent.Envelope) {
	r.mu.Lock()
	r.envs = append(r.envs, env)
	r.mu.Unlock()
}

func (r *envRecorder) last(t *testing.T) agent.Envelope {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.envs) == 0 {
		t.Fatal("no envelope reached Enqueue")
	}
	return r.envs[len(r.envs)-1]
}

// idleAgent is an agent whose inbox is never started: an envelope Enqueue
// accepts stays queued and never runs, so a test can drive its hooks itself.
func idleAgent(t *testing.T, rec *envRecorder) *agent.Agent {
	t.Helper()
	idx, err := session.NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("NewSessionIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	ag := &agent.Agent{
		Sessions:  session.NewStore(t.TempDir()),
		Tools:     tools.NewRegistry(),
		Bootstrap: workspace.NewBootstrap(t.TempDir(), nil),
		Model:     "test-model",
	}
	ag.SessionIndex = idx
	ag.SetEnqueueObserver(rec.observe)
	return ag
}

// TestSkipHolds_Classification pins which deliveries skip the injection holds
// (#3114, Dick 2026-11-14): within one agent, a message or an async tool
// result ("async_notify", "depth_results") and send_to_session between its
// own sessions; never a delivery to another agent, and never another trigger
// (tmux_watch here; wakes, cron, foci send and webhooks do not come through
// these constructors).
func TestSkipHolds_Classification(t *testing.T) {
	clutchRec, scoutRec := &envRecorder{}, &envRecorder{}
	clutch, scout := idleAgent(t, clutchRec), idleAgent(t, scoutRec)
	resolver := func(id string) *agentInstance {
		switch id {
		case "clutch":
			return &agentInstance{id: "clutch", ag: clutch}
		case "scout":
			return &agentInstance{id: "scout", ag: scout}
		}
		return nil
	}
	cm := chitConnMgr{}
	ctx := context.Background()
	n := newAsyncNotifier(func() *agent.Agent { return clutch }, "clutch", resolver, ctx, cm, nil)

	check := func(name string, rec *envRecorder, wantSkip bool, wantText string) {
		t.Helper()
		env := rec.last(t)
		if env.Inject == nil {
			t.Fatalf("%s: not an injection", name)
		}
		if env.Inject.SkipHolds != wantSkip {
			t.Errorf("%s: SkipHolds = %v, want %v", name, env.Inject.SkipHolds, wantSkip)
		}
		if env.Text != wantText {
			t.Errorf("%s: Text = %q, want %q", name, env.Text, wantText)
		}
	}

	n.InjectToAgent("clutch/c1", "bg result", "", "async_notify")
	check("async result, own session", clutchRec, true, "bg result")

	n.InjectToAgent("clutch/c1", "watch fired", "", "tmux_watch")
	check("tmux_watch, own session", clutchRec, false, "")

	n.InjectToAgent("scout/c42", "for scout", "", "async_notify")
	check("async_notify to another agent", scoutRec, false, "")

	n.InjectToAgentThen("clutch/c1", "[DEPTH RESULTS] x", "depth_results", func(bool) {})
	check("depth results, own session", clutchRec, true, "[DEPTH RESULTS] x")

	n.InjectAgentMessage("clutch/c2", "to sibling", "clutch/c1", tools.NewAgentOrigin("clutch/c1", "to sibling"))
	check("reply_to=caller target, own agent (captured: never steers)", clutchRec, true, "")

	n.InjectAgentMessage("scout/c42", "to scout", "clutch/c1", tools.NewAgentOrigin("clutch/c1", "to scout"))
	check("reply_to=caller target, other agent", scoutRec, false, "")

	sn := newSessionNotifyFn(resolver, ctx, cm, "session_notify", nil)
	origin := tools.NewAgentOrigin("clutch/c1", "hi")
	sn("clutch/c3", "to own session", &origin)
	check("session_notify, own agent", clutchRec, true, "to own session")
	sn("scout/c42", "to scout session", &origin)
	check("session_notify, other agent", scoutRec, false, "")

	// The text a steer folds in is origin.SteerText, when the sender gave
	// one (the message without its [[NO_RESPONSE]] instruction, #3114).
	steered := tools.NewAgentOrigin("clutch/c1", "hi")
	steered.SteerText = "fold variant"
	sn("clutch/c3", "standalone variant", &steered)
	check("session_notify with a fold variant", clutchRec, true, "fold variant")
	n.InjectAgentMessage("clutch/c1", "standalone variant", "", steered)
	check("spawn message with a fold variant", clutchRec, true, "fold variant")
	n.InjectAgentMessage("scout/c42", "standalone variant", "", steered)
	check("fold variant to another agent (never steers)", scoutRec, false, "")
}

// TestSkipHolds_SteeredMarksDelivered: a steered [SPAWN RESULT] still counts
// as delivered for the restart store (Dick, Q41), and the message's chit
// fires with it — the work the injection's Run would have done around a turn
// of its own.
func TestSkipHolds_SteeredMarksDelivered(t *testing.T) {
	rec := &envRecorder{}
	clutch := idleAgent(t, rec)
	resolver := func(id string) *agentInstance {
		if id == "clutch" {
			return &agentInstance{id: "clutch", ag: clutch}
		}
		return nil
	}
	n := newAsyncNotifier(func() *agent.Agent { return clutch }, "clutch", resolver, context.Background(), chitConnMgr{}, nil)

	var delivered []bool
	n.InjectToAgentThen("clutch/c1", "[SPAWN RESULT] done", "async_notify", func(ok bool) { delivered = append(delivered, ok) })
	env := rec.last(t)
	if env.Inject.Steered == nil {
		t.Fatal("no Steered hook on a [SPAWN RESULT] within the agent")
	}
	env.Inject.Steered()
	if len(delivered) != 1 || !delivered[0] {
		t.Fatalf("done calls = %v after a steer, want [true]", delivered)
	}

	chits := newChitRecorder()
	deliverToSessionChatThen(clutch, agent.WithSkipHolds(context.Background()), "async_notify", chitConnMgr{}, "clutch", "clutch/c1", "msg",
		newAgentChit(chits.deliver, tools.NewAgentOrigin("clutch/c9", "from spawn")), "", nil)
	rec.last(t).Inject.Steered()
	if got := chits.snapshot(); len(got) != 1 || got[0].chat != "clutch/c1" {
		t.Fatalf("chits after a steer = %+v, want one on clutch/c1", got)
	}
}

// TestSkipHolds_SessionTree: a send_to_session message within one session
// tree skips the injection holds whatever agent each side runs as (#3215,
// Dick 2026-12-01: "steer sends to spawns, not to other agents. i.e. steer
// within a session tree, not outside one"); one to another agent's session
// outside the tree keeps them.
func TestSkipHolds_SessionTree(t *testing.T) {
	camRec, codexRec := &envRecorder{}, &envRecorder{}
	cam, codex := idleAgent(t, camRec), idleAgent(t, codexRec)
	resolver := func(id string) *agentInstance {
		switch id {
		case "cam":
			return &agentInstance{id: "cam", ag: cam}
		case "codex":
			return &agentInstance{id: "codex", ag: codex}
		}
		return nil
	}
	const (
		camChat    = "cam/c3215"
		codexSpawn = "codex/ixspawn/i3215001" // cam's spawn, run as codex
		codexChat  = "codex/c3215"            // a codex chat no spawn of cam's
	)
	tools.Spawns.Add(camChat, tools.RunningSpawn{ID: "spawn-t3215", BranchKey: codexSpawn, Agent: "codex"}, func() {})
	t.Cleanup(func() { tools.Spawns.Stop(camChat) })

	check := func(name string, rec *envRecorder, wantSkip bool, wantText string) {
		t.Helper()
		env := rec.last(t)
		if env.Inject == nil {
			t.Fatalf("%s: not an injection", name)
		}
		if env.Inject.SkipHolds != wantSkip {
			t.Errorf("%s: SkipHolds = %v, want %v", name, env.Inject.SkipHolds, wantSkip)
		}
		if env.Text != wantText {
			t.Errorf("%s: Text = %q, want %q", name, env.Text, wantText)
		}
	}
	ctx, cm := context.Background(), chitConnMgr{}

	// reply_to=session, cam's chat -> its codex spawn, and back.
	sn := newSessionNotifyFn(resolver, ctx, cm, "session_notify", nil)
	fromCam := tools.NewAgentOrigin(camChat, "ruling")
	sn(codexSpawn, "ruling", &fromCam)
	check("session_notify, parent to cross-agent spawn", codexRec, true, "ruling")
	fromSpawn := tools.NewAgentOrigin(codexSpawn, "question")
	sn(camChat, "question", &fromSpawn)
	check("session_notify, cross-agent spawn to parent", camRec, true, "question")

	// Outside the tree: unchanged.
	sn(codexChat, "to codex chat", &fromCam)
	check("session_notify, another agent's chat outside the tree", codexRec, false, "")

	// reply_to=caller from the codex spawn to its parent (codex's notifier).
	n := newAsyncNotifier(func() *agent.Agent { return codex }, "codex", resolver, ctx, cm, nil)
	n.InjectAgentMessage(camChat, "q", codexSpawn, tools.NewAgentOrigin(codexSpawn, "q"))
	check("reply_to=caller target, cross-agent spawn to parent (captured: never steers)", camRec, true, "")
	n.InjectAgentMessage(camChat, "standalone", "", tools.AgentOrigin{SessionKey: codexSpawn, AgentID: "codex", SteerText: "fold"})
	check("agent message within the tree, with a fold variant", camRec, true, "fold")

	// From a codex chat outside the tree to cam: unchanged.
	n.InjectAgentMessage(camChat, "q", codexChat, tools.NewAgentOrigin(codexChat, "q"))
	check("reply_to=caller target, outside the tree", camRec, false, "")
}

// TestOnInjectTaken (#3447): taken fires once, when the session takes the
// injection, before the turn's body runs, or before the steer's own work
// when it is steered instead; never twice. A depth fan-in hands its leaves'
// spawns over there, so the [DEPTH RESULTS] turn's prompt already sees them.
func TestOnInjectTaken(t *testing.T) {
	var order []string
	env := agent.Envelope{Inject: &agent.InjectMeta{
		Run:     func() { order = append(order, "run") },
		Steered: func() { order = append(order, "steered") },
	}}
	onInjectTaken(func() { order = append(order, "taken") })(&env)
	env.Inject.Run()
	env.Inject.Steered()
	if want := []string{"taken", "run", "steered"}; !slices.Equal(order, want) {
		t.Fatalf("order = %v, want %v", order, want)
	}

	// A steered delivery through the notifier: taken, then done.
	rec := &envRecorder{}
	clutch := idleAgent(t, rec)
	resolver := func(id string) *agentInstance {
		if id == "clutch" {
			return &agentInstance{id: "clutch", ag: clutch}
		}
		return nil
	}
	n := newAsyncNotifier(func() *agent.Agent { return clutch }, "clutch", resolver, context.Background(), chitConnMgr{}, nil)
	var calls []string
	n.InjectToAgentTakenThen("clutch/c1", "[DEPTH RESULTS] x", "depth_results",
		func() { calls = append(calls, "taken") },
		func(ok bool) { calls = append(calls, fmt.Sprintf("done %v", ok)) })
	if len(calls) != 0 {
		t.Fatalf("hooks fired at enqueue: %v", calls)
	}
	rec.last(t).Inject.Steered()
	if want := []string{"taken", "done true"}; !slices.Equal(calls, want) {
		t.Fatalf("calls after a steer = %v, want %v", calls, want)
	}
}

// TestSkipHolds_Broadcast: a broadcast (#3486, Dick 2026-12-17: "arrives
// instantly") skips the injection holds and steers with its fold text to
// ANOTHER agent's session too, where a plain send_to_session keeps them.
func TestSkipHolds_Broadcast(t *testing.T) {
	clutchRec, scoutRec := &envRecorder{}, &envRecorder{}
	clutch, scout := idleAgent(t, clutchRec), idleAgent(t, scoutRec)
	resolver := func(id string) *agentInstance {
		switch id {
		case "clutch":
			return &agentInstance{id: "clutch", ag: clutch}
		case "scout":
			return &agentInstance{id: "scout", ag: scout}
		}
		return nil
	}
	sn := newSessionNotifyFn(resolver, context.Background(), chitConnMgr{}, "session_notify", nil)

	plain := tools.NewAgentOrigin("clutch/c1", "hi")
	plain.SteerText = "fold variant"
	sn("scout/c42", "standalone", &plain)
	if env := scoutRec.last(t); env.Inject == nil || env.Inject.SkipHolds {
		t.Fatalf("plain cross-agent message: SkipHolds = %v, want false (control)", env.Inject != nil && env.Inject.SkipHolds)
	}

	bc := plain
	bc.Broadcast = true
	sn("scout/c42", "standalone", &bc)
	env := scoutRec.last(t)
	if env.Inject == nil || !env.Inject.SkipHolds {
		t.Fatalf("broadcast to another agent: SkipHolds not set")
	}
	if env.Text != "fold variant" {
		t.Errorf("broadcast to another agent: Text = %q, want the fold variant", env.Text)
	}
}
