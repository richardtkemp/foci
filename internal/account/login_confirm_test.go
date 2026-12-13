package account

import (
	"context"
	"errors"
	"testing"
	"time"

	"foci/internal/delegator"
)

// signedIn is a read the usage backend answered with the login's rate-limit
// windows: only a login the server accepted gets them (#3351).
func signedIn() *delegator.UsageInfo {
	return &delegator.UsageInfo{Backend: "Claude Code", SubscriptionType: "max", RateLimitsAvailable: true,
		FiveHour: delegator.UsageWindow{Percent: 2, Reported: true, ResetsAt: time.Now().Add(time.Hour)},
		SevenDay: delegator.UsageWindow{Percent: 56, Reported: true, ResetsAt: time.Now().Add(48 * time.Hour)}}
}

// owe leaves a's login pending the way a failed startup login does: an
// attempt starts (readiness, StartAuto) and aborts (Release).
func owe(t *testing.T, a *Account) {
	t.Helper()
	if !a.Login().StartAuto() {
		t.Fatal("could not start the login")
	}
	a.Login().Release()
	if !a.Login().Pending() {
		t.Fatal("login not pending after an aborted attempt")
	}
}

func queryReturning(info *delegator.UsageInfo, err error) delegator.UsageQuery {
	return func(context.Context, delegator.UsageTarget) (*delegator.UsageInfo, error) { return info, err }
}

// TestPick_TakesAnAccountSignedInOutsideFoci (#3351): an account left
// login-pending by an aborted startup login, then signed in outside foci, is
// picked again once a usage read shows the server accepts its login.
// Before the fix the pending mark cleared only on a completed foci login or
// a user turn on that account, and the pick never put a session there.
func TestPick_TakesAnAccountSignedInOutsideFoci(t *testing.T) {
	f, accts := newPickFixture(t, "host", "personal")
	p := NewPool(memStore{}, accts...)
	f.report("host", map[string]float64{"five_hour": 90})
	personal := f.accts["personal"]
	owe(t, personal)
	if got := p.For("agent/c1"); got != f.accts["host"] {
		t.Fatalf("before the read: new session on %s, want host (personal owes a login)", got.Key())
	}
	q := personal.ConfirmLoginOnUsageRead(queryReturning(signedIn(), nil))
	if _, err := q(context.Background(), delegator.UsageTarget{}); err != nil {
		t.Fatal(err)
	}
	if personal.Login().Pending() {
		t.Fatal("a read with the server's rate-limit windows left the login pending")
	}
	if got := p.For("agent/c2"); got != personal {
		t.Errorf("after the read: new session on %s, want personal (most usage left, login works)", got.Key())
	}
}

// TestConfirmLogin_ReadsThatProveNothing (#3351): a read that does not show
// the server accepted the login leaves it pending. The empty and
// local-only shapes are what Claude Code's get_usage returned, with no
// error, for a folder signed out and one with an invalid token (probed
// 2026-12-13).
func TestConfirmLogin_ReadsThatProveNothing(t *testing.T) {
	cases := map[string]struct {
		info *delegator.UsageInfo
		err  error
	}{
		"error":                     {nil, errors.New("claude exited before responding")},
		"signed out (all null)":     {&delegator.UsageInfo{Backend: "Claude Code"}, nil},
		"invalid token (no limits)": {&delegator.UsageInfo{Backend: "Claude Code", SubscriptionType: "max", RateLimitsAvailable: true}, nil},
		"nil info":                  {nil, nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			_, accts := newPickFixture(t, "a")
			a := accts[0]
			owe(t, a)
			_, _ = a.ConfirmLoginOnUsageRead(queryReturning(c.info, c.err))(context.Background(), delegator.UsageTarget{})
			if !a.Login().Pending() {
				t.Error("the login is no longer pending")
			}
		})
	}
}

// TestConfirmLogin_AuthFailureDuringTheRead (#3351): a 401 refused while the
// read runs (the credential failed meanwhile) keeps the login pending, as
// it does for a user turn (ClearPendingIf).
func TestConfirmLogin_AuthFailureDuringTheRead(t *testing.T) {
	_, accts := newPickFixture(t, "a")
	a := accts[0]
	owe(t, a)
	q := a.ConfirmLoginOnUsageRead(func(context.Context, delegator.UsageTarget) (*delegator.UsageInfo, error) {
		if a.Login().StartAuto() {
			t.Fatal("StartAuto started an attempt while a login was pending")
		}
		return signedIn(), nil
	})
	_, _ = q(context.Background(), delegator.UsageTarget{})
	if !a.Login().Pending() {
		t.Error("cleared although an auth failure was refused during the read")
	}
}

// TestConfirmLogin_AttemptRunning (#3351): while a login attempt runs (its
// link is out, the driver waits for a code) a read does not end it; the
// driver does.
func TestConfirmLogin_AttemptRunning(t *testing.T) {
	_, accts := newPickFixture(t, "a")
	a := accts[0]
	if !a.Login().Start() {
		t.Fatal("could not start the login")
	}
	defer a.Login().Release()
	_, _ = a.ConfirmLoginOnUsageRead(queryReturning(signedIn(), nil))(context.Background(), delegator.UsageTarget{})
	if !a.Login().Pending() || !a.Login().Active() {
		t.Error("a read ended a running login attempt")
	}
}

// TestConfirmLogin_ResumesPausedWork (#3351): clearing runs the gate's
// OnComplete callbacks, so the injections paused while the login was owed
// resume, as after a completed login.
func TestConfirmLogin_ResumesPausedWork(t *testing.T) {
	_, accts := newPickFixture(t, "a")
	a := accts[0]
	owe(t, a)
	ran := 0
	a.Login().OnComplete(func() { ran++ })
	_, _ = a.ConfirmLoginOnUsageRead(queryReturning(signedIn(), nil))(context.Background(), delegator.UsageTarget{})
	if ran != 1 {
		t.Errorf("OnComplete ran %d times, want 1", ran)
	}
}

// TestConfirmLogin_PassesTheReadThrough: the wrapped query returns what the
// query returned, error included.
func TestConfirmLogin_PassesTheReadThrough(t *testing.T) {
	_, accts := newPickFixture(t, "a")
	want, wantErr := signedIn(), errors.New("boom")
	got, err := accts[0].ConfirmLoginOnUsageRead(queryReturning(want, wantErr))(context.Background(), delegator.UsageTarget{})
	if got != want || err != wantErr { //nolint:errorlint // identity is the point
		t.Errorf("got (%v, %v), want (%v, %v)", got, err, want, wantErr)
	}
	if accts[0].ConfirmLoginOnUsageRead(nil) != nil {
		t.Error("a nil query must stay nil (no usage source)")
	}
}
