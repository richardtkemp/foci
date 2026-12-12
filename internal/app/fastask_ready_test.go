package app

import (
	"strings"
	"testing"

	"foci/internal/config"
)

// TestFastModelReady proves the readiness check foci's background jobs use
// to choose the fast model over their old default (#3440): ready with a
// fast group, not ready with no app provider, with nothing to resolve, or
// with pin_summary_model = off; and a [groups] edit applies live.
func TestFastModelReady(t *testing.T) {
	setActiveHub(nil)
	if ready, reason := FastModelReady(); ready || !strings.Contains(reason, "app provider") {
		t.Fatalf("no hub: ready=%v reason=%q, want not ready, naming the app provider", ready, reason)
	}

	h := newTestHub()
	h.pinSum = newPinSummariser(nil, nil, summaryGroups{}, nil)
	setActiveHub(h)
	t.Cleanup(func() { setActiveHub(nil) })

	if ready, reason := FastModelReady(); ready || !strings.Contains(reason, "[groups]") {
		t.Fatalf("no groups: ready=%v reason=%q, want not ready, naming [groups]", ready, reason)
	}

	cfg := &config.Config{Groups: config.GroupsConfig{Groups: map[string]string{"fast": "openrouter/~openai/gpt-luna-latest"}}}
	ConfigurePinSummary(cfg)
	if ready, reason := FastModelReady(); !ready {
		t.Fatalf("fast group set: not ready (%s)", reason)
	}

	h.pinSum.configure(&config.AppSpecific{PinSummaryModel: "off"}, nil, summaryGroupsOf(cfg))
	if ready, reason := FastModelReady(); ready || !strings.Contains(reason, "off") {
		t.Fatalf("pin_summary_model off: ready=%v reason=%q, want not ready, off", ready, reason)
	}
}
