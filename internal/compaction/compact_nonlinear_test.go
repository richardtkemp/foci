package compaction

import (
	"math"
	"testing"
)

// TestEffectiveThreshold_Nonlinear locks the concave usable-context curve:
// anchor 0.8 up to the 200k pivot, tapering to ~0.48 of 1M and ~0.38 of 2M.
func TestEffectiveThreshold_Nonlinear(t *testing.T) {
	c := NewCompactor(nil, 0.8).SetNonlinear(true)

	// At/below the 200k pivot the anchor (0.8) applies flat.
	if got := c.EffectiveThreshold(100_000); got != 80_000 {
		t.Errorf("100k window: got %d, want 80000", got)
	}
	if got := c.EffectiveThreshold(200_000); got != 160_000 {
		t.Errorf("200k window: got %d, want 160000", got)
	}

	// Above the pivot the fraction tapers. Assert the fraction, not exact tokens.
	cases := []struct {
		window   int
		wantFrac float64
	}{
		{400_000, 0.641},
		{500_000, 0.597},
		{1_000_000, 0.478},
		{1_500_000, 0.420},
		{2_000_000, 0.383},
	}
	for _, tc := range cases {
		frac := float64(c.EffectiveThreshold(tc.window)) / float64(tc.window)
		if math.Abs(frac-tc.wantFrac) > 0.005 {
			t.Errorf("%d window: fraction %.4f, want ~%.3f", tc.window, frac, tc.wantFrac)
		}
	}

	// The fraction must strictly decrease as the window grows past the pivot,
	// while absolute usable tokens must keep rising.
	prevFrac, prevTokens := 1.0, 0
	for _, w := range []int{200_000, 400_000, 1_000_000, 2_000_000} {
		tok := c.EffectiveThreshold(w)
		frac := float64(tok) / float64(w)
		if frac > prevFrac {
			t.Errorf("fraction not decreasing at %d: %.4f > %.4f", w, frac, prevFrac)
		}
		if tok <= prevTokens {
			t.Errorf("usable tokens not increasing at %d: %d <= %d", w, tok, prevTokens)
		}
		prevFrac, prevTokens = frac, tok
	}
}

// TestEffectiveThreshold_ExplicitFlat proves an explicit compaction_threshold
// (nonlinear=false) stays a flat fraction of any window.
func TestEffectiveThreshold_ExplicitFlat(t *testing.T) {
	c := NewCompactor(nil, 0.5) // nonlinear defaults false
	for _, w := range []int{100_000, 1_000_000, 2_000_000} {
		if got, want := c.EffectiveThreshold(w), w/2; got != want {
			t.Errorf("flat 0.5 at %d: got %d, want %d", w, got, want)
		}
	}
}

// TestSpawnEffectiveThreshold locks the spawn curve (#3316): the chat curve's
// algorithm with exponent 0.6, at the ticket's worked values; and an explicit
// flat compaction_threshold applies flat to spawns too (Q-c).
func TestSpawnEffectiveThreshold(t *testing.T) {
	c := NewCompactor(nil, 0.8).SetNonlinear(true)
	cases := []struct{ window, want int }{
		{100_000, 80_000},
		{200_000, 160_000},
		{400_000, 211_000},
		{600_000, 248_000},
		{1_000_000, 305_000},
		{2_000_000, 402_000},
	}
	for _, tc := range cases {
		got := c.SpawnEffectiveThreshold(tc.window)
		if d := got - tc.want; d < -1000 || d > 1000 {
			t.Errorf("%d window: got %d, want ~%d", tc.window, got, tc.want)
		}
	}
	// The chat curve is unchanged: ~0.478 of 1M, not the spawn's ~0.305.
	if got := c.EffectiveThreshold(1_000_000); got < 470_000 || got > 485_000 {
		t.Errorf("chat curve at 1M = %d, want ~478000", got)
	}

	flat := NewCompactor(nil, 0.5) // explicit compaction_threshold
	for _, w := range []int{100_000, 600_000, 2_000_000} {
		if got, want := flat.SpawnEffectiveThreshold(w), w/2; got != want {
			t.Errorf("flat 0.5 at %d: got %d, want %d", w, got, want)
		}
	}
}
