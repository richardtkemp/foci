package command

import (
	"context"
	"foci/internal/account/accounttest"
	"strings"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/delegator"
	"foci/internal/usagehold"
)

func stoppedCCAgent() *agent.Agent {
	a := &agent.Agent{AgentID: "cam"}
	a.DelegatedManager = &agent.DelegatedManager{BackendType: "claude-code", Accounts: accounttest.Pool("claude-code", "", usagehold.New(), nil)}
	a.AccountFor("").ObserveUsage(usagehold.Event{Window: "five_hour", Reached: true, ResetAt: time.Now().Add(2 * time.Hour)})
	return a
}

func TestLimitResetCommand_LiftsHold(t *testing.T) {
	a := stoppedCCAgent()
	resp, err := LimitResetCommand().Execute(context.Background(), Request{}, CommandContext{Agent: a})
	if err != nil {
		t.Fatal(err)
	}
	if a.UsageHold("").Phase != usagehold.Open {
		t.Errorf("phase after /limit_reset = %v, want open", a.UsageHold("").Phase)
	}
	if !strings.Contains(resp.Text, "Lifted") || !strings.Contains(resp.Text, "stop") {
		t.Errorf("reply = %q, want it to name the lifted stop", resp.Text)
	}
	resp, err = LimitResetCommand().Execute(context.Background(), Request{}, CommandContext{Agent: a})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(resp.Text, "Nothing was blocked") {
		t.Errorf("second reply = %q, want nothing blocked", resp.Text)
	}
}

// TestManaCommand_LiftsOnlyWhenAvailable is requirement 2 of #3043: /usage
// on a Claude Code agent lifts when its read shows usage available, and
// changes nothing when it does not, or when the backend does not declare
// the lift.
func TestManaCommand_LiftsOnlyWhenAvailable(t *testing.T) {
	read := func(five, week int) delegator.UsageQuery {
		return func(context.Context, delegator.UsageTarget) (*delegator.UsageInfo, error) {
			return &delegator.UsageInfo{
				Backend:             "Claude Code",
				RateLimitsAvailable: true,
				FiveHour:            delegator.UsageWindow{Percent: five, Reported: true},
				SevenDay:            delegator.UsageWindow{Percent: week, Reported: true},
			}, nil
		}
	}

	a := stoppedCCAgent()
	resp, err := ManaCommand(read(100, 40), fixedTarget(delegator.UsageTarget{AgentID: "cam"}), true).Execute(context.Background(), Request{}, CommandContext{Agent: a})
	if err != nil {
		t.Fatal(err)
	}
	if a.UsageHold("").Phase != usagehold.Stop || strings.Contains(resp.Text, "Lifted") {
		t.Errorf("a read at 100%%: phase %v, reply %q; want the stop kept and no lift", a.UsageHold("").Phase, resp.Text)
	}

	if _, err := ManaCommand(read(3, 40), fixedTarget(delegator.UsageTarget{AgentID: "cam"}), false).Execute(context.Background(), Request{}, CommandContext{Agent: a}); err != nil {
		t.Fatal(err)
	}
	if a.UsageHold("").Phase != usagehold.Stop {
		t.Errorf("without the lift: phase %v, want the stop kept", a.UsageHold("").Phase)
	}

	resp, err = ManaCommand(read(3, 40), fixedTarget(delegator.UsageTarget{AgentID: "cam"}), true).Execute(context.Background(), Request{}, CommandContext{Agent: a})
	if err != nil {
		t.Fatal(err)
	}
	if a.UsageHold("").Phase != usagehold.Open || !strings.Contains(resp.Text, "Usage is available") {
		t.Errorf("a read at 3%%: phase %v, reply %q; want open and the lift named", a.UsageHold("").Phase, resp.Text)
	}
}

// TestManaCommand_CodexUsageLiftsHoldOnlyOnAFreshAvailableRead (#3379): on a
// codex agent /usage lifts the account's hold when its read is fresh with
// every window under the threshold and no bucket at a reached limit; a read
// showing a reached limit, or the last pushed numbers, changes nothing.
func TestManaCommand_CodexUsageLiftsHoldOnlyOnAFreshAvailableRead(t *testing.T) {
	a := &agent.Agent{AgentID: "cx"}
	a.DelegatedManager = &agent.DelegatedManager{BackendType: "codex", Accounts: accounttest.Pool("codex", "", usagehold.New(), nil)}
	hold := func() {
		a.AccountFor("").ObserveUsage(usagehold.Event{Window: "codex codex reached", Reached: true, ResetAt: time.Now().Add(2 * time.Hour)})
	}
	for _, c := range []struct {
		name    string
		fresh   bool
		reached string
		lifted  bool
	}{
		{"stale numbers", false, "", false},
		{"fresh, limit reached", true, "workspace out of credits", false},
		{"fresh, available", true, "", true},
	} {
		hold()
		if a.UsageHold("").Phase == usagehold.Open {
			t.Fatalf("%s: setup: no hold", c.name)
		}
		read := func(context.Context, delegator.UsageTarget) (*delegator.UsageInfo, error) {
			bk := delegator.AllowanceBucket{LimitReached: c.reached, Windows: []delegator.AllowanceWindow{{Label: "5h", Percent: 10}}}
			return &delegator.UsageInfo{Backend: "Codex", Allowance: &delegator.Allowance{Fresh: c.fresh, Buckets: []delegator.AllowanceBucket{bk}}}, nil
		}
		mana := ManaCommand(read, func(CommandContext, string) delegator.UsageTarget { return delegator.UsageTarget{AgentID: "cx"} }, true)
		resp, err := mana.Execute(context.Background(), Request{}, CommandContext{Agent: a})
		if err != nil {
			t.Fatal(err)
		}
		if open := a.UsageHold("").Phase == usagehold.Open; open != c.lifted {
			t.Errorf("%s: hold lifted = %v, want %v (reply %q)", c.name, open, c.lifted, resp.Text)
		}
		if c.lifted && !strings.Contains(resp.Text, "Usage is available") {
			t.Errorf("%s: reply %q does not say what was lifted", c.name, resp.Text)
		}
		a.ResetLimits("", "cleanup")
	}
}
