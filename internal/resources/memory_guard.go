// Package resources provides system resource monitoring.
package resources

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"foci/internal/procinfo"
)

// MemoryGuardConfig holds parsed configuration for the memory guard.
type MemoryGuardConfig struct {
	Enabled           bool
	Interval          time.Duration // <= 0 turns the guard off, as Enabled=false does
	WarnPercent       int           // percent of total RAM
	KillPercent       int           // percent of total RAM
	KillAfter         time.Duration // how long the kill conditions must hold; <= 0: one reading is enough
	KillMinPercent    int           // smallest process worth killing, percent of total RAM
	PressureThreshold float64       // PSI avg10 minimum to act
}

func (c MemoryGuardConfig) on() bool { return c.Enabled && c.Interval > 0 }

// killChecks is how many readings the guard spreads over KillAfter. More than
// the regular interval gives, so that "the pressure lasted" is not concluded
// from two readings a minute apart.
const killChecks = 6

// WarnFunc is called when the memory warn threshold is exceeded.
// The message should be injected into the agent's warning queue.
type WarnFunc func(msg string)

// MemoryGuard monitors total memory usage by the current user and takes
// action when thresholds are exceeded under memory pressure.
//
// It kills only when a kill helps (#3525): usage and pressure have both been
// over their thresholds for KillAfter, and the largest process holds at least
// KillMinPercent of RAM. A killed test run or build is started again, so ending
// a small process adds load instead of removing it. With no such process it
// warns once.
type MemoryGuard struct {
	warnFn WarnFunc
	redact func(string) string // secrets out of a process's command line; nil: none known
	uid    int

	mu            sync.Mutex
	cfg           MemoryGuardConfig
	warnFired     bool      // warned in this episode (until usage is below WarnPercent)
	heldFired     bool      // reported "no process large enough" in this episode
	criticalSince time.Time // first of the unbroken readings that call for a kill; zero: none

	reconfigured chan struct{}
	cancel       context.CancelFunc
	done         chan struct{}

	// Overridable for testing.
	now           func() time.Time
	getMemTotalFn func() (int64, error)                           // total RAM in kB
	snapshotFn    func() ([]procinfo.Proc, error)                 // the process table
	getPressureFn func() (float64, error)                         // PSI memory avg10
	candidatesFn  func([]procinfo.Proc, int, int) []procinfo.Proc // the processes that are foci's to kill
	footprintFn   func(pid int) (int64, error)                    // memory held in kB, swapped included
	describeFn    func(pid int, procs []procinfo.Proc) string
	killProcessFn func(pid int) error // SIGTERM then SIGKILL
}

// NewMemoryGuard creates a memory guard. warnFn is called for warning
// injection into the agent session. redact removes known secret values from a
// killed process's command line.
func NewMemoryGuard(cfg MemoryGuardConfig, warnFn WarnFunc, redact func(string) string) *MemoryGuard {
	g := &MemoryGuard{
		cfg:           cfg,
		warnFn:        warnFn,
		redact:        redact,
		uid:           os.Getuid(),
		reconfigured:  make(chan struct{}, 1),
		now:           time.Now,
		getMemTotalFn: procinfo.MemTotalKB,
		snapshotFn:    procinfo.Snapshot,
		getPressureFn: platformPressure,
		candidatesFn:  platformCandidates,
		footprintFn:   procinfo.FootprintKB,
		killProcessFn: killProcess,
	}
	g.describeFn = g.describe
	return g
}

// Start launches the background check goroutine. It runs while the guard is
// off too, so that Configure can turn it on.
func (g *MemoryGuard) Start(ctx context.Context) {
	monCtx, cancel := context.WithCancel(ctx)
	g.cancel = cancel
	g.done = make(chan struct{})
	g.logSettings("started")

	go func() {
		defer close(g.done)
		timer := time.NewTimer(0)
		defer timer.Stop()
		<-timer.C
		for {
			if d, on := g.nextCheck(); on {
				timer.Reset(d)
			}
			select {
			case <-timer.C:
				g.checkOnce()
			case <-g.reconfigured:
				timer.Stop()
			case <-monCtx.Done():
				return
			}
		}
	}()
}

// Stop stops the guard and waits for the goroutine to exit.
func (g *MemoryGuard) Stop() {
	if g.cancel != nil {
		g.cancel()
	}
	if g.done != nil {
		<-g.done
	}
}

