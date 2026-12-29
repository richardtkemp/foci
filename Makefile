VERSION ?= $(shell git -c safe.directory=$(CURDIR) describe --tags --always --dirty 2>/dev/null || echo dev)
GIT_COMMIT ?= $(shell git -c safe.directory=$(CURDIR) rev-parse --short HEAD 2>/dev/null || echo unknown)
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# macOS: the recipes and scripts below are written for GNU coreutils, sed,
# grep, findutils, tar, awk and util-linux flock. On a Mac those come from
# Homebrew (`make macos-deps`) and are put FIRST on PATH, here and (via
# DARWIN_TOOL_PATH) on the sealed test PATH in scripts/seal-test.sh. /tmp is a
# symlink to /private/tmp there, so the test root is the resolved path: tests
# that compare a resolved path against TMPDIR then agree.
UNAME_S := $(shell uname -s)
ifeq ($(UNAME_S),Darwin)
BREW_PREFIX ?= $(shell brew --prefix 2>/dev/null || echo /opt/homebrew)
DARWIN_TOOL_PATH := $(BREW_PREFIX)/opt/coreutils/libexec/gnubin:$(BREW_PREFIX)/opt/gnu-sed/libexec/gnubin:$(BREW_PREFIX)/opt/grep/libexec/gnubin:$(BREW_PREFIX)/opt/findutils/libexec/gnubin:$(BREW_PREFIX)/opt/gnu-tar/libexec/gnubin:$(BREW_PREFIX)/opt/gawk/libexec/gnubin:$(BREW_PREFIX)/bin:$(BREW_PREFIX)/sbin
export DARWIN_TOOL_PATH
# Apple's /usr/bin/sqlite3 fails `-readonly` opens of WAL databases that
# Homebrew's sqlite handles; scripts and tests need the latter AHEAD of /usr/bin.
DARWIN_TOOL_PATH_FIRST := $(BREW_PREFIX)/opt/sqlite/bin
export DARWIN_TOOL_PATH_FIRST
export PATH := $(DARWIN_TOOL_PATH_FIRST):$(DARWIN_TOOL_PATH):$(PATH)
FGW_ROOT := /private/tmp/fgw
# Apple ships GNU make 3.81, whose $(shell) does not see the exported PATH
# above, so the two $(shell) uses that need GNU behaviour name it directly:
# BSD mktemp rejects a suffix after the X's, and macOS has no nproc.
MKTEMP := $(BREW_PREFIX)/opt/coreutils/libexec/gnubin/mktemp
# go test -p on the Mac: at most 8 (foci_todo #2546). Full-suite runs at -p 18 on an
# 18-core Mac stalled helper-start tests 2-8.7 s and were no faster than -p 8.
NPROC := $(shell n=$$(sysctl -n hw.ncpu 2>/dev/null || echo 4); [ $$n -gt 8 ] && echo 8 || echo $$n)
# lint on the Mac analyses the LINUX build (production), not darwin: the
# analysers load packages for this GOOS/GOARCH. foci is pure Go (no cgo), so the
# analysis is the same one the NUC runs. Only the analysers get it: the find-*
# helper binaries are built and run natively.
# LINT_GOTOOLCHAIN: the Go the analysers load packages with. mk/remote.mk's
# remote-lint passes the dispatching host's own `go env GOVERSION`, so the Mac
# lints with the NUC's Go, not Homebrew's newer one: golangci-lint v1.64.8
# could not read Go 1.27 export data (every file failed typecheck, "export data
# version 5 is greater than maximum supported version 2"; #2544), and that
# mismatch is the >12 GB lint of #2501. v2 (#3279) was not tried without this.
# go fetches the toolchain on first use.
# A bare local-lint on the Mac (not dispatched) uses the default below, the
# NUC's Go: keep it equal to `go env GOVERSION` on the NUC when that changes.
LINT_GOTOOLCHAIN ?= go1.26.10
LINT_ENV := GOOS=linux GOARCH=amd64$(if $(LINT_GOTOOLCHAIN), GOTOOLCHAIN=$(LINT_GOTOOLCHAIN))
else
LINT_ENV :=
FGW_ROOT := /tmp/fgw
MKTEMP := mktemp
endif

GOBIN ?= $(shell go env GOPATH)/bin
# Pinned at Makefile-parse time, under the REAL $HOME — not inside a recipe,
# where the test/coverage targets below override HOME to a per-run scratch dir
# (see TESTDIR/home). GOCACHE/GOMODCACHE/GOPATH default to $HOME-relative paths
# (~/.cache/go-build, ~/go/pkg/mod), so an unpinned recipe would have the HOME
# override silently drag the build+module cache into the scratch dir too — empty
# on every run, forcing a full cold rebuild, then deleting it with $(TESTDIR).
# Exporting these alongside HOME on each go test line keeps the shared caches
# (warm, reused across runs) while still sandboxing $HOME's dotfiles/state.
GOCACHE_PIN    := $(shell go env GOCACHE)
GOMODCACHE_PIN := $(shell go env GOMODCACHE)
GOPATH_PIN     := $(shell go env GOPATH)
# go test -p on Linux: 1.5 x the cores (foci_todo #2551). The suite waits on
# timers, sockets and child processes as much as it computes, so -p = cores left
# cores idle. On the 4-core NUC (2026-10-24, two full runs each): -p 4 45-46 s,
# -p 6 38.5-39 s, -p 8 41.5-43.5 s. A command-line NPROC=N still sets -p N.
NPROC ?= $(shell n=$$(nproc 2>/dev/null || echo 4); echo $$(( n * 3 / 2 )))
# -parallel ceiling for L2 integration tests. Set well above the real
# governor — the weighted budget in internal/testharness/parallel.go
# (loadPerCPU * NumCPU) — so the flag never binds before the semaphore.
# Scales with the host; the semaphore caps actual concurrency.
IPARALLEL := $(shell expr $(NPROC) \* 8)

LDFLAGS = -s -w -X main.version=$(VERSION) \
          -X main.gitCommit=$(GIT_COMMIT) \
          -X main.buildTime=$(BUILD_TIME)

# No cgo, for every go build/test/vet/lint recipe below. Nothing in this repo
# imports "C" (SQLite is modernc, pure Go), but with CGO_ENABLED=1 the net and
# os/user packages link runtime/cgo — and a cgo-linked binary makes
# syscall.AllThreadsSyscall return ENOTSUP, which procx.clearAmbientCaps needs
# to strip ambient CAP_SETGID from EVERY OS thread before spawning children
# (#2007; see internal/procx/cap_linux.go). With cgo the gateway fails closed at
# startup; test binaries must match so TestClearAmbientCaps exercises the real
# path. The remote-build check already builds CGO_ENABLED=0.
export CGO_ENABLED = 0

# No DWARF debug info in any binary this Makefile builds (Dick, 2026-10-12: no
# debugger is used). Linking the cmd/foci-gw test binary took 5.1 s with it and
# 3.0 s without (make bench-test-build). GOFLAGS reaches every go command a
# recipe runs, including the go build calls inside tests (TestMain, the
# testharness) and golangci-lint/deadcode. A command's own -ldflags replaces
# it: the release LDFLAGS above already carry -s -w. Added once, so a sub-make
# that inherits it does not append it again.
ifeq (,$(filter -ldflags=-w,$(GOFLAGS)))
export GOFLAGS := $(strip $(GOFLAGS) -ldflags=-w)
endif

# GOFLAGS=-race on a test target runs the race detector (#2881). On Linux the
# detector needs cgo, so the local test bodies and integration switch it on for
# that run (macOS needs no cgo for it). Only these three: a foci-gw built with
# cgo fails closed at startup when it holds a security group (above), so build
# and every other target keep CGO_ENABLED=0, and -race there stops with go's own
# "-race requires cgo". The L2 harness's gateway builds with this same
# environment (#2909); it holds no security group, and its config has
# skip_security_checks. A dispatched run gets GOFLAGS through REMOTE_FWD_VARS
# (mk/remote.mk).
ifneq (,$(filter -race,$(GOFLAGS)))
ifneq ($(UNAME_S),Darwin)
local-test-one local-test integration: export CGO_ENABLED = 1
endif
endif

# CI test-history hook: CI_HOOK is the path to the shared results CSV.
# Row shape (6 cols): time,repo,commit,target,pass|fail,failing-test-names
# Column 6 (foci_todo #1754) is '|'-joined failing test names, empty on pass, so
# "when did THIS test last pass?" is answerable from the durable record rather
# than from /tmp artefacts aged at 30 days. Every suite INVOCATION appends its
# own row, so a retried run leaves BOTH the failing and the passing attempt in
# the history instead of only the final outcome.
# (time,project,commit,target,result). When set it enables per-run recording in
# the test/integration targets below; unset (e.g. a fresh clone) records nothing.
# Lives in a machine-local .ci.mk (gitignored), inherited by every worktree via
# git-common-dir so all local runs record into one central store.
-include $(shell git rev-parse --git-common-dir 2>/dev/null)/../.ci.mk
-include .ci.mk

# Remote (Mac) offload: .remote.mk, the reachability probe, and the
# remote-if-available dispatch of test-one and vet (#2525). Included here,
# before any recipe, so its probe settings exist when the probe expands.
include mk/remote.mk

# Every plain cmd/<name> → bin/<name> binary shares one recipe (see $(SIMPLE_BINS)
# below); adding another is a one-word change here, not a copy of the rule.
# Defined ABOVE .PHONY because .PHONY expands its prerequisites immediately —
# referencing it before this assignment would silently expand to nothing.
SIMPLE_BINS := foci-gw foci foci-call foci-cc-hook foci-codex-hook foci-bitwarden

# Run right after acquiring /tmp/heavy in every NON-gradle heavy target: stops this
# user's idle Gradle/Kotlin daemons, which outlive a foci-client build's hold on the
# same lock (~6 GB resident). Absent script (another host) = no-op.
REAP_GRADLE = { [ -f /home/foci/shared/scripts/heavy-lock-reap-gradle.sh ] && bash /home/foci/shared/scripts/heavy-lock-reap-gradle.sh 9<&- ; true; };

# The file the heavy lock flocks (build, test, test-one, integration, vet, lint).
# Always /tmp/heavy on this host. The remote-* targets set it for the Mac's make
# (mk/remote.mk, #2526): the build host's shared lock on a host with a build
# lock, a per-worktree file on a host without one.
HEAVY_LOCK_PATH ?= /tmp/heavy

# The heavy lock of the test targets (test, test-one, integration), foci_todo #2396.
# Default (FGW_HEAVY_LOCK unset): every run takes /tmp/heavy up front, as below.
# FGW_HEAVY_LOCK=external: the CALLER handles locking for the runs the Go cache can
# cover (`test`, `test-one` without COUNT): this Makefile neither takes the lock nor
# runs REAP_GRADLE (which must only run under the lock). The caller's build-cache
# helper takes /tmp/heavy itself, on the first cache miss. Runs the cache cannot
# cover (`integration`, COUNT=N, seal-test.sh's diagnostic re-runs) still lock up
# front, and say so to everything they start with HEAVY_LOCK_HELD=/tmp/heavy, so a
# helper below them does not wait on a lock its own ancestor holds.
FGW_HEAVY_LOCK ?=
FGW_TESTDIR ?=
FGW_SRCLINK ?=
ifneq ($(filter-out external,$(FGW_HEAVY_LOCK)),)
$(error FGW_HEAVY_LOCK must be unset or "external", not "$(FGW_HEAVY_LOCK)")
endif
ifneq ($(FGW_HEAVY_LOCK),)
# Unlocked runs must not share the per-user test dir and source symlink.
ifeq ($(and $(FGW_TESTDIR),$(FGW_SRCLINK)),)
$(error FGW_HEAVY_LOCK=external needs FGW_TESTDIR and FGW_SRCLINK: unlocked runs must not share the per-user test dir)
endif
export FGW_HEAVY_LOCK
endif
# FGW_HEAVY_ACQUIRED carries the acquisition time to scripts/seal-test.sh, which
# writes it into the run log (#2369): the log is created before the lock wait, so
# birth->that line is queue time and that line->mtime is test time.
heavy_take = echo ">>> waiting for heavy lock ($(HEAVY_LOCK_PATH); another build may be running) ... [$$(date +%T)]" >&2; flock 9; echo ">>> acquired heavy lock [$$(date +%T)]" >&2; export FGW_HEAVY_ACQUIRED=$$(date +%FT%T%z);
# $(call heavy_enter,<1 if the Go cache can cover the run>) etc.: the lock steps of one run.
heavy_lazy = $(and $(FGW_HEAVY_LOCK),$(1))
heavy_enter = $(if $(call heavy_lazy,$(1)),echo ">>> heavy lock: left to the caller (FGW_HEAVY_LOCK=external) [$$(date +%T)]" >&2;,$(heavy_take))
heavy_reap = $(if $(call heavy_lazy,$(1)),,$(REAP_GRADLE))
heavy_held = $(if $(FGW_HEAVY_LOCK),$(if $(1),,HEAVY_LOCK_HELD=$(HEAVY_LOCK_PATH) ))

