package account

import (
	"fmt"
	"sync"
	"time"

	"foci/internal/log"
	"foci/internal/session"
	"foci/internal/usagehold"
)

// BindingStore is where a Pool keeps which account each session is on
// (session.SessionIndex's session metadata).
type BindingStore interface {
	GetSessionMetadata(sessionKey, key string) (string, error)
	SetSessionMetadata(sessionKey, key, value string) error
}

// Pool is one agent's accounts, and which of its sessions is on which.
//
// A session's account is fixed the first time the session is asked about
// (For) and stored with it (session.MetaKeyAccount), so a restart and a
// resume find the same account (Dick 2026-11-19: "one session is tied to one
// account"). A new session takes the pick (pick, rule T-profile: the account
// with the most allowance left per expected demand until its windows reset),
// a child session (a key <root>/b<ts> or <root>/i<ts>: a spawn, a batch, a
// fresh branch) included. The one exception is a child whose backend
// conversation is a copy of another session's (a transcript fork: a
// reflection, keepalive, clone spawn, facet, depth leaf or /fork): its maker
// binds it to its source's account with Inherit before it runs, since its
// files are in that account's folder and it reuses the cache that account
// warmed (#3246, Dick 2026-11-21 11:47). Every binding is stored with its
// own session, so a fork made before its root was reset stays on the
// account its files are in when the reset root moves to a new pick.
//
// A session a caller named an account for (Pin, #3492, pin.go) is bound to
// that account instead of the pick, again after a reset.
//
// A session stored before accounts existed has no record; the gateway records
// the pool's first account on those at startup (session.SessionIndex
// BackfillSessionMetadata), so only a new session takes the pick.
//
// A nil *Pool is the pool of an agent with no account: For returns nil.
type Pool struct {
	accounts []*Account
	store    BindingStore
	// OnLeft is told when a session stored on an account the agent no
	// longer has is moved to the pick (its files are out of reach, so it
	// starts again on now). Set before the first For; nil = log only.
	OnLeft func(sessionKey, was string, now *Account)
	// agent is the id of the agent whose pool this is (ForAgent); "" when
	// unset (tests), when every key is taken as the agent's own.
	agent string

	mu    sync.Mutex
	bound map[string]*Account // by session key
	// placed is each binding the pool made in the last loadWindow, by
	// session key: the session counts as load on that account in the pick
	// from the moment it is bound, before it has made a call (load.go).
	placed map[string]placement

	// dmu guards dem, the pick's demand profile and ratios, rebuilt in the
	// first pick of each clock hour (demandAt).
	dmu sync.Mutex
	dem *demand
}

// NewPool returns the pool of accounts (in the agent's configured order),
// keeping its bindings in store; a nil store keeps them in memory only.
func NewPool(store BindingStore, accounts ...*Account) *Pool {
	return &Pool{accounts: accounts, store: store, bound: map[string]*Account{}, placed: map[string]placement{}}
}

// ForAgent sets the id of the agent whose pool p is and returns p. Call it
// before the first For.
func (p *Pool) ForAgent(agentID string) *Pool {
	if p != nil {
		p.agent = agentID
	}
	return p
}

// Accounts returns the pool's accounts, in order.
func (p *Pool) Accounts() []*Account {
	if p == nil {
		return nil
	}
	return p.accounts
}

// For returns the account sessionKey is on, binding the session first when
// it is on none (see Pool). It is nil when the pool is nil or empty, and
// when the session's stored account cannot be read: the session is then on
// no known account for this call (open, no login owed) and nothing is bound
// or stored, so the next call reads again. Code that reaches a session's
// files or starts its backend uses Resolve, which returns that error.
func (p *Pool) For(sessionKey string) *Account {
	a, err := p.Resolve(sessionKey)
	if err != nil {
		poolLog.Warnf("read the account of session %s: %v", sessionKey, err)
	}
	return a
}

