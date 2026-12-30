// Package configcheck is the one config validity check behind
// `foci check config` (#2223), which is both the deploy gate (make
// check-config, scripts/macos-install.sh) and the agent's offline check: a
// pre-flight validation of the config file that runs WITHOUT starting the
// server, opening databases, rotating the production log, or creating any
// directories. foci-gw has no entry point to it (its -check-config was
// dropped, #2788). Run takes the caller's missing-file hint, so the hint
// names the caller's own flag.
//
// It also owns the config-derived auto-approve helpers the gateway's startup
// reports share with the preview below (AgentConsultsAllowlist,
// SubstitutableBuiltinsFor, ApplySubstitutabilityMode), so the two reporters
// cannot disagree.
package configcheck

//
// Purpose: a deploy (make update → check-config-built) builds new binaries,
// then runs `bin/foci check config` (as root, against each service's -config
// path, with HOME set to its WorkingDirectory) BEFORE installing anything or
// stopping the running daemon. If the new binary cannot load a config (a parse/validate error, or —
// under the strict policy — any unknown/deprecated key such as a renamed
// setting), the check exits non-zero and the deploy aborts, leaving the running
// foci untouched. Without this, config incompatibilities were only discovered
// after the old daemon had already been replaced, bricking the service.
//
// Besides the load verdict, the check previews the auto-approving that will
// stop, so a deploy can be judged before it lands (#1897):
//
//   - every auto_approve entry the startup drop will ignore, per scope (the
//     global [permissions] block or the agent by id), with the reason and the
//     path execguard gave;
//   - every entry naming a command on no directory of PATH, kept but approved
//     unchecked;
//   - every built-in group command (read-only, safe-write) the match-time
//     veto will refuse — once per group and command, and only for the agents
//     the groups are live for (delegated backends that still ask for
//     approval; see AgentConsultsAllowlist) — with the reason and the path. A
//     vetoed built-in otherwise just falls through to an approval prompt
//     silently;
//   - one summary line with the count and the sorted command names.
//
// It also warns when [askgw] is enabled and its socket group does not exist
// or the gateway user is not a member (askgwGroupConcern, #3237): the
// gateway then serves the socket owner-only (0600) instead of with the group.
//
// All of those are WARNINGS: the finding is identical before and after the
// deploy, so blocking the deploy would fix nothing (the backend_config
// warning follows the same rule).
//
// The preview judges the PATH an agent shell of the user running the check
// will search, derived exactly as startup derives it (shellenv, then
// procx.SetOperatorEnv, then execguard.Live) — with two fail-closed
// refusals startup does not have, both reported as one "auto_approve was
// not checked" warning:
//
//   - as ROOT nothing is checked and the rc file is never sourced: root's
//     access(2) says every file is writable, so the preview would flag every
//     command, and sourcing a foci-writable file as root is forbidden (the
//     same rule as the #2039 when-scripts);
//   - as a user, the rc file is sourced only when the file and every
//     directory on its path is writable only by the invoking user and root —
//     not group-writable, not world-writable, not another user's, not
//     reached through a symlink, carrying no ".." component (".." resolves
//     after symlinks, so a lexical walk of the written path can skip the
//     directory the file really lands in), and not a relative path (bash
//     searches PATH for a bare name, and resolves any other relative path
//     against the daemon's WorkingDirectory, not the check's cwd). #2347
//     owns the full trust rule; this is the fail-closed subset.
//
// A configured rc file that is missing, or that cannot be sourced, is not a
// refusal: startup gets no overlay from it either, so the preview still runs
// and judges the same PATH — but it says so in one warning, because that
// PATH is not the one the operator's rc would have built.
//
// Exit codes:
//
//	0  config loads cleanly and has no unknown keys — the new binary will start.
//	   backend_config keys the agent's backend ignores are listed as a
//	   warning but do not fail the check: unlike a renamed key, the upgrade
//	   loses nothing (they were never honoured), so they must not block it.
//	   A pretool rule's failing example (of a rule without a when-script)
//	   DOES fail the check (#2039): the rule no longer denies what it was
//	   written to deny. Rules with a when-script get a patterns-only WARN
//	   instead — check-config runs as root and must never run one.
//	1  parse/validate error, OR one or more unknown/deprecated keys (strict),
//	   OR a failing pretool example, OR a slack platform whose credentials
//	   or mapping startup would reject (secrets.toml beside the config is
//	   read only then), OR no file at the path (--config, else
//	   $FOCI_CONFIG, else ~/config/foci.toml)
//	2  usage error (e.g. config path unreadable for reasons other than load)
//
// Policy: STRICT. A silently-renamed key (old name still present in the file)
// is a real incompatibility — the old setting is lost on startup with only a
// warning — so unknown keys block the upgrade just like a hard load failure.
//
// Internal config.Load warnings spill to stderr via the default (pre-Init)
// logger; this is intentional and harmless — the production log is never opened.

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/delegator/pretool"
	"foci/internal/execguard"
	"foci/internal/procx"
	"foci/internal/secrets"
	"foci/internal/shellenv"
)

