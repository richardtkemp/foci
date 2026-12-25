package command

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/session"
	"foci/internal/tools"
)

// displayCC returns a minimal CommandContext for display command tests.
func displayCC() CommandContext {
	return CommandContext{
		Agent:       &agent.Agent{},
		AgentConfig: config.AgentConfig{},
		Config:      &config.Config{},
	}
}

// TestDisplayCommand_NoArgs verifies that /display with no arguments shows all
// current effective display settings with their override status.
func TestDisplayCommand_NoArgs(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()

	result, err := cmd.Execute(context.Background(), Request{}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Text, "show_tool_calls: off") {
		t.Errorf("missing show_tool_calls default, got:\n%s", result.Text)
	}
	if !strings.Contains(result.Text, "show_thinking: off") {
		t.Errorf("missing show_thinking default, got:\n%s", result.Text)
	}
	if !strings.Contains(result.Text, "stream_output: off") {
		t.Errorf("missing stream_output default, got:\n%s", result.Text)
	}
	if !strings.Contains(result.Text, "display_width: 44") {
		t.Errorf("missing display_width default, got:\n%s", result.Text)
	}
}

// TestDisplayCommand_SetShowToolCalls verifies setting show_tool_calls accepts
// valid values and rejects invalid ones.
func TestDisplayCommand_SetShowToolCalls(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	sk := "test-session"

	for _, val := range []string{"off", "preview", "full"} {
		result, err := cmd.Execute(context.Background(), Request{Args: "show_tool_calls " + val, SessionKey: sk}, cc)
		if err != nil {
			t.Errorf("show_tool_calls %s: unexpected error: %v", val, err)
		}
		if !strings.Contains(result.Text, val) {
			t.Errorf("show_tool_calls %s: result = %q", val, result.Text)
		}
	}

	// Invalid value
	_, err := cmd.Execute(context.Background(), Request{Args: "show_tool_calls invalid", SessionKey: sk}, cc)
	if err == nil {
		t.Error("expected error for invalid show_tool_calls value")
	}
}

// TestDisplayCommand_SetShowThinking verifies setting show_thinking accepts
// valid values (off, compact, true) and rejects invalid ones.
func TestDisplayCommand_SetShowThinking(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	sk := "test-session"

	for _, val := range []string{"off", "compact", "true"} {
		result, err := cmd.Execute(context.Background(), Request{Args: "show_thinking " + val, SessionKey: sk}, cc)
		if err != nil {
			t.Errorf("show_thinking %s: unexpected error: %v", val, err)
		}
		if !strings.Contains(result.Text, val) {
			t.Errorf("show_thinking %s: result = %q", val, result.Text)
		}
	}

	_, err := cmd.Execute(context.Background(), Request{Args: "show_thinking invalid", SessionKey: sk}, cc)
	if err == nil {
		t.Error("expected error for invalid show_thinking value")
	}
}

