package agent

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/session"
)

// TestStatuslineHumanGap_TurnPath is the #3390 regression (polaris #33): an
// agent told its human "27 days of silence" when it had been three, because
// nothing in its header said when the human last wrote. {human_gap} must
// count only genuine human input, across ALL the agent's sessions, and never
// another agent's.
//
// It drives the real write path (recordTurnActivity) for the noise that made a
// naive query mislead: a cron and a keepalive turn in the human's own chat.
func TestStatuslineHumanGap_TurnPath(t *testing.T) {
	t.Parallel()
	idx, err := session.NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("NewSessionIndex: %v", err)
	}
	defer idx.Close()
	a := &Agent{SessionIndex: idx, AgentID: "polaris"}
	render := func(now time.Time) string {
		return a.renderStatusline(context.Background(), "{human_gap}", statuslineInputs{
			now: now, sm: &sessionMeta{}, agent: a, sessionKey: "polaris/c1",
		})
	}
	turn := func(sk, trigger string) {
		a.recordTurnActivity(&TurnState{SessionKey: sk, Trigger: trigger, Ctx: context.Background()})
	}

	// No human input yet: the agent's own system turns do not count.
	turn("polaris/c1", "cron")
	if got := render(time.Now()); got != "human_gap=none" {
		t.Fatalf("with only a cron turn recorded: got %q, want %q", got, "human_gap=none")
	}

	// A human turn, back-dated three days, in chat c1.
	turn("polaris/c1", "voice")
	t0 := time.Now().Add(-72 * time.Hour).Truncate(time.Second)
	idx.TouchUserActivity("polaris/c1", t0)

	// Noise after it, in the human's own chat and another of the agent's chats.
	turn("polaris/c1", "cron")
	turn("polaris/c1", TriggerKeepalive)
	turn("polaris/c2", "cron")
	// Another agent's human spoke just now: not this agent's human.
	turn("other/c1", "voice")

	now := t0.Add(72 * time.Hour)
	if got := render(now); got != "human_gap=3d0h" {
		t.Errorf("after cron/keepalive noise: got %q, want %q (the noise or another agent moved the stamp)", got, "human_gap=3d0h")
	}

	// The human wrote later in a DIFFERENT chat of the same agent: that counts.
	turn("polaris/c2", "voice")
	idx.TouchUserActivity("polaris/c2", t0.Add(24*time.Hour))
	if got := render(now); got != "human_gap=2d0h" {
		t.Errorf("after a human turn in another chat: got %q, want %q (must aggregate across sessions)", got, "human_gap=2d0h")
	}
}

// TestStatuslineHumanGap_Source proves the wired-source cases: the runner hook
// wins over the index, a stamp later than the rendered time (a queued message
// renders its earlier receipt time) clamps to 0s instead of printing the
// absolute value, no record is "none", and no source at all omits the field.
func TestStatuslineHumanGap_Source(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	render := func(a *Agent) string {
		return a.renderStatusline(context.Background(), "{model} {human_gap}", statuslineInputs{
			now: now, model: "m", sm: &sessionMeta{}, agent: a,
		})
	}
	hook := func(t time.Time, ok bool) *Agent {
		return &Agent{LastUserActivityFn: func() (time.Time, bool) { return t, ok }}
	}

	if got := render(hook(now.Add(-90*time.Minute), true)); got != "m human_gap=1h30m" {
		t.Errorf("hook source: got %q", got)
	}
	if got := render(hook(now.Add(5*time.Minute), true)); got != "m human_gap=0s" {
		t.Errorf("stamp after now must clamp to 0s, not |d|: got %q", got)
	}
	if got := render(hook(time.Time{}, false)); got != "m human_gap=none" {
		t.Errorf("no record: got %q", got)
	}
	if got := render(&Agent{}); got != "m" {
		t.Errorf("no source wired: field must self-omit, got %q", got)
	}
}

// TestStatuslineHumanGap_InDefault pins Dick's ruling (2026-12-16, #3390): the
// field is in the default [meta] line, right after gap.
func TestStatuslineHumanGap_InDefault(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	a := &Agent{LastUserActivityFn: func() (time.Time, bool) { return now.Add(-3 * 24 * time.Hour), true }}
	got := a.renderStatusline(context.Background(), DefaultStatuslineTemplate, statuslineInputs{
		now: now, model: "m", platform: "cron", sm: &sessionMeta{}, agent: a,
	})
	want := "[meta] time=2026-12-16T12:00:00Z gap=none human_gap=3d0h model=m via=cron"
	if !strings.HasPrefix(got, want) {
		t.Errorf("default [meta] line:\n got: %q\nwant: %q", got, want)
	}
}
