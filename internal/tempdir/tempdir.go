// Package tempdir provides the canonical temp directory for foci.
// All temp files created by foci live under /tmp/foci/ to avoid scattering
// files throughout /tmp.
package tempdir

import (
	"fmt"
	"os"
	"sync"
	"testing"
)

const (
	// Root is the preferred base temp directory for all foci temp files.
	Root = "/tmp/foci"

	// Spawn is the temp directory for spawn isolation sandboxes.
	Spawn = Root + "/spawn"

	// EnvOverride names the environment variable that, when set, overrides
	// the temp root entirely. The Makefile test targets set it to the
	// per-run TESTDIR (alongside TMPDIR) so test runs are hermetic: on a
	// host where a live foci install owns /tmp/foci, the daemon's private
	// subdirs (session-env, …) reject other users' writes —
	// and tests must never write into a live install's state regardless.
	// Also the supported way to run two foci instances on one host without
	// sharing a temp root.
	EnvOverride = "FOCI_TMPDIR"
)

var (
	resolveOnce sync.Once
	resolved    string // effective root, set by resolveOnce
)

// resolve determines the effective root directory, once per process.
func resolve() string {
	resolveOnce.Do(func() {
		override := os.Getenv(EnvOverride)
		resolved = resolveRoot(override)
		guardLiveRootInTest(override, resolved)
	})
	return resolved
}

// guardLiveRootInTest panics loudly the one time a test binary is about to
// use the resolved root as the SHARED production /tmp/foci with no override
// set — see #1510. That combination means a bare `go test ./...` (no
// Makefile, no FOCI_TMPDIR) is about to write test fixtures into a real
// foci install's live state, exactly like the 289 orphaned
// foci-spill-*.tmp fixtures the #1502 audit found sitting in production.
//
// `testing.Testing()` is the discriminator: it's true in any test binary
// (unlike a build-tag or env-var scheme, it needs no cooperation from the
// calling package) and, called here — lazily, on first resolution inside a
// test/production function body rather than from a package-level init() —
// it's reliably populated: init()-time detection is unsafe because
// testing.Testing() depends on state the testing package sets up in
// Init/MainStart, which may not have run yet during a dependency's package
// init (verified: this must NOT be hoisted into an init() in this file).
//
// Only the exact shared Root triggers this. An explicit FOCI_TMPDIR
// override (wherever it points — even back at Root itself, since that's a
// deliberate choice), the per-uid fallback (/tmp/foci-<uid>, used only when
// Root itself isn't writable), and os.TempDir() are all legitimate under
// test and must not panic.
func guardLiveRootInTest(override, resolvedRoot string) {
	if !testing.Testing() {
		return
	}
	if resolvedRoot != Root {
		return // per-uid fallback, os.TempDir(), or an override pointing elsewhere
	}
	// Deliberately NOT exempting "an override was set": resolveRoot degrades an
	// UNUSABLE override (typo, deleted dir, wrong perms) by falling through to
	// the shared Root, so exempting on `override != ""` would let a broken
	// FOCI_TMPDIR silently write into a live install — the exact failure this
	// guard exists to prevent, and likelier in CI than an unset var. The
	// resolved root is the only thing that matters: under test, landing on the
	// shared root is never acceptable, however we got there.
	cause := fmt.Sprintf("%s is unset", EnvOverride)
	if override != "" {
		cause = fmt.Sprintf("%s=%q is unusable (unwritable or missing) and fell through the ladder", EnvOverride, override)
	}
	// The whole remedy goes on the FIRST line — the one prefixed by "panic: ".
	// Anything below it is invisible to the usual ways this output gets read:
	// a grep for '^(--- FAIL|FAIL|ok)', or `make test`'s own failure summary.
	// Those show only Go's "--- FAIL: <arbitrary test>" line, which is how this
	// got misread as a flaky test in an unrelated package (2026-08-15).
	panic(fmt.Sprintf(
		"tempdir: ENVIRONMENT ERROR, NOT A TEST FAILURE — iterating on one package? run `make "+
			"test-one PKG=./internal/<pkg>/ [RUN=<Name>]`; whole suite: `make test`. Never a bare "+
			"`go test`. The test named in the --- FAIL: line is NOT at fault; this guard fires in "+
			"whichever test resolves a temp root first, so that name is arbitrary. Do not debug it, "+
			"and do not read it as a flake.\n\n"+
			"Cause: the run resolved the temp root to the LIVE shared root %s because %s, which "+
			"would write test fixtures into a real foci install's state. `make test`/`make "+
			"integration`/`make test-one` all set %s for you.\n\n"+
			"Bypassing make entirely (rare) still needs a scratch root set by hand:\n\n"+
			"    %s=$(mktemp -d) go test ./internal/<pkg>/\n",
		Root, cause, EnvOverride, EnvOverride))
}

