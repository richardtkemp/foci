package periodic

import (
	"context"
	"fmt"
	"time"

	"foci/internal/session"
	"foci/internal/usagehold"
)

// The usage hold, scheduler side (#2491 requirements 8 and 9, stage d).
//
// At a hold start (the account goes from open to HOLD) UsageHoldStarted
// reflects and then compacts each session that is worth it: warm (used
// within its cache TTL), with longer until the lift than its TTL (else the
// cache outlives the hold and compacting buys nothing), and with its context
// more than half way to its compaction trigger. The candidates are the chats
// quiet-hours compaction considers (the default session and the open app
// chats) plus the sessions the hold paused (spawns, background-work
// branches). The reflection and the compaction carry the hold's permit
// (usagehold.WithPermit), the only periodic work that runs in a hold.
//
// During a hold, keepalive also warms the sessions the hold paused, in their
// warm window, without max_user_idle: nobody "uses" a paused spawn.

// usageHoldPausedReporter is the optional BackgroundAgent side of the hold:
// the sessions it paused, by kind ("spawn", "background").
type usageHoldPausedReporter interface {
	UsageHoldPaused() map[string]string
}

// holdCompactionFraction is how far to its compaction trigger a session's
// context must be for the hold to compact it (Dick 2026-11-02: "only ... when
// >50% of the way to the compaction-trigger context level").
const holdCompactionFraction = 0.5

// turnIdleWaiter is the optional BackgroundAgent side that tells when a
// session's turn has really ended (the agent's in-flight signal).
type turnIdleWaiter interface {
	WaitTurnIdle(ctx context.Context, sessionKey string) bool
}

// defaultHoldIdleTimeout bounds the wait for a target's interrupted turn to
// end before the hold compacts it. An interrupted turn ends within seconds;
// one that does not is stuck, and the compaction's own guard then refuses.
const defaultHoldIdleTimeout = 2 * time.Minute

// UsageHoldStarted runs the reflection and compaction of a hold start in the
// background. liftAt is when the hold lifts (zero: unknown, so nothing is
// compacted); onAccount reports whether a session is on the held account
// (#3186): only those are candidates.
func (r *Runner) UsageHoldStarted(liftAt time.Time, onAccount func(sessionKey string) bool) {
	if r == nil || r.agent == nil {
		return
	}
	go r.holdCompaction(context.Background(), liftAt, onAccount)
}

// holdCompaction is UsageHoldStarted's body. The candidates are fixed at the
// hold start (the interrupt has already recorded the paused sessions). Each is
// judged only once its interrupted turn has really ended and its context
// window is known (#3143 S1): a turn's end is when foci learns the window
// Claude Code reports, and judged before it the fill was measured against the
// model's catalogue window (1M where the account's is 600k), so a session over
// half its real trigger was skipped. A target is then reflected and compacted.
func (r *Runner) holdCompaction(ctx context.Context, liftAt time.Time, onAccount func(string) bool) {
	pctx := usagehold.WithPermit(ctx)
	keys, paused := r.holdCompactionCandidateKeys(liftAt, onAccount)
	for _, sk := range keys {
		r.waitHoldTargetIdle(ctx, sk)
		r.learnContextLimit(ctx, sk)
		if skip := r.holdCompactionSkip(sk, paused[sk], liftAt, time.Now()); skip != "" {
			r.log.Debugf("usage hold compaction: skip %s: %s", sk, skip)
			continue
		}
		r.log.Infof("usage hold: reflecting and compacting %s before the hold (lifts %s)", sk, liftAt.Format(time.RFC3339))
		r.reflectSession(pctx, sk)
		if err := r.agent.QuietCompact(pctx, sk); err != nil {
			r.log.Warnf("usage hold: compaction of %s: %v", sk, err)
		}
	}
}

// contextLimitLearner is the optional BackgroundAgent side that learns a
// session's real context window from its live backend when foci does not
// know it yet (#3143 S1).
type contextLimitLearner interface {
	LearnContextLimit(ctx context.Context, sessionKey string)
}

// learnContextLimit asks the agent to learn sk's context window, when it can.
func (r *Runner) learnContextLimit(ctx context.Context, sk string) {
	if l, ok := r.agent.(contextLimitLearner); ok {
		l.LearnContextLimit(ctx, sk)
	}
}