// checkDeps is everything the auto-approve preview needs from the outside
// world, injected so its tests never depend on the host's real effective
// UID, PATH, rc file or filesystem. prodCheckDeps is the production wiring.
// It is a package VALUE, never written: the package's tests run heavily in
// parallel, and a swappable seam would let one test's fake race another
// test's Run.
type checkDeps struct {
	euid           func() int
	loadEnvFile    func(cfg *string) (env map[string]string, unsourced string, refused error) // shellenv.LoadGated + the trust gate; unsourced names a configured file that was not sourced (missing or capture failure)
	setOperatorEnv func(map[string]string)
	probe          func() execguard.Env
	// applyMode installs the [permissions] substitutability_check verdict
	// before probe runs (ApplySubstitutabilityMode in production). nil skips
	// it, so tests that inject a probe Env never flip the process-wide switch.
	applyMode func(cfg *config.Config, logf func(format string, args ...any))
}

// prodCheckDeps mirrors foci-gw main()'s derivation: the same loader (shellenv, with
// check-config's trust gate between Resolve and Capture), the same overlay
// install (procx.SetOperatorEnv), the same view (execguard.Live, which reads
// the operator population by name). The preview therefore judges exactly the
// PATH startup judges, minus what the gate refused to source.
var prodCheckDeps = checkDeps{
	applyMode: ApplySubstitutabilityMode,
	euid:      os.Geteuid,
	loadEnvFile: func(cfg *string) (map[string]string, string, error) {
		return classifyEnvFile(shellenv.LoadGated(cfg, prodEnvFileGate.check))
	},
	setOperatorEnv: procx.SetOperatorEnv,
	probe:          execguard.Live,
}

// classifyEnvFile turns LoadGated's four returns into the plan's three
// states: a refusal (the check says nothing was checked), a configured file
// that was not sourced (the check still runs, against a PATH with no overlay
// — which is also what startup gets from that file, so the verdicts agree),
// or a captured overlay to install. Only nothing-configured stays silent:
// no rc file at all is an ordinary state both sides share.
func classifyEnvFile(env map[string]string, path string, loaded bool, refused error) (map[string]string, string, error) {
	switch {
	case refused != nil:
		if errors.Is(refused, errEnvFileMissing) {
			return nil, path + " does not exist", nil
		}
		return nil, "", refused
	case loaded:
		return env, "", nil
	case path != "":
		return nil, path + " could not be sourced (startup logs the capture failure; the same overlay is missing there)", nil
	default:
		return nil, "", nil
	}
}

// Run loads the config at path and returns the process exit code. It
// performs no side effects beyond reading the file and printing a verdict.
// missingHint is the line printed after the verdict when no file is at path:
// it tells the user how to name one with the caller's own flag.
func Run(path string, stdout, stderr io.Writer, missingHint string) int {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		// Say it's the path, not the config, that's wrong: a bare "no such
		// file" from a stray default read like the live config was broken (#2117).
		_, _ = fmt.Fprintf(stderr, "config check FAILED: no config file at %s\n", path)
		_, _ = fmt.Fprintln(stderr, missingHint)
		return 1
	}
	return runConfigCheckWith(path, stdout, stderr, prodCheckDeps)
}

