package ccstream

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/log"
)

// ---------------------------------------------------------------------------
// Constructor / newFromConfig
// ---------------------------------------------------------------------------

func TestNewFromConfig(t *testing.T) {
	// Verifies that newFromConfig returns a Backend with initialised channels
	// and maps, storing the cfg for later use by Start.
	t.Parallel()

	cfg := map[string]any{"model": "opus"}
	b, err := newFromConfig(cfg)
	if err != nil {
		t.Fatalf("newFromConfig: %v", err)
	}
	be, ok := b.(*Backend)
	if !ok {
		t.Fatalf("expected *Backend, got %T", b)
	}
	if be.cfg["model"] != "opus" {
		t.Errorf("cfg[model] = %v, want %q", be.cfg["model"], "opus")
	}
	if be.readyCh == nil {
		t.Error("readyCh is nil, want initialised channel")
	}
	if be.pendingPerms == nil {
		t.Error("pendingPerms is nil, want initialised map")
	}
}

func TestNewFromConfig_EmptyConfig(t *testing.T) {
	// Verifies that an empty config produces a valid backend without error.
	t.Parallel()

	b, err := newFromConfig(map[string]any{})
	if err != nil {
		t.Fatalf("newFromConfig: %v", err)
	}
	if b == nil {
		t.Fatal("expected non-nil Backend")
	}
}

func TestNewFromConfig_NilConfig(t *testing.T) {
	// Verifies that nil config is accepted (cfg will be nil but that's valid
	// before Start populates everything).
	t.Parallel()

	b, err := newFromConfig(nil)
	if err != nil {
		t.Fatalf("newFromConfig: %v", err)
	}
	if b == nil {
		t.Fatal("expected non-nil Backend")
	}
}

// ---------------------------------------------------------------------------
// Callback setters
// ---------------------------------------------------------------------------

func TestCallbackSetters(t *testing.T) {
	// Verifies that each Set* method stores the callback so it can be invoked
	// by the handler methods. We set each callback, then verify the stored
	// field is non-nil and callable.
	t.Parallel()

	b := &Backend{
		readyCh:      make(chan struct{}),
		pendingPerms: make(map[string]*pendingPermission),
		outstanding:  delegator.NewOutstandingRegistry(),
	}

	// SetPermissionPromptFunc
	var permCalled bool
	b.SetPermissionPromptFunc(func(reqID, text, summary, attachmentPath string, choices []delegator.PromptChoice) {
		permCalled = true
	})
	if b.permPromptFn == nil {
		t.Error("permPromptFn is nil after SetPermissionPromptFunc")
	}
	b.permPromptFn("", "", "", "", nil)
	if !permCalled {
		t.Error("permPromptFn was not called")
	}

	// SetOnPromptsCleared — registered via the delegator.OutstandingRegistry's onEmpty
	// hook. We exercise it by registering+resolving a prompt and asserting the
	// hook fired exactly once.
	var clearedCalled bool
	b.SetOnPromptsCleared(func() { clearedCalled = true })
	b.outstanding.Register("test-req", delegator.OutstandingPermission)
	b.outstanding.Resolve("test-req")
	if !clearedCalled {
		t.Error("SetOnPromptsCleared callback was not fired when the registry emptied")
	}

	// SetOnSessionReady
	var readyID string
	b.SetOnSessionReady(func(id string) { readyID = id })
	if b.onSessionReady == nil {
		t.Error("onSessionReady is nil after SetOnSessionReady")
	}
	b.onSessionReady("sess-123")
	if readyID != "sess-123" {
		t.Errorf("readyID = %q, want %q", readyID, "sess-123")
	}

	// SetTypingFunc
	var typingVal bool
	b.SetTypingFunc(func(v bool) { typingVal = v })
	if b.typingFunc == nil {
		t.Error("typingFunc is nil after SetTypingFunc")
	}
	b.typingFunc(true)
	if !typingVal {
		t.Error("typingFunc(true) did not set value")
	}

	// SetOnSubagentStatus
	var agentStatusText string
	b.SetOnSubagentStatus(func(detail string) { agentStatusText = detail })
	if b.agents.OnStatus == nil {
		t.Error("agents.OnStatus is nil after SetOnSubagentStatus")
	}
	b.agents.OnStatus("running")
	if agentStatusText != "running" {
		t.Errorf("agentStatusText = %q, want %q", agentStatusText, "running")
	}
}

// ---------------------------------------------------------------------------
// State methods
// ---------------------------------------------------------------------------

func TestSessionID(t *testing.T) {
	// Verifies SessionID returns the stored session ID under the mutex.
	t.Parallel()

	b := &Backend{}
	if id := b.SessionID(); id != "" {
		t.Errorf("initial SessionID = %q, want empty", id)
	}
	b.sessionID = "sess-abc"
	if id := b.SessionID(); id != "sess-abc" {
		t.Errorf("SessionID = %q, want %q", id, "sess-abc")
	}
}

func TestSessionFilePath(t *testing.T) {
	// Empty when the session id isn't known yet, or when workDir is unset —
	// there's no transcript to point at.
	t.Parallel()

	if p := (&Backend{}).SessionFilePath(); p != "" {
		t.Errorf("SessionFilePath (no id/workdir) = %q, want empty", p)
	}
	if p := (&Backend{workDir: "/home/foci/clutch"}).SessionFilePath(); p != "" {
		t.Errorf("SessionFilePath (no id) = %q, want empty", p)
	}

	// Once the session id and workdir are known, the path resolves to the CC
	// transcript under ~/.claude/projects/<slug>/<id>.jsonl — the same
	// construction ForkSession uses to locate a parent transcript.
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skipf("no home dir: %v", err)
	}
	b := &Backend{sessionID: "sess-abc", workDir: "/home/foci/clutch"}
	want := filepath.Join(home, ccProjectsRel, "-home-foci-clutch", "sess-abc.jsonl")
	if p := b.SessionFilePath(); p != want {
		t.Errorf("SessionFilePath = %q, want %q", p, want)
	}
}

func TestIsRunning(t *testing.T) {
	// Verifies IsRunning reflects the running state under the mutex.
	t.Parallel()

	b := &Backend{}
	if b.IsRunning() {
		t.Error("IsRunning = true initially, want false")
	}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()
	if !b.IsRunning() {
		t.Error("IsRunning = false after setting true")
	}
}

func TestInterrupt(t *testing.T) {
	// Verifies Interrupt sends an interrupt control request via the writer.
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{
		writer: NewWriter(nopWriteCloser{&buf}),
	}

	if err := b.Interrupt(context.Background()); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}

	line := strings.TrimSpace(buf.String())
	var got map[string]any
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got["type"] != "control_request" {
		t.Errorf("type = %v, want %q", got["type"], "control_request")
	}
}

// ---------------------------------------------------------------------------
// Turn state: beginTurn, cancelTurn, IsTurnInFlight
// ---------------------------------------------------------------------------

func TestBeginTurnAndCancel(t *testing.T) {
	// Verifies beginTurn sets turn state correctly and cancelTurn reverses it.
	t.Parallel()

	b := &Backend{}

	handler := &testHandler{
		OnText: func(text string) {},
	}
	applyHandler(b, handler)

	if !b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = false after beginTurn")
	}
	b.turnMu.Lock()
	if b.turnEvents == nil {
		t.Error("turnEvents not set after applyHandler")
	}
	if b.turnResultCh == nil {
		t.Error("turnResultCh is nil")
	}
	b.turnMu.Unlock()
	if b.sessionEvents.Load() == nil {
		t.Error("sessionEvents not set after applyHandler")
	}

	b.cancelTurn()
	if b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = true after cancelTurn")
	}
	b.turnMu.Lock()
	if b.turnEvents != nil {
		t.Error("turnEvents not nil after cancelTurn")
	}
	b.turnMu.Unlock()
}

func TestBeginTurnResetsState(t *testing.T) {
	// Verifies beginTurn resets accumulated text, tool count, and usage from
	// a prior turn.
	t.Parallel()

	b := &Backend{}

	// Simulate prior turn residue.
	b.turnText.WriteString("old text")
	b.lastUsage = &TokenUsage{InputTokens: 100}

	handler := &testHandler{}
	applyHandler(b, handler)

	b.turnMu.Lock()
	if b.turnText.String() != "" {
		t.Errorf("turnText = %q after beginTurn, want empty", b.turnText.String())
	}
	b.turnMu.Unlock()

	b.mu.Lock()
	if b.lastUsage != nil {
		t.Error("lastUsage not nil after beginTurn")
	}
	b.mu.Unlock()
}

func TestIsTurnInFlight_InitiallyFalse(t *testing.T) {
	// Verifies a fresh backend has no turn in flight.
	t.Parallel()

	b := &Backend{}
	if b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = true on fresh backend")
	}
}

// ---------------------------------------------------------------------------
// WaitForTurn
// ---------------------------------------------------------------------------

func TestWaitForTurn_NoTurn(t *testing.T) {
	// Verifies WaitForTurn returns immediately when no turn is in progress
	// (turnResultCh is nil).
	t.Parallel()

	b := &Backend{}
	if err := b.WaitForTurn(context.Background()); err != nil {
		t.Fatalf("WaitForTurn: %v", err)
	}
}

func TestWaitForTurn_SignalledByResult(t *testing.T) {
	// Verifies WaitForTurn unblocks when a result is pushed to turnResultCh.
	t.Parallel()

	b := &Backend{}
	b.turnResultCh = make(chan *ResultMessage, 1)

	// Signal completion.
	b.turnResultCh <- &ResultMessage{Subtype: "success"}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if err := b.WaitForTurn(ctx); err != nil {
		t.Fatalf("WaitForTurn: %v", err)
	}
}

func TestWaitForTurn_ContextCancellation(t *testing.T) {
	// Verifies WaitForTurn respects context cancellation when no result arrives.
	t.Parallel()

	b := &Backend{}
	b.turnResultCh = make(chan *ResultMessage, 1)
	// Do NOT send a result — WaitForTurn should block until context is cancelled.

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- b.WaitForTurn(ctx)
	}()

	cancel()

	select {
	case err := <-done:
		if err != context.Canceled {
			t.Errorf("WaitForTurn err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForTurn did not return after context cancellation")
	}
}

// ---------------------------------------------------------------------------
// sendUserMessage — internal primitive backing Inject's user-text paths
// ---------------------------------------------------------------------------

// TestSendUserMessage_WireShape verifies the internal sendUserMessage
// primitive emits a well-formed user message on the wire with the
// default queue priority (omitted, so CC defaults to "next"). Wire-shape
// coverage stays here; routing coverage lives in TestInject_*.
func TestSendUserMessage_WireShape(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{writer: NewWriter(nopWriteCloser{&buf})}

	if err := b.sendUserMessage("hello"); err != nil {
		t.Fatalf("sendUserMessage: %v", err)
	}

	line := strings.TrimSpace(buf.String())
	var got map[string]any
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got["type"] != "user" {
		t.Errorf("type = %v, want %q", got["type"], "user")
	}
	if _, present := got["priority"]; present {
		t.Errorf("priority field should be absent for default sendUserMessage, got %v", got["priority"])
	}
	msg := got["message"].(map[string]any)
	if msg["content"] != "hello" {
		t.Errorf("content = %v, want %q", msg["content"], "hello")
	}
}

// TestSendUserMessagePriority_WireShape verifies the priority-bearing
// fold primitive emits the priority field in the envelope so CC's queue can
// dequeue it ahead of default-priority items at the next mid-turn drain.
func TestSendUserMessagePriority_WireShape(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{writer: NewWriter(nopWriteCloser{&buf})}

	if err := b.sendFold(trackedInput{text: "urgent text", source: "steer"}, "now"); err != nil {
		t.Fatalf("sendFold: %v", err)
	}

	line := strings.TrimSpace(buf.String())
	var got map[string]any
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got["priority"] != "now" {
		t.Errorf("priority = %v, want %q", got["priority"], "now")
	}
}

// ---------------------------------------------------------------------------
// Inject — canonical entry point for user-role events
// ---------------------------------------------------------------------------

// TestInject_User_Idle_BeginsTurn verifies Inject(SourceUser) at idle
// dispatches to the begin-turn path: turnActive becomes true, the handler
// is installed, and the writer receives the text.
func TestInject_User_Idle_BeginsTurn(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{writer: NewWriter(nopWriteCloser{&buf})}
	handler := &testHandler{OnText: func(string) {}}
	b.AttachSessionEvents(handler.session())

	if err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source: delegator.SourceUser,
		Text:   "hello",
		Turn:   handler.turn(),
	}); err != nil {
		t.Fatalf("Inject: %v", err)
	}

	if !b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = false after begin-turn Inject; want true")
	}
	b.turnMu.Lock()
	gotTurn := b.turnEvents
	b.turnMu.Unlock()
	if gotTurn == nil {
		t.Error("turnEvents nil — Inject did not install bookkeeping")
	}
	if b.sessionEvents.Load() == nil {
		t.Error("sessionEvents nil — Inject did not install delivery")
	}
	if !strings.Contains(buf.String(), "hello") {
		t.Errorf("writer missing prompt text; got: %q", buf.String())
	}
}

// TestInject_User_Idle_WithAttachments verifies Inject routes attachments
// through the structured-content path when a turn is being begun. The
// writer should see image/document blocks alongside the text.
func TestInject_User_Idle_WithAttachments(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{writer: NewWriter(nopWriteCloser{&buf})}
	handler := &testHandler{OnText: func(string) {}}
	b.AttachSessionEvents(handler.session())

	if err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source: delegator.SourceUser,
		Text:   "describe this",
		Attachments: []delegator.Attachment{
			{MimeType: "image/png", Data: []byte{0x89, 0x50, 0x4e, 0x47}},
		},
		Turn: handler.turn(),
	}); err != nil {
		t.Fatalf("Inject: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "image") {
		t.Errorf("writer did not emit image block; got: %q", out)
	}
	if !strings.Contains(out, "describe this") {
		t.Errorf("writer missing prompt text; got: %q", out)
	}
}

// TestInject_User_InFlight_FoldsViaSendUser verifies Inject(SourceUser)
// during an in-flight turn queues the text via SendUser at default
// priority (no priority field on the wire; CC defaults to "next"). CC's
// mid-turn drain at the next tool boundary folds the message into the
// current ask() as an attachment — there is no rearm bookkeeping and
// no separate result cycle to wait for.
func TestInject_User_InFlight_FoldsViaSendUser(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{
		writer:     NewWriter(nopWriteCloser{&buf}),
		turnActive: true,
	}

	if err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source: delegator.SourceUser,
		Text:   "follow-up",
	}); err != nil {
		t.Fatalf("Inject: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "follow-up") {
		t.Errorf("writer did not see follow-up text; got: %q", out)
	}
	// Follow-up SourceUser uses default priority — no priority field on the wire.
	if strings.Contains(out, `"priority"`) {
		t.Errorf("priority field should be absent on follow-up SourceUser; got: %q", out)
	}
	// No interrupt — only Steer would do that, and we removed it from Steer too.
	if strings.Contains(out, "interrupt") {
		t.Errorf("interrupt should NOT appear; got: %q", out)
	}
}

// TestInject_System_Idle_BeginsTurn verifies Inject(SourceSystem) at idle
// begins a fresh tracked turn exactly like SourceUser: bookkeeping installed,
// prompt written.
func TestInject_System_Idle_BeginsTurn(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{writer: NewWriter(nopWriteCloser{&buf})}
	handler := &testHandler{OnText: func(string) {}}
	b.AttachSessionEvents(handler.session())

	if err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source: delegator.SourceSystem,
		Text:   "[keepalive]",
		Turn:   handler.turn(),
	}); err != nil {
		t.Fatalf("Inject: %v", err)
	}

	if !b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = false after system begin-turn Inject; want true")
	}
	if !strings.Contains(buf.String(), "[keepalive]") {
		t.Errorf("writer missing prompt text; got: %q", buf.String())
	}
}

// TestInject_System_InFlight_Rejects verifies Inject(SourceSystem) during an
// in-flight turn returns ErrTurnInFlight, writes nothing to CC, and leaves
// the running turn's bookkeeping untouched — system input never folds into
// (steers) a running turn; the caller waits for completion and retries.
func TestInject_System_InFlight_Rejects(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	existing := &delegator.TurnEvents{}
	b := &Backend{
		writer:     NewWriter(nopWriteCloser{&buf}),
		turnActive: true,
		turnEvents: existing,
	}

	err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source: delegator.SourceSystem,
		Text:   "[keepalive]",
		Turn:   &delegator.TurnEvents{},
	})
	if !errors.Is(err, delegator.ErrTurnInFlight) {
		t.Fatalf("Inject err = %v, want ErrTurnInFlight", err)
	}
	if buf.Len() != 0 {
		t.Errorf("system inject wrote to CC during in-flight turn: %q", buf.String())
	}
	b.turnMu.Lock()
	gotTurn := b.turnEvents
	b.turnMu.Unlock()
	if gotTurn != existing {
		t.Error("rejected system inject replaced the running turn's TurnEvents")
	}
}