// Resolve is For with the read error returned: an account is never picked
// for a session whose stored account could not be read, since that would
// move it off its transcript.
func (p *Pool) Resolve(sessionKey string) (*Account, error) {
	if p == nil || len(p.accounts) == 0 {
		return nil, nil
	}
	if !p.owns(sessionKey) {
		// A session of another agent is in that agent's pool (#3220): binding
		// it here would store this pool's account over its own and, through
		// OnLeft, clear its resume id.
		return nil, fmt.Errorf("session %s belongs to another agent, not %s: its account is in that agent's pool", sessionKey, p.agent)
	}
	p.mu.Lock()
	a := p.bound[sessionKey]
	p.mu.Unlock()
	if a != nil {
		return a, nil
	}
	stored := ""
	if p.store != nil && sessionKey != "" {
		var err error
		if stored, err = p.store.GetSessionMetadata(sessionKey, session.MetaKeyAccount); err != nil {
			return nil, err
		}
	}
	if a = p.byKey(stored); a != nil {
		return p.bind(sessionKey, a, false), nil
	}
	// A session pinned to an account (Pin, #3492: a reset cleared its
	// stored binding) goes back to that account, never to the pick.
	pin, err := p.pinned(sessionKey)
	if err != nil {
		return nil, err
	}
	if pin == nil {
		// A new session, a child included: a fork was bound by Inherit
		// before it ran. Asked outside every lock: an account's hold state
		// can call its subscribers, which ask this pool about their
		// sessions.
		pin = p.pick(time.Now())
	}
	a = p.bind(sessionKey, pin, true)
	if stored != "" && a.Key() != stored {
		poolLog.Infof("session %s was on account %s, which the agent no longer has: it is now on %s", sessionKey, stored, a.Key())
		if p.OnLeft != nil {
			p.OnLeft(sessionKey, stored, a)
		}
	}
	return a, nil
}

// bind binds sessionKey to a unless a concurrent call bound it first, stores
// a new binding when store is set, and returns the session's account.
func (p *Pool) bind(sessionKey string, a *Account, store bool) *Account {
	p.mu.Lock()
	defer p.mu.Unlock()
	if prev := p.bound[sessionKey]; prev != nil {
		return prev
	}
	p.bound[sessionKey] = a
	if store {
		p.placed[sessionKey] = placement{acct: a, at: time.Now()}
	}
	if store && p.store != nil && sessionKey != "" {
		if err := p.store.SetSessionMetadata(sessionKey, session.MetaKeyAccount, a.Key()); err != nil {
			poolLog.Warnf("store the account of session %s: %v", sessionKey, err)
		}
	}
	return a
}

// Inherit binds childKey to the account sourceKey is on, and stores it with
// childKey: childKey's backend conversation is a copy of sourceKey's (a
// transcript fork, Agent.ForkBackendBranch), so its files are in that
// account's folder and its first call reads the cache that account warmed
// (#3246, Dick 2026-11-21 11:47: "if we fork/copy transcript then we must use
// the same account"). It binds over any earlier binding of childKey. sourceKey
// may be a child on an account other than its root's (a fork of a character
// spawn): the fork follows its source. It returns the account, and nil with
// the error when sourceKey's account cannot be read (nothing is bound). A nil
// or empty pool returns nil, nil.
func (p *Pool) Inherit(childKey, sourceKey string) (*Account, error) {
	if p == nil || len(p.accounts) == 0 {
		return nil, nil
	}
	if !p.owns(childKey) {
		return nil, fmt.Errorf("session %s belongs to another agent, not %s: its account is in that agent's pool", childKey, p.agent)
	}
	a, err := p.Resolve(sourceKey)
	if err != nil || a == nil {
		return nil, err
	}
	p.mu.Lock()
	delete(p.bound, childKey)
	p.mu.Unlock()
	return p.bind(childKey, a, true), nil
}

// Assign binds sessionKey, a new session no one has used yet, to a, and
// stores it with sessionKey, over any earlier binding: a new spawn's session
// goes on the account its spawn's usage-hold gate approved (Next at the
// gate), so no second pick can land it elsewhere (#3292). a must be one of
// the pool's accounts. A nil or empty pool, or a nil a, binds nothing.
func (p *Pool) Assign(sessionKey string, a *Account) error {
	if p == nil || len(p.accounts) == 0 || a == nil {
		return nil
	}
	if !p.owns(sessionKey) {
		return fmt.Errorf("session %s belongs to another agent, not %s: its account is in that agent's pool", sessionKey, p.agent)
	}
	if p.byKey(a.Key()) != a {
		return fmt.Errorf("account %s is not one of agent %s's accounts", a.Key(), p.agent)
	}
	p.mu.Lock()
	delete(p.bound, sessionKey)
	p.mu.Unlock()
	p.bind(sessionKey, a, true)
	return nil
}

