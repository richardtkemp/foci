#!/usr/bin/env bash
# seal-test.sh — runs the `make test` / `make integration` / `make test-one`
# go-test invocation sealed under a Landlock write-whitelist BY DEFAULT
# (foci_todo #1523, implementing the investigation in #1517). Invoked by the
# Makefile, not run directly by a person.
#
# Usage: seal-test.sh <unit|integration|one> <TESTDIR> <LOGFILE> <parallel-n> \
#          <GOCACHE_PIN> <GOMODCACHE_PIN> <GOPATH_PIN> [PKG] [RUN] [VERBOSE] [COUNT]
#
#   PKG is only used by the `one` mode — see run_one below. RUN
#   and COUNT also apply to `integration` (e.g. looping one L2 test to repro a
#   flake, foci_todo #2044); PKG is ignored there. COUNT also applies to
#   `unit` (make test COUNT=1: every package runs, uncached, #2559).
#   VERBOSE (make's V=1) is accepted and ignored: every run now passes go
#   test's -v (foci_todo #2348, see GOTEST_FLAGS), so a PASSING test's t.Logf
#   output always reaches LOGFILE (the need behind #1982's V=1).
#
#   foci_todo #1709: this is the ONE place
#   the harness environment (TESTENV/SEAL) is constructed; unit/integration/
#   one all consume the SAME arrays below rather than each deriving their
#   own, so a single-package run cannot silently diverge from `make test`'s
#   environment — the exact failure mode (a hand-rolled `go test ./<pkg>/`
#   dropping FOCI_TMPDIR et al.) this mode exists to make unnecessary.
#
#   TESTDIR must already exist, with a TESTDIR/home subdir (the Makefile
#   creates both — see #1521, which redirects $HOME there so tests can't
#   scribble into the live account's real home).
#   LOGFILE is truncated (then, if FGW_HEAVY_ACQUIRED is set, given an
#   ">>> acquired heavy lock [<time>]" line, #2369) and then holds the FULL transcript of everything
#   this script ran (sealed pass, diagnostic re-runs) — the Makefile's own
#   PASS/FAILED summary greps it afterwards, same as before this script
#   existed.
#   GOCACHE_PIN/GOMODCACHE_PIN/GOPATH_PIN are the Makefile's own `go env`
#   values, resolved under the REAL $HOME at Makefile-parse time (#1521) —
#   passed in rather than re-resolved here because by the time this script
#   runs, HOME is about to be overridden to TESTDIR/home, and GOCACHE et al
#   default to HOME-relative paths, which would otherwise make every sealed
#   run start from an empty, freshly-whitelisted cache instead of the shared
#   warm one.
#
# ---- What "sealed" means here --------------------------------------------
# The whole `go test` process tree (go test itself, every per-package test
# binary it forks, and anything THEY spawn — tmux, git, chrome, ...) is
# wrapped in one `bin/llbox -w <whitelist> -- ...` invocation. Landlock rules
# are inherited across exec/fork, so one seal at the top covers the entire
# tree. bin/llbox degrades gracefully on its own (old kernel / Landlock LSM
# disabled / non-Linux) — see scripts/llbox — so this script does not need
# its own unsupported-kernel branch; it just always asks to be sealed.
#
# ---- Whitelist (verified empirically, foci_todo #1517) -------------------
#   TESTDIR                  all test-generated state; $HOME lives at
#                            TESTDIR/home (Landlock rules apply to
#                            subdirectories of an already-whitelisted anchor)
#   GOCACHE (GOCACHE_PIN)    go build/test binary cache
#   GOMODCACHE (GOMODCACHE_PIN) go module cache — NOT exercised by #1517 (modules
#                            were already resolved on that run), but a cold
#                            `go mod download` on a fresh clone needs this
#                            writable, so it's whitelisted proactively (Dick's
#                            explicit instruction, #1523) rather than waiting
#                            for it to bite a green-field CI run
#   /dev/null                write-class opens for redirect targets (shell
#                            scripts, `git init -q`, subprocess stdio, ...)
#   /dev/ptmx, /dev/pts      tmux PTY master alloc + dynamically-numbered
#                            slave device nodes
#   /dev/shm                 Chrome's shared-memory IPC segments
#   ROD_CACHE_DIR            go-rod's downloaded Chromium (foci_todo #2541):
#                            see the ROD_CACHE_DIR block below
# GOCACHE/GOMODCACHE are mkdir -p'd below before being whitelisted: llbox
# opens each whitelist path to get an anchor fd, which fails if the
# directory doesn't exist yet — exactly the fresh-clone case GOMODCACHE is
# here to protect.
#
# ---- The diagnostic re-run --------------------------------------------------
# A sealed failure can surface as a MISLEADING error rather than an obvious
# permission-denied (e.g. a rename between two already-whitelisted
# directories fails with EXDEV — "invalid cross-device link" — if the
# Landlock REFER bit is missing; llbox sets it, but a future regression or a
# genuinely-new whitelist gap could reproduce the same shape of confusion).
# So: whenever a package fails under seal, re-run THAT package unsealed. If
# it then passes, re-run it sealed once more: a pass there too rules out the
# sandbox and is reported as "not a sandbox write, cause unknown", with the
# failing tests and any panic from the original run (#2132, #2723); if it
# fails sealed again, print a loud,
# unmissable message — the failure was the sandbox, not the code — converting the worst failure mode (a misleading
# error that reads like a real bug) into the most informative one. This is
# purely diagnostic: it never changes the run's exit status, because "passes
# unsealed" means the sealed run's failure was real and needs a whitelist fix
# or a code fix, not that the test suite as a whole should be reported green.
set -u