// runConfigCheckWith is Run's body after the existence check, with the
// outside world injected.
func runConfigCheckWith(path string, stdout, stderr io.Writer, d checkDeps) int {
	cfg, err := config.Load(path, delegator.RegisteredNames())
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "config check FAILED: %v\n", err)
		return 1
	}
	return checkLoaded(cfg, path, stdout, stderr, &d, false)
}

// CheckContentAllowUnknown runs the verdict half of the check on candidate
// file content at path, for the approved config edit (#479): the same decode
// and Validate as Load, the same pretool examples and the same Slack
// credential check (secrets.toml beside path, read only when slack is
// configured). It skips the auto-approve preview, which only warns and
// installs process-wide state, so it is safe inside the running gateway.
//
// Unlike Run it does not fail on unknown keys (#3046): they come back in
// unknown, so the approval prompt can warn about them and the user decides
// (a typo, or a key for a later version written ahead of a deploy). Every
// other failure fails; the error carries the failure lines. unknown is
// filled whenever the content decoded, even alongside a later failure.
func CheckContentAllowUnknown(content, path string) (unknown []string, err error) {
	return checkContent(content, path, true)
}

func checkContent(content, path string, allowUnknown bool) ([]string, error) {
	cfg, err := config.LoadContent([]byte(content), path, delegator.RegisteredNames())
	if err != nil {
		return nil, fmt.Errorf("config check FAILED: %w", err)
	}
	var out strings.Builder
	if checkLoaded(cfg, path, io.Discard, &out, nil, allowUnknown) != 0 {
		// Keep the failure lines; drop warnings and their "  - " items.
		var failed []string
		inWarning := false
		for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			switch {
			case strings.HasPrefix(l, "config check warning"):
				inWarning = true
			case inWarning && strings.HasPrefix(l, "  - "):
			default:
				inWarning = false
				failed = append(failed, l)
			}
		}
		return cfg.UndefinedKeys, errors.New(strings.Join(failed, "\n"))
	}
	return cfg.UndefinedKeys, nil
}

// checkLoaded is the check after a successful load. d nil skips the
// auto-approve preview (CheckContentAllowUnknown). allowUnknown skips the strict
// unknown-key rule (CheckContentAllowUnknown); the caller reports the keys.
func checkLoaded(cfg *config.Config, path string, stdout, stderr io.Writer, d *checkDeps, allowUnknown bool) int {
	if len(cfg.UndefinedKeys) > 0 && !allowUnknown {
		_, _ = fmt.Fprintf(stderr, "config check FAILED: %d unknown/deprecated key(s) in %s:\n", len(cfg.UndefinedKeys), path)
		for _, k := range cfg.UndefinedKeys {
			_, _ = fmt.Fprintf(stderr, "  - %s\n", k)
		}
		_, _ = fmt.Fprintf(stderr, "These keys are silently ignored at startup (a rename loses the old setting). Fix or remove them before upgrading.\n")
		return 1
	}

	if ignored := IgnoredBackendConfig(cfg); len(ignored) > 0 {
		_, _ = fmt.Fprintf(stderr, "config check warning: %d backend_config key(s) the agent's backend ignores:\n", len(ignored))
		for _, k := range ignored {
			_, _ = fmt.Fprintf(stderr, "  - %s\n", k)
		}
	}

	for _, n := range cfg.RootSettings.Notes() {
		_, _ = fmt.Fprintf(stderr, "config check warning: %s\n", n)
	}

	if d != nil {
		previewAutoApprove(cfg, stderr, *d)
		if c := askgwGroupConcern(cfg, path, prodAskgwGroupDeps(d.euid())); c != "" {
			_, _ = fmt.Fprintf(stderr, "config check warning: %s\n", c)
		}
	}

	if failures := checkPretoolExamples(cfg, stderr); failures > 0 {
		_, _ = fmt.Fprintf(stderr, "config check FAILED: %d pretool example failure(s)\n", failures)
		return 1
	}

	// Slack credentials live in the secrets store, so a slack platform is the
	// one config shape whose runtime readiness needs secrets.toml. Load it
	// ONLY then (a config without slack must not grow a secrets dependency
	// here) and report the same problems startup will log.
	if p := cfg.Platform("slack"); p != nil {
		if problems := slackCredentialProblems(path, cfg); len(problems) > 0 {
			for _, pr := range problems {
				_, _ = fmt.Fprintf(stderr, "config check FAILED: slack: %s\n", pr)
			}
			return 1
		}
	}

	_, _ = fmt.Fprintln(stdout, "config check OK: "+path+" loads cleanly with no unknown keys")
	return 0
}

