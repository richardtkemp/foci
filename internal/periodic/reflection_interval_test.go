package periodic

import (
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/config"
	"foci/internal/log"
	"foci/internal/session"
	"foci/internal/timeutil"
)

// Per-session reflection scheduling (#3315). Each session with unreflected
// activity is reflected no later than reflection.interval (the cap) after its
// oldest unreflected activity, and earlier, just before keepalive would warm
// its cache. A turn in flight defers it to the turn's end, except past the
// cap on a backend that forks. No idle wait, no minimum activity.

// reflIndex is a state.db for agent "test".
func reflIndex(t *testing.T) *session.SessionIndex {
	t.Helper()
	idx, err := session.NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	return idx
}

// addReflSession adds an active chat born a day ago (its birth seed counts as
// reflected) with activity at each of acts, in order.
func addReflSession(idx *session.SessionIndex, key string, now time.Time, acts ...time.Time) {
	born := now.Add(-24 * time.Hour)
	idx.Upsert(session.SessionIndexEntry{
		SessionKey: key, FilePath: "/tmp/" + key, CreatedAt: born, LastActivityAt: born,
		SessionType: session.SessionTypeChat, Status: session.SessionStatusActive,
	})
	for _, a := range acts {
		idx.UpdateActivity(key, a)
	}
}

// reflRecorder is a fake agent recording the sessions reflected.
type reflRecorder struct {
	mu        sync.Mutex
	reflected []string
}

func (rec *reflRecorder) agent(ok bool) *fakeBackgroundAgent {
	return &fakeBackgroundAgent{
		branchFn: func(branchType, parentKey, _ string, _ bool) bool {
			if branchType == "reflection" {
				rec.mu.Lock()
				rec.reflected = append(rec.reflected, parentKey)
				rec.mu.Unlock()
			}
			return ok
		},
	}
}

func (rec *reflRecorder) got() []string {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	out := append([]string(nil), rec.reflected...)
	sort.Strings(out)
	return out
}

func reflRunner(idx *session.SessionIndex, ag *fakeBackgroundAgent) *Runner {
	return &Runner{
		log:     log.NewComponentLogger("keepalive:test"),
		agentID: "test",
		reflectCfg: config.ResolvedReflection{
			IntervalEnabled: true,
			Interval:        "1h",
			IntervalPrompt:  "reflection.md",
		},
		sessionIndex: idx,
		agent:        ag,
		done:         make(chan struct{}),
	}
}

func equalKeys(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The cap counts from each session's OLDEST unreflected activity, not its
// latest and not an agent-wide timer: a session first touched 61 min ago and
// busy since is due now; one first touched 30 min ago is not. The human
// being idle for hours does not hold reflection back (no idle gate).
func TestMaybeReflection_CapFromOldestUnreflectedActivity(t *testing.T) {
	now := time.Now()
	idx := reflIndex(t)
	addReflSession(idx, "test/c1", now, now.Add(-61*time.Minute), now.Add(-2*time.Minute))
	addReflSession(idx, "test/c2", now, now.Add(-30*time.Minute))
	addReflSession(idx, "test/c3", now) // no activity since birth: nothing to reflect

	var rec reflRecorder
	r := reflRunner(idx, rec.agent(true))
	r.lastInteraction = now.Add(-3 * time.Hour)

	r.maybeReflection()
	waitIdle(t, r)

	if got := rec.got(); !equalKeys(got, []string{"test/c1"}) {
		t.Fatalf("reflected %v, want [test/c1]: c1's oldest unreflected activity is 61m old (cap 1h); c2's is 30m; c3 has none", got)
	}
}

// After a reflection (interval, pre-compaction or session-end: all stamp the
// session), the backlog starts again from the next activity (#3088, #3315).
func TestMaybeReflection_StampRestartsTheBacklog(t *testing.T) {
	now := time.Now()
	idx := reflIndex(t)
	addReflSession(idx, "test/c1", now, now.Add(-3*time.Hour))
	idx.StampReflection("test/c1", now.Add(-10*time.Minute)) // e.g. pre-compaction
	idx.UpdateActivity("test/c1", now.Add(-5*time.Minute))
	addReflSession(idx, "test/c2", now, now.Add(-3*time.Hour))
	idx.StampReflection("test/c2", now.Add(-2*time.Hour))
	idx.UpdateActivity("test/c2", now.Add(-90*time.Minute))

	var rec reflRecorder
	r := reflRunner(idx, rec.agent(true))
	r.maybeReflection()
	waitIdle(t, r)

	if got := rec.got(); !equalKeys(got, []string{"test/c2"}) {
		t.Fatalf("reflected %v, want [test/c2]: c1's only unreflected activity is 5m old", got)
	}
}

// Keepalive alignment: when keepalive would warm the session's cache before
// the cap, the reflection fires just before that keepalive moment, so the
// fork reads a warm cache. Control: the same session with keepalive off
// waits for the cap.
func TestMaybeReflection_FiresJustBeforeKeepalive(t *testing.T) {
	for _, tc := range []struct {
		name      string
		keepalive bool
		want      []string
	}{
		{"keepalive will warm it", true, []string{"test/c1"}},
		{"keepalive off: waits for the cap", false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			idx := reflIndex(t)
			last := now.Add(-(55*time.Minute - 30*time.Second)) // keepalive due in 30s
			addReflSession(idx, "test/c1", now, last)
			idx.TouchCacheTouch("test/c1", last)

			var rec reflRecorder
			ag := rec.agent(true)
			ag.sessionKeyFn = func() string { return "test/c1" }
			r := reflRunner(idx, ag)
			r.kaCfg = config.ResolvedKeepalive{Enabled: tc.keepalive, Interval: "55m"}
			r.cacheTTL = time.Hour

			r.maybeReflection()
			waitIdle(t, r)

			if got := rec.got(); !equalKeys(got, tc.want) {
				t.Fatalf("reflected %v, want %v", got, tc.want)
			}
		})
	}
}