// TestInject_Steer_InFlight_NoInterrupt_PriorityNext verifies that
// Inject(SourceSteer) during an in-flight turn does NOT call Interrupt and
// does NOT use priority "now" (which makes CC abort the in-flight ask —
// reserved for NYI aggressive-steer gating). The steer is queued at "next"
// so CC folds it into the running ask at the next tool boundary, matching
// CC's own class for user input.
func TestInject_Steer_InFlight_NoInterrupt_PriorityNext(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{
		writer:     NewWriter(nopWriteCloser{&buf}),
		turnActive: true,
	}

	if err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source: delegator.SourceSteer,
		Text:   "urgent text",
	}); err != nil {
		t.Fatalf("Inject: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "urgent text") {
		t.Errorf("Steer text missing from writer output; got: %q", out)
	}
	// Critical: NO interrupt control_request should be emitted.
	if strings.Contains(out, "interrupt") {
		t.Errorf("interrupt should NOT appear post-rearm-removal; got: %q", out)
	}
	// Priority "now" would make CC abort the in-flight ask — steers must not.
	if strings.Contains(out, `"priority":"now"`) {
		t.Errorf("steer sent at priority \"now\" (aborts the ask); want \"next\": %q", out)
	}
	if !strings.Contains(out, `"priority":"next"`) {
		t.Errorf("priority=\"next\" missing from Steer envelope; got: %q", out)
	}
}

// TestInject_Steer_InFlight_WithAttachments_FoldsBlocks verifies #2099: an
// in-flight steer carrying an image writes ONE user message at priority "next"
// whose content is the text block then the image block — the shape CC was
// probed to deliver to the model mid-turn. Before, the fold wrote text only
// and the image was silently dropped.
func TestInject_Steer_InFlight_WithAttachments_FoldsBlocks(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{
		writer:     NewWriter(nopWriteCloser{&buf}),
		turnActive: true,
	}
	if err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source:      delegator.SourceSteer,
		Text:        "look",
		Attachments: []delegator.Attachment{{MimeType: "image/png", Data: []byte("fake-png")}},
	}); err != nil {
		t.Fatalf("Inject: %v", err)
	}

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("want one stdin message, got %d: %q", len(lines), buf.String())
	}
	var got struct {
		Priority string `json:"priority"`
		UUID     string `json:"uuid"`
		Message  struct {
			Content []struct {
				Type   string `json:"type"`
				Text   string `json:"text"`
				Source *struct {
					MediaType string `json:"media_type"`
					Data      string `json:"data"`
				} `json:"source"`
			} `json:"content"`
		} `json:"message"`
	}
	if err := json.Unmarshal([]byte(lines[0]), &got); err != nil {
		t.Fatalf("invalid JSON %q: %v", lines[0], err)
	}
	if got.Priority != "next" {
		t.Errorf("priority = %q, want next", got.Priority)
	}
	if got.UUID == "" {
		t.Error("fold with attachments must stay delivery-tracked (uuid missing)")
	}
	c := got.Message.Content
	if len(c) != 2 || c[0].Type != "text" || c[0].Text != "look" || c[1].Type != "image" ||
		c[1].Source == nil || c[1].Source.MediaType != "image/png" ||
		c[1].Source.Data != base64.StdEncoding.EncodeToString([]byte("fake-png")) {
		t.Errorf("content = %+v, want [text look, image/png]", c)
	}
}

// TestFoldsAttachment pins the probe result behind the inbox's steer decision
// (#2099): images fold, a PDF does not (CC drops it mid-turn), and nothing the
// API has no block type for does either.
func TestFoldsAttachment(t *testing.T) {
	t.Parallel()
	b := &Backend{}
	for mime, want := range map[string]bool{
		"image/jpeg": true, "image/png": true, "image/gif": true, "image/webp": true,
		"application/pdf": false, "text/csv": false, "image/svg+xml": false,
	} {
		if got := b.FoldsAttachment(mime); got != want {
			t.Errorf("FoldsAttachment(%q) = %v, want %v", mime, got, want)
		}
	}
}

// TestInject_Steer_Idle_BeginsTurn verifies the edge case where a steer
// arrives at idle (race between turn end and platform queue dispatch) and
// carries turn bookkeeping (here via the legacy Handler, which the shim turns
// into a Turn): Inject degrades to a fresh begin-turn rather than calling
// Interrupt on a non-existent in-flight turn. (The Turn-less inbox shape is
// covered by TestInject_Steer_Idle_NoTurn_ReturnsErrTurnNotInFlight.)
func TestInject_Steer_Idle_BeginsTurn(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{writer: NewWriter(nopWriteCloser{&buf})}
	handler := &testHandler{OnText: func(string) {}}
	b.AttachSessionEvents(handler.session())

	if err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source: delegator.SourceSteer,
		Text:   "steer-at-idle",
		Turn:   handler.turn(),
	}); err != nil {
		t.Fatalf("Inject: %v", err)
	}

	if !b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = false after Steer-at-idle Inject; want true (degraded to begin-turn)")
	}
	if strings.Contains(buf.String(), "interrupt") {
		t.Errorf("interrupt should NOT have fired at idle; writer: %q", buf.String())
	}
}

// TestInject_Steer_Idle_NoTurn_ReturnsErrTurnNotInFlight verifies the inbox
// race fix: a steer that arrives at idle with neither Turn nor Handler (the
// shape the inbox builds) is declined with ErrTurnNotInFlight rather than
// beginning an untracked turn (nil TurnEvents → no OnTurnComplete). No turn
// must start and nothing must be written to the backend.
func TestInject_Steer_Idle_NoTurn_ReturnsErrTurnNotInFlight(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{writer: NewWriter(nopWriteCloser{&buf})}

	err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source: delegator.SourceSteer,
		Text:   "steer-at-idle-no-turn",
	})
	if !errors.Is(err, delegator.ErrTurnNotInFlight) {
		t.Fatalf("Inject err = %v, want ErrTurnNotInFlight", err)
	}
	if b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = true; a declined steer must not begin a turn")
	}
	if buf.Len() != 0 {
		t.Errorf("nothing should have been written; got: %q", buf.String())
	}
}

// TestInject_Compact verifies Inject(SourceCompact) at idle sends the
// slash command via SendUser. /compact is fire-and-forget: the response
// (compact_boundary system event) flows through CompactionWaiter.
func TestInject_Compact(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{writer: NewWriter(nopWriteCloser{&buf})}

	if err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source: delegator.SourceCompact,
		Text:   "/compact summarise everything",
	}); err != nil {
		t.Fatalf("Inject: %v", err)
	}

	if !strings.Contains(buf.String(), "/compact") {
		t.Errorf("writer missing /compact text; got: %q", buf.String())
	}
}

// TestInject_Compact_InFlight verifies a mid-turn /compact waits for the turn
// to end rather than queueing behind it in CC (#2147), and that a ctx expiring
// during that wait returns the ctx error, writes nothing, and leaves no
// deferral behind to swallow a later idle's abort.
func TestInject_Compact_InFlight(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{
		writer:       NewWriter(nopWriteCloser{&buf}),
		turnActive:   true,
		turnResultCh: make(chan *ResultMessage, 1),
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := b.ImmediateInject(ctx, delegator.Inject{
		Source: delegator.SourceCompact,
		Text:   "/compact x",
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Inject err = %v, want context.Canceled", err)
	}
	if buf.Len() != 0 {
		t.Errorf("nothing should be written while the turn runs; got %q", buf.String())
	}
	if b.compactDeferred {
		t.Error("compactDeferred left set after the wait was abandoned")
	}
}

// TestInject_Pass mirrors Compact for the /pass passthrough path —
// slash commands like /context, /model are sent via SendUser and don't
// disturb turn state.
func TestInject_Pass(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{
		writer:     NewWriter(nopWriteCloser{&buf}),
		turnActive: true,
	}

	if err := b.ImmediateInject(context.Background(), delegator.Inject{
		Source: delegator.SourcePass,
		Text:   "/model opus",
	}); err != nil {
		t.Fatalf("Inject: %v", err)
	}
}

// ---------------------------------------------------------------------------
// SendToPane
// ---------------------------------------------------------------------------

func TestSendToPane_Success(t *testing.T) {
	// Verifies sendToPane (the internal begin-turn primitive) sends a user
	// message, sets turn state, and fires the typing callback. Wire-level
	// coverage; routing-level lives in TestInject_*.
	t.Parallel()

	var buf bytes.Buffer
	var typingCalls []bool
	b := &Backend{
		writer:  NewWriter(nopWriteCloser{&buf}),
		readyCh: make(chan struct{}),
	}
	b.SetTypingFunc(func(v bool) { typingCalls = append(typingCalls, v) })

	turn := &delegator.TurnEvents{}
	if err := b.sendToPane(context.Background(), delegator.Inject{Text: "hello world", Turn: turn}, false); err != nil {
		t.Fatalf("sendToPane: %v", err)
	}
	if !b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = false after sendToPane")
	}
	if len(typingCalls) != 1 || !typingCalls[0] {
		t.Errorf("typingCalls = %v, want [true]", typingCalls)
	}

	// Verify JSON sent on the wire.
	line := strings.TrimSpace(buf.String())
	var got map[string]any
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got["type"] != "user" {
		t.Errorf("type = %v, want %q", got["type"], "user")
	}
	msg := got["message"].(map[string]any)
	if msg["content"] != "hello world" {
		t.Errorf("content = %v, want %q", msg["content"], "hello world")
	}
}

func TestSendToPaneWithAttachments(t *testing.T) {
	// Verifies sendToPaneWithAttachments emits structured content blocks
	// (text + image + document) on the wire. Wire-level coverage of the
	// primitive Inject reaches when len(inj.Attachments) > 0 at idle.
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{
		writer:  NewWriter(nopWriteCloser{&buf}),
		readyCh: make(chan struct{}),
	}

	turn := &delegator.TurnEvents{}
	atts := []delegator.Attachment{
		{MimeType: "image/jpeg", Data: []byte("fake-jpeg")},
		{MimeType: "application/pdf", Data: []byte("fake-pdf")},
	}
	if err := b.sendToPaneWithAttachments(context.Background(), delegator.Inject{Text: "describe these", Attachments: atts, Turn: turn}, false); err != nil {
		t.Fatalf("sendToPaneWithAttachments: %v", err)
	}
	if !b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = false after sendToPaneWithAttachments")
	}

	// Parse the wire message.
	line := strings.TrimSpace(buf.String())
	var got map[string]any
	if err := json.Unmarshal([]byte(line), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	if got["type"] != "user" {
		t.Errorf("type = %v, want %q", got["type"], "user")
	}

	// Content should be an array of blocks, not a string.
	msg := got["message"].(map[string]any)
	blocks, ok := msg["content"].([]any)
	if !ok {
		t.Fatalf("content is not an array: %T", msg["content"])
	}
	if len(blocks) != 3 {
		t.Fatalf("len(blocks) = %d, want 3 (text + image + document)", len(blocks))
	}

	// Block 0: text
	b0 := blocks[0].(map[string]any)
	if b0["type"] != "text" {
		t.Errorf("block[0].type = %v, want %q", b0["type"], "text")
	}
	if b0["text"] != "describe these" {
		t.Errorf("block[0].text = %v, want %q", b0["text"], "describe these")
	}

	// Block 1: image
	b1 := blocks[1].(map[string]any)
	if b1["type"] != "image" {
		t.Errorf("block[1].type = %v, want %q", b1["type"], "image")
	}
	src1 := b1["source"].(map[string]any)
	if src1["type"] != "base64" {
		t.Errorf("block[1].source.type = %v, want %q", src1["type"], "base64")
	}
	if src1["media_type"] != "image/jpeg" {
		t.Errorf("block[1].source.media_type = %v, want %q", src1["media_type"], "image/jpeg")
	}

	// Block 2: document (PDF)
	b2 := blocks[2].(map[string]any)
	if b2["type"] != "document" {
		t.Errorf("block[2].type = %v, want %q", b2["type"], "document")
	}
}

// TestSendToPaneWithAttachments_SkipsUnsupportedMIME is the #2095 backstop:
// the API accepts base64 blocks only for images (jpeg/png/gif/webp) and PDFs,
// and a document block of any other media type is a 400 that loses the input.
// Such an attachment must be skipped, not sent.
func TestSendToPaneWithAttachments_SkipsUnsupportedMIME(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{
		writer:  NewWriter(nopWriteCloser{&buf}),
		readyCh: make(chan struct{}),
	}
	atts := []delegator.Attachment{
		{MimeType: "text/csv", Data: []byte("a,b")},
		{MimeType: "image/png", Data: []byte("fake-png")},
		{MimeType: "image/svg+xml", Data: []byte("<svg/>")},
		{MimeType: "application/zip", Data: []byte("PK")},
	}
	inj := delegator.Inject{Text: "see these", Attachments: atts, Turn: &delegator.TurnEvents{}}
	if err := b.sendToPaneWithAttachments(context.Background(), inj, false); err != nil {
		t.Fatalf("sendToPaneWithAttachments: %v", err)
	}

	var got map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(buf.String())), &got); err != nil {
		t.Fatalf("invalid JSON: %v", err)
	}
	blocks := got["message"].(map[string]any)["content"].([]any)
	var types []string
	for _, bl := range blocks {
		m := bl.(map[string]any)
		ty := m["type"].(string)
		if src, ok := m["source"].(map[string]any); ok {
			ty += ":" + src["media_type"].(string)
		}
		types = append(types, ty)
	}
	if want := []string{"text", "image:image/png"}; strings.Join(types, ",") != strings.Join(want, ",") {
		t.Errorf("blocks = %v, want %v", types, want)
	}
}

func TestSendToPane_WriterError(t *testing.T) {
	// Verifies sendToPane cancels the turn if the writer fails — the
	// turn must NOT remain in flight on a failed begin-turn, otherwise
	// subsequent Inject calls would route through the follow-up path
	// against a non-existent turn handler.
	t.Parallel()

	b := &Backend{
		writer:  NewWriter(nopWriteCloser{&bytes.Buffer{}}),
		readyCh: make(chan struct{}),
	}
	// Close the writer to force errors.
	b.writer.Close()

	turn := &delegator.TurnEvents{}
	if err := b.sendToPane(context.Background(), delegator.Inject{Text: "hello", Turn: turn}, false); err == nil {
		t.Fatal("expected error from closed writer")
	}
	if b.IsTurnInFlight() {
		t.Error("IsTurnInFlight should be false after send failure")
	}
}

// ---------------------------------------------------------------------------
// OnAssistant
// ---------------------------------------------------------------------------

func TestOnAssistant_TextAccumulation(t *testing.T) {
	// Verifies OnAssistant accumulates text blocks into turnText and fires
	// the handler OnText callback.
	t.Parallel()

	var handlerTexts []string

	b := &Backend{}
	handler := &testHandler{
		OnText: func(text string) { handlerTexts = append(handlerTexts, text) },
	}
	applyHandler(b, handler)

	msg := &AssistantMessage{
		Message: BetaMessage{
			Model: "claude-sonnet-4-20250514",
			Content: []ContentBlock{
				{Type: "text", Text: "Hello "},
				{Type: "text", Text: "world!"},
			},
			Usage: TokenUsage{InputTokens: 100, OutputTokens: 20},
		},
	}
	b.OnAssistant(msg)

	b.turnMu.Lock()
	text := b.turnText.String()
	b.turnMu.Unlock()

	if text != "Hello world!" {
		t.Errorf("turnText = %q, want %q", text, "Hello world!")
	}
	if len(handlerTexts) != 2 {
		t.Fatalf("handlerTexts count = %d, want 2", len(handlerTexts))
	}
}

// TestOnAssistant_CrossMessageSeparation pins TODO #819: text from separate
// assistant messages within one turn (segments split by tool calls) must be
// joined with a blank line, not glued. Pre-tool-call narration was arriving
// concatenated onto the next segment (e.g. "...correctly.Καλημέρα").
func TestOnAssistant_CrossMessageSeparation(t *testing.T) {
	t.Parallel()

	b := &Backend{}
	applyHandler(b, &testHandler{})

	mkMsg := func(blocks ...ContentBlock) *AssistantMessage {
		return &AssistantMessage{Message: BetaMessage{
			Model:   "claude-sonnet-4-20250514",
			Content: blocks,
			Usage:   TokenUsage{InputTokens: 100, OutputTokens: 20},
		}}
	}

	// Segment 1: narration + tool call (same message).
	b.OnAssistant(mkMsg(
		ContentBlock{Type: "text", Text: "Daily quiz time."},
		ContentBlock{Type: "tool_use", ID: "t1", Name: "Bash"},
	))
	// Segment 2: narration split across two text blocks in one message +
	// another tool call. The intra-message split must NOT be separated.
	b.OnAssistant(mkMsg(
		ContentBlock{Type: "text", Text: "Good "},
		ContentBlock{Type: "text", Text: "queue."},
		ContentBlock{Type: "tool_use", ID: "t2", Name: "Bash"},
	))
	// Segment 3: final answer.
	b.OnAssistant(mkMsg(ContentBlock{Type: "text", Text: "Καλημέρα!"}))

	b.turnMu.Lock()
	got := b.turnText.String()
	b.turnMu.Unlock()

	want := "Daily quiz time.\n\nGood queue.\n\nΚαλημέρα!"
	if got != want {
		t.Errorf("turnText = %q, want %q", got, want)
	}
}

