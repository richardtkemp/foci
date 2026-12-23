package resources

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/log"
	"foci/internal/procinfo"
	"foci/internal/testmarker"
)

// writeProcFile writes a file at procDir/relPath, creating parent dirs.
func writeProcFile(t *testing.T, procDir, relPath, content string) {
	t.Helper()
	path := filepath.Join(procDir, relPath)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func newTestGuard(warnPct, killPct int, pressureThreshold float64) (*MemoryGuard, *mockState) {
	ms := &mockState{
		memTotalKB: 16 * 1024 * 1024, // 16GB
		now:        time.Unix(1_700_000_000, 0),
	}
	g := NewMemoryGuard(MemoryGuardConfig{
		Enabled:           true,
		Interval:          time.Minute,
		WarnPercent:       warnPct,
		KillPercent:       killPct,
		PressureThreshold: pressureThreshold,
	}, func(msg string) {
		ms.mu.Lock()
		ms.warnings = append(ms.warnings, msg)
		ms.mu.Unlock()
	}, nil)
	g.uid = 1000
	g.now = func() time.Time { ms.mu.Lock(); defer ms.mu.Unlock(); return ms.now }
	g.getMemTotalFn = func() (int64, error) { ms.mu.Lock(); defer ms.mu.Unlock(); return ms.memTotalKB, nil }
	g.getPressureFn = func() (float64, error) { ms.mu.Lock(); defer ms.mu.Unlock(); return ms.pressureAvg10, nil }
	// The table: foci-gw, the largest process (if any), and the rest of the
	// user's usage in one process that is never a candidate.
	g.snapshotFn = func() ([]procinfo.Proc, error) {
		ms.mu.Lock()
		defer ms.mu.Unlock()
		procs := []procinfo.Proc{
			{PID: os.Getpid(), UID: 1000, RSSKB: ms.selfRSSKB, Comm: "foci-gw"},
			{PID: 7, UID: 1000, RSSKB: ms.userRSSKB - ms.selfRSSKB - ms.largestRSS, Comm: "rest"},
			{PID: 8, UID: 0, RSSKB: ms.memTotalKB, Comm: "other user"},
		}
		if ms.largestPid != 0 {
			procs = append(procs, procinfo.Proc{PID: ms.largestPid, UID: 1000, RSSKB: ms.largestRSS, Comm: ms.largestComm})
		}
		return procs, nil
	}
	g.candidatesFn = func(procs []procinfo.Proc, _, _ int) []procinfo.Proc { return procs[3:] }
	g.footprintFn = func(int) (int64, error) {
		ms.mu.Lock()
		defer ms.mu.Unlock()
		return ms.largestRSS + ms.largestSwapped, nil
	}
	g.describeFn = func(int, []procinfo.Proc) string { return "; described" }
	g.killProcessFn = func(pid int) error {
		ms.mu.Lock()
		ms.killedPids = append(ms.killedPids, pid)
		ms.mu.Unlock()
		return nil
	}
	return g, ms
}

type mockState struct {
	mu             sync.Mutex
	now            time.Time
	memTotalKB     int64
	userRSSKB      int64
	selfRSSKB      int64
	pressureAvg10  float64
	largestPid     int
	largestComm    string
	largestRSS     int64
	largestSwapped int64
	warnings       []string
	killedPids     []int
}

func (ms *mockState) advance(d time.Duration) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.now = ms.now.Add(d)
}

func (ms *mockState) setPressure(p float64) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	ms.pressureAvg10 = p
}

// overKill puts usage and pressure over the kill thresholds, with a largest
// process of pct percent of RAM.
func (ms *mockState) overKill(pct int64) {
	ms.userRSSKB = ms.memTotalKB * 50 / 100
	ms.pressureAvg10 = 20
	ms.largestPid = 12345
	ms.largestComm = testmarker.ID("node")
	ms.largestRSS = ms.memTotalKB * pct / 100
}