MODE="${1:?usage: seal-test.sh <unit|integration|one> <TESTDIR> <LOGFILE> <parallel-n> <GOCACHE_PIN> <GOMODCACHE_PIN> <GOPATH_PIN> [PKG] [RUN]}"
TESTDIR="${2:?}"
LOGFILE="${3:?}"
PARALLEL="${4:?}"
GOCACHE_DIR="${5:?}"
GOMODCACHE_DIR="${6:?}"
GOPATH_DIR="${7:?}"
PKG="${8:-}"
RUNFILTER="${9:-}"
# ${10} is VERBOSE (make's V=1): accepted and ignored; see the header.
COUNT="${11:-}"

LLBOX="bin/llbox"
# The Makefile's heavy lock. SEAL_TEST_HEAVY_LOCK is for scripts/tests/seal-test-test.sh only.
HEAVY_LOCK_FILE="${SEAL_TEST_HEAVY_LOCK:-/tmp/heavy}"

: > "$LOGFILE"
# #2369: the Makefile creates LOGFILE before it waits for /tmp/heavy, so the log's
# birth->mtime span mixes queue time with test time. Record when the lock was
# taken (FGW_HEAVY_ACQUIRED, set by the Makefile after flock; unset when the lock
# is left to the caller, whose helper writes its own line into go's output).
if [ -n "${FGW_HEAVY_ACQUIRED:-}" ]; then
  echo ">>> acquired heavy lock [$FGW_HEAVY_ACQUIRED]" >> "$LOGFILE"
fi

# GOMODCACHE in particular may not exist yet on a fresh clone before the
# first `go mod download` — mkdir -p it defensively so llbox's whitelist
# open() (which needs the anchor to already exist) doesn't fail on exactly
# the green-field run this is meant to protect (foci_todo #1523).
mkdir -p "$GOCACHE_DIR" "$GOMODCACHE_DIR"

# go-rod's launcher.New() never looks for an installed Chrome: it runs the
# Chromium revision it pins, downloaded into $HOME/.cache/rod/browser. HOME is
# a fresh TESTDIR/home on every run, so every run that launched a browser
# downloaded it again (190 MB Linux, 136 MB macOS): 11 s download + 4 s unzip on
# the NUC, 26 s + 1 s on the Mac Pro, charged to whichever test launched first
# (foci_todo #2541). Point that path at a cache that outlives the run, the way
# the Go caches are pinned. It is a dedicated dir, not the account's real
# ~/.cache/rod, because rod deletes and re-fetches a revision that fails its
# check, and the live gateway runs from the real one. Whitelisted so the first
# run on a host can download into it; rod serialises concurrent downloads with
# its own host-wide port lock.
ROD_CACHE_DIR="${FOCI_TEST_ROD_CACHE:-$HOME/.cache/foci-test-rod}"
mkdir -p "$ROD_CACHE_DIR" "$TESTDIR/home/.cache"
ln -sfn "$ROD_CACHE_DIR" "$TESTDIR/home/.cache/rod"

WHITELIST="$TESTDIR,$GOCACHE_DIR,$GOMODCACHE_DIR,$ROD_CACHE_DIR,/dev/null,/dev/ptmx,/dev/pts,/dev/shm"

