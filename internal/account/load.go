package account

import (
	"time"
)

// load.go: the load sessions already put on each account, counted in the
// pick (#3362, Dick 2026-12-04 19:28: "First approach is good").
//
// The pick's figures are what the account's sessions last reported (every
// ~10 min) and its demand profile changes once an hour, so without this every
// session of a burst saw the same scores and all went onto one account, which
// they keep for life. Now each account's score counts the sessions on it
// that are active:
//
//   - a session is active on an account while it has had a call on it in the
//     last loadWindow (Dick 2026-12-04 19:33, Q1 picked "Sessions with a turn
//     in the last 5h"), and from the moment the pool binds a new session to
//     the account (it has made no call yet) for loadWindow after the bind;
//   - each active session weighs the pool's average use per active session
//     over loadWindow (Q2 picked "Learned from the agent's usage"), in
//     percent of one login's 7d window: the pool's 7d demand over its recent
//     history divided by its active-session hours, times loadWindow
//     (learnSessionLoad); defaultSessionLoad until there are
//     loadMinSessionHours of history;
//   - the load is taken from the allowance left in each window before the
//     score divides by the expected demand (demand.score), pro rata when the
//     window resets within loadWindow. Taking it from what is left, not
//     adding it to the expected demand, keeps the units right when there is
//     no history (the demand is then in hours, not percent).
//
// A call's session counts on the login whose folder holds its transcript
// (Options.Activity, the ledger's FolderSessionHours), so a session of
// another agent on the same login counts as well.

const (
	// loadWindow is how long a session counts after its last call (or its
	// bind), and the span one session's weight covers.
	loadWindow = 5 * time.Hour
	// defaultSessionLoad is a session's weight (7d percent per loadWindow)
	// until one is learned. Measured on the NUC host login, 29 Nov 23:00 to
	// 4 Dec 20:00 UTC: 76% of 7d over 3,785 active-session hours = 0.10.
	defaultSessionLoad = 0.1
	// loadMinSessionHours active-session hours are needed before the pool's
	// own weight is used.
	loadMinSessionHours = 50
	// loadLearnSpan is the history a weight is learned from.
	loadLearnSpan = 14 * 24 * time.Hour
)

// SessionHour is one session's calls on a login in one clock hour: the
// session key, the hour's start and when its last call in the hour was
// billed.
type SessionHour struct {
	Session string
	Hour    time.Time
	Last    time.Time
}

// placement is a binding the pool made, and when.
type placement struct {
	acct *Account
	at   time.Time
}

// learnSessionLoad is one active session's weight (see the file comment)
// over the completed hours [from, to): the pool's 7d demand in those hours
// (hourly, by hour index) divided by the sum over the hours of the sessions
// active at the hour's end (a call in it or the loadWindow before it; active
// lists the sessions with a call in each hour), times loadWindow. ok is false
// with fewer than loadMinSessionHours active-session hours or no demand.
func learnSessionLoad(hourly map[int64]float64, active map[int64]map[string]bool, from, to int64) (load float64, ok bool) {
	span := int64(loadWindow / time.Hour)
	var demand float64
	var sessionHours int
	for h := from; h < to; h++ {
		demand += hourly[h]
		seen := map[string]bool{}
		for k := h - span + 1; k <= h; k++ {
			for s := range active[k] {
				seen[s] = true
			}
		}
		sessionHours += len(seen)
	}
	if sessionHours < loadMinSessionHours || demand <= 0 {
		return 0, false
	}
	return demand / float64(sessionHours) * loadWindow.Hours(), true
}

// activeHours reads every account's sessions per hour over (from, to], by
// hour index. An account with no activity source adds nothing; a read error
// is logged and adds nothing.
func activeHours(accounts []*Account, from, to time.Time) map[int64]map[string]bool {
	out := map[int64]map[string]bool{}
	for _, a := range distinctActivity(accounts) {
		rows, err := a.activity(from, to)
		if err != nil {
			poolLog.Warnf("read the sessions of account %s: %v", a.Key(), err)
			continue
		}
		for _, r := range rows {
			h := hourOf(r.Hour)
			if out[h] == nil {
				out[h] = map[string]bool{}
			}
			out[h][r.Session] = true
		}
	}
	return out
}

// distinctActivity is the accounts with an activity source, each key once.
func distinctActivity(accounts []*Account) []*Account {
	var out []*Account
	seen := map[string]bool{}
	for _, a := range accounts {
		if a == nil || a.activity == nil || seen[a.Key()] {
			continue
		}
		seen[a.Key()] = true
		out = append(out, a)
	}
	return out
}

// activeSessions counts the sessions active on each account at now (by
// account key): those with a call on it in the last loadWindow, and those the
// pool bound to it in the last loadWindow. A session the pool bound counts
// on the account it bound it to only. Placements older than loadWindow are
// dropped.
func (p *Pool) activeSessions(now time.Time) map[string]int {
	since := now.Add(-loadWindow)
	on := map[string]string{} // session key -> account key
	for _, a := range distinctActivity(p.accounts) {
		rows, err := a.activity(since, now)
		if err != nil {
			poolLog.Warnf("read the sessions of account %s: %v", a.Key(), err)
			continue
		}
		for _, r := range rows {
			if r.Last.After(since) {
				on[r.Session] = a.Key()
			}
		}
	}
	p.mu.Lock()
	for k, pl := range p.placed {
		if !pl.at.After(since) {
			delete(p.placed, k)
			continue
		}
		on[k] = pl.acct.Key()
	}
	p.mu.Unlock()
	out := map[string]int{}
	for _, key := range on {
		out[key]++
	}
	return out
}
