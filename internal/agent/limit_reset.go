package agent

import (
	"fmt"
	"foci/internal/account"
	"strings"
	"time"

	"foci/internal/delegator"
	"foci/internal/usagehold"
)

// The forced lift of the usage gates (#3043, Dick 2026-11-11: "/limit_reset
// cmd, force removes the gate. Also /usage to unblock IFF it finds available
// usage. Both ccstream only"; extended to codex, Dick 2026-12-06: "Please
// extend to codex", #3379).
//
// Two gates can keep a Claude Code or codex agent's work from running after the
// operator resets the account's limit:
//   - the agent's endpoint rate-limit gate (ratelimit_gate.go), closed by a
//     rejected rate_limit_event or a synthetic limit result; and
//   - the account-wide usage hold (usage_hold.go, internal/usagehold).
//
// Both clear only on their own clock or on a new event, and in a usage STOP
// nothing runs that could bring one. ResetLimits clears both, in memory and
// in the stored state, so the work runs again without a restart and a
// restart does not bring the gate back. The hold is account-wide: clearing it
// from one agent lifts it for every agent on the account.
//
// A third thing outlives the reset (#3044): a turn whose backend is asleep in
// its own rate-limit retry (CC's api_retry, up to hours; codex reports none,
// so for codex Woken stays 0). The reset reaches
// every agent on the account (usagehold.Registry.SubscribeReset), and each
// opens its own gates and interrupts its sleeping turns, which resume with
// the hidden resume line.

// LimitReset reports what ResetLimits cleared.
type LimitReset struct {
	// GateUntil is the deadline the endpoint gate had (zero: it was open).
	GateUntil time.Time
	// HoldFrom is the usage-hold phase before the reset (Open: none).
	HoldFrom usagehold.Phase
	// HoldLiftAt is when that hold would have lifted on its own.
	HoldLiftAt time.Time
	// Woken counts this agent's turns that were asleep in a rate-limit retry
	// and were interrupted to resume (#3044).
	Woken int
}

// Cleared reports whether the reset lifted anything.
func (r LimitReset) Cleared() bool {
	return !r.GateUntil.IsZero() || r.HoldFrom != usagehold.Open || r.Woken > 0
}

// Summary is one chat line naming what the reset lifted.
func (r LimitReset) Summary() string {
	var parts []string
	if r.HoldFrom != usagehold.Open {
		parts = append(parts, fmt.Sprintf("the account's usage %s (was until %s)", r.HoldFrom, formatLift(r.HoldLiftAt)))
	}
	if !r.GateUntil.IsZero() {
		parts = append(parts, fmt.Sprintf("this agent's rate-limit gate (was until %s)", formatLift(r.GateUntil)))
	}
	woken := ""
	if r.Woken > 0 {
		woken = fmt.Sprintf(" Resumed %d turn(s) that were waiting in a rate-limit retry.", r.Woken)
	}
	if len(parts) == 0 {
		if woken != "" {
			return strings.TrimSpace(woken)
		}
		return "Nothing was blocked: no rate-limit gate or usage hold was in force."
	}
	return "Lifted " + strings.Join(parts, " and ") + ". Waiting work runs now." + woken
}

// ResetLimits force-opens the rate-limit gates of sessionKey's account on
// this agent and clears that account's usage hold, in memory and in the stored state. Held input and
// paused work proceed as at a natural lift: the hold's subscribers see the
// change to Open (usageHoldChanged wakes the inboxes, releaseUsageHeld runs
// the held input), and the next periodic tick replays the gate's queued work
// (DrainRateLimitQueue). A turn asleep in a rate-limit retry is interrupted
// and resumed (#3044, wakeRateLimitRetries). The clear reaches every agent on
// the account (onAccountLimitReset): each opens its own gates of the account
// and wakes its own sleeping turns on it. why is logged.
func (a *Agent) ResetLimits(sessionKey, why string) LimitReset {
	var res LimitReset
	acct := a.AccountFor(sessionKey)
	if acct != nil {
		before := acct.Hold()
		// The other agents on the account react through their reset
		// subscription; this one does its part below, for the report.
		a.usageHold.resetting.Store(true)
		from, _ := acct.ClearHold()
		a.usageHold.resetting.Store(false)
		res.HoldFrom = from
		res.HoldLiftAt = before.LiftAt
	}
	res.GateUntil, res.Woken = a.applyLimitReset(acct)

	gate := "open"
	if !res.GateUntil.IsZero() {
		gate = "closed until " + res.GateUntil.Format(time.RFC3339)
	}
	a.logger().Infof("limit reset (%s): rate-limit gate was %s, usage hold was %s, %d turn(s) woken from a rate-limit retry", why, gate, res.HoldFrom, res.Woken)
	return res
}

// onAccountLimitReset is the agent's reset subscription: another agent's
// ResetLimits cleared acct (the account's limit was reset), so this one opens
// its gates of acct and wakes its sleeping turns on it too.
func (a *Agent) onAccountLimitReset(acct *account.Account) {
	if a.usageHold.resetting.Load() {
		return
	}
	until, woken := a.applyLimitReset(acct)
	if !until.IsZero() || woken > 0 {
		a.logger().Infof("limit reset on the account: rate-limit gate opened (was until %s), %d turn(s) woken from a rate-limit retry", formatLift(until), woken)
	}
}

