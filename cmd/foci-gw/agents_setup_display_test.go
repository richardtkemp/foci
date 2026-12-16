package main

import (
	"testing"

	"foci/internal/agent"
	"foci/internal/tools"
)

// TestSessionDisplaySettings_AgentDefaultIsNoPerChatOverride proves #3484: an
// app agent's resolved show_tool_calls is "off" (the app provider's code
// default), and with no per-chat value stored the app must see NO per-chat
// override, or every device's own tool-call choice (#3478) is overridden to
// off. ShowToolCalls keeps its agent-default fallback for Telegram/Discord.
func TestSessionDisplaySettings_AgentDefaultIsNoPerChatOverride(t *testing.T) {
	t.Parallel()
	ag := &agent.Agent{
		ShowToolCalls: "off",
		AsyncNotifier: tools.NewAsyncNotifier(func(_, _, _, _ string, _ *tools.AgentOrigin) {}),
	}
	sk := "clutch/iprobe"

	d := sessionDisplaySettings(ag, sk)
	if d.ShowToolCallsOverride != "" {
		t.Errorf("no stored value: ShowToolCallsOverride = %q, want \"\" (the agent default is not a per-chat choice)", d.ShowToolCallsOverride)
	}
	if d.ShowToolCalls != "off" {
		t.Errorf("no stored value: ShowToolCalls = %q, want the agent default off (Telegram/Discord unchanged)", d.ShowToolCalls)
	}

	ag.SetSessionShowToolCalls(sk, "full")
	d = sessionDisplaySettings(ag, sk)
	if d.ShowToolCallsOverride != "full" || d.ShowToolCalls != "full" {
		t.Errorf("stored full: ShowToolCallsOverride = %q, ShowToolCalls = %q, want full, full", d.ShowToolCallsOverride, d.ShowToolCalls)
	}
}