.PHONY: all build cli $(SIMPLE_BINS) find-disconnected-tests find-static-config-reads find-backend-capability-bypass find-unscoped-logging find-wiring-drift find-metadata-key-literals find-metadata-key-registry-drift find-misplaced-doc-comments llbox local-test test-linux-compile local-test-one integration coverage coverage-report coverage-html coverage-check local-vet local-lint lint-unlocked lint-fix lint-dupl lint-static-config verify-persistence check bench-test-build land clean setup-hooks

all: $(SIMPLE_BINS) nosgid find-disconnected-tests find-static-config-reads find-backend-capability-bypass find-unscoped-logging find-wiring-drift find-metadata-key-literals find-metadata-key-registry-drift find-misplaced-doc-comments llbox

BUILDVCS := $(shell git rev-parse --git-dir >/dev/null 2>&1 && echo true || echo false)

$(SIMPLE_BINS):
	@mkdir -p bin
	go build -buildvcs=$(BUILDVCS) -ldflags "$(LDFLAGS)" -o bin/$@ ./cmd/$@

# Back-compat aliases: both predate SIMPLE_BINS, are in muscle memory, and
# `make build` is documented in CLAUDE.md and docs/INSTALL.md.
# `build` and `vet` take the /tmp/heavy compute lock, like test/lint (Dick,
# 2026-09-23). Nothing that already holds the lock may call them (flock is not
# re-entrant across processes); deploy-build runs `make all`, not `build`.
# Every lock subshell ends `cmd 9<&- || exit $$?`, never `cmd 9<&- )`: the
# shell execs a subshell's last command, and closing fd 9 there drops the lock
# (#2229; lint-unlocked checks this).
build:
	@[ -e $(HEAVY_LOCK_PATH) ] || : > $(HEAVY_LOCK_PATH)
	@( echo ">>> waiting for heavy lock ($(HEAVY_LOCK_PATH); another build may be running) ... [$$(date +%T)]" >&2; flock 9; echo ">>> acquired heavy lock [$$(date +%T)]" >&2; $(MAKE) --no-print-directory foci-gw 9<&- || exit $$? ) 9<$(HEAVY_LOCK_PATH)
cli: foci

# nosgid.so — LD_PRELOAD shim that strips setuid/setgid bits from chmod-family
# calls (see deploy/nosgid/nosgid.c). Injected into every shell tool and backend
# via internal/preload so agent-run builds don't hit EPERM under the
# RestrictSUIDSGID=yes hardening. Skipped (with a warning) when no C compiler is
# present — internal/preload.Apply() no-ops cleanly if the .so is absent.
NOSGID_CC ?= $(or $(CC),cc)
nosgid:
	@mkdir -p bin
	@if command -v $(NOSGID_CC) >/dev/null 2>&1; then \
	    $(NOSGID_CC) -shared -fPIC -O2 -Wall -o bin/nosgid.so deploy/nosgid/nosgid.c -ldl && echo "  built bin/nosgid.so"; \
	else \
	    echo "  WARNING: no C compiler ($(NOSGID_CC)); skipping nosgid.so — setgid chmod fixup will be inactive"; \
	fi

# find-disconnected-tests is the test-side counterpart to deadcode: it
# reports Test* functions whose bodies do not (transitively, via test
# helpers in the same package) reach any identifier defined in the
# package under test. Lives in its own go.mod under scripts/ so x/tools
# stays out of foci's main module.
find-disconnected-tests:
	@mkdir -p bin
	cd scripts/find-disconnected-tests && go build -o ../../bin/find-disconnected-tests .

# find-static-config-reads flags every read of the static, non-live
# *config.ResolvedAgentConfig snapshot (a `resolved`/`Resolved`-named
# field) instead of a config.LiveValue's Load()/LiveConfig(). Discovery
# tool for the ongoing bucket A-D live-config migration; lives in its own
# go.mod for the same reason as find-disconnected-tests.
find-static-config-reads:
	@mkdir -p bin
	cd scripts/find-static-config-reads && go build -o ../../bin/find-static-config-reads .

# find-backend-capability-bypass flags code that decides what a delegated
# backend can do some way other than its declared Spec (#2154): a type
# assertion on a delegator.Delegator, a comparison against a registered
# backend name, or an import of a concrete backend package outside
# internal/delegator. Own go.mod for the same reason as the other checkers.
find-backend-capability-bypass:
	@mkdir -p bin
	cd scripts/find-backend-capability-bypass && go build -o ../../bin/find-backend-capability-bypass .

# find-unscoped-logging flags package-level log.{Debugf,Infof,Warnf,Errorf}
# ("component", ...) calls made from a method whose receiver type already owns
# a scoped logger()/Logger() — i.e. logging that bypasses the shared,
# agent/session-scoped ComponentLogger and drops the id. Lives in its own
# go.mod for the same reason as the other checkers.
find-unscoped-logging:
	@mkdir -p bin
	cd scripts/find-unscoped-logging && go build -o ../../bin/find-unscoped-logging .

# find-wiring-drift checks docs/WIRING.md's package dependency tree against
# `go list` imports, so an import change that forgets its WIRING line fails
# lint (#1995). Stdlib-only, so it lives in the main module.
find-wiring-drift:
	@mkdir -p bin
	go build -o bin/find-wiring-drift ./scripts/find-wiring-drift

# find-metadata-key-literals flags a string-literal key passed to the
# session_metadata API (Set/Get/DeleteSessionMetadata, SessionKeysWithMetadata)
# outside _test.go files: keys must be session.MetaKey* constants. Was a
# repo-walking go test in internal/session, which keyed that package's test
# cache on every .go file (#2349). Stdlib-only, so it lives in the main module.
find-metadata-key-literals:
	@mkdir -p bin
	go build -o bin/find-metadata-key-literals ./scripts/find-metadata-key-literals

# find-metadata-key-registry-drift checks internal/session's MetaKey*
# constants against the SessionMetadataKeys registry: every constant
# registered, every entry backed by a constant, no duplicates. Was a pair of
# source-parsing go tests in internal/session, which keyed that package's
# test cache on its files' modes and mtimes, so every fresh checkout re-ran
# it (#2353). Stdlib-only, so it lives in the main module.
find-metadata-key-registry-drift:
	@mkdir -p bin
	go build -o bin/find-metadata-key-registry-drift ./scripts/find-metadata-key-registry-drift

# find-misplaced-doc-comments flags a top-level doc comment whose first word
# names a DIFFERENT symbol of the same package: the sign that a new func/const
# was inserted between a doc and its declaration, gluing the doc onto the new
# symbol (#2915). gofmt, vet and golangci-lint all pass that. Walks _test.go
# files too (golangci runs with tests: false). Stdlib-only, so it lives in the
# main module.
find-misplaced-doc-comments:
	@mkdir -p bin
	go build -o bin/find-misplaced-doc-comments ./scripts/find-misplaced-doc-comments