// Configure applies new settings to the running guard. Its state starts
// afresh: conditions judged by the old thresholds say nothing about the new.
func (g *MemoryGuard) Configure(cfg MemoryGuardConfig) {
	g.mu.Lock()
	changed := g.cfg != cfg
	if changed {
		g.cfg = cfg
		g.resetLocked()
	}
	g.mu.Unlock()
	if !changed {
		return
	}
	g.logSettings("reconfigured")
	select {
	case g.reconfigured <- struct{}{}:
	default: // the loop has a wake-up pending and will read this config
	}
}

func (g *MemoryGuard) logSettings(event string) {
	g.mu.Lock()
	c := g.cfg
	g.mu.Unlock()
	memory_guardLog.Infof("%s (enabled=%v, interval=%v, warn=%d%%, kill=%d%% for %v, min process=%d%%, pressure_threshold=%.1f)",
		event, c.on(), c.Interval, c.WarnPercent, c.KillPercent, c.KillAfter, c.KillMinPercent, c.PressureThreshold)
}

func (g *MemoryGuard) resetLocked() {
	g.warnFired, g.heldFired, g.criticalSince = false, false, time.Time{}
}

// nextCheck returns the time to the next check, and false when the guard is
// off. While kill conditions are building up the checks come closer together.
func (g *MemoryGuard) nextCheck() (time.Duration, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.cfg.on() {
		return 0, false
	}
	d := g.cfg.Interval
	if !g.criticalSince.IsZero() && g.now().Sub(g.criticalSince) < g.cfg.KillAfter {
		d = min(d, max(g.cfg.KillAfter/killChecks, time.Second))
	}
	return d, true
}

// reading is one look at the system: usage, pressure and the process table
// all from the same moment, so a kill is judged on the table it was called
// for (#2440: a second scan found the hog gone and a bystander largest).
type reading struct {
	totalKB, userKB int64
	selfMB          int64 // foci-gw itself; -1: not in the table
	pct, pressure   float64
	procs           []procinfo.Proc
}

func (r reading) String() string {
	return fmt.Sprintf("user RSS %dMB / %dMB (%.1f%%, self %dMB), pressure=%.1f", r.userKB/1024, r.totalKB/1024, r.pct, r.selfMB, r.pressure)
}

// checkOnce runs a single check cycle.
func (g *MemoryGuard) checkOnce() {
	g.mu.Lock()
	cfg := g.cfg
	g.mu.Unlock()
	if !cfg.on() {
		return
	}

	totalKB, err := g.getMemTotalFn()
	if err != nil {
		memory_guardLog.Warnf("read memtotal: %v", err)
		return
	}
	procs, err := g.snapshotFn()
	if err != nil {
		memory_guardLog.Debugf("read process table: %v", err)
		return
	}
	r := reading{totalKB: totalKB, selfMB: -1, procs: procs}
	for _, p := range procs {
		if p.UID == g.uid {
			r.userKB += p.RSSKB
		}
		if p.PID == os.Getpid() {
			r.selfMB = p.RSSKB / 1024
		}
	}
	r.pct = float64(r.userKB) / float64(totalKB) * 100

	// Below warn: the episode is over.
	if int(r.pct) < cfg.WarnPercent {
		g.mu.Lock()
		if g.warnFired {
			memory_guardLog.Infof("user RSS %dMB (%.1f%%, self %dMB) back below warn threshold", r.userKB/1024, r.pct, r.selfMB)
		}
		g.resetLocked()
		g.mu.Unlock()
		return
	}

	// Above warn: check pressure before acting. A failed reading does not say
	// the pressure lasted, so it breaks the run like a low one.
	r.pressure, err = g.getPressureFn()
	if err != nil || r.pressure < cfg.PressureThreshold {
		g.mu.Lock()
		g.criticalSince = time.Time{}
		g.mu.Unlock()
		if err != nil {
			memory_guardLog.Debugf("read pressure: %v (skipping action)", err)
		} else {
			memory_guardLog.Debugf("%s: above threshold but pressure below %.1f, no action", r, cfg.PressureThreshold)
		}
		return
	}

	now := g.now()
	g.mu.Lock()
	if g.cfg != cfg { // reconfigured meanwhile: this reading was judged by old settings
		g.mu.Unlock()
		return
	}
	over := int(r.pct) >= cfg.KillPercent
	switch {
	case !over:
		g.criticalSince = time.Time{}
	case g.criticalSince.IsZero():
		g.criticalSince = now
	}
	kill := over && now.Sub(g.criticalSince) >= cfg.KillAfter
	warn := !kill && !g.warnFired
	if warn {
		g.warnFired = true
	}
	g.mu.Unlock()

	if kill {
		g.doKill(cfg, r)
		return
	}
	if warn {
		msg := fmt.Sprintf("%s%s exceeds %d%% threshold", g.headline("WARNING"), r, cfg.WarnPercent)
		memory_guardLog.Warnf("%s", msg)
		g.notify(msg)
	}
}

