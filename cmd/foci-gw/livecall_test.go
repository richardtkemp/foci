package main

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/delegator/accounting"
	"foci/internal/jitmemory"
	"foci/internal/livecall"
	"foci/internal/secrets"
	"foci/internal/tools"
	"foci/internal/turnevent"
	"foci/internal/usercmd"
	"foci/internal/workspace"
)

// TestLiveCallHandoffIsCapturedInjection proves a call's handoff becomes an
// injected voice_call turn in the call's chat that never steers into a
// running turn (its reply must be captured) and skips the ask hold, and that
// an injection the inbox refuses still reports back to the call, once, with
// an error, so its pending handoff does not hang.
func TestLiveCallHandoffIsCapturedInjection(t *testing.T) {
	rec := &envRecorder{}
	ag := idleAgent(t, rec)
	p := setupParams{ctx: context.Background(), connMgr: chitConnMgr{}}
	type result struct {
		reply string
		err   error
	}
	results := make(chan result, 2)
	handoff := liveCallHandoff(ag, p, "clutch", "clutch/c1")
	if err := handoff("Task: check the phone", func(r string, err error) { results <- result{r, err} }); err != nil {
		t.Fatalf("handoff: %v", err)
	}
	env := rec.last(t)
	if env.Inject == nil || env.Inject.Trigger != agent.TriggerVoiceCall {
		t.Fatalf("envelope = %+v, want a voice_call injection", env)
	}
	if !env.Inject.SkipHolds || env.Text != "" {
		t.Errorf("SkipHolds=%v Text=%q: a captured handoff must skip the ask hold and never steer", env.Inject.SkipHolds, env.Text)
	}
	if env.SessionKey != "clutch/c1" {
		t.Errorf("session = %q", env.SessionKey)
	}
	env.Inject.Refused()
	env.Inject.Refused()
	r := <-results
	if !errors.Is(r.err, errInjectionRefused) || r.reply != "" {
		t.Errorf("refused result = %+v", r)
	}
	select {
	case r := <-results:
		t.Errorf("a second result arrived: %+v", r)
	default:
	}
}

// TestBookLiveCall proves a call is booked in the cost ledger as the seconds
// its realtime session was open, rounded up, at Fish's $1.20 an hour, and a
// call that never connected is not booked.
func TestBookLiveCall(t *testing.T) {
	ledger, _, err := accounting.Open(filepath.Join(t.TempDir(), "api.db"), accounting.Options{})
	if err != nil {
		t.Fatal(err)
	}
	accounting.SetLive(ledger)
	t.Cleanup(func() { accounting.SetLive(nil); _ = ledger.Close() })
	start := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	sum := livecall.Summary{Connected: start, Ended: start.Add(61*time.Second + 200*time.Millisecond), Reason: livecall.EndHangup,
		Usage: livecall.Usage{InputTokens: 15000, OutputTokens: 40}}
	bookLiveCall("clutch", "clutch/c1", "call-1", config.DefaultVoiceCallModel, sum)
	bookLiveCall("clutch", "clutch/c1", "call-2", config.DefaultVoiceCallModel, livecall.Summary{Ended: start, Reason: livecall.EndProvider})

	turn := accounting.MintTurnID("clutch/c1", accounting.KindCall, start)
	usd, unpriced, err := ledger.TurnCost(turn)
	if err != nil {
		t.Fatal(err)
	}
	if want := 62 * 1.20 / 3600; unpriced != 0 || math.Abs(usd-want) > 1e-9 {
		t.Errorf("call cost = $%v (%d unpriced), want $%v for 62 s", usd, unpriced, want)
	}
	if usd2, _, _ := ledger.TurnCost(accounting.MintTurnID("clutch/c1", accounting.KindCall, time.Time{})); usd2 != 0 {
		t.Errorf("a never-connected call was booked: $%v", usd2)
	}
}