# ---- A fixed environment (foci_todo #2348) ---------------------------------
# go test keys a cached result on every env var a test reads (os.Getenv,
# exec.LookPath's PATH), so an inherited env made the SAME code miss the cache
# whenever the caller's shell differed: the factory puts a per-snapshot
# runs/snapshots/<tree>/bin first on PATH (25 of 87 packages re-ran, the slow
# ones), and agent shells add CLAUDE_CODE_*, FOCI_*, LD_PRELOAD, proxies, ...
# So the tests start from `env -i` and see only what is listed here:
#   PATH        fixed: the Go toolchain's own bin, then the system dirs.
#               Tests DO need PATH (they exec bash, sh, git, tmux, jq, python3,
#               sqlite3, soffice, chromium, mmdc, crontab, ...), but every tool
#               they use is in a system dir, so its value need not vary. `go`
#               is run from GOROOT/bin, not through the caller's PATH (which in
#               the factory starts with a `go` guard that needs make's MAKELEVEL).
#   USER        the account, from id(1) rather than the shell.
#   PWD         the LOGICAL cwd, i.e. the Makefile's fixed /tmp/fgw/src-<user>
#               symlink (#2238). go's os.Getwd trusts $PWD; without it the
#               tests see the checkout's real path and every checkout misses.
#   GO*, CGO_*  the caller's Go configuration (GOFLAGS, GOTOOLCHAIN, ...):
#               build settings, not shell noise; unset in normal use.
#   OPTIN_VARS  deliberate opt-ins to live tests (see each test's skip line).
#               Values are never written to the log (one is an API key).
#   the rest    the sandbox dirs and pinned Go caches below.
GOROOT_DIR=$(go env GOROOT)
TEST_PATH="$GOROOT_DIR/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
# macOS: the Makefile exports DARWIN_TOOL_PATH (Homebrew GNU tools + brew bin),
# where tests find tmux, jq and bash 5. It goes AFTER the system dirs, as on a
# real agent PATH: Homebrew is owned by the login user, so a brew binary that
# shadowed /bin/ls would be (correctly) refused by auto-approve's
# replaceable-binary veto, and tests of "a matching rule approves" would fail.
# DARWIN_TOOL_PATH_FIRST (Homebrew sqlite only) is the one exception: Apple's
# sqlite3 cannot do the -readonly WAL opens the ops scripts rely on.
if [ "$(uname -s)" = Darwin ] && [ -n "${DARWIN_TOOL_PATH:-}" ]; then
	TEST_PATH="${DARWIN_TOOL_PATH_FIRST:+$DARWIN_TOOL_PATH_FIRST:}$TEST_PATH:$DARWIN_TOOL_PATH"
fi
# macOS: a bare `sh` on PATH resolves to /bin/sh, which is a stub that execs bash
# 3.2 (2.3 ms to start, against 1.25 ms for /bin/dash, which every Mac ships and
# which is what /bin/sh is on the NUC; #2549). A fixed dir (not per run: PATH is
# part of go test's cache key) with sh -> /bin/dash goes first, so tests that exec
# "sh" by name get dash. A script's #!/bin/sh line still names /bin/sh directly.
if [ "$(uname -s)" = Darwin ] && [ -x /bin/dash ]; then
	SH_SHIM=/private/tmp/fgw-shbin
	mkdir -p "$SH_SHIM" && ln -sfn /bin/dash "$SH_SHIM/sh" && TEST_PATH="$SH_SHIM:$TEST_PATH"
fi
OPTIN_VARS=(FOCI_BROWSER_BIN FOCI_CODEX_LIVE_ROOT FOCI_CODEX_BIN FOCI_OPENCODE_LIVE FOCI_OPENCODE_BIN ANTHROPIC_API_KEY FOCI_FISH_LIVE_TOKEN_FILE FOCI_FISH_LIVE_PCM)
PASSTHRU=()
PASSTHRU_SHOWN=()
for v in $(compgen -e); do
  case "$v" in
  GOCACHE | GOMODCACHE | GOPATH) continue ;; # pinned below
  GO* | CGO_*) PASSTHRU+=("$v=${!v}") PASSTHRU_SHOWN+=("$v=${!v}") ;;
  esac
done
for v in "${OPTIN_VARS[@]}"; do
  [ -n "${!v+set}" ] || continue
  PASSTHRU+=("$v=${!v}")
  PASSTHRU_SHOWN+=("$v=<set>")
done
# HEAVY_LOCK_HELD (foci_todo #2396): the Makefile holds /tmp/heavy for this whole
# run and says so to the tests, so a build-cache helper inside them that takes
# the lock lazily does not wait on a lock its own ancestor holds. Unset by default.
if [ -n "${HEAVY_LOCK_HELD:-}" ]; then
  PASSTHRU+=("HEAVY_LOCK_HELD=$HEAVY_LOCK_HELD")
  PASSTHRU_SHOWN+=("HEAVY_LOCK_HELD=$HEAVY_LOCK_HELD")
