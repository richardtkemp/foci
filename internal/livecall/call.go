package livecall

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Audio rates (PCM16 mono). The realtime service accepts 8 to 48 kHz input;
// the app's mic default is the rate it already captures at for hands-free
// voice, and the agent's audio is the service's default output rate.
const (
	DefaultInputRate = 16000
	OutputRate       = 24000
	MinRate          = 8000
	MaxRate          = 48000
)

// AnnounceRetry is how often a result waiting to be spoken retries its
// response.create (the service ignores one while the agent talks or waits for
// tools): protocol pacing, not a setting. How long an agent line waits for the
// caller line before it is Setup.TranscriptHold ([voice_call]
// transcript_hold).
const AnnounceRetry = time.Second

// Roles of a transcript line.
const (
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Call end reasons, as the app sees them in its "closed" message.
const (
	EndHangup   = "hangup"   // the caller hung up or the app's socket went
	EndSilence  = "silence"  // no caller speech for Setup.SilenceTimeout
	EndProvider = "provider" // the realtime service ended the conversation
	EndShutdown = "shutdown" // foci is stopping
)

// Line is one finished utterance of the call.
type Line struct {
	Role string // RoleUser or RoleAssistant
	Text string
}

// ContextMessage is one earlier chat message, given to the voice model at the
// start of a call.
type ContextMessage struct {
	User bool
	Text string
}

// ToolFunc runs one of the agent's foci tools for the voice model.
type ToolFunc func(ctx context.Context, args json.RawMessage) (string, error)

// ShellRunner runs the voice model's shell commands.
type ShellRunner struct {
	// Check judges a command by the agent's own rules: ok when an
	// auto-approve rule allows it; otherwise why says what stops it. A
	// command that would need an approval is refused (#3465 R4: voice cannot
	// answer an approval).
	Check func(command string) (ok bool, why string)
	// Run runs an allowed command to its end, bounded by its own timeout,
	// and returns its output (exit status included).
	Run func(ctx context.Context, command string) string
}

// HandoffFunc runs prompt as a turn in the call's chat on the agent's normal
// backend, queued behind the chat's other turns. done is called once with the
// turn's reply when it has run, on any goroutine. An error means the turn was
// not queued.
type HandoffFunc func(prompt string, done func(reply string, err error)) error

// JITFunc runs just-in-time memory on one transcript line and returns the
// notes to give the voice model ("" = none).
type JITFunc func(ctx context.Context, line Line) string

// Summary is what a finished call reports to its host.
type Summary struct {
	// Connected is when the realtime conversation started (billing starts
	// at session.created); zero when it never did. Ended is when it closed.
	Connected, Ended time.Time
	Reason           string
	// Unsent are the transcript lines no handoff carried to the agent.
	Unsent []Line
	// Usage is the summed token counts the service reported.
	Usage Usage
}

// Setup is everything one call needs. The host (the gateway) builds it per
// call from the agent and the live config.
type Setup struct {
	// Dial opens the realtime conversation with sess.
	Dial func(ctx context.Context, sess SessionConfig) (Realtime, error)
	// Instructions are the voice model's whole system prompt.
	Instructions string
	Voice        string
	// Tuning are the service's optional session settings.
	Tuning     Tuning
	InputRate  int
	OutputRate int
	// Context are the chat's recent messages, oldest first, given to the
	// model as one system message at the start.
	Context []ContextMessage

	// Tools are the host tools (HostTools) the agent has, by name.
	Tools map[string]ToolFunc
	// Shell is nil when the agent cannot run shell commands from a call.
	Shell *ShellRunner
	// ShellWait is how long a shell command runs before it moves to the
	// background.
	ShellWait time.Duration
	// Handoff is nil when the chat cannot take handoffs.
	Handoff HandoffFunc
	// JIT is nil when just-in-time memory is off.
	JIT JITFunc

	// Transcript writes one finished line into the chat.
	Transcript func(Line)
	// Finished reports the ended call (cost, unsent transcript).
	Finished func(Summary)

	// SilenceTimeout hangs up after this long with no caller speech.
	SilenceTimeout time.Duration
	// MaxToolCalls bounds the tool calls (handoff not counted) the model
	// makes for one caller request; past it a call is refused with a hint
	// to answer or hand off.
	MaxToolCalls int
	// MaxResultChars caps a tool result or handoff reply given to the model.
	MaxResultChars int
	// AnnounceRetry is how often a result waiting to be spoken retries its
	// response.create while the agent is idle (the service ignores one sent
	// while the agent talks or waits for tools).
	AnnounceRetry time.Duration
	// TranscriptHold is the longest an agent line waits for the caller line
	// before it (the caller's transcript often arrives after the agent has
	// started answering), so the chat shows them in order.
	TranscriptHold time.Duration
}

// Control is one JSON control message to the app (docs/LIVE-CALL.md).
type Control struct {
	Type       string `json:"type"`
	CallID     string `json:"callId,omitempty"`
	InputRate  int    `json:"inputRate,omitempty"`
	OutputRate int    `json:"outputRate,omitempty"`
	State      string `json:"state,omitempty"`
	Pending    *int   `json:"pending,omitempty"`
	Role       string `json:"role,omitempty"`
	Text       string `json:"text,omitempty"`
	Reason     string `json:"reason,omitempty"`
	Message    string `json:"message,omitempty"`
}

// Control message types and states.
const (
	CtlReady     = "ready"
	CtlInterrupt = "interrupt"
	CtlState     = "state"
	CtlHandoffs  = "handoffs"
	CtlCaption   = "caption"
	CtlClosed    = "closed"
	CtlError     = "error"

	StateListening = "listening"
	StateSpeaking  = "speaking"
)

// Caller is the app side of a call. Both methods must not block for long:
// the call's loop calls them.
type Caller interface {
	SendAudio(pcm []byte)
	SendControl(c Control)
}

// Call is one live call.
type Call struct {
	setup  Setup
	caller Caller

	rtMu sync.Mutex
	rt   Realtime // nil until connected

	// results carries finished work (tool results, handoff replies, notes)
	// back to the loop goroutine.
	results chan func()
	hangup  chan struct{}
	hangMu  sync.Once

	// Loop-goroutine state.
	responding       bool // between response.created and response.done
	speaking         bool // the agent's audio of this response has started
	bargedIn         bool // the caller interrupted: drop audio until the next response
	callerSpeaking   bool
	toolsOutstanding int       // function calls not yet answered
	toolCalls        int       // tool calls since the caller last spoke
	announce         bool      // a result waits to be spoken
	announceSent     bool      // response.create sent for it, response.created not yet seen
	announceAt       time.Time // when that response.create went
	handoffs         int       // handoffs running
	unsent           []Line
	heldAgent        []Line // agent lines waiting for the caller line before them
	callerPending    int    // caller turns whose transcript has not come
	heldSince        time.Time
	usage            Usage
}

// New prepares a call; Run starts it.
func New(setup Setup, caller Caller) *Call {
	return &Call{setup: setup, caller: caller, results: make(chan func(), 64), hangup: make(chan struct{})}
}

// AppendAudio forwards caller audio to the realtime conversation; audio sent
// before it is connected is dropped.
func (c *Call) AppendAudio(pcm []byte) {
	c.rtMu.Lock()
	rt := c.rt
	c.rtMu.Unlock()
	if rt != nil {
		_ = rt.AppendAudio(pcm)
	}
}

// Hangup ends the call (the caller hung up); safe to call more than once.
func (c *Call) Hangup() { c.hangMu.Do(func() { close(c.hangup) }) }

// post hands fn to the loop goroutine. After the call has ended nothing reads
// results; post then drops fn rather than block.
func (c *Call) post(fn func()) {
	select {
	case c.results <- fn:
	default:
		// The loop is gone or badly behind: drop rather than block a
		// tool goroutine. A dropped result was for a call that ended.
		callLog.Warnf("call result dropped (loop not reading)")
	}
}

// Run connects and runs the call to its end, then reports it through
// Setup.Finished. It returns the end reason. ctx ending is a shutdown.
func (c *Call) Run(ctx context.Context, callID string) string {
	s := c.setup
	sum := Summary{}
	defer func() {
		sum.Ended = time.Now()
		sum.Unsent = append(append([]Line(nil), c.unsent...), c.heldAgent...)
		sum.Usage = c.usage
		if s.Finished != nil {
			s.Finished(sum)
		}
	}()

	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	sess := SessionConfig{
		Instructions:     s.Instructions,
		Tools:            declaredTools(c.has),
		InputRate:        s.InputRate,
		OutputRate:       s.OutputRate,
		Voice:            s.Voice,
		TranscribeCaller: true,
		Tuning:           s.Tuning,
	}
	rt, err := s.Dial(callCtx, sess)
	if err != nil {
		callLog.Warnf("call %s: connect: %v", callID, err)
		c.caller.SendControl(Control{Type: CtlError, Message: "the voice service is unavailable"})
		c.caller.SendControl(Control{Type: CtlClosed, Reason: EndProvider})
		sum.Reason = EndProvider
		return EndProvider
	}
	sum.Connected = time.Now()
	defer func() { _ = rt.Close() }()
	if ctxText := contextMessage(s.Context, s.MaxResultChars); ctxText != "" {
		_ = rt.AddMessage("system", ctxText)
	}
	c.rtMu.Lock()
	c.rt = rt
	c.rtMu.Unlock()
	c.caller.SendControl(Control{Type: CtlReady, CallID: callID, InputRate: s.InputRate, OutputRate: s.OutputRate})
	c.caller.SendControl(Control{Type: CtlState, State: StateListening})

	silence := time.NewTimer(s.SilenceTimeout)
	defer silence.Stop()
	resetSilence := func() {
		if !silence.Stop() {
			select {
			case <-silence.C:
			default:
			}
		}
		silence.Reset(s.SilenceTimeout)
	}
	tick := time.NewTicker(c.tickEvery())
	defer tick.Stop()

	end := func(reason string) string {
		sum.Reason = reason
		c.caller.SendControl(Control{Type: CtlClosed, Reason: reason})
		return reason
	}
	for {
		select {
		case <-ctx.Done():
			return end(EndShutdown)
		case <-c.hangup:
			return end(EndHangup)
		case <-silence.C:
			return end(EndSilence)
		case fn := <-c.results:
			fn()
			c.maybeAnnounce()
		case <-tick.C:
			c.flushHeld(false)
			c.maybeAnnounce()
		case ev, ok := <-rt.Events():
			if !ok {
				if err := rt.Err(); err != nil {
					callLog.Warnf("call %s: realtime ended: %v", callID, err)
				}
				c.caller.SendControl(Control{Type: CtlError, Message: "the voice service ended the call"})
				return end(EndProvider)
			}
			switch ev.Type {
			case EvSpeechStarted, EvSpeechStopped:
				resetSilence()
			}
			c.handle(callCtx, ev)
			c.maybeAnnounce()
		}
	}
}

// tickEvery is the loop's housekeeping interval: the announce retry and the
// transcript hold, whichever is finer.
func (c *Call) tickEvery() time.Duration {
	d := c.setup.AnnounceRetry
	if h := c.setup.TranscriptHold; h > 0 && (d <= 0 || h < d) {
		d = h
	}
	if d <= 0 {
		d = time.Second
	}
	return d
}

// has reports whether the call offers the tool name.
func (c *Call) has(name string) bool {
	switch name {
	case ToolHandoff:
		return c.setup.Handoff != nil
	case ToolShell:
		return c.setup.Shell != nil
	}
	_, ok := c.setup.Tools[name]
	return ok
}

func (c *Call) realtime() Realtime {
	c.rtMu.Lock()
	defer c.rtMu.Unlock()
	return c.rt
}

// handle applies one realtime event (loop goroutine).
func (c *Call) handle(ctx context.Context, ev Event) {
	switch ev.Type {
	case EvSpeechStarted:
		c.callerSpeaking = true
		c.toolCalls = 0
		c.caller.SendControl(Control{Type: CtlInterrupt})
		// Audio of the interrupted response can still be in flight: after the
		// app has flushed its playback it must not play (docs/LIVE-CALL.md).
		c.bargedIn = true
		if c.speaking {
			c.speaking = false
			c.caller.SendControl(Control{Type: CtlState, State: StateListening})
		}
	case EvSpeechStopped:
		c.callerSpeaking = false
		c.callerPending++
		if c.callerPending == 1 {
			c.heldSince = time.Now()
		}
	case EvResponseCreated:
		c.responding = true
		c.bargedIn = false
		if c.announceSent {
			c.announce, c.announceSent = false, false
		}
	case EvAudioDelta:
		if c.bargedIn {
			return
		}
		if !c.speaking {
			c.speaking = true
			c.caller.SendControl(Control{Type: CtlState, State: StateSpeaking})
		}
		c.caller.SendAudio(ev.Audio)
	case EvAudioTranscriptDone:
		c.line(Line{Role: RoleAssistant, Text: ev.Transcript})
	case EvCallerTranscript:
		if c.callerPending > 0 {
			c.callerPending--
		}
		c.line(Line{Role: RoleUser, Text: ev.Transcript})
		c.flushHeld(c.callerPending == 0)
		if c.callerPending > 0 {
			c.heldSince = time.Now()
		}
	case EvFunctionCallDone:
		c.toolsOutstanding++
		c.runTool(ctx, ev)
	case EvResponseDone:
		c.responding = false
		c.usage.TotalTokens += ev.Usage.TotalTokens
		c.usage.InputTokens += ev.Usage.InputTokens
		c.usage.OutputTokens += ev.Usage.OutputTokens
		if c.speaking {
			c.speaking = false
			c.caller.SendControl(Control{Type: CtlState, State: StateListening})
		}
		if ev.Status == StatusFailed {
			callLog.Warnf("realtime response failed")
		}
	case EvError:
		if ev.Error != nil {
			callLog.Warnf("realtime error: %s: %s", ev.Error.Code, ev.Error.Message)
		}
	}
}

// line takes one finished utterance: it goes into the chat (agent lines wait
// for a caller line still being transcribed), to the unsent transcript, to
// the caption, and to JIT memory.
func (c *Call) line(l Line) {
	l.Text = strings.TrimSpace(l.Text)
	if l.Text == "" {
		return
	}
	if l.Role == RoleAssistant && c.callerPending > 0 {
		c.heldAgent = append(c.heldAgent, l)
		return
	}
	c.emit(l)
}

// emit publishes one line in order.
func (c *Call) emit(l Line) {
	c.unsent = append(c.unsent, l)
	if c.setup.Transcript != nil {
		c.setup.Transcript(l)
	}
	c.caller.SendControl(Control{Type: CtlCaption, Role: l.Role, Text: l.Text})
	if c.setup.JIT != nil {
		jit := c.setup.JIT
		go func() {
			// The host bounds the run (JIT memory's own run_timeout).
			if note := jit(context.Background(), l); note != "" {
				c.post(func() {
					if rt := c.realtime(); rt != nil {
						_ = rt.AddMessage("system", c.cap(note))
					}
				})
			}
		}()
	}
}

// flushHeld releases held agent lines: all of them when force (their caller
// line has come), else those held past TranscriptHold.
func (c *Call) flushHeld(force bool) {
	if len(c.heldAgent) == 0 {
		return
	}
	if !force && (c.setup.TranscriptHold <= 0 || time.Since(c.heldSince) < c.setup.TranscriptHold) {
		return
	}
	if !force {
		// The caller line never came: stop waiting for it.
		c.callerPending = 0
	}
	held := c.heldAgent
	c.heldAgent = nil
	for _, l := range held {
		c.emit(l)
	}
}

// toolDeadline bounds one tool call. The service fails the agent's turn when
// a tool result takes more than 120 s (Fish Realtime, "Tool calls"); the
// margin leaves time to send the timeout as the result.
const toolDeadline = 110 * time.Second

// cap shortens s to MaxResultChars.
func (c *Call) cap(s string) string {
	n := c.setup.MaxResultChars
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + " [cut]"
}

// answer sends a tool result back (loop goroutine).
func (c *Call) answer(callID, output string) {
	if c.toolsOutstanding > 0 {
		c.toolsOutstanding--
	}
	if rt := c.realtime(); rt != nil {
		_ = rt.AddToolOutput(callID, c.cap(output))
	}
}

// runTool starts one function call. Its result reaches the model through
// answer on the loop goroutine.
func (c *Call) runTool(ctx context.Context, ev Event) {
	name, callID := ev.Name, ev.CallID
	args := json.RawMessage(ev.Arguments)
	if name == ToolHandoff {
		c.startHandoff(callID, args)
		return
	}
	if !c.has(name) {
		c.answer(callID, "Refused: there is no tool named "+name+" in this call.")
		return
	}
	c.toolCalls++
	if max := c.setup.MaxToolCalls; max > 0 && c.toolCalls > max {
		c.answer(callID, fmt.Sprintf("Refused: %d tool calls for this request already. Answer the user now with what you have, or hand the task off.", max))
		return
	}
	if name == ToolShell {
		c.startShell(ctx, callID, args)
		return
	}
	fn := c.setup.Tools[name]
	hostArgs, refusal, ok := HostArgs(name, args)
	if !ok {
		c.answer(callID, "Refused: "+refusal+".")
		return
	}
	go func() {
		tctx, cancel := context.WithTimeout(ctx, toolDeadline)
		defer cancel()
		out, err := fn(tctx, hostArgs)
		if err != nil {
			out = "Error: " + err.Error()
		} else if strings.TrimSpace(out) == "" {
			out = "(no output)"
		}
		c.post(func() { c.answer(callID, out) })
	}()
}

// startShell runs a shell command: its result is the call's answer when it
// ends within ShellWait, else it moves to the background and its result is
// added later as a system message that the model is asked to speak.
func (c *Call) startShell(ctx context.Context, callID string, args json.RawMessage) {
	var p struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.Command) == "" {
		c.answer(callID, "Refused: command is required.")
		return
	}
	if ok, why := c.setup.Shell.Check(p.Command); !ok {
		c.answer(callID, "Refused: "+why+". A command that needs approval cannot run in a call; hand it off instead.")
		return
	}
	done := make(chan string, 1)
	go func() { done <- c.setup.Shell.Run(context.WithoutCancel(ctx), p.Command) }()
	go func() {
		t := time.NewTimer(c.setup.ShellWait)
		defer t.Stop()
		select {
		case out := <-done:
			c.post(func() { c.answer(callID, out) })
			return
		case <-t.C:
		}
		c.post(func() {
			c.answer(callID, "The command is still running in the background; its result will arrive as a system message.")
		})
		out := <-done
		c.post(func() {
			c.addResult(fmt.Sprintf("The shell command %q has finished:\n%s", p.Command, out))
		})
	}()
}

