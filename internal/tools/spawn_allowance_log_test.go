package tools

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/log"
)

// TestUsageReadLogLineNamesSourceAndAsker (#3299): the "usage read for <key>
// took" line names the read's source and, for a read a spawn's allowance
// check started, the asking session: the one withUsageAsker recorded (the
// caller of a cross-agent spawn), not the cross-agent root its ctx carries;
// else ctx's session key. A scheduled read names no asker. Not parallel: it
// captures the process-global log output.
func TestUsageReadLogLineNamesSourceAndAsker(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	c := NewUsageCache()
	c.wait = 10 * time.Second
	ticks := make(chan chan time.Time, 8)
	c.after = func(time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		ticks <- ch
		return ch
	}
	c.first = func() time.Duration { return time.Second }
	c.interval = func() time.Duration { return time.Minute }
	read := c.Register("acct-3299", func(context.Context) (*delegator.UsageInfo, error) {
		return usageOf(7, 3), nil
	}, nil)
	line := func(marker string) string {
		var hit []string
		for _, l := range strings.Split(logs.String(), "\n") {
			if strings.Contains(l, "usage read for acct-3299") && strings.Contains(l, marker) {
				hit = append(hit, l)
			}
		}
		if len(hit) != 1 {
			t.Fatalf("want one usage read line with %q, got %d; logs:\n%s", marker, len(hit), logs.String())
		}
		return hit[0]
	}
	stale := func() {
		c.mu.Lock()
		c.entries["acct-3299"].infoAt = time.Time{}
		c.mu.Unlock()
	}

	// A cross-agent spawn's check: ctx is on the target's root, the asker
	// recorded before the move is the caller.
	ctx := WithSessionKey(withUsageAsker(context.Background(), "cam/main"), "codex/xspawn")
	if r := read(ctx); r.Info == nil {
		t.Fatalf("read = %+v, want a reading", r)
	}
	if l := line("asker=cam/main"); !strings.Contains(l, "source="+delegator.UsageSourceSpawn) || strings.Contains(l, "codex/xspawn") {
		t.Errorf("cross-agent spawn read line = %q, want source=%s asker=cam/main and no root key", l, delegator.UsageSourceSpawn)
	}

	// A spawn's check with no recorded asker names ctx's session key.
	stale()
	if r := read(WithSessionKey(context.Background(), "clutch/abc")); r.Info == nil {
		t.Fatalf("read = %+v, want a reading", r)
	}
	if l := line("asker=clutch/abc"); !strings.Contains(l, "source="+delegator.UsageSourceSpawn) {
		t.Errorf("spawn read line = %q, want source=%s", l, delegator.UsageSourceSpawn)
	}

	// A scheduled read names its source and no asker.
	runCtx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Start(runCtx)
	select {
	case ch := <-ticks:
		ch <- time.Now()
	case <-time.After(10 * time.Second):
		t.Fatal("the schedule never waited")
	}
	select {
	case <-ticks: // armed after the read ended and logged
	case <-time.After(10 * time.Second):
		t.Fatal("the scheduled read never ended")
	}
	if l := line("source=" + delegator.UsageSourceScheduled); strings.Contains(l, "asker=") {
		t.Errorf("scheduled read line = %q, want no asker", l)
	}
}