// waitHoldTargetIdle waits for sk's turn to end (the in-flight signal), up to
// holdIdleTimeout; on the timeout it warns and goes on (QuietCompact then
// re-checks its guards).
func (r *Runner) waitHoldTargetIdle(ctx context.Context, sk string) {
	w, ok := r.agent.(turnIdleWaiter)
	if !ok {
		return
	}
	timeout := r.holdIdleTimeout
	if timeout <= 0 {
		timeout = defaultHoldIdleTimeout
	}
	wctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if !w.WaitTurnIdle(wctx, sk) {
		r.log.Warnf("usage hold: the turn on %s did not end within %s — compacting anyway (the guard re-checks)", sk, timeout)
	}
}

// holdCompactionCandidates are the chats quiet-hours compaction considers
// plus the sessions the hold paused, deduplicated.
func (r *Runner) holdCompactionCandidates() (chats []string, paused map[string]bool) {
	chats = r.quietCandidates()
	paused = map[string]bool{}
	if rep, ok := r.agent.(usageHoldPausedReporter); ok {
		for sk := range rep.UsageHoldPaused() {
			paused[sk] = true
		}
	}
	return chats, paused
}

// holdCompactionCandidateKeys are the sessions on the held account
// (onAccount) a hold that lifts at liftAt considers compacting (worked
// example A; holdCompactionSkip judges each), and which of them it paused.
// None when the lift time is unknown.
func (r *Runner) holdCompactionCandidateKeys(liftAt time.Time, onAccount func(string) bool) (keys []string, paused map[string]bool) {
	if liftAt.IsZero() {
		r.log.Infof("usage hold: no lift time known — no compaction at the hold")
		return nil, nil
	}
	chats, paused := r.holdCompactionCandidates()
	seen := map[string]bool{}
	for _, sk := range chats {
		if !seen[sk] && onAccount(sk) {
			keys = append(keys, sk)
		}
		seen[sk] = true
	}
	for sk := range paused {
		if !seen[sk] && onAccount(sk) {
			keys = append(keys, sk)
		}
		seen[sk] = true
	}
	return keys, paused
}

// holdCompactionSkip is why the hold does not compact sk, or "" when it does.
// A paused spawn's no_compact is foci's own (spawn branches made before #3316
// carry it) and does not stop this one; a chat's is the owner's and does.
func (r *Runner) holdCompactionSkip(sk string, paused bool, liftAt, now time.Time) string {
	if !paused && r.sessionIndex != nil {
		if v, err := r.sessionIndex.GetSessionMetadata(sk, session.MetaKeyNoCompact); err == nil && v == "true" {
			return "no_compact set"
		}
	}
	if !r.cacheProvablyWarm(sk, now) {
		return "cache not warm"
	}
	ttl := r.ttlFor(sk)
	if until := liftAt.Sub(now); until <= ttl {
		return fmt.Sprintf("lifts in %s, within the cache TTL %s", until.Round(time.Minute), ttl)
	}
	fill, limit := r.agent.ContextUsage(sk)
	if limit <= 0 || fill <= 0 {
		return "unknown context fill or trigger"
	}
	if frac := float64(fill) / float64(limit); frac <= holdCompactionFraction {
		return fmt.Sprintf("context %d%% of the compaction trigger, not over %d%%", int(frac*100), int(holdCompactionFraction*100))
	}
	return ""
}

// holdPausedKeepaliveTargets are the sessions the hold paused that keepalive
// warms now (requirement 9): during a hold only, in their warm window,
// without max_user_idle. Outside a hold the agent reports none paused.
func (r *Runner) holdPausedKeepaliveTargets(interval time.Duration, now time.Time, have map[string]bool) []string {
	rep, ok := r.agent.(usageHoldPausedReporter)
	if !ok {
		return nil
	}
	var out []string
	for sk := range rep.UsageHoldPaused() {
		if have[sk] || r.keepaliveRunningFor(sk) || r.keepaliveOff(sk) || r.keepaliveStopped(sk) {
			continue
		}
		if skip := r.checkKeepaliveRateLimit(sk); skip != "" {
			continue // a stop: keepalives stop too
		}
		touchAge, ok := r.lastCacheTouchAge(sk, now)
		if !ok || !keepaliveWarmWindow(touchAge, interval, r.ttlFor(sk)) {
			continue
		}
		if r.warmAttemptWait(sk, interval, now) > 0 {
			continue // tried within interval (#2509)
		}
		if r.parentTurnInFlight(sk) {
			continue
		}
		out = append(out, sk)
	}
	return out
}