// handoffPrompt is the turn prompt of one handoff: the task, then the call's
// transcript that no earlier handoff carried.
func handoffPrompt(task string, lines []Line) string {
	var b strings.Builder
	b.WriteString("[Live voice call] The voice agent in a live call with the user handed you this task. ")
	b.WriteString("Your reply goes back into the call, where the voice agent reads it and tells the user the gist; it also stays in this chat. ")
	b.WriteString("Keep it short and plain: no tables or code unless the user needs them in the chat.\n\nTask: ")
	b.WriteString(strings.TrimSpace(task))
	if len(lines) > 0 {
		b.WriteString("\n\nCall transcript since your last turn:\n")
		b.WriteString(FormatLines(lines))
	}
	return b.String()
}

// FormatLines renders transcript lines as "User: ..." / "Agent: ..." lines.
func FormatLines(lines []Line) string {
	var b strings.Builder
	for _, l := range lines {
		who := "User"
		if l.Role == RoleAssistant {
			who = "Agent"
		}
		b.WriteString(who)
		b.WriteString(": ")
		b.WriteString(l.Text)
		b.WriteString("\n")
	}
	return strings.TrimRight(b.String(), "\n")
}

// startHandoff queues a handoff turn and answers the call at once (#3465
// R5: the service needs every tool result within 120 s, and a turn can take
// far longer).
func (c *Call) startHandoff(callID string, args json.RawMessage) {
	if c.setup.Handoff == nil {
		c.answer(callID, "Refused: handoff is not available in this call.")
		return
	}
	var p struct {
		Task string `json:"task"`
	}
	if err := json.Unmarshal(args, &p); err != nil || strings.TrimSpace(p.Task) == "" {
		c.answer(callID, "Refused: task is required.")
		return
	}
	// The held agent lines belong before the handoff in the transcript.
	c.flushHeld(true)
	prompt := handoffPrompt(p.Task, c.unsent)
	task := p.Task
	err := c.setup.Handoff(prompt, func(reply string, err error) {
		c.post(func() {
			c.handoffs--
			pending := c.handoffs
			c.caller.SendControl(Control{Type: CtlHandoffs, Pending: &pending})
			if err != nil {
				c.addResult(fmt.Sprintf("The handoff of the task %q failed: %v", task, err))
				return
			}
			reply = strings.TrimSpace(reply)
			if reply == "" {
				reply = "(the agent finished without a reply)"
			}
			c.addResult(fmt.Sprintf("Handoff result for the task %q:\n%s", task, reply))
		})
	})
	if err != nil {
		c.answer(callID, "Refused: the agent could not take the task: "+err.Error())
		return
	}
	c.unsent = nil
	c.handoffs++
	pending := c.handoffs
	c.caller.SendControl(Control{Type: CtlHandoffs, Pending: &pending})
	c.answer(callID, "Accepted. The agent is working on it; the result will arrive as a system message.")
}

