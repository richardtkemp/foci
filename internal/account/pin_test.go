package account

import (
	"errors"
	"strings"
	"testing"

	"foci/internal/delegator"
	"foci/internal/session"
	"foci/internal/usagehold"
)

func folderAccount(key, dir, name string) *Account {
	return New(Options{Backend: "claude-code", Spec: delegator.AccountSpec{Key: key, Dir: dir, Name: name}, Holds: usagehold.New()})
}

// TestPool_FindByFolderNameOrKey (#3492): a caller names an account by its
// config folder (as listed in backend_config.accounts, ~ expanded, any
// trailing slash), its name (any case) or its key; anything else is an
// error that lists the accounts.
func TestPool_FindByFolderNameOrKey(t *testing.T) {
	t.Setenv("HOME", "/home/u")
	a := folderAccount("cc:a", "/home/u/.claude", "host@example.com")
	b := folderAccount("cc:b", "/home/u/.claude-stuart", "stuart@example.com")
	p := NewPool(memStore{}, a, b)
	for name, want := range map[string]*Account{
		"/home/u/.claude-stuart":  b,
		"/home/u/.claude-stuart/": b,
		"~/.claude-stuart":        b,
		"STUART@example.com":      b,
		"cc:a":                    a,
		"/home/u/.claude":         a,
	} {
		got, err := p.Find(name)
		if err != nil || got != want {
			t.Errorf("Find(%q) = %v, %v; want %s", name, got.Key(), err, want.Key())
		}
	}
	_, err := p.Find("/home/u/.claude-other")
	if err == nil || !strings.Contains(err.Error(), "/home/u/.claude-stuart (stuart@example.com)") {
		t.Errorf("unknown folder: err = %v, want one listing the accounts", err)
	}
	if _, err := (*Pool)(nil).Find("x"); !errors.Is(err, ErrNoAccounts) {
		t.Errorf("nil pool: err = %v, want ErrNoAccounts", err)
	}
}

// TestPool_PinnedNewSessionSkipsThePick (#3492 req 1, 3): a new session
// pinned to an account is on it though the pick would choose another, and
// counts as load there; a session that names nothing keeps the pick.
func TestPool_PinnedNewSessionSkipsThePick(t *testing.T) {
	a, b := testAccount("a"), testAccount("b")
	st := memStore{}
	p := NewPool(st, a, b)
	if p.Next() != a {
		t.Fatal("test premise: the pick is a")
	}
	if err := p.Pin("agent/routine", b); err != nil {
		t.Fatal(err)
	}
	if got := p.For("agent/routine"); got != b {
		t.Errorf("pinned session on %v, want b", got.Key())
	}
	if v := st["agent/routine\x00"+session.MetaKeyAccount]; v != "b" {
		t.Errorf("stored account = %q, want b", v)
	}
	if v := st["agent/routine\x00"+session.MetaKeyAccountPin]; v != "b" {
		t.Errorf("stored pin = %q, want b", v)
	}
	if _, ok := p.placed["agent/routine"]; !ok {
		t.Error("a pinned session must count as load on its account (placed)")
	}
	if got := p.For("agent/other"); got != a {
		t.Errorf("unpinned session on %v, want the pick a", got.Key())
	}
}

// TestPool_PinSurvivesRestartAndReset (#3492): a new pool (a restart) finds
// the pinned session on its account, and a reset (its stored metadata
// cleared but the pin written back, Forget) binds it to the pinned account
// again, not to the pick.
func TestPool_PinSurvivesRestartAndReset(t *testing.T) {
	a, b := testAccount("a"), testAccount("b")
	st := memStore{}
	if err := NewPool(st, a, b).Pin("agent/routine", b); err != nil {
		t.Fatal(err)
	}
	p := NewPool(st, a, b) // restart
	if got := p.For("agent/routine"); got != b {
		t.Fatalf("after a restart on %v, want b", got.Key())
	}
	// Reset: ClearSessionState deletes the session's metadata, keeps the
	// pin, and Forgets the binding.
	delete(st, "agent/routine\x00"+session.MetaKeyAccount)
	p.Forget("agent/routine")
	if got := p.For("agent/routine"); got != b {
		t.Errorf("after a reset on %v, want the pinned b (the pick is a)", got.Key())
	}
}

