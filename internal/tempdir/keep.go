package tempdir

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The keep root holds debugging artifacts that a later investigation reads:
// spilled tool results, spawn results and nightly run logs (#3204). /tmp is
// cleared on every boot, and power cuts on the live host are frequent, so the
// evidence for a rare failure used to vanish before anyone read it (#3147).
// /var/tmp survives a reboot. Each class of artifact gets its own directory,
// <KeepRoot>/<class>, and every class is kept for KeepRetention (Dick,
// 2026-12-01: "/var/tmp/foci/<class>", "14 days, all classes").
//
// Nothing prunes /var/tmp on the live host (no systemd-tmpfiles age rule), so
// foci ages these files out itself: see SweepKeep. Scratch (exec sockets,
// funcs files, locks, browser/send/mermaid temps) stays under Root.
const (
	// KeepRoot is the preferred base directory for kept artifacts.
	KeepRoot = "/var/tmp/foci"

	// KeepRetention is how long a kept artifact lives before SweepKeep
	// removes it.
	KeepRetention = 14 * 24 * time.Hour

	// keepDirName names the keep subdirectory of the temp root, used instead
	// of KeepRoot when FOCI_TMPDIR is set (tests, a second instance), so such
	// a run never writes into the live install's kept artifacts. CleanStale
	// does not wipe it.
	keepDirName = "keep"

	// ClassSpawnResults is the class of oversize tool results written by a
	// one-shot spawn (internal/tools/spawn.go spawnGuardResult).
	ClassSpawnResults = "spawn-results"

	// ClassToolResults is the class of oversize tool results spilled by the
	// agent's result guard and by the shell and http_request spill writers.
	// Its default location is tools.temp_dir's default.
	ClassToolResults = "tool-results"
)

// KeepRootDir returns the effective keep root after ensuring it exists:
//   - with FOCI_TMPDIR set, <temp root>/keep, so the run stays hermetic;
//   - else KeepRoot, requested with rootMode like Root (the result is 0755:
//     umask 0022 and mkdir(2) drop the group-write and setgid bits, #3309);
//   - else a per-uid /var/tmp/foci-<uid> when KeepRoot is not writable;
//   - else <temp root>/keep as a last resort (lost at boot, but still kept
//     across gateway restarts and still swept).
//
// Resolved once per process, like Dir(). Under `go test` with no FOCI_TMPDIR
// this panics through resolve()'s guard (#1510): a test must never write into
// the live kept artifacts.
func KeepRootDir() string {
	keepOnce.Do(func() { keepResolved = resolveKeepRoot() })
	return keepResolved
}

var (
	keepOnce     sync.Once
	keepResolved string
)

func resolveKeepRoot() string {
	tmpRoot := resolve()
	if os.Getenv(EnvOverride) != "" {
		return ensureKeepFallback(tmpRoot)
	}
	if dir := probeDir(KeepRoot, rootMode); dir != "" {
		return dir
	}
	if dir := probeDir(fmt.Sprintf("/var/tmp/foci-%d", os.Getuid()), privateMode); dir != "" {
		return dir
	}
	return ensureKeepFallback(tmpRoot)
}

func ensureKeepFallback(tmpRoot string) string {
	dir := filepath.Join(tmpRoot, keepDirName)
	_ = os.MkdirAll(dir, rootMode)
	return dir
}

// KeepDir returns <keep root>/<class> after ensuring it exists. On failure to
// create it the path is still returned; the writer's own create reports the
// error.
func KeepDir(class string) string {
	dir := filepath.Join(KeepRootDir(), class)
	_ = os.MkdirAll(dir, rootMode)
	return dir
}

// SweepResult counts one SweepKeep pass.
type SweepResult struct {
	Removed int   // files removed
	Bytes   int64 // bytes those files held
	Failed  int   // expired files that could not be removed
}

// SweepKeep removes every regular file older than maxAge directly inside each
// class directory of root. It does not descend further and never removes a
// directory, so a class directory set up by hand keeps its owner and mode.
// Errors are counted, never fatal: a file owned by another uid (a nightly
// script's log) may not be removable by this process.
func SweepKeep(root string, maxAge time.Duration) SweepResult {
	var res SweepResult
	classes, err := os.ReadDir(root)
	if err != nil {
		return res
	}
	cutoff := time.Now().Add(-maxAge)
	for _, c := range classes {
		if !c.IsDir() {
			continue
		}
		r := sweepDir(filepath.Join(root, c.Name()), "*", cutoff)
		res.Removed += r.Removed
		res.Bytes += r.Bytes
		res.Failed += r.Failed
	}
	return res
}

// SweepFiles removes regular files matching pattern directly inside dir whose
// modification time is older than maxAge. Used for a configured directory
// (tools.temp_dir) that may hold other files, so only foci's own names match.
func SweepFiles(dir, pattern string, maxAge time.Duration) SweepResult {
	return sweepDir(dir, pattern, time.Now().Add(-maxAge))
}

func sweepDir(dir, pattern string, cutoff time.Time) SweepResult {
	var res SweepResult
	matches, err := filepath.Glob(filepath.Join(dir, pattern))
	if err != nil {
		return res
	}
	for _, path := range matches {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || !info.ModTime().Before(cutoff) {
			continue
		}
		if os.Remove(path) != nil {
			res.Failed++
			continue
		}
		res.Removed++
		res.Bytes += info.Size()
	}
	return res
}
