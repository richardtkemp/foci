package main

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"foci/internal/config"
	"foci/internal/delegator"
)

// autoResetRig is one account with stored resets and a scripted provider.
type autoResetRig struct {
	now     time.Time
	u       *resetAutoUser
	a       *resetAccount
	outcome delegator.ResetOutcome
	err     error
	info    *delegator.UsageInfo
	used    []string
	lifted  int
	notes   []string
}

func newAutoResetRig(t *testing.T, resets ...delegator.UsageReset) *autoResetRig {
	t.Helper()
	r := &autoResetRig{now: time.Unix(1_800_000_000, 0), u: &resetAutoUser{}, outcome: delegator.ResetDone}
	h := resetHistory(t, &r.now)
	used := 71.0
	h.Record(delegator.UsageReport{
		Source:  "x",
		Windows: []delegator.UsageReportWindow{{Window: "codex/7d", Length: 7 * 24 * time.Hour, Used: &used, UsedUnit: delegator.UsageUnitPercent, ResetsAt: r.now.Add(90 * time.Hour)}},
		Resets:  &delegator.UsageResets{Available: len(resets), Credits: resets},
	})
	r.a = &resetAccount{
		name: "Codex", hist: h,
		use: func(_ context.Context, id string) (delegator.ResetOutcome, *delegator.UsageInfo, error) {
			r.used = append(r.used, id)
			return r.outcome, r.info, r.err
		},
		lift:    func() { r.lifted++ },
		changed: func() {},
		notify:  func(s string) { r.notes = append(r.notes, s) },
	}
	r.u.register(r.a)
	r.u.configure(&config.Config{})
	return r
}

func at(id string, now time.Time, left time.Duration) delegator.UsageReset {
	return delegator.UsageReset{ID: id, ExpiresAt: now.Add(left)}
}

var rigStart = time.Unix(1_800_000_000, 0)

// TestAutoReset_UsedOnceNearExpiry: with no setting, a reset is used within 2
// hours of its expiry and not before, once for the account however many
// agents share it, foci's hold is lifted and the user is told.
func TestAutoReset_UsedOnceNearExpiry(t *testing.T) {
	r := newAutoResetRig(t, at("late", rigStart, 50*time.Hour), at("soon", rigStart, 3*time.Hour), delegator.UsageReset{ID: "never"})
	second := *r.a
	r.u.register(&second)
	ctx := context.Background()
	r.u.check(ctx)
	if len(r.used) != 0 {
		t.Fatalf("3h before the expiry: used %v", r.used)
	}
	r.now = r.now.Add(61 * time.Minute)
	r.u.check(ctx)
	r.u.check(ctx) // the read after the use failed, so the store still lists it
	if len(r.used) != 1 || r.used[0] != "soon" || r.lifted != 1 {
		t.Fatalf("used %v, lifted %d; want soon once, lifted once", r.used, r.lifted)
	}
	if len(r.notes) != 1 || !strings.Contains(r.notes[0], "used the banked Codex usage reset") || !strings.Contains(r.notes[0], "7d was 71% used") {
		t.Fatalf("notes = %q", r.notes)
	}
}

// TestAutoReset_Off: "0" uses nothing, and takes effect live.
func TestAutoReset_Off(t *testing.T) {
	r := newAutoResetRig(t, at("a", rigStart, time.Hour))
	off := "0"
	r.u.configure(&config.Config{UsageReset: config.UsageResetConfig{AutoUseBefore: &off}})
	r.u.check(context.Background())
	if len(r.used) != 0 {
		t.Fatalf("off: used %v", r.used)
	}
}

// TestAutoReset_RetriesUntilDone: an error is reported once and tried again;
// a reply that was lost comes back as "already redeemed", which is this use.
func TestAutoReset_RetriesUntilDone(t *testing.T) {
	r := newAutoResetRig(t, at("a", rigStart, time.Hour))
	ctx := context.Background()
	r.err = errors.New("timed out")
	r.u.check(ctx)
	r.u.check(ctx)
	if len(r.used) != 2 || len(r.notes) != 1 || !strings.Contains(r.notes[0], "timed out") || r.lifted != 0 {
		t.Fatalf("used %v, notes %q, lifted %d; want two tries, one notice", r.used, r.notes, r.lifted)
	}
	r.err, r.outcome = nil, delegator.ResetRepeated
	r.u.check(ctx)
	r.u.check(ctx)
	if len(r.used) != 3 || len(r.notes) != 2 || r.lifted != 1 {
		t.Fatalf("used %v, notes %q, lifted %d; want one more try, settled", r.used, r.notes, r.lifted)
	}
}

// TestAutoReset_NothingToReset: a reset the provider did not use is tried
// again silently; one the account no longer has is not. A new read's resets
// replace the stored ones.
func TestAutoReset_NothingToReset(t *testing.T) {
	r := newAutoResetRig(t, at("a", rigStart, time.Hour))
	ctx := context.Background()
	r.outcome = delegator.ResetNotNeeded
	r.u.check(ctx)
	r.u.check(ctx)
	r.outcome = delegator.ResetNone
	r.u.check(ctx)
	r.u.check(ctx)
	if len(r.used) != 3 || len(r.notes) != 0 || r.lifted != 0 {
		t.Fatalf("used %v, notes %q, lifted %d; want three tries, no notice, no lift", r.used, r.notes, r.lifted)
	}
}

// TestAutoReset_OnePerCheck: two resets due together are not both spent on
// the same use; an expired one is never tried.
func TestAutoReset_OnePerCheck(t *testing.T) {
	r := newAutoResetRig(t, at("gone", rigStart, time.Minute), at("a", rigStart, time.Hour), at("b", rigStart, 90*time.Minute))
	r.now = r.now.Add(2 * time.Minute)
	r.u.check(context.Background())
	if len(r.used) != 1 || r.used[0] != "a" {
		t.Fatalf("used %v, want a only", r.used)
	}
}

// TestDueResetWarnings_AutoUse: the warning says when foci uses the reset.
func TestDueResetWarnings_AutoUse(t *testing.T) {
	r := newAutoResetRig(t, at("a", rigStart, 40*time.Hour), at("b", rigStart, time.Hour))
	n := dueResetWarnings(r.a.hist, "Codex", 48*time.Hour, 2*time.Hour)
	if len(n) != 2 || !strings.Contains(n[0], "automatically before then") ||
		!strings.Contains(n[1], "automatically at "+resetTime(rigStart.Add(38*time.Hour))) {
		t.Fatalf("warnings = %q", n)
	}
}

// TestAutoReset_CountOnlyReport: the newest report before the expiry gives
// only the count, as codex's did on 2026-12-26; the reset is still used.
func TestAutoReset_CountOnlyReport(t *testing.T) {
	r := newAutoResetRig(t, at("a", rigStart, time.Hour))
	r.now = r.now.Add(time.Minute)
	r.a.hist.Record(delegator.UsageReport{Source: "x", Resets: &delegator.UsageResets{Available: 1}})
	r.u.check(context.Background())
	if len(r.used) != 1 || r.used[0] != "a" {
		t.Fatalf("used %v, want a", r.used)
	}
}