// applyLimitReset is one agent's part of a limit reset of acct (nil: the
// limits of an agent with no account): open every gate of acct (returning
// the latest deadline it had) and wake the turns on acct asleep in a
// rate-limit retry (returning how many).
func (a *Agent) applyLimitReset(acct *account.Account) (gateUntil time.Time, woken int) {
	// The gates: the default endpoint's (restored from its stored deadline if
	// this process has not built it yet) and every gate of acct built so far.
	a.rateLimitGate(a.defaultEndpoint(), acct)
	a.rateLimitGatesMu.RLock()
	gates := make(map[rateLimitGateKey]*RateLimitGate, len(a.rateLimitGates))
	for key, g := range a.rateLimitGates {
		if key.account == acct.Key() {
			gates[key] = g
		}
	}
	a.rateLimitGatesMu.RUnlock()
	for ep, g := range gates {
		if limited, until := g.IsLimited(); limited && until.After(gateUntil) {
			gateUntil = until
		}
		g.Open()
		// Delete the stored deadline whether or not this process saw it
		// closed: a past deadline left in the store is harmless, a live one
		// would close the gate again at the next start.
		a.persistRateLimitDeadline(ep, time.Time{})
	}
	if a.DelegatedManager != nil {
		a.DelegatedManager.notifyLimitReset()
	}
	return gateUntil, a.wakeRateLimitRetries(acct)
}

// notifyLimitReset tells every live backend that keeps state about a limit
// it reported (delegator.LimitResetAcceptor; codex) that the host force-lifted
// the limit, so a limit that still holds is reported again (#3379).
func (m *DelegatedManager) notifyLimitReset() {
	m.mu.Lock()
	var accept []delegator.LimitResetAcceptor
	for _, mb := range m.backends {
		if la, ok := delegator.As[delegator.LimitResetAcceptor](mb.be); ok {
			accept = append(accept, la)
		}
	}
	m.mu.Unlock()
	for _, la := range accept {
		la.LimitReset()
	}
}

// wakeRateLimitRetries interrupts every turn asleep in a rate-limit retry and
// resumes it with the hidden resume line, the way a hold start interrupts a
// turn (#3044, Dick 2026-11-11: "Stop only turns that are sleeping in a
// rate-limit retry, then send the hidden resume line"). The backend's own
// retry does not see foci's reset: CC slept ~2h in one on 2026-11-11.
func (a *Agent) wakeRateLimitRetries(acct *account.Account) int {
	sleeping := a.rateLimitRetrySessions()
	if len(sleeping) == 0 {
		return 0
	}
	return a.interruptTurns(func(key string) bool { return sleeping[key] && a.AccountFor(key) == acct }, true)
}

// noteBackendRetry records a retry the backend reports on sk (OnAPIRetry):
// a rate-limit one (category rate_limit or status 429) marks sk asleep until
// its delay ends; any other replaces the mark.
func (a *Agent) noteBackendRetry(sk string, r delegator.APIRetry) {
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	a.noteLastAPIRetryLocked(sk, r, time.Now())
	if r.Category != "rate_limit" && r.Status != 429 {
		delete(a.rateLimitRetry, sk)
		return
	}
	if a.rateLimitRetry == nil {
		a.rateLimitRetry = map[string]time.Time{}
	}
	a.rateLimitRetry[sk] = time.Now().Add(r.Delay)
}

// noteBackendProgress clears sk's retry mark: the backend produced output, so
// it is no longer asleep.
func (a *Agent) noteBackendProgress(sk string) {
	a.inFlightMu.Lock()
	if len(a.rateLimitRetry) > 0 {
		delete(a.rateLimitRetry, sk)
	}
	if len(a.lastAPIRetry) > 0 {
		delete(a.lastAPIRetry, sk)
	}
	a.inFlightMu.Unlock()
}

// InRateLimitRetry reports whether sk's turn is asleep in a rate-limit retry
// now: its backend's last report was a rate-limit retry whose delay has not
// ended, with no output since and the turn still running.
func (a *Agent) InRateLimitRetry(sk string) bool {
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	until, ok := a.rateLimitRetry[sk]
	return ok && time.Now().Before(until)
}

// rateLimitRetrySessions are the sessions InRateLimitRetry reports now.
func (a *Agent) rateLimitRetrySessions() map[string]bool {
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	now := time.Now()
	out := map[string]bool{}
	for sk, until := range a.rateLimitRetry {
		if now.Before(until) {
			out[sk] = true
		}
	}
	return out
}

// UsageAvailable reports whether a usage read of sessionKey's account shows
// usage available: the read carries rate-limit windows, and each one it
// reports is under the usage-hold threshold (so none is reached).
func (a *Agent) UsageAvailable(sessionKey string, info *delegator.UsageInfo) bool {
	return info.Available(a.AccountFor(sessionKey).HoldSettings().ThresholdPercent())
}