# llbox — Landlock write-whitelist sealer, promoted from a throwaway POC
# (foci_todo #1517) into a proper repo tool for #1523. `make test`/`make
# integration` seal themselves with it BY DEFAULT via scripts/seal-test.sh;
# it degrades gracefully (warns + runs unsealed) when Landlock is
# unavailable, so it's always safe to invoke. Lives in its own go.mod for the
# same reason as the other checkers above (dependency-free, out of foci's
# main module) — see scripts/llbox/main.go for the full design.
# FGW_HEAVY_LOCK=external (#2396): built only when missing or older than its
# sources. Linking a binary is always a Go cache miss, so rebuilding it on every
# test call would make the caller's helper take the heavy lock for every call,
# fully cached or not. Default: rebuilt every time, as before.
ifeq ($(FGW_HEAVY_LOCK),external)
llbox: bin/llbox
bin/llbox: $(wildcard scripts/llbox/*.go) scripts/llbox/go.mod
	@mkdir -p bin
	cd scripts/llbox && go build -o ../../bin/llbox .
else
llbox:
	@mkdir -p bin
	cd scripts/llbox && go build -o ../../bin/llbox .
endif

# fgw_testdir makes a fresh, UNIQUE per-run test dir under /tmp/fgw (#2236).
# The name used to be <prefix>-$(date +%s): two runs started in the same
# second shared one dir AND one .log, the dir was made before the /tmp/heavy
# lock, and the first run to finish rm -rf'd it — so the second failed with
# "llbox: ... sealing setup failed: open /tmp/fgw/...: no such file". mktemp
# gives each run its own dir (and so its own $(TESTDIR).log).
fgw_testdir = $(shell mkdir -p $(FGW_ROOT) && $(MKTEMP) -d $(FGW_ROOT)/$(1)-XXXXXXXX)

# `test` and `test-one` share ONE fixed test dir per user, so Go's test-result
# cache works (Dick 2026-10-07: speed up the Fabro pipeline). go test caches a
# package's PASS keyed on the test binary plus the env vars and files the tests
# read — TMPDIR among them (t.TempDir) — so a per-run TMPDIR missed the cache
# every time. Safe to share: both targets prepare it INSIDE the /tmp/heavy
# lock, so only one run ever uses it (a dir made before the lock is what
# #2236 broke). Per user, because rich and foci both run tests and cannot
# empty each other's dir. The log stays unique per run (fgw_logfile).
# Cached results: a package re-runs only when its test binary (its code or
# anything it imports) or a file/env it read changed. To run for real — e.g.
# to check a flake — pass COUNT=N (any explicit -count bypasses the cache).
# `integration` stays uncached (-count): its tests run separately built
# binaries the cache cannot see. Every binary runs under scripts/test-memcap.sh
# (go test -exec), which passes -test.testlogfile itself so go still caches
# (foci_todo #2559; go passes it only without -exec).
# Shared ACROSS checkouts too: seal-test.sh builds tests with -trimpath (no
# checkout path in the binary) and scripts/restore-mtime.py first sets every
# unmodified tracked file to its last commit time (Go keys a file a test read
# on its mtime, and a fresh checkout writes every file "now").
# FGW_RUN_TAG (#2526): replaces the user in both shared names, for runs that do
# NOT share one heavy lock — mk/remote.mk, for a build host without a build lock,
# passes a short hash of the ssh destination and the worktree's run dir, so
# concurrent checkouts there keep apart (each keeps its own cache; checkouts no
# longer share one). The tag must therefore be unique per user on its own. It is
# short, not readable, on purpose (#2544): the test dir is every test's TMPDIR,
# and macOS caps a unix socket path at 103 bytes, so a long tag made tests'
# t.TempDir() sockets fail "bind: invalid argument". Unset here: unchanged.
FGW_RUN_TAG ?=
fgw_run_suffix := $(or $(FGW_RUN_TAG),$(shell id -un))
# On Linux the shared test dir is in RAM, /dev/shm (tmpfs), not under /tmp
# (foci_todo #2551). The tests' SQLite databases (WAL, default synchronous=FULL)
# fsync on every commit. On the NUC a full run kept its 4 cores under half busy;
# with this dir on tmpfs one run took 57.5 s against 64-65 s on disk at -p 4,
# and 48.9 s against 54 s at -p 8 (2026-10-24, one run each). Nothing a test
# can observe changes but the time an fsync takes. A top-level
# name per user (/dev/shm/fgw-run-<user>, padded below), so no shared parent dir needs a mode
# both accounts can write; the run removes it before and after, as before.
# FGW_RUN_PREFIX=<path prefix> moves it (the old place: FGW_RUN_PREFIX=/tmp/fgw/run-).
# macOS has no /dev/shm, and its fsync does not flush the disk anyway.
ifeq ($(UNAME_S),Darwin)
FGW_RUN_PREFIX ?= $(FGW_ROOT)/run-
else
FGW_RUN_PREFIX ?= $(shell [ -d /dev/shm ] && [ -w /dev/shm ] && echo /dev/shm/fgw-run- || echo $(FGW_ROOT)/run-)
endif
# On Linux the name is padded with "_" to 36 bytes, so that a unix socket path
# too long for macOS fails HERE too (foci_todo #2533). The test dir is every
# test's TMPDIR, so a test's socket path is this name plus the same rest on both.
# Linux allows 107 bytes and macOS 103, and this dir was 11 bytes shorter than
# the Mac's (/private/tmp/fgw/run-richardkemp, 32): 15 bytes of slack hid the
# error until a Mac run. 36 = 32 + 4 makes both bind the same paths (a run
# dispatched to the Mac, 29 bytes, has 3 bytes to spare).
# scripts/test-fail-summary.sh explains the bind error.
fgw_shared_testdir := $(FGW_RUN_PREFIX)$(fgw_run_suffix)
ifneq ($(UNAME_S),Darwin)
fgw_shared_testdir := $(shell printf '%-36s' '$(fgw_shared_testdir)' | tr ' ' _)
endif
# FGW_TESTDIR / FGW_SRCLINK (foci_todo #2396): a caller that runs test calls
# concurrently with other callers' (it does not hold /tmp/heavy for them, see
# FGW_HEAVY_LOCK) gives each of its runs its own test dir and source symlink.
# It also deletes them when its run ends. Unset: the shared per-user ones.
# (FGW_TESTDIR ?= and FGW_SRCLINK ?= are set with FGW_HEAVY_LOCK above.)
# go test also keys every file a test READS by its ABSOLUTE path (traced with
# GODEBUG=gocachehash=1: "open /home/rich/git/<checkout>/foci.toml.example"), so
# two checkouts never share a result for such a test. Inside the heavy lock the
# test runs from this one symlink, repointed at the current checkout, so every
# checkout presents the same path. Safe because the lock serialises all users of
# the link (one per user). The link's own mtime is pinned too: go hashes an
# Lstat of any path a test stats, and the link is recreated on every run.
fgw_srclink := $(FGW_ROOT)/src-$(fgw_run_suffix)
test_dir = $(or $(FGW_TESTDIR),$(fgw_shared_testdir))
src_link = $(or $(FGW_SRCLINK),$(fgw_srclink))
src_link_dir = $(if $(FGW_SRCLINK),mkdir -p $(dir $(FGW_SRCLINK)) && )
fgw_logfile = $(shell mkdir -p $(FGW_ROOT) && $(MKTEMP) $(FGW_ROOT)/$(1)-XXXXXXXX.log)

# `make test` seals itself under Landlock BY DEFAULT (foci_todo #1523) via
# scripts/seal-test.sh — read that script for the full design (whitelist,
# the diagnostic re-run). Degrades gracefully to unsealed (single warning
# line) when Landlock is unavailable; FOCI_TEST_UNSEALED=1 opts out
# explicitly, for debugging a test that genuinely needs to write somewhere
# odd.
# On macOS, compile-check the Linux build first, test files included (go vet
# type-checks _test.go): a gate run on the Mac cannot RUN the _linux.go code
# and tests, but must not let them stop compiling. A no-op on Linux, where the
# suite itself covers them.
# It drops -race (#2881): this cross-compile has no cgo, which Linux's -race needs,
# and a type check does not use the detector.
test-linux-compile:
ifeq ($(UNAME_S),Darwin)
	@echo ">>> test-linux-compile: GOOS=linux go vet ./... (the Linux-only files this Mac cannot run)" >&2
	GOOS=linux GOARCH=amd64 GOFLAGS='$(filter-out -race,$(GOFLAGS))' go vet ./...
endif

# COUNT=N always runs the tests (no cached result), so it is never left to a lazy lock.
test_cacheable = $(if $(COUNT),,1)

# Local body of `make test`, which dispatches to the Mac when reachable
# (mk/remote.mk); make land's gate is `make test`, so it follows.
# Go's test cache serves every package whose test binary and inputs are
# unchanged, so a re-run of an unchanged tree reports "(cached)" for them
# (foci_todo #2559). Measurement mode, every package run for real: COUNT=1
# (`make test COUNT=1`; the log header then says UNCACHED).
local-test: llbox test-linux-compile
	$(eval TESTDIR := $(test_dir))
	$(eval LOGFILE := $(call fgw_logfile,test))
	@python3 scripts/restore-mtime.py . || true
	@# /tmp/heavy serialises the test runner against any other heavy build
	@# (e.g. a concurrent `update.sh` deploy build) that holds the same lock,
	@# so they do not starve each other for CPU and memory. It is NOT a
	@# correctness tool: tests must pass under heavy load anyway (Dick,
	@# 2026-09-23).
	@# Other heavy builds should flock the same path reciprocally.
	@# Open the lock READ-ONLY (9<): /tmp is world-writable + sticky, and with
	@# fs.protected_regular=2 the kernel denies WRITE-opening a lock file there
	@# owned by the other shared account (rich vs foci). A read-only fd is exempt,
	@# and an exclusive flock on it is still mutually exclusive across users; the
	@# `|| : >` seeds the file only when missing (creator owns it, umask 0002 keeps
	@# it readable by all).
	@# The lock is held on FD 9 by THIS subshell only: `9<&-` closes it for the
	@# go test command, so go test and its spawned subprocesses (foci-gw,
	@# cc-stub) do NOT inherit the lock — a lingering child must not keep the
	@# lock held after the runner exits, or the next run would block forever.
	@# Full output → $(LOGFILE) on disk; stdout gets only the failure summary +
	@# a file ref (see the `integration` target for the rationale). $(LOGFILE)
	@# (the *result* — tiny, KB-scale) is RETAINED regardless of pass/fail, so a
	@# green run's log is still there to check what actually ran. $(TESTDIR)
	@# itself (the *bulk* — go's own build-cache workdir plus, for callers that
	@# also build helper binaries into it, their linked output) is reclaimed
	@# unconditionally right after the run: it's 100% reproducible scratch, not
	@# a result, and letting it survive is what used to fill /tmp/fgw (foci_todo
	@# #1498). The /tmp/fgw daily cron sweep (entries >24h) remains as a backstop
	@# for anything this recipe doesn't reach (e.g. an aborted run).
	@[ -e $(HEAVY_LOCK_PATH) ] || : > $(HEAVY_LOCK_PATH)
	@( $(call heavy_enter,$(test_cacheable)) rm -rf $(TESTDIR) && mkdir -p $(TESTDIR)/home && $(src_link_dir)ln -sfn $(CURDIR) $(src_link) && touch -h -d @946684800 $(src_link) && cd $(src_link) && $(call heavy_reap,$(test_cacheable)) $(call heavy_held,$(test_cacheable))TEST_TIMEOUT='$(TIMEOUT)' bash scripts/seal-test.sh unit $(TESTDIR) $(LOGFILE) $(NPROC) $(GOCACHE_PIN) $(GOMODCACHE_PIN) $(GOPATH_PIN) "" "" "" "$(COUNT)" 9<&- ; STATUS=$$? ; \
	  if [ $$STATUS -eq 0 ]; then echo "PASS — full log: $(LOGFILE)"; \
	  else echo "FAILED — full log: $(LOGFILE)"; echo "--- failures ---"; bash scripts/test-fail-summary.sh $(LOGFILE); fi ; \
	  rm -rf $(TESTDIR) ; \
	  if [ -n "$(CI_HOOK)" ]; then mkdir -p "$$(dirname "$(CI_HOOK)")" && printf '%s,foci,%s,unit,%s,%s\n' "$$(date -Is)" "$(GIT_COMMIT)" "$$([ $$STATUS -eq 0 ] && echo pass || echo fail)" "$$(bash scripts/ci-failed-tests.sh go $(LOGFILE))" >> "$(CI_HOOK)" || true; fi ; \
	  exit $$STATUS ) 9<$(HEAVY_LOCK_PATH)

# `make test-one PKG=./internal/<pkg>/ [RUN=<TestName>] [COUNT=N] [TIMEOUT=<go duration>]` — the single-package
# counterpart to `make test` for a fail-arm iteration loop (foci_todo #1709).
# `make test` has no package filter, and a bare `go test ./<pkg>/` drops the
# harness environment (FOCI_TMPDIR et al — some packages panic without it,
# #1510) and can silently diverge from the harness in other ways too, which
# is invisible right up until it produces a misleading failure (#1709's
# repro: a hand-rolled run + a "control" that shared the SAME missing env
# both failed identically, reading as a pre-existing flake). This target
# reuses scripts/seal-test.sh's env construction verbatim (same TESTENV/SEAL
# arrays as `test`/`integration`, see that script) rather than re-deriving
# it here — do NOT hand-roll FOCI_TMPDIR/GOCACHE/etc in this recipe; that is
# the exact anti-pattern #1709 exists to make unnecessary.
# Every run passes `go test -v` (foci_todo #2348), so t.Logf output reaches
# $(LOGFILE) even on a PASS (the need behind #1982's V=1) and `test`, `test-one`
# and the factory gates share one go test-cache key. V=1 is still accepted and
# does nothing.
# TIMEOUT overrides go test's per-package -timeout (default 180s x COUNT, also
# used by `make test`; foci_todo #2290) — see test_timeout in scripts/seal-test.sh.
# This is the local body; bare `make test-one` runs it on the Mac when it is
# reachable, else here (mk/remote.mk, #2525).
local-test-one: llbox
	@if [ -z "$(PKG)" ]; then echo "usage: make test-one PKG=./internal/<pkg>/ [RUN=<TestName>] [COUNT=N] [TIMEOUT=<go duration>]" >&2; exit 2; fi
	$(eval TESTDIR := $(test_dir))
	$(eval LOGFILE := $(call fgw_logfile,test-one))
	@python3 scripts/restore-mtime.py . || true
	@# Same /tmp/heavy compute lock as `test`/`integration` — see those targets
	@# for the rationale (serialises against other heavy builds; read-only lock
	@# fd so go test's children don't inherit it).
	@[ -e $(HEAVY_LOCK_PATH) ] || : > $(HEAVY_LOCK_PATH)
	@( $(call heavy_enter,$(test_cacheable)) rm -rf $(TESTDIR) && mkdir -p $(TESTDIR)/home && $(src_link_dir)ln -sfn $(CURDIR) $(src_link) && touch -h -d @946684800 $(src_link) && cd $(src_link) && $(call heavy_reap,$(test_cacheable)) $(call heavy_held,$(test_cacheable))TEST_TIMEOUT='$(TIMEOUT)' bash scripts/seal-test.sh one $(TESTDIR) $(LOGFILE) $(NPROC) $(GOCACHE_PIN) $(GOMODCACHE_PIN) $(GOPATH_PIN) $(PKG) "$(RUN)" "$(V)" "$(COUNT)" 9<&- ; STATUS=$$? ; \
	  if [ $$STATUS -eq 0 ]; then echo "PASS — full log: $(LOGFILE)"; \
	  else echo "FAILED — full log: $(LOGFILE)"; echo "--- failures ---"; bash scripts/test-fail-summary.sh $(LOGFILE); fi ; \
	  rm -rf $(TESTDIR) ; \
	  exit $$STATUS ) 9<$(HEAVY_LOCK_PATH)

# Integration tests (L2): real foci-gw subprocess against stubbed CC and
# stubbed Telegram. Build-tagged so they only run under this target — not
# as part of `make test`. See test/integration/README.md for the
# architecture, and internal/testharness/ for the scaffolding.
# Seals itself under Landlock BY DEFAULT too (#1523) — same scripts/seal-test.sh
# as `test`.
# `make integration RUN=<regex> [COUNT=N]` runs only the matching L2 tests,
# repeated N times — the way to loop one flaky test (foci_todo #2044). A
# filtered run is not a suite verdict, so it is never recorded to CI_HOOK.
# RUN is passed unexpanded ($(value RUN)) so RUN='A$|B' reaches go test intact.
integration: llbox
	@echo "=== Integration tests (L2: real foci-gw against stubbed edges) ==="
	$(eval TESTDIR := $(or $(FGW_TESTDIR),$(call fgw_testdir,integration)))
	$(eval LOGFILE := $(TESTDIR).log)
	@mkdir -p $(TESTDIR)/home
	@# Full -v output (every RUN/PASS line + on-failure gateway stderr dumps) is
	@# LARGE — write it to $(LOGFILE) on disk and print only the failure summary
	@# + a file ref on stdout, so a caller (incl. an agent piping this into
	@# context) never ingests the whole transcript. Open $(LOGFILE) to review a
	@# run carefully. $(LOGFILE) (the *result*) is RETAINED regardless of
	@# pass/fail. $(TESTDIR) (the *bulk* — two full foci-gw + cc-stub builds via
	@# internal/testharness's shared-binary cache, ~165M/run) is reclaimed
	@# unconditionally right after the run: nothing diagnostic lives there that
	@# isn't already in $(LOGFILE) (on-failure gateway stderr is dumped into the
	@# test log itself, and per-test scratch already lives under t.TempDir(),
	@# which Go removes on its own regardless of pass/fail) — retaining the
	@# binaries bought nothing and is what filled /tmp/fgw (foci_todo #1498).
	@# The /tmp/fgw daily cron sweep (entries >24h) remains as a backstop for
	@# anything this recipe doesn't reach (e.g. an aborted run).
	@# Read-only lock fd (9<) — see the `test` target above for why (fs.protected_regular).
	@# The orphan-sweep pattern below is anchored `foci-l2-bin[0-9]` (a real run dir is
	@# foci-l2-bin<rand>/): a bare `foci-l2-bin` self-matches this recipe shell's OWN
	@# cmdline (which contains the pkill literal), SIGTERM-ing it before the failure
	@# summary below prints — so make reported `Terminated` and the FAIL lines vanished.
	@# The pkill sweep runs BEFORE rm -rf $(TESTDIR) below: pkill matches a live
	@# process's cmdline, not the directory's continued existence, but killing
	@# any runaway foci-gw/cc-stub first avoids racing a still-open binary FD
	@# against the removal (harmless on Linux either way, but tidier).
	@[ -e $(HEAVY_LOCK_PATH) ] || : > $(HEAVY_LOCK_PATH)
	@( $(call heavy_enter,) $(call heavy_reap,) $(call heavy_held,)TEST_TIMEOUT='$(TIMEOUT)' bash scripts/seal-test.sh integration $(TESTDIR) $(LOGFILE) $(IPARALLEL) $(GOCACHE_PIN) $(GOMODCACHE_PIN) $(GOPATH_PIN) "" '$(value RUN)' "" "$(COUNT)" 9<&- ; STATUS=$$? ; \
	  if [ $$STATUS -ne 0 ]; then echo ">>> non-zero exit ($$STATUS) — sweeping any orphaned foci-gw/cc-stub subprocesses from this run ..." >&2; pkill -f "$(TESTDIR)/foci-l2-bin[0-9]" 2>/dev/null || true; fi ; \
	  if [ $$STATUS -eq 0 ]; then echo "PASS — full log: $(LOGFILE)"; \
	  else echo "FAILED — full log: $(LOGFILE)"; echo "--- failures ---"; bash scripts/test-fail-summary.sh $(LOGFILE); fi ; \
	  rm -rf $(TESTDIR) ; \
	  if [ -n "$(CI_HOOK)" ] && [ -z '$(value RUN)' ]; then mkdir -p "$$(dirname "$(CI_HOOK)")" && printf '%s,foci,%s,integration,%s,%s\n' "$$(date -Is)" "$(GIT_COMMIT)" "$$([ $$STATUS -eq 0 ] && echo pass || echo fail)" "$$(bash scripts/ci-failed-tests.sh go $(LOGFILE))" >> "$(CI_HOOK)" || true; fi ; \
	  exit $$STATUS ) 9<$(HEAVY_LOCK_PATH)

# bucket-audit: contention-sensitivity diff. Runs the L2 suite at low
# (-parallel=2) and high (-parallel=IPARALLEL) concurrency and surfaces the
# tests that FAILED in each pass. A test that is green at low but fails at
# high is contention-sensitive — a signal a single run can't see. The fix is
# to make that test robust to slow/contended execution (deterministic waits,
# no wall-clock bets), NOT to hand it more parallelism budget. Advisory tool,
# not a gate — read the two passes side by side.
bucket-audit:
	@echo "=== bucket-audit: low vs high parallelism ==="
	$(eval TESTDIR := $(call fgw_testdir,bktaudit))
	@mkdir -p $(TESTDIR)/home
	@echo "--- low (-parallel=2) ---"
	-@HOME=$(TESTDIR)/home GOCACHE=$(GOCACHE_PIN) GOMODCACHE=$(GOMODCACHE_PIN) GOPATH=$(GOPATH_PIN) TMPDIR=$(TESTDIR) FOCI_TMPDIR=$(TESTDIR) FOCI_TEST_TMPDIR=$(TESTDIR) nice -n 19 go test -tags=integration -count=1 -timeout 900s -parallel=2 -v ./test/integration/... 2>&1 | grep -E '^--- FAIL' || echo "  (clean)"
	@echo "--- high (-parallel=$(IPARALLEL)) ---"
	-@HOME=$(TESTDIR)/home GOCACHE=$(GOCACHE_PIN) GOMODCACHE=$(GOMODCACHE_PIN) GOPATH=$(GOPATH_PIN) TMPDIR=$(TESTDIR) FOCI_TMPDIR=$(TESTDIR) FOCI_TEST_TMPDIR=$(TESTDIR) nice -n 19 go test -tags=integration -count=1 -timeout 480s -parallel=$(IPARALLEL) -v ./test/integration/... 2>&1 | grep -E '^--- FAIL' || echo "  (clean)"
	@rm -rf $(TESTDIR)

# `make land` — the sanctioned path to main (merge-lock landing, #1448 pieces
# 1+2, converged with foci-client's copy under #1973).
# Run FROM the feature-branch worktree you want to land. Serialises every landing
# through a dedicated MERGE lock (/tmp/foci-merge.lock), separate from the
# /tmp/heavy COMPUTE lock `make test` itself takes. The merge lock spans the
# WHOLE landing including `make test` (so a second lander blocks and then tests
# once against the final main — blocks, never redoes), so a lander briefly holds
# merge + heavy together. Order is invariant BY CONSTRUCTION: land is the only
# taker of the merge lock and always takes it before heavy, so no cycle is
# possible — just don't add a heavy-holding target that also lands.
#
# THE SCRIPT IS scripts/land.sh, MIRRORED IN foci-client (Dick, 2026-10-28,
# #2583): the same bytes live at scripts/land.sh in both repos, and any change
# must be mirrored in the other repo. #1973 had kept one shared copy at
# /home/foci/shared/scripts/land.sh to stop the copies drifting (#1902, #1943);
# it moved into the repos so a checkout on the work Mac (no /home/foci) can land.
# This repo's only per-repo inputs are passed as env vars, never forked into the
# logic: LAND_LOCK (this repo's own merge lock, so foci and foci-client landings
# never block each other), LAND_TEST_TARGET (the `make` target land runs as
# its test gate) and LAND_LINT_TARGET (the lint gate, run on the rebased tree
# before the tests, because the pre-commit lint saw only the pre-rebase tree:
# #2957).
#
# Cheap repo-state work (fetch, rebase, conflict/dirty detection) runs BEFORE
# the compute step, so merge-lock hold time is ~= the unit suite + heavy
# queueing, not a full rebuild. Pushes HEAD:main to origin (atomic remote ff);
# best-effort fast-forwards the local main checkout too, and now tells BEHIND
# from DIVERGED there rather than treating every non-ff the same way (#1973).
#
# The logic lives in the script, NOT inline here, on purpose: an inline
# recipe would need `$(MAKE) test` for the compute step, and GNU make's
# recursive-make heuristic RUNS any recipe line containing $(MAKE) even under
# `make -n` — so a `make -n land` "dry run" on a clean tree would really fetch,
# rebase, test, and PUSH TO MAIN. A script keeps `make test` inside bash (not
# make-scanned), so `make -n land` just prints the script call and runs nothing.
# Measure how build flags change the time to compile and link a package's test
# binary (go test -c only; no tests run). Holds the heavy lock. See the header of
# scripts/bench-test-build.sh for MODE (link|cold|both) and VARIANTS syntax.
#   make bench-test-build PKG=./cmd/foci-gw/ REPS=3 MODE=link VARIANTS="default|-ldflags='-s -w'"
bench-test-build:
	@PKG='$(or $(PKG),./cmd/foci-gw/)' REPS='$(or $(REPS),3)' MODE='$(or $(MODE),both)' VARIANTS="$(VARIANTS)" bash scripts/bench-test-build.sh

land:
	@LAND_LOCK=/tmp/foci-merge.lock LAND_TEST_TARGET=test LAND_LINT_TARGET=lint bash scripts/land.sh

# coverage, coverage-check: the exit status is go test's (and, for
# coverage-check, the thresholds'), never a pipe stage's. Under make's /bin/sh a
# pipeline reports its LAST stage, so `go test | grep` exited 0 on a failing
# test, and a FAILED=1 set inside `... | while` was lost with the subshell
# (#3073). go test's status goes through a file; the per-package loop reads a
# file by redirection, which runs it in the current shell.
coverage:
	$(eval TESTDIR := $(call fgw_testdir,test))
	@mkdir -p $(TESTDIR)/home
	@echo "=== Test Coverage ==="
	@{ HOME=$(TESTDIR)/home GOCACHE=$(GOCACHE_PIN) GOMODCACHE=$(GOMODCACHE_PIN) GOPATH=$(GOPATH_PIN) TMPDIR=$(TESTDIR) FOCI_TMPDIR=$(TESTDIR) FOCI_TEST_TMPDIR=$(TESTDIR) nice -n 19 go test -p=$(NPROC) -parallel=16 -cover ./... 2>&1 ; echo $$? > $(TESTDIR)/go-test.rc ; } | grep -E '(coverage:|FAIL|PASS)' ; STATUS=$$(cat $(TESTDIR)/go-test.rc) ; rm -rf $(TESTDIR) ; exit $$STATUS

coverage-report:
	$(eval TESTDIR := $(call fgw_testdir,test))
	@mkdir -p $(TESTDIR)/home
	@echo "=== Generating Coverage Report ==="
	@HOME=$(TESTDIR)/home GOCACHE=$(GOCACHE_PIN) GOMODCACHE=$(GOMODCACHE_PIN) GOPATH=$(GOPATH_PIN) TMPDIR=$(TESTDIR) FOCI_TMPDIR=$(TESTDIR) FOCI_TEST_TMPDIR=$(TESTDIR) nice -n 19 go test -p=$(NPROC) -parallel=16 -coverprofile=coverage.out ./...
	@rm -rf $(TESTDIR)
	@go tool cover -func=coverage.out | tail -20
	@echo ""
	@echo "Total coverage:"
	@go tool cover -func=coverage.out | grep total | awk '{print $$3}'

coverage-html:
	$(eval TESTDIR := $(call fgw_testdir,test))
	@mkdir -p $(TESTDIR)/home
	@echo "=== Generating HTML Coverage Report ==="
	@HOME=$(TESTDIR)/home GOCACHE=$(GOCACHE_PIN) GOMODCACHE=$(GOMODCACHE_PIN) GOPATH=$(GOPATH_PIN) TMPDIR=$(TESTDIR) FOCI_TMPDIR=$(TESTDIR) FOCI_TEST_TMPDIR=$(TESTDIR) nice -n 19 go test -p=$(NPROC) -parallel=16 -coverprofile=coverage.out ./...
	@rm -rf $(TESTDIR)
	@go tool cover -html=coverage.out -o coverage.html
	@echo "Coverage report saved to coverage.html"

# Enforce minimum coverage thresholds (excludes cmd packages)
COVERAGE_TOTAL_MIN ?= 75.0
COVERAGE_PKG_MIN ?= 45.0

coverage-check:
	$(eval TESTDIR := $(call fgw_testdir,test))
	@mkdir -p $(TESTDIR)/home
	@echo "=== Testing with Coverage (total>=$(COVERAGE_TOTAL_MIN)%, per-package>=$(COVERAGE_PKG_MIN)%) ==="
	@{ HOME=$(TESTDIR)/home GOCACHE=$(GOCACHE_PIN) GOMODCACHE=$(GOMODCACHE_PIN) GOPATH=$(GOPATH_PIN) TMPDIR=$(TESTDIR) FOCI_TMPDIR=$(TESTDIR) FOCI_TEST_TMPDIR=$(TESTDIR) nice -n 19 go test -p=$(NPROC) -parallel=16 -cover -coverprofile=coverage.out ./internal/... ./shared/... 2>&1 ; echo $$? > $(TESTDIR)/go-test.rc ; } | tee .test-output.tmp ; \
	STATUS=$$(cat $(TESTDIR)/go-test.rc) ; rm -rf $(TESTDIR) ; \
	if [ "$$STATUS" != 0 ] || grep -q '^FAIL' .test-output.tmp; then \
		rm -f .test-output.tmp; \
		exit 1; \
	fi
	@TOTAL=$$(go tool cover -func=coverage.out | grep total | awk '{print $$3}' | sed 's/%//'); \
	echo ""; \
	echo "Total coverage: $$TOTAL%"; \
	FAILED=0; \
	if [ "$$(echo "$$TOTAL < $(COVERAGE_TOTAL_MIN)" | bc -l)" -eq 1 ]; then \
		echo "❌ Total coverage $$TOTAL% is below $(COVERAGE_TOTAL_MIN)%"; \
		FAILED=1; \
	else \
		echo "✅ Total coverage $$TOTAL% meets $(COVERAGE_TOTAL_MIN)%"; \
	fi; \
	echo ""; \
	echo "Per-package coverage (internal only):"; \
	grep "^ok" .test-output.tmp | grep "foci/internal/" > .test-pkgs.tmp; \
	while read -r line; do \
		PKG=$$(echo "$$line" | awk '{print $$2}'); \
		case "$$line" in *"[no statements]"*) echo "  ➖ $$PKG: no statements"; continue ;; esac; \
		COV=$$(echo "$$line" | grep -oP 'coverage: \K[0-9.]+' || echo "0"); \
		if [ "$$(echo "$$COV < $(COVERAGE_PKG_MIN)" | bc -l)" -eq 1 ]; then \
			echo "  ❌ $$PKG: $$COV% (below $(COVERAGE_PKG_MIN)%)"; \
			FAILED=1; \
		else \
			echo "  ✅ $$PKG: $$COV%"; \
		fi; \
	done < .test-pkgs.tmp; \
	rm -f .test-output.tmp .test-pkgs.tmp; \
	if [ "$$FAILED" -eq 1 ]; then \
		exit 1; \
	fi

clean:
	rm -rf bin

setup-hooks:
	@echo "=== Setting up Git hooks ==="
	@git config core.hooksPath .githooks
	@echo "✅ Git hooks configured to use .githooks/"

# Local body of `make vet`, which dispatches to the Mac when reachable (mk/remote.mk).
local-vet:
	@[ -e $(HEAVY_LOCK_PATH) ] || : > $(HEAVY_LOCK_PATH)
	@( echo ">>> waiting for heavy lock ($(HEAVY_LOCK_PATH); another build may be running) ... [$$(date +%T)]" >&2; flock 9; echo ">>> acquired heavy lock [$$(date +%T)]" >&2; go vet ./... 9<&- || exit $$? ) 9<$(HEAVY_LOCK_PATH)

# lint takes the /tmp/heavy compute lock (Dick, 2026-09-23): deadcode alone peaks
# at ~3.7 GB, and running it beside a test run or a gradle build got it killed by
# memory_guard four times in one afternoon. The body is lint-unlocked; call that
# directly ONLY from something that already holds /tmp/heavy (flock is not
# re-entrant across processes, so nesting lint under heavy would deadlock).
# Local body of `make lint`, which dispatches to the Mac when reachable (mk/remote.mk).
local-lint:
	@[ -e $(HEAVY_LOCK_PATH) ] || : > $(HEAVY_LOCK_PATH)
	@( echo ">>> waiting for heavy lock ($(HEAVY_LOCK_PATH); another build may be running) ... [$$(date +%T)]" >&2; flock 9; echo ">>> acquired heavy lock [$$(date +%T)]" >&2; $(REAP_GRADLE) $(MAKE) --no-print-directory lint-unlocked 9<&- || exit $$? ) 9<$(HEAVY_LOCK_PATH)

lint-unlocked: find-disconnected-tests find-static-config-reads find-backend-capability-bypass find-unscoped-logging find-wiring-drift find-metadata-key-literals find-metadata-key-registry-drift find-misplaced-doc-comments
	@echo "=== gofmt (every Go file, _test.go included; #2297) ==="
	@# Here, not in .golangci.yml: that config sets tests: false, so a golangci
	@# formatter would never see _test.go files (most of the drift). The pre-commit
	@# hook checks staged files too, but commits that skip the hook (factory lands)
	@# still let drift in. This walks directories, not `git ls-files`, because
	@# remote-lint rsyncs the tree to the Mac without .git. gofmt -l exits 0 when
	@# files ARE unformatted (it prints their names), so this tests its OUTPUT; a
	@# non-zero exit means a parse error. The binary is the one in the lint
	@# toolchain's GOROOT, so the Mac formats with the NUC's Go version.
	@gofmt="$$($(LINT_ENV) go env GOROOT)/bin/gofmt"; \
	out=$$("$$gofmt" -l cmd internal scripts shared test) || { echo "gofmt failed (exit $$?): formatting gate did NOT run"; exit 1; }; \
	if [ -n "$$out" ]; then echo "$$out"; echo "gofmt: the files above are not formatted. Run: gofmt -w" $$out; exit 1; fi
	@echo "=== golangci-lint ==="
	@# --allow-serial-runners: golangci-lint has its own lock and by default a second
	@# instance FAILS ("parallel golangci-lint is running") instead of waiting. The heavy
	@# lock only serialises foci's own make targets, so a golangci-lint started any other
	@# way failed peers' pre-commit lint. With the flag, a second instance waits its turn.
	@$(LINT_ENV) bash scripts/check-golangci-go.sh $(GOBIN)/golangci-lint
	@$(LINT_ENV) $(GOBIN)/golangci-lint run --allow-serial-runners
	@echo "=== find-static-config-reads (static reads of *config.ResolvedAgentConfig) ==="
	@$(LINT_ENV) ./bin/find-static-config-reads ./...
	@echo "=== find-backend-capability-bypass (backend type checks / name compares outside internal/delegator #2154; per-backend config schema #2178) ==="
	@$(LINT_ENV) ./bin/find-backend-capability-bypass ./...
	@echo "=== find-unscoped-logging (any package-level log.Xf component call) ==="
	@$(LINT_ENV) ./bin/find-unscoped-logging ./...
	@echo "=== find-wiring-drift (docs/WIRING.md dependency tree vs go list) ==="
	@$(LINT_ENV) ./bin/find-wiring-drift
	@echo "=== find-metadata-key-literals (string-literal session_metadata keys; use session.MetaKey*) ==="
	@$(LINT_ENV) ./bin/find-metadata-key-literals
	@echo "=== find-metadata-key-registry-drift (MetaKey* constants vs SessionMetadataKeys) ==="
	@$(LINT_ENV) ./bin/find-metadata-key-registry-drift
	@echo "=== find-misplaced-doc-comments (a doc comment glued onto the wrong declaration; _test.go included) ==="
	@$(LINT_ENV) ./bin/find-misplaced-doc-comments
	@echo "=== deadcode (whole-program reachability, app code only) ==="
	@# internal/testharness and internal/testtemp are test-only scaffolding:
	# reachable solely from -tags=integration tests and _test.go files, which
	# deadcode ./... does not compile, so they always appear unreachable.
	# internal/clock/fake.go is the same shape: *clock.Fake is the shared
	# injectable-time test double (#1513) imported only from other packages'
	# _test.go files (clock.Real()/Clock/Timer in clock.go ARE used from
	# production and stay covered). internal/testmarker is the same shape
	# again (#1562): Err/ID are called only from other packages' _test.go
	# files to mark injected fake values that reach WARN/ERROR log lines.
	# internal/execguard/execguardtest too (#2223): the map-backed
	# execguard.Env shared by the configcheck and foci-gw tests.
	# internal/mermaid/mermaidtest too (#2195): the fake mmdc shared by the
	# mermaid, app and tools tests.
	# internal/account/accounttest too (#3186): the accounts the agent,
	# command and tools tests put their test agents' sessions on.
	# internal/voice/fluxfake too (#3018): the fake Deepgram Flux server
	# shared by the voice and app tests.
	# internal/livecall/realtimefake too (#3465): the fake Fish Realtime
	# server shared by the livecall and app tests.
	# internal/signed/signedtest too (#3583): the user's device, shared by the
	# signed and bitwarden tests.
	# config's UnsetInFile/SetTableArray are the same shape since #1476: the
	# app editor (their last production caller) now goes plan -> whole-file
	# check -> WriteConfigFile through the Plan* cores, so the wrappers'
	# remaining callers are the config package's round-trip tests, which pin
	# the public writer contract.
	# app's InitReplayStore is the same shape (#1281): it creates the replay
	# store's real schema for the agent-rename fixture (internal/agentrename
	# tests), which must use the production DDL rather than a copy of it.
	# usagelog/reports.go too (#3103): Store.Reports reads back the whole
	# usage history for the tests that prove what each writer stored.
	@raw=$$($(LINT_ENV) $(GOBIN)/deadcode ./...) || { echo "deadcode failed or was killed (exit $$?) — reachability gate did NOT run"; exit 1; }; \
	output=$$(printf '%s' "$$raw" | grep -v -e '/testharness/' -e '/testtemp/' -e '/clock/fake.go:' -e '/testmarker/' -e '/mermaidtest/' -e '/fluxfake/' -e '/realtimefake/' -e '/signedtest/' -e '/accounttest/' -e '/execguardtest/' -e 'config/settablearray.go:.*SetTableArray' -e 'config/configedit.go:.*UnsetInFile' -e 'app/framestore.go:.*InitReplayStore' -e 'usagelog/reports.go:' || true); \
	if [ -n "$$output" ]; then echo "$$output"; exit 1; fi
	@echo "=== find-disconnected-tests (Test* functions that don't touch prod) ==="
	@$(LINT_ENV) ./bin/find-disconnected-tests ./...
	@echo "=== integration parallel-bucket gate (no bare t.Parallel) ==="
	@# Every L2 test must declare a concurrency weight via testharness.Parallel*
	@# (ParallelWait/ParallelHeavy/ParallelWeight) so it is throttled by the
	@# weighted budget and covered by the bucket auditor. A bare t.Parallel()
	@# runs unthrottled and silently escapes both — forbid it here since
	@# forbidigo is disabled for _test.go files (see .golangci.yml), so
	@# enforce this here via grep instead.
	@bad=$$(grep -rnE '^[[:space:]]*t\.Parallel\(\)' test/integration/ || true); \
	if [ -n "$$bad" ]; then \
		echo "bare t.Parallel() in L2 tests — use testharness.ParallelWait/ParallelHeavy/ParallelWeight:"; \
		echo "$$bad"; exit 1; \
	fi
	@echo "=== heavy lock really held (no lock subshell ending in an exec'd 9<&- command) ==="
	@# #2229: in `( flock 9; ...; cmd 9<&- ) 9</tmp/heavy`, the shell EXECs the
	@# last command of the subshell instead of forking it, so `9<&-` closes the
	@# subshell's own fd 9 — the only holder — and the lock is released the
	@# moment the heavy work starts. build, vet, lint and deploy-build ran
	@# effectively unlocked: two `make lint` ran deadcode (~3.7 GB each) at once
	@# and memory_guard killed them. Shown with a two-make simulation: the
	@# second acquired 1s after the first. `cmd 9<&- || exit $$?` keeps the
	@# subshell (and the lock) alive until cmd ends and keeps its exit status.
	@bad=$$(grep -nE '9<&- *\) *9<' Makefile | grep -vE '^[0-9]+:[[:space:]]*@?#' || true); \
	if [ -n "$$bad" ]; then \
		echo "a heavy-lock subshell ends in 'cmd 9<&- )': the lock is released when cmd starts — end it 'cmd 9<&- || exit \$$? )':"; \
		echo "$$bad"; exit 1; \
	fi
	@echo "=== hermetic hook-binary resolution (no foci-own binary off \$$PATH) ==="
	@# Production code must never resolve a FOCI-OWN binary (foci-gw, foci-call,
	@# foci-cc-hook, foci-codex-hook) via exec.LookPath or an os.Executable()
	@# sibling: under test those find whatever this machine has DEPLOYED, so the
	@# same commit passes on a box without foci installed and fails on one with
	@# it. That is not hypothetical — it turned main red on 2026-08-06, six
	@# minutes after a deploy installed /usr/local/bin/foci-codex-hook, on a
	@# commit that had already passed CI. Route it through
	@# internal/delegator/hookbin, whose Resolve() disables both lookups under
	@# testing.Testing() so a test must opt in explicitly via FOCI_HOOK_BIN.
	@# Third-party tools (jq, tmux, bash, rg, codex, ...) are NOT covered: they
	@# don't change when we deploy, which is the property that makes this class
	@# dangerous.
	@bad=$$(grep -rnE 'exec\.LookPath\((\"foci-|hookCommandName)' internal/ cmd/ \
		--include='*.go' | grep -v '_test\.go' | grep -v 'internal/delegator/hookbin/' || true); \
	if [ -n "$$bad" ]; then \
		echo "foci-own binary resolved off \$$PATH in production code — use hookbin.Resolve:"; \
		echo "$$bad"; exit 1; \
	fi
	@echo "=== install-scripts ships the agent's bin root-owned ==="
	@# install-scripts re-installs mds/mdq into $(FOCI_HOME)/bin on EVERY deploy.
	@# Both are on the agent's PATH and both are in the built-in read-only
	@# auto-approve group, which internal/execguard vetoes when the foci process
	@# can rewrite the executable OR the directory holding it. Dropping
	@# `-o root -g root` from either line — the `install -d` for the directory or
	@# the `install -m` for the files — fails no test and breaks no deploy; it
	@# silently un-earns those entries at the NEXT deploy, and it overwrites any
	@# chown applied by hand (#1898). Nothing downstream notices, so guard the
	@# install lines themselves.
	@lines=$$(sed -n '/^install-scripts:/,/^$$/p' Makefile | grep -E '^[[:space:]]*install ' || true); \
	n=$$(printf '%s\n' "$$lines" | grep -c . || true); \
	if [ "$$n" -lt 2 ]; then \
		echo "gate is broken, not the code: expected both the 'install -d' (bin dir) and 'install -m' (files) lines in install-scripts, found $$n"; exit 1; \
	fi; \
	bad=$$(printf '%s\n' "$$lines" | grep -v -- '-o root -g root' || true); \
	if [ -n "$$bad" ]; then \
		echo "install-scripts must install the agent bin root-owned (-o root -g root), see #1898:"; \
		echo "$$bad"; exit 1; \
	fi
	@echo "=== install-lib ships the LD_PRELOAD shim root-owned ==="
	@# #1487. A writable LD_PRELOAD library is code execution in every child of
	@# foci-gw. Dropping `-o root -g root` from either install line fails no unit
	@# test: internal/preload would just WARN and stop preloading after the next
	@# deploy. Guard the lines themselves, as for install-scripts above.
	@lines=$$(sed -n '/^install-lib:/,/^$$/p' Makefile | grep -E '^[[:space:]]*install ' || true); \
	n=$$(printf '%s\n' "$$lines" | grep -c . || true); \
	if [ "$$n" -lt 2 ]; then \
		echo "gate is broken, not the code: expected the 'install -d' (lib dir) and file 'install' lines in install-lib, found $$n"; exit 1; \
	fi; \
	bad=$$(printf '%s\n' "$$lines" | grep -v -- '-o root -g root' || true); \
	if [ -n "$$bad" ]; then \
		echo "install-lib must install the LD_PRELOAD shim root-owned (-o root -g root), see #1487:"; \
		echo "$$bad"; exit 1; \
	fi
	@echo "=== spawn populations (every spawn and lookup declares one) ==="
	@# #1914. procx.Spawn/SpawnSetsid take a REQUIRED procx.Population, so the
	@# compiler already refuses a site that declares nothing — this gate exists
	@# for the two things the compiler cannot see.
	@#
	@# (1) The population must be a LITERAL at the call site. Threading it
	@# through a variable or a struct field puts the decision somewhere other
	@# than the spawn, which is precisely the invisibility #1914 removed: the
	@# whole point is that you can read a spawn site and know which environment
	@# it gets. Multi-line calls put the population on the same line as the
	@# function name, so a line-based grep is exact here.
	@bad=$$(grep -rnE 'procx\.Spawn(Setsid)?\(' internal/ cmd/ --include='*.go' \
		| grep -v '_test\.go' \
		| grep -vE 'procx\.(Trusted|Operator)' \
		| grep -vE '^[^:]+:[0-9]+:[[:space:]]*//' || true); \
	if [ -n "$$bad" ]; then \
		echo "spawn site does not name a population literal — pass procx.Trusted (foci's own machinery) or procx.Operator (agent/tool shells):"; \
		echo "$$bad"; exit 1; \
	fi
	@# (2) Nothing may put the operator environment back onto the daemon's own
	@# process. That single os.Setenv loop in shellenv.Apply was the entire
	@# defect: it fused foci's machinery with the agent shells and the agent
	@# side won, so the daemon searched an agent-writable directory ahead of
	@# /usr/bin. A revert of phase 3 would reintroduce it silently.
	@bad=$$(grep -rnE 'os\.Setenv\(' internal/shellenv/ internal/procx/ --include='*.go' \
		| grep -v '_test\.go' || true); \
	if [ -n "$$bad" ]; then \
		echo "shellenv/procx must never mutate the daemon's own environment (#1914) — capture it as a value and declare a population at the spawn site:"; \
		echo "$$bad"; exit 1; \
	fi
	@# (3) An OPERATOR spawn may not name a bare INTERPRETER. The population is
	@# about which environment the child gets; it is not a licence to resolve the
	@# interpreter itself on an agent-influenced PATH. The operator PATH contains
	@# agent-writable directories by design (~/scripts is one, ahead of /usr/bin),
	@# so a bare "sh" here is executable-by-any-agent, with no approval and no
	@# guard — statusline alone would run it every turn. Pin the interpreter to an
	@# absolute root-owned path; the child still receives the full operator
	@# environment, so the script's own tools still resolve.
	@pat='procx\.Spawn(Setsid)?\([^,]+, *procx\.Operator, *"(sh|bash|zsh|python3?|perl|env)"'; \
	printf '%s\n' 'c := procx.Spawn(ctx, procx.Operator, "sh", "-c", s)' | grep -qE "$$pat" || { \
		echo "gate is broken, not the code: the bare-interpreter pattern no longer matches a known-bad line"; exit 1; }; \
	bad=$$(grep -rnE "$$pat" internal/ cmd/ --include='*.go' | grep -v '_test\.go' || true); \
	if [ -n "$$bad" ]; then \
		echo "OPERATOR spawn names a bare interpreter — pin it absolute (e.g. /bin/sh); the env stays Operator (#1914):"; \
		echo "$$bad"; exit 1; \
	fi
	@echo "=== skill provenance (shipped skills declare seed-if-missing vs golden) ==="
	@bash scripts/check-skill-provenance.sh