fi
PINNED=("PATH=$TEST_PATH" "USER=$(id -un)" "PWD=$PWD" "TMPDIR=$TESTDIR" "FOCI_TMPDIR=$TESTDIR" "FOCI_TEST_TMPDIR=$TESTDIR" \
  "HOME=$TESTDIR/home" "GOCACHE=$GOCACHE_DIR" "GOMODCACHE=$GOMODCACHE_DIR" "GOPATH=$GOPATH_DIR")
# macOS: the test binaries run from MD5-named copies that XProtect has already
# scanned (scripts/test-memcap.sh, foci_todo #2551). The dir outlives the run,
# like the Go caches; a copy not run for 12 h is removed here. It is not in the
# sandbox whitelist: Landlock is Linux-only, and this is macOS-only.
# FOCI_TEST_BIN_REUSE=0 (read here: the tests' env -i would drop it) turns it off.
BIN_CACHE=
if [ "$(uname -s)" = Darwin ] && [ "${FOCI_TEST_BIN_REUSE:-1}" != 0 ]; then
  BIN_CACHE="${FOCI_TEST_BIN_CACHE_DIR:-$HOME/Library/Caches/foci-test-bins}"
  mkdir -p "$BIN_CACHE"
  find "$BIN_CACHE" -mindepth 1 -maxdepth 1 -type d -mmin +720 -exec rm -rf {} +
  PINNED+=("FOCI_TEST_BIN_CACHE=$BIN_CACHE")
fi
TESTENV=(env -i "${PASSTHRU[@]}" "${PINNED[@]}")
TESTENV_SHOWN=("${PASSTHRU_SHOWN[@]}" "${PINNED[@]}")

# The go test flags every unit and single-package run shares (foci_todo #2348).
# Test flags are part of go's test-cache key, so `make test`, a plain
# `make test-one PKG=`, and the factory gates (which want per-test results and
# used to add V=1 for them) must pass the SAME set to reuse each other's
# results. -v is therefore always on: per-test PASS/FAIL/SKIP lines and t.Logf
# output are in LOGFILE for every run, and the terminal still shows only the
# summary. -run and -count are added per run and do change the key.
# -ldflags=-w drops DWARF debug info from the test binaries: linking the
# cmd/foci-gw test binary took 5.1 s with it and 3.0 s without (make
# bench-test-build, 2026-10-12). Stack traces and runtime.Caller still work;
# only a debugger loses symbols, and none is used on test binaries.
# -s also drops the symbol table (foci_todo #2551), as the release build does
# (the Makefile's LDFLAGS): stack traces use the pclntab, which stays. A
# smaller binary links faster and, on macOS, is faster to scan: XProtect reads
# every new executable before its first run, at about 17 ms per MB on the Pro.
# MEMCAP: every test binary runs under scripts/test-memcap.sh, on every run
# (Dick 2026-10-25, foci_todo #2559: "cap everywhere + cached"). On Linux it
# stops a binary whose OWN resident memory passes 1 GB (SIGQUIT goroutine dump,
# then SIGKILL), so a test that spins and allocates fails fast as an ordinary
# test failure instead of growing until memory_guard kills it under box-wide
# pressure (foci_todo #2436). On macOS it runs each binary from an MD5-named
# copy XProtect already scanned (#2551). go test passes -test.testlogfile only
# when there is no -exec program, so the wrapper passes it itself and results
# stay cacheable. Absolute path: go test runs the -exec program from each
# package's directory. $PWD is the stable /tmp/fgw/src-<user> link, so the path
# (part of go's test-cache key) is the same in every run.
EXEC=(-exec "$PWD/scripts/test-memcap.sh")
GOTEST_FLAGS=(-trimpath "-ldflags=-s -w" -parallel=16 -v "${EXEC[@]}")

if [ -n "${FOCI_TEST_UNSEALED:-}" ]; then
  echo ">>> FOCI_TEST_UNSEALED=1 set — skipping Landlock sealing entirely" | tee -a "$LOGFILE" >&2
  SEAL=()
else
  SEAL=("$LLBOX" -w "$WHITELIST" --)
fi

# ---- Heavy-lock lines (foci_todo #2412) -------------------------------------
# With FGW_HEAVY_LOCK=external the build-cache helper (gocache-overlay -lock)
# takes /tmp/heavy itself on the first cache miss and says so on go's stderr:
#   >>> waiting for heavy lock ... [HH:MM:SS] (...)
#   >>> acquired heavy lock [HH:MM:SS] (...)
# go's output goes to LOGFILE, which no caller shows, so the factory's timeline
# charts (which read these lines from the build's own output) never saw a wait.
# go_test_logged therefore appends ALL of go's output to LOGFILE, as before,
# and also copies just these lines to stderr AS THEY COME: one chart times the
# wait by when each line arrives. Its status is the go command's.
# tee -p: if stderr goes away, keep writing LOGFILE rather than dying (and
# taking go test with it on SIGPIPE).
HEAVY_LOCK_LINE='^>>> (waiting for|acquired) heavy lock'
go_test_logged() {
  "$@" 2>&1 | tee -p -a "$LOGFILE" | { grep --line-buffered -E "$HEAVY_LOCK_LINE" >&2; true; }
  return "${PIPESTATUS[0]}"
}

