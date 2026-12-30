package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"foci/internal/config"
	"foci/internal/session"
)

// What sudo (aisudo) prints for each ending, after its note that it waits.
const (
	sudoWaits      = "sudo: waiting for a human\n"
	sudoDenied     = sudoWaits + "\x1b[31msudo: request denied by user\x1b[0m\n"
	sudoTimedOut   = sudoWaits + "\x1b[33msudo: request timed out (no response within approval window)\x1b[0m\n"
	sudoUnanswered = sudoWaits + "\x1b[33msudo: request ended without an answer (nobody approved or refused it)\x1b[0m\n"
	sudoNoService  = "sudo: failed to connect to daemon at /x: refused\n"
)

// renewals drives a chromeCopy whose sudo says what the test tells it to.
type renewals struct {
	*chromeCopy
	t       *testing.T
	ctx     context.Context
	stop    context.CancelFunc
	present bool
	version string
	answer  chan string // what sudo prints; "" is a renewal that worked
}

func newRenewals(t *testing.T, idx *session.SessionIndex) *renewals {
	r := &renewals{t: t, present: true, version: "2.0", answer: make(chan string)}
	r.ctx, r.stop = context.WithCancel(t.Context())
	r.chromeCopy = &chromeCopy{
		state:   idx,
		present: func() bool { return r.present },
		due:     func(context.Context) (string, error) { return r.version, nil },
		renew: func(_ context.Context, v string) (string, error) {
			if out := <-r.answer; out != "" {
				return renewalResult(out, errors.New("exit status 1"))
			}
			return "renewed", nil
		},
	}
	return r
}

// check looks once, and says whether a request is open after that.
func (r *renewals) check(what string, wantOpen bool) {
	r.t.Helper()
	r.chromeCopy.check(r.ctx)
	if got := r.open.Load(); got != wantOpen {
		r.t.Fatalf("%s: a request is open: %v, want %v", what, got, wantOpen)
	}
}

// ends lets the open request end, with what sudo prints.
func (r *renewals) ends(out string) {
	r.t.Helper()
	r.answer <- out
	for deadline := time.Now().Add(10 * time.Second); r.open.Load(); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			r.t.Fatal("the request did not end")
		}
	}
}

// away has the user leave and come back.
func (r *renewals) away() {
	r.t.Helper()
	open := r.open.Load()
	r.present = false
	r.check("nobody there", open)
	r.check("still nobody there", open)
	r.present = true
}

func chromeCopyState(t *testing.T) *session.SessionIndex {
	t.Helper()
	idx, err := session.NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	return idx
}

// A refusal ends the asking for that version, over a restart too.
func TestChromeCopyRefusalEndsTheAsking(t *testing.T) {
	idx := chromeCopyState(t)
	r := newRenewals(t, idx)
	r.present = false
	r.check("nobody there", false)
	r.present = true
	r.check("the user is there", true)
	r.ends(sudoDenied)
	r.check("refused", false)
	r.away()
	r.check("back after a refusal", false)

	r = newRenewals(t, idx)
	r.check("refused, and foci restarted", false)
	r.version = "3.0"
	r.check("the next version", true)
	r.ends("")
	r.version = ""
	r.away()
	r.check("nothing due", false)
}

// Any other ending is no answer: foci asks again, but only once each time the
// user is around.
func TestChromeCopyAsksAgainWithoutAnAnswer(t *testing.T) {
	for name, out := range map[string]string{
		"expired":                      sudoTimedOut,
		"dismissed":                    sudoUnanswered,
		"sudo not running":             sudoNoService,
		"approved, but the copy fails": sudoWaits + "Chrome cannot be copied as Google signed it\n",
	} {
		t.Run(name, func(t *testing.T) {
			r := newRenewals(t, chromeCopyState(t))
			for range 2 {
				r.check("the user is there", true)
				r.ends(out)
				r.check("the user is still there", false)
				r.away()
			}
			// They leave with the request open, and it ends after they are back.
			r.check("asked once more", true)
			r.away()
			r.check("back, and it is still open", true)
			r.ends(out)
			r.check("ended since", true)
			r.ends(sudoDenied)
		})
	}
}

// foci stops with a request open. Even a sudo that calls that a refusal (aisudo
// before #3597 did) must not end the asking.
func TestChromeCopyAsksAgainAfterARestart(t *testing.T) {
	idx := chromeCopyState(t)
	r := newRenewals(t, idx)
	r.check("the user is there", true)
	r.stop()
	r.ends(sudoDenied)

	r = newRenewals(t, idx)
	r.present = false
	r.check("nobody there after the restart", false)
	r.present = true
	r.check("the user is back", true)
	r.ends("")
}

// Only sudo's own last words are a refusal, not a script that says the same or
// a renewal that worked.
func TestRenewalResult(t *testing.T) {
	failed := errors.New("exit status 1")
	for _, tc := range []struct {
		out     string
		err     error
		refused bool
	}{
		{sudoDenied, failed, true},
		{sudoDenied, nil, false},
		{sudoDenied + "more\n", failed, false},
		{"request denied by user\n", failed, false},
		{sudoTimedOut, failed, false},
		{sudoUnanswered, failed, false},
		{"", failed, false},
	} {
		if _, err := renewalResult(tc.out, tc.err); errors.Is(err, errRefused) != tc.refused {
			t.Errorf("%q, %v: refused = %v, want %v", tc.out, tc.err, !tc.refused, tc.refused)
		}
	}
}

// Without root's gateway nothing is started, and no state is looked at.
func TestChromeCopyOffWithoutTheProtectedGateway(t *testing.T) {
	startChromeCopy(t.Context(), &config.Config{}, nil)
}