// A turn in flight defers the reflection to the turn boundary, until the
// cap: past it, a backend that forks is forked mid-turn; a path that cannot
// run beside a turn still waits.
func TestMaybeReflection_TurnInFlight(t *testing.T) {
	for _, tc := range []struct {
		name  string
		since time.Duration // oldest unreflected activity, before now
		forks bool
		want  []string
	}{
		{"due before the cap: waits for the turn's end", 59*time.Minute + 30*time.Second - 5*time.Minute, true, nil},
		{"past the cap, backend forks: forks mid-turn", 61 * time.Minute, true, []string{"test/c1"}},
		{"past the cap, cannot fork: waits", 61 * time.Minute, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			idx := reflIndex(t)
			addReflSession(idx, "test/c1", now, now.Add(-tc.since))
			// The cache is due for keepalive now, so the session is due
			// in every case; only the turn rule decides.
			idx.TouchCacheTouch("test/c1", now.Add(-56*time.Minute))

			var rec reflRecorder
			ag := rec.agent(true)
			ag.sessionKeyFn = func() string { return "test/c1" }
			ag.isTurnInFlightFn = inFlightFn(t, "test/c1")
			ag.forksBackend = tc.forks
			r := reflRunner(idx, ag)
			r.kaCfg = config.ResolvedKeepalive{Enabled: true, Interval: "55m"}
			r.cacheTTL = time.Hour

			r.maybeReflection()
			waitIdle(t, r)

			if got := rec.got(); !equalKeys(got, tc.want) {
				t.Fatalf("reflected %v, want %v", got, tc.want)
			}
		})
	}
}

// A failed reflection branch is not retried on the next tick: the session
// waits reflectionRetryDelay. A successful one stamps the session, so it is
// not reflected again for the same activity.
func TestMaybeReflection_RetryAndStamp(t *testing.T) {
	now := time.Now()
	idx := reflIndex(t)
	addReflSession(idx, "test/c1", now, now.Add(-61*time.Minute))

	var failed reflRecorder
	r := reflRunner(idx, failed.agent(false))
	r.maybeReflection()
	waitIdle(t, r)
	r.maybeReflection()
	waitIdle(t, r)
	if got := failed.got(); len(got) != 1 {
		t.Fatalf("failed branch tried %d time(s) on two ticks, want 1 (retry waits %s)", len(got), reflectionRetryDelay)
	}

	var ok reflRecorder
	r = reflRunner(idx, ok.agent(true))
	r.maybeReflection()
	waitIdle(t, r)
	r.maybeReflection()
	waitIdle(t, r)
	if got := ok.got(); len(got) != 1 {
		t.Fatalf("successful branch ran %d time(s) on two ticks, want 1 (the stamp clears the backlog)", len(got))
	}
}

// #3319: a session keepalive does not warm, whose cache lives an hour, is
// reflected 5 minutes before that cache expires (touch + TTL - 5m), ahead of
// the cap; on 1 Dec the cap alone forked a one-turn session at 59m30s and the
// fork missed its cache. A 5-minute cache keeps only the cap, and a 1h cache
// is not due before its 55-minute mark.
func TestMaybeReflection_BeforeOwnCacheExpires(t *testing.T) {
	for _, tc := range []struct {
		name string
		ttl  time.Duration
		last time.Duration // the session's only activity and cache touch, before now
		want []string
	}{
		{"1h cache, 55m30s after its touch: due", time.Hour, 55*time.Minute + 30*time.Second, []string{"test/c1"}},
		{"1h cache, 54m after its touch: not yet", time.Hour, 54 * time.Minute, nil},
		{"5m cache: only the cap", 5 * time.Minute, 55*time.Minute + 30*time.Second, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			idx := reflIndex(t)
			last := now.Add(-tc.last)
			addReflSession(idx, "test/c1", now, last)
			idx.TouchCacheTouch("test/c1", last)

			var rec reflRecorder
			ag := rec.agent(true)
			ag.sessionKeyFn = func() string { return "test/c1" }
			r := reflRunner(idx, ag)
			r.kaCfg = config.ResolvedKeepalive{Enabled: false, Interval: "55m"} // keepalive does not warm it
			r.cacheTTL = tc.ttl

			r.maybeReflection()
			waitIdle(t, r)

			if got := rec.got(); !equalKeys(got, tc.want) {
				t.Fatalf("reflected %v, want %v", got, tc.want)
			}
		})
	}
}

