package delegator

import (
	"context"
	"time"
)

// usage_resets.go — banked usage resets (#3519).
//
// A provider can grant an account a "reset": one use of it empties the
// account's used-up plan windows at once. It waits in the account until it is
// used or expires. Codex reports its resets with the allowance and redeems one
// on request (CapUsageResets, Spec.RedeemReset). Claude Code offers neither to
// a headless client, so its Spec carries only the page where the user manages
// them (Spec.UsageManageURL; Dick 2026-12-22: "Codex full, Claude link only").
//
// This is not /limit_reset (CapLimitReset), which lifts foci's own gate and
// hold and changes nothing at the provider.

// UsageResets are the resets an account holds, as a backend reported them.
type UsageResets struct {
	// Available is how many can be used. It can be more than len(Credits):
	// the backend may name only some of them, or none.
	Available int          `json:"available"`
	Credits   []UsageReset `json:"credits,omitempty"`
}

// UsageReset is one reset.
type UsageReset struct {
	ID        string    `json:"id"`
	Title     string    `json:"title,omitempty"`
	ExpiresAt time.Time `json:"expires_at"` // zero = no expiry known
}

// At is r at now: the resets that have expired since the report are gone, and
// the rest are ordered soonest expiry first (one with no known expiry last).
// A nil r holds none.
func (r *UsageResets) At(now time.Time) UsageResets {
	if r == nil {
		return UsageResets{}
	}
	out := UsageResets{Available: r.Available}
	for _, c := range r.Credits {
		if !c.ExpiresAt.IsZero() && !now.Before(c.ExpiresAt) {
			out.Available--
			continue
		}
		i := len(out.Credits)
		for i > 0 && expiresBefore(c, out.Credits[i-1]) {
			i--
		}
		out.Credits = append(out.Credits, UsageReset{})
		copy(out.Credits[i+1:], out.Credits[i:])
		out.Credits[i] = c
	}
	if out.Available < len(out.Credits) {
		out.Available = len(out.Credits)
	}
	return out
}

func expiresBefore(a, b UsageReset) bool {
	if a.ExpiresAt.IsZero() || b.ExpiresAt.IsZero() {
		return !a.ExpiresAt.IsZero()
	}
	return a.ExpiresAt.Before(b.ExpiresAt)
}

// ResetOutcome is what a redeem request did.
type ResetOutcome string

// Redeem outcomes.
const (
	ResetDone      ResetOutcome = "reset"            // one reset was used; the windows are empty
	ResetNotNeeded ResetOutcome = "nothing_to_reset" // no window can be reset now; nothing was used
	ResetNone      ResetOutcome = "no_credit"        // the account holds no such reset
	ResetRepeated  ResetOutcome = "already_redeemed" // this reset was used by an earlier request
)

// ResetRedeemer uses one of the resets of the account t names: the one with
// creditID, or the provider's next one when creditID is "". Repeating a call
// with one creditID never uses a second reset. The returned usage is a fresh
// read made after the redeem, nil when that read failed.
type ResetRedeemer func(ctx context.Context, t UsageTarget, creditID string) (ResetOutcome, *UsageInfo, error)