// TestTextDelivery_NoHandler_GoesToSessionEvents is the regression test for
// TODO #747: text emitted AFTER a turn's OnResult clears the per-turn
// TurnEvents must still deliver via the always-live SessionEvents path.
//
// Before the SessionEvents/TurnEvents split, ccstream's text-emit path read
// `b.turnHandler` under turnMu and dropped on nil with a "text block dropped:
// handler_nil=true" warning — re-exposed by commit 2b054e88 which removed
// the rearm cascade that had been keeping turnHandler non-nil across stacked
// CC results. The fix divorces delivery (session lifetime) from bookkeeping
// (turn lifetime). This test pins that invariant: drive a turn to completion,
// then emit more text, and assert the SessionEvents.OnText callback still
// fires.
func TestTextDelivery_NoHandler_GoesToSessionEvents(t *testing.T) {
	t.Parallel()

	var sessionTexts []string
	var turnCompletedFired bool

	b := &Backend{}
	b.AttachSessionEvents(&delegator.SessionEvents{
		OnText: func(text string) { sessionTexts = append(sessionTexts, text) },
	})
	b.beginTurn(&delegator.TurnEvents{
		OnTurnComplete: func(_ *delegator.TurnResult) { turnCompletedFired = true },
	})

	// Round 1: text during the turn — SessionEvents.OnText should fire.
	roundOne := &AssistantMessage{
		Message: BetaMessage{
			Model: "claude-sonnet-4-20250514",
			Content: []ContentBlock{
				{Type: "text", Text: "first round text"},
			},
		},
	}
	b.OnAssistant(roundOne)

	// Turn ends. OnResult clears b.turnEvents but leaves b.sessionEvents
	// untouched (the lifetime split). turnCompletedFired flips to true.
	b.OnResult(&ResultMessage{Subtype: "success", Result: "ok", Usage: TokenUsage{}})
	if !turnCompletedFired {
		t.Fatal("OnTurnComplete did not fire on OnResult")
	}
	b.turnMu.Lock()
	turnEventsAfterResult := b.turnEvents
	b.turnMu.Unlock()
	if turnEventsAfterResult != nil {
		t.Fatal("b.turnEvents not cleared after OnResult — invariant broken")
	}
	if b.sessionEvents.Load() == nil {
		t.Fatal("b.sessionEvents was cleared by OnResult — should live for the session")
	}

	// Round 2: text emitted post-OnResult — this is the failure scenario
	// that pre-TODO #747 dropped with the "text block dropped: handler nil"
	// warning. Now SessionEvents.OnText should still fire.
	roundTwo := &AssistantMessage{
		Message: BetaMessage{
			Model: "claude-sonnet-4-20250514",
			Content: []ContentBlock{
				{Type: "text", Text: "post-result text"},
			},
		},
	}
	b.OnAssistant(roundTwo)

	if len(sessionTexts) != 2 {
		t.Fatalf("got %d session texts, want 2; texts=%v", len(sessionTexts), sessionTexts)
	}
	if sessionTexts[0] != "first round text" {
		t.Errorf("first round text = %q, want %q", sessionTexts[0], "first round text")
	}
	if sessionTexts[1] != "post-result text" {
		t.Errorf("post-result text = %q, want %q", sessionTexts[1], "post-result text")
	}
}

func TestOnAssistant_ToolUseTracking(t *testing.T) {
	// Verifies OnAssistant increments the tool call counter for tool_use blocks
	// and fires the handler's OnToolStart callback.
	t.Parallel()

	var toolStarts []string

	b := &Backend{}
	handler := &testHandler{
		OnToolStart: func(_ string, name string, input string) {
			toolStarts = append(toolStarts, name)
		},
	}
	applyHandler(b, handler)

	msg := &AssistantMessage{
		Message: BetaMessage{
			Content: []ContentBlock{
				{Type: "text", Text: "Let me check."},
				{Type: "tool_use", Name: "Read", Input: json.RawMessage(`{"file_path":"/tmp/test"}`)},
				{Type: "tool_use", Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)},
			},
			Usage: TokenUsage{},
		},
	}
	b.OnAssistant(msg)

	if len(toolStarts) != 2 {
		t.Fatalf("toolStarts count = %d, want 2", len(toolStarts))
	}
	if toolStarts[0] != "Read" || toolStarts[1] != "Bash" {
		t.Errorf("toolStarts = %v, want [Read Bash]", toolStarts)
	}
}

func TestOnAssistant_ModelAndUsageExtraction(t *testing.T) {
	// Verifies OnAssistant stores the model and per-call usage from the
	// assistant message for later use in OnResult.
	t.Parallel()

	b := &Backend{}
	applyHandler(b, &testHandler{})

	msg := &AssistantMessage{
		Message: BetaMessage{
			Model: "claude-opus-4-20250514",
			Usage: TokenUsage{
				InputTokens:              500,
				OutputTokens:             120,
				CacheReadInputTokens:     300,
				CacheCreationInputTokens: 50,
			},
		},
	}
	b.OnAssistant(msg)

	b.mu.Lock()
	model := b.lastModel
	usage := b.lastUsage
	b.mu.Unlock()

	if model != "claude-opus-4-20250514" {
		t.Errorf("lastModel = %q, want %q", model, "claude-opus-4-20250514")
	}
	if usage == nil {
		t.Fatal("lastUsage is nil")
	}
	if usage.InputTokens != 500 {
		t.Errorf("usage.InputTokens = %d, want 500", usage.InputTokens)
	}
	if usage.OutputTokens != 120 {
		t.Errorf("usage.OutputTokens = %d, want 120", usage.OutputTokens)
	}
	if usage.CacheReadInputTokens != 300 {
		t.Errorf("usage.CacheReadInputTokens = %d, want 300", usage.CacheReadInputTokens)
	}
	if usage.CacheCreationInputTokens != 50 {
		t.Errorf("usage.CacheCreationInputTokens = %d, want 50", usage.CacheCreationInputTokens)
	}
}

func TestOnAssistant_DropsSyntheticNoResponse(t *testing.T) {
	// CC's synthetic "No response requested." placeholder is a no-API-call turn:
	// OnAssistant must drop it before it overwrites the model (the unpriced
	// <synthetic> sentinel would warn), appends to the turn text, or delivers.
	t.Parallel()

	b := &Backend{}
	b.lastModel = "claude-opus-4-20250514" // a prior real turn
	var texts []string
	applyHandler(b, &testHandler{OnText: func(s string) { texts = append(texts, s) }})

	b.OnAssistant(&AssistantMessage{
		Message: BetaMessage{
			Model:   syntheticModel,
			Content: []ContentBlock{{Type: "text", Text: "No response requested."}},
		},
	})

	b.mu.Lock()
	model := b.lastModel
	b.mu.Unlock()
	if model != "claude-opus-4-20250514" {
		t.Errorf("lastModel = %q, want the prior real model unchanged (synthetic dropped)", model)
	}
	b.turnMu.Lock()
	tlen := b.turnText.Len()
	b.turnMu.Unlock()
	if tlen != 0 {
		t.Errorf("turnText len = %d, want 0 (synthetic no-response not accumulated)", tlen)
	}
	if len(texts) != 0 {
		t.Errorf("OnText called %d times, want 0 (dropped before delivery)", len(texts))
	}
}

// TestOnResult_ZeroUsageLastMessageKeepsContextFill pins #2167: a top-level
// assistant message reporting no usage (a <synthetic> one the early drops above
// do not catch, or any all-zero message) must not replace the turn's last real
// context fill or model. If it did, FinalUsage would read 0, so foci would skip
// auto-compaction that turn and /status would show fill 0.
func TestOnResult_ZeroUsageLastMessageKeepsContextFill(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name, model string
	}{
		{"synthetic", syntheticModel},
		{"real model, zero usage", "claude-opus-4-20250514"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var got *delegator.TurnResult
			b := &Backend{}
			applyHandler(b, &testHandler{OnTurnComplete: func(r *delegator.TurnResult) { got = r }})

			b.OnAssistant(&AssistantMessage{Message: BetaMessage{
				Model:   "claude-opus-4-20250514",
				Content: []ContentBlock{{Type: "text", Text: "real reply"}},
				Usage:   TokenUsage{InputTokens: 7, CacheReadInputTokens: 150000, CacheCreationInputTokens: 900, OutputTokens: 40},
			}})
			b.OnAssistant(&AssistantMessage{Message: BetaMessage{
				Model:   tc.model,
				Content: []ContentBlock{{Type: "text", Text: "API Error: Connection error."}},
			}})
			b.OnResult(&ResultMessage{Subtype: "success", Result: "real reply", Usage: TokenUsage{OutputTokens: 40}})

			if got == nil || got.Usage == nil {
				t.Fatal("no turn result usage")
			}
			u := got.Usage
			if u.InputTokens != 7 || u.CacheReadInputTokens != 150000 || u.CacheCreationInputTokens != 900 {
				t.Errorf("context fill = in %d / read %d / create %d, want 7 / 150000 / 900 (the last real call)",
					u.InputTokens, u.CacheReadInputTokens, u.CacheCreationInputTokens)
			}
			if got.Model == "" || strings.Contains(got.Model, syntheticModel) {
				t.Errorf("Model = %q, want the real model", got.Model)
			}
		})
	}
}

func TestOnAssistant_KeepsRealNoResponseText(t *testing.T) {
	// A REAL-model message that merely contains "No response requested." is a
	// genuine reply and must NOT be dropped — only the <synthetic> sentinel is.
	t.Parallel()

	b := &Backend{}
	var texts []string
	applyHandler(b, &testHandler{OnText: func(s string) { texts = append(texts, s) }})

	b.OnAssistant(&AssistantMessage{
		Message: BetaMessage{
			Model:   "claude-opus-4-20250514",
			Content: []ContentBlock{{Type: "text", Text: "No response requested."}},
		},
	})

	b.mu.Lock()
	model := b.lastModel
	b.mu.Unlock()
	if model != "claude-opus-4-20250514" {
		t.Errorf("lastModel = %q, want it set (real message not dropped)", model)
	}
	if len(texts) != 1 {
		t.Errorf("OnText called %d times, want 1 (real message delivered)", len(texts))
	}
}

func TestOnAssistant_EmptyModel(t *testing.T) {
	// Verifies OnAssistant does not overwrite lastModel when the assistant
	// message has an empty model (e.g. partial streaming messages).
	t.Parallel()

	b := &Backend{}
	b.lastModel = "claude-sonnet-4-20250514"
	applyHandler(b, &testHandler{})

	msg := &AssistantMessage{
		Message: BetaMessage{
			Model:   "", // empty — should not overwrite
			Content: []ContentBlock{{Type: "text", Text: "hi"}},
			Usage:   TokenUsage{},
		},
	}
	b.OnAssistant(msg)

	b.mu.Lock()
	model := b.lastModel
	b.mu.Unlock()

	if model != "claude-sonnet-4-20250514" {
		t.Errorf("lastModel = %q, want original %q", model, "claude-sonnet-4-20250514")
	}
}

func TestOnAssistant_TypingRestarted(t *testing.T) {
	// Verifies the typing indicator is restarted when the assistant message's
	// stop_reason is not "end_turn" (i.e. more content is coming).
	t.Parallel()

	var typingCalls []bool
	b := &Backend{}
	b.typingFunc = func(v bool) { typingCalls = append(typingCalls, v) }
	applyHandler(b, &testHandler{})

	// No stop_reason — typing should restart.
	msg := &AssistantMessage{
		Message: BetaMessage{
			Content: []ContentBlock{{Type: "text", Text: "thinking..."}},
			Usage:   TokenUsage{},
		},
	}
	b.OnAssistant(msg)

	if len(typingCalls) != 1 || !typingCalls[0] {
		t.Errorf("typingCalls = %v, want [true]", typingCalls)
	}
}

func TestOnAssistant_NoTypingOnEndTurn(t *testing.T) {
	// Verifies the typing indicator is NOT restarted when stop_reason is
	// "end_turn".
	t.Parallel()

	var typingCalls []bool
	b := &Backend{}
	b.typingFunc = func(v bool) { typingCalls = append(typingCalls, v) }
	applyHandler(b, &testHandler{})

	endTurn := "end_turn"
	msg := &AssistantMessage{
		Message: BetaMessage{
			Content:    []ContentBlock{{Type: "text", Text: "done"}},
			StopReason: &endTurn,
			Usage:      TokenUsage{},
		},
	}
	b.OnAssistant(msg)

	if len(typingCalls) != 0 {
		t.Errorf("typingCalls = %v, want empty (no restart on end_turn)", typingCalls)
	}
}

func TestOnAssistant_NilHandler(t *testing.T) {
	// Verifies OnAssistant works without a turn handler (e.g. if an assistant
	// message arrives before SendToPane has been called). Should not panic.
	t.Parallel()

	b := &Backend{}

	msg := &AssistantMessage{
		Message: BetaMessage{
			Content: []ContentBlock{
				{Type: "text", Text: "hello"},
			},
			Usage: TokenUsage{InputTokens: 10},
		},
	}
	// Should not panic.
	b.OnAssistant(msg)

	b.mu.Lock()
	usage := b.lastUsage
	b.mu.Unlock()
	if usage == nil {
		t.Fatal("lastUsage should still be set even without handler")
	}
}

func TestOnAssistant_NilCallbacks(t *testing.T) {
	// Verifies OnAssistant doesn't panic when replyFunc and typingFunc are nil.
	t.Parallel()

	b := &Backend{}
	applyHandler(b, &testHandler{})

	msg := &AssistantMessage{
		Message: BetaMessage{
			Content: []ContentBlock{
				{Type: "text", Text: "hello"},
			},
			Usage: TokenUsage{},
		},
	}
	// Should not panic even with nil typingFunc and no handler callbacks.
	b.OnAssistant(msg)
}

func TestOnAssistant_ThinkingBlock(t *testing.T) {
	// Verifies thinking blocks are silently ignored (no text accumulation,
	// no callbacks fired).
	t.Parallel()

	var handlerTexts []string
	b := &Backend{}
	applyHandler(b, &testHandler{
		OnText: func(text string) { handlerTexts = append(handlerTexts, text) },
	})

	msg := &AssistantMessage{
		Message: BetaMessage{
			Content: []ContentBlock{
				{Type: "thinking", Thinking: "let me think about this..."},
				{Type: "text", Text: "result"},
			},
			Usage: TokenUsage{},
		},
	}
	b.OnAssistant(msg)

	// Only "result" should appear; thinking block should be silent.
	if len(handlerTexts) != 1 || handlerTexts[0] != "result" {
		t.Errorf("handlerTexts = %v, want [result]", handlerTexts)
	}
	b.turnMu.Lock()
	text := b.turnText.String()
	b.turnMu.Unlock()
	if text != "result" {
		t.Errorf("turnText = %q, want %q", text, "result")
	}
}

func TestOnAssistant_AgentToolUseTracking(t *testing.T) {
	// Verifies Agent tool_use blocks are tracked via the shared SubagentTracker.
	t.Parallel()

	var statusMessages []string
	b := &Backend{}
	b.SetOnSubagentStatus(func(text string) { statusMessages = append(statusMessages, text) })
	applyHandler(b, &testHandler{})

	agentInput := json.RawMessage(`{"description":"search for patterns"}`)
	msg := &AssistantMessage{
		Message: BetaMessage{
			Content: []ContentBlock{
				{Type: "tool_use", ID: "ag1", Name: "Agent", Input: agentInput},
			},
			Usage: TokenUsage{},
		},
	}
	b.OnAssistant(msg)

	if b.agents.Pending() != 1 {
		t.Fatalf("Pending() = %d, want 1", b.agents.Pending())
	}
	if len(statusMessages) != 1 {
		t.Fatalf("OnStatus called %d times, want 1", len(statusMessages))
	}
	if !strings.Contains(statusMessages[0], "search for patterns") {
		t.Errorf("status = %q, want to contain description", statusMessages[0])
	}
}

func TestOnAssistant_AgentDuplicateIgnored(t *testing.T) {
	// Verifies the same Agent tool_use ID isn't double-counted when
	// --include-partial-messages replays assistant messages.
	t.Parallel()

	b := &Backend{}
	b.SetOnSubagentStatus(func(string) {})
	applyHandler(b, &testHandler{})

	msg := &AssistantMessage{
		Message: BetaMessage{
			Content: []ContentBlock{
				{Type: "tool_use", ID: "ag1", Name: "Agent", Input: json.RawMessage(`{"description":"task"}`)},
			},
			Usage: TokenUsage{},
		},
	}
	b.OnAssistant(msg)
	b.OnAssistant(msg) // replay

	if b.agents.Pending() != 1 {
		t.Fatalf("Pending() = %d, want 1 (duplicate should be ignored)", b.agents.Pending())
	}
}

