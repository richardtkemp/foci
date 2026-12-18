package agent

import (
	"foci/internal/account"
)

// PinAccount puts sessionKey on the account name names and keeps it there
// (account.Pool.Find and Pin, #3492): a caller that needs one login (its
// claude.ai connectors) names it when it opens the session. It returns the
// account and, when the session cannot run on it now, why and until when
// (notice; "" when the account is open and signed in). The session still
// goes on that account and waits there: a usage hold holds its input until
// the lift, and a login it owes starts as for any session. It never runs
// elsewhere.
//
// The error is account.ErrNoAccounts for an agent with no pool, Find's
// error for a name that matches no account, or *account.PinConflictError
// for a session already running on another account.
func (a *Agent) PinAccount(sessionKey, name string) (acct *account.Account, notice string, err error) {
	pool := a.Accounts()
	if acct, err = pool.Find(name); err != nil {
		return nil, "", err
	}
	if err = pool.Pin(sessionKey, acct); err != nil {
		return nil, "", err
	}
	notice = accountWaitNotice(acct)
	if notice != "" {
		a.logger().Warnf("session=%s pinned to account %s, which cannot run it now: %s", sessionKey, acct.Key(), notice)
	}
	return acct, notice, nil
}

// accountWaitNotice says why a session on acct cannot run now and that it
// waits, "" when acct is open and owes no login.
func accountWaitNotice(acct *account.Account) string {
	if why := accountHoldRefusal(acct); why != "" {
		return "the session waits on its named account: " + why
	}
	if acct.Login().Pending() {
		return acct.WithName("the session waits on its named account: it needs a login, and runs once it is signed in") + "."
	}
	return ""
}

// CheckBranchAccount reports whether a branch of parentKey can run on the
// account name names (#3492): nil when it can, Find's error for an unknown
// name, and a *account.PinConflictError (Fork set) when the branch would
// copy parentKey's conversation from another account. Call it before the
// branch is made, so a refused branch leaves nothing behind.
func (a *Agent) CheckBranchAccount(parentKey, name string) error {
	pool := a.Accounts()
	acct, err := pool.Find(name)
	if err != nil {
		return err
	}
	return pool.ForkConflict(parentKey, acct)
}