# failure_excerpt <pkg> <nlines>
# From the first <nlines> lines of $LOGFILE (the run BEFORE any re-run), the
# last output block of <pkg> that ended in `FAIL\t<pkg>`: its `--- FAIL:` lines
# (each with up to 3 indented message lines after it) and its first `panic:`
# line with up to 12 lines of stack. At most 40 lines. go test prints each
# package's output as one unbroken block, ended by its ok/FAIL summary line.
failure_excerpt() {
  head -n "$2" "$LOGFILE" 2>/dev/null | awk -v pkg="$1" '
    /^(ok|FAIL|\?)[ \t]/ { if ($1 == "FAIL" && $2 == pkg) { blk = buf; nb = n } buf = ""; n = 0; next }
    { buf = buf $0 "\n"; n++ }
    END {
      if (nb == 0) exit
      split(blk, L, "\n"); out = 0; follow = 0; pan = 0; seenp = 0
      for (i = 1; i <= nb && out < 40; i++) {
        l = L[i]
        if (!seenp && l ~ /^panic: /) { seenp = 1; pan = 13 }
        if (pan > 0) { print l; out++; pan--; continue }
        if (l ~ /^[ \t]*--- FAIL: /) { print l; out++; follow = 3; continue }
        if (follow > 0 && l ~ /^[ \t]/ && l !~ /^[ \t]*(=== |--- )/) { print l; out++; follow--; continue }
        follow = 0
      }
    }'
}

# diagnostic_rerun <extra go-test flags...>
# Scans $LOGFILE (built up so far) for go test's own `FAIL <pkg>` summary
# lines and re-runs each one unsealed (then, if that passes, sealed again) to
# tell a real failure from a sealing artifact. Never touches the
# caller's exit status — purely explanatory.
diagnostic_rerun() {
  local extra_flags=("$@")
  local failed
  failed=$(grep -oP '^FAIL\t\K\S+' "$LOGFILE" 2>/dev/null | sort -u || true)
  [ -z "$failed" ] && return 0
  # The re-runs append to LOGFILE: excerpts read only the lines before them.
  local orig_lines
  orig_lines=$(wc -l <"$LOGFILE")
  # A package that failed by TIMING OUT is a hang (deadlock, missed wakeup),
  # not a sandbox write: re-running it unsealed only holds the /tmp/heavy lock
  # for another full timeout (foci_todo #2290). go test prints the panic inside
  # the package's own (unbroken) output block, before its FAIL line.
  local hung
  hung=$(awk '/^panic: test timed out after /{t=1} /^(ok|FAIL)\t/{if($1=="FAIL"&&t)print $2; t=0}' "$LOGFILE" 2>/dev/null | sort -u)
  if [ -n "$hung" ]; then
    local h
    while IFS= read -r h; do
      echo ">>> DIAGNOSTIC: $h TIMED OUT — a hang, not a sandbox artifact; not re-run. See the 'running tests:' list above its FAIL line for the stuck test." | tee -a "$LOGFILE" >&2
    done <<<"$hung"
    failed=$(comm -23 <(printf '%s\n' "$failed") <(printf '%s\n' "$hung"))
    [ -z "$failed" ] && return 0
  fi

  {
    echo ""
    echo "=== diagnostic re-run: retrying sealed failures UNSEALED to isolate a sandbox artifact from a real bug ==="
  } >> "$LOGFILE"
  # -count=1 re-runs always run the tests, so the Go cache cannot cover them: with
  # FGW_HEAVY_LOCK=external (the caller locks lazily, on a cache miss) take
  # /tmp/heavy up front here, and say so to the re-runs (foci_todo #2396).
  local env=("${TESTENV[@]}") locked=""
  if [ "${FGW_HEAVY_LOCK:-}" = external ] && [ -z "${HEAVY_LOCK_HELD:-}" ]; then
    echo ">>> diagnostic re-run: waiting for heavy lock ($HEAVY_LOCK_FILE) ... [$(date +%T)]" >&2
    if ! { exec 8<"$HEAVY_LOCK_FILE" && flock 8; }; then
      echo ">>> diagnostic re-run SKIPPED: could not take $HEAVY_LOCK_FILE (it does not run unlocked)" | tee -a "$LOGFILE" >&2
      return 0
    fi
    locked=1
    echo ">>> diagnostic re-run: acquired heavy lock [$(date +%T)]" >&2
    env+=("HEAVY_LOCK_HELD=$HEAVY_LOCK_FILE")
  fi
  local pkg
  while IFS= read -r pkg; do
    [ -z "$pkg" ] && continue
    echo "--- unsealed re-run: $pkg ---" >> "$LOGFILE"
    if go_test_logged "${env[@]}" nice -n 19 go test -trimpath "-ldflags=-s -w" -count=1 "${EXEC[@]}" "${extra_flags[@]}" "$pkg" 8<&-; then
      # A pass unsealed is also what a flake looks like. Only a second sealed
      # failure pins it on the sandbox (#2132).
      echo "--- sealed re-run: $pkg ---" >> "$LOGFILE"
      if go_test_logged "${SEAL[@]}" "${env[@]}" nice -n 19 go test -trimpath "-ldflags=-s -w" -count=1 "${EXEC[@]}" "${extra_flags[@]}" "$pkg" 8<&-; then
        # A pass on re-run proves only "not a sandbox write". It does not
        # prove a flake: the cause can be timing, or state that another test
        # left behind (a shared global, t.Parallel) (#2723).
        {
          echo ">>> DIAGNOSTIC: $pkg passes on re-run (unsealed and sealed): not a sandbox write. Cause unknown: timing, or state leaked between tests (shared globals, t.Parallel). Find the cause before you retry. The original failure:"
          local excerpt
          excerpt=$(failure_excerpt "$pkg" "$orig_lines")
          if [ -n "$excerpt" ]; then
            sed 's/^/>>>   /' <<<"$excerpt"
          else
            echo ">>>   (no '--- FAIL:' or 'panic:' lines for $pkg in $LOGFILE)"
          fi
        } | tee -a "$LOGFILE" >&2
      elif [ ! -d "$TESTDIR" ]; then
        # Every t.TempDir() then fails in 0.00 s, which says nothing about the sandbox (#2910).
        echo ">>> DIAGNOSTIC: $TESTDIR was removed during the sealed re-run of $pkg, so its failures say nothing: another process deleted the test dir (a make test or test-one that does not hold this run's heavy lock)." | tee -a "$LOGFILE" >&2
      else
        echo ">>> DIAGNOSTIC: $pkg fails SEALED again but passes UNSEALED — it is writing outside the sandbox. Add the path to the whitelist in scripts/seal-test.sh, or stop writing there." | tee -a "$LOGFILE" >&2
      fi
    else
      echo ">>> $pkg fails both sealed and unsealed — a real test failure, not a sealing artifact." | tee -a "$LOGFILE" >&2
    fi
  done <<<"$failed"
  if [ -n "$locked" ]; then exec 8<&-; fi
}

