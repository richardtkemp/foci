package shell

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"

	"foci/internal/log"
	"foci/internal/procx"
	"foci/internal/secrets"
	"foci/internal/tools"
	"foci/internal/tools/spill"
)

var (
	execLog = log.NewComponentLogger("exec")
)

// defaultSpillThreshold is the default byte count kept in memory before
// overflowing shell output to a temp file. Matches the default MaxResultChars
// (15K chars ≈ 15KB). Commands producing more output spill to disk
// automatically, avoiding 100MB+ allocations in RAM.
const defaultSpillThreshold = 15000

// sleepRegexp matches commands that start with "sleep" (case-insensitive).
// This blocks bare sleep commands which block for up to 10s then silently
// background — the worst of both worlds.
var sleepRegexp = regexp.MustCompile(`(?i)^\s*sleep\s+`)

// secretTemplateRe matches {{secret:NAME}} templates (same as secrets.FindSecretRefs).
var secretTemplateRe = regexp.MustCompile(`\{\{secret:([a-zA-Z0-9_.\-]+)\}\}`)

// cmdSeparatorRe matches shell command separators: |, ;, &&, ||
// These mark the boundary where a foci_http_request invocation ends and a new
// command begins. Secret refs after a separator are NOT in http_request scope.
var cmdSeparatorRe = regexp.MustCompile(`\|{1,2}|;|&&`)

// execShell is the shell binary used by exec. Prefer bash (needed for pipefail
// and tool-piping shell functions); fall back to sh if bash is not installed.
var execShell = sync.OnceValue(func() string {
	// Operator: this is the shell the Bash TOOL runs under.
	if path, err := procx.LookPath(procx.Operator, "bash"); err == nil {
		execLog.Debugf("using bash: %s", path)
		return "bash"
	}
	execLog.Infof("bash not found, falling back to sh (pipefail/failglob unavailable)")
	return "sh"
})

// hasBash reports whether the exec shell is bash.
func hasBash() bool { return execShell() == "bash" }

// execPreamble returns the shell option preamble for exec commands.
// bash gets pipefail, nounset, and failglob; sh gets nounset only.
func execPreamble() string {
	if hasBash() {
		return "set -o pipefail -o nounset; shopt -s failglob"
	}
	return "set -o nounset"
}

