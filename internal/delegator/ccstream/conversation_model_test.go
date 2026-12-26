package ccstream

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/delegator"
)

// TestOwnModel_IsTheModelFociChose (#3508): OwnModel is what the process
// named first after the launch or a confirmed set_model, and stays that when a
// refusal fallback makes later messages name another model (LiveModel follows
// those). A set_model reply that names the resolved model is authoritative: a
// call of the old model that ends after the switch cannot take its place.
func TestOwnModel_IsTheModelFociChose(t *testing.T) {
	t.Parallel()
	b, done := newLiveModelControlBackend(t)
	defer done()
	assistant := func(model string) {
		b.OnAssistant(&AssistantMessage{Message: BetaMessage{Model: model, Content: []ContentBlock{{Type: "text", Text: "x"}}, Usage: TokenUsage{InputTokens: 1}}})
	}
	want := func(when, own, live string) {
		t.Helper()
		if got := b.OwnModel(); got != own {
			t.Errorf("%s: OwnModel = %q, want %q", when, got, own)
		}
		if got := b.LiveModel(); got != live {
			t.Errorf("%s: LiveModel = %q, want %q", when, got, live)
		}
	}
	want("before CC named one", "", "")
	assistant(syntheticModel)
	want("after a synthetic message", "", "")
	feedInit(t, b, "claude-opus-5-5")
	assistant("claude-opus-4-8")
	want("after a refusal fallback", "claude/claude-opus-5-5", "claude/claude-opus-4-8")

	sendErr := make(chan error, 1)
	go func() {
		sendErr <- b.SendControl(context.Background(), &delegator.SetModelRequest{Model: "claude/claude-opus-5-6"})
	}()
	reqID := waitForPendingControl(t, b)
	b.OnControlResponse(json.RawMessage(fmt.Sprintf(`{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{"model":"claude-opus-5-6"}}}`, reqID)))
	if err := <-sendErr; err != nil {
		t.Fatal(err)
	}
	assistant("claude-opus-4-8")
	want("after a switch, with a late call of the old model", "claude/claude-opus-5-6", "claude/claude-opus-4-8")
}

// TestModelNameCovers (#3508): a family alias covers its family, an exact id
// itself, and a mode (opusplan) or another family nothing.
func TestModelNameCovers(t *testing.T) {
	t.Parallel()
	b := &Backend{}
	for _, tc := range []struct {
		name, model string
		want        bool
	}{
		{"opus", "claude-opus-5-5", true},
		{"Opus", "claude/claude-opus-5-5", true},
		{"claude/opus", "claude-opus-4-8", true},
		{"opus[1m]", "claude-opus-5-5", true},
		{"opus", "claude-fable-5-1", false},
		{"fable", "claude-opus-5-5", false},
		{"claude-opus-5-5", "claude/claude-opus-5-5", true},
		{"claude-opus-5-5[1m]", "claude-opus-5-5", true},
		{"claude-opus-5", "claude-opus-5-5", false},
		{"claude-haiku-4-5", "claude-haiku-4-5-20251001", true},
		{"default", "claude-opus-5-5", true},
		{"best", "claude-fable-5-1", true},
		{"opusplan", "claude-opus-5-5", false},
		{"opus", syntheticModel, false},
		{"opus", "", false},
		{"", "claude-opus-5-5", false},
	} {
		if got := b.ModelNameCovers(tc.name, tc.model); got != tc.want {
			t.Errorf("ModelNameCovers(%q, %q) = %v, want %v", tc.name, tc.model, got, tc.want)
		}
	}
}

// TestLaunchModelArg: --model gets a bare name, and a remembered model keeps
// the long-context suffix of the name it stands for.
func TestLaunchModelArg(t *testing.T) {
	t.Parallel()
	for _, tc := range [][3]string{
		{"claude/claude-opus-5-5", "opus", "claude-opus-5-5"},
		{"claude/claude-opus-5-5", "opus[1m]", "claude-opus-5-5[1m]"},
		{"opus[1m]", "", "opus[1m]"},
		{"opus", "", "opus"},
	} {
		if got := launchModelArg(tc[0], tc[1]); got != tc[2] {
			t.Errorf("launchModelArg(%q, %q) = %q, want %q", tc[0], tc[1], got, tc[2])
		}
	}
}