# env_header <label>
# Logs the label plus the exact TESTENV assignments this run is about to use
# (the whole env: TESTENV starts from env -i), opt-in values masked.
# Same array for every mode (see the top-of-file note) — this line is what
# lets a peer (or foci_todo #1709's own verification) DIFF two runs' logs and
# see the environment matched, instead of taking it on faith.
env_header() {
  echo "=== $1 (env -i ${TESTENV_SHOWN[*]}) [$(date +%FT%T%z)] ===" >> "$LOGFILE"
}

# The slowest packages, slowest first (wall seconds in a full run on the NUC and
# the Mac Pro, 2026-10-24). go test starts packages in the order it is given
# them, and -p of them at a time; given ./... it went alphabetically, so a slow
# package late in the alphabet (internal/tools, internal/tools/browser) started
# when most of the run was over and ran on alone (foci_todo #2551). Naming
# these first lets the many small packages fill in around them. Only the ORDER
# changes: every package is still tested, whether or not it is listed here, and
# a name here that no longer exists is skipped.
SLOW_FIRST=(
  foci/internal/agent foci/internal/app foci/internal/tools/browser
  foci/internal/delegator/ccstream foci/cmd/foci-call foci/internal/memory
  foci/internal/periodic foci/internal/discord foci/internal/command
  foci/internal/delegator/codex foci/internal/tools foci/internal/delegator/opencode
  foci/cmd/foci foci/internal/session foci/cmd/foci-gw foci/internal/delegator/accounting
  foci/internal/mermaid foci/internal/telegram foci/internal/askgw foci/internal/tools/tmux
)

# unit_packages: the packages of ./... with SLOW_FIRST's first, one per line.
# If go list fails, just ./... (go test then reports the same error itself).
unit_packages() {
  local all p
  if ! all=$("${TESTENV[@]}" go list ./...); then
    echo ./...
    return
  fi
  for p in "${SLOW_FIRST[@]}"; do
    grep -qxF -- "$p" <<<"$all" && echo "$p"
  done
  grep -vxF -f <(printf '%s\n' "${SLOW_FIRST[@]}") <<<"$all"
}

