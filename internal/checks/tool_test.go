package checks

import (
	"strings"
	"testing"
	"time"

	"foci/internal/timeutil"
)

func TestParseDue(t *testing.T) {
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, timeutil.Location())
	cases := []struct {
		in   string
		want time.Time
	}{
		{"30m", now.Add(30 * time.Minute)},
		{"3d", now.Add(72 * time.Hour)},
		{"2026-12-22 09:00", time.Date(2026, 12, 22, 9, 0, 0, 0, timeutil.Location())},
		{"2026-12-23", time.Date(2026, 12, 23, 0, 0, 0, 0, timeutil.Location())},
		{"2026-12-22T09:00:00Z", time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)},
	}
	for _, c := range cases {
		got, err := ParseDue(c.in, now)
		if err != nil || !got.Equal(c.want) {
			t.Errorf("ParseDue(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
	for _, bad := range []string{"", "-1h", "2026-12-20 09:00", "soon"} {
		if _, err := ParseDue(bad, now); err == nil {
			t.Errorf("ParseDue(%q) accepted", bad)
		}
	}
}

func TestSplitCommands(t *testing.T) {
	got := splitCommands("  a b \n\n c | d\n")
	if len(got) != 2 || got[0] != "a b" || got[1] != "c | d" {
		t.Fatalf("got %q", got)
	}
	if got := splitCommands(" \n"); len(got) != 0 {
		t.Fatalf("blank input gave %q", got)
	}
	if !strings.Contains(toolDescription, "Schedule a model-free check") {
		t.Fatal("description lost its first sentence")
	}
}
