package prompts

import (
	"strings"
	"testing"
	"time"

	"foci/internal/timeutil"
)

// TestWithReflectionCheckpoint covers #3361: a session reflected before gets
// a checkpoint block carrying the last pass's time in the [meta] format, in
// front of the prompt; a session never reflected gets the prompt unchanged.
func TestWithReflectionCheckpoint(t *testing.T) {
	const prompt = "## Reflection Pass\nbody"
	last := time.Date(2026, 12, 13, 16, 24, 5, 0, time.UTC)

	got := WithReflectionCheckpoint(prompt, last)
	want := timeutil.Format(last)
	if strings.Count(got, want) != 2 {
		t.Fatalf("checkpoint time %q not stated twice:\n%s", want, got)
	}
	if !strings.Contains(got, "`[meta] time=`") {
		t.Fatalf("checkpoint does not name the [meta] time field:\n%s", got)
	}
	if !strings.HasPrefix(got, "## Checkpoint\n") || !strings.HasSuffix(got, "\n\n"+prompt) {
		t.Fatalf("checkpoint block not in front of the prompt:\n%s", got)
	}

	if got := WithReflectionCheckpoint(prompt, time.Time{}); got != prompt {
		t.Fatalf("never-reflected session: prompt changed:\n%s", got)
	}
	if got := WithReflectionCheckpoint("", last); got != "" {
		t.Fatalf("disabled (empty) prompt must stay empty, got %q", got)
	}
}