// TestPool_PinRefusesASessionRunningElsewhere (#3492 req 2): a session on
// another account with a backend conversation is not moved, and the error
// says so; one with no conversation yet moves.
func TestPool_PinRefusesASessionRunningElsewhere(t *testing.T) {
	a, b := testAccount("a"), testAccount("b")
	st := memStore{
		"agent/c1\x00" + session.MetaKeyAccount:    "a",
		"agent/c1\x00" + session.MetaKeyCCResumeID: "uuid-1",
		"agent/c2\x00" + session.MetaKeyAccount:    "a",
	}
	p := NewPool(st, a, b)
	err := p.Pin("agent/c1", b)
	var conflict *PinConflictError
	if !errors.As(err, &conflict) || conflict.On != a || conflict.Want != b {
		t.Fatalf("Pin over a running session: err = %v, want a PinConflictError a -> b", err)
	}
	if got := p.For("agent/c1"); got != a {
		t.Errorf("refused session moved to %v", got.Key())
	}
	if v := st["agent/c1\x00"+session.MetaKeyAccountPin]; v != "" {
		t.Errorf("refused pin stored: %q", v)
	}
	if err := p.Pin("agent/c2", b); err != nil {
		t.Fatalf("Pin of a session with no conversation: %v", err)
	}
	if got := p.For("agent/c2"); got != b {
		t.Errorf("session with no conversation on %v, want b", got.Key())
	}
	if err := p.Pin("agent/c1", a); err != nil {
		t.Errorf("Pin to the account the session is on: %v", err)
	}
}

// TestPool_ForkConflict (#3492, /branch): a branch that would copy a
// conversation on another account is refused; a source on the named account,
// or with no conversation, is not.
func TestPool_ForkConflict(t *testing.T) {
	a, b := testAccount("a"), testAccount("b")
	st := memStore{
		"agent/c1\x00" + session.MetaKeyAccount:    "a",
		"agent/c1\x00" + session.MetaKeyCCResumeID: "uuid-1",
	}
	p := NewPool(st, a, b)
	err := p.ForkConflict("agent/c1", b)
	var conflict *PinConflictError
	if !errors.As(err, &conflict) || !conflict.Fork {
		t.Fatalf("ForkConflict = %v, want a Fork PinConflictError", err)
	}
	if !strings.Contains(err.Error(), "branch") {
		t.Errorf("fork conflict text %q does not mention the branch", err)
	}
	if err := p.ForkConflict("agent/c1", a); err != nil {
		t.Errorf("same account: %v", err)
	}
	if err := p.ForkConflict("agent/new", b); err != nil {
		t.Errorf("source with no account or conversation: %v", err)
	}
}

// TestPool_PinToAnAccountLeftThePool: a pin naming an account the agent no
// longer has is ignored (the session takes the pick).
func TestPool_PinToAnAccountLeftThePool(t *testing.T) {
	a := testAccount("a")
	st := memStore{"agent/c1\x00" + session.MetaKeyAccountPin: "gone"}
	if got := NewPool(st, a, testAccount("b")).For("agent/c1"); got != a {
		t.Errorf("session pinned to a gone account on %v, want the pick a", got.Key())
	}
}

// TestPool_PeekNeverBinds: asking which login a chat is on (the app's Usage
// dialog) puts it on none; it answers the binding, a stored one included,
// else the pin.
func TestPool_PeekNeverBinds(t *testing.T) {
	a, b := testAccount("a"), testAccount("b")
	st := memStore{}
	p := NewPool(st, a, b)
	if got := p.Peek("agent/new"); got != nil {
		t.Errorf("unused session on %s, want none", got.Key())
	}
	if len(st) != 0 || len(p.bound) != 0 {
		t.Errorf("Peek bound the session: store %v, bound %v", st, p.bound)
	}
	if err := p.Assign("agent/used", b); err != nil {
		t.Fatal(err)
	}
	for name, pool := range map[string]*Pool{"bound": p, "after a restart": NewPool(st, a, b)} {
		if got := pool.Peek("agent/used"); got != b {
			t.Errorf("%s: Peek = %q, want b", name, got.Key())
		}
	}
	st["agent/pinned\x00"+session.MetaKeyAccountPin] = "b"
	if got := p.Peek("agent/pinned"); got != b {
		t.Errorf("pinned: Peek = %q, want b", got.Key())
	}
	if got := (*Pool)(nil).Peek("x"); got != nil {
		t.Errorf("nil pool: Peek = %q", got.Key())
	}
}