// TestLiveCallShellUsesShellJobRules proves the call's shell runs only what
// the agent's own rules allow outright: a command they would put to the user
// is refused with their reason, and an allowed one runs with the configured
// timeout and returns its status and output.
func TestLiveCallShellUsesShellJobRules(t *testing.T) {
	ag := &agent.Agent{}
	if liveCallShell(ag, "s", config.ResolvedVoiceCall{}) != nil {
		t.Fatal("an agent with no shell-job runner got a shell")
	}
	var gotTimeout time.Duration
	ag.ShellJobs = &tools.ShellJobEnv{
		Check: func(_, cmd string) tools.ShellJobCheck {
			if cmd == "date" {
				return tools.ShellJobCheck{Verdict: tools.ShellJobAllow}
			}
			return tools.ShellJobCheck{Verdict: tools.ShellJobAsk, Reason: "no auto-approve rule of this agent allows the command"}
		},
		Run: func(_ context.Context, cmd string, timeout time.Duration) usercmd.Result {
			gotTimeout = timeout
			return usercmd.Result{Command: cmd, State: usercmd.StateExited, ExitCode: 0, Output: "Wed 16 Dec", ForAgent: "Wed 16 Dec"}
		},
	}
	sh := liveCallShell(ag, "s", config.ResolvedVoiceCall{ShellTimeout: 3 * time.Minute})
	if ok, why := sh.Check("rm -rf x"); ok || !strings.Contains(why, "no auto-approve rule") {
		t.Errorf("check = %v %q", ok, why)
	}
	if ok, _ := sh.Check("date"); !ok {
		t.Error("an allowed command was refused")
	}
	if out := sh.Run(context.Background(), "date"); !strings.Contains(out, "Wed 16 Dec") {
		t.Errorf("output = %q", out)
	}
	if gotTimeout != 3*time.Minute {
		t.Errorf("timeout = %v", gotTimeout)
	}
}

// TestLiveCallInstructions proves the voice model's prompt is the agent's
// character files followed by the voice instructions, and that
// instructions = "none" leaves the character files alone.
func TestLiveCallInstructions(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "character"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "character", "SOUL.md"), []byte("I am Clutch."), 0o644); err != nil {
		t.Fatal(err)
	}
	ag := &agent.Agent{Bootstrap: workspace.NewBootstrap(dir, nil)}
	got := liveCallInstructions(ag, config.ResolvedVoiceCall{}, nil)
	if !strings.HasPrefix(got, "I am Clutch.") || !strings.Contains(got, "# Live voice call") {
		t.Errorf("instructions = %q", got)
	}
	if got := liveCallInstructions(ag, config.ResolvedVoiceCall{Instructions: "none"}, nil); got != "I am Clutch." {
		t.Errorf("instructions with none = %q", got)
	}
}

