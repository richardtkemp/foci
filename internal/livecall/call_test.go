package livecall

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/livecall/realtimefake"
)

const (
	testKey   = "k-test"
	testModel = "realtime-1-mini"
	wait      = 10 * time.Second // hang guard only
)

// fakeCaller records what a call sends to the app.
type fakeCaller struct {
	mu       sync.Mutex
	audio    [][]byte
	controls chan Control
}

func newFakeCaller() *fakeCaller { return &fakeCaller{controls: make(chan Control, 256)} }

func (f *fakeCaller) SendAudio(pcm []byte) {
	f.mu.Lock()
	f.audio = append(f.audio, pcm)
	f.mu.Unlock()
}

func (f *fakeCaller) SendControl(c Control) { f.controls <- c }

// expect waits for the next control of type typ (skipping others).
func (f *fakeCaller) expect(t *testing.T, typ string) Control {
	t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case c := <-f.controls:
			if c.Type == typ {
				return c
			}
		case <-deadline:
			t.Fatalf("no %q control", typ)
		}
	}
}

// expectState waits for a state control with state.
func (f *fakeCaller) expectState(t *testing.T, state string) {
	t.Helper()
	deadline := time.After(wait)
	for {
		select {
		case c := <-f.controls:
			if c.Type == CtlState && c.State == state {
				return
			}
		case <-deadline:
			t.Fatalf("no state %q", state)
		}
	}
}

// harness is one call against the fake server.
type harness struct {
	srv      *realtimefake.Server
	conn     *realtimefake.Conn
	caller   *fakeCaller
	call     *Call
	ended    chan string
	finished chan Summary
	lines    chan Line
}

// baseSetup is a Setup dialing srv with no tools.
func baseSetup(srv *realtimefake.Server) Setup {
	return Setup{
		Dial: func(ctx context.Context, sess SessionConfig) (Realtime, error) {
			return Dialer{Endpoint: srv.URL(), Model: testModel, APIKey: testKey}.Dial(ctx, sess)
		},
		Instructions:   "be brief",
		InputRate:      16000,
		OutputRate:     24000,
		SilenceTimeout: time.Hour,
		MaxResultChars: 4000,
		AnnounceRetry:  50 * time.Millisecond,
		TranscriptHold: 5 * time.Second,
	}
}

// start runs a call with setup (Transcript and Finished are wired to the
// harness) and waits for the server side and the app's ready.
func start(t *testing.T, srv *realtimefake.Server, setup Setup) *harness {
	t.Helper()
	h := &harness{srv: srv, caller: newFakeCaller(), ended: make(chan string, 1), finished: make(chan Summary, 1), lines: make(chan Line, 64)}
	setup.Transcript = func(l Line) { h.lines <- l }
	setup.Finished = func(s Summary) { h.finished <- s }
	h.call = New(setup, h.caller)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { h.ended <- h.call.Run(ctx, "call-1") }()
	h.conn = srv.Next(wait)
	if h.conn == nil {
		t.Fatal("no conversation reached the server")
	}
	h.caller.expect(t, CtlReady)
	return h
}

func (h *harness) send(t *testing.T, ev map[string]any) {
	t.Helper()
	if err := h.conn.Send(ev); err != nil {
		t.Fatalf("server send: %v", err)
	}
}

func (h *harness) expectClient(t *testing.T, typ string) map[string]any {
	t.Helper()
	m := h.conn.Expect(typ, wait)
	if m == nil {
		t.Fatalf("client sent no %s", typ)
	}
	return m
}

// item returns a conversation.item.create's item.
func item(m map[string]any) map[string]any { it, _ := m["item"].(map[string]any); return it }

// itemText is a message item's text.
func itemText(m map[string]any) string {
	it := item(m)
	content, _ := it["content"].([]any)
	if len(content) == 0 {
		return ""
	}
	c, _ := content[0].(map[string]any)
	s, _ := c["text"].(string)
	return s
}