// previewAutoApprove writes the auto-approve preview (file header).
func previewAutoApprove(cfg *config.Config, stderr io.Writer, d checkDeps) {
	if d.applyMode != nil {
		d.applyMode(cfg, func(format string, args ...any) {
			_, _ = fmt.Fprintf(stderr, "config check: "+format+"\n", args...)
		})
	}
	plan := planAutoApproveCheck(cfg, d)
	switch {
	case plan.skip != "":
		_, _ = fmt.Fprintf(stderr, "config check warning: auto_approve was not checked: %s\n", plan.skip)
	default:
		if plan.unsourced != "" {
			_, _ = fmt.Fprintf(stderr, "config check warning: the shell env file %s — the preview judges the PATH without it, which is also what the daemon would run with\n", plan.unsourced)
		}
		reportAutoApproveWarnings(stderr, cfg, plan.env)
	}
}

// slackCredentialProblems resolves the Slack credential problems against
// secrets.toml beside the config file — the same file (secrets.PathFor) and
// the same config.SlackProblems oracle the provider's Init reads at startup,
// so the check's verdict and startup agree. The file is read through
// secrets.LoadNoFollow (every path component opened with openat +
// O_NOFOLLOW, the final descriptor verified a regular file, parsed from that
// descriptor's bytes) because foci check config runs as root during
// deploys while the config directory stays writable by the service user: a
// symlink planted at secrets.toml — or at any directory component of its
// path, which would redirect the read just as effectively — must fail the
// open rather than point the root reader somewhere else. A file that does
// not exist yet is Load's empty store, so the verdict names the missing
// tokens; any other load failure counts as one problem naming the error. A
// malformed file fails with secrets' line-only ParseError, and the values
// are never printed.
func slackCredentialProblems(configPath string, cfg *config.Config) []string {
	secretsPath := secrets.PathFor(configPath)
	// store stays the nil interface when no secrets file exists yet: every
	// secret is missing, Load's own contract for a not-yet-created file.
	var store config.SecretGetter
	if st, err := secrets.LoadNoFollow(secretsPath); err != nil {
		switch {
		case errors.Is(err, syscall.ELOOP), errors.Is(err, syscall.ENOTDIR):
			// ELOOP: the final component is a symlink. ENOTDIR: a directory
			// component is a symlink (or genuinely not a directory) — the
			// walk names the refused component in the error.
			return []string{fmt.Sprintf("%s is reached through a symlink or a non-directory component — the config check will not read through one; make secrets.toml a regular file at a real path (%v)", secretsPath, err)}
		case errors.Is(err, fs.ErrNotExist):
		default:
			return []string{fmt.Sprintf("cannot read %s (needed to check the Slack tokens): %v", secretsPath, err)}
		}
	} else {
		store = st
	}
	return config.SlackProblems(cfg, store)
}

// autoApproveCheckPlan is the outcome of deriving the view the preview will
// judge auto-approve commands against.
type autoApproveCheckPlan struct {
	skip      string        // the single not-checked warning; empty when the check ran
	unsourced string        // a configured env file that was not sourced (missing or capture failure); the preview still runs, and says so
	env       execguard.Env // the view to judge; zero when skip != ""
}