// TestLiveCallHostNeedsKey proves calls are offered only while the realtime
// key is in secrets.toml (by the endpoint host's name, fish.api_key), and a
// call's setup reads the live [voice_call] config.
func TestLiveCallHostNeedsKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.toml")
	if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
		t.Fatal(err)
	}
	empty, err := secrets.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	keyed := filepath.Join(t.TempDir(), "secrets.toml")
	if err := os.WriteFile(keyed, []byte("[fish]\napi_key = \"k\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	withKey, err := secrets.Load(keyed)
	if err != nil {
		t.Fatal(err)
	}
	lead := 200
	resolved := &config.ResolvedAgentConfig{VoiceCall: config.ResolvedVoiceCall{
		Endpoint: config.DefaultVoiceCallEndpoint, Model: config.DefaultVoiceCallModel,
		SilenceTimeout: time.Minute, MaxToolCalls: 2, ContextMessages: 5, MaxResultChars: 900,
		TranscriptHold: 3 * time.Second, Eagerness: "low", Language: "en-GB",
		TranscriptionLanguage: "en", AudioLeadMs: &lead,
	}}
	ag := &agent.Agent{}
	p := setupParams{acfg: config.AgentConfig{ID: "clutch"}, resolvedLive: config.NewLiveValue(resolved), store: empty, ctx: context.Background()}
	if newLiveCallHost(ag, p, nil).CanCall() {
		t.Error("calls offered with no key")
	}
	p.store = withKey
	host := newLiveCallHost(ag, p, nil)
	if !host.CanCall() {
		t.Fatal("calls not offered with fish.api_key set")
	}
	var asked int
	var shown int
	setup, err := host.Prepare(livecall.Request{SessionKey: "clutch/c1", CallID: "x", InputRate: 16000,
		ToolEvent: func(turnevent.Event) { shown++ },
		Recent: func(n int) []livecall.ContextMessage {
			asked = n
			return []livecall.ContextMessage{{User: true, Text: "hi"}}
		}})
	if err != nil {
		t.Fatal(err)
	}
	if asked != 5 || len(setup.Context) != 1 {
		t.Errorf("context: asked %d, got %d", asked, len(setup.Context))
	}
	if setup.SilenceTimeout != time.Minute || setup.MaxToolCalls != 2 || setup.MaxResultChars != 900 || setup.InputRate != 16000 || setup.OutputRate != livecall.OutputRate {
		t.Errorf("setup = %+v", setup)
	}
	if setup.Handoff == nil {
		t.Error("no handoff")
	}
	// #3476 R3: the app's tool-event sink reaches the call, and its log
	// lines are redacted.
	if setup.ToolEvent == nil || setup.Redact == nil {
		t.Fatal("the call has no tool-event sink or no redaction")
	}
	setup.ToolEvent(turnevent.ToolCall{Name: "x"})
	if shown != 1 {
		t.Errorf("tool events reaching the app = %d, want 1", shown)
	}
	// #3473: the call's tunables come from the live [voice_call] too.
	tn := setup.Tuning
	if setup.TranscriptHold != 3*time.Second || tn.Eagerness != "low" || tn.Language != "en-GB" ||
		tn.TranscriptionLanguage != "en" || tn.AudioLeadMs == nil || *tn.AudioLeadMs != 200 || tn.Thinking != nil || tn.NoBackchannel != nil {
		t.Errorf("tuning = %+v, hold %v", tn, setup.TranscriptHold)
	}
}

// TestLiveCallJITSwitch proves [voice_call] jit = false keeps JIT memory out
// of calls for an agent whose JIT engine is wired (#3473), and true lets it
// run (CallJIT still checks [jit_memory]).
func TestLiveCallJITSwitch(t *testing.T) {
	ag := &agent.Agent{JIT: jitmemory.New(jitmemory.Deps{AgentID: "clutch"})}
	if liveCallJIT(ag, "clutch/c1", config.ResolvedVoiceCall{JIT: false}) != nil {
		t.Error("jit = false still runs JIT memory in calls")
	}
	if liveCallJIT(ag, "clutch/c1", config.ResolvedVoiceCall{JIT: true}) == nil {
		t.Error("jit = true does not run JIT memory in calls")
	}
	if liveCallJIT(&agent.Agent{}, "clutch/c1", config.ResolvedVoiceCall{JIT: true}) != nil {
		t.Error("an agent with no JIT engine got JIT in calls")
	}
}

// fakeRealtime records what reaches the realtime service.
type fakeRealtime struct {
	livecall.Realtime
	texts []string
}

func (f *fakeRealtime) AddMessage(_, text string) error { f.texts = append(f.texts, text); return nil }
func (f *fakeRealtime) AddToolOutput(_, out string) error {
	f.texts = append(f.texts, out)
	return nil
}

// TestRedactingRealtime proves the agent's secrets are redacted from every
// text foci adds to the third-party realtime conversation.
func TestRedactingRealtime(t *testing.T) {
	f := &fakeRealtime{}
	r := redactingRealtime{Realtime: f, redact: func(s string) string { return strings.ReplaceAll(s, "s3cret", "[redacted]") }}
	_ = r.AddMessage("system", "key s3cret")
	_ = r.AddToolOutput("c", "token s3cret")
	for _, s := range f.texts {
		if strings.Contains(s, "s3cret") {
			t.Errorf("secret reached the service: %q", s)
		}
	}
}
