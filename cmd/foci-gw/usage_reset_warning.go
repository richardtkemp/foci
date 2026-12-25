package main

import (
	"fmt"
	"time"

	"foci/internal/account"
	"foci/internal/command"
	"foci/internal/delegator"
	"foci/internal/platform"
	"foci/internal/timeutil"
	"foci/internal/tools"
	"foci/internal/usagelog"
)

// usageResetWarner is the listener that warns when a banked usage reset of
// acct is about to expire (#3519). It runs on every scheduled usage read of
// the account, whether or not that read was fresh: the resets come from the
// usage history, and their expiry does not depend on a new figure. Each reset
// is warned of once for the whole account, across its agents and restarts
// (Binding.ClaimResetWarning). before() is [notify] usage_reset_warning_hours
// and auto() [usage_reset] auto_use_before, read live.
func usageResetWarner(notify func(text string), acct *account.Account, before, auto func() time.Duration, hist *usagelog.Binding) tools.UsageRecorder {
	name := resetPlanName(hist, acct)
	return func(*delegator.UsageInfo, string) {
		notices := dueResetWarnings(hist, name, before(), auto())
		if len(notices) == 0 {
			return
		}
		go func() {
			for _, n := range notices {
				notify(n)
			}
		}()
	}
}

// resetPlanName is what a reset notice calls acct's plan: its backend's name.
func resetPlanName(hist *usagelog.Binding, acct *account.Account) string {
	if s, ok := delegator.SpecFor(hist.Backend); ok && s.DisplayName != "" {
		return s.DisplayName
	}
	return acct.Key()
}

// accountNotifier sends a notice about acct through agentID, routed as the
// usage warnings are: to target() ([notify] rate_limit_notify_to, read live),
// and only to chats on acct.
func accountNotifier(connMgr platform.ConnectionManager, agentID string, acct *account.Account, pool func() *account.Pool, target func() string, openSessions func(agentID string) []string) func(text string) {
	return func(text string) {
		deliverAccountNotice(connMgr, agentID, "", nameUsageNotice(acct, text), target(), openSessions, usageNoticeChats(pool(), acct), func(conn platform.Connection, text string) {
			conn.SendNotification(text)
		})
	}
}

// dueResetWarnings claims and words the warnings of the resets in hist that
// expire within before and have none yet. auto is how long before the expiry
// foci uses a reset by itself; 0 = it does not.
func dueResetWarnings(hist *usagelog.Binding, name string, before, auto time.Duration) []string {
	if before <= 0 {
		return nil
	}
	cur, now, err := hist.Current()
	if err != nil {
		mainLog.Warnf("usage reset warning for %s: %v", hist.AgentID, err)
		return nil
	}
	var out []string
	for _, c := range cur.Resets.Credits {
		left := c.ExpiresAt.Sub(now)
		if c.ExpiresAt.IsZero() || left > before {
			continue
		}
		first, err := hist.ClaimResetWarning(c.ID)
		if err != nil {
			mainLog.Warnf("usage reset warning for %s: %v", hist.AgentID, err)
			continue
		}
		if first {
			use := "To use it: /usage_reset"
			if auto > 0 {
				use = "foci uses it automatically before then. To use it now: /usage_reset"
				if left > auto {
					use = fmt.Sprintf("foci uses it automatically at %s. To use it sooner: /usage_reset", resetTime(c.ExpiresAt.Add(-auto)))
				}
			}
			out = append(out, fmt.Sprintf("⏳ A banked %s usage reset expires in %s (%s). %s",
				name, command.UntilPhrase(left), resetTime(c.ExpiresAt), use))
		}
	}
	return out
}

// resetTime renders t for a reset notice.
func resetTime(t time.Time) string {
	return t.In(timeutil.Location()).Format("Mon 2 Jan 15:04")
}
