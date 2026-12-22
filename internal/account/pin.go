package account

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"foci/internal/session"
)

// Pinned accounts (#3492).
//
// A session normally takes the pick (Pool.pick): the account with the most
// allowance left. Some work needs one login in particular: claude.ai
// connectors (Calendar, Gmail, Drive, Slack) belong to one login, so a
// routine that reads mail only works on the account that has them. A caller
// that opens such a session (foci send / foci branch --account, the HTTP
// "account" field) names the account, and the pool pins the session to it:
//
//   - the session is bound to the named account (and counts as load on it,
//     as any binding does), never to the pick;
//   - the name is stored with the session (session.MetaKeyAccountPin), so a
//     session that loses its binding (a reset clears the stored account)
//     is bound to the named account again, not to the pick; a restart, a
//     resume and a compaction keep the stored binding as before;
//   - a session already on another account with a backend conversation (its
//     files are in that account's folder) cannot move: Pin returns a
//     *PinConflictError and nothing changes;
//   - the session then waits on that account like any session on it: a
//     usage hold holds its input until the lift, and a login it owes starts
//     as for any session. The caller is told (Agent.PinAccount's notice).
//
// A session that names nothing keeps the pick.

// ErrNoAccounts is Pin's and Find's error for an agent with no account pool
// (an API agent, or a backend whose agents share one login).
var ErrNoAccounts = errors.New("the agent has no Claude accounts to choose from")

// PinConflictError is Pin's error when the session already runs on another
// account: its backend conversation is in that account's folder, so it
// cannot move.
type PinConflictError struct {
	Session string
	On      *Account // the account the session is on
	Want    *Account // the account the caller named
	// Fork is set when Session is the source of a branch that would copy
	// its conversation (ForkConflict), not the session to pin.
	Fork bool
}

func (e *PinConflictError) Error() string {
	if e.Fork {
		return fmt.Sprintf("a branch of session %s copies its conversation, which is on account %s, so the branch cannot run on account %s. "+
			"Branch a session on that account, or send to a new session instead",
			e.Session, label(e.On), label(e.Want))
	}
	return fmt.Sprintf("session %s already runs on account %s, so it cannot move to account %s: "+
		"its conversation is in that account's folder. Name a new session, or reset this one first",
		e.Session, label(e.On), label(e.Want))
}

// label names a for an error: its name, else its key.
func label(a *Account) string {
	if n := a.Name(); n != "" {
		return n
	}
	return a.Key()
}

// Find returns the pool's account that name names: its config folder (as
// listed in backend_config.accounts; a leading "~/" is the home folder), its
// name (the login's email once known, else its location; any case), or its
// key. The error lists the pool's accounts when nothing, or more than one,
// matches.
func (p *Pool) Find(name string) (*Account, error) {
	if p == nil || len(p.accounts) == 0 {
		return nil, ErrNoAccounts
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, errors.New("no account named")
	}
	folder := expandHome(name)
	var hits []*Account
	for _, a := range p.accounts {
		switch {
		case a.Key() == name,
			a.Dir() != "" && filepath.Clean(a.Dir()) == filepath.Clean(folder),
			a.Name() != "" && strings.EqualFold(a.Name(), name):
			hits = append(hits, a)
		}
	}
	switch len(hits) {
	case 1:
		return hits[0], nil
	case 0:
		return nil, fmt.Errorf("agent %s has no account %q; its accounts are: %s", p.agentLabel(), name, p.list())
	}
	return nil, fmt.Errorf("%q names more than one account of agent %s: give its folder; the accounts are: %s", name, p.agentLabel(), p.list())
}

func (p *Pool) agentLabel() string {
	if p.agent == "" {
		return "(this agent)"
	}
	return p.agent
}

// list names each account of the pool for a person: its folder, and its name
// when that differs.
func (p *Pool) list() string {
	parts := make([]string, 0, len(p.accounts))
	for _, a := range p.accounts {
		s := a.Dir()
		if s == "" {
			s = a.Key()
		}
		if n := a.Name(); n != "" && n != s {
			s += " (" + n + ")"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, ", ")
}

func expandHome(path string) string {
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(path, "~"))
		}
	}
	return path
}

// Pin puts sessionKey on a and stores a as the session's named account (see
// the comment above). A session not yet on any account, or on another one
// with no backend conversation yet, is bound to a. A session on another
// account with a backend conversation is left as it is, with a
// *PinConflictError. a must be one of the pool's accounts.
func (p *Pool) Pin(sessionKey string, a *Account) error {
	if p == nil || len(p.accounts) == 0 {
		return ErrNoAccounts
	}
	if !p.owns(sessionKey) {
		return fmt.Errorf("session %s belongs to another agent, not %s: its account is in that agent's pool", sessionKey, p.agent)
	}
	if a == nil || p.byKey(a.Key()) != a {
		return fmt.Errorf("account %s is not one of agent %s's accounts", a.Key(), p.agentLabel())
	}
	stored := ""
	if p.store != nil && sessionKey != "" {
		var err error
		if stored, err = p.store.GetSessionMetadata(sessionKey, session.MetaKeyAccount); err != nil {
			return err
		}
	}
	cur := p.current(sessionKey, stored)
	if err := p.conflict(sessionKey, cur, a); err != nil {
		return err
	}
	if cur != a {
		p.mu.Lock()
		delete(p.bound, sessionKey)
		delete(p.placed, sessionKey)
		p.mu.Unlock()
		p.bind(sessionKey, a, true)
		if cur == nil && stored != "" && stored != a.Key() && p.OnLeft != nil {
			// Stored on an account the agent no longer has: as in Resolve.
			p.OnLeft(sessionKey, stored, a)
		}
	} else {
		p.bind(sessionKey, a, false)
	}
	if p.store != nil && sessionKey != "" {
		if err := p.store.SetSessionMetadata(sessionKey, session.MetaKeyAccountPin, a.Key()); err != nil {
			return fmt.Errorf("store the named account of session %s: %w", sessionKey, err)
		}
	}
	poolLog.Infof("session %s is pinned to account %s", sessionKey, a.Key())
	return nil
}

