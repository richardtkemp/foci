package command

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/usagehold"
	"foci/internal/usagelog"
)

const longResetID = "RateLimitResetCredit_387c9864311481918ef3e5d68c21a403"

type resetRig struct {
	resets  *delegator.UsageResets
	fresh   bool
	outcome delegator.ResetOutcome
	err     error
	used    []string
	changed int
	hist    *usagelog.Binding
	cmd     *Command
}

func newResetRig(t *testing.T) *resetRig {
	t.Helper()
	st, err := usagelog.Open(filepath.Join(t.TempDir(), usagelog.FileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	r := &resetRig{fresh: true, outcome: delegator.ResetDone, hist: &usagelog.Binding{Store: st, Backend: "codex", Account: "codex", AgentID: "cam"}}
	info := func() *delegator.UsageInfo {
		return &delegator.UsageInfo{Backend: "Codex", Allowance: &delegator.Allowance{Fresh: r.fresh}, Resets: r.resets}
	}
	r.cmd = UsageResetCommand(func(_ context.Context, _ delegator.UsageTarget, id string) (delegator.ResetOutcome, *delegator.UsageInfo, error) {
		r.used = append(r.used, id)
		if r.err != nil {
			return "", nil, r.err
		}
		r.resets = &delegator.UsageResets{}
		return r.outcome, info(), nil
	}, func(context.Context, delegator.UsageTarget) (*delegator.UsageInfo, error) { return info(), nil },
		fixedTarget(delegator.UsageTarget{AgentID: "cam"}),
		func(CommandContext, string) *usagelog.Binding { return r.hist }, func() { r.changed++ })
	NewRegistry().Register(r.cmd)
	return r
}

func (r *resetRig) run(t *testing.T, args string, cc CommandContext) Response {
	t.Helper()
	resp, err := r.cmd.Execute(context.Background(), Request{Args: args}, cc)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func twoResets() *delegator.UsageResets {
	now := time.Now()
	return &delegator.UsageResets{Available: 2, Credits: []delegator.UsageReset{
		{ID: "RateLimitResetCredit_later0000000000000000000000000", ExpiresAt: now.Add(99 * time.Hour)},
		{ID: longResetID, ExpiresAt: now.Add(50 * time.Hour)},
	}}
}

// TestUsageReset_ListUsesNothing: the bare command shows the resets, soonest
// first, uses none, and offers a button for the soonest that fits a Telegram
// callback and names that reset.
func TestUsageReset_ListUsesNothing(t *testing.T) {
	r := newResetRig(t)
	r.resets = twoResets()
	resp := r.run(t, "", CommandContext{})
	if len(r.used) != 0 {
		t.Fatalf("listing used %v", r.used)
	}
	if !strings.Contains(resp.Text, "2 banked usage resets") || !strings.Contains(resp.Text, "in 2d 1h") {
		t.Errorf("reply = %q", resp.Text)
	}
	if len(resp.Keyboard) != 1 {
		t.Fatalf("keyboard = %+v, want one button", resp.Keyboard)
	}
	if data := "cmd:/usage_reset " + resp.Keyboard[0].Data; len(data) > 64 {
		t.Errorf("callback %q is %d bytes", data, len(data))
	}
	r.run(t, resp.Keyboard[0].Data, CommandContext{})
	if r.changed != 3 {
		t.Errorf("the app was told of new figures %d times, want 3 (two reads, one redeem)", r.changed)
	}
	if len(r.used) != 1 || r.used[0] != longResetID {
		t.Errorf("the button used %v, want %s", r.used, longResetID)
	}
}

// TestUsageReset_UseLiftsHold: a used reset lifts foci's own stop and stores
// the usage read after it; a reset that did nothing lifts nothing.
func TestUsageReset_UseLiftsHold(t *testing.T) {
	for _, outcome := range []delegator.ResetOutcome{delegator.ResetDone, delegator.ResetNotNeeded, delegator.ResetNone, delegator.ResetRepeated} {
		r := newResetRig(t)
		r.resets, r.outcome = twoResets(), outcome
		a := stoppedCCAgent()
		resp := r.run(t, "use "+longResetID, CommandContext{Agent: a})
		wantOpen := outcome == delegator.ResetDone
		if got := a.UsageHold("").Phase == usagehold.Open; got != wantOpen {
			t.Errorf("%s: hold open = %v, want %v (%q)", outcome, got, wantOpen, resp.Text)
		}
		if cur, _, _ := r.hist.Current(); cur.Resets.Available != 0 {
			t.Errorf("%s: stored resets = %+v, want the read after the redeem", outcome, cur.Resets)
		}
	}
}

// TestUsageReset_UseRefusals: nothing is sent to the provider when there is no
// reset, or when the named one is gone: a stale button must not use another.
func TestUsageReset_UseRefusals(t *testing.T) {
	r := newResetRig(t)
	r.resets = &delegator.UsageResets{}
	r.run(t, "use", CommandContext{})
	r.resets = twoResets()
	for _, arg := range []string{"use gone", "use 0", "use " + strings.Repeat("9", 40)} {
		if resp := r.run(t, arg, CommandContext{}); !strings.Contains(resp.Text, "no longer available") {
			t.Errorf("%s: %q", arg, resp.Text)
		}
	}
	r.run(t, "nonsense", CommandContext{})
	if len(r.used) != 0 {
		t.Errorf("used %v, want none", r.used)
	}
}

// TestUsageReset_StoredWhenNoFreshRead: with no codex process to ask, the
// stored resets are shown and can be used.
func TestUsageReset_StoredWhenNoFreshRead(t *testing.T) {
	r := newResetRig(t)
	r.hist.Record(delegator.UsageReport{Source: "x", Resets: twoResets()})
	r.fresh = false
	r.run(t, "use", CommandContext{})
	if len(r.used) != 1 || r.used[0] != longResetID {
		t.Errorf("used %v, want the soonest stored one", r.used)
	}
}

func TestUsageReset_ErrorSaysUnconfirmed(t *testing.T) {
	r := newResetRig(t)
	r.resets, r.err = twoResets(), errors.New("timed out")
	if resp := r.run(t, "use", CommandContext{}); !strings.Contains(resp.Text, "Could not confirm") || !strings.Contains(resp.Text, "safely try again") {
		t.Errorf("reply = %q", resp.Text)
	}
}