lint-fix:
	@echo "=== golangci-lint --fix ==="
	@bash scripts/check-golangci-go.sh $(GOBIN)/golangci-lint
	@$(GOBIN)/golangci-lint run --allow-serial-runners --fix

# Run specific linter
lint-dupl:
	@bash scripts/check-golangci-go.sh $(GOBIN)/golangci-lint
	@$(GOBIN)/golangci-lint run --allow-serial-runners --default=none -E dupl

# Also runs as part of `lint` — this target is for a quick standalone check.
lint-static-config: find-static-config-reads
	@./bin/find-static-config-reads ./...

# Legacy complexity check (now included in lint)
complex: vet
	@echo "=== gocyclo (>75) ==="
	@$(GOBIN)/gocyclo -over 75 . || true
	@echo "=== gocognit (>100) ==="
	@$(GOBIN)/gocognit -over 100 . || true

verify-persistence:
	@echo "=== CodeQL Persistence Verification ==="
	@./scripts/verify-persistence.sh

check: lint coverage-check verify-persistence

# ============================================================
# Deploy — single source of truth (replaces setup.sh / update.sh)
# ============================================================
# Privileged targets run under `sudo make <target>`; aisudo gates the
# escalation, so the old emit-for-review model is redundant. The systemd unit
# is rendered from deploy/foci.service.tmpl — the ONE place it is defined.
#
#   sudo make -C <repo> update   # deploy new code to an existing install
#   sudo make -C <repo> setup    # first-time provision (usually via download.sh)