// fakeModelClaude is a claude that answers initialize and get_context_usage,
// naming model, and records its argv and the CLAUDE_CONFIG_DIR it ran with.
// It exits on a get_context_usage with no detail "summary", which would make
// API calls (#3546).
func fakeModelClaude(t *testing.T, model string) (bin, record string) {
	t.Helper()
	dir := t.TempDir()
	bin, record = filepath.Join(dir, "claude"), filepath.Join(dir, "argv")
	script := `#!/bin/sh
echo "$CLAUDE_CONFIG_DIR $*" > '` + record + `'
while read -r line; do
  case "$line" in *'"detail":"summary"'*) ;; *get_context_usage*) exit 1 ;; esac
  id=$(printf '%s' "$line" | /usr/bin/sed 's/.*"request_id":"\([^"]*\)".*/\1/')
  printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{"model":"` + model + `"}}}\n' "$id"
done
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, record
}

// TestResolveModelName (#3508): the installed binary, launched on the name
// with the agent's environment, says which model it is. No session is needed,
// and an answer without a model is an error, not an empty model.
func TestResolveModelName(t *testing.T) {
	bin, record := fakeModelClaude(t, "claude-opus-5-6")
	b := &Backend{cfg: map[string]any{"binary": bin, "env": map[string]string{"CLAUDE_CONFIG_DIR": "/cfg/a"}}}
	got, err := b.ResolveModelName(context.Background(), "opus")
	if err != nil || got != "claude/claude-opus-5-6" {
		t.Fatalf("ResolveModelName = %q, %v; want claude/claude-opus-5-6", got, err)
	}
	argv, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	if s := string(argv); !strings.HasPrefix(s, "/cfg/a ") || !strings.Contains(s, "--model opus") || strings.Contains(s, "--resume") {
		t.Errorf("ran as %q; want the agent's config folder, --model opus and no resume", s)
	}

	bin, _ = fakeModelClaude(t, "")
	b = &Backend{cfg: map[string]any{"binary": bin}}
	if got, err := b.ResolveModelName(context.Background(), "opus"); err == nil {
		t.Errorf("ResolveModelName with no model named = %q, want an error", got)
	}
}

// goneModelRig is a backend launched on a remembered model, in an open turn,
// whose first call came back model_not_found.
type goneModelRig struct {
	b        *Backend
	mu       sync.Mutex
	out      bytes.Buffer
	results  []*delegator.TurnResult
	texts    []string
	notices  []string
	complete chan struct{}
}

func (r *goneModelRig) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.out.Write(p)
}
func (r *goneModelRig) Close() error { return nil }

func (r *goneModelRig) written() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.out.String()
}

const goneText = "There's an issue with the selected model (claude-opus-5-5). It may not exist or you may not have access to it."

func newGoneModelRig(t *testing.T, fallback string) *goneModelRig {
	t.Helper()
	r := &goneModelRig{complete: make(chan struct{}, 4)}
	r.b = &Backend{
		readyCh:         make(chan struct{}),
		pendingPerms:    make(map[string]*pendingPermission),
		pendingControls: make(map[string]chan json.RawMessage),
		outstanding:     delegator.NewOutstandingRegistry(),
		stateEventsSeen: true,
		modelFallback:   fallback,
	}
	r.b.writer = NewWriter(r)
	r.b.onModelFallback = func(_, notice string) {
		r.mu.Lock()
		r.notices = append(r.notices, notice)
		r.mu.Unlock()
	}
	applyHandler(r.b, &testHandler{
		OnText: func(s string) { r.texts = append(r.texts, s) },
		OnTurnComplete: func(res *delegator.TurnResult) {
			r.mu.Lock()
			r.results = append(r.results, res)
			r.mu.Unlock()
			r.complete <- struct{}{}
		},
	})
	feedInit(t, r.b, "claude-opus-5-5")
	r.fail()
	return r
}

// fail feeds the frames a live CC 2.1.354 sends for a call on a model that
// does not exist.
func (r *goneModelRig) fail() {
	kind := errModelNotFound
	r.b.OnAssistant(&AssistantMessage{Error: &kind, Message: BetaMessage{Model: syntheticModel, Content: []ContentBlock{{Type: "text", Text: goneText}}}})
	r.b.OnResult(&ResultMessage{Subtype: "success", IsError: true, Result: goneText, TerminalReason: "api_error"})
	r.idle()
}

func (r *goneModelRig) idle() {
	r.b.OnSystem("session_state_changed", json.RawMessage(`{"type":"system","subtype":"session_state_changed","state":"idle"}`))
}

func (r *goneModelRig) waitComplete(t *testing.T) {
	t.Helper()
	select {
	case <-r.complete:
	case <-time.After(10 * time.Second):
		t.Fatal("the turn never completed")
	}
}

// TestGoneModel_TurnGoesOnOnTheName (#3508 requirement 8): Claude Code
// launches on a retired model without complaint and fails the first call. The
// process then moves to the model name, in place, so the history stays, and
// answers the message in the same turn; the user sees that answer and one
// notice, not CC's error.
func TestGoneModel_TurnGoesOnOnTheName(t *testing.T) {
	t.Parallel()
	r := newGoneModelRig(t, "opus")
	reqID := waitForPendingControl(t, r.b)
	if w := r.written(); !strings.Contains(w, `"set_model"`) || !strings.Contains(w, `"model":"opus"`) {
		t.Fatalf("wrote %q, want a set_model to opus", w)
	}
	if !r.b.IsTurnInFlight() {
		t.Fatal("the turn ended on the gone model")
	}
	r.b.OnControlResponse(json.RawMessage(fmt.Sprintf(`{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{"model":"claude-opus-5-6"}}}`, reqID)))
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(r.written(), modelGoneRetryText[:60]); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the failed message was never retried; wrote %q", r.written())
		}
	}
	r.b.OnAssistant(&AssistantMessage{Message: BetaMessage{Model: "claude-opus-5-6", Content: []ContentBlock{{Type: "text", Text: "KANGAROO"}}, Usage: TokenUsage{InputTokens: 1, CacheReadInputTokens: 9}}})
	r.b.OnResult(&ResultMessage{Subtype: "success", Result: "KANGAROO"})
	r.idle()
	r.waitComplete(t)

	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.results) != 1 || r.results[0].Text != "KANGAROO" || r.results[0].Notice != "" || r.results[0].Model != "claude/claude-opus-5-6" {
		t.Errorf("results = %+v, want one, the answer on opus 5.6", r.results)
	}
	if len(r.texts) != 1 || r.texts[0] != "KANGAROO" {
		t.Errorf("streamed %q, want only the answer", r.texts)
	}
	if len(r.notices) != 1 || !strings.Contains(r.notices[0], "claude-opus-5-5") {
		t.Errorf("notices = %q, want one naming the gone model", r.notices)
	}
	if got := r.b.OwnModel(); got != "claude/claude-opus-5-6" {
		t.Errorf("OwnModel = %q, want opus 5.6", got)
	}
}

// TestGoneModel_RefusedMoveEndsTheTurn: when the move fails too, the turn ends
// with CC's own error as its notice instead of hanging.
func TestGoneModel_RefusedMoveEndsTheTurn(t *testing.T) {
	t.Parallel()
	r := newGoneModelRig(t, "opus")
	reqID := waitForPendingControl(t, r.b)
	r.b.OnControlResponse(json.RawMessage(fmt.Sprintf(`{"type":"control_response","response":{"subtype":"error","request_id":"%s","error":"nope"}}`, reqID)))
	r.waitComplete(t)
	if res := r.results[0]; res.Notice != goneText {
		t.Errorf("result = %+v, want CC's error as the notice", res)
	}
}

// TestGoneModel_NamedModelIsTheUsersError: a model the config or /model names,
// not one foci remembered, fails as before: the turn ends with the error.
func TestGoneModel_NamedModelIsTheUsersError(t *testing.T) {
	t.Parallel()
	r := newGoneModelRig(t, "")
	r.waitComplete(t)
	if res := r.results[0]; res.Notice != goneText {
		t.Errorf("result = %+v, want CC's error as the notice", res)
	}
	if w := r.written(); strings.Contains(w, "set_model") {
		t.Errorf("moved off a model the user chose: %q", w)
	}
}