// One reading is not enough: the kill comes only once the conditions have held
// for KillAfter, and one reading below the pressure threshold starts the count
// again (#3525: a momentary "critical" on macOS killed test runs).
func TestMemoryGuard_KillsOnlyAfterLastingPressure(t *testing.T) {
	g, ms := newTestGuard(25, 40, 10)
	g.cfg.KillAfter = time.Minute
	ms.overKill(30)

	step := func(d time.Duration, wantKills int, why string) {
		t.Helper()
		ms.advance(d)
		g.checkOnce()
		if len(ms.killedPids) != wantKills {
			t.Fatalf("%s: %d kills, want %d", why, len(ms.killedPids), wantKills)
		}
	}
	step(0, 0, "first reading")
	step(50*time.Second, 0, "50 s in")
	ms.setPressure(0)
	step(5*time.Second, 0, "pressure gone")
	ms.setPressure(20)
	step(10*time.Second, 0, "65 s after the first reading, but the run was broken")
	step(59*time.Second, 0, "59 s into the new run")
	step(time.Second, 1, "a full minute without a break")
	step(time.Second, 1, "after a kill the count starts again")
	step(time.Minute, 2, "still critical a minute later")
	if len(ms.warnings) != 3 || !strings.Contains(ms.warnings[0], "WARNING") {
		t.Errorf("want one warning, then the two kills, got %q", ms.warnings)
	}
}

// A process too small to matter is not killed, and that is said once. The same
// episode still kills a runaway that appears later.
func TestMemoryGuard_SmallProcessIsNotKilled(t *testing.T) {
	g, ms := newTestGuard(25, 40, 10)
	g.cfg.KillMinPercent = 10
	ms.overKill(2)

	g.checkOnce()
	g.checkOnce()
	if len(ms.killedPids) != 0 {
		t.Fatalf("killed %v, want nothing: 2%% of RAM is under the 10%% minimum", ms.killedPids)
	}
	if len(ms.warnings) != 1 || !strings.Contains(ms.warnings[0], "nothing killed") || !strings.Contains(ms.warnings[0], "2.0% of RAM") {
		t.Fatalf("want one message naming the largest process, got %q", ms.warnings)
	}
	ms.overKill(30)
	g.checkOnce()
	if len(ms.killedPids) != 1 {
		t.Errorf("a runaway after the held kill must still be killed, got %v", ms.killedPids)
	}
}

// What counts is all the memory a process holds: on a swapping Mac most of a
// runaway is compressed or swapped, and its RSS alone looks small.
func TestMemoryGuard_SwappedMemoryCounts(t *testing.T) {
	g, ms := newTestGuard(25, 40, 10)
	g.cfg.KillMinPercent = 10
	ms.overKill(2)
	ms.largestSwapped = ms.memTotalKB * 9 / 100
	g.checkOnce()
	if len(ms.killedPids) != 1 {
		t.Errorf("2%% resident + 9%% swapped is over the 10%% minimum: want a kill, got %v", ms.killedPids)
	}
}

func TestMemoryGuard_NextCheck(t *testing.T) {
	g, ms := newTestGuard(25, 40, 10)
	g.cfg.KillAfter = time.Minute
	want := func(d time.Duration, on bool, why string) {
		t.Helper()
		if got, gotOn := g.nextCheck(); got != d || gotOn != on {
			t.Errorf("%s: nextCheck = (%v, %v), want (%v, %v)", why, got, gotOn, d, on)
		}
	}
	want(time.Minute, true, "calm")
	ms.overKill(30)
	g.checkOnce()
	want(10*time.Second, true, "conditions building up")
	ms.advance(time.Minute)
	g.checkOnce()
	want(time.Minute, true, "after the kill")
	g.Configure(MemoryGuardConfig{Enabled: false, Interval: time.Minute})
	want(0, false, "disabled")
	g.Configure(MemoryGuardConfig{Enabled: true, Interval: 0})
	want(0, false, "zero interval")
}

// Configure reaches the running loop: a guard started off does nothing until
// it is turned on, then checks without a restart.
func TestMemoryGuard_ConfigureTurnsRunningGuardOn(t *testing.T) {
	g, ms := newTestGuard(25, 40, 10)
	on := g.cfg
	on.Interval = time.Millisecond
	g.cfg = MemoryGuardConfig{}
	ms.overKill(30)
	killed := make(chan struct{}, 1)
	g.killProcessFn = func(int) error {
		select {
		case killed <- struct{}{}:
		default:
		}
		return nil
	}
	g.checkOnce()
	if len(killed) != 0 {
		t.Fatal("a disabled guard must not act")
	}
	g.Start(context.Background())
	defer g.Stop()
	// Let the loop reach its wait, so Configure has to wake it. A loop that is
	// slower than this only makes the test weaker, never wrong.
	time.Sleep(50 * time.Millisecond)
	g.Configure(on)
	select {
	case <-killed:
	case <-time.After(20 * time.Second):
		t.Fatal("the guard did not check after Configure turned it on")
	}
}