func TestOnResult_KeepsTrackedAgentsAcrossTurn(t *testing.T) {
	// Background agents outlive the turn that spawned them, so completing a turn
	// must NOT clear them — they persist until task_notification, the max-age
	// prune, or session exit.
	t.Parallel()

	var statusMessages []string
	b := &Backend{}
	b.SetOnSubagentStatus(func(text string) { statusMessages = append(statusMessages, text) })
	b.agents.Add("ag1", "still running")
	statusMessages = nil // clear Add notification

	applyHandler(b, &testHandler{})
	b.OnResult(&ResultMessage{Subtype: "success", Usage: TokenUsage{}})

	if b.agents.Pending() != 1 {
		t.Fatalf("Pending() = %d, want 1 (agent survives turn completion)", b.agents.Pending())
	}
	if len(statusMessages) != 0 {
		t.Fatalf("OnStatus called %d times, want 0 (no clear on turn complete)", len(statusMessages))
	}
}

// TestOnResult_InterruptClearsPendingSubagents is the clutch #1350 fix,
// pinned directly against the mechanism Dick asked to be treated as ending
// subagents: "[Request interrupted by user]" — CC's own transcript marker
// for a /stop landing mid-run, confirmed live 2026-07-17 at the exact second
// of the interrupt (subagent tool_use toolu_01U6St3LoFWfBSnGTYoVnTf8, spawned
// 66s earlier as a background task, never referenced again in CC's transcript
// after the interrupt).
//
// Before this fix: a /stop that lands while a background subagent is still
// running orphans that subagent's SubagentTracker entry — CC's subprocess
// survives the interrupt (only the current ask aborts), so finalizeExit's
// existing ClearAll() ("subprocess gone: pending agents can never complete")
// never runs, and nothing else clears the entry until the
// defaultAgentMaxAge prune (2h). Until then, AwaitingAutonomousRun()
// stays true, which (via inbox.go's #767 sink-delivery gate and the spec §4
// pending-work gate) can hold the session's turn dispatcher — including a
// genuine user's own next message — hostage to a subagent that will never
// report back. This is what happened in production: a /stop mid-subagent-
// spawn wedged the session for ~29 minutes.
//
// This test asserts the fix directly at the unit closest to the bug: any
// non-"success" result (which is what CC emits for an interrupted ask, e.g.
// subtype "error_during_execution") must clear ALL pending subagents
// immediately — not eventually — regardless of whether a foci turn was open.
func TestOnResult_InterruptClearsPendingSubagents(t *testing.T) {
	t.Parallel()

	var statusMessages []string
	b := &Backend{}
	b.SetOnSubagentStatus(func(text string) { statusMessages = append(statusMessages, text) })
	b.agents.Add("subagent-tool-use-id", "background task, e.g. spawned just before /stop")
	statusMessages = nil // clear the Add notification

	if !b.AwaitingAutonomousRun() {
		t.Fatal("sanity: AwaitingAutonomousRun() should be true with a subagent pending, before OnResult runs")
	}
	// AwaitingAutonomousRun only reports the grace-window/pending case when
	// agents.Pending()>0 OR the post-run grace timer is running; a bare Add
	// with no active turn already trips it via agents.Pending()>0 — assert
	// that directly too, since it's the more legible signal for this test.
	if b.agents.Pending() != 1 {
		t.Fatalf("sanity: Pending() = %d, want 1 before OnResult", b.agents.Pending())
	}

	applyHandler(b, &testHandler{})

	// Simulate CC's response to a /stop landing mid-run: a non-success result.
	// CC's own transcript records this moment as literal text
	// "[Request interrupted by user]"; the wire-level result carries it as
	// Subtype "error_during_execution" (protocol.go).
	b.OnResult(&ResultMessage{Subtype: "error_during_execution", IsError: true})

	if b.agents.Pending() != 0 {
		t.Fatalf("Pending() = %d, want 0 — an interrupted ask must not leave an orphaned subagent blocking the session until the max-age prune (clutch #1350)", b.agents.Pending())
	}
	if b.AwaitingAutonomousRun() {
		t.Fatal("AwaitingAutonomousRun() = true after an interrupted result cleared the tracker — the pending-work gate (spec §4) would still hold a fresh user message")
	}
	// ClearAll only fires OnStatus when there was something to clear (Add
	// already fired once, cleared above) — this pins that the clear itself
	// is observable, not silently no-op'd (e.g. if the gate's condition were
	// accidentally false and Pending() happened to already be 0 for some
	// other reason).
	found := false
	for _, s := range statusMessages {
		if s == "" {
			found = true
		}
	}
	if !found {
		t.Errorf("OnStatus was not notified of the clear (want an empty-detail call somewhere in %v)", statusMessages)
	}
}

// ---------------------------------------------------------------------------
// OnResult
// ---------------------------------------------------------------------------

func TestOnResult_BasicTurnCompletion(t *testing.T) {
	// Verifies OnResult builds a TurnResult from accumulated turn state and
	// fires the handler's OnTurnComplete callback. Also checks that typing
	// is stopped and turnActive is cleared.
	t.Parallel()

	var completedResult *delegator.TurnResult
	var typingCalls []bool

	b := &Backend{}
	b.typingFunc = func(v bool) { typingCalls = append(typingCalls, v) }

	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completedResult = r },
	}
	applyHandler(b, handler)

	// Simulate assistant message setting model and usage.
	b.mu.Lock()
	b.lastModel = "claude-sonnet-4-20250514"
	b.lastUsage = &TokenUsage{
		InputTokens:  500,
		OutputTokens: 120,
	}
	b.mu.Unlock()

	// Accumulate text.
	b.turnMu.Lock()
	b.turnText.WriteString("The answer is 42.")
	b.turnMu.Unlock()

	result := &ResultMessage{
		Subtype:    "success",
		Result:     "", // empty — should fallback to turnText
		ModelUsage: map[string]ModelUsage{},
	}
	b.OnResult(result)

	if completedResult == nil {
		t.Fatal("OnTurnComplete was not called")
	}
	if completedResult.Text != "The answer is 42." {
		t.Errorf("result.Text = %q, want %q", completedResult.Text, "The answer is 42.")
	}
	if completedResult.Model != "claude/claude-sonnet-4-20250514" {
		t.Errorf("result.Model = %q, want %q", completedResult.Model, "claude/claude-sonnet-4-20250514")
	}
	// Per-call usage from lastUsage should be preferred.
	if completedResult.Usage == nil {
		t.Fatal("result.Usage is nil")
	}
	if completedResult.Usage.InputTokens != 500 {
		t.Errorf("usage.InputTokens = %d, want 500", completedResult.Usage.InputTokens)
	}
	if completedResult.Usage.OutputTokens != 120 {
		t.Errorf("usage.OutputTokens = %d, want 120", completedResult.Usage.OutputTokens)
	}

	// Verify typing stopped.
	if len(typingCalls) != 1 || typingCalls[0] {
		t.Errorf("typingCalls = %v, want [false]", typingCalls)
	}
	// Verify turn cleared.
	if b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = true after OnResult")
	}
}

func TestOnResult_OutputTokensFromResultUsage(t *testing.T) {
	// Regression for #721: lastUsage carries an early/partial output_tokens
	// snapshot from the live stream (e.g. ≈1) that never refreshes to the
	// final count. OnResult takes OUTPUT from the run's own result.usage,
	// while keeping input/cache from lastUsage (the final call's context
	// fill). ModelUsage is cumulative over the process and never used here.
	t.Parallel()

	var completedResult *delegator.TurnResult
	b := &Backend{}
	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completedResult = r },
	}
	applyHandler(b, handler)

	b.mu.Lock()
	b.lastModel = "claude-opus-4-20250514"
	b.lastUsage = &TokenUsage{
		InputTokens:          131,
		OutputTokens:         4, // partial snapshot — the bug value
		CacheReadInputTokens: 90000,
	}
	b.mu.Unlock()

	result := &ResultMessage{
		Subtype: "success",
		Result:  "a long substantive reply",
		Usage:   TokenUsage{OutputTokens: 2187},
		ModelUsage: map[string]ModelUsage{
			"claude-opus-4-20250514":  {OutputTokens: 98765, ContextWindow: 200000}, // the process's running sum
			"claude-haiku-4-20250514": {OutputTokens: 50},
		},
	}
	b.OnResult(result)

	if completedResult == nil || completedResult.Usage == nil {
		t.Fatal("no result usage")
	}
	if completedResult.Usage.OutputTokens != 2187 {
		t.Errorf("OutputTokens = %d, want 2187 (the run's own result.usage)", completedResult.Usage.OutputTokens)
	}
	// Input/cache untouched — still the final call's context fill.
	if completedResult.Usage.InputTokens != 131 {
		t.Errorf("InputTokens = %d, want 131 (preserved from lastUsage)", completedResult.Usage.InputTokens)
	}
	if completedResult.Usage.CacheReadInputTokens != 90000 {
		t.Errorf("CacheReadInputTokens = %d, want 90000 (preserved from lastUsage)", completedResult.Usage.CacheReadInputTokens)
	}
}

func TestOnResult_OutputFloorFromResultUsageOnKeyMiss(t *testing.T) {
	// The result's own usage (msg.Usage) floors the partial lastUsage
	// snapshot whatever ModelUsage holds.
	t.Parallel()

	var completedResult *delegator.TurnResult
	b := &Backend{}
	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completedResult = r },
	}
	applyHandler(b, handler)

	b.mu.Lock()
	b.lastModel = "claude-opus-4-20250514"
	b.lastUsage = &TokenUsage{InputTokens: 131, OutputTokens: 4}
	b.mu.Unlock()

	result := &ResultMessage{
		Subtype:    "success",
		Result:     "reply",
		Usage:      TokenUsage{OutputTokens: 1500},
		ModelUsage: map[string]ModelUsage{"some-other-model": {OutputTokens: 10}},
	}
	b.OnResult(result)

	if completedResult == nil || completedResult.Usage == nil {
		t.Fatal("no result usage")
	}
	if completedResult.Usage.OutputTokens != 1500 {
		t.Errorf("OutputTokens = %d, want 1500 (msg.Usage floor)", completedResult.Usage.OutputTokens)
	}
}

func TestOnResult_UsesResultTextWhenPresent(t *testing.T) {
	// Verifies OnResult prefers the result message's Result field over
	// accumulated turnText when both are available.
	t.Parallel()

	var completedResult *delegator.TurnResult

	b := &Backend{}
	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completedResult = r },
	}
	applyHandler(b, handler)

	b.turnMu.Lock()
	b.turnText.WriteString("accumulated text")
	b.turnMu.Unlock()

	result := &ResultMessage{
		Subtype: "success",
		Result:  "final result text",
		Usage:   TokenUsage{InputTokens: 100, OutputTokens: 50},
	}
	b.OnResult(result)

	if completedResult == nil {
		t.Fatal("OnTurnComplete was not called")
	}
	// turnText is preferred over msg.Result — it accumulates all text
	// across multi-segment turns (text → tool → text).
	if completedResult.Text != "accumulated text" {
		t.Errorf("result.Text = %q, want %q (turnText preferred)", completedResult.Text, "accumulated text")
	}
}

// TestOnAssistant_SubagentSurfacesBlockquotedText proves that a subagent
// assistant message (ParentToolUseID != nil) fires OnText with blockquoted
// text so the user can follow sub-agent progress, but does NOT fire
// OnToolStart (the parent tracker owns tool visibility) and does NOT mutate
// the parent's per-turn accumulator state (turnText).
func TestOnAssistant_SubagentSurfacesBlockquotedText(t *testing.T) {
	t.Parallel()

	var textEvents []string
	var toolStarts []string

	b := &Backend{}
	handler := &testHandler{
		OnText:      func(text string) { textEvents = append(textEvents, text) },
		OnToolStart: func(_, name, _ string) { toolStarts = append(toolStarts, name) },
	}
	applyHandler(b, handler)

	parentID := "toolu_parent"
	b.OnAssistant(&AssistantMessage{
		ParentToolUseID: &parentID,
		Message: BetaMessage{
			Model: "claude-haiku-4-5",
			Content: []ContentBlock{
				{Type: "text", Text: "sub-agent reply"},
				{Type: "tool_use", ID: "tu_nested", Name: "Read", Input: json.RawMessage(`{}`)},
			},
			Usage: TokenUsage{InputTokens: 10, OutputTokens: 5},
		},
	})

	// Text is surfaced raw (blockquote is applied downstream in the renderer).
	if len(textEvents) != 1 || textEvents[0] != "sub-agent reply" {
		t.Errorf("textEvents = %v, want [sub-agent reply]", textEvents)
	}
	// Tool calls are NOT forwarded.
	if len(toolStarts) != 0 {
		t.Errorf("OnToolStart fired for subagent: %v", toolStarts)
	}

	// Subagent content must not touch the parent's per-turn state.
	b.turnMu.Lock()
	turnText := b.turnText.String()
	b.turnMu.Unlock()
	if turnText != "" {
		t.Errorf("turnText mutated by subagent: %q", turnText)
	}
}

// TestOnAssistant_SubagentMultilineBlockquote verifies that multiline
// sub-agent text gets every line prefixed with "> ".
func TestOnAssistant_SubagentTextRaw(t *testing.T) {
	t.Parallel()

	// Subagent text is emitted RAW now — blockquote (for tg/discord) is applied
	// downstream in the renderer, not baked in here.
	var textEvents []string
	b := &Backend{}
	applyHandler(b, &testHandler{
		OnText: func(text string) { textEvents = append(textEvents, text) },
	})

	parentID := "toolu_parent"
	b.OnAssistant(&AssistantMessage{
		ParentToolUseID: &parentID,
		Message: BetaMessage{
			Content: []ContentBlock{
				{Type: "text", Text: "line one\nline two\nline three"},
			},
		},
	})

	want := "line one\nline two\nline three"
	if len(textEvents) != 1 || textEvents[0] != want {
		t.Errorf("textEvents = %v, want [%s]", textEvents, want)
	}
}

// TestOnAssistant_SubagentEmptyTextSkipped verifies that empty sub-agent
// text blocks do not fire OnText.
func TestOnAssistant_SubagentEmptyTextSkipped(t *testing.T) {
	t.Parallel()

	var textEvents []string
	b := &Backend{}
	applyHandler(b, &testHandler{
		OnText: func(text string) { textEvents = append(textEvents, text) },
	})

	parentID := "toolu_parent"
	b.OnAssistant(&AssistantMessage{
		ParentToolUseID: &parentID,
		Message: BetaMessage{
			Content: []ContentBlock{
				{Type: "text", Text: ""},
			},
		},
	})

	if len(textEvents) != 0 {
		t.Errorf("OnText fired for empty subagent text: %v", textEvents)
	}
}

func TestOnResult_SubagentDoesNotOverrideModel(t *testing.T) {
	// Verifies that a subagent's assistant message (parent_tool_use_id set)
	// does not overwrite lastModel. The primary model from top-level assistant
	// messages is preserved through to the TurnResult.
	t.Parallel()

	var completedResult *delegator.TurnResult

	b := &Backend{}
	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completedResult = r },
	}
	applyHandler(b, handler)

	// Top-level assistant message sets the primary model.
	b.OnAssistant(&AssistantMessage{
		Message: BetaMessage{
			Model: "claude-opus-4-20250514",
			Usage: TokenUsage{InputTokens: 100, OutputTokens: 50},
		},
		// ParentToolUseID is nil (top-level)
	})

	// Subagent assistant message should NOT override.
	subagentToolID := "toolu_sub123"
	b.OnAssistant(&AssistantMessage{
		Message: BetaMessage{
			Model: "claude-haiku-4-5-20251001",
			Usage: TokenUsage{InputTokens: 10, OutputTokens: 5},
		},
		ParentToolUseID: &subagentToolID,
	})

	result := &ResultMessage{
		Subtype: "success",
		Result:  "done",
		ModelUsage: map[string]ModelUsage{
			"claude-opus-4-20250514": {
				ContextWindow: 200000,
			},
			"claude-haiku-4-5-20251001": {
				ContextWindow: 200000,
			},
		},
		Usage: TokenUsage{InputTokens: 110, OutputTokens: 55},
	}
	b.OnResult(result)

	if completedResult == nil {
		t.Fatal("OnTurnComplete was not called")
	}
	if completedResult.Model != "claude/claude-opus-4-20250514" {
		t.Errorf("result.Model = %q, want %q", completedResult.Model, "claude/claude-opus-4-20250514")
	}
	// Context window should match the primary model.
	b.mu.Lock()
	cw := b.contextWindow
	b.mu.Unlock()
	if cw != 200000 {
		t.Errorf("contextWindow = %d, want 200000", cw)
	}
}