// PinOf is the key of the account named for sessionKey (Pin), "" when none
// was or it cannot be read.
func (p *Pool) PinOf(sessionKey string) string {
	if p == nil || p.store == nil || sessionKey == "" {
		return ""
	}
	v, err := p.store.GetSessionMetadata(sessionKey, session.MetaKeyAccountPin)
	if err != nil {
		poolLog.Warnf("read the named account of session %s: %v", sessionKey, err)
		return ""
	}
	return v
}

// pinned is the account named for sessionKey, nil when none is. A name of
// an account the agent no longer has is logged and ignored: the session
// takes the pick.
func (p *Pool) pinned(sessionKey string) (*Account, error) {
	if p.store == nil || sessionKey == "" {
		return nil, nil
	}
	key, err := p.store.GetSessionMetadata(sessionKey, session.MetaKeyAccountPin)
	if err != nil || key == "" {
		return nil, err
	}
	if a := p.byKey(key); a != nil {
		return a, nil
	}
	poolLog.Warnf("session %s was pinned to account %s, which the agent no longer has: it takes the pick", sessionKey, key)
	return nil, nil
}

// hasConversation reports whether sessionKey has a stored backend
// conversation (a resume id): its files are then in its account's folder.
func (p *Pool) hasConversation(sessionKey string) (bool, error) {
	if p.store == nil || sessionKey == "" {
		return false, nil
	}
	v, err := p.store.GetSessionMetadata(sessionKey, session.MetaKeyCCResumeID)
	return v != "", err
}

// ForkConflict reports, as a *PinConflictError with Fork set, that a branch
// of sourceKey cannot run on a: the branch would copy sourceKey's backend
// conversation (Inherit binds a fork to its source's account), and
// sourceKey is on another account. nil when sourceKey is on a, is on no
// account yet, or has no conversation to copy (its branch starts fresh, and
// Pin puts it on a).
func (p *Pool) ForkConflict(sourceKey string, a *Account) error {
	if p == nil || len(p.accounts) == 0 {
		return ErrNoAccounts
	}
	stored := ""
	if p.store != nil && sourceKey != "" {
		var err error
		if stored, err = p.store.GetSessionMetadata(sourceKey, session.MetaKeyAccount); err != nil {
			return err
		}
	}
	err := p.conflict(sourceKey, p.current(sourceKey, stored), a)
	var pc *PinConflictError
	if errors.As(err, &pc) {
		pc.Fork = true
	}
	return err
}

// current is the account sessionKey is bound to, else the one stored
// (stored, its MetaKeyAccount) when the pool still has it; nil when neither.
// It never picks.
func (p *Pool) current(sessionKey, stored string) *Account {
	p.mu.Lock()
	cur := p.bound[sessionKey]
	p.mu.Unlock()
	if cur == nil {
		cur = p.byKey(stored)
	}
	return cur
}

// Peek is the account sessionKey is on, without binding it: the one it is
// bound or stored on, else the one it is pinned to. Nil for a session on no
// account yet, one of another agent, and when its record cannot be read.
func (p *Pool) Peek(sessionKey string) *Account {
	if p == nil || len(p.accounts) == 0 || !p.owns(sessionKey) {
		return nil
	}
	stored := ""
	if p.store != nil && sessionKey != "" {
		var err error
		if stored, err = p.store.GetSessionMetadata(sessionKey, session.MetaKeyAccount); err != nil {
			poolLog.Warnf("read the account of session %s: %v", sessionKey, err)
			return nil
		}
	}
	if a := p.current(sessionKey, stored); a != nil {
		return a
	}
	a, err := p.pinned(sessionKey)
	if err != nil {
		poolLog.Warnf("read the account pin of session %s: %v", sessionKey, err)
	}
	return a
}

// conflict is the *PinConflictError of sessionKey, on cur, when it cannot
// go on a: cur is another account and the session has a backend
// conversation there.
func (p *Pool) conflict(sessionKey string, cur, a *Account) error {
	if cur == nil || cur == a {
		return nil
	}
	started, err := p.hasConversation(sessionKey)
	if err != nil {
		return err
	}
	if started {
		return &PinConflictError{Session: sessionKey, On: cur, Want: a}
	}
	return nil
}