// TestDisplayCommand_SetStreamOutput verifies setting stream_output accepts
// on/off/true/false and normalises to "true"/"false".
func TestDisplayCommand_SetStreamOutput(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	sk := "test-session"

	result, err := cmd.Execute(context.Background(), Request{Args: "stream_output on", SessionKey: sk}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Text, "on") {
		t.Errorf("result = %q", result.Text)
	}

	_, err = cmd.Execute(context.Background(), Request{Args: "stream_output off", SessionKey: sk}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	_, _ = cmd.Execute(context.Background(), Request{Args: "stream_output true", SessionKey: sk}, cc)

	_, err = cmd.Execute(context.Background(), Request{Args: "stream_output invalid", SessionKey: sk}, cc)
	if err == nil {
		t.Error("expected error for invalid stream_output value")
	}
}

// TestDisplayCommand_SetDisplayWidth verifies setting display_width accepts
// valid numeric values (20–200) and rejects out-of-range or non-numeric input.
func TestDisplayCommand_SetDisplayWidth(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	sk := "test-session"

	result, err := cmd.Execute(context.Background(), Request{Args: "display_width 80", SessionKey: sk}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Text, "80") {
		t.Errorf("result = %q", result.Text)
	}

	_, err = cmd.Execute(context.Background(), Request{Args: "display_width 10", SessionKey: sk}, cc)
	if err == nil {
		t.Error("expected error for display_width < 20")
	}
	_, err = cmd.Execute(context.Background(), Request{Args: "display_width 300", SessionKey: sk}, cc)
	if err == nil {
		t.Error("expected error for display_width > 200")
	}
	_, err = cmd.Execute(context.Background(), Request{Args: "display_width abc", SessionKey: sk}, cc)
	if err == nil {
		t.Error("expected error for non-numeric display_width")
	}
}

// TestDisplayCommand_Reset verifies that /display reset clears all overrides
// and the response confirms the action.
func TestDisplayCommand_Reset(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	sk := "test-session"

	_, _ = cmd.Execute(context.Background(), Request{Args: "show_tool_calls full", SessionKey: sk}, cc)
	_, _ = cmd.Execute(context.Background(), Request{Args: "display_width 80", SessionKey: sk}, cc)

	result, err := cmd.Execute(context.Background(), Request{Args: "reset", SessionKey: sk}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Text, "cleared") {
		t.Errorf("result = %q", result.Text)
	}

	// After reset, show_tool_calls should be back to default
	status, _ := cmd.Execute(context.Background(), Request{SessionKey: sk}, cc)
	if strings.Contains(status.Text, "(override)") {
		t.Errorf("overrides not cleared:\n%s", status.Text)
	}
}

// TestDisplayCommand_ShowSingleKey verifies that /display <key> shows the
// current value for that specific key and reports override status.
func TestDisplayCommand_ShowSingleKey(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	sk := "test-session"

	// Show without override
	result, err := cmd.Execute(context.Background(), Request{Args: "show_tool_calls", SessionKey: sk}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(result.Text, "override") {
		t.Errorf("should not show override marker: %q", result.Text)
	}

	// Set override, then show
	_, _ = cmd.Execute(context.Background(), Request{Args: "show_tool_calls full", SessionKey: sk}, cc)
	result, err = cmd.Execute(context.Background(), Request{Args: "show_tool_calls", SessionKey: sk}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Text, "override") {
		t.Errorf("should show override marker: %q", result.Text)
	}
	if !strings.Contains(result.Text, "full") {
		t.Errorf("should show override value: %q", result.Text)
	}
}

// TestDisplayCommand_OverrideMarkerInStatus verifies that /display (no args)
// marks overridden values with "(override)" in the full status output.
func TestDisplayCommand_OverrideMarkerInStatus(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	sk := "test-session"

	_, _ = cmd.Execute(context.Background(), Request{Args: "show_tool_calls preview", SessionKey: sk}, cc)

	result, _ := cmd.Execute(context.Background(), Request{SessionKey: sk}, cc)
	if !strings.Contains(result.Text, "show_tool_calls: preview (override)") {
		t.Errorf("expected override marker, got:\n%s", result.Text)
	}
	if strings.Contains(result.Text, "display_width: 44 (override)") {
		t.Errorf("non-overridden key marked as override:\n%s", result.Text)
	}
}

// TestDisplayCommand_UnknownKey verifies that /display with an unknown key
// returns an error listing valid keys.
func TestDisplayCommand_UnknownKey(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()

	_, err := cmd.Execute(context.Background(), Request{Args: "unknown_key value"}, cc)
	if err == nil {
		t.Fatal("expected error for unknown key")
	}
	if !strings.Contains(err.Error(), "unknown display key") {
		t.Errorf("error = %q", err)
	}

	_, err = cmd.Execute(context.Background(), Request{Args: "bogus"}, cc)
	if err == nil {
		t.Fatal("expected error for unknown key get")
	}
}

// TestDisplayCommand_StreamAlias verifies that "stream" is an alias for "stream_output".
func TestDisplayCommand_StreamAlias(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	sk := "test-session"

	result, err := cmd.Execute(context.Background(), Request{Args: "stream on", SessionKey: sk}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Text, "on") {
		t.Errorf("result = %q", result.Text)
	}
}

// TestDisplayCommand_WidthAlias verifies that "width" is an alias for "display_width".
func TestDisplayCommand_WidthAlias(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	sk := "test-session"

	result, err := cmd.Execute(context.Background(), Request{Args: "width 60", SessionKey: sk}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Text, "60") {
		t.Errorf("result = %q", result.Text)
	}
}

// TestDisplayCommand_StreamAliasGet verifies that "/display stream" (GET) works
// as an alias for "/display stream_output".
func TestDisplayCommand_StreamAliasGet(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()

	result, err := cmd.Execute(context.Background(), Request{Args: "stream", SessionKey: "test"}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Text, "stream_output") {
		t.Errorf("expected canonical key in output, got %q", result.Text)
	}
}

// TestDisplayCommand_WidthAliasGet verifies that "/display width" (GET) works
// as an alias for "/display display_width".
func TestDisplayCommand_WidthAliasGet(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()

	result, err := cmd.Execute(context.Background(), Request{Args: "width", SessionKey: "test"}, cc)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(result.Text, "display_width") {
		t.Errorf("expected canonical key in output, got %q", result.Text)
	}
}

// TestDisplayCommand_ChainKeyboard verifies that selecting a display setting
// key from the keyboard chains to a second keyboard with the valid values.
func TestDisplayCommand_ChainKeyboard(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	ctx := context.Background()

	if cmd.ChainKeyboard == nil {
		t.Fatal("ChainKeyboard should not be nil")
	}

	// show_tool_calls → off, preview, full
	opts := cmd.ChainKeyboard(ctx, "show_tool_calls", cc)
	if len(opts) != 3 {
		t.Fatalf("show_tool_calls: expected 3 options, got %d", len(opts))
	}
	wantData := []string{"show_tool_calls off", "show_tool_calls preview", "show_tool_calls full"}
	for i, w := range wantData {
		if opts[i].Data != w {
			t.Errorf("show_tool_calls option[%d].Data = %q, want %q", i, opts[i].Data, w)
		}
	}

	// show_thinking → off, compact, true
	opts = cmd.ChainKeyboard(ctx, "show_thinking", cc)
	if len(opts) != 3 {
		t.Fatalf("show_thinking: expected 3 options, got %d", len(opts))
	}

	// stream_output → off, on
	opts = cmd.ChainKeyboard(ctx, "stream_output", cc)
	if len(opts) != 2 {
		t.Fatalf("stream_output: expected 2 options, got %d", len(opts))
	}

	// display_width → no chain (numeric, not button-friendly)
	opts = cmd.ChainKeyboard(ctx, "display_width", cc)
	if opts != nil {
		t.Errorf("display_width should not chain, got %v", opts)
	}

	// reset → no chain
	opts = cmd.ChainKeyboard(ctx, "reset", cc)
	if opts != nil {
		t.Errorf("reset should not chain, got %v", opts)
	}
}

// TestDisplayCommand_KeyboardOptions verifies the command returns keyboard
// options for each setting key plus reset.
func TestDisplayCommand_KeyboardOptions(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	opts := cmd.KeyboardOptions(context.Background(), cc)
	if len(opts) != 5 {
		t.Fatalf("expected 5 keyboard options, got %d", len(opts))
	}
	want := []string{"show_tool_calls", "show_thinking", "stream_output", "display_width", "reset"}
	for i, w := range want {
		if opts[i].Data != w {
			t.Errorf("option[%d].Data = %q, want %q", i, opts[i].Data, w)
		}
	}
}

// TestDisplayCommand_AppChatPerDevice (#3478 R7): in an app chat,
// show_tool_calls and show_thinking are chosen per device, so with no
// per-chat override /display reports that, not a config value; an override
// is shown as before.
func TestDisplayCommand_AppChatPerDevice(t *testing.T) {
	cmd := DisplayCommand()
	cc := displayCC()
	full := config.ToolCallFull
	cc.AgentConfig.Display.ShowToolCalls = &full
	// The agent's resolved value, as live in an app agent: the app provider's
	// code default "off". It is no per-chat override (#3484).
	cc.Agent.ShowToolCalls = "off"
	sk := "app-session"

	res, err := cmd.Execute(context.Background(), Request{SessionKey: sk, Source: SourceApp}, cc)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"show_tool_calls", "show_thinking"} {
		if !strings.Contains(res.Text, key+": "+perDeviceValue) {
			t.Errorf("app chat %s not reported per device:\n%s", key, res.Text)
		}
	}
	if strings.Contains(res.Text, "show_tool_calls: full") {
		t.Errorf("app chat reports the config value:\n%s", res.Text)
	}
	res, _ = cmd.Execute(context.Background(), Request{Args: "show_thinking", SessionKey: sk, Source: SourceApp}, cc)
	if res.Text != "show_thinking: "+perDeviceValue {
		t.Errorf("single key = %q", res.Text)
	}

	if _, err := cmd.Execute(context.Background(), Request{Args: "show_tool_calls preview", SessionKey: sk, Source: SourceApp}, cc); err != nil {
		t.Fatal(err)
	}
	res, _ = cmd.Execute(context.Background(), Request{Args: "show_tool_calls", SessionKey: sk, Source: SourceApp}, cc)
	if res.Text != "show_tool_calls: preview (override)" {
		t.Errorf("override in app chat = %q", res.Text)
	}

}

// TestDisplayCommand_ToolCallsPerPlatform proves #3485: in a Telegram or
// Discord chat with no stored value, /display reports that platform's own
// resolved show_tool_calls (live config included) and does not call it an
// override; a stored value is reported as one. A command from outside the chat
// (HTTP) reports the value of the platform that owns the chat.
func TestDisplayCommand_ToolCallsPerPlatform(t *testing.T) {
	for _, plat := range []string{SourceTelegram, SourceDiscord} {
		t.Run(plat, func(t *testing.T) {
			cfg := &config.Config{Platforms: []config.PlatformConfig{
				{ID: "app", Display: config.DisplayConfig{ShowToolCalls: config.Ptr(config.ToolCallOff)}},
				{ID: plat, Display: config.DisplayConfig{ShowToolCalls: config.Ptr(config.ToolCallOff)}},
			}}
			resolve := func(v config.ToolCallDisplay) *config.ResolvedAgentConfig {
				return config.Resolve(cfg, config.AgentConfig{ID: "a", Platforms: []config.PlatformConfig{
					{ID: plat, Display: config.DisplayConfig{ShowToolCalls: &v}},
				}})
			}
			live := config.NewLiveValue(resolve(config.ToolCallFull))
			idx, err := session.NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer idx.Close()
			if err := idx.SetChatMetadata("a", plat, 100, "registered", "true"); err != nil {
				t.Fatal(err)
			}
			cc := displayCC()
			cc.Config, cc.AgentConfig = cfg, config.AgentConfig{ID: "a"}
			cc.ResolvedLive, cc.SessionIndex = live, idx
			cc.Agent.LiveConfigFn = live.Load

			sk := session.NewChatSessionKey("a", 100)
			ctx := tools.WithSessionKey(context.Background(), sk)
			check := func(when, source, want string) {
				t.Helper()
				res, err := DisplayCommand().Execute(ctx, Request{Args: "show_tool_calls", SessionKey: sk, Source: source}, cc)
				if err != nil {
					t.Fatal(err)
				}
				if res.Text != "show_tool_calls: "+want {
					t.Errorf("%s: got %q, want %q", when, res.Text, want)
				}
			}
			check("no stored value", plat, "full")
			check("no stored value, over HTTP", SourceHTTP, "full")
			live.Store(resolve(config.ToolCallPreview))
			check("live config edit", plat, "preview")
			cc.Agent.SetSessionShowToolCalls(sk, "off")
			check("stored value", plat, "off (override)")
		})
	}
}