func TestOnResult_FallbackToResultUsage(t *testing.T) {
	// Verifies OnResult uses the result's cumulative usage when no per-call
	// usage is available (lastUsage is nil).
	t.Parallel()

	var completedResult *delegator.TurnResult

	b := &Backend{}
	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completedResult = r },
	}
	applyHandler(b, handler)
	// Ensure lastUsage is nil (beginTurn already resets it).

	result := &ResultMessage{
		Subtype: "success",
		Result:  "done",
		Usage: TokenUsage{
			InputTokens:              1000,
			OutputTokens:             200,
			CacheReadInputTokens:     400,
			CacheCreationInputTokens: 100,
		},
	}
	b.OnResult(result)

	if completedResult == nil {
		t.Fatal("OnTurnComplete was not called")
	}
	if completedResult.Usage == nil {
		t.Fatal("usage is nil")
	}
	if completedResult.Usage.InputTokens != 1000 {
		t.Errorf("usage.InputTokens = %d, want 1000", completedResult.Usage.InputTokens)
	}
	if completedResult.Usage.OutputTokens != 200 {
		t.Errorf("usage.OutputTokens = %d, want 200", completedResult.Usage.OutputTokens)
	}
	if completedResult.Usage.CacheReadInputTokens != 400 {
		t.Errorf("usage.CacheReadInputTokens = %d, want 400", completedResult.Usage.CacheReadInputTokens)
	}
	if completedResult.Usage.CacheCreationInputTokens != 100 {
		t.Errorf("usage.CacheCreationInputTokens = %d, want 100", completedResult.Usage.CacheCreationInputTokens)
	}
}

func TestOnResult_SignalsWaitForTurn(t *testing.T) {
	// Verifies OnResult pushes to turnResultCh so that WaitForTurn unblocks.
	t.Parallel()

	b := &Backend{}
	handler := &testHandler{}
	applyHandler(b, handler)

	// Start WaitForTurn in a goroutine.
	done := make(chan error, 1)
	go func() {
		done <- b.WaitForTurn(context.Background())
	}()

	// No settling sleep needed here (unlike a naive "give the goroutine a
	// moment to start waiting" guess, which would be a #1519-class flake risk
	// under load): applyHandler above already installed turnResultCh —
	// buffered(1) — before this goroutine was even spawned, and OnResult's
	// send below is non-blocking into that buffer. So the value lands
	// regardless of whether WaitForTurn's select has been reached yet; the
	// goroutine picks it up whenever it's scheduled, with no window where the
	// signal could be dropped.
	result := &ResultMessage{
		Subtype: "success",
		Result:  "done",
		Usage:   TokenUsage{},
	}
	b.OnResult(result)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitForTurn: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForTurn did not unblock after OnResult")
	}
}

func TestOnResult_NilHandler(t *testing.T) {
	// Verifies OnResult doesn't panic when no handler is set.
	t.Parallel()

	b := &Backend{}
	// No beginTurn — handler is nil.

	result := &ResultMessage{
		Subtype: "success",
		Result:  "orphan result",
		Usage:   TokenUsage{},
	}
	// Should not panic.
	b.OnResult(result)
}

func TestOnResult_NilResultCh(t *testing.T) {
	// Verifies OnResult doesn't panic when turnResultCh is nil.
	t.Parallel()

	var completedResult *delegator.TurnResult
	b := &Backend{}
	b.turnMu.Lock()
	b.turnActive = true
	b.turnEvents = &delegator.TurnEvents{
		OnTurnComplete: func(r *delegator.TurnResult) { completedResult = r },
	}
	b.turnMu.Unlock()
	// turnResultCh is nil — should still complete without panic.

	result := &ResultMessage{
		Subtype: "success",
		Result:  "done",
		Usage:   TokenUsage{},
	}
	b.OnResult(result)

	if completedResult == nil {
		t.Fatal("OnTurnComplete was not called")
	}
}

func TestOnResult_ClearsLastUsage(t *testing.T) {
	// Verifies that OnResult resets lastUsage to nil for the next turn.
	t.Parallel()

	b := &Backend{}
	handler := &testHandler{}
	applyHandler(b, handler)

	// Set lastUsage as if from an assistant message.
	b.mu.Lock()
	b.lastUsage = &TokenUsage{InputTokens: 500}
	b.mu.Unlock()

	result := &ResultMessage{
		Subtype: "success",
		Result:  "done",
		Usage:   TokenUsage{},
	}
	b.OnResult(result)

	b.mu.Lock()
	if b.lastUsage != nil {
		t.Error("lastUsage should be nil after OnResult")
	}
	b.mu.Unlock()
}

func TestOnResult_PreAnswerReDispatches(t *testing.T) {
	// Verifies that when PreAnswerNudgeFunc returns a non-empty follow-up on
	// the first OnResult, ccstream re-arms the same handler, sends the
	// follow-up via the writer with NO priority (plain user message), and
	// SKIPS firing OnTurnComplete. A second OnResult then fires
	// OnTurnComplete with the revised result. This is the delegated
	// equivalent of the API transport's pre_answer verification loop.
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{
		writer: NewWriter(nopWriteCloser{&buf}),
	}
	b.typingFunc = func(bool) {}

	var completedCount int
	var completedResult *delegator.TurnResult
	var preAnswerCalls int
	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) {
			completedCount++
			completedResult = r
		},
		PreAnswerNudgeFunc: func(_ *delegator.TurnResult) string {
			preAnswerCalls++
			if preAnswerCalls == 1 {
				return "verify your answer"
			}
			return ""
		},
	}
	applyHandler(b, handler)

	b.turnMu.Lock()
	b.turnText.WriteString("original")
	b.turnMu.Unlock()

	// Round 1: pre_answer fires — should re-arm instead of completing.
	b.OnResult(&ResultMessage{Subtype: "success", Result: "", ModelUsage: map[string]ModelUsage{}})

	if completedCount != 0 {
		t.Errorf("OnTurnComplete should not fire on round 1 (pre_answer re-dispatched); fired %d times", completedCount)
	}
	if preAnswerCalls != 1 {
		t.Errorf("PreAnswerNudgeFunc should have fired once, got %d", preAnswerCalls)
	}
	if !strings.Contains(buf.String(), "verify your answer") {
		t.Errorf("writer should contain follow-up prompt, got: %q", buf.String())
	}
	if !b.IsTurnInFlight() {
		t.Error("turn should be re-armed and in flight after pre_answer re-dispatch")
	}

	// Simulate round 2 text and result.
	b.turnMu.Lock()
	b.turnText.WriteString("revised")
	b.turnMu.Unlock()
	b.OnResult(&ResultMessage{Subtype: "success", Result: "", ModelUsage: map[string]ModelUsage{}})

	if completedCount != 1 {
		t.Errorf("OnTurnComplete should fire once after round 2, got %d", completedCount)
	}
	if completedResult == nil || completedResult.Text != "revised" {
		t.Errorf("final result.Text = %v, want %q", completedResult, "revised")
	}
	if b.IsTurnInFlight() {
		t.Error("turn should be completed after round 2")
	}
}

func TestOnResult_PreAnswerEmptyReturnCompletesNormally(t *testing.T) {
	// Verifies that when PreAnswerNudgeFunc returns "" (gate not firing),
	// OnResult falls through to the standard completion path without any
	// writer traffic. Matches the no-nudger case from the caller's side.
	t.Parallel()

	var buf bytes.Buffer
	b := &Backend{
		writer: NewWriter(nopWriteCloser{&buf}),
	}
	b.typingFunc = func(bool) {}

	var completed *delegator.TurnResult
	handler := &testHandler{
		OnTurnComplete:     func(r *delegator.TurnResult) { completed = r },
		PreAnswerNudgeFunc: func(_ *delegator.TurnResult) string { return "" },
	}
	applyHandler(b, handler)
	b.turnMu.Lock()
	b.turnText.WriteString("final answer")
	b.turnMu.Unlock()

	b.OnResult(&ResultMessage{Subtype: "success", ModelUsage: map[string]ModelUsage{}})

	if completed == nil {
		t.Fatal("OnTurnComplete should fire when pre_answer returns empty")
	}
	if completed.Text != "final answer" {
		t.Errorf("result.Text = %q, want %q", completed.Text, "final answer")
	}
	if buf.Len() != 0 {
		t.Errorf("writer should stay empty when pre_answer returns empty, got: %q", buf.String())
	}
}

// ---------------------------------------------------------------------------
// OnSystem
// ---------------------------------------------------------------------------

func TestOnSystem_Init(t *testing.T) {
	// Verifies OnSystem/init sets sessionID, model, closes readyCh, and fires
	// onSessionReady.
	t.Parallel()

	var readySessID string
	b := &Backend{
		readyCh:      make(chan struct{}),
		pendingPerms: make(map[string]*pendingPermission),
		outstanding:  delegator.NewOutstandingRegistry(),
	}
	b.SetOnSessionReady(func(id string) { readySessID = id })

	raw := json.RawMessage(`{
		"type": "system",
		"subtype": "init",
		"claude_code_version": "1.0.27",
		"cwd": "/tmp",
		"model": "claude-sonnet-4-20250514",
		"permissionMode": "default",
		"tools": ["Bash"],
		"session_id": "sess-init-001"
	}`)

	b.OnSystem("init", raw)

	if b.SessionID() != "sess-init-001" {
		t.Errorf("SessionID = %q, want %q", b.SessionID(), "sess-init-001")
	}
	b.mu.Lock()
	model := b.lastModel
	initMsg := b.initMsg
	b.mu.Unlock()
	if model != "claude-sonnet-4-20250514" {
		t.Errorf("lastModel = %q, want %q", model, "claude-sonnet-4-20250514")
	}
	if initMsg == nil {
		t.Error("initMsg is nil")
	}
	if readySessID != "sess-init-001" {
		t.Errorf("onSessionReady got %q, want %q", readySessID, "sess-init-001")
	}

	// readyCh should be closed.
	select {
	case <-b.readyCh:
		// OK.
	default:
		t.Error("readyCh not closed after init")
	}
}

func TestOnSystem_InitIdempotent(t *testing.T) {
	// Verifies OnSystem/init closes readyCh only once (readyOnce prevents
	// double-close panic).
	t.Parallel()

	b := &Backend{
		readyCh:      make(chan struct{}),
		pendingPerms: make(map[string]*pendingPermission),
		outstanding:  delegator.NewOutstandingRegistry(),
	}

	raw := json.RawMessage(`{
		"type": "system", "subtype": "init",
		"claude_code_version": "1.0", "cwd": "/tmp",
		"model": "test", "permissionMode": "default", "tools": [],
		"session_id": "sess-1"
	}`)

	b.OnSystem("init", raw)
	// Second call should not panic on double-close.
	b.OnSystem("init", raw)

	select {
	case <-b.readyCh:
	default:
		t.Error("readyCh not closed")
	}
}

func TestOnSystem_InitBadJSON(t *testing.T) {
	// Verifies OnSystem/init silently ignores malformed JSON.
	t.Parallel()

	b := &Backend{
		readyCh:      make(chan struct{}),
		pendingPerms: make(map[string]*pendingPermission),
		outstanding:  delegator.NewOutstandingRegistry(),
	}

	b.OnSystem("init", json.RawMessage(`{invalid json`))

	if b.SessionID() != "" {
		t.Error("SessionID should be empty after bad JSON")
	}
	// readyCh should NOT be closed.
	select {
	case <-b.readyCh:
		t.Error("readyCh should not be closed after bad JSON")
	default:
	}
}

// compactionStartSignalled reports whether the armed compaction-start waiter
// was signalled. The channel is buffered, so OnSystem's send lands without a
// receiver and the check is synchronous.
func compactionStartSignalled(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestOnSystem_StatusCompacting(t *testing.T) {
	// Verifies OnSystem/status with status="compacting" signals the armed
	// compaction-start waiter.
	t.Parallel()

	b := &Backend{}
	b.ArmCompactionStartWait()
	ch := b.compactStartCh

	status := "compacting"
	raw, _ := json.Marshal(StatusMessage{Status: &status})
	b.OnSystem("status", raw)

	if !compactionStartSignalled(ch) {
		t.Error("compaction-start waiter was not signalled")
	}
}

func TestOnSystem_StatusNonCompacting(t *testing.T) {
	// Verifies OnSystem/status with a non-compacting status does NOT signal
	// the compaction-start waiter.
	t.Parallel()

	b := &Backend{}
	b.ArmCompactionStartWait()
	ch := b.compactStartCh

	other := "idle"
	raw, _ := json.Marshal(StatusMessage{Status: &other})
	b.OnSystem("status", raw)

	if compactionStartSignalled(ch) {
		t.Error("compaction-start waiter should not be signalled for non-compacting status")
	}
}

func TestOnSystem_StatusNilStatus(t *testing.T) {
	// Verifies OnSystem/status with nil status does NOT signal the
	// compaction-start waiter.
	t.Parallel()

	b := &Backend{}
	b.ArmCompactionStartWait()
	ch := b.compactStartCh

	raw, _ := json.Marshal(StatusMessage{Status: nil})
	b.OnSystem("status", raw)

	if compactionStartSignalled(ch) {
		t.Error("compaction-start waiter should not be signalled for nil status")
	}
}

func TestOnSystem_CompactBoundary(t *testing.T) {
	// Verifies OnSystem/compact_boundary resolves the armed compaction wait
	// with success.
	t.Parallel()

	b := &Backend{compactCh: make(chan error, 1)}

	raw, _ := json.Marshal(CompactBoundaryMessage{
		CompactMetadata: CompactMetadata{
			Trigger:   "auto",
			PreTokens: 150000,
		},
	})
	b.OnSystem("compact_boundary", raw)

	select {
	case err := <-b.compactCh:
		if err != nil {
			t.Errorf("compaction wait resolved with %v, want nil", err)
		}
	default:
		t.Error("compaction wait was not resolved by compact_boundary")
	}
}

// TestOnSystem_ModelRefusalFallback_LogsInfoAndNotifiesChat covers #1968 and
// #2200: CC can swap a session's model mid-process (a safeguard refusal + a
// silent fallback retry). The event is logged with the record's `content`
// verbatim (#1968: the only prose naming both models), at INFO rather than
// WARN, and shown in the session's chat naming the model now answering (Dick,
// 2026-10-06 on #2200).
//
// The fixture uses the WIRE (stream-json) field names — snake_case
// (original_model, fallback_model, session_id, ...) — NOT the camelCase
// shape CC writes to its own on-disk transcript for the same event. Confirmed
// by decompiling the shipped CLI binary (see protocol.go's
// ModelRefusalFallbackMessage doc comment).
//
// Not parallel: log.SetOutput and log.SetWarnHook are process-global.
func TestOnSystem_ModelRefusalFallback_LogsInfoAndNotifiesChat(t *testing.T) {
	b := &Backend{}
	b.startOpts.SessionKey = "clutch/c1"
	var notices []string
	var noticeKeys []string
	b.onModelFallback = func(sessionKey, notice string) {
		noticeKeys = append(noticeKeys, sessionKey)
		notices = append(notices, notice)
	}

	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(nil) })
	var mu sync.Mutex
	var warned []string
	log.SetWarnHook(func(level log.Level, component, msg string) {
		mu.Lock()
		defer mu.Unlock()
		warned = append(warned, level.String()+" "+msg)
	})
	t.Cleanup(func() { log.SetWarnHook(nil) })

	const content = `Opus 5.5's safeguards flagged this session. Opus 4.8 is answering instead, or you can edit and retry with Opus 5.5.

Details: ` + "`[cyber]`"

	// The 2026-10-06 incident, in the wire shape.
	raw := []byte(`{"type":"system","subtype":"model_refusal_fallback","trigger":"refusal","direction":"retry","scope":"session","original_model":"claude-opus-5-5","fallback_model":"claude-opus-4-8","request_id":"req_011CfkfhGxWkiMkZ5HbyhzF9","api_refusal_category":"cyber","api_refusal_explanation":"This request triggered restrictions on violative cyber content and was blocked under Anthropic's Usage Policy.","retracted_message_uuids":[],"refused_user_message_uuid":"752aa4b8-4a31-43ca-8a0f-f67133ae391e","content":` + jsonQuote(content) + `,"uuid":"0897218a-1ee7-4410-b3e6-5aacc1a555c4","session_id":"5327d791-ca23-4fe4-895d-966db6e7905e"}`)

	b.OnSystem("model_refusal_fallback", json.RawMessage(raw))

	var e string
	for _, l := range strings.Split(out.String(), "\n") {
		if strings.Contains(l, "model_refusal_fallback") {
			e = l
		}
	}
	if e == "" {
		t.Fatalf("model_refusal_fallback was not logged; log:\n%s", out.String())
	}
	if !strings.Contains(e, " INFO ") {
		t.Errorf("logged as %q, want INFO", e)
	}
	mu.Lock()
	for _, w := range warned {
		if strings.Contains(w, "model_refusal_fallback") {
			t.Errorf("logged at WARN/ERROR, want INFO only: %s", w)
		}
	}
	mu.Unlock()
	for _, want := range []string{"claude-opus-5-5", "claude-opus-4-8", "5327d791-ca23-4fe4-895d-966db6e7905e", "category=cyber",
		strings.ReplaceAll(content, "\n", "\\n")} {
		if !strings.Contains(e, want) {
			t.Errorf("log line missing %q: %s", want, e)
		}
	}

	if len(notices) != 1 {
		t.Fatalf("chat notices = %q, want one", notices)
	}
	if noticeKeys[0] != "clutch/c1" {
		t.Errorf("notice went to session %q, want this backend's clutch/c1", noticeKeys[0])
	}
	for _, want := range []string{"claude-opus-5-5", "claude-opus-4-8", "cyber", "This session now runs on claude-opus-4-8"} {
		if !strings.Contains(notices[0], want) {
			t.Errorf("notice missing %q: %s", want, notices[0])
		}
	}
}