// planAutoApproveCheck derives that view exactly as foci-gw's main() does — load the
// operator env file, install it as the operator population, then read
// execguard's live view — never its own PATH resolution, with the two
// fail-closed refusals described in the file header.
//
// The quiet branches (home error, nothing to load) mirror shellenv.Load's
// own handling, which WARNs on its side and leaves the operator and trusted
// populations identical: the preview then judges the same PATH startup
// would judge. A configured file that is missing or fails to capture is
// reported as unsourced rather than silent — the PATH judged has no rc
// overlay the operator configured, and they must see that — but it is never
// sourced by the check itself, so nothing that appears in the window
// between check and source is run.
func planAutoApproveCheck(cfg *config.Config, d checkDeps) autoApproveCheckPlan {
	if d.euid() == 0 {
		return autoApproveCheckPlan{skip: "this check runs as root, where every file is writable, so it would flag every command. Run foci check config as the service user to see which commands will stop auto-approving."}
	}
	env, unsourced, refused := d.loadEnvFile(cfg.ShellEnvFile)
	if refused != nil {
		return autoApproveCheckPlan{skip: refused.Error()}
	}
	d.setOperatorEnv(env)
	return autoApproveCheckPlan{unsourced: unsourced, env: d.probe()}
}

// errEnvFileMissing reports a configured shell_env_file that does not exist.
// Not a refusal: startup would attempt the source, fail, and run with no
// operator overlay, so the preview judges the same PATH — and says so via
// the plan's unsourced message.
var errEnvFileMissing = errors.New("shell env file does not exist")

// envFileGate is the shellenv.Gate foci check config installs: the file must be
// shown writable only by the invoking user and root before the check will
// source it (#2347 owns the full trust rule; this is the fail-closed
// subset). It refuses three path shapes outright, because in each the file
// the shell would run cannot be pinned down by walking the written path: a
// bare relative name (bash searches PATH for those), any path with a ".."
// component (".." is resolved after symlinks, so a lexical walk can skip
// the directory the file really lands in — see hasDotDot), and any other
// relative path (bash's `.` resolves it against the cwd, and the daemon's
// shells run from its systemd WorkingDirectory, not the check's — judging it
// against the check's cwd made the verdict depend on where the operator
// stood). The path reaches the gate after Resolve's "~/" expansion, so
// "~/.bashrc" is absolute here.
//
// euid and walkRoot are injected so every arm — including the allow arm —
// is testable without the host's real uid or ancestor directories.
type envFileGate struct {
	euid     func() int
	walkRoot string // the trust walk inspects the file and every parent up to AND INCLUDING this directory
}

// prodEnvFileGate is the production gate: the real effective uid and a walk
// that stops only at the filesystem root.
var prodEnvFileGate = envFileGate{euid: os.Geteuid, walkRoot: "/"}

// check implements shellenv.Gate.
func (g envFileGate) check(path string) (string, error) {
	if !filepath.IsAbs(path) && !strings.Contains(path, "/") {
		return "", fmt.Errorf("shell_env_file %q is a bare relative name — bash sources the first match on PATH for such a name, so the check cannot know which file the shells will run. Give shell_env_file an absolute path", path)
	}
	if hasDotDot(path) {
		return "", fmt.Errorf("shell_env_file %q contains a \"..\" component — \"..\" is resolved after symlinks, so the file the shells run can live in a directory a walk of the written path never sees. Give shell_env_file a plain path without \"..\" components", path)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("shell_env_file %q is a relative path — bash resolves it against the working directory, and the daemon's shells run from the service's WorkingDirectory, not this check's, so the check cannot know which file they will run. Give shell_env_file an absolute path (or one starting with ~/)", path)
	}
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return "", errEnvFileMissing
	}
	if concern := envFileConcern(path, g.euid(), g.walkRoot); concern != "" {
		return "", fmt.Errorf("%s. %s", concern, envFileRefusalRule)
	}
	return path, nil
}