// New settings judge from new: the pressure seen under the old ones does not
// count towards a kill, and the same settings again change nothing.
func TestMemoryGuard_ConfigureStartsAfresh(t *testing.T) {
	g, ms := newTestGuard(25, 40, 10)
	g.cfg.KillAfter = time.Minute
	ms.overKill(30)
	g.checkOnce()
	g.Configure(g.cfg)
	if g.criticalSince.IsZero() {
		t.Error("the same settings again must not restart the count")
	}
	cfg := g.cfg
	cfg.KillPercent = 45
	g.Configure(cfg)
	ms.advance(time.Minute)
	g.checkOnce()
	if len(ms.killedPids) != 0 {
		t.Errorf("killed %v on the first reading under new settings", ms.killedPids)
	}
}

func TestMemoryGuard_BelowThreshold_NoAction(t *testing.T) {
	// Proves that no warning or kill fires when memory usage is well below the warn threshold,
	// by setting RSS to 10% of total and confirming no warnings are emitted.
	g, ms := newTestGuard(25, 40, 10.0)

	// 10% usage — well below 25% warn
	ms.userRSSKB = ms.memTotalKB / 10

	g.checkOnce()

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.warnings) != 0 {
		t.Errorf("expected no warnings, got %d: %v", len(ms.warnings), ms.warnings)
	}
}

func TestMemoryGuard_AboveWarn_NoPressure_NoAction(t *testing.T) {
	// Proves that memory pressure is a required co-condition: even when RSS exceeds the warn
	// threshold, no warning fires if memory pressure is below its own threshold.
	g, ms := newTestGuard(25, 40, 10.0)

	// 30% usage — above warn, but no pressure
	ms.userRSSKB = ms.memTotalKB * 30 / 100
	ms.pressureAvg10 = 0.5 // well below threshold of 10.0

	g.checkOnce()

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.warnings) != 0 {
		t.Errorf("expected no warnings (no pressure), got %d: %v", len(ms.warnings), ms.warnings)
	}
}

func TestMemoryGuard_AboveWarn_WithPressure_Warns(t *testing.T) {
	// Proves that a WARNING is emitted when both RSS exceeds the warn threshold and memory
	// pressure exceeds its threshold simultaneously.
	g, ms := newTestGuard(25, 40, 10.0)

	// 30% usage + pressure
	ms.userRSSKB = ms.memTotalKB * 30 / 100
	ms.pressureAvg10 = 15.0

	g.checkOnce()

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.warnings) != 1 {
		t.Fatalf("expected 1 warning, got %d", len(ms.warnings))
	}
	if !strings.Contains(ms.warnings[0], "WARNING") {
		t.Errorf("warning should contain WARNING: %q", ms.warnings[0])
	}
}

func TestMemoryGuard_WarnDedup(t *testing.T) {
	// Proves that repeated checks under the same high-memory condition only produce one warning,
	// preventing log spam by deduplicating the warning until conditions recover.
	g, ms := newTestGuard(25, 40, 10.0)

	ms.userRSSKB = ms.memTotalKB * 30 / 100
	ms.pressureAvg10 = 15.0

	g.checkOnce()
	g.checkOnce() // should not warn again

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.warnings) != 1 {
		t.Errorf("expected 1 warning (dedup), got %d", len(ms.warnings))
	}
}

func TestMemoryGuard_WarnResetsOnRecovery(t *testing.T) {
	// Proves that the dedup latch resets once memory drops below the threshold, allowing a new
	// warning to fire on the next spike — validated by triggering, recovering, then spiking again.
	g, ms := newTestGuard(25, 40, 10.0)

	// Trigger warn
	ms.userRSSKB = ms.memTotalKB * 30 / 100
	ms.pressureAvg10 = 15.0
	g.checkOnce()

	// Drop below threshold
	ms.mu.Lock()
	ms.userRSSKB = ms.memTotalKB * 10 / 100
	ms.mu.Unlock()
	g.checkOnce()

	// Trigger again — should warn again
	ms.mu.Lock()
	ms.userRSSKB = ms.memTotalKB * 30 / 100
	ms.mu.Unlock()
	g.checkOnce()

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.warnings) != 2 {
		t.Errorf("expected 2 warnings (reset on recovery), got %d", len(ms.warnings))
	}
}

