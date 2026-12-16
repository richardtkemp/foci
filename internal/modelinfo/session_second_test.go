package modelinfo

import (
	"math"
	"testing"
	"time"
)

// TestRealtimeSessionSecondPriced proves a realtime voice session (#3465) is
// priced per second open: an hour of realtime-1-mini costs Fish's published
// $1.20, and a model with no per-second rate leaves such a call unpriced
// rather than free.
func TestRealtimeSessionSecondPriced(t *testing.T) {
	at := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	usd, priced := CostAsOfPrompt("realtime-1-mini", at, Tokens{ClassSessionSecond: 3600}, 0)
	if !priced || math.Abs(usd-1.20) > 1e-6 {
		t.Fatalf("an hour = $%v (priced %v), want $1.20", usd, priced)
	}
	if _, priced := CostAsOfPrompt("claude-haiku-5-5", at, Tokens{ClassSessionSecond: 10}, 0); priced {
		t.Error("session seconds on a model with no per-second rate were priced")
	}
}

// TestSessionSecondRoundTrips proves the per-second rate survives the
// Prices -> Rates -> Prices round trip config overrides rely on.
func TestSessionSecondRoundTrips(t *testing.T) {
	p := Prices{Input: 1, Output: 2, SessionSecond: 0.5}
	if got := (Model{Rates: p.Rates()}).Prices().SessionSecond; got != 0.5 {
		t.Errorf("round trip = %v", got)
	}
}