// Next is the account a new session would take now (the pick),
// without binding anything; nil for a nil or empty pool.
func (p *Pool) Next() *Account {
	if p == nil || len(p.accounts) == 0 {
		return nil
	}
	return p.pick(time.Now())
}

// pick chooses the account of a new session (#3186; a child too, #3246; the score is
// rule T-profile, #3247, Dick 2026-11-21 16:17):
//
//   - an account that owes a login is passed over while another does not;
//     when every account owes one, the first is taken (its login starts as
//     for any session, #3186 RULINGS 4 Q7);
//   - of the rest, an account that holds or stops is passed over while
//     another is open; of the open ones the one with the largest T-profile
//     score wins (demand.score: the smaller of its 5h and 7d allowance left
//     per expected demand until that window resets, from the last figures
//     its sessions reported, less the load of the sessions active on it now,
//     #3362 load.go; an account with no figure counts as unused);
//   - when every one holds or stops, the one whose hold lifts first wins
//     (#3186 Q4; a hold with no known lift time comes last);
//   - a tie goes to the first in the agent's list.
func (p *Pool) pick(now time.Time) *Account {
	if len(p.accounts) == 1 {
		return p.accounts[0]
	}
	var cands []*Account
	for _, a := range p.accounts {
		if !a.Login().Pending() {
			cands = append(cands, a)
		}
	}
	if len(cands) == 0 {
		return p.accounts[0]
	}
	var (
		best      *Account
		bestOpen  bool
		bestScore float64
		bestLift  time.Time
		d         *demand
		active    map[string]int
	)
	for _, a := range cands {
		st := a.Hold()
		open := st.Phase == usagehold.Open
		var score float64
		if open {
			if d == nil {
				d, active = p.demandAt(now), p.activeSessions(now)
			}
			score = d.score(a, now, active[a.Key()])
		}
		if best != nil {
			switch {
			case open != bestOpen:
				if !open {
					continue
				}
			case open:
				if score <= bestScore {
					continue
				}
			case !liftsBefore(st.LiftAt, bestLift):
				continue
			}
		}
		best, bestOpen, bestScore, bestLift = a, open, score, st.LiftAt
	}
	return best
}

// demandAt is the pick's demand profile and ratios for the clock hour now is
// in, built from the usage history in the first pick of each hour (the
// profile reads completed hours only, so it cannot change within an hour; a
// ratio waits at most an hour for a new figure).
func (p *Pool) demandAt(now time.Time) *demand {
	p.dmu.Lock()
	defer p.dmu.Unlock()
	if p.dem == nil || p.dem.hour != hourOf(now) {
		p.dem = buildDemand(p.accounts, now)
	}
	return p.dem
}

// liftsBefore reports whether a hold lifting at x lifts strictly before one
// lifting at y; a zero time (unknown) lifts after every known one.
func liftsBefore(x, y time.Time) bool {
	switch {
	case x.IsZero():
		return false
	case y.IsZero():
		return true
	}
	return x.Before(y)
}

// owns reports whether sessionKey is a session of the pool's agent: always
// when the pool's agent is unset or the key does not parse as a session key.
func (p *Pool) owns(sessionKey string) bool {
	if p.agent == "" || sessionKey == "" {
		return true
	}
	sk, err := session.ParseSessionKey(sessionKey)
	return err != nil || sk.AgentID == p.agent
}

func (p *Pool) byKey(key string) *Account {
	for _, a := range p.accounts {
		if key != "" && a.Key() == key {
			return a
		}
	}
	return nil
}

// Forget ends the binding of sessionKey whose stored state was cleared (a
// reset of a top-level session): the next For binds it as a new session, on
// the pick. Its children keep the accounts they are on.
func (p *Pool) Forget(sessionKey string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	delete(p.bound, sessionKey)
	delete(p.placed, sessionKey)
	p.mu.Unlock()
}

// Moved carries the binding of oldKey over to newKey when a session is
// re-keyed (DelegatedManager.RemapSession), so the session stays on its
// account.
func (p *Pool) Moved(oldKey, newKey string) {
	if p == nil || len(p.accounts) == 0 || oldKey == newKey {
		return
	}
	a, err := p.Resolve(oldKey)
	if err != nil || a == nil {
		poolLog.Warnf("carry the account of session %s over to %s: %v", oldKey, newKey, err)
		return
	}
	p.mu.Lock()
	delete(p.bound, newKey)
	p.mu.Unlock()
	p.bind(newKey, a, true)
}

var poolLog = log.NewComponentLogger("account")