# Guard: these targets must run as root, and the failure without it names the
# wrong thing (#1741). sync-main and deploy-build both call `sudo -u $(FOCI_USER)`,
# and on the foci account's PATH `sudo` is /home/foci/bin/sudo -> aisudo, which
# takes no -u:
#
#   $ make update
#   aisudo: unrecognized option '-u'
#   make[1]: *** [Makefile:454: sync-main] Error 1
#
# That blames a flag on a tool the caller never invoked, so the natural next move
# is to read aisudo or hand-run the sync-main steps — improvising around a
# production deploy. Under the sanctioned `sudo make ...` form the OUTER sudo runs
# make as root, whose PATH has no shim, so the inner `sudo -u foci` resolves to
# the real /usr/bin/sudo. Fail early and say so.
define REQUIRE_ROOT
@if [ "$$(id -u)" != "0" ]; then \
  echo "ABORT: '$@' must run as root. Use:" >&2; \
  echo "    sudo make -C $(CURDIR) $@" >&2; \
  exit 1; \
fi
endef

FOCI_USER     ?= foci
FOCI_HOME     ?= /home/$(FOCI_USER)
INSTALL_DIR   ?= /usr/local/bin
SECRETS_GROUP ?= foci-secrets
ASKGW_GROUP   ?= foci-askgw
SERVICE_NAME  ?= foci
SERVICE_FILE  := /etc/systemd/system/$(SERVICE_NAME).service
SECRETS_FILE  := $(FOCI_HOME)/config/secrets.toml
BITWARDEN_USER ?= bitwarden
DEPLOY_BINS   := foci-gw foci foci-call foci-cc-hook foci-codex-hook foci-bitwarden