# run_unit — the whole unit suite. Go serves each unchanged package's result
# from its test cache ("(cached)" in the log). COUNT=N (make test COUNT=1, the
# measurement mode, foci_todo #2559) passes -count=N, so every package runs.
run_unit() {
  check_count
  local count_flag=()
  if [ -n "$COUNT" ]; then
    count_flag=(-count="$COUNT")
    echo ">>> make test COUNT=$COUNT: go's test cache is bypassed, every package runs" | tee -a "$LOGFILE" >&2
  fi
  env_header "sealed unit suite${COUNT:+ -count=$COUNT (UNCACHED)}"
  start_script_suites
  local pkgs=() p # no mapfile: macOS /bin/bash is 3.2
  while IFS= read -r p; do pkgs+=("$p"); done < <(unit_packages 2>>"$LOGFILE")
  [ "${#pkgs[@]}" -gt 0 ] || pkgs=(./...)
  go_test_logged "${SEAL[@]}" "${TESTENV[@]}" nice -n 19 go test "${GOTEST_FLAGS[@]}" "${count_flag[@]}" -p="$PARALLEL" -timeout "$(test_timeout "${COUNT:-1}")" "${pkgs[@]}"
  local status=$?

  diagnostic_rerun -timeout "$(test_timeout)"

  finish_script_suites || status=1
  return "$status"
}

