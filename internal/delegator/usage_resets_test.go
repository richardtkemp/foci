package delegator

import (
	"testing"
	"time"
)

// TestUsageResetsAt: expired resets are gone from the list and the count, the
// rest come soonest expiry first with an unknown expiry last, and resets the
// backend counts but does not name stay counted.
func TestUsageResetsAt(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	r := &UsageResets{Available: 5, Credits: []UsageReset{
		{ID: "none"},
		{ID: "late", ExpiresAt: now.Add(48 * time.Hour)},
		{ID: "gone", ExpiresAt: now},
		{ID: "soon", ExpiresAt: now.Add(time.Hour)},
	}}
	got := r.At(now)
	if got.Available != 4 {
		t.Errorf("Available = %d, want 4 (one expired, one unnamed kept)", got.Available)
	}
	var ids []string
	for _, c := range got.Credits {
		ids = append(ids, c.ID)
	}
	if len(ids) != 3 || ids[0] != "soon" || ids[1] != "late" || ids[2] != "none" {
		t.Errorf("order = %v, want [soon late none]", ids)
	}
	if len(r.Credits) != 4 || r.Credits[0].ID != "none" {
		t.Errorf("At changed its receiver: %+v", r.Credits)
	}
	if n := (*UsageResets)(nil).At(now); n.Available != 0 {
		t.Errorf("nil resets: %+v", n)
	}
}