// #3354: a mid-turn fork held by the rate-limit gate does not claim a fork.
// On 4 Dec (work Mac, API outage) "forking it mid-turn" was logged on every
// 30 s tick for 13 minutes while the gate held every fork. The hold's reason
// logs once per stuck turn; the fork line logs only when the fork dispatches;
// a new stuck turn logs its hold again.
func TestMaybeReflection_MidTurnHeldByRateLimit(t *testing.T) {
	out := captureKeepaliveLog(t)
	now := time.Now()
	idx := reflIndex(t)
	addReflSession(idx, "test/c1", now, now.Add(-61*time.Minute))

	var rec reflRecorder
	ag := rec.agent(true)
	ag.sessionKeyFn = func() string { return "test/c1" }
	inFlight := true
	ag.isTurnInFlightFn = func(string) bool { return inFlight }
	ag.forksBackend = true
	limited := true
	ag.rateLimitedFn = func(string) (bool, string) { return limited, "endpoint capped" }
	r := reflRunner(idx, ag)

	count := func(sub string) int {
		return strings.Count(out.String(), sub)
	}
	const forkLine = ": forking it mid-turn"
	const holdLine = "not forking it mid-turn: rate-limited (endpoint capped)"
	tick := func() {
		r.maybeReflection()
		waitIdle(t, r)
	}

	for i := 0; i < 3; i++ {
		tick()
	}
	if got := rec.got(); len(got) != 0 {
		t.Fatalf("reflected %v while rate-limited, want none", got)
	}
	if n := count(forkLine); n != 0 {
		t.Fatalf("%q logged %d time(s) while the gate held the fork, want 0:\n%s", forkLine, n, out.String())
	}
	if n := count(holdLine); n != 1 {
		t.Fatalf("hold reason logged %d time(s) over 3 ticks of one stuck turn, want 1:\n%s", n, out.String())
	}

	// The turn ends and a new one sticks: its hold logs again.
	inFlight = false
	tick()
	inFlight = true
	tick()
	if n := count(holdLine); n != 2 {
		t.Fatalf("hold reason logged %d time(s) after a second stuck turn, want 2:\n%s", n, out.String())
	}

	// The gate opens: the fork dispatches and only now claims it.
	limited = false
	tick()
	if got := rec.got(); !equalKeys(got, []string{"test/c1"}) {
		t.Fatalf("reflected %v once the gate opened, want [test/c1]", got)
	}
	if n := count(forkLine); n != 1 {
		t.Fatalf("%q logged %d time(s) after one dispatched fork, want 1:\n%s", forkLine, n, out.String())
	}
}

// #3361: the fork's prompt states when the session was last reflected, so it
// reflects only what came after. A session never reflected (only its birth
// seed) gets the plain prompt.
func TestMaybeReflection_PromptCarriesCheckpoint(t *testing.T) {
	now := time.Now()
	stamp := now.Add(-2 * time.Hour).Truncate(time.Second)
	idx := reflIndex(t)
	addReflSession(idx, "test/c1", now, now.Add(-3*time.Hour))
	idx.StampReflection("test/c1", stamp)
	idx.UpdateActivity("test/c1", now.Add(-90*time.Minute))
	addReflSession(idx, "test/c2", now, now.Add(-90*time.Minute))

	var mu sync.Mutex
	got := map[string]string{}
	r := reflRunner(idx, &fakeBackgroundAgent{
		branchFn: func(branchType, parentKey, promptText string, _ bool) bool {
			mu.Lock()
			got[parentKey] = promptText
			mu.Unlock()
			return true
		},
	})
	r.maybeReflection()
	waitIdle(t, r)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("reflected %d session(s), want 2", len(got))
	}
	want := timeutil.Format(stamp)
	if p := got["test/c1"]; !strings.HasPrefix(p, "## Checkpoint\n") || !strings.Contains(p, want) {
		t.Fatalf("c1 (reflected at %s): prompt has no checkpoint for that time:\n%.400s", want, p)
	}
	if p := got["test/c2"]; strings.Contains(p, "## Checkpoint") {
		t.Fatalf("c2 (never reflected): prompt has a checkpoint:\n%.400s", p)
	}
}