// TestFormatModelFallbackNotice_LocalScope: a subagent or side request that
// fell back leaves the session's model alone, and the notice says so.
func TestFormatModelFallbackNotice_LocalScope(t *testing.T) {
	n := FormatModelFallbackNotice("local", "claude-opus-5-5", "claude-opus-4-8", "")
	if strings.Contains(n, "now runs on") || !strings.Contains(n, "unchanged") || strings.Contains(n, "category") {
		t.Errorf("local notice = %q", n)
	}
}

// TestOnSystem_ModelRefusalFallback_RetractsTheNamedFrame is #2255 end to
// end: OnAssistant passes the stream frame's uuid on the naming event and
// OnSystem passes retracted_message_uuids on the refusal, so the ledger does
// not wait out the flush barrier for the retracted frame's never-coming
// line. Asserted only through the barrier — the book belongs to the adapter
// goroutine, so the test touches no book state. Not parallel: it sets the
// bound.
func TestOnSystem_ModelRefusalFallback_RetractsTheNamedFrame(t *testing.T) {
	orig := ccBarrierBound
	ccBarrierBound = time.Minute // far past the deadline below: waiting it out fails
	t.Cleanup(func() { ccBarrierBound = orig })
	b := newTestBackend(&bytes.Buffer{})
	lg := newCCLedger(b, "cap/c1", "cap", nil)
	b.ledger.Store(lg)
	t.Cleanup(lg.close)
	lg.enqueue(ccEvent{kind: ccSessionFile, id: "transcript.jsonl"}) // a main tail is running

	var msg AssistantMessage
	if err := json.Unmarshal([]byte(`{"type":"assistant","uuid":"u1","message":{"id":"m1","model":"claude-opus-5","content":[{"type":"text","text":"partial"}],"usage":{"input_tokens":4,"output_tokens":8}}}`), &msg); err != nil {
		t.Fatal(err)
	}
	b.OnAssistant(&msg)
	b.OnSystem("model_refusal_fallback", json.RawMessage(`{"type":"system","subtype":"model_refusal_fallback","trigger":"refusal","direction":"retry","scope":"session","original_model":"claude-opus-5-5","fallback_model":"claude-opus-4-8","request_id":"req_011CfpamB5bjpwZJ5GJjfEnL","api_refusal_category":"cyber","retracted_message_uuids":["u1"],"content":"Opus 5.5's safeguards flagged this session. Opus 4.8 is answering instead."}`))

	done := make(chan struct{})
	go func() { lg.flush(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("flush waited out its bound: the retracted frame's uuid never reached the ledger")
	}
}

// jsonQuote JSON-encodes a Go string for splicing into a hand-built JSON
// fixture literal above (keeps the fixture readable as a raw string while
// still producing valid embedded JSON for a multi-line value).
func jsonQuote(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	return string(b)
}

// TestOnSystem_ModelRefusalFallback_BadJSONDoesNotPanic mirrors the existing
// "bad json" coverage for other system subtypes (e.g. compact_boundary): a
// malformed record must be dropped, not crash the reader goroutine.
func TestOnSystem_ModelRefusalFallback_BadJSONDoesNotPanic(t *testing.T) {
	b := &Backend{}
	b.OnSystem("model_refusal_fallback", json.RawMessage(`{bad json`)) // must not panic
}

func TestOnSystem_CompactBoundaryBadJSON(t *testing.T) {
	// Verifies OnSystem/compact_boundary silently ignores bad JSON.
	t.Parallel()

	b := &Backend{compactCh: make(chan error, 1)}

	b.OnSystem("compact_boundary", json.RawMessage(`{bad json`))

	select {
	case err := <-b.compactCh:
		t.Errorf("compaction wait should not resolve on bad JSON, got %v", err)
	default:
	}
}

func TestArmCompactionWait_SignaledByCompactBoundary(t *testing.T) {
	// Verifies that ArmCompactionWait + WaitForCompaction blocks until
	// compact_boundary is received.
	t.Parallel()

	b := &Backend{}
	b.ArmCompactionWait()

	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	go func() {
		done <- b.WaitForCompaction(ctx)
	}()

	// No sleep needed: nothing has fed compact_boundary yet, so this check
	// holds regardless of goroutine scheduling — a fixed "give it a moment"
	// sleep here would only add a #1519-class timing guess with no extra
	// verification value.
	select {
	case <-done:
		t.Fatal("WaitForCompaction returned before compact_boundary")
	default:
	}

	// Fire compact_boundary.
	raw, _ := json.Marshal(CompactBoundaryMessage{
		CompactMetadata: CompactMetadata{PreTokens: 100000},
	})
	b.OnSystem("compact_boundary", raw)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitForCompaction: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitForCompaction did not return after compact_boundary")
	}
}

func TestArmCompactionWait_ContextCancellation(t *testing.T) {
	// Verifies WaitForCompaction respects context cancellation.
	t.Parallel()

	b := &Backend{}
	b.ArmCompactionWait()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.WaitForCompaction(ctx) }()

	// No settling sleep needed: cancel() closes ctx.Done(), and a closed
	// channel stays observably closed however late WaitForCompaction's
	// select reaches it — ordering can't drop this signal (unlike a real
	// channel send racing an unarmed receiver, #1519).
	cancel()

	select {
	case err := <-done:
		if err != context.Canceled {
			t.Fatalf("WaitForCompaction err = %v, want context.Canceled", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitForCompaction did not return after context cancel")
	}
}

func TestWaitForCompaction_NoArm(t *testing.T) {
	// Verifies WaitForCompaction returns immediately if not armed.
	t.Parallel()

	b := &Backend{}
	if err := b.WaitForCompaction(context.Background()); err != nil {
		t.Fatalf("WaitForCompaction (unarmed): %v", err)
	}
}

func TestArmCompactionWait_OneShot(t *testing.T) {
	// Verifies compactCh is consumed (and cleared) by the first
	// WaitForCompaction call after compact_boundary fires, so a second call
	// returns immediately (unarmed).
	t.Parallel()

	b := &Backend{}
	b.ArmCompactionWait()

	raw, _ := json.Marshal(CompactBoundaryMessage{
		CompactMetadata: CompactMetadata{PreTokens: 50000},
	})
	b.OnSystem("compact_boundary", raw)

	// First call should unblock.
	ctx := context.Background()
	if err := b.WaitForCompaction(ctx); err != nil {
		t.Fatalf("WaitForCompaction (first): %v", err)
	}

	// Second call without re-arming: channel is nil, returns immediately.
	if err := b.WaitForCompaction(ctx); err != nil {
		t.Fatalf("WaitForCompaction (second, unarmed): %v", err)
	}
}

func TestWaitForCompaction_IdleWithoutBoundary(t *testing.T) {
	// #1267: when the /compact run goes idle without a compact_boundary (the
	// backend declined, e.g. "Not enough messages to compact"), WaitForCompaction
	// must unblock promptly with ErrCompactionNoBoundary rather than stalling out
	// the timeout — otherwise the session's inbox stays held for the full 5 min.
	t.Parallel()

	b := &Backend{}
	b.ArmCompactionWait()

	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { done <- b.WaitForCompaction(ctx) }()

	// No settling sleep needed (#1526): resolveCompactionWait no longer signals
	// resolution by nil-ing shared fields, so it can't race a WaitForCompaction
	// call that hasn't yet captured its local copy of compactCh — the channel
	// identity is stable and the outcome value is buffered on it regardless of
	// which goroutine reaches its critical section first. A fixed sleep here
	// used to be load-bearing (masked a real bug, see git history/#1526); it
	// no longer is.
	select {
	case <-done:
		t.Fatal("WaitForCompaction returned before idle")
	default:
	}

	// Fire session_state_changed:idle with NO preceding compact_boundary.
	raw, _ := json.Marshal(SessionStateMessage{Subtype: "session_state_changed", State: "idle"})
	b.OnSystem("session_state_changed", raw)

	select {
	case err := <-done:
		if !errors.Is(err, delegator.ErrCompactionNoBoundary) {
			t.Fatalf("WaitForCompaction err = %v, want ErrCompactionNoBoundary", err)
		}
	case <-time.After(time.Second):
		t.Fatal("WaitForCompaction did not return after idle-without-boundary")
	}
}

func TestWaitForCompaction_BoundaryThenIdleSucceeds(t *testing.T) {
	// A real compaction fires compact_boundary BEFORE idle. The boundary clears
	// the wait (returns nil); the subsequent idle's abort check must NOT then
	// mis-signal — the wait is already satisfied.
	t.Parallel()

	b := &Backend{}
	b.ArmCompactionWait()

	braw, _ := json.Marshal(CompactBoundaryMessage{CompactMetadata: CompactMetadata{PreTokens: 100000}})
	b.OnSystem("compact_boundary", braw)

	// Boundary already fired: WaitForCompaction returns nil (success).
	if err := b.WaitForCompaction(context.Background()); err != nil {
		t.Fatalf("WaitForCompaction after boundary: %v", err)
	}

	// A trailing idle must be a no-op (channels already cleared).
	iraw, _ := json.Marshal(SessionStateMessage{Subtype: "session_state_changed", State: "idle"})
	b.OnSystem("session_state_changed", iraw) // must not panic

	// Still returns nil (unarmed), never the abort sentinel.
	if err := b.WaitForCompaction(context.Background()); err != nil {
		t.Fatalf("WaitForCompaction (post-idle, unarmed): %v", err)
	}
}

func TestOnSystem_TaskStarted(t *testing.T) {
	// task_started is a no-op — agent tracking happens in OnAssistant via
	// tool_use detection. Verify no status is emitted.
	t.Parallel()

	var called bool
	b := &Backend{}
	b.SetOnSubagentStatus(func(string) { called = true })

	raw, _ := json.Marshal(TaskEvent{
		Subtype:     "task_started",
		Description: "Fixing the bug",
	})
	b.OnSystem("task_started", raw)

	if called {
		t.Error("OnStatus should not be called for task_started (tracking is via tool_use)")
	}
}

func TestOnSystem_TaskNotificationCompleted(t *testing.T) {
	// With no tracked subagents, task_notification (completed) signals the
	// cleared state with an empty detail (no subagents running).
	t.Parallel()

	statusCalled := false
	var statusText string
	b := &Backend{}
	b.SetOnSubagentStatus(func(detail string) { statusCalled = true; statusText = detail })

	raw, _ := json.Marshal(TaskEvent{
		Subtype: "task_notification",
		Status:  "completed",
		Summary: "Bug is fixed",
	})
	b.OnSystem("task_notification", raw)

	if !statusCalled || statusText != "" {
		t.Errorf("statusText = %q (called=%v), want empty cleared detail", statusText, statusCalled)
	}
}

func TestOnSystem_TaskNotificationCompleted_WithTracked(t *testing.T) {
	// A task_notification carrying NO identity — no tool_use_id, no task_id —
	// still decrements the tracker, because it names nothing better to remove.
	// This is the one surviving count-based path after #1770 moved identified
	// completions to exact-match (see the handler); an identified notification
	// for an untracked id removes NOTHING, which is what
	// TestTaskNotificationRemovesNamedEntry pins.
	t.Parallel()

	var statusText string
	b := &Backend{}
	b.SetOnSubagentStatus(func(detail string) { statusText = detail })
	b.agents.Add("ag1", "fix bug")

	raw, _ := json.Marshal(TaskEvent{
		Subtype: "task_notification",
		Status:  "completed",
		Summary: "Bug is fixed",
	})
	b.OnSystem("task_notification", raw)

	if b.agents.Pending() != 0 {
		t.Errorf("Pending() = %d, want 0", b.agents.Pending())
	}
	if statusText != "" {
		t.Errorf("statusText = %q, want empty cleared detail", statusText)
	}
}

func TestOnSystem_TaskProgress(t *testing.T) {
	// Verifies OnSystem/task_progress does NOT fire OnStatus.
	t.Parallel()

	var called bool
	b := &Backend{}
	b.SetOnSubagentStatus(func(string) { called = true })

	raw, _ := json.Marshal(TaskEvent{
		Subtype:     "task_progress",
		Description: "Still working",
	})
	b.OnSystem("task_progress", raw)

	if called {
		t.Error("OnStatus should not be called for task_progress")
	}
}

func TestOnSystem_UnknownSubtype(t *testing.T) {
	// Verifies OnSystem silently ignores unknown subtypes.
	t.Parallel()

	b := &Backend{}
	// Should not panic.
	b.OnSystem("unknown_future_subtype", json.RawMessage(`{"data":"whatever"}`))
}

func TestOnSystem_NilCallbacks(t *testing.T) {
	// Verifies OnSystem doesn't panic when all callbacks are nil.
	t.Parallel()

	b := &Backend{
		readyCh: make(chan struct{}),
	}

	// Init without callbacks.
	raw := json.RawMessage(`{
		"type": "system", "subtype": "init",
		"claude_code_version": "1.0", "cwd": "/tmp",
		"model": "test", "permissionMode": "default", "tools": [],
		"session_id": "s1"
	}`)
	b.OnSystem("init", raw) // onSessionReady is nil — should not panic.

	// Status without callback.
	status := "compacting"
	sRaw, _ := json.Marshal(StatusMessage{Status: &status})
	b.OnSystem("status", sRaw) // no compaction-start waiter armed — should not panic.
}

// ---------------------------------------------------------------------------
// OnReaderStopped
// ---------------------------------------------------------------------------

func TestOnReaderStopped_ClearsTurnState(t *testing.T) {
	// Verifies OnReaderStopped marks the backend as not running, fires
	// OnTurnComplete with an error message, stops typing, and unblocks
	// WaitForTurn.
	t.Parallel()

	var completedResult *delegator.TurnResult
	var typingCalls []bool

	b := &Backend{}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()
	b.typingFunc = func(v bool) { typingCalls = append(typingCalls, v) }

	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completedResult = r },
	}
	applyHandler(b, handler)

	testErr := fmt.Errorf("pipe broken")
	b.OnReaderStopped(testErr)

	// Running should be false.
	if b.IsRunning() {
		t.Error("IsRunning = true after OnReaderStopped")
	}
	// Turn should be cleared.
	if b.IsTurnInFlight() {
		t.Error("IsTurnInFlight = true after OnReaderStopped")
	}
	// OnTurnComplete should have been called with error info.
	if completedResult == nil {
		t.Fatal("OnTurnComplete was not called")
	}
	if !strings.Contains(completedResult.Text, "pipe broken") {
		t.Errorf("result.Text = %q, want to contain %q", completedResult.Text, "pipe broken")
	}
	// Typing should be stopped.
	if len(typingCalls) != 1 || typingCalls[0] {
		t.Errorf("typingCalls = %v, want [false]", typingCalls)
	}
}

func TestOnReaderStopped_UnblocksWaitForTurn(t *testing.T) {
	// Verifies that OnReaderStopped pushes to turnResultCh so WaitForTurn
	// unblocks.
	t.Parallel()

	b := &Backend{}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()
	handler := &testHandler{}
	applyHandler(b, handler)

	done := make(chan error, 1)
	go func() {
		done <- b.WaitForTurn(context.Background())
	}()

	// No settling sleep needed: applyHandler above installed turnResultCh —
	// buffered(1) — before this goroutine was spawned, and finalizeExit's
	// send into it is non-blocking, so the signal lands regardless of
	// whether WaitForTurn's select has been reached yet (see the identical
	// reasoning in TestOnResult_SignalsWaitForTurn, #1519).
	b.OnReaderStopped(fmt.Errorf("crash"))

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitForTurn: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForTurn did not unblock after OnReaderStopped")
	}
}

func TestOnReaderStopped_NoTurnInFlight(t *testing.T) {
	// Verifies OnReaderStopped handles the case where no turn is in flight
	// without panicking.
	t.Parallel()

	b := &Backend{}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()

	// Should not panic even with no turn.
	b.OnReaderStopped(fmt.Errorf("unexpected EOF"))

	if b.IsRunning() {
		t.Error("IsRunning should be false after OnReaderStopped")
	}
}

