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
// acct is about to expire unused (#3519). It runs on every scheduled usage
// read of the account, whether or not that read was fresh: the resets come
// from the usage history, and their expiry does not depend on a new figure.
// Each reset is warned of once for the whole account, across its agents and
// restarts (Binding.ClaimResetWarning). before() is [notify]
// usage_reset_warning_hours and target() rate_limit_notify_to, read live.
func usageResetWarner(connMgr platform.ConnectionManager, agentID string, acct *account.Account, pool func() *account.Pool, before func() time.Duration, target func() string, openSessions func(agentID string) []string, hist *usagelog.Binding) tools.UsageRecorder {
	name := acct.Key()
	if s, ok := delegator.SpecFor(hist.Backend); ok && s.DisplayName != "" {
		name = s.DisplayName
	}
	return func(*delegator.UsageInfo, string) {
		notices := dueResetWarnings(hist, name, before())
		if len(notices) == 0 {
			return
		}
		to := target()
		go func() {
			for _, n := range notices {
				deliverAccountNotice(connMgr, agentID, "", nameUsageNotice(acct, n), to, openSessions, usageNoticeChats(pool(), acct), func(conn platform.Connection, text string) {
					conn.SendNotification(text)
				})
			}
		}()
	}
}

// dueResetWarnings claims and words the warnings of the resets in hist that
// expire within before and have none yet.
func dueResetWarnings(hist *usagelog.Binding, name string, before time.Duration) []string {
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
			out = append(out, fmt.Sprintf("⏳ A banked %s usage reset expires in %s (%s). To use it: /usage_reset",
				name, command.UntilPhrase(left), c.ExpiresAt.In(timeutil.Location()).Format("Mon 2 Jan 15:04")))
		}
	}
	return out
}