# Base PATH baked into the unit (shellenv layers the operator dotfile env on top
# at startup): FOCI_HOME/.local/bin, FOCI_HOME/bin, plus the standard system dirs
# that exist.
#
# FOCI_HOME/bin is here for internal/execguard (#1898). The guard resolves a bare
# command name against THIS process's PATH and then asks whether the winner is
# substitutable — so if a directory the agent's shell searches is missing here,
# the guard judges a different file than the one that will run. That was measured,
# not hypothesised: ~/.shellcommon prepends $HOME/bin, so an agent's `mdq` is
# $(FOCI_HOME)/bin/mdq (the wrapper script), while the daemon without this entry
# resolved `mdq` to /usr/local/bin/mdq (the unrelated upstream binary) and
# approved the entry on that file's root ownership; `mds` resolved to nothing at
# all and so got no verdict, which also approves. The order mirrors
# ~/.shellcommon: .local/bin first, then bin.
#
# ORDERING IS LOAD-BEARING. Adding an AGENT-WRITABLE directory to the daemon's
# own PATH would be strictly worse than omitting it — foci-gw execs
# bash/go/python3/systemctl/tmux/zsh by bare name, and any of those could then be
# shadowed. install-scripts is what asserts $(FOCI_HOME)/bin is root-owned, and
# both `update` and `setup` run it BEFORE install-unit and before the restart, so
# the directory is safe by the time this PATH takes effect. Do not reorder those
# targets, and do not add a directory here that foci can write.
SERVICE_PATH := $(FOCI_HOME)/.local/bin:$(FOCI_HOME)/bin$(shell for d in /usr/local/sbin /usr/local/bin /usr/sbin /usr/bin /sbin /bin; do [ -d "$$d" ] && printf ':%s' "$$d"; done)

# first-run wizard: interactive by default; non-interactive when a token is set.
WIZARD_ARGS := --config-dir $(FOCI_HOME)/config
ifdef FOCI_TELEGRAM_TOKEN
WIZARD_ARGS += --non-interactive --telegram-bot-token $(FOCI_TELEGRAM_TOKEN) --telegram-user-id $(FOCI_TELEGRAM_USER)
ifdef FOCI_PROVIDER
WIZARD_ARGS += --provider $(FOCI_PROVIDER)
endif
ifdef FOCI_API_KEY
WIZARD_ARGS += --api-key $(FOCI_API_KEY)
endif
endif

.PHONY: deploy-build sync-main install-bin install-lib install-unit install-bitwarden install-polkit provision install-shared install-docs install-scripts wizard protect-config check-config build-check-config check-config-built stage-changelog reload restart enable setup setup-unlocked update update-unlocked deploy-from-snapshot

# sync-main (#1448 piece 4): deploy exactly origin/main, never a dirty or stale
# local working tree. `make update` builds the working tree, so without this a
# dirty/behind main checkout ships the wrong code. Fetch; REFUSE if the main
# tree has uncommitted changes (deploying over them would ship unreviewed work),
# NAMING the dirty files — with many sessions sharing one checkout the dirty
# file is usually a peer's in-flight edit, and "whose is it?" is the question
# the abort has to answer (#1701);
# else fast-forward local main to origin/main so the build == what is committed
# and pushed. Composes with `make land` (which pushes remote-only): after a land,
# this ff's local main up to the just-landed commit, so land+deploy needs no
# manual local sync.
#
# Runs git as $(FOCI_USER) — who owns .git, holds the origin SSH key, and is
# group-writable on the working tree — via real /usr/bin/sudo (root's PATH has
# no aisudo shim), the same drop-from-root as deploy-build below. Each later
# `$(MAKE)` step recomputes GIT_COMMIT (recursively-expanded, not exported), so
# the embedded build version + staged changelog reflect the SYNCED head.
sync-main:
	@sudo -u $(FOCI_USER) bash -c 'cd "$(CURDIR)" && \
	  b=$$(git rev-parse --abbrev-ref HEAD); \
	  if [ "$$b" != "main" ]; then echo "ABORT: deploy must run on main (currently on $$b)" >&2; exit 2; fi; \
	  if ! git diff --quiet || ! git diff --cached --quiet; then echo "ABORT: local main has uncommitted changes — commit or stash; refusing to deploy over a dirty tree. Modified:" >&2; git status --porcelain --untracked-files=no | sed "s/^/    /" >&2; exit 3; fi; \
	  echo ">>> sync-main: fetching origin ..." >&2; \
	  git fetch -q origin || { echo "ABORT: git fetch failed" >&2; exit 1; }; \
	  echo ">>> sync-main: fast-forwarding local main to origin/main ..." >&2; \
	  git merge --ff-only origin/main || { echo "ABORT: local main diverged from origin/main (not fast-forwardable) — reconcile manually" >&2; exit 4; }; \
	  echo ">>> sync-main: deploying $$(git rev-parse --short HEAD) (== origin/main)" >&2'