// resolveRoot walks the root ladder: the override (when set and usable),
// then the shared Root (created with rootMode; the mode that results is
// narrower than requested — see rootMode), then a per-uid fallback if Root isn't
// writable (created private to that uid — see privateMode, nothing else
// legitimately needs to write there), then the OS temp dir as a last
// resort. An unusable override falls through to the ladder rather than
// failing — a bad FOCI_TMPDIR degrades to default behaviour instead of
// breaking every temp write.
func resolveRoot(override string) string {
	if override != "" {
		if dir := probeDir(override, privateMode); dir != "" {
			return dir
		}
	}
	if dir := probeDir(Root, rootMode); dir != "" {
		return dir
	}
	if dir := probeDir(fmt.Sprintf("/tmp/foci-%d", os.Getuid()), privateMode); dir != "" {
		return dir
	}
	return os.TempDir()
}

// rootMode is the mode requested for the shared temp root when this process
// creates it (MkdirAll only ever applies a mode on actual creation — an
// already-existing dir keeps whatever ops set up out-of-band, e.g. an ACL).
// It is a REQUEST, not the outcome. Under the gateway's umask 0022 the 02775
// request becomes 0755, and Linux mkdir(2) drops S_ISGID from the requested
// mode, so the dir is created `drwxr-xr-x`, not setgid + group-writable; no
// chmod follows. Observed on the NUC 2026-12-06: /tmp/foci, /tmp/foci/spawn
// and /var/tmp/foci are all drwxr-xr-x foci:foci (#3309). The older claim of
// `drwxrwsr-x` (#1501) is stale. This is safe only while every writer is the
// same uid (the gateway and its crontab jobs all run as foci); a second uid
// would need an explicit chmod or an ACL set out-of-band. Requesting 1777
// (world-writable) was rejected because, on a fresh install, it handed any
// local user a symlink-plant target against every predictable-path writer
// under the root.
const rootMode = 0o2775

// privateMode is the mode for a temp root that is legitimately single-uid
// (the FOCI_TMPDIR override, and the per-uid /tmp/foci-<uid> fallback used
// only when the shared Root isn't writable). Nothing else needs access, so
// there's no reason to widen it beyond the owner.
const privateMode = 0o700

// probeDir tries to create dir (with mode, applied only if this call is the
// one that actually creates it — see os.MkdirAll) and write a temp file in
// it. Returns dir if writable, empty string otherwise.
func probeDir(dir string, mode os.FileMode) string {
	if err := os.MkdirAll(dir, mode); err != nil {
		return ""
	}
	f, err := os.CreateTemp(dir, ".probe-*")
	if err != nil {
		return ""
	}
	_ = f.Close()
	_ = os.Remove(f.Name())
	return dir
}

// Dir returns the effective root after ensuring it exists and is writable.
func Dir() string {
	return resolve()
}

// SpawnDir returns the spawn subdirectory after ensuring it exists.
func SpawnDir() string {
	root := resolve()
	dir := root + "/spawn"
	// Same rootMode caveat as resolveRoot: MkdirAll only applies this on
	// actual creation, and the umask and mkdir(2) turn 02775 into 0755, so the
	// live spawn/ dir is drwxr-xr-x (#3309).
	_ = os.MkdirAll(dir, rootMode)
	return dir
}

// Mkdir creates a temp directory under the foci temp root.
func Mkdir(pattern string) (string, error) {
	return os.MkdirTemp(Dir(), pattern)
}

// Create creates a temp file under the foci temp root.
func Create(pattern string) (*os.File, error) {
	return os.CreateTemp(Dir(), pattern)
}

// CreateKept creates a file named by pattern (os.CreateTemp syntax) in the
// keep directory of class (see keep.go): a debugging artifact that must
// survive a reboot.
func CreateKept(class, pattern string) (*os.File, error) {
	return os.CreateTemp(KeepDir(class), pattern)
}

// SpawnMkdir creates a temp directory under the spawn subdirectory.
func SpawnMkdir(pattern string) (string, error) {
	return os.MkdirTemp(SpawnDir(), pattern)
}
