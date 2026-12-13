package ccstream

import (
	"testing"

	"foci/internal/delegator"
)

// ccNetworkErrorText is the text CC synthesised (model "<synthetic>") on the
// work Mac on 2026-12-04, after 15 failed retries during a power cut.
const ccNetworkErrorText = "API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"

func syntheticMsg(text string) *AssistantMessage {
	return &AssistantMessage{Message: BetaMessage{
		Model:   syntheticModel,
		Content: []ContentBlock{{Type: "text", Text: text}},
	}}
}

// runSyntheticTurn opens a turn, feeds msgs, ends it with a result, and returns
// the texts streamed as agent text and the turn's result.
func runSyntheticTurn(t *testing.T, msgs ...*AssistantMessage) ([]string, *delegator.TurnResult) {
	t.Helper()
	var streamed []string
	var result *delegator.TurnResult
	b := &Backend{}
	b.AttachSessionEvents(&delegator.SessionEvents{
		OnText: func(s string) { streamed = append(streamed, s) },
	})
	b.beginTurn(&delegator.TurnEvents{
		OnTurnComplete: func(r *delegator.TurnResult) { result = r },
	})
	for _, m := range msgs {
		b.OnAssistant(m)
	}
	b.OnResult(&ResultMessage{Subtype: "success", IsError: true, Result: ccNetworkErrorText})
	if result == nil {
		t.Fatal("OnTurnComplete did not fire")
	}
	return streamed, result
}

// TestSyntheticAPIError_IsTheTurnsNotice is #3352: CC's synthesised "API
// Error" text is not streamed as the agent's text; the turn's result carries
// it as Text (spawns and sync HTTP read that) and names it Notice (the app
// shows it as a system message).
func TestSyntheticAPIError_IsTheTurnsNotice(t *testing.T) {
	t.Parallel()
	streamed, r := runSyntheticTurn(t, syntheticMsg(ccNetworkErrorText))
	if len(streamed) != 0 {
		t.Errorf("streamed as agent text: %q, want nothing", streamed)
	}
	if r.Text != ccNetworkErrorText || r.Notice != ccNetworkErrorText {
		t.Errorf("result = {Text:%q Notice:%q}, want both the CC text", r.Text, r.Notice)
	}
}

// TestSyntheticAPIError_AfterRealText: a turn that wrote real text before the
// synthetic message keeps that text as the agent's reply; the notice follows
// it in Text.
func TestSyntheticAPIError_AfterRealText(t *testing.T) {
	t.Parallel()
	real := &AssistantMessage{Message: BetaMessage{
		Model:   "claude-opus-5-5",
		Content: []ContentBlock{{Type: "text", Text: "Checking the log."}, {Type: "tool_use", ID: "t1", Name: "Bash"}},
		Usage:   TokenUsage{InputTokens: 10, OutputTokens: 5},
	}}
	streamed, r := runSyntheticTurn(t, real, syntheticMsg(ccNetworkErrorText))
	if len(streamed) != 1 || streamed[0] != "Checking the log." {
		t.Errorf("streamed = %q, want only the real text", streamed)
	}
	if want := "Checking the log.\n\n" + ccNetworkErrorText; r.Text != want {
		t.Errorf("Text = %q, want %q", r.Text, want)
	}
	if r.Notice != ccNetworkErrorText {
		t.Errorf("Notice = %q, want the CC text", r.Notice)
	}
}

// TestSyntheticSignals_StayDropped: the synthetic texts that are signals
// (no-response placeholder, session limit, model block) are still dropped,
// never made a notice.
func TestSyntheticSignals_StayDropped(t *testing.T) {
	t.Parallel()
	for _, text := range []string{
		syntheticNoResponseText,
		"You've hit your session limit · resets 3pm (Europe/London)",
		fableCreditsText,
	} {
		b := &Backend{}
		applyHandler(b, &testHandler{})
		b.beginTurn(&delegator.TurnEvents{})
		b.OnAssistant(syntheticMsg(text))
		b.turnMu.Lock()
		notice, turnText := b.turnNotice.String(), b.turnText.String()
		b.turnMu.Unlock()
		if notice != "" || turnText != "" {
			t.Errorf("%q: notice=%q turnText=%q, want both empty", text, notice, turnText)
		}
	}
}

// TestSyntheticText_NoTurnOpenIsDelivered: with no foci turn open there is no
// result to carry a notice, so the text is delivered as before.
func TestSyntheticText_NoTurnOpenIsDelivered(t *testing.T) {
	t.Parallel()
	var streamed []string
	b := &Backend{}
	b.AttachSessionEvents(&delegator.SessionEvents{
		OnText: func(s string) { streamed = append(streamed, s) },
	})
	b.OnAssistant(syntheticMsg(ccNetworkErrorText))
	if len(streamed) != 1 || streamed[0] != ccNetworkErrorText {
		t.Errorf("streamed = %q, want the CC text", streamed)
	}
}

// TestRealReply_IsNoNotice: a real model's reply quoting the error text is
// the agent's reply.
func TestRealReply_IsNoNotice(t *testing.T) {
	t.Parallel()
	real := &AssistantMessage{Message: BetaMessage{
		Model:   "claude-opus-5-5",
		Content: []ContentBlock{{Type: "text", Text: ccNetworkErrorText}},
		Usage:   TokenUsage{InputTokens: 10, OutputTokens: 5},
	}}
	streamed, r := runSyntheticTurn(t, real)
	if len(streamed) != 1 || r.Notice != "" || r.Text != ccNetworkErrorText {
		t.Errorf("streamed=%q result={Text:%q Notice:%q}, want a plain reply", streamed, r.Text, r.Notice)
	}
}