# go build must not run as root under `sudo make`; drop to the service user
# (mirrors what update.sh did). Real /usr/bin/sudo here — root's PATH has no
# aisudo shim, so no re-prompt.
#
# The build flocks /tmp/heavy — the SAME lock `make test`/`make integration`
# take — delivering the reciprocity the `test` target's comment already
# promises: a deploy build and a test run are heavy CPU work that must not
# thrash each other, so they serialise. Read-only fd (9<) + seed-if-missing +
# close-before-exec (9<&-), all for the identical reasons documented on `test`
# (fs.protected_regular=2 cross-user ownership; children must not inherit the
# lock). Lock-order invariant (see below): a deploy takes ONLY /tmp/heavy and
# never lands, so it cannot participate in a merge-lock→heavy cycle.
deploy-build:
	sudo -u $(FOCI_USER) bash -c "cd '$(CURDIR)' && { [ -e /tmp/heavy ] || : > /tmp/heavy; }; ( echo '>>> waiting for heavy lock (/tmp/heavy; another build may be running) ...' >&2; flock 9; echo '>>> acquired heavy lock' >&2; $(REAP_GRADLE) $(MAKE) -s all 9<&- || exit \$$? ) 9</tmp/heavy"

install-bin:
	@for b in $(DEPLOY_BINS); do echo "  install $$b"; install -m 755 bin/$$b $(INSTALL_DIR)/$$b; done

# Install the nosgid LD_PRELOAD shim root-owned, OUTSIDE every agent-writable
# tree (#1487). Whoever can write these bytes runs code in every process foci-gw
# spawns, and the agent runs as $(FOCI_USER), so: file root:root, its directory
# root:root, and no ancestor owned by or writable by $(FOCI_USER). Under $(FOCI_HOME) that is
# unachievable — $(FOCI_HOME) is $(FOCI_USER)-writable, so even a root-owned
# .lib dir could be renamed away and replaced. internal/preload refuses (WARN,
# no LD_PRELOAD) any shim that fails that check, and its Path must equal
# $(NOSGID_LIB_DIR)/nosgid.so (TestPathMatchesMakefileInstallDir). Explicit
# -m on both lines: sudo/aisudo hand us umask 0117. The legacy
# $(FOCI_HOME)/.lib copy is removed so nothing can preload it again.
# No-op (with a note) when the shim wasn't built (no C compiler at build time).
NOSGID_LIB_DIR = /usr/local/lib/foci
install-lib:
	@if [ -f bin/nosgid.so ]; then \
	    install -d -o root -g root -m 755 $(NOSGID_LIB_DIR); \
	    install -o root -g root -m 755 bin/nosgid.so $(NOSGID_LIB_DIR)/nosgid.so; \
	    echo "  install nosgid.so -> $(NOSGID_LIB_DIR)/nosgid.so (root:root)"; \
	else \
	    echo "  skip nosgid.so (not built)"; \
	fi
	@rm -f $(FOCI_HOME)/.lib/nosgid.so; rmdir $(FOCI_HOME)/.lib 2>/dev/null || true

install-unit:
	getent group $(SECRETS_GROUP) >/dev/null 2>&1 || groupadd $(SECRETS_GROUP)
	getent group $(ASKGW_GROUP) >/dev/null 2>&1 || groupadd $(ASKGW_GROUP)
	sed -e 's|@FOCI_USER@|$(FOCI_USER)|g' \
	    -e 's|@SECRETS_GROUP@|$(SECRETS_GROUP)|g' \
	    -e 's|@ASKGW_GROUP@|$(ASKGW_GROUP)|g' \
	    -e 's|@FOCI_HOME@|$(FOCI_HOME)|g' \
	    -e 's|@SERVICE_PATH@|$(SERVICE_PATH)|g' \
	    -e 's|@INSTALL_DIR@|$(INSTALL_DIR)|g' \
	    deploy/foci.service.tmpl > $(SERVICE_FILE)
	systemctl daemon-reload

# The Bitwarden helper (#3570): its own system user, a socket only the secrets
# group can open, and the service behind it. It answers "not set up" until the
# user enters an account in the foci app. The running helper is stopped first:
# systemd does not restart a socket whose service is up, and the new binary
# must take over. The stop waits for the request in progress.
install-bitwarden:
	id $(BITWARDEN_USER) >/dev/null 2>&1 || useradd --system --no-create-home --shell /usr/sbin/nologin $(BITWARDEN_USER)
	@for u in socket service; do \
	  sed -e 's|@BITWARDEN_USER@|$(BITWARDEN_USER)|g' \
	      -e 's|@SECRETS_GROUP@|$(SECRETS_GROUP)|g' \
	      -e 's|@INSTALL_DIR@|$(INSTALL_DIR)|g' \
	      deploy/foci-bitwarden.$$u.tmpl > /etc/systemd/system/foci-bitwarden.$$u || exit 1; \
	  chmod 644 /etc/systemd/system/foci-bitwarden.$$u || exit 1; \
	done
	systemctl daemon-reload
	systemctl stop foci-bitwarden.service
	systemctl enable foci-bitwarden.socket foci-bitwarden.service
	systemctl restart foci-bitwarden.socket
	systemctl start foci-bitwarden.service

install-polkit:
	@install -d /etc/polkit-1/rules.d
	@printf '%s\n' \
	  '// Allow $(FOCI_USER) to manage $(SERVICE_NAME).service without a password.' \
	  'polkit.addRule(function(action, subject) {' \
	  '    if (action.id === "org.freedesktop.systemd1.manage-units" &&' \
	  '        action.lookup("unit") === "$(SERVICE_NAME).service" &&' \
	  '        subject.user === "$(FOCI_USER)") {' \
	  '        return polkit.Result.YES;' \
	  '    }' \
	  '});' > /etc/polkit-1/rules.d/49-$(SERVICE_NAME).rules

provision:
	id $(FOCI_USER) >/dev/null 2>&1 || useradd --system --home-dir $(FOCI_HOME) --create-home --shell /bin/bash $(FOCI_USER)
	getent group $(SECRETS_GROUP) >/dev/null 2>&1 || groupadd $(SECRETS_GROUP)
	getent group $(ASKGW_GROUP) >/dev/null 2>&1 || groupadd $(ASKGW_GROUP)
	@if ! getent group crontab >/dev/null 2>&1; then \
	  if   command -v apt-get >/dev/null 2>&1; then DEBIAN_FRONTEND=noninteractive apt-get install -y cron || true; \
	  elif command -v dnf     >/dev/null 2>&1; then dnf install -y cronie || true; \
	  elif command -v pacman  >/dev/null 2>&1; then pacman -S --noconfirm cronie || true; \
	  fi; \
	  getent group crontab >/dev/null 2>&1 || groupadd crontab; \
	fi
	@id -nG $(FOCI_USER) 2>/dev/null | grep -qw $(SECRETS_GROUP) && gpasswd -d $(FOCI_USER) $(SECRETS_GROUP) || true
	mkdir -p $(FOCI_HOME)/config $(FOCI_HOME)/data $(FOCI_HOME)/logs
	chown $(FOCI_USER):$(FOCI_USER) $(FOCI_HOME)/config $(FOCI_HOME)/data $(FOCI_HOME)/logs

install-shared:
	mkdir -p $(FOCI_HOME)/shared/docs
	cp -r shared/* $(FOCI_HOME)/shared/
	cp -r docs/* $(FOCI_HOME)/shared/docs/
	cp README.md $(FOCI_HOME)/shared/docs/README.md
	chown -R $(FOCI_USER):$(FOCI_USER) $(FOCI_HOME)/shared

wizard:
	@runuser -u $(FOCI_USER) -- $(INSTALL_DIR)/foci first-run $(WIZARD_ARGS)
	@[ -f $(SECRETS_FILE) ] && chown root:$(SECRETS_GROUP) $(SECRETS_FILE) && chmod 0660 $(SECRETS_FILE) || true
	@$(MAKE) --no-print-directory protect-config

# protect-config makes each installed foci*.service's -config file (found as
# check-config finds it) root:$(SECRETS_GROUP) 0664 (#479): readable by
# everyone, writable only by root and the gateway — the one process holding
# $(SECRETS_GROUP). Agents run as the gateway's user, so a file that user owns
# is a file every agent can rewrite; the gateway refuses to load any other
# shape. Idempotent; deploys run it before the restart, or an upgraded
# gateway would refuse an old install's file.
protect-config:
	@for svcfile in /etc/systemd/system/foci*.service; do \
	  [ -f "$$svcfile" ] || continue; \
	  cfg=$$(grep '^ExecStart=' "$$svcfile" | grep -oP '(?<=-config )\S+'); \
	  [ -n "$$cfg" ] && [ -f "$$cfg" ] || continue; \
	  chown root:$(SECRETS_GROUP) "$$cfg" && chmod 0664 "$$cfg" || { echo "ABORT: could not protect $$cfg"; exit 1; }; \
	  echo "  $$(basename $$svcfile .service): $$cfg is root:$(SECRETS_GROUP) 0664"; \
	done

# check-config validates each installed foci*.service's config with
# `foci check config` from a bin/foci built from THIS tree (#2680, #2788: the
# one config-check entry point; foci-gw is only the server). It builds first:
# bin/foci is never rebuilt by `make build`, so in a long-lived checkout it can
# be weeks old and report today's keys as unknown (seen: 50 false unknowns from
# a 5-week-old binary). As root the build runs as $(FOCI_USER), like
# deploy-build, so no root-owned bin/ or Go cache lands in the tree. Deploys
# call check-config-built directly: deploy-build has just built the snapshot
# (`make all`, bin/foci included), and the build takes /tmp/heavy.
check-config:
	@if [ "$$(id -u)" = 0 ]; then sudo -u $(FOCI_USER) $(MAKE) --no-print-directory -C '$(CURDIR)' build-check-config || exit $$?; \
	else $(MAKE) --no-print-directory build-check-config || exit $$?; fi
	@$(MAKE) --no-print-directory check-config-built

# Builds bin/foci (the checker) under the heavy lock, like `build`.
build-check-config:
	@[ -e $(HEAVY_LOCK_PATH) ] || : > $(HEAVY_LOCK_PATH)
	@( echo ">>> waiting for heavy lock ($(HEAVY_LOCK_PATH); another build may be running) ... [$$(date +%T)]" >&2; flock 9; echo ">>> acquired heavy lock [$$(date +%T)]" >&2; $(MAKE) --no-print-directory foci 9<&- || exit $$? ) 9<$(HEAVY_LOCK_PATH)

# The check itself, against the existing bin/foci. It names the binary and
# its build, and refuses (exit 1) one built from a commit other than HEAD: a
# stale binary gives wrong verdicts both ways (false unknowns, missed real ones).
# It does not detect uncommitted edits since the build; check-config rebuilds.
# Any failing service aborts before anything is installed: daemon untouched.
# CHECK_CONFIG_UNITS is the unit-file glob it walks; override it only to test
# the gate against a throwaway unit (the fail-arm in #2788).
CHECK_CONFIG_UNITS ?= /etc/systemd/system/foci*.service
check-config-built:
	@[ -x bin/foci ] || { echo "ABORT: bin/foci missing; run make check-config (it builds)"; exit 1; }; \
	ver=$$(bin/foci --version) || { echo "ABORT: bin/foci --version failed"; exit 1; }; \
	echo "  check-config binary: $(CURDIR)/bin/foci — $$ver"; \
	bincommit=$$(echo "$$ver" | sed -n 's/.*(commit \([0-9a-f]*\),.*/\1/p'); \
	want=$$(git -c safe.directory='$(CURDIR)' -C '$(CURDIR)' rev-parse HEAD) || { echo "ABORT: cannot read HEAD"; exit 1; }; \
	got=$$( [ -n "$$bincommit" ] && git -c safe.directory='$(CURDIR)' -C '$(CURDIR)' rev-parse -q --verify "$$bincommit^{commit}"); \
	[ -n "$$got" ] && [ "$$got" = "$$want" ] || { echo "ABORT: bin/foci is from commit '$$bincommit', not HEAD $$want — stale binary; run make check-config (it builds)"; exit 1; }
	@for svcfile in $(CHECK_CONFIG_UNITS); do \
	  [ -f "$$svcfile" ] || continue; \
	  cfg=$$(grep '^ExecStart=' "$$svcfile" | grep -oP '(?<=-config )\S+' || true); \
	  [ -z "$$cfg" ] && continue; \
	  home=$$(grep '^WorkingDirectory=' "$$svcfile" | cut -d= -f2); \
	  printf '  %s: %s ... ' "$$(basename $$svcfile .service)" "$$cfg"; \
	  HOME="$$home" bin/foci check config --config "$$cfg" || { echo "ABORT: $$svcfile config incompatible — daemon untouched"; exit 1; }; \
	done

