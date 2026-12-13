package account

import (
	"context"

	"foci/internal/delegator"
)

// ConfirmLoginOnUsageRead wraps q, a usage query of this account, so that a
// read showing the server accepted the login (UsageInfo.LoginConfirmed) ends
// a pending login (#3351). Without it the pending mark cleared only when a
// foci login completed or a user turn on the account ran without a 401, and
// the pick never puts a new session on an account that owes a login while
// another does not: an account signed in outside foci (by hand, `claude
// /login`) after a failed startup login stayed out of the pool until a
// restart. The account's scheduled usage reads run while a login is pending
// (the gateway's enabled func), so each pending account is tried every few
// minutes.
//
// It clears as a user turn does (relogin.Gate.ClearPendingIf with the attempt
// number read before the read began): not while an attempt runs (its driver
// ends it), and not when an attempt started or an auth failure was refused
// during the read. Clearing runs the gate's OnComplete callbacks, so work
// paused for the login resumes. The read itself is returned unchanged. Nil q
// stays nil (no usage source).
func (a *Account) ConfirmLoginOnUsageRead(q delegator.UsageQuery) delegator.UsageQuery {
	if q == nil {
		return nil
	}
	return func(ctx context.Context, t delegator.UsageTarget) (*delegator.UsageInfo, error) {
		g := a.Login()
		attempt, pending := g.PendingAttempt()
		info, err := q(ctx, t)
		if err == nil && pending && info.LoginConfirmed() && g.ClearPendingIf(attempt) {
			// INFO, not WARN: a WARN becomes a proactive-warning injection.
			poolLog.Infof("login of %s works again (a usage read got its rate limits from the server): no longer owed, the account can take new sessions", g.Name())
		}
		return info, err
	}
}