// hasDotDot reports whether path contains a ".." component. The trust walk
// is lexical — it Lstats the written path and each filepath.Dir parent,
// which cleans "lnk/.." away — while the kernel resolves ".." physically,
// AFTER symlinks: for <t>/lnk/../rc with lnk -> <w>/sub, the file the shell
// runs is <w>/rc, and the walk would judge <t> only, never <w>. No walk of
// the written string can close that gap, so the gate refuses ".." outright
// (fail-closed); resolving it physically is #2347's trust rule.
func hasDotDot(path string) bool {
	for _, part := range strings.Split(path, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

// envFileRefusalRule names every shape the trust walk refuses. It is part of
// the user-facing warning, so it must stay true on ordinary machines: the
// common case is a group-writable home directory, and an earlier attempt's
// text named only a rare one (#1897 requirement 8).
const envFileRefusalRule = "foci check config will not source a shell env file unless the file and every directory on its path is writable only by the invoking user and root — not group-writable, not world-writable, not another user's, not reached through a symlink, with no \"..\" component (\"..\" resolves after symlinks, so the written path can hide the directory the file really lands in), and not a relative path (bash searches PATH for a bare name, and the daemon resolves any other relative path against its own WorkingDirectory, not this check's). Fix the file or point shell_env_file somewhere safe, then re-run."

// envFileConcern reports why path cannot be shown writable only by uid and
// root, or "" when it can. Every component from the file up to AND INCLUDING
// stopAt is inspected (production passes "/" via prodEnvFileGate; tests pass
// a controlled chain's root so they do not depend on the ancestors of their
// temp directories): a writable or foreign-owned directory lets the file be
// replaced or planted even when the file itself is tight, and a symlink
// anywhere on the path means the file the shell runs is the target, which
// this walk did not judge. Lstat is used throughout — the link itself is the
// identity being judged. The walk is sound only for paths free of ".."
// components (hasDotDot explains why); the gate refuses those before
// calling, so every directory the kernel traverses opening the path is one
// this walk inspects.
func envFileConcern(path string, uid int, stopAt string) string {
	cur := path
	for {
		info, err := os.Lstat(cur)
		if err != nil {
			return fmt.Sprintf("cannot inspect %s: %v", cur, err)
		}
		st, _ := info.Sys().(*syscall.Stat_t)
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Sprintf("%s is a symlink, so the file the shells would run is its target, which the check did not judge", cur)
		}
		if info.Mode().Perm()&0o002 != 0 {
			return fmt.Sprintf("%s is world-writable (mode %04o)", cur, rawMode(st, info))
		}
		if info.Mode().Perm()&0o020 != 0 {
			return fmt.Sprintf("%s is group-writable (mode %04o)", cur, rawMode(st, info))
		}
		owner := uint32(0)
		if st != nil {
			owner = st.Uid
		}
		invoking := uint32(uid) // #nosec G115 - uids from Getuid/Geteuid are non-negative and fit in uint32
		if owner != 0 && owner != invoking {
			return fmt.Sprintf("%s is owned by uid %d, not the invoking user (uid %d) or root", cur, owner, uid)
		}
		if cur == stopAt {
			return ""
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "" // reached / without hitting stopAt: nothing above to check
		}
		cur = parent
	}
}

// rawMode renders the full permission bits including setuid, setgid and
// sticky — a setgid home directory (mode 2770) must not be reported as 0770,
// or an operator who fixed exactly the reported mode would not have fixed
// the file. The type bits are masked off: the message is about permissions.
func rawMode(st *syscall.Stat_t, info fs.FileInfo) uint32 {
	if st != nil {
		return uint32(st.Mode) & 0o7777
	}
	mode := uint32(info.Mode().Perm())
	if info.Mode()&os.ModeSetuid != 0 {
		mode |= 0o4000
	}
	if info.Mode()&os.ModeSetgid != 0 {
		mode |= 0o2000
	}
	if info.Mode()&os.ModeSticky != 0 {
		mode |= 0o1000
	}
	return mode
}

// reportAutoApproveWarnings writes the auto-approve preview described in the
// file header: per-entry and per-command lines carrying the reason and the
// path execguard gave, then — when at least one entry or command will stop
// auto-approving — one summary line naming the sorted, de-duplicated command
// tokens from config entries and built-in groups together.
func reportAutoApproveWarnings(w io.Writer, cfg *config.Config, env execguard.Env) {
	var stopping []string
	for _, scope := range cfg.ScanAutoApproveRules(env) {
		for _, d := range scope.Dropped {
			_, _ = fmt.Fprintf(w, "config check warning: %s: auto_approve entry %q will be ignored at startup — %s (%s)\n",
				checkScopeLabel(scope), d.Rule, d.Reason, d.Path)
			stopping = append(stopping, d.Command)
		}
		for _, u := range scope.Unlocatable {
			_, _ = fmt.Fprintf(w, "config check warning: %s: auto_approve entry %q names %q, which is on no directory of PATH; it will be approved unchecked\n",
				checkScopeLabel(scope), u.Rule, u.Command)
		}
	}
	for _, b := range SubstitutableBuiltinsFor(cfg, env) {
		_, _ = fmt.Fprintf(w, "config check warning: built-in %s group: command %q will be vetoed at match time — %s (%s); it falls through to an approval prompt\n",
			b.Group, b.Command, b.Reason, b.Path)
		stopping = append(stopping, b.Command)
	}
	if len(stopping) == 0 {
		return
	}
	slices.Sort(stopping)
	stopping = slices.Compact(stopping)
	_, _ = fmt.Fprintf(w, "config check warning: %d command(s) will stop auto-approving under this config: %s\n",
		len(stopping), strings.Join(stopping, ", "))
}

// checkScopeLabel renders a scope for foci check config output. Globalness is
// the report's boolean, never a comparison of the rendered string: an agent
// whose id is "global" is labelled as that agent, and the global block is
// still labelled global (#1897 requirement 4).
func checkScopeLabel(scope config.AutoApproveScopeReport) string {
	if scope.Global {
		return "global"
	}
	return fmt.Sprintf("agents[%s]", scope.AgentID)
}

// checkPretoolExamples runs every agent's pretool rule examples (#2039) in
// WhenSkip mode and returns the number of hard failures. A failing example
// of a rule WITHOUT a when-script is a real incompatibility — the rule no
// longer denies what it was written to deny — and blocks the upgrade.
//
// A rule WITH a when-script is different: check-config runs as root during
// deploys and the scripts come from a config file the foci user can write,
// so no script may ever be executed here (pretool.WhenSkip is that
// guarantee). Such rules' examples are checked against the rule's patterns
// only, and each gets one WARN line; the exit status never changes for them.
func checkPretoolExamples(cfg *config.Config, stderr io.Writer) (failures int) {
	for _, a := range cfg.Agents {
		rules, _, _ := cfg.PreToolRules(a.ID)
		// whenWarned dedups the WARN per rule name; n counts its examples.
		type whenRule struct {
			examples, denyMisses int
		}
		whenWarned := map[string]*whenRule{}
		var order []string
		for _, o := range pretool.RunExamples(rules, pretool.WhenSkip) {
			if o.WhenUnknown {
				w, seen := whenWarned[o.Rule]
				if !seen {
					w = &whenRule{}
					whenWarned[o.Rule] = w
					order = append(order, o.Rule)
				}
				w.examples++
				if !o.Pass && o.Kind == pretool.ExampleKindDeny {
					w.denyMisses++
				}
				continue
			}
			if !o.Pass {
				failures++
				actual := o.Matched
				if actual == "" {
					actual = "nothing"
				}
				expected := o.Rule
				if o.Kind == pretool.ExampleKindAllow {
					expected = "no match by " + o.Rule
				}
				_, _ = fmt.Fprintf(stderr, "agents[%s].pretool_rules %q: %s example %s: expected %s, matched %s\n", a.ID, o.Rule, o.Kind, o.Example, expected, actual)
			}
		}
		for _, name := range order {
			w := whenWarned[name]
			line := fmt.Sprintf("config check warning: agents[%s].pretool_rules %q: when not evaluated by check-config — %d example(s) checked against patterns only", a.ID, name, w.examples)
			if w.denyMisses > 0 {
				line += fmt.Sprintf("; %d deny example(s) do not match the rule's patterns", w.denyMisses)
			}
			_, _ = fmt.Fprintln(stderr, line)
		}
	}
	return failures
}

// IgnoredBackendConfig lists every [agents.backend_config] key an agent sets
// that its backend does not read (#2178), e.g. "agents[helen].backend_config.
// hostname (backend claude-code does not read it)". Without it such a key is
// accepted and silently has no effect.
func IgnoredBackendConfig(cfg *config.Config) []string {
	var out []string
	for _, a := range cfg.Agents {
		for _, k := range delegator.IgnoredConfigKeys(a.Backend, a.BackendConfig.SetKeys()) {
			out = append(out, fmt.Sprintf("agents[%s].backend_config.%s", a.ID, k))
		}
	}
	return out
}