# Shell-script suites. They ran nowhere before, so mdq-test.sh sat red on
# main unnoticed (#1976) — and scripts/tests/ (the repo's own tooling, e.g.
# ci-failed-tests.sh, test-fail-summary.sh) stayed ungated even after that,
# because this loop only named the shared/ dir (#2076). Run unsealed: they
# need git and the real mdq/jq binaries. Each prints its own "FAIL ..."
# lines, which the Makefile's failure summary picks up.
#
# They run at the SAME TIME as go test (#2550), and at the same time as each
# other (foci_todo #2551): one after another they were the critical path of a
# Mac run (30 s against go test's 24 s). Each suite works in its own mktemp dir;
# the ones that run `make -n` meet /tmp/heavy and the test dirs only in the
# commands make prints (it does create an empty, uniquely named log file under
# /tmp/fgw per dry run, as it always did). Each writes
# its own files under $TESTDIR/scripts-out; finish_script_suites waits for them
# and appends them to the log in order, in the format the loop used to write
# directly.
start_script_suites() {
  SCRIPTS_OUT="$TESTDIR/scripts-out"
  rm -rf "$SCRIPTS_OUT" # a TESTDIR reused by a second run must not replay the first's suites
  mkdir -p "$SCRIPTS_OUT"
  (
    n=0
    for t in scripts/tests/*.sh shared/scripts/tests/*.sh; do
      [ -e "$t" ] || continue
      n=$((n + 1))
      printf '%s\n' "$t" > "$SCRIPTS_OUT/$n.name"
      { bash "$t" > "$SCRIPTS_OUT/$n.log" 2>&1; echo $? > "$SCRIPTS_OUT/$n.rc"; } &
    done
    wait
    exit 0 # a suite's status is its .rc file; the loop's last test must not leak out
  ) 8<&- &
  SCRIPTS_PID=$!
}

# finish_script_suites: wait for the job, append each suite's output to the log;
# returns 1 if any suite failed. (No namerefs: macOS /bin/bash is 3.2.)
finish_script_suites() {
  local f n t failed=0
  wait "$SCRIPTS_PID"
  for f in "$SCRIPTS_OUT"/*.name; do
    [ -e "$f" ] || continue
    n=$(basename "$f" .name)
    t=$(cat "$f")
    echo "=== script test: $t ===" >> "$LOGFILE"
    cat "$SCRIPTS_OUT/$n.log" >> "$LOGFILE"
    if [ "$(cat "$SCRIPTS_OUT/$n.rc" 2>/dev/null)" != 0 ]; then
      echo "FAIL script test: $t" >> "$LOGFILE"
      failed=1
    fi
  done
  return "$failed"
}

# test_timeout [count] — go test's per-package -timeout (foci_todo #2290). go's
# default is 10m, so one hung test held the /tmp/heavy lock 10 min (20 with the
# diagnostic re-run) while every other build queued behind it. The slowest
# package takes ~48s under a full suite (2026-10-10), so 180s per pass is ~4x
# headroom. TEST_TIMEOUT (make's TIMEOUT=, a go duration) overrides it. run_unit
# and run_one pass the SAME value: test flags are part of go's test-cache key,
# so a package `make test` passed is still served from cache by test-one.
test_timeout() {
  local count="${1:-1}"
  if [ -n "${TEST_TIMEOUT:-}" ]; then echo "$TEST_TIMEOUT"; else echo "$((180 * count))s"; fi
}

# check_count — COUNT (make's COUNT=N) repeats the run N times, e.g. to check
# a flake fix. It replaces a bare `go test -count=N`, which agents may not run.
check_count() {
  if [ -n "$COUNT" ] && ! [[ "$COUNT" =~ ^[1-9][0-9]*$ ]]; then
    echo "seal-test.sh: COUNT must be a positive integer, got '$COUNT'" >&2
    exit 2
  fi
}

# run_integration — the whole L2 suite, or (RUN set) only the matching tests,
# optionally repeated COUNT times (foci_todo #2044). The timeout scales with
# COUNT so a repeat loop isn't cut off by the single-pass budget.
run_integration() {
  check_count
  local count="${COUNT:-1}"
  env_header "sealed integration suite${RUNFILTER:+ -run $RUNFILTER} -count=$count"
  # TEST_TIMEOUT (make's TIMEOUT=) overrides the budget: the -race run needs more (#2909).
  local extra=(-count="$count" -timeout "${TEST_TIMEOUT:-$((600 * count))s}")
  local filter=()
  [ -n "$RUNFILTER" ] && filter=(-run "$RUNFILTER")
  go_test_logged "${SEAL[@]}" "${TESTENV[@]}" nice -n 19 go test -tags=integration "${EXEC[@]}" "${extra[@]}" "${filter[@]}" \
    -parallel="$PARALLEL" -v ./test/integration/... ./internal/testharness/...
  local status=$?

  # A filter that matches nothing "passes" with zero tests run — refuse that
  # rather than report a green that tested nothing.
  if [ -n "$RUNFILTER" ] && ! grep -q '^=== RUN' "$LOGFILE"; then
    echo "seal-test.sh: RUN='$RUNFILTER' matched no integration tests" | tee -a "$LOGFILE" >&2
    return 1
  fi

  # The re-runs are -count=1, so they get the single-pass budget. Without a
  # -timeout they got go's default 10m, under the -race run's TIMEOUT (#3133).
  diagnostic_rerun -tags=integration -timeout "${TEST_TIMEOUT:-600s}" "${filter[@]}"
  return "$status"
}

# run_one — the fail-arm iteration target (foci_todo #1709): one package
# (required), optionally narrowed with -run, through the IDENTICAL
# SEAL/TESTENV arrays run_unit uses — never re-derive them here. RUNFILTER
# empty means "whole package", same as `go test ./pkg/` with no -run. -v is
# always on (GOTEST_FLAGS), so t.Logf reaches LOGFILE even on a PASS.
run_one() {
  if [ -z "$PKG" ]; then
    echo "seal-test.sh: mode 'one' requires PKG (arg 8), e.g. ./internal/agent/" >&2
    exit 2
  fi
  check_count
  env_header "sealed single-package run: $PKG${RUNFILTER:+ -run $RUNFILTER}${COUNT:+ -count=$COUNT}"
  # No default -count: go test's result cache serves a package whose test
  # binary and inputs are unchanged (the Makefile's shared TESTDIR keeps TMPDIR
  # stable for exactly this). COUNT=N (e.g. a flake check) passes -count=N,
  # which always runs for real. GOTEST_FLAGS matches run_unit exactly: test
  # flags are part of the cache key, so a package make test already passed is
  # served from cache here too.
  local extra=()
  [ -n "$COUNT" ] && extra+=(-count="$COUNT")
  [ -n "$RUNFILTER" ] && extra+=(-run "$RUNFILTER")
  go_test_logged "${SEAL[@]}" "${TESTENV[@]}" nice -n 19 go test "${GOTEST_FLAGS[@]}" -timeout "$(test_timeout "${COUNT:-1}")" "${extra[@]}" "$PKG"
  local status=$?

  # Re-run with the SAME -run filter and -timeout: without them a narrowed run's
  # re-run ran the whole package, under go's 10m default (foci_todo #2290).
  local rerun=(-timeout "$(test_timeout "${COUNT:-1}")")
  [ -n "$RUNFILTER" ] && rerun+=(-run "$RUNFILTER")
  diagnostic_rerun "${rerun[@]}"
  return "$status"
}

case "$MODE" in
unit) run_unit ;;
integration) run_integration ;;
one) run_one ;;
*)
  echo "seal-test.sh: unknown mode '$MODE' (want unit|integration|one)" >&2
  exit 2
  ;;
esac