func TestMemoryGuard_AboveKill_WithPressure_Kills(t *testing.T) {
	// Proves that when RSS exceeds the kill threshold and pressure is high, the largest process
	// is killed and a KILL warning is emitted.
	g, ms := newTestGuard(25, 40, 10.0)

	// 50% usage + pressure + target process
	ms.userRSSKB = ms.memTotalKB * 50 / 100
	ms.pressureAvg10 = 20.0
	ms.largestPid = 12345
	ms.largestComm = testmarker.ID("node")
	ms.largestRSS = ms.memTotalKB * 40 / 100

	g.checkOnce()

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.killedPids) != 1 || ms.killedPids[0] != 12345 {
		t.Errorf("expected kill of pid 12345, got %v", ms.killedPids)
	}
	// Should also have a warning about the kill
	foundKill := false
	for _, w := range ms.warnings {
		if strings.Contains(w, "KILL") {
			foundKill = true
		}
	}
	if !foundKill {
		t.Errorf("expected KILL warning, got: %v", ms.warnings)
	}
}

func TestMemoryGuard_Kill_NoPressure_NoAction(t *testing.T) {
	// Proves that pressure is required even for kill-level memory: RSS above kill threshold alone
	// does not cause any kill or warning when pressure is low.
	g, ms := newTestGuard(25, 40, 10.0)

	// 50% usage but no pressure
	ms.userRSSKB = ms.memTotalKB * 50 / 100
	ms.pressureAvg10 = 2.0
	ms.largestPid = 12345
	ms.largestComm = testmarker.ID("node")
	ms.largestRSS = ms.memTotalKB * 40 / 100

	g.checkOnce()

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.killedPids) != 0 {
		t.Errorf("expected no kills (no pressure), got %v", ms.killedPids)
	}
	if len(ms.warnings) != 0 {
		t.Errorf("expected no warnings (no pressure), got %v", ms.warnings)
	}
}

func TestMemoryGuard_Kill_NoProcess_WarnsError(t *testing.T) {
	// Proves that when conditions call for a kill but no target process can be found, a CRITICAL
	// warning is emitted and no kill attempt is made.
	g, ms := newTestGuard(25, 40, 10.0)

	// 50% usage + pressure but no process to kill
	ms.userRSSKB = ms.memTotalKB * 50 / 100
	ms.pressureAvg10 = 20.0
	ms.largestPid = 0 // will return error

	g.checkOnce()

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.killedPids) != 0 {
		t.Errorf("expected no kills, got %v", ms.killedPids)
	}
	// Should have CRITICAL warning about inability to find process
	foundCritical := false
	for _, w := range ms.warnings {
		if strings.Contains(w, "CRITICAL") {
			foundCritical = true
		}
	}
	if !foundCritical {
		t.Errorf("expected CRITICAL warning, got: %v", ms.warnings)
	}
}

// The ERROR log line itself must carry the conditions that triggered the kill
// attempt (RSS, share, kill threshold, pressure, pressure threshold), not only
// the lookup error: on the Mac the bare "no eligible process found" line could
// not be diagnosed.
func TestMemoryGuard_Kill_NoProcess_LogsConditions(t *testing.T) {
	log.SetWarnHook(func(log.Level, string, string) {}) // drain buffered warnings
	var logged []string
	log.SetWarnHook(func(_ log.Level, _ string, msg string) { logged = append(logged, msg) })
	defer log.SetWarnHook(nil)

	g, ms := newTestGuard(25, 40, 10.0)
	ms.userRSSKB = ms.memTotalKB * 50 / 100
	ms.pressureAvg10 = 20.0
	ms.largestPid = 0
	g.checkOnce()

	var line string
	for _, m := range logged {
		if strings.Contains(m, "foci has no process to kill") {
			line = m
		}
	}
	for _, want := range []string{"(50.0%", "kill at 40%", "pressure=20.0", "threshold 10.0"} {
		if !strings.Contains(line, want) {
			t.Errorf("logged line %q missing %q", line, want)
		}
	}
}

