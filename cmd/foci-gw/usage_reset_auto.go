package main

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/usagelog"
)

// usage_reset_auto.go: the automatic use of a banked usage reset shortly
// before it expires (#3530; Dick 2026-12-25: "default enabled, to
// automatically use usage resets before they expire", "this is an
// account-level feature, not agent-level").
//
// It has a clock of its own. The usage reads (tools.UsageCache) are no clock
// for an expiry: they pause while the spawn reserve is off, and an idle host
// can go hours without one. What an account holds comes from the usage
// history, so nothing is asked of the provider until a reset is due.

const (
	// resetAutoTick is how often the stored resets are looked at, and so also
	// how soon a failed use is tried again.
	resetAutoTick = 5 * time.Minute
	// resetAutoUseTimeout bounds one use, the read after it included.
	resetAutoUseTimeout = 2 * time.Minute
)

// usageResets is the gateway's automatic use of banked resets.
var usageResets = &resetAutoUser{}

// resetAutoUser holds every account whose backend can use a reset.
type resetAutoUser struct {
	before   atomic.Int64 // [usage_reset] auto_use_before, a time.Duration; 0 = off
	mu       sync.Mutex
	accounts []*resetAccount
}

// resetAccount is one account: its stored usage and what a use of one of its
// resets needs. settled and failed are the reset ids that need no other try,
// and those whose failure the user was told of; only check touches them.
type resetAccount struct {
	name    string // the plan's name in a notice
	hist    *usagelog.Binding
	use     func(ctx context.Context, id string) (delegator.ResetOutcome, *delegator.UsageInfo, error)
	lift    func() // lifts foci's own hold and gates, on every agent of the account
	changed func() // new figures are stored
	notify  func(text string)
	settled map[string]bool
	failed  map[string]bool
}

// configure sets the lead time from cfg, at startup and on a live edit.
func (u *resetAutoUser) configure(cfg *config.Config) {
	before := config.DefaultUsageResetAutoUse
	if v := config.DerefStr(cfg.UsageReset.AutoUseBefore); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			// Load validation rejects a bad duration first; keep the default.
			mainLog.Warnf("usage reset: auto_use_before %q: %v (using %s)", v, err, before)
		} else {
			before = max(d, 0)
		}
	}
	u.before.Store(int64(before))
}

func (u *resetAutoUser) autoBefore() time.Duration { return time.Duration(u.before.Load()) }

// register adds a's account. Every agent on an account registers it, and all
// of them mean the same resets, so the first registration serves.
func (u *resetAutoUser) register(a *resetAccount) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, have := range u.accounts {
		if have.hist.Account == a.hist.Account {
			return
		}
	}
	a.settled, a.failed = map[string]bool{}, map[string]bool{}
	u.accounts = append(u.accounts, a)
}

// run looks at every account's resets once per resetAutoTick until ctx ends.
func (u *resetAutoUser) run(ctx context.Context) {
	t := time.NewTicker(resetAutoTick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			u.check(ctx)
		}
	}
}

func (u *resetAutoUser) check(ctx context.Context) {
	before := u.autoBefore()
	if before <= 0 {
		return
	}
	u.mu.Lock()
	accounts := append([]*resetAccount(nil), u.accounts...)
	u.mu.Unlock()
	for _, a := range accounts {
		a.check(ctx, before)
	}
}

// check uses the account's soonest reset that expires within before. It uses
// at most one: a second one due finds the limits just refilled, and waits for
// a later check, by when there may be some use to refill.
func (a *resetAccount) check(ctx context.Context, before time.Duration) {
	cur, now, err := a.hist.Current()
	if err != nil {
		mainLog.Warnf("usage reset: read the banked %s resets: %v", a.name, err)
		return
	}
	for _, c := range cur.Resets.Credits {
		if c.ID == "" || c.ExpiresAt.IsZero() || a.settled[c.ID] || c.ExpiresAt.Sub(now) > before {
			continue
		}
		a.useOne(ctx, c, cur)
		return
	}
}

func (a *resetAccount) useOne(ctx context.Context, c delegator.UsageReset, cur usagelog.Current) {
	ctx, cancel := context.WithTimeout(ctx, resetAutoUseTimeout)
	defer cancel()
	outcome, info, err := a.use(ctx, c.ID)
	if err != nil {
		mainLog.Warnf("usage reset: use the %s reset that expires %s: %v (tried again until then)", a.name, resetTime(c.ExpiresAt), err)
		if !a.failed[c.ID] {
			a.failed[c.ID] = true
			a.notify(fmt.Sprintf("⚠️ foci could not use the banked %s usage reset that expires %s: %v. It tries again until then. To use it yourself: /usage_reset", a.name, resetTime(c.ExpiresAt), err))
		}
		return
	}
	mainLog.Infof("usage reset: automatic use of the %s reset that expires %s: %s", a.name, resetTime(c.ExpiresAt), outcome)
	if info != nil {
		a.hist.RecordRead(info, delegator.UsageSourceScheduled)
		a.changed()
	}
	switch outcome {
	case delegator.ResetNotNeeded:
		// Not used, so it stays: there may be something to refill later.
	case delegator.ResetNone:
		a.settled[c.ID] = true // used elsewhere, or withdrawn
	case delegator.ResetDone, delegator.ResetRepeated:
		// Repeated is this use too: the reply to an earlier try was lost. A
		// reset used by hand has already left the stored ones.
		a.settled[c.ID] = true
		a.lift()
		a.notify(fmt.Sprintf("🎟️ foci used the banked %s usage reset that was to expire %s. The plan's limits are refilled%s.", a.name, resetTime(c.ExpiresAt), usedBefore(cur)))
	}
}

// usedBefore says how full the windows of cur were, e.g. " (7d was 71% used)";
// "" with no figure.
func usedBefore(cur usagelog.Current) string {
	var parts []string
	for _, w := range cur.Windows {
		if w.Length > 0 && w.HasPercent {
			parts = append(parts, fmt.Sprintf("%s was %.0f%% used", delegator.UsageWindowLabel(w.Window), w.Percent))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}