stage-changelog:
	@for svcfile in /etc/systemd/system/foci*.service; do \
	  [ -f "$$svcfile" ] || continue; \
	  home=$$(grep '^WorkingDirectory=' "$$svcfile" | cut -d= -f2); \
	  user=$$(grep '^User=' "$$svcfile" | cut -d= -f2); \
	  [ -n "$$home" ] || continue; \
	  cf="$$home/data/.foci-commit"; old=""; \
	  [ -r "$$cf" ] && old=$$(cat "$$cf" 2>/dev/null || true); \
	  if [ -n "$$old" ] && [ "$$old" != "$(GIT_COMMIT)" ]; then \
	    { echo "# Foci Updated"; echo; echo "Updated from \`$$old\` to \`$(GIT_COMMIT)\` on $$(date -u '+%Y-%m-%d %H:%M UTC')."; echo; echo "## Changes"; echo; \
	      git -C "$(CURDIR)" -c safe.directory="$(CURDIR)" log --format='- **%s**%n%n%w(0,2,2)%b' "$$old..$(GIT_COMMIT)" 2>/dev/null || echo "(could not read git log)"; echo; echo "## Instructions"; echo; echo "Tell your user what just changed. Summarise the updates above in a brief, friendly message."; } > "$$home/data/WELCOME.md"; \
	    chown "$$user:$$user" "$$home/data/WELCOME.md"; \
	    echo "  $$(basename $$svcfile .service): changelog staged ($$old -> $(GIT_COMMIT))"; \
	  fi; \
	  mkdir -p "$$(dirname "$$cf")"; echo "$(GIT_COMMIT)" > "$$cf"; chown "$$user:$$user" "$$cf"; \
	done

install-docs:
	@for svcfile in /etc/systemd/system/foci*.service; do \
	  [ -f "$$svcfile" ] || continue; \
	  home=$$(grep '^WorkingDirectory=' "$$svcfile" | cut -d= -f2); \
	  user=$$(grep '^User=' "$$svcfile" | cut -d= -f2); \
	  [ -n "$$home" ] && [ -n "$$user" ] || continue; \
	  mkdir -p "$$home/shared/docs"; \
	  rsync -a --delete docs/ "$$home/shared/docs/"; \
	  cp README.md "$$home/shared/docs/README.md"; \
	  chown -R "$$user:$$user" "$$home/shared/docs"; \
	done

# Ship shared/scripts/* into each agent home's BIN on every update, root-owned.
#
# Destination is $$home/bin, NOT $$home/shared/scripts (#1898, Dick 2026-09-11).
# $$home/bin is the agent's PATH directory and is to hold ONLY platform-provided
# executables — real files, no symlinks out to anywhere an agent can write.
# That shape is what makes the auto-approve entries for these commands earned:
# internal/execguard vetoes an approved Bash command whose executable the foci
# process could swap, and it tests (a) the file, via access(2), which FOLLOWS
# symlinks, and (b) filepath.Dir of the path it was given, which does NOT. A real
# root-owned file in a root-owned bin fails both legs; a symlink into an
# agent-writable directory passes leg (b) while the target stays replaceable, and
# the guard cannot see it. `mds` and `mdq` are in the built-in read-only group,
# so this is the difference between those entries being earned and assumed.
#
# Ownership root:root, mode 755 — agent-executable, agent-unwritable. Anything an
# agent legitimately needs to WRITE does not belong in this target: it would be
# overwritten on every deploy anyway. The `lint` gate fails if either install
# line loses `-o root -g root`; that regression is silent and shows up a deploy
# later, which is exactly how #1867 lost two days.
#
# `install -d` on $$home/bin asserts the directory's ownership on every deploy
# rather than trusting a one-off chown to survive — the mistake this ticket is
# about was assuming a manual fix persists.
#
# Deliberately NOT folded into install-shared: that does `cp -r shared/*`, which
# would also overwrite the deployed prompts/ and skill SKILL.md files — the
# seed-if-missing ones an install is meant to be able to customise. install-shared
# is therefore first-run only, and this target is the narrow slice that is safe to
# re-run.
#
# Deliberately NOT `rsync --delete` (unlike install-docs): $$home/bin also holds
# entries this target does not ship — `sudo -> /usr/local/bin/aisudo` above all —
# and deleting the aisudo shim would remove the host's only privileged path.
# Copy only what we ship.
#
# NAMING (flagged, not changed — #1898 item 4): with the destination now bin,
# both "install-scripts" and the repo's "shared/scripts" source directory are
# misnamed. `install-agent-bin` shipping from `shared/bin/` would say what this
# does. Repo-root `bin/` is already taken by the lint helper binaries. Not
# renamed here because the comment above about install-shared is load-bearing and
# a rename should move it deliberately, not as a drive-by.
install-scripts:
	@[ -d shared/scripts ] || exit 0; \
	for svcfile in /etc/systemd/system/foci*.service; do \
	  [ -f "$$svcfile" ] || continue; \
	  home=$$(grep '^WorkingDirectory=' "$$svcfile" | cut -d= -f2); \
	  user=$$(grep '^User=' "$$svcfile" | cut -d= -f2); \
	  [ -n "$$home" ] && [ -n "$$user" ] || continue; \
	  install -d -m 755 -o root -g root "$$home/bin"; \
	  for f in shared/scripts/*; do \
	    [ -f "$$f" ] || continue; \
	    echo "  install $$f -> $$home/bin/"; \
	    install -m 755 -o root -g root "$$f" "$$home/bin/$$(basename $$f)"; \
	  done; \
	done

reload:
	systemctl daemon-reload

restart:
	@for svc in $$(systemctl list-units --type=service --plain --no-legend 'foci*' | awk '{print $$1}'); do \
	  echo "  restarting $$svc"; systemctl restart --no-block "$$svc"; \
	done
	@echo ""
	@echo ">>> AGENT: the foci restart is queued (async, --no-block). END YOUR TURN NOW."
	@echo ">>> foci's graceful shutdown waits only ~30s for your in-flight turn before"
	@echo ">>> being force-stopped mid-cleanup. Do post-deploy checks in a NEW turn."

enable:
	systemctl enable $(SERVICE_NAME)

# macOS (docs/INSTALL.md "macOS"): no root, no systemd, no foci system user —
# foci runs as the installing user under a LaunchAgent. macos-deps installs the
# Homebrew packages the build, the tests and the agent tooling assume (the GNU
# userland the recipes are written for, Homebrew sqlite, tmux, jq, mdq);
# macos-install builds, installs into ~/foci (FOCI_HOME) and (re)starts foci.
MACOS_BREW_DEPS := go coreutils flock gnu-sed findutils grep gawk gnu-tar sqlite tmux jq mdq bash
.PHONY: macos-deps macos-install install
# Installs only the formulas that are missing, so a re-run (every `make install`
# on macOS) costs one `brew list` and no brew warnings.
macos-deps:
	@[ "$(UNAME_S)" = Darwin ] || { echo "macos-deps: macOS only" >&2; exit 1; }
	@command -v brew >/dev/null || { echo "macos-deps: Homebrew not found — install it from https://brew.sh, then re-run" >&2; exit 1; }
	@have=" $$(brew list --formula -1 | tr '\n' ' ') "; missing=; \
	for f in $(MACOS_BREW_DEPS); do case "$$have" in *" $$f "*) ;; *) missing="$$missing $$f";; esac; done; \
	if [ -n "$$missing" ]; then echo ">>> brew install$$missing" >&2; HOMEBREW_NO_AUTO_UPDATE=1 brew install $$missing; \
	else echo ">>> macos-deps: all Homebrew dependencies present" >&2; fi
macos-install:
	@[ "$(UNAME_S)" = Darwin ] || { echo "macos-install: macOS only — on Linux use sudo make install" >&2; exit 1; }
	scripts/macos-install.sh

# One entry point for both platforms: install, or update an existing install.
#   macOS:  make install       (as you; Homebrew deps, then macos-install)
#   Linux:  sudo make install  (setup on a fresh host, update once the unit exists)
install:
ifeq ($(UNAME_S),Darwin)
	$(MAKE) macos-deps
	$(MAKE) macos-install
else
	$(REQUIRE_ROOT)
	@if [ -f $(SERVICE_FILE) ]; then echo ">>> install: $(SERVICE_FILE) exists — updating" >&2; $(MAKE) update; \
	else echo ">>> install: no $(SERVICE_FILE) — first-time setup" >&2; $(MAKE) setup; fi
endif

# The deploy lock (#3409): one deploy at a time per host. `update` and `setup`
# (and so `install`, which runs one of them) take it; a second run REFUSES at
# once with a clear message instead of racing the first one's binary copy and
# restart. scripts/macos-install.sh takes the macOS counterpart.
# Deadlock-free by construction: the lock is taken NON-blocking (flock -n), so
# a deploy never waits on it and it cannot close a cycle with the locks it
# waits on later (deploy-build's /tmp/heavy) or with make land's merge lock,
# which a deploy never takes and land never holds this one.
# Same /tmp lock-file rules as the heavy lock: seed only if missing, open
# READ-ONLY (9<; fs.protected_regular=2), and `9<&-` so children (systemctl,
# the build) never inherit it; `|| exit $$?` keeps the subshell, and so the
# lock, alive until the deploy ends (#2229).
DEPLOY_LOCK ?= /tmp/foci-deploy.lock
with_deploy_lock = @[ -e $(DEPLOY_LOCK) ] || : > $(DEPLOY_LOCK); \
	( flock -n 9 || { echo "ABORT: another foci deploy (make update/setup/install) is running on this host; it holds $(DEPLOY_LOCK). Wait for it to finish, then re-run." >&2; exit 75; }; \
	$(MAKE) --no-print-directory $(1) 9<&- || exit $$? ) 9<$(DEPLOY_LOCK)

# First-time provision. Ordered explicitly (sub-make) so it is correct even
# under -j. Usually invoked by download.sh after fetching the repo.
setup:
	$(REQUIRE_ROOT)
	$(call with_deploy_lock,setup-unlocked)

setup-unlocked:
	$(REQUIRE_ROOT)
	$(MAKE) deploy-build
	$(MAKE) provision
	$(MAKE) install-shared
	$(MAKE) install-scripts
	$(MAKE) install-bin
	$(MAKE) install-lib
	$(MAKE) install-unit
	$(MAKE) install-bitwarden
	$(MAKE) install-polkit
	$(MAKE) wizard
	$(MAKE) enable
	systemctl start $(SERVICE_NAME)

# Deploy new code to an existing install. check-config runs against the FRESH
# binary before anything is installed, so a bad config aborts untouched.
#
# Everything after sync-main runs from a SNAPSHOT: a detached worktree pinned
# to the commit sync-main settled on (#2037). The live main checkout is not
# safe to build from — a concurrent `make land` fast-forwards it under the
# merge lock, which a deploy never takes, and a build that straddles that ff
# compiles a half-updated tree (seen 2026-09-25: undefined symbols and a
# missing file, exit 2, no restart). The snapshot also guarantees the deploy
# builds, installs and changelogs exactly the commit it announced.
#
# The worktree is created and removed as $(FOCI_USER) (never root, so no
# root-owned entries land in .git/worktrees). umask 022 because sudo/aisudo
# hand us umask 0117, which would check the snapshot out with no execute bit
# on its directories.
DEPLOY_SNAP_ROOT ?= /tmp
update:
	$(REQUIRE_ROOT)
	$(call with_deploy_lock,update-unlocked)

# The body of `update`, run by `update` under the deploy lock. Not meant to be
# invoked directly: that skips the lock.
update-unlocked:
	$(REQUIRE_ROOT)
	$(MAKE) sync-main
	@umask 022; \
	sha=$$(git -c safe.directory='$(CURDIR)' -C '$(CURDIR)' rev-parse HEAD) || exit 1; \
	snap='$(DEPLOY_SNAP_ROOT)'/foci-deploy-$$(echo $$sha | cut -c1-12); \
	echo ">>> update: building from snapshot $$snap ($$sha)" >&2; \
	sudo -u $(FOCI_USER) git -C '$(CURDIR)' worktree remove --force "$$snap" 2>/dev/null; rm -rf "$$snap"; \
	sudo -u $(FOCI_USER) git -c core.sharedRepository=false -C '$(CURDIR)' worktree add -q --detach "$$snap" $$sha || exit 1; \
	rc=0; $(MAKE) -C "$$snap" deploy-from-snapshot || rc=$$?; \
	rm -rf "$$snap"; sudo -u $(FOCI_USER) git -C '$(CURDIR)' worktree prune; \
	exit $$rc

# The post-sync half of `update`. Run by `update` inside the snapshot worktree;
# not meant to be invoked on the live checkout.
deploy-from-snapshot:
	$(REQUIRE_ROOT)
	$(MAKE) deploy-build
	$(MAKE) check-config-built
	$(MAKE) install-bin
	$(MAKE) install-lib
	$(MAKE) install-docs
	$(MAKE) install-scripts
	$(MAKE) install-unit
	$(MAKE) install-bitwarden
	$(MAKE) stage-changelog
	$(MAKE) protect-config
	$(MAKE) restart