func TestOnReaderStopped_NilCallbacks(t *testing.T) {
	// Verifies OnReaderStopped doesn't panic when typingFunc, handler, and
	// resultCh are all nil/unset.
	t.Parallel()

	b := &Backend{}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()

	// No typing, no handler, no result channel. Should not panic.
	b.OnReaderStopped(fmt.Errorf("test error"))
}

func TestOnReaderStopped_ExpectedClose(t *testing.T) {
	// Verifies that when closing=true (set by Close), OnReaderStopped uses a
	// non-error turn-complete message instead of "exited unexpectedly".
	t.Parallel()

	var completedResult *delegator.TurnResult

	b := &Backend{}
	b.mu.Lock()
	b.running = true
	b.closing = true
	b.mu.Unlock()
	b.typingFunc = func(bool) {}

	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completedResult = r },
	}
	applyHandler(b, handler)

	b.OnReaderStopped(io.EOF)

	if completedResult == nil {
		t.Fatal("OnTurnComplete was not called")
	}
	if strings.Contains(completedResult.Text, "unexpectedly") {
		t.Errorf("result.Text = %q, should not say 'unexpectedly' for expected close", completedResult.Text)
	}
	if !strings.Contains(completedResult.Text, "Session closed") {
		t.Errorf("result.Text = %q, want to contain 'Session closed'", completedResult.Text)
	}
}

// ---------------------------------------------------------------------------
// finalizeExit — guards against the wedge-on-death cascade documented in
// TODO #744. Two paths can observe process death (waiter goroutine via
// cmd.Wait, reader goroutine via scanner EOF). Bookkeeping must run exactly
// once regardless of which fires first; if neither fires (the bug we hit),
// the backend is wedged with running=true and an in-flight handler that
// never completes.
// ---------------------------------------------------------------------------

func TestFinalizeExit_RunsOnlyOnce(t *testing.T) {
	// Verifies that calling finalizeExit twice (once per goroutine path)
	// only fires OnTurnComplete once. Without sync.Once, the in-flight
	// handler would receive a duplicate completion and the second call
	// would race with the cleared turnHandler.
	t.Parallel()

	var completionCount int
	b := &Backend{}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()
	b.typingFunc = func(bool) {}

	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completionCount++ },
	}
	applyHandler(b, handler)

	b.finalizeExit(fmt.Errorf("first call"))
	b.finalizeExit(fmt.Errorf("second call"))

	if completionCount != 1 {
		t.Errorf("OnTurnComplete fired %d times, want 1", completionCount)
	}
	if b.IsRunning() {
		t.Error("IsRunning = true after finalizeExit")
	}
}

func TestFinalizeExit_ConcurrentCallsRunOnce(t *testing.T) {
	// Stresses the sync.Once gate: 50 goroutines call finalizeExit
	// concurrently, mimicking the race between waiter and reader paths.
	// Exactly one OnTurnComplete must fire.
	t.Parallel()

	var completionCount atomic.Int32
	b := &Backend{}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()
	b.typingFunc = func(bool) {}

	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completionCount.Add(1) },
	}
	applyHandler(b, handler)

	const N = 50
	var wg sync.WaitGroup
	wg.Add(N)
	start := make(chan struct{})
	for i := 0; i < N; i++ {
		go func() {
			defer wg.Done()
			<-start
			b.finalizeExit(fmt.Errorf("racer"))
		}()
	}
	close(start)
	wg.Wait()

	if got := completionCount.Load(); got != 1 {
		t.Errorf("OnTurnComplete fired %d times under contention, want 1", got)
	}
}

func TestFinalizeExit_SubsequentOnReaderStoppedIsNoOp(t *testing.T) {
	// Simulates the production order: waiter goroutine calls finalizeExit
	// first (because cmd.Wait sees the death), then the reader goroutine
	// belatedly calls OnReaderStopped (which delegates to finalizeExit).
	// The reader path must not re-fire the completion handler or re-flip
	// state. This is the primary guarantee that fixes TODO #744.
	t.Parallel()

	var completionTexts []string
	b := &Backend{}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()
	b.typingFunc = func(bool) {}

	handler := &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) {
			completionTexts = append(completionTexts, r.Text)
		},
	}
	applyHandler(b, handler)

	// Waiter wins the race.
	b.finalizeExit(fmt.Errorf("exit code 1"))
	// Reader belatedly notices.
	b.OnReaderStopped(fmt.Errorf("scanner: read |0: file already closed"))

	if len(completionTexts) != 1 {
		t.Errorf("OnTurnComplete fired %d times, want 1: %v", len(completionTexts), completionTexts)
	}
	if len(completionTexts) > 0 && !strings.Contains(completionTexts[0], "exit code 1") {
		t.Errorf("completion text = %q, want first-call reason", completionTexts[0])
	}
	if b.IsRunning() {
		t.Error("IsRunning = true after finalizeExit")
	}
}

func TestClose_BoundedWaitWhenWaiterStalls(t *testing.T) {
	// Regression for the 2026-05-06 deadlock: when CC dies but the waiter
	// goroutine fails to deliver to b.waitCh (e.g. a stalled callback inside
	// finalizeExit), Close used to block forever on the post-SIGKILL receive.
	// That kept m.mu held in ResetSession/Get and silently froze every
	// subsequent inbound message for the agent. Close must now return within
	// a bounded time so the caller can release locks and respawn.
	t.Parallel()

	// Shrink production timeouts for the test. Restore on cleanup.
	prevG, prevT, prevK := closeGracefulWait, closeSigtermWait, closeSigkillWait
	closeGracefulWait = 50 * time.Millisecond
	closeSigtermWait = 25 * time.Millisecond
	closeSigkillWait = 25 * time.Millisecond
	t.Cleanup(func() {
		closeGracefulWait = prevG
		closeSigtermWait = prevT
		closeSigkillWait = prevK
	})

	var buf bytes.Buffer
	b := &Backend{
		writer: NewWriter(nopWriteCloser{&buf}),
		cmd:    &exec.Cmd{}, // Process: nil → Signal/Kill skip cleanly
		// waitCh intentionally never receives — simulates the stalled
		// waiter goroutine observed in production.
		waitCh: make(chan error, 1),
		// done already closed so the reader-goroutine wait at the bottom
		// of Close returns immediately.
		done:   closedDone(),
		cancel: func() {},
	}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()

	// Cap the test at a generous multiple of the worst-case bounded shutdown,
	// with an absolute floor. What this test guards against is Close hanging
	// FOREVER (the original #749-shaped deadlock) — not the shutdown landing
	// within some precise multiple of worst, which is a wall-clock assertion
	// scheduler jitter can blow through under load. 5x (500ms absolute, given
	// the shrunk waits above) was tight enough that a loaded host — several
	// concurrent `make test-one`/`make lint` runs plus a busy clickhouse-server,
	// none holding the /tmp/heavy lock this test itself respects — pushed
	// goroutine scheduling past it although Close was never actually stuck
	// (#1978). 20x plus a 2s floor keeps the same "must terminate, not hang"
	// guarantee while tolerating that level of contention.
	worst := closeGracefulWait + closeSigtermWait + closeSigkillWait
	margin := 20 * worst
	if margin < 2*time.Second {
		margin = 2 * time.Second
	}
	deadline := time.Now().Add(margin)

	doneCh := make(chan struct{})
	go func() {
		_ = b.Close()
		close(doneCh)
	}()

	select {
	case <-doneCh:
		// Close returned within the bound — exactly what we want.
	case <-time.After(time.Until(deadline)):
		t.Fatalf("Close did not return within %s; expected ~%s when waiter stalls", margin, worst)
	}
}

func closedDone() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}

// ---------------------------------------------------------------------------
// OnToolProgress
// ---------------------------------------------------------------------------

func TestOnToolProgress_KeepsTypingAlive(t *testing.T) {
	// Verifies OnToolProgress fires the typing indicator to keep it alive.
	t.Parallel()

	var typingCalls []bool
	b := &Backend{
		writer: NewWriter(nopWriteCloser{&bytes.Buffer{}}),
	}
	b.typingFunc = func(v bool) { typingCalls = append(typingCalls, v) }

	msg := &ToolProgressMessage{
		ToolUseID:          "t1",
		ToolName:           "Bash",
		ElapsedTimeSeconds: 5,
	}
	b.OnToolProgress(msg)

	if len(typingCalls) != 1 || !typingCalls[0] {
		t.Errorf("typingCalls = %v, want [true]", typingCalls)
	}
}

// ---------------------------------------------------------------------------
// OnStreamEvent
// ---------------------------------------------------------------------------

func TestOnStreamEvent_TextDelta(t *testing.T) {
	// Verifies OnStreamEvent extracts text_delta content from stream events
	// and fires the handler's OnText callback.
	t.Parallel()

	var deltas []string
	b := &Backend{}
	b.sessionEvents.Store(&delegator.SessionEvents{
		OnTextDelta: func(delta string) { deltas = append(deltas, delta) },
	})

	raw := json.RawMessage(`{
		"type": "stream_event",
		"event": {
			"type": "content_block_delta",
			"delta": {
				"type": "text_delta",
				"text": "Hello"
			}
		}
	}`)
	b.OnStreamEvent(raw)

	if len(deltas) != 1 || deltas[0] != "Hello" {
		t.Errorf("deltas = %v, want [Hello]", deltas)
	}
}

func TestOnStreamEvent_NonTextDelta(t *testing.T) {
	// Verifies OnStreamEvent ignores events that are not text_delta or thinking_delta.
	t.Parallel()

	var called bool
	b := &Backend{}
	b.sessionEvents.Store(&delegator.SessionEvents{
		OnText: func(text string) { called = true },
	})

	raw := json.RawMessage(`{
		"type": "stream_event",
		"event": {
			"type": "content_block_start",
			"delta": {
				"type": "tool_use",
				"text": ""
			}
		}
	}`)
	b.OnStreamEvent(raw)

	if called {
		t.Error("OnText should not be called for non-text_delta events")
	}
}

// TestOnStreamEvent_ThinkingDelta proves that thinking_delta subtypes in
// content_block_delta stream events dispatch to OnThinkingDelta (not
// OnTextDelta). This is the path that carries per-token thinking streaming
// from CC — previously dropped, now wired through turnevent.ThinkingDelta.
func TestOnStreamEvent_ThinkingDelta(t *testing.T) {
	t.Parallel()

	var textDeltas []string
	var thinkingDeltas []string
	b := &Backend{}
	b.sessionEvents.Store(&delegator.SessionEvents{
		OnTextDelta:     func(delta string) { textDeltas = append(textDeltas, delta) },
		OnThinkingDelta: func(delta string) { thinkingDeltas = append(thinkingDeltas, delta) },
	})

	raw := json.RawMessage(`{
		"type": "stream_event",
		"event": {
			"type": "content_block_delta",
			"delta": {
				"type": "thinking_delta",
				"thinking": "I should check "
			}
		}
	}`)
	b.OnStreamEvent(raw)

	if len(textDeltas) != 0 {
		t.Errorf("OnTextDelta fired for thinking_delta: %v", textDeltas)
	}
	if len(thinkingDeltas) != 1 || thinkingDeltas[0] != "I should check " {
		t.Errorf("thinkingDeltas = %v, want [I should check ]", thinkingDeltas)
	}
}

// TestOnStreamEvent_EmptyThinking proves an empty thinking_delta still fires
// OnThinkingDelta. The thinking indicator keys off the presence of thinking
// activity, not content — this model streams thinking with empty plaintext
// (only the signature), so gating on non-empty text would never light it.
func TestOnStreamEvent_EmptyThinking(t *testing.T) {
	t.Parallel()

	var called bool
	b := &Backend{}
	b.sessionEvents.Store(&delegator.SessionEvents{
		OnThinkingDelta: func(delta string) { called = true },
	})

	raw := json.RawMessage(`{
		"type": "stream_event",
		"event": {
			"type": "content_block_delta",
			"delta": {
				"type": "thinking_delta",
				"thinking": ""
			}
		}
	}`)
	b.OnStreamEvent(raw)

	if !called {
		t.Error("OnThinkingDelta should fire on presence, even for empty thinking delta")
	}
}

func TestOnStreamEvent_EmptyText(t *testing.T) {
	// Verifies OnStreamEvent ignores text_delta with empty text.
	t.Parallel()

	var called bool
	b := &Backend{}
	b.sessionEvents.Store(&delegator.SessionEvents{
		OnText: func(text string) { called = true },
	})

	raw := json.RawMessage(`{
		"type": "stream_event",
		"event": {
			"type": "content_block_delta",
			"delta": {
				"type": "text_delta",
				"text": ""
			}
		}
	}`)
	b.OnStreamEvent(raw)

	if called {
		t.Error("OnText should not be called for empty text delta")
	}
}

func TestOnStreamEvent_NilHandler(t *testing.T) {
	// Verifies OnStreamEvent doesn't panic when no handler is set.
	t.Parallel()

	b := &Backend{}
	raw := json.RawMessage(`{
		"type": "stream_event",
		"event": {
			"type": "content_block_delta",
			"delta": {"type": "text_delta", "text": "hello"}
		}
	}`)
	// Should not panic.
	b.OnStreamEvent(raw)
}

func TestOnStreamEvent_InvalidJSON(t *testing.T) {
	// Verifies OnStreamEvent handles malformed JSON gracefully.
	t.Parallel()

	var called bool
	b := &Backend{}
	b.sessionEvents.Store(&delegator.SessionEvents{
		OnText: func(text string) { called = true },
	})

	b.OnStreamEvent(json.RawMessage(`{not valid json`))

	if called {
		t.Error("OnText should not be called for invalid JSON")
	}
}

// TestOnStreamEvent_SubagentFiltered proves that stream events with
// parent_tool_use_id set are filtered out, matching the guard in OnAssistant.
// Without this, sub-agent deltas leak into the parent turn's StreamWriter.
func TestOnStreamEvent_SubagentFiltered(t *testing.T) {
	t.Parallel()

	var deltas []string
	b := &Backend{}
	b.sessionEvents.Store(&delegator.SessionEvents{
		OnTextDelta: func(delta string) { deltas = append(deltas, delta) },
	})

	// Sub-agent stream event — should be filtered.
	raw := json.RawMessage(`{
		"type": "stream_event",
		"parent_tool_use_id": "toolu_sub123",
		"event": {
			"type": "content_block_delta",
			"delta": {
				"type": "text_delta",
				"text": "sub-agent delta"
			}
		}
	}`)
	b.OnStreamEvent(raw)

	if len(deltas) != 0 {
		t.Errorf("OnTextDelta fired for sub-agent stream event: %v", deltas)
	}

	// Top-level stream event — should pass through.
	raw = json.RawMessage(`{
		"type": "stream_event",
		"event": {
			"type": "content_block_delta",
			"delta": {
				"type": "text_delta",
				"text": "top-level delta"
			}
		}
	}`)
	b.OnStreamEvent(raw)

	if len(deltas) != 1 || deltas[0] != "top-level delta" {
		t.Errorf("deltas = %v, want [top-level delta]", deltas)
	}
}

// ---------------------------------------------------------------------------
// OnControlResponse / OnControlCancelRequest
// ---------------------------------------------------------------------------

func TestOnControlResponse_NoMatchingWaiter(t *testing.T) {
	// Verifies OnControlResponse is safe when no waiter is registered.
	t.Parallel()

	b := &Backend{}
	// Should not panic — no pending controls, unknown request_id.
	b.OnControlResponse(json.RawMessage(`{"type":"control_response","response":{"subtype":"success","request_id":"unknown","response":{}}}`))
}

func TestOnControlResponse_RoutesToWaiter(t *testing.T) {
	// Verifies that OnControlResponse routes by request_id to the pending channel.
	t.Parallel()

	b := &Backend{
		pendingControls: make(map[string]chan json.RawMessage),
	}
	ch := make(chan json.RawMessage, 1)
	b.pendingControls["req-ctx-1"] = ch

	raw := json.RawMessage(`{"type":"control_response","response":{"subtype":"success","request_id":"req-ctx-1","response":{"totalTokens":50000,"maxTokens":200000}}}`)
	b.OnControlResponse(raw)

	select {
	case got := <-ch:
		if string(got) != string(raw) {
			t.Errorf("got %s, want %s", got, raw)
		}
	default:
		t.Error("expected response on channel, got nothing")
	}

	// Channel should be removed from pending map.
	b.pendingControlMu.Lock()
	_, stillPending := b.pendingControls["req-ctx-1"]
	b.pendingControlMu.Unlock()
	if stillPending {
		t.Error("request_id should be removed from pendingControls after delivery")
	}
}