// NewExecTool creates an exec tool. If store is non-nil, commands get
// secret template resolution, output redaction, and blocked path checks.
// autoBackgroundSecs is the threshold after which a running command is
// auto-backgrounded (0 disables). notifier delivers results when an
// auto-backgrounded command finishes (nil disables).
// workDir sets the default working directory for commands (empty = process cwd).
// registry enables the exec bridge (tool piping) — if non-nil, exported tools
// are available as shell functions inside exec commands.
// spillThreshold is the byte count kept in memory before overflowing to disk
// (0 = use default 15000). spillTempDir is the directory for overflow files.
// extraEnv is a list of additional KEY=VALUE environment variables injected
// into every child process (e.g. FOCI_ADDR, FOCI_API_KEY).
func NewExecTool(store *secrets.Store, autoBackgroundSecs func() int, notifier *tools.AsyncNotifier, workDir string, registry *tools.Registry, spillThreshold func() int64, spillTempDir string, extraEnv []string, defaultTimeoutSec int) *tools.Tool {
	return &tools.Tool{
		Name:        "shell",
		Description: "Run a shell command and return its output. pipefail, nounset, and failglob are set. Use timeout to set a generous limit on execution time, or set background=true for persistent processes (tmux, daemons) that should survive after the call. {{secret:}} templates may be used but only inside foci_http_request arguments. Most tools are available as foci_$toolname shell functions. You will find foci_send_to_chat and foci_summarize especially useful.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"command": {
					"type": "string",
					"description": "Shell command to execute."
				},
				"timeout": {
					"type": "integer",
					"description": "Timeout in seconds (default 30)"
				},
				"background": {
					"type": "boolean",
					"description": "If true, child processes survive after the command exits (for tmux, daemons, etc.)"
				},
				"output_mode": {
					"type": "string",
					"enum": ["combined", "separated"],
					"description": "Output mode: combined (default) merges stdout/stderr; separated returns JSON with stdout, stderr, and exit_code fields"
				}
			},
			"required": ["command"]
		}`),
		Execute: func(ctx context.Context, params json.RawMessage) (tools.ToolResult, error) {
			st := spillThreshold()
			if st <= 0 {
				st = defaultSpillThreshold
			}
			return execCommand(ctx, params, store, autoBackgroundSecs(), notifier, workDir, registry, st, spillTempDir, extraEnv, defaultTimeoutSec)
		},
	}
}

func execCommand(ctx context.Context, params json.RawMessage, store *secrets.Store, autoBackgroundSecs int, notifier *tools.AsyncNotifier, workDir string, registry *tools.Registry, spillThreshold int64, spillTempDir string, extraEnv []string, defaultTimeoutSec int) (tools.ToolResult, error) {
	p, err := tools.UnmarshalParams[struct {
		Command    string `json:"command"`
		Timeout    int    `json:"timeout"`
		Background bool   `json:"background"`
		OutputMode string `json:"output_mode"`
	}](params)
	if err != nil {
		return tools.ToolResult{}, err
	}

	// Check blocked paths
	if store != nil && store.IsBlockedCommand(p.Command) {
		return tools.ToolResult{}, fmt.Errorf("command references a blocked path")
	}

	// Block bare sleep commands - they block for up to 10s then silently
	// background, which is the worst of both worlds. Use remind instead.
	if sleepRegexp.MatchString(p.Command) {
		return tools.ToolResult{}, fmt.Errorf("sleep is not allowed via exec — use remind for timed check-ins instead")
	}

	cmd := p.Command
	if err := checkSecretTemplates(cmd); err != nil {
		return tools.ToolResult{}, err
	}
	// Config [tools] exec_default_timeout; <=0 falls back to the built-in 30s.
	dts := defaultTimeoutSec
	if dts <= 0 {
		dts = 30
	}
	timeout := tools.ResolveTimeout(p.Timeout, tools.TimeoutConfig{DefaultSec: dts})

	execLog.Debugf("session=%s running: %s (timeout=%s background=%v)", tools.SessionKeyFromContext(ctx), truncateCmd(p.Command, 200), timeout, p.Background)

	// For explicit background mode, use the original direct approach (no bridge)
	if p.Background {
		return execDirect(ctx, cmd, p.Command, timeout, true, store, workDir, nil, p.OutputMode, spillThreshold, spillTempDir, extraEnv)
	}

	// Auto-background: if threshold is set and notifier is available,
	// start the command and wait with a timer
	if autoBackgroundSecs > 0 && notifier != nil {
		sk := tools.SessionKeyFromContext(ctx)
		return execWithAutoBackground(ctx, cmd, p.Command, timeout, store, autoBackgroundSecs, notifier, sk, workDir, registry, p.OutputMode, spillThreshold, spillTempDir, extraEnv)
	}

	return execDirect(ctx, cmd, p.Command, timeout, false, store, workDir, registry, p.OutputMode, spillThreshold, spillTempDir, extraEnv)
}

// checkSecretTemplates blocks secret templates — secrets must not reach child
// processes. Secret refs inside foci_http_request args are allowed — the template is passed as a literal string to the tool server which
// resolves it safely.
func checkSecretTemplates(cmd string) error {
	if len(secrets.FindSecretRefs(cmd)) > 0 && !allSecretRefsInHTTPRequestScope(cmd) {
		return fmt.Errorf("{{secret:}} templates are not allowed in exec — use the http_request tool or foci_http_request shell function instead")
	}
	return nil
}

// execDirect runs a command and waits for completion (original behavior).
func execDirect(ctx context.Context, cmd, displayCmd string, timeout time.Duration, background bool, store *secrets.Store, workDir string, registry *tools.Registry, outputMode string, spillThreshold int64, spillTempDir string, extraEnv []string) (tools.ToolResult, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	out, err := runForeground(ctx, cmd, background, workDir, registry, outputMode, spillThreshold, spillTempDir, extraEnv)
	if err != nil {
		return tools.ToolResult{}, err
	}

	if outputMode == "separated" {
		lost := scrubSpills(store, out.stdout, out.stderr)
		result := tools.TextResult(formatSeparatedResult(out.stdout.String(), out.stderr.String(), out.err, store))
		applySpillResult(&result, store, out.stdout, out.stderr, nil)
		return result, lost
	}
	lost := scrubSpills(store, out.combined)
	result := tools.TextResult(formatResult(out.combined.String(), out.err, ctx, timeout, displayCmd, store))
	applySpillResult(&result, store, nil, nil, out.combined)
	return result, lost
}

// runOutput is what runForeground captured: the spill writers for the output
// mode in use, and the command's exit error.
type runOutput struct {
	stdout, stderr, combined *spill.Writer
	err                      error
}

// runForeground runs cmd under ctx and waits for it. Cancelling ctx (or its
// deadline) kills the command's whole process group. It is the one place that
// runs, captures and spills a foreground command: the shell tool (execDirect)
// and chat "!" commands (UserRunner.Run) both go through it. The returned error
// is a failure to start; the command's own failure is runOutput.err.
func runForeground(ctx context.Context, cmd string, background bool, workDir string, registry *tools.Registry, outputMode string, spillThreshold int64, spillTempDir string, extraEnv []string) (*runOutput, error) {
	// Create exec bridge for tool piping (skipped for background mode and nil registry)
	var bridge *tools.ExecBridge
	if !background && registry != nil {
		var err error
		bridge, err = tools.NewExecBridge(registry, ctx)
		if err != nil {
			execLog.Debugf("session=%s exec bridge creation failed (continuing without): %v", tools.SessionKeyFromContext(ctx), err)
		} else {
			defer bridge.Close()
			cmd = fmt.Sprintf("%s; source %s; %s", execPreamble(), bridge.FuncsPath(), cmd)
		}
	}

	var proc *exec.Cmd
	if background {
		// Operator: the Bash tool.
		proc = procx.SpawnSetsid(ctx, procx.Operator, execShell(), "-c", cmd)
		proc.WaitDelay = 2 * time.Second
	} else {
		// Operator: the Bash tool.
		proc = procx.Spawn(ctx, procx.Operator, execShell(), "-c", cmd)
		proc.Cancel = func() error {
			return syscall.Kill(-proc.Process.Pid, syscall.SIGKILL)
		}
	}
	proc.Dir = workDir

	// Inject extra env vars (FOCI_ADDR, FOCI_GW_SOCK, etc.), FOCI_SOCK, and
	// FOCI_SESSION_KEY (the agent/c<chatID> session key, when known — lets
	// agents and approval paths like aisudo correlate exec calls back to a
	// session).
	sk := tools.SessionKeyFromContext(ctx)
	if len(extraEnv) > 0 || bridge != nil || sk != "" {
		proc.Env = append(procx.Env(procx.Operator), extraEnv...)
		if bridge != nil {
			proc.Env = append(proc.Env, "FOCI_SOCK="+bridge.SockPath())
		}
		if sk != "" {
			proc.Env = append(proc.Env, "FOCI_SESSION_KEY="+sk)
		}
	}

	// Use pipes with LimitReader to cap memory usage (Bug #115)
	stdout, err := proc.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("create stdout pipe: %w", err)
	}
	stderr, err := proc.StderrPipe()
	if err != nil {
		return nil, fmt.Errorf("create stderr pipe: %w", err)
	}

	if err := proc.Start(); err != nil {
		return nil, fmt.Errorf("start command: %w", err)
	}

	// Read stdout and stderr concurrently with process exit.
	stdoutSpill, stderrSpill, combinedSpill, doneRead := startPipeReaders(stdout, stderr, outputMode, spillThreshold, spillTempDir)

	// Wait for process exit concurrently. If the process exits but pipe
	// reads don't complete promptly (a leaked child holds the pipe FDs
	// open), kill the entire process group to unblock the readers.
	err = waitAndReap(proc, doneRead, stdout, stderr)

	return &runOutput{stdout: stdoutSpill, stderr: stderrSpill, combined: combinedSpill, err: err}, nil
}

// execWithAutoBackground starts a command and returns early if it exceeds the threshold.
// The command continues running and results are delivered via notifier to the originating session.
func execWithAutoBackground(ctx context.Context, cmd, displayCmd string, timeout time.Duration, store *secrets.Store, thresholdSecs int, notifier *tools.AsyncNotifier, sessionKey, workDir string, registry *tools.Registry, outputMode string, spillThreshold int64, spillTempDir string, extraEnv []string) (tools.ToolResult, error) {
	// Use a separate context for tracking (not for killing the process)
	cmdCtx, cmdCancel := context.WithTimeout(context.Background(), timeout)

	// Create exec bridge for tool piping.
	// Use context.Background() + session key so bridge survives agent turn end.
	var bridge *tools.ExecBridge
	if registry != nil {
		bridgeCtx := tools.WithSessionKey(context.Background(), sessionKey)
		var err error
		bridge, err = tools.NewExecBridge(registry, bridgeCtx)
		if err != nil {
			execLog.Debugf("session=%s exec bridge creation failed (continuing without): %v", sessionKey, err)
		} else {
			cmd = fmt.Sprintf("%s; source %s; %s", execPreamble(), bridge.FuncsPath(), cmd)
		}
	}

	// Use context.Background() (not the caller's ctx) so timeout doesn't
	// kill the process. Auto-backgrounded commands should run to completion
	// regardless of timeout.
	// Operator: the Bash tool (auto-backgrounded).
	proc := procx.Spawn(context.Background(), procx.Operator, execShell(), "-c", cmd)
	proc.Dir = workDir

	// Inject extra env vars (FOCI_ADDR, FOCI_GW_SOCK, etc.), FOCI_SOCK, and
	// FOCI_SESSION_KEY (see execDirect for rationale).
	if len(extraEnv) > 0 || bridge != nil || sessionKey != "" {
		proc.Env = append(procx.Env(procx.Operator), extraEnv...)
		if bridge != nil {
			proc.Env = append(proc.Env, "FOCI_SOCK="+bridge.SockPath())
		}
		if sessionKey != "" {
			proc.Env = append(proc.Env, "FOCI_SESSION_KEY="+sessionKey)
		}
	}
	// Don't set proc.Cancel — let the command run to completion

	// Use pipes with LimitReader to cap memory usage (Bug #115)
	stdout, err := proc.StdoutPipe()
	if err != nil {
		cmdCancel()
		return tools.ToolResult{}, fmt.Errorf("create stdout pipe: %w", err)
	}
	stderr, err := proc.StderrPipe()
	if err != nil {
		cmdCancel()
		return tools.ToolResult{}, fmt.Errorf("create stderr pipe: %w", err)
	}

	if err := proc.Start(); err != nil {
		cmdCancel()
		return tools.ToolResult{}, fmt.Errorf("start command: %w", err)
	}

	// Read stdout and stderr concurrently with process exit.
	stdoutSpill, stderrSpill, combinedSpill, doneRead := startPipeReaders(stdout, stderr, outputMode, spillThreshold, spillTempDir)

	// Wait for process exit and reap leaked children (same as execDirect).
	var cmdErr error
	signal := make(chan struct{})
	go func() {
		cmdErr = waitAndReap(proc, doneRead, stdout, stderr)
		close(signal)
	}()

	formatExecResult := func() (tools.ToolResult, error) {
		lost := scrubSpills(store, stdoutSpill, stderrSpill, combinedSpill)
		if outputMode == "separated" {
			result := tools.TextResult(formatSeparatedResult(stdoutSpill.String(), stderrSpill.String(), cmdErr, store))
			applySpillResult(&result, store, stdoutSpill, stderrSpill, nil)
			return result, lost
		}
		result := tools.TextResult(formatResult(combinedSpill.String(), cmdErr, cmdCtx, timeout, displayCmd, store))
		applySpillResult(&result, store, nil, nil, combinedSpill)
		return result, lost
	}

	return tools.RunInBackground(ctx, tools.BackgroundParams{
		SessionKey:    sessionKey,
		Notifier:      notifier,
		ThresholdSecs: thresholdSecs,
		Done:          signal,
		SyncResult: func() (tools.ToolResult, error) {
			cmdCancel()
			if bridge != nil {
				bridge.Close()
			}
			return formatExecResult()
		},
		NotifyMessage: func() string {
			result, lost := formatExecResult()
			if lost != nil {
				return fmt.Sprintf("[EXEC RESULT] Command completed:\n$ %s\n\nError: %v", displayCmd, lost)
			}
			return fmt.Sprintf("[EXEC RESULT] Command completed:\n$ %s\n\n%s", displayCmd, result.Text)
		},
		Cleanup: func() {
			cmdCancel()
			if bridge != nil {
				bridge.Close()
			}
			stdoutSpill.Cleanup()
			stderrSpill.Cleanup()
			combinedSpill.Cleanup()
		},
		PendingResult:  tools.TextResult(fmt.Sprintf("Command still running (exceeded %ds threshold). Results will be delivered when complete.\n$ %s", thresholdSecs, displayCmd)),
		NotifyOnCancel: true,
	})
}

// pipeReapGrace is how long to wait for pipe readers after the main process
// exits before killing the process group. Leaked child processes that inherit
// pipe FDs keep the write-ends open, blocking io.Copy indefinitely.
//
// A var, not a const, only so this package's TestMain can shorten it before
// any test runs: the leaked-child tests prove the reap happens, not how long
// the grace is, and waited the full 2s each (#2539). Nothing else writes it.
var pipeReapGrace = 2 * time.Second

// waitAndReap waits for both the process to exit and all pipe reads to
// complete. It uses Process.Wait() (low-level, does NOT close pipes) to
// detect process exit independently from Cmd.Wait(). This avoids the
// data race where Cmd.Wait() closes pipe read-ends while io.Copy is
// still reading.
//
// Normal case: pipe reads complete when all write-end holders exit (fast).
// Leaked child case: process exits but a child holds pipe FDs open. After
// pipeReapGrace, the entire process group is killed to close the write-ends,
// letting io.Copy drain remaining data and return EOF.
func waitAndReap(proc *exec.Cmd, doneRead <-chan struct{}, stdout, stderr io.ReadCloser) error {
	// Detect process exit via low-level Process.Wait (doesn't close pipes).
	exitCh := make(chan error, 1)
	go func() {
		state, waitErr := proc.Process.Wait()
		exitCh <- processExitError(state, waitErr)
	}()

	var err error
	select {
	case <-doneRead:
		// Pipe reads completed first (normal fast path).
		err = <-exitCh
	case err = <-exitCh:
		// Process exited but pipe reads still pending — a leaked child
		// is holding pipe FDs open. Give a short grace, then kill the
		// process group to close the write-ends and unblock the readers.
		select {
		case <-doneRead:
		case <-time.After(pipeReapGrace):
			execLog.Debugf("pipe reads stuck after process exit — killing process group %d", proc.Process.Pid)
			_ = syscall.Kill(-proc.Process.Pid, syscall.SIGKILL)
			<-doneRead
		}
	}

	// Close pipe read-ends after all reads are complete (Cmd.Wait is not
	// called because Process.Wait already reaped the process, and Cmd.Wait
	// would return ErrProcessDone without doing its cleanup).
	_ = stdout.Close()
	_ = stderr.Close()
	return err
}

// processExitError converts a ProcessState into the error that Cmd.Wait
// would return: nil for success, *exec.ExitError for non-zero exit.
func processExitError(state *os.ProcessState, waitErr error) error {
	if waitErr != nil {
		return waitErr
	}
	if !state.Success() {
		return &exec.ExitError{ProcessState: state}
	}
	return nil
}

// startPipeReaders launches goroutines to read stdout and stderr concurrently.
// All reads must complete before proc.Wait is called (Go 1.22+ closes pipe
// read-ends in Wait, racing in-progress reads).
//
// For "separated" mode, stdout and stderr are captured into independent spill.Writers.
// For combined mode, both streams write through a single spill.Writer (mutex-protected)
// so output appears in roughly chronological order (not all-stdout-then-all-stderr).
//
// spillThreshold controls how many bytes are kept in memory before overflowing to
// a temp file. spillTempDir is the directory for overflow files. Shell output is
// local/trusted, so there is no total cap (maxTotal 0 = unbounded).
//
// Returns (stdoutSpill, stderrSpill, combinedSpill, doneRead). Use stdout/stderr
// for separated mode; use combined for combined mode. doneRead is closed when
// all reads are finished.
func startPipeReaders(stdout, stderr io.ReadCloser, outputMode string, spillThreshold int64, spillTempDir string) (stdoutSpill, stderrSpill, combinedSpill *spill.Writer, doneRead chan struct{}) {
	stdoutSpill = spill.New(spillThreshold, 0, spillTempDir)
	stderrSpill = spill.New(spillThreshold, 0, spillTempDir)
	combinedSpill = spill.New(spillThreshold, 0, spillTempDir)
	doneRead = make(chan struct{})

	go func() {
		defer close(doneRead)
		var wg sync.WaitGroup
		wg.Add(2)
		if outputMode == "separated" {
			go func() { defer wg.Done(); _, _ = io.Copy(stdoutSpill, stdout) }()
			go func() { defer wg.Done(); _, _ = io.Copy(stderrSpill, stderr) }()
		} else {
			go func() { defer wg.Done(); _, _ = io.Copy(combinedSpill, stdout) }()
			go func() { defer wg.Done(); _, _ = io.Copy(combinedSpill, stderr) }()
		}
		wg.Wait()
	}()
	return
}

// scrubSpills takes the secret values out of the files the output overflowed
// to: an agent reads them. A file that cannot be scrubbed is removed.
func scrubSpills(store *secrets.Store, spills ...*spill.Writer) error {
	if store == nil {
		return nil
	}
	var failed error
	for _, w := range spills {
		if !w.Spilled() {
			continue
		}
		_ = w.Close()
		if err := spill.ScrubFile(w.FilePath(), store.Redact); err != nil {
			execLog.Errorf("scrub saved output %s: %v", w.FilePath(), err)
			w.Cleanup()
			failed = errors.New("the command ran, but its output could not be redacted, so it was removed")
		}
	}
	return failed
}

// applySpillResult sets ResultFile and ResultSize on the tools.ToolResult if any
// spill.Writer overflowed to disk. For separated mode, pass stdoutSpill and
// stderrSpill (the combined one is ignored); for combined mode, pass combinedSpill.
func applySpillResult(result *tools.ToolResult, store *secrets.Store, stdoutSpill, stderrSpill, combinedSpill *spill.Writer) {
	result.FileRedacted = store != nil // scrubSpills
	if combinedSpill != nil && combinedSpill.Spilled() {
		result.ResultFile = combinedSpill.FilePath()
		result.ResultSize = combinedSpill.Total()
		return
	}
	// For separated mode, report the larger spill
	if stdoutSpill != nil && stdoutSpill.Spilled() {
		result.ResultFile = stdoutSpill.FilePath()
		result.ResultSize = stdoutSpill.Total()
	} else if stderrSpill != nil && stderrSpill.Spilled() {
		result.ResultFile = stderrSpill.FilePath()
		result.ResultSize = stderrSpill.Total()
	}
}

// redactSecrets removes sensitive information from output using the store.
func redactSecrets(output string, store *secrets.Store) string {
	if store != nil {
		output = store.Redact(output)
	}
	return output
}

// formatResult formats command output with error info, truncation, and redaction.
func formatResult(output string, err error, ctx context.Context, timeout time.Duration, displayCmd string, store *secrets.Store) string {
	result := redactSecrets(output, store)

	if err != nil {
		if ctx.Err() != nil {
			execLog.Debugf("session=%s command timed out after %s: %s", tools.SessionKeyFromContext(ctx), timeout, truncateCmd(displayCmd, 100))
		}
		return result + "\nError: " + err.Error()
	}

	return result
}

// separatedOutput is the JSON structure returned by exec in "separated" output mode.
type separatedOutput struct {
	Stdout   string `json:"stdout"`
	Stderr   string `json:"stderr"`
	ExitCode int    `json:"exit_code"`
}

// formatSeparatedResult returns a JSON object with stdout, stderr, and exit_code.
func formatSeparatedResult(stdout, stderr string, err error, store *secrets.Store) string {
	stdout = redactSecrets(stdout, store)
	stderr = redactSecrets(stderr, store)

	code := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}

	b, _ := json.Marshal(separatedOutput{Stdout: stdout, Stderr: stderr, ExitCode: code})
	return string(b)
}

// allSecretRefsInHTTPRequestScope returns true if every {{secret:}} template
// in cmd appears within a foci_http_request invocation — i.e. before any
// shell command separator (|, ;, &&, ||) that follows the foci_http_request call.
// This allows the exec bridge to pass secret templates as literal strings to
// the http_request tool for server-side resolution.
func allSecretRefsInHTTPRequestScope(cmd string) bool {
	// Find all {{secret:...}} positions in the command
	secretLocs := secretTemplateRe.FindAllStringIndex(cmd, -1)
	if len(secretLocs) == 0 {
		return true
	}

	// For each secret ref, check that it falls within a foci_http_request segment.
	// Split the command by separators and check which segment each ref is in.
	sepLocs := cmdSeparatorRe.FindAllStringIndex(cmd, -1)

	// Build segment boundaries: [0, sep1_start], [sep1_end, sep2_start], ...
	type segment struct{ start, end int }
	var segments []segment
	pos := 0
	for _, sep := range sepLocs {
		segments = append(segments, segment{pos, sep[0]})
		pos = sep[1]
	}
	segments = append(segments, segment{pos, len(cmd)})

	for _, loc := range secretLocs {
		refStart := loc[0]
		// Find which segment this ref is in
		inHTTPRequest := false
		for _, seg := range segments {
			if refStart >= seg.start && refStart < seg.end {
				segText := cmd[seg.start:seg.end]
				if strings.Contains(segText, "foci_http_request") {
					inHTTPRequest = true
				}
				break
			}
		}
		if !inHTTPRequest {
			return false
		}
	}
	return true
}

func truncateCmd(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