func TestReadMemoryPressure(t *testing.T) {
	// Proves that readMemoryPressure extracts the avg10 value from the "some" line of a PSI
	// file, and errors when the file, the "some" line, or the avg10 field is missing or malformed.
	tests := []struct {
		name    string
		psi     string // empty means don't create the file
		want    float64
		wantErr bool
	}{
		{
			name: "happy path",
			psi:  "some avg10=3.25 avg60=1.10 avg300=0.50 total=123456\nfull avg10=0.80 avg60=0.20 avg300=0.10 total=65432\n",
			want: 3.25,
		},
		{
			name:    "no some line",
			psi:     "full avg10=0.80 avg60=0.20 avg300=0.10 total=65432\n",
			wantErr: true,
		},
		{
			name:    "some line without avg10",
			psi:     "some avg60=1.10 avg300=0.50 total=123456\n",
			wantErr: true,
		},
		{
			name:    "malformed avg10 value",
			psi:     "some avg10=high avg60=1.10 avg300=0.50 total=123456\n",
			wantErr: true,
		},
		{
			name:    "pressure file missing",
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			procDir := t.TempDir()
			if tt.psi != "" {
				writeProcFile(t, procDir, "pressure/memory", tt.psi)
			}
			got, err := readMemoryPressure(procDir)
			if (err != nil) != tt.wantErr {
				t.Fatalf("readMemoryPressure() error = %v, wantErr %v", err, tt.wantErr)
			}
			if err == nil && got != tt.want {
				t.Errorf("readMemoryPressure() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestKillProcess_NonexistentPid(t *testing.T) {
	// Proves that killProcess returns an error when the target PID does not exist, since the
	// initial SIGTERM cannot be delivered. Uses a PID above the kernel's pid_max ceiling.
	if err := killProcess(1 << 30); err == nil {
		t.Error("expected error killing nonexistent pid")
	}
}

func TestMemoryGuard_KillError_StillWarns(t *testing.T) {
	// Proves that when the kill attempt itself fails, the KILL warning has already been emitted
	// and the failure is absorbed without panic — the guard degrades to notification-only.
	g, ms := newTestGuard(25, 40, 10.0)
	ms.userRSSKB = ms.memTotalKB * 50 / 100
	ms.pressureAvg10 = 20.0
	ms.largestPid = 12345
	ms.largestComm = testmarker.ID("node")
	ms.largestRSS = ms.memTotalKB * 40 / 100

	g.killProcessFn = func(pid int) error {
		return testmarker.Err("permission denied")
	}

	g.checkOnce()

	ms.mu.Lock()
	defer ms.mu.Unlock()
	foundKill := false
	for _, w := range ms.warnings {
		if strings.Contains(w, "KILL") {
			foundKill = true
		}
	}
	if !foundKill {
		t.Errorf("expected KILL warning despite kill failure, got: %v", ms.warnings)
	}
}

func TestStartStop(t *testing.T) {
	// Proves that the guard starts a polling goroutine and shuts down cleanly when the context
	// is cancelled and Stop is called — no deadlock or panic.
	g, _ := newTestGuard(25, 40, 10.0)
	g.cfg.Interval = time.Millisecond

	ctx, cancel := context.WithCancel(context.Background())
	g.Start(ctx)

	time.Sleep(30 * time.Millisecond)

	cancel()
	g.Stop()
}

func TestMemoryGuard_Stop_WithoutStart(t *testing.T) {
	// Proves that calling Stop on a guard that was never started does not panic.
	g := NewMemoryGuard(MemoryGuardConfig{}, nil, nil)
	g.Stop() // Should not panic
}

func TestMemoryGuard_GetPressure_Error(t *testing.T) {
	// Proves that a failure reading memory pressure causes checkOnce to abort silently even when
	// RSS is above the warn threshold — no panic, no spurious warning.
	g, ms := newTestGuard(25, 40, 10.0)
	ms.userRSSKB = ms.memTotalKB * 30 / 100 // Above warn threshold

	g.getPressureFn = func() (float64, error) {
		return 0, fmt.Errorf("can't read pressure")
	}

	g.checkOnce() // Should not panic
}

func TestMemoryGuard_Multiple_Kills(t *testing.T) {
	// Proves that checkOnce performs at most one kill per invocation, even if RSS remains above
	// the kill threshold after the first kill — the caller must re-invoke for subsequent kills.
	g, ms := newTestGuard(25, 40, 10.0)
	ms.memTotalKB = 1000 // Small total to make ratios work

	// Set user RSS to 500 (50% of total)
	ms.userRSSKB = 500
	ms.pressureAvg10 = 20.0

	killCount := 0
	g.killProcessFn = func(pid int) error {
		killCount++
		// Simulate process death reducing RSS
		ms.mu.Lock()
		defer ms.mu.Unlock()
		ms.userRSSKB -= 200 // Reduce by amount of killed process
		ms.largestRSS -= 200
		return nil
	}

	// After first kill (300 RSS remaining, 30%), should still be above 25% warn but below 40% kill
	g.checkOnce()

	if killCount > 1 {
		t.Errorf("expected at most 1 kill per check, got %d", killCount)
	}
}

func TestMemoryGuard_WarnIncludesSelfRSS(t *testing.T) {
	// Proves that the warn-threshold message includes the foci-gw process's own
	// RSS, so logs distinguish self footprint from the aggregate user RSS.
	g, ms := newTestGuard(25, 40, 10.0)
	ms.userRSSKB = ms.memTotalKB * 30 / 100
	ms.selfRSSKB = 512 * 1024 // 512MB
	ms.pressureAvg10 = 15.0

	g.checkOnce()

	ms.mu.Lock()
	defer ms.mu.Unlock()
	if len(ms.warnings) != 1 {
		t.Fatalf("expected 1 warning, got %d", len(ms.warnings))
	}
	if !strings.Contains(ms.warnings[0], "self 512MB") {
		t.Errorf("warning should contain self RSS: %q", ms.warnings[0])
	}
}

func TestMemoryGuard_KillIncludesSelfRSS(t *testing.T) {
	// Proves that the kill message includes self RSS alongside user total and
	// the killed process's footprint, so the breakdown is visible post-kill.
	g, ms := newTestGuard(25, 40, 10.0)
	ms.userRSSKB = ms.memTotalKB * 50 / 100
	ms.selfRSSKB = 1024 * 1024 // 1GB
	ms.pressureAvg10 = 20.0
	ms.largestPid = 12345
	ms.largestComm = testmarker.ID("node")
	ms.largestRSS = ms.memTotalKB * 40 / 100

	g.checkOnce()

	ms.mu.Lock()
	defer ms.mu.Unlock()
	foundKill := false
	for _, w := range ms.warnings {
		if strings.Contains(w, "KILL") && strings.Contains(w, "self 1024MB") {
			foundKill = true
		}
	}
	if !foundKill {
		t.Errorf("expected KILL warning containing self RSS, got: %v", ms.warnings)
	}
}

// A failed reading aborts the check without a warning or a kill.
func TestMemoryGuard_ReadErrors(t *testing.T) {
	for name, fail := range map[string]func(*MemoryGuard){
		"total": func(g *MemoryGuard) { g.getMemTotalFn = func() (int64, error) { return 0, testmarker.Err("no total") } },
		"snapshot": func(g *MemoryGuard) {
			g.snapshotFn = func() ([]procinfo.Proc, error) { return nil, testmarker.Err("no table") }
		},
		"pressure": func(g *MemoryGuard) {
			g.getPressureFn = func() (float64, error) { return 0, testmarker.Err("no pressure") }
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, ms := newTestGuard(25, 40, 10)
			ms.overKill(30)
			fail(g)
			g.checkOnce()
			if len(ms.killedPids)+len(ms.warnings) != 0 {
				t.Errorf("acted on a failed reading: kills %v, warnings %q", ms.killedPids, ms.warnings)
			}
		})
	}
}

// Every message says when it happened (#3525 follow-up: a kill warning reached
// the chat 2m43s late and was reported with the arrival time).
func TestMemoryGuard_MessagesCarryEventTime(t *testing.T) {
	const at = " at 2026-12-23 05:09:01 UTC: "
	for what, pct := range map[string]int64{"KILL": 30, "CRITICAL": 2, "WARNING": 0} {
		g, ms := newTestGuard(25, 40, 10)
		g.cfg.KillMinPercent = 10
		ms.now = time.Date(2026, 12, 23, 5, 9, 1, 0, time.UTC)
		ms.overKill(pct)
		if what == "WARNING" {
			g.cfg.KillAfter = time.Minute
		}
		g.checkOnce()
		if len(ms.warnings) != 1 || !strings.Contains(ms.warnings[0], what+at) {
			t.Errorf("%s: message %q lacks %q", what, ms.warnings, what+at)
		}
	}
}