// contextUsageRig answers one get_context_usage request and returns the
// "request" object the backend sent.
func contextUsageRig(t *testing.T, ask func(*Backend) error) map[string]any {
	t.Helper()
	pr, pw := io.Pipe()
	defer func() { _ = pw.Close() }()
	b := &Backend{writer: NewWriter(pw), pendingControls: make(map[string]chan json.RawMessage)}
	sent := make(chan map[string]any, 1)
	go func() {
		var env struct {
			RequestID string         `json:"request_id"`
			Request   map[string]any `json:"request"`
		}
		if err := json.NewDecoder(pr).Decode(&env); err != nil {
			sent <- nil
			return
		}
		go func() { _, _ = io.Copy(io.Discard, pr) }()
		sent <- env.Request
		b.OnControlResponse(json.RawMessage(fmt.Sprintf(`{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{"totalTokens":50000,"maxTokens":200000,"percentage":25,"autoCompactThreshold":160000,"model":"claude-sonnet-4-6","categories":[{"name":"System prompt","tokens":12000},{"name":"Messages","tokens":38000}]}}}`, env.RequestID)))
	}()
	if err := ask(b); err != nil {
		t.Fatalf("query: %v", err)
	}
	return <-sent
}

// TestGetContextWindow: the window query asks for a summary, the form CC
// answers with no count_tokens call (#3546).
func TestGetContextWindow(t *testing.T) {
	t.Parallel()
	var wnd *delegator.ContextWindow
	req := contextUsageRig(t, func(b *Backend) (err error) {
		wnd, err = b.GetContextWindow(context.Background())
		return err
	})
	if req["subtype"] != "get_context_usage" || req["detail"] != "summary" {
		t.Errorf("request = %v, want get_context_usage with detail summary", req)
	}
	// Model has the same spelling as TurnResult.Model (prefixedModel): the
	// agent writes both into the session's model field, so a bare id here made
	// the field flip spelling depending on which pipe wrote last (#1645).
	if want := (delegator.ContextWindow{MaxTokens: 200000, Model: "claude/claude-sonnet-4-6", TotalTokens: 50000}); *wnd != want {
		t.Errorf("window = %+v, want %+v", *wnd, want)
	}
}

// TestGetContextBreakdown: /context's breakdown asks for the exact figures.
func TestGetContextBreakdown(t *testing.T) {
	t.Parallel()
	var cats []delegator.ContextCategory
	req := contextUsageRig(t, func(b *Backend) (err error) {
		cats, err = b.GetContextBreakdown(context.Background())
		return err
	})
	if _, has := req["detail"]; has || req["subtype"] != "get_context_usage" {
		t.Errorf("request = %v, want get_context_usage with no detail", req)
	}
	if want := []delegator.ContextCategory{{Name: "System prompt", Tokens: 12000}, {Name: "Messages", Tokens: 38000}}; !slices.Equal(cats, want) {
		t.Errorf("categories = %+v, want %+v", cats, want)
	}
}

func TestOnControlCancelRequest(t *testing.T) {
	// Verifies OnControlCancelRequest removes the pending permission and
	// fires the registry's onEmpty hook when no more prompts are outstanding.
	t.Parallel()

	var clearedCalled bool
	b := &Backend{
		pendingPerms: make(map[string]*pendingPermission),
		outstanding:  delegator.NewOutstandingRegistry(),
	}
	b.SetOnPromptsCleared(func() { clearedCalled = true })

	// Add a pending permission via both stores (the production path stores
	// in pendingPerms and registers in outstanding atomically).
	b.pendingPerms["req-1"] = &pendingPermission{
		requestID: "req-1",
		toolName:  "Bash",
	}
	b.outstanding.Register("req-1", delegator.OutstandingPermission)

	b.OnControlCancelRequest("req-1")

	b.permMu.Lock()
	count := len(b.pendingPerms)
	b.permMu.Unlock()

	if count != 0 {
		t.Errorf("pending permissions count = %d, want 0", count)
	}
	if !clearedCalled {
		t.Error("onPromptsCleared was not called")
	}
}

func TestOnControlCancelRequest_StillPending(t *testing.T) {
	// Verifies onPromptsCleared is NOT fired when other prompts are still
	// outstanding after a cancel.
	t.Parallel()

	var clearedCalled bool
	b := &Backend{
		pendingPerms: make(map[string]*pendingPermission),
		outstanding:  delegator.NewOutstandingRegistry(),
	}
	b.SetOnPromptsCleared(func() { clearedCalled = true })

	b.pendingPerms["req-1"] = &pendingPermission{requestID: "req-1"}
	b.pendingPerms["req-2"] = &pendingPermission{requestID: "req-2"}
	b.outstanding.Register("req-1", delegator.OutstandingPermission)
	b.outstanding.Register("req-2", delegator.OutstandingPermission)

	b.OnControlCancelRequest("req-1")

	if clearedCalled {
		t.Error("onPromptsCleared should not be called when other prompts remain")
	}
	b.permMu.Lock()
	count := len(b.pendingPerms)
	b.permMu.Unlock()
	if count != 1 {
		t.Errorf("pending permissions count = %d, want 1", count)
	}
}

// ---------------------------------------------------------------------------
// WaitReady
// ---------------------------------------------------------------------------

func TestWaitReady_AlreadyReady(t *testing.T) {
	// Verifies WaitReady returns immediately when the backend is already
	// initialised (readyCh already closed).
	t.Parallel()

	b := &Backend{
		readyCh: make(chan struct{}),
	}
	close(b.readyCh) // Already ready.

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	if err := b.WaitReady(ctx); err != nil {
		t.Fatalf("WaitReady: %v", err)
	}
}

func TestWaitReady_ContextCancellation(t *testing.T) {
	// Verifies WaitReady respects context cancellation when the backend
	// is not ready.
	t.Parallel()

	b := &Backend{
		readyCh: make(chan struct{}),
	}

	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() {
		done <- b.WaitReady(ctx)
	}()

	cancel()

	select {
	case err := <-done:
		if err != context.Canceled {
			t.Errorf("WaitReady err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitReady did not return after context cancellation")
	}
}

func TestWaitReady_UnblockedByInit(t *testing.T) {
	// Verifies WaitReady unblocks when OnSystem/init is received.
	t.Parallel()

	b := &Backend{
		readyCh:      make(chan struct{}),
		pendingPerms: make(map[string]*pendingPermission),
		outstanding:  delegator.NewOutstandingRegistry(),
	}

	done := make(chan error, 1)
	go func() {
		done <- b.WaitReady(context.Background())
	}()

	// Simulate init message.
	raw := json.RawMessage(`{
		"type": "system", "subtype": "init",
		"claude_code_version": "1.0", "cwd": "/tmp",
		"model": "test", "permissionMode": "default", "tools": [],
		"session_id": "s1"
	}`)
	// No settling sleep needed: OnSystem/init closes readyCh (sync.Once),
	// and a closed channel stays observably closed whenever WaitReady's
	// select reaches it — order-independent, unlike a value racing an
	// unarmed receiver (#1519).
	b.OnSystem("init", raw)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitReady: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitReady did not unblock after init")
	}
}

func TestWaitReady_UnblockedByInitControlResponse(t *testing.T) {
	// Verifies WaitReady unblocks when a control_response matching the
	// initialize request ID is received. This is the code path for fresh
	// sessions (no --resume) where CC responds with control_response
	// instead of system/init.
	t.Parallel()

	b := &Backend{
		readyCh:      make(chan struct{}),
		pendingPerms: make(map[string]*pendingPermission),
		outstanding:  delegator.NewOutstandingRegistry(),
		initReqID:    "init-42",
	}

	done := make(chan error, 1)
	go func() {
		done <- b.WaitReady(context.Background())
	}()

	// Simulate control_response to the initialize request.
	raw := json.RawMessage(`{
		"type": "control_response",
		"response": {
			"subtype": "success",
			"request_id": "init-42",
			"response": {}
		}
	}`)
	// No settling sleep needed — same close()-based reasoning as
	// TestWaitReady_UnblockedByInit above.
	b.OnControlResponse(raw)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitReady: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitReady did not unblock after initialize control_response")
	}

	// initReqID should be consumed (cleared).
	b.mu.Lock()
	if b.initReqID != "" {
		t.Errorf("initReqID not cleared, got %q", b.initReqID)
	}
	b.mu.Unlock()
}

func TestWaitReady_ControlResponseIgnoresNonInit(t *testing.T) {
	// Verifies that a control_response with a different request ID does
	// NOT close readyCh.
	t.Parallel()

	b := &Backend{
		readyCh:      make(chan struct{}),
		pendingPerms: make(map[string]*pendingPermission),
		outstanding:  delegator.NewOutstandingRegistry(),
		initReqID:    "init-42",
	}

	raw := json.RawMessage(`{
		"type": "control_response",
		"response": {
			"subtype": "success",
			"request_id": "other-99",
			"response": {}
		}
	}`)
	b.OnControlResponse(raw)

	// readyCh should still be open.
	select {
	case <-b.readyCh:
		t.Fatal("readyCh closed by non-matching control_response")
	default:
		// expected
	}
}

// ---------------------------------------------------------------------------
// Close (partial — only tests state; subprocess logic needs real process)
// ---------------------------------------------------------------------------

func TestClose_NotRunning(t *testing.T) {
	// Verifies Close returns nil immediately when the backend is not running.
	t.Parallel()

	b := &Backend{}
	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestClose_Idempotent(t *testing.T) {
	// Verifies that multiple Close calls on a non-running backend are safe.
	t.Parallel()

	b := &Backend{}
	_ = b.Close()
	if err := b.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
}

func TestClose_KillsLiveProcessWhenNotRunning(t *testing.T) {
	// P1-9: even when `running` has already been flipped to false (e.g. by a
	// finalize path), Close must still run the kill ladder and reap a live
	// subprocess — otherwise the CC process, its goroutines and stdin pipe leak
	// forever. Previously Close early-returned on !running and never killed.
	//
	// Not t.Parallel(): it mutates the package-global closeGracefulWait, which
	// would race the (parallel) TestClose_BoundedWaitWhenWaiterStalls.
	prevG := closeGracefulWait
	closeGracefulWait = 50 * time.Millisecond
	t.Cleanup(func() { closeGracefulWait = prevG })

	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	waitCh := make(chan error, 1)
	waited := make(chan struct{})
	go func() {
		waitCh <- cmd.Wait()
		close(waited)
	}()

	var buf bytes.Buffer
	b := &Backend{
		writer: NewWriter(nopWriteCloser{&buf}),
		cmd:    cmd,
		waitCh: waitCh,
		done:   closedDone(),
		cancel: func() {},
	}
	// running stays false — the backend was already marked dead by a finalize.

	if err := b.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-waited:
		// Process was signalled and reaped — correct.
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill() // cleanup so we don't leak the test process
		t.Fatal("live subprocess was not killed by Close when running==false")
	}
}

// ---------------------------------------------------------------------------
// Concurrency
// ---------------------------------------------------------------------------

func TestConcurrentOnAssistantAndOnResult(t *testing.T) {
	// Verifies that concurrent calls to OnAssistant and OnResult do not race.
	// This is a basic concurrency smoke test rather than a full race condition
	// proof — the -race detector catches actual data races.
	t.Parallel()

	b := &Backend{}

	handler := &testHandler{
		OnText:         func(string) {},
		OnToolStart:    func(string, string, string) {},
		OnTurnComplete: func(*delegator.TurnResult) {},
	}
	applyHandler(b, handler)

	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			b.OnAssistant(&AssistantMessage{
				Message: BetaMessage{
					Model: "test",
					Content: []ContentBlock{
						{Type: "text", Text: fmt.Sprintf("msg-%d", i)},
					},
					Usage: TokenUsage{InputTokens: i},
				},
			})
		}
	}()

	go func() {
		defer wg.Done()
		// Wait a bit, then send result.
		time.Sleep(5 * time.Millisecond)
		b.OnResult(&ResultMessage{
			Subtype: "success",
			Result:  "done",
			Usage:   TokenUsage{},
		})
	}()

	wg.Wait()
}

func TestNewRequestID_Unique(t *testing.T) {
	// Verifies newRequestID generates unique values across rapid calls.
	t.Parallel()

	seen := make(map[string]bool)
	for i := 0; i < 100; i++ {
		id := newRequestID()
		if seen[id] {
			t.Fatalf("duplicate request ID: %s", id)
		}
		seen[id] = true
	}
}

// ---------------------------------------------------------------------------
// logComponent
// ---------------------------------------------------------------------------

func TestLogComponent_WithLabel(t *testing.T) {
	// Proves logComponent includes the label when set.
	t.Parallel()
	b := &Backend{label: "helen-c123"}
	if got := b.logComponent(); got != "ccstream:helen-c123" {
		t.Errorf("logComponent() = %q, want %q", got, "ccstream:helen-c123")
	}
}

func TestLogComponent_NoLabel(t *testing.T) {
	// Proves logComponent returns the bare prefix when no label is set.
	t.Parallel()
	b := &Backend{}
	if got := b.logComponent(); got != "ccstream" {
		t.Errorf("logComponent() = %q, want %q", got, "ccstream")
	}
}

// ---------------------------------------------------------------------------
// describeExitError
// ---------------------------------------------------------------------------

func TestDescribeExitError_Nil(t *testing.T) {
	// Proves nil error returns a clean status message.
	t.Parallel()
	if got := describeExitError(nil); got != "exit status 0" {
		t.Errorf("describeExitError(nil) = %q, want %q", got, "exit status 0")
	}
}

func TestDescribeExitError_NonExitError(t *testing.T) {
	// Proves non-exec.ExitError falls back to err.Error().
	t.Parallel()
	err := errors.New("some weird error")
	if got := describeExitError(err); got != "some weird error" {
		t.Errorf("describeExitError = %q, want %q", got, "some weird error")
	}
}

func TestDescribeExitError_RealProcess(t *testing.T) {
	// Proves describeExitError extracts a real exit code from a failed process.
	t.Parallel()
	cmd := exec.Command("sh", "-c", "exit 42")
	err := cmd.Run()
	if err == nil {
		t.Fatal("expected error from exit 42")
	}
	got := describeExitError(err)
	if !strings.Contains(got, "exit code 42") {
		t.Errorf("describeExitError = %q, want it to contain 'exit code 42'", got)
	}
}

func TestDescribeExitError_Signal(t *testing.T) {
	// Proves describeExitError reports the signal when a process is killed.
	t.Parallel()
	cmd := exec.Command("sh", "-c", "kill -KILL $$")
	err := cmd.Run()
	if err == nil {
		t.Fatal("expected error from killed process")
	}
	got := describeExitError(err)
	if !strings.Contains(got, "signal") {
		t.Errorf("describeExitError = %q, want it to contain 'signal'", got)
	}
}

// ---------------------------------------------------------------------------
// exitIsExpected — a nonzero exit during our own Close() is a documented
// side effect (interrupt-after-clean-turn flips CC's exit code from 0 to 1),
// not a crash, so the waiter goroutine should log it quietly.
// ---------------------------------------------------------------------------

func TestExitIsExpected_NonzeroDuringClose(t *testing.T) {
	t.Parallel()
	if !exitIsExpected(errors.New("exit status 1"), true) {
		t.Error("exitIsExpected(nonzero, closing=true) = false, want true")
	}
}

func TestExitIsExpected_NonzeroNotClosing(t *testing.T) {
	// A nonzero exit with no deliberate Close() in progress is a real,
	// unexpected crash — must stay expected=false so it still warns.
	t.Parallel()
	if exitIsExpected(errors.New("exit status 1"), false) {
		t.Error("exitIsExpected(nonzero, closing=false) = true, want false")
	}
}

func TestExitIsExpected_NilError(t *testing.T) {
	// A clean exit is never "expected-but-warned" — it's just clean,
	// regardless of the closing flag.
	t.Parallel()
	if exitIsExpected(nil, true) {
		t.Error("exitIsExpected(nil, closing=true) = true, want false")
	}
}

// TestWaitForCompactionStart_ReleasedByIdleWithoutBoundary (#2947): a /compact
// run that goes idle without a "compacting" status or a boundary must release
// the start wait too, so the caller reads the decline at once instead of
// waiting out the whole compaction timeout.
func TestWaitForCompactionStart_ReleasedByIdleWithoutBoundary(t *testing.T) {
	t.Parallel()
	b := &Backend{}
	b.ArmCompactionWait()
	b.ArmCompactionStartWait()

	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	go func() { done <- b.WaitForCompactionStart(ctx) }()

	raw, _ := json.Marshal(SessionStateMessage{Subtype: "session_state_changed", State: "idle"})
	b.OnSystem("session_state_changed", raw)

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WaitForCompactionStart err = %v, want nil (released by the decline)", err)
		}
	case <-ctx.Done():
		t.Fatal("WaitForCompactionStart still blocked after idle-without-boundary")
	}
	if err := b.WaitForCompaction(context.Background()); !errors.Is(err, delegator.ErrCompactionNoBoundary) {
		t.Fatalf("WaitForCompaction err = %v, want ErrCompactionNoBoundary", err)
	}
}
