package ccstream

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"testing"

	"foci/internal/delegator"
)

// TestBuildEnv_AutoCompactWindowCeiling (#3350): every CC process gets foci's
// auto-compact window ceiling, so CC (which clamps it to the model's window)
// never compacts before foci's own threshold, whatever a settings file or
// CC's 400K rollout default says. A per-agent backend_config.env keeps its
// own value.
func TestBuildEnv_AutoCompactWindowCeiling(t *testing.T) {
	clearEnvVar(t, autoCompactWindowEnv)
	if got, n := envValue(buildEnv(nil, nil), autoCompactWindowEnv); n != 1 || got != autoCompactWindowCeiling {
		t.Errorf("%s = %q (%d entries), want %q once", autoCompactWindowEnv, got, n, autoCompactWindowCeiling)
	}
	env := buildEnv(map[string]string{autoCompactWindowEnv: "300000"}, nil)
	if got, _ := envLast(env, autoCompactWindowEnv); got != "300000" {
		t.Errorf("with backend_config.env set: effective %s = %q, want the agent's 300000", autoCompactWindowEnv, got)
	}
}

// TestWindowReduced (#3350): which autocompactSource values mean CC's
// maxTokens is the model's own window.
func TestWindowReduced(t *testing.T) {
	for _, c := range []struct {
		source  string
		ceiling bool
		want    bool
	}{
		{"model-default", false, false},
		{"auto", false, false},
		{"", false, false},         // a CC without the field: pre-#3350 reading
		{"env", true, false},       // foci's own ceiling, clamped to the model's window
		{"env", false, true},       // someone else's environment value
		{"settings", true, true},   // /autocompact or a settings file
		{"experiment", true, true}, // CC 2.1.334's near-400K rollout
		{"something-new", true, true},
	} {
		if got := windowReduced(c.source, c.ceiling); got != c.want {
			t.Errorf("windowReduced(%q, ceiling=%v) = %v, want %v", c.source, c.ceiling, got, c.want)
		}
	}
}

// TestGetContextWindow_Reduced (#3350): the experiment's 400K window, as CC
// 2.1.335 reports it, comes back marked Reduced; the same window from
// foci's own ceiling ("env") does not.
func TestGetContextWindow_Reduced(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		source  string
		ceiling bool
		want    bool
	}{{"experiment", true, true}, {"env", true, false}, {"model-default", false, false}} {
		pr, pw := io.Pipe()
		go func() { _, _ = io.Copy(io.Discard, pr) }()
		b := &Backend{
			writer:             NewWriter(pw),
			pendingControls:    make(map[string]chan json.RawMessage),
			autoCompactCeiling: c.ceiling,
		}
		type result struct {
			wnd *delegator.ContextWindow
			err error
		}
		resCh := make(chan result, 1)
		go func() {
			w, err := b.GetContextWindow(context.Background())
			resCh <- result{w, err}
		}()
		reqID := waitForPendingControl(t, b)
		b.OnControlResponse(json.RawMessage(fmt.Sprintf(`{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{"totalTokens":1,"maxTokens":400000,"rawMaxTokens":400000,"autocompactSource":"%s","autoCompactThreshold":367000,"model":"claude-opus-5-5"}}}`, reqID, c.source)))
		r := <-resCh
		if r.err != nil {
			t.Fatalf("%s: %v", c.source, r.err)
		}
		if r.wnd.Reduced != c.want || r.wnd.MaxTokens != 400000 {
			t.Errorf("source %q ceiling=%v: Reduced=%v MaxTokens=%d, want Reduced=%v MaxTokens=400000",
				c.source, c.ceiling, r.wnd.Reduced, r.wnd.MaxTokens, c.want)
		}
		_ = pw.Close()
	}
}