// addResult adds late work to the conversation and asks the model to speak
// it (phase 0: a system message alone is never spoken).
func (c *Call) addResult(text string) {
	if rt := c.realtime(); rt != nil {
		_ = rt.AddMessage("system", c.cap(text))
	}
	c.announce = true
	c.announceSent = false
}

// maybeAnnounce sends response.create for a waiting result while the agent is
// idle: not answering, not waiting for tool results, and the caller not
// talking. Until the service confirms with response.created, the tick
// retries.
func (c *Call) maybeAnnounce() {
	if !c.announce || c.responding || c.toolsOutstanding > 0 || c.callerSpeaking {
		return
	}
	if c.announceSent && time.Since(c.announceAt) < c.setup.AnnounceRetry {
		return
	}
	if rt := c.realtime(); rt != nil {
		_ = rt.CreateResponse()
		c.announceSent = true
		c.announceAt = time.Now()
	}
}

// contextMessage renders the chat's recent messages as the system message a
// call starts with, keeping the newest within maxChars.
func contextMessage(msgs []ContextMessage, maxChars int) string {
	if len(msgs) == 0 {
		return ""
	}
	lines := make([]string, 0, len(msgs))
	for _, m := range msgs {
		text := strings.TrimSpace(m.Text)
		if text == "" {
			continue
		}
		who := "Agent"
		if m.User {
			who = "User"
		}
		lines = append(lines, who+": "+text)
	}
	// Keep the newest lines that fit.
	total := 0
	start := len(lines)
	for start > 0 {
		n := utf8.RuneCountInString(lines[start-1]) + 1
		if maxChars > 0 && total+n > maxChars {
			break
		}
		total += n
		start--
	}
	if start == len(lines) {
		return ""
	}
	return "The latest messages of this chat before the call (earlier calls included):\n" + strings.Join(lines[start:], "\n")
}

// Request is what the app knows about a call it is starting; the host turns
// it into a Setup.
type Request struct {
	SessionKey string // the chat's session
	CallID     string
	InputRate  int
	// Recent returns the chat's newest limit messages, oldest first.
	Recent func(limit int) []ContextMessage
	// Transcript writes one finished line into the chat.
	Transcript func(Line)
}

// Host is an agent's side of its live calls, built by the gateway.
type Host struct {
	// Available reports whether the agent can take a call now (the
	// realtime service's key is configured).
	Available func() bool
	// Prepare builds one call's Setup. An error means no call can start.
	Prepare func(req Request) (Setup, error)
}

// CanCall reports whether h can take a call now; a nil Host cannot.
func (h *Host) CanCall() bool { return h != nil && h.Available != nil && h.Available() }
