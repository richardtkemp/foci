package periodic

import (
	"context"
	"time"

	"foci/internal/delegator"
)

// fakeBackgroundAgent is a configurable test double for BackgroundAgent. Its
// fields mirror the closures the Runner formerly took directly, so tests inject
// per-gate behaviour exactly as before — just nested under `agent:` in the
// Runner literal. Unset fields use benign defaults that reproduce the old
// nil-closure degradation (Branch=false, CanFire=allowed, SessionKey="", etc.).
type fakeBackgroundAgent struct {
	branchFn    func(branchType, parentKey, promptText string, noCompact bool) bool
	branchCtxFn func(ctx context.Context, branchType, parentKey, promptText string, noCompact bool) bool
	// keepaliveRateLimitedFn: nil = the same answer as RateLimited.
	keepaliveRateLimitedFn func(sessionKey string) (bool, string)
	hasActiveWorkFn        func() int
	isTurnInFlightFn       func(parentBase string) bool
	forksBackend           bool // BranchForksBackend's answer for every branch type
	sessionKeyFn           func() string
	canFireFn              func(ctx context.Context, sessionKey string) (bool, string)
	rateLimitedFn          func(sessionKey string) (bool, string)
	runBatchFn             func(ctx context.Context, req delegator.BatchRequest) (string, error)
	resetFn                func(ctx context.Context, sessionKey string) error
	cleanupFn              func(ctx context.Context, retentionDays int) int
	lastTurnEndFn          func(sessionKey string) time.Time
	lastAPIRetryFn         func(sessionKey string, since time.Time) (delegator.APIRetry, bool)
	contextUsageFn         func(sessionKey string) (fill, limit int)
	quietBlockedFn         func(sessionKey string) string
	quietCompactFn         func(ctx context.Context, sessionKey string) error
}

func (f *fakeBackgroundAgent) Branch(ctx context.Context, branchType, parentKey, promptText string, noCompact bool) bool {
	if f.branchCtxFn != nil {
		return f.branchCtxFn(ctx, branchType, parentKey, promptText, noCompact)
	}
	if f.branchFn != nil {
		return f.branchFn(branchType, parentKey, promptText, noCompact)
	}
	return false
}

func (f *fakeBackgroundAgent) KeepaliveRateLimited(sessionKey string) (bool, string) {
	if f.keepaliveRateLimitedFn != nil {
		return f.keepaliveRateLimitedFn(sessionKey)
	}
	return f.RateLimited(sessionKey)
}

func (f *fakeBackgroundAgent) HasActiveWork() int {
	if f.hasActiveWorkFn != nil {
		return f.hasActiveWorkFn()
	}
	return 0
}

func (f *fakeBackgroundAgent) DrainRateLimitQueue(context.Context) {}

func (f *fakeBackgroundAgent) IsTurnInFlight(parentBase string) bool {
	if f.isTurnInFlightFn != nil {
		return f.isTurnInFlightFn(parentBase)
	}
	return false
}

func (f *fakeBackgroundAgent) BranchForksBackend(string) bool { return f.forksBackend }

func (f *fakeBackgroundAgent) SessionKey() string {
	if f.sessionKeyFn != nil {
		return f.sessionKeyFn()
	}
	return ""
}

func (f *fakeBackgroundAgent) CanFire(ctx context.Context, sessionKey string) (bool, string) {
	if f.canFireFn != nil {
		return f.canFireFn(ctx, sessionKey)
	}
	return true, ""
}

func (f *fakeBackgroundAgent) RateLimited(sessionKey string) (bool, string) {
	if f.rateLimitedFn != nil {
		return f.rateLimitedFn(sessionKey)
	}
	// Fall back to canFireFn so tests that only set canFireFn still exercise
	// the rate-limit-gated schedulers: "can't fire" ⇒ "rate-limited".
	if f.canFireFn != nil {
		allowed, reason := f.canFireFn(context.Background(), sessionKey)
		return !allowed, reason
	}
	return false, ""
}

func (f *fakeBackgroundAgent) RunBatch(ctx context.Context, req delegator.BatchRequest) (string, error) {
	if f.runBatchFn != nil {
		return f.runBatchFn(ctx, req)
	}
	return "", nil
}

func (f *fakeBackgroundAgent) ResetSession(ctx context.Context, sessionKey string) error {
	if f.resetFn != nil {
		return f.resetFn(ctx, sessionKey)
	}
	return nil
}

func (f *fakeBackgroundAgent) CleanupEphemeralSessions(ctx context.Context, retentionDays int) int {
	if f.cleanupFn != nil {
		return f.cleanupFn(ctx, retentionDays)
	}
	return 0
}

func (f *fakeBackgroundAgent) LastTurnEnd(sessionKey string) time.Time {
	if f.lastTurnEndFn != nil {
		return f.lastTurnEndFn(sessionKey)
	}
	return time.Time{}
}

func (f *fakeBackgroundAgent) LastAPIRetry(sessionKey string, since time.Time) (delegator.APIRetry, bool) {
	if f.lastAPIRetryFn != nil {
		return f.lastAPIRetryFn(sessionKey, since)
	}
	return delegator.APIRetry{}, false
}

func (f *fakeBackgroundAgent) ContextUsage(sessionKey string) (fill, limit int) {
	if f.contextUsageFn != nil {
		return f.contextUsageFn(sessionKey)
	}
	return 0, 0
}

func (f *fakeBackgroundAgent) QuietCompactBlocked(sessionKey string) string {
	if f.quietBlockedFn != nil {
		return f.quietBlockedFn(sessionKey)
	}
	return ""
}

func (f *fakeBackgroundAgent) QuietCompact(ctx context.Context, sessionKey string) error {
	if f.quietCompactFn != nil {
		return f.quietCompactFn(ctx, sessionKey)
	}
	return nil
}