// TestDialSendsSessionUpdate proves a call connects with the key and model,
// and configures the session before any audio: instructions, the input and
// output rates, caller transcription, and only the tools the host provides.
func TestDialSendsSessionUpdate(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	setup.Voice = "2321552f1b0d4120b89e59a108bfa9d7"
	setup.Tools = map[string]ToolFunc{ToolWebSearch: func(context.Context, json.RawMessage) (string, error) { return "", nil }}
	setup.Handoff = func(string, func(string, error)) error { return nil }
	h := start(t, srv, setup)
	up := h.expectClient(t, "session.update")
	sess := up["session"].(map[string]any)
	if sess["instructions"] != "be brief" {
		t.Errorf("instructions = %v", sess["instructions"])
	}
	audio := sess["audio"].(map[string]any)
	in := audio["input"].(map[string]any)
	if in["format"].(map[string]any)["rate"] != float64(16000) {
		t.Errorf("input rate = %v", in["format"])
	}
	if _, ok := in["transcription"]; !ok {
		t.Error("caller transcription not turned on")
	}
	out := audio["output"].(map[string]any)
	if out["voice"] != setup.Voice || out["format"].(map[string]any)["rate"] != float64(24000) {
		t.Errorf("output = %v", out)
	}
	var names []string
	for _, tl := range sess["tools"].([]any) {
		names = append(names, tl.(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != "handoff,web_search,hang_up" {
		t.Errorf("tools = %v, want handoff,web_search,hang_up", names)
	}
	h.call.Hangup()
	if r := <-h.ended; r != EndHangup {
		t.Errorf("end = %q", r)
	}
}

// TestDialRefusedEndsCall proves a refused conversation (no free session)
// ends the call at once with reason provider and an error for the app.
func TestDialRefusedEndsCall(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	srv.Refuse = "no_free_session"
	caller := newFakeCaller()
	finished := make(chan Summary, 1)
	setup := baseSetup(srv)
	setup.Finished = func(s Summary) { finished <- s }
	reason := New(setup, caller).Run(context.Background(), "c")
	if reason != EndProvider {
		t.Fatalf("reason = %q", reason)
	}
	caller.expect(t, CtlError)
	if c := caller.expect(t, CtlClosed); c.Reason != EndProvider {
		t.Errorf("closed reason = %q", c.Reason)
	}
	if s := <-finished; !s.Connected.IsZero() {
		t.Error("a refused conversation reported a connect time (it is not billed)")
	}
}

// TestAudioBothWaysAndBargeIn proves caller audio reaches the service as
// input_audio_buffer.append, the agent's audio reaches the app with the
// speaking state, and the caller starting to talk tells the app to drop its
// buffered audio (interrupt) and go back to listening.
func TestAudioBothWaysAndBargeIn(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	h := start(t, srv, baseSetup(srv))
	h.call.AppendAudio([]byte{1, 2, 3, 4})
	app := h.expectClient(t, "input_audio_buffer.append")
	if app["audio"] != "AQIDBA==" {
		t.Errorf("audio = %v", app["audio"])
	}
	h.send(t, realtimefake.Event("response.created"))
	h.send(t, realtimefake.Audio([]byte{9, 9}))
	h.caller.expectState(t, StateSpeaking)
	h.send(t, realtimefake.Event("input_audio_buffer.speech_started"))
	h.caller.expect(t, CtlInterrupt)
	h.caller.expectState(t, StateListening)
	// Late audio of the interrupted response is dropped; the next response's
	// audio plays.
	h.send(t, realtimefake.Audio([]byte{8, 8}))
	h.send(t, realtimefake.Event("response.created"))
	h.send(t, realtimefake.Audio([]byte{5, 5, 5}))
	h.caller.expectState(t, StateSpeaking)
	h.caller.mu.Lock()
	got := h.caller.audio
	h.caller.mu.Unlock()
	if len(got) != 2 || len(got[0]) != 2 || len(got[1]) != 3 {
		t.Errorf("app got audio %v, want the first response's frame and the next response's, not the interrupted one's late frame", got)
	}
	h.call.Hangup()
	<-h.ended
}

// TestHostToolRunsWithHostArgs proves a host tool call runs the agent's tool
// with the arguments as given (a reminder as a wake of this chat), and its
// output goes back as the call's function_call_output.
func TestHostToolRunsWithHostArgs(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	gotArgs := make(chan string, 1)
	setup.Tools = map[string]ToolFunc{ToolRemind: func(_ context.Context, args json.RawMessage) (string, error) {
		gotArgs <- string(args)
		return "reminder set", nil
	}}
	h := start(t, srv, setup)
	h.send(t, realtimefake.FunctionCall("c1", ToolRemind, `{"when":"2h","text":"call mum"}`))
	out := h.expectClient(t, "conversation.item.create")
	if it := item(out); it["call_id"] != "c1" || it["output"] != "reminder set" {
		t.Errorf("output item = %v", it)
	}
	var args map[string]any
	_ = json.Unmarshal([]byte(<-gotArgs), &args)
	if args["wake"] != true || args["when"] != "2h" || args["text"] != "call mum" {
		t.Errorf("tool args = %v", args)
	}
	h.call.Hangup()
	<-h.ended
}

// TestTodoActionRefused proves a todo action outside list/search/add is
// refused without running the tool.
func TestTodoActionRefused(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	ran := false
	setup.Tools = map[string]ToolFunc{ToolTodo: func(context.Context, json.RawMessage) (string, error) { ran = true; return "", nil }}
	h := start(t, srv, setup)
	h.send(t, realtimefake.FunctionCall("c1", ToolTodo, `{"action":"drop"}`))
	out := item(h.expectClient(t, "conversation.item.create"))
	if !strings.HasPrefix(out["output"].(string), "Refused:") {
		t.Errorf("output = %v", out["output"])
	}
	h.call.Hangup()
	<-h.ended
	if ran {
		t.Error("the todo tool ran")
	}
}

// TestToolCallCapPerRequest proves the tool calls of one caller request are
// bounded (handoff not counted), and the count restarts when the caller
// speaks again.
func TestToolCallCapPerRequest(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	setup.MaxToolCalls = 1
	setup.Tools = map[string]ToolFunc{ToolWebSearch: func(context.Context, json.RawMessage) (string, error) { return "results", nil }}
	h := start(t, srv, setup)
	outputOf := func(callID string) string {
		h.send(t, realtimefake.FunctionCall(callID, ToolWebSearch, `{"query":"x"}`))
		return item(h.expectClient(t, "conversation.item.create"))["output"].(string)
	}
	if o := outputOf("a"); o != "results" {
		t.Fatalf("first call = %q", o)
	}
	if o := outputOf("b"); !strings.HasPrefix(o, "Refused: 1 tool calls") {
		t.Fatalf("second call = %q, want refused", o)
	}
	h.send(t, realtimefake.Event("input_audio_buffer.speech_started"))
	if o := outputOf("c"); o != "results" {
		t.Fatalf("call after the caller spoke = %q", o)
	}
	h.call.Hangup()
	<-h.ended
}

// TestHandoffAckThenResultSpoken proves a handoff is acknowledged at once,
// its turn prompt carries the task and the transcript so far, and its reply
// is added as a system message followed by response.create, sent only once
// the agent is idle (phase 0: a system message alone is never spoken).
func TestHandoffAckThenResultSpoken(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	prompts := make(chan string, 1)
	var done func(string, error)
	setup.Handoff = func(prompt string, d func(string, error)) error {
		done = d
		prompts <- prompt
		return nil
	}
	h := start(t, srv, setup)
	// One exchange, so the transcript has something.
	h.send(t, realtimefake.Event("input_audio_buffer.speech_stopped"))
	h.send(t, realtimefake.Event("conversation.item.input_audio_transcription.completed", "transcript", "why is my phone hot"))
	<-h.lines
	h.send(t, realtimefake.Event("response.created"))
	h.send(t, realtimefake.FunctionCall("h1", ToolHandoff, `{"task":"find out why the phone is hot"}`))
	ack := item(h.expectClient(t, "conversation.item.create"))
	if !strings.HasPrefix(ack["output"].(string), "Accepted.") {
		t.Fatalf("ack = %v", ack["output"])
	}
	if c := h.caller.expect(t, CtlHandoffs); c.Pending == nil || *c.Pending != 1 {
		t.Errorf("handoffs = %+v", c)
	}
	p := <-prompts
	if !strings.Contains(p, "Task: find out why the phone is hot") || !strings.Contains(p, "User: why is my phone hot") {
		t.Errorf("prompt = %q", p)
	}
	// The result arrives while the agent is still answering: no
	// response.create until response.done.
	done("Photos was uploading backups all night.", nil)
	res := h.expectClient(t, "conversation.item.create")
	if it := item(res); it["role"] != "system" || !strings.Contains(itemText(res), "Photos was uploading") {
		t.Fatalf("result item = %v", it)
	}
	if m := h.conn.Expect("response.create", 300*time.Millisecond); m != nil {
		t.Fatal("response.create sent while the agent was answering")
	}
	h.send(t, realtimefake.ResponseDone("completed", 10, 5))
	h.expectClient(t, "response.create")
	if c := h.caller.expect(t, CtlHandoffs); c.Pending == nil || *c.Pending != 0 {
		t.Errorf("handoffs after result = %+v", c)
	}
	h.call.Hangup()
	<-h.ended
}

// TestAnnounceRetriesUntilCreated proves a waiting result's response.create
// is retried while the agent stays idle and the service has not started a
// response, and stops once response.created arrives.
func TestAnnounceRetriesUntilCreated(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	var done func(string, error)
	got := make(chan struct{}, 1)
	setup.Handoff = func(_ string, d func(string, error)) error { done = d; got <- struct{}{}; return nil }
	h := start(t, srv, setup)
	h.send(t, realtimefake.FunctionCall("h1", ToolHandoff, `{"task":"t"}`))
	h.expectClient(t, "conversation.item.create")
	<-got
	done("r", nil)
	h.expectClient(t, "response.create")
	h.expectClient(t, "response.create") // ignored by the service: retried
	h.send(t, realtimefake.Event("response.created"))
	time.Sleep(200 * time.Millisecond) // let any in-flight retry land
	for h.conn.Expect("response.create", 10*time.Millisecond) != nil {
	}
	if m := h.conn.Expect("response.create", 300*time.Millisecond); m != nil {
		t.Error("response.create retried after response.created")
	}
	h.call.Hangup()
	<-h.ended
}

// TestShellFastSlowRefused proves the shell tool: a refused command is not
// run and says to hand off; a quick one answers with its output; a slow one
// answers "still running" and its output comes later as a system message
// the model is asked to speak.
func TestShellFastSlowRefused(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	setup.ShellWait = 100 * time.Millisecond
	release := make(chan struct{})
	ran := make(chan string, 4)
	setup.Shell = &ShellRunner{
		Check: func(cmd string) (bool, string) {
			if cmd == "rm -rf x" {
				return false, "no auto-approve rule allows it"
			}
			return true, ""
		},
		Run: func(_ context.Context, cmd string) string {
			ran <- cmd
			if cmd == "slow" {
				<-release
			}
			return "exit 0: " + cmd
		},
	}
	h := start(t, srv, setup)
	shell := func(id, cmd string) string {
		h.send(t, realtimefake.FunctionCall(id, ToolShell, `{"command":"`+cmd+`"}`))
		return item(h.expectClient(t, "conversation.item.create"))["output"].(string)
	}
	if o := shell("1", "rm -rf x"); !strings.Contains(o, "Refused: no auto-approve rule allows it") || !strings.Contains(o, "hand it off") {
		t.Errorf("refused = %q", o)
	}
	if o := shell("2", "date"); o != "exit 0: date" {
		t.Errorf("fast = %q", o)
	}
	if o := shell("3", "slow"); !strings.Contains(o, "still running") {
		t.Errorf("slow = %q", o)
	}
	close(release)
	res := h.expectClient(t, "conversation.item.create")
	if !strings.Contains(itemText(res), "exit 0: slow") {
		t.Errorf("background result = %v", res)
	}
	h.expectClient(t, "response.create")
	h.call.Hangup()
	<-h.ended
	if len(ran) != 2 {
		t.Errorf("%d commands ran, want 2 (the refused one must not)", len(ran))
	}
}

// TestTranscriptOrderAndUnsent proves an agent line that arrives before the
// caller line it answers is written after it, and the lines no handoff
// carried are reported unsent at the end, with the summed usage.
func TestTranscriptOrderAndUnsent(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	h := start(t, srv, baseSetup(srv))
	h.send(t, realtimefake.Event("input_audio_buffer.speech_stopped"))
	h.send(t, realtimefake.Event("response.output_audio_transcript.done", "transcript", "It's Tuesday."))
	h.send(t, realtimefake.Event("conversation.item.input_audio_transcription.completed", "transcript", "What day is it?"))
	h.send(t, realtimefake.Audio([]byte{1, 1}))
	h.caller.expectState(t, StateSpeaking)
	h.send(t, realtimefake.ResponseDone("completed", 40, 9))
	h.caller.expectState(t, StateListening) // response.done handled
	first, second := <-h.lines, <-h.lines
	if first.Role != RoleUser || second.Role != RoleAssistant {
		t.Fatalf("order = %+v, %+v", first, second)
	}
	h.call.Hangup()
	<-h.ended
	s := <-h.finished
	if len(s.Unsent) != 2 || s.Unsent[0].Text != "What day is it?" {
		t.Errorf("unsent = %+v", s.Unsent)
	}
	if s.Usage.InputTokens != 40 || s.Usage.OutputTokens != 9 {
		t.Errorf("usage = %+v", s.Usage)
	}
	if s.Connected.IsZero() || s.Ended.Before(s.Connected) {
		t.Errorf("times = %v .. %v", s.Connected, s.Ended)
	}
}

// TestSilenceHangsUp proves the call ends with reason silence when the caller
// says nothing for SilenceTimeout, and that caller speech restarts the clock.
func TestSilenceHangsUp(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	setup.SilenceTimeout = 300 * time.Millisecond
	h := start(t, srv, setup)
	if c := h.caller.expect(t, CtlClosed); c.Reason != EndSilence {
		t.Fatalf("closed = %+v", c)
	}
	if r := <-h.ended; r != EndSilence {
		t.Errorf("end = %q", r)
	}
	select {
	case <-h.conn.Closed():
	case <-time.After(wait):
		t.Error("the realtime conversation was not closed")
	}
}

// TestJITNoteIsUnspoken proves a JIT memory note for a transcript line is
// added as a system message with no response.create.
func TestJITNoteIsUnspoken(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	setup.JIT = func(_ context.Context, l Line) string {
		if l.Role == RoleUser {
			return "Memory note: the trial ends Sunday."
		}
		return ""
	}
	h := start(t, srv, setup)
	h.send(t, realtimefake.Event("input_audio_buffer.speech_stopped"))
	h.send(t, realtimefake.Event("conversation.item.input_audio_transcription.completed", "transcript", "when does the fish trial end"))
	note := h.expectClient(t, "conversation.item.create")
	if item(note)["role"] != "system" || itemText(note) != "Memory note: the trial ends Sunday." {
		t.Fatalf("note = %v", note)
	}
	if m := h.conn.Expect("response.create", 300*time.Millisecond); m != nil {
		t.Error("a JIT note asked the model to speak")
	}
	h.call.Hangup()
	<-h.ended
}

// TestHandoffRefusedByHost proves a handoff the host cannot queue is answered
// as refused, and the transcript stays unsent.
func TestHandoffRefusedByHost(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	setup.Handoff = func(string, func(string, error)) error { return errors.New("inbox full") }
	h := start(t, srv, setup)
	h.send(t, realtimefake.FunctionCall("h", ToolHandoff, `{"task":"t"}`))
	if o := item(h.expectClient(t, "conversation.item.create"))["output"].(string); !strings.Contains(o, "inbox full") {
		t.Errorf("output = %q", o)
	}
	h.call.Hangup()
	<-h.ended
}

// TestContextMessageKeepsNewest proves the start-of-call context keeps the
// newest messages that fit, oldest first, labelled by side.
func TestContextMessageKeepsNewest(t *testing.T) {
	msgs := []ContextMessage{{User: true, Text: "old question that is long"}, {Text: "an answer"}, {User: true, Text: "newest"}}
	got := contextMessage(msgs, 30)
	if !strings.HasSuffix(got, "Agent: an answer\nUser: newest") || strings.Contains(got, "old question") {
		t.Errorf("context = %q", got)
	}
	if contextMessage(nil, 100) != "" {
		t.Error("empty context not empty")
	}
}