// headline starts a message with what happened and when: a warning can reach a
// chat minutes later, and the reader would take that for the time of the event.
func (g *MemoryGuard) headline(what string) string {
	return "system memory " + what + " at " + g.now().Format("2006-01-02 15:04:05 MST") + ": "
}

func (g *MemoryGuard) notify(msg string) {
	if g.warnFn != nil {
		g.warnFn(msg)
	}
}

// doKill ends the process of foci's that holds the most memory, or reports
// once per episode that none is large enough for that to help.
func (g *MemoryGuard) doKill(cfg MemoryGuardConfig, r reading) {
	var victim procinfo.Proc
	var victimKB int64
	for _, p := range g.candidatesFn(r.procs, g.uid, os.Getpid()) {
		kb, err := g.footprintFn(p.PID)
		if err != nil {
			continue // gone since the reading
		}
		if kb > victimKB {
			victim, victimKB = p, kb
		}
	}
	victimPct := float64(victimKB) / float64(r.totalKB) * 100
	conditions := fmt.Sprintf("%s (threshold %.1f), kill at %d%% after %v", r, cfg.PressureThreshold, cfg.KillPercent, cfg.KillAfter)

	if victim.PID == 0 || victimPct < float64(cfg.KillMinPercent) {
		g.mu.Lock()
		reported := g.heldFired
		g.heldFired, g.warnFired = true, true
		g.mu.Unlock()
		if reported {
			return
		}
		largest := "foci has no process to kill"
		if victim.PID != 0 {
			largest = fmt.Sprintf("the largest is %s (pid %d, %dMB, %.1f%% of RAM), under the %d%% minimum",
				g.clean(victim.Comm), victim.PID, victimKB/1024, victimPct, cfg.KillMinPercent)
		}
		msg := fmt.Sprintf("%s%s — nothing killed: %s", g.headline("CRITICAL"), conditions, largest)
		memory_guardLog.Errorf("%s", msg)
		g.notify(msg)
		return
	}

	msg := fmt.Sprintf("%s%s — killing %s (pid %d, %dMB, %.1f%% of RAM, %dMB of it resident)%s",
		g.headline("KILL"), conditions, g.clean(victim.Comm), victim.PID, victimKB/1024, victimPct, victim.RSSKB/1024, g.describeFn(victim.PID, r.procs))
	memory_guardLog.Errorf("%s", msg)
	g.notify(msg)

	if err := g.killProcessFn(victim.PID); err != nil {
		memory_guardLog.Errorf("kill pid %d: %v", victim.PID, err)
	}
	// The next kill needs the conditions to hold again without this process.
	g.mu.Lock()
	g.warnFired, g.criticalSince = true, time.Time{}
	g.mu.Unlock()
}

// readMemoryPressure reads PSI memory avg10 from procDir/pressure/memory.
// Format: "some avg10=X.XX avg60=... avg300=... total=..."
func readMemoryPressure(procDir string) (float64, error) {
	data, err := os.ReadFile(filepath.Join(procDir, "pressure", "memory"))
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "some ") {
			continue
		}
		for _, field := range strings.Fields(line) {
			if strings.HasPrefix(field, "avg10=") {
				return strconv.ParseFloat(field[6:], 64)
			}
		}
	}
	return 0, fmt.Errorf("avg10 not found in /proc/pressure/memory")
}

// killProcess sends SIGTERM, waits 5s, then SIGKILL if the process still exists.
func killProcess(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("find process %d: %w", pid, err)
	}

	if err := proc.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("SIGTERM pid %d: %w", pid, err)
	}
	memory_guardLog.Infof("sent SIGTERM to pid %d", pid)

	// Wait up to 5s for the process to exit
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := proc.Signal(syscall.Signal(0)); err != nil {
			// Process is gone
			memory_guardLog.Infof("pid %d exited after SIGTERM", pid)
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}

	// Still alive — SIGKILL
	if err := proc.Signal(syscall.SIGKILL); err != nil {
		// May already be gone
		if err := proc.Signal(syscall.Signal(0)); err != nil {
			memory_guardLog.Infof("pid %d exited before SIGKILL", pid)
			return nil
		}
		return fmt.Errorf("SIGKILL pid %d: %w", pid, err)
	}
	memory_guardLog.Warnf("sent SIGKILL to pid %d (did not exit within 5s)", pid)
	return nil
}
