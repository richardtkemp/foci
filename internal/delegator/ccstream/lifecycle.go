package ccstream

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"foci/internal/delegator"
	"foci/internal/delegator/autoapprove"
	"foci/internal/modelinfo"
	"foci/internal/proctree"
	"foci/internal/procx"
)

// Close timeouts. Vars (not consts) so tests can shrink them; production
// path keeps the ~9s worst-case shutdown documented in Close.
var (
	closeGracefulWait = 5 * time.Second // wait for clean exit before SIGTERM
	closeSigtermWait  = 2 * time.Second // wait after SIGTERM before SIGKILL
	closeSigkillWait  = 2 * time.Second // wait after SIGKILL before abandoning the waiter goroutine
	// readerDrainWait bounds how long the waiter lets the reader drain stdout
	// to EOF after the process is reaped, before closing the pipe (#2334).
	readerDrainWait = 2 * time.Second
)

// Start launches the Claude Code subprocess with stream-json pipes.
func (b *Backend) Start(ctx context.Context, opts delegator.StartOptions) error {
	b.startOpts = opts
	b.workDir = opts.WorkDir
	b.agentID = opts.AgentID
	b.rlThrottle = agentThrottle(opts.AgentID, b.account.Key)
	b.label = opts.Label
	b.model = opts.Model
	b.systemPrompt = opts.SystemPrompt
	b.autoApproveRules = parseAutoApproveRules(opts.AutoApproveRules)
	b.agents.MaxAge = opts.SubagentMaxAge
	b.depthLeaf = opts.DepthLeaf
	b.noTools = opts.NoTools
	b.promptSuggestions = opts.PromptSuggestions

	// Build command args.
	args := []string{
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--permission-prompt-tool", "stdio",
		"--include-partial-messages",
		"--include-hook-events",
		"--verbose",
		// No session of any kind gets CC's subagent tool (#2934): see
		// blockedCCTools.
		"--disallowedTools", strings.Join(blockedCCTools, ","),
	}
	if opts.PromptSuggestions {
		// The flag alone enables it in print mode; the env var alone does
		// nothing (measured on CC 2.1.314, #2916). The flag cannot be changed
		// later, so a session that may ever show a suggestion launches with
		// it, and setPromptSuggestions decides turn by turn (#2922). An agent's
		// backend_config.env CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION=false turns
		// it off for good: CC reads that value once, at launch.
		args = append(args, "--prompt-suggestions", "true")
	}
	if opts.Model != "" {
		// Strip any "provider/" prefix — CC's --model expects a bare
		// model name (e.g. "claude-sonnet-5"), not the provider-qualified
		// form (e.g. "claude/claude-sonnet-5") that foci's model resolver
		// produces. Without this, CC doesn't recognise the model and
		// exits non-zero.
		args = append(args, "--model", modelinfo.StripPrefix(opts.Model))
	}
	// Cold-launch effort injection (#840). apply_flag_settings (the /effort
	// runtime path) is session-local and resets to the model default on a
	// bounce (post-compaction reload, idle respawn). Passing --effort at
	// launch re-establishes the level every Start, so the persisted session
	// effort survives. Empty/"off" → omit the flag (CC uses the model
	// default). foci validates the level before it reaches here.
	if eff := opts.Effort; eff != "" && eff != "off" {
		args = append(args, "--effort", eff)
	}
	// Record the launch-time effort as foci's baseline for this backend
	// instance — EnterVoiceMode/ExitVoiceMode (#1445) restore to this value
	// when no mid-session /effort override has updated it since.
	b.mu.Lock()
	b.effortLevel = opts.Effort
	b.mu.Unlock()
	if opts.ResumeSessionID != "" {
		args = append(args, "--resume", opts.ResumeSessionID)
		// CC reads only <id>.jsonl: a transcript foci's archive sweep
		// gzipped would resume as "No conversation found", and the manager
		// would fall back to a fresh session with no history (#3134).
		if path, err := b.transcriptPath(opts.WorkDir, opts.ResumeSessionID); err == nil {
			if err := restoreGzippedTranscript(path, b.logger()); err != nil {
				b.logger().Warnf("resume %s: %v", opts.ResumeSessionID, err)
			}
		}
	}
	// The totals CC's counters will start from. Read before the process
	// starts, because it appends its own record when it exits (#2012).
	baseline := b.resumeBaselineFor(opts.WorkDir, opts.ResumeSessionID)
	b.mu.Lock()
	b.prevModelUsage = nil // a new process: its first result has nothing to compare with
	b.mu.Unlock()
	// The ledger adapter (#2111 P2), this process's only cost path. A
	// resumed transcript is tailed from its size now: everything before is
	// an earlier process's (and, after a compaction, re-appended copies).
	lg := newCCLedger(b, opts.SessionKey, opts.AgentID, baseline)
	if old := b.ledger.Swap(lg); old != nil {
		old.close()
	}
	if opts.ResumeSessionID != "" {
		if path, err := b.transcriptPath(opts.WorkDir, opts.ResumeSessionID); err == nil {
			var offset int64
			if fi, err := os.Stat(path); err == nil {
				offset = fi.Size()
			}
			lg.startMainTail(path, offset)
		}
	}
	// Nobody answers a prompt in a skip_permissions session or a batch
	// session (opts.SkipPermissions): b.skipPermissions makes handleToolRequest
	// answer every ask that reaches foci from the rules, never a prompt
	// (answerUnattended; a batch must never put one in a chat, #1962). The
	// launch flag differs — see unattendedPermissionArgs.
	cfgSkip := delegator.SkipPermissions(b.cfg)
	// A read-only batch is always unattended (#2702): its asks are decided
	// by the read-only rules, never prompted, whoever started it.
	b.skipPermissions = delegator.SessionSkipsPrompts(cfgSkip, opts.SkipPermissions, opts.BatchAccess)
	permArgs := unattendedPermissionArgs(cfgSkip, opts.SkipPermissions, opts.BatchAccess)
	args = append(args, permArgs...)
	b.requestedPermMode = requestedPermissionMode(permArgs)
	// Permission pre-approval rules. cfg["allowed_tools"] is the merged
	// string produced by cmd/foci-gw/agents_delegated.go (global
	// [cc_backend] default_allowed_tools combined with the agent's
	// backend_config.allowed_tools). Rules use CC's permission syntax —
	// e.g. "Write(/tmp/**)", "Bash(git:*)". A restricted batch carries its
	// own pre-approval list instead (restrictedBatchArgs): the agent's rules
	// pre-approve tools (Bash patterns, writes) it must not have.
	if v, ok := b.cfg["allowed_tools"].(string); ok && v != "" && !restrictedBatch(opts.BatchAccess) {
		args = append(args, "--allowedTools", v)
	}
	args = append(args, addDirArgs(b.addDirs, opts.BatchAccess)...)

	// Build foci's hook settings JSON and append it as a --settings argv
	// so CC loads it as a flagSettings source (always enabled, merges
	// with user hooks automatically). Skipped when the foci-cc-hook
	// binary can't be located — Warn logged, ccstream runs without
	// OnToolEnd events. See hooks.go for the full flow.
	var hookEnv map[string]string
	hookSettings, env, hooked := b.prepareHooks()
	if hooked {
		hookEnv = env
	} else {
		hookSettings = ""
		if b.noTools {
			// The deny-every-tool rule travels in the hooks: without them
			// the session could run tools (#3402).
			return fmt.Errorf("ccstream: a no-tools session needs foci's PreToolUse hook, which could not be installed")
		}
	}
	if opts.BatchAccess == delegator.BatchAccessReadOnly {
		// A read-only batch's Bash calls must all reach foci (#2702): its
		// ask rule travels in the same --settings as the hooks, and it is
		// launched even when the hooks are not.
		s, err := readOnlyBatchSettings(hookSettings)
		if err != nil {
			return err
		}
		hookSettings = s
	}
	settings, err := launchSettings(hookSettings, b.claudeAISkills != nil && b.claudeAISkills())
	if err != nil {
		return err
	}
	args = append(args, "--settings", settings)

	// Production runs use "claude" (resolved via $PATH); integration tests
	// inject a stub via the binary config knob (folded into b.cfg by
	// cmd/foci-gw/agents_delegated.go from global [cc_backend].binary, with
	// per-agent override).
	claudeBin := b.resolveBinary()

	b.logger().Infof("launching: %s %s (workdir=%s)", claudeBin, strings.Join(args, " "), opts.WorkDir)

	// Create command with its own cancellable context. The CC process is
	// long-lived (surviving across turns), so it must NOT be tied to the
	// caller's context — otherwise the process is killed when the turn
	// context expires or is cancelled.
	cmdCtx, cmdCancel := context.WithCancel(context.Background())
	// Operator: THE agent shell. Everything CC's Bash tool runs inherits this,
	// so it must be the operator's full environment.
	cmd := procx.Spawn(cmdCtx, procx.Operator, claudeBin, args...)
	cmd.Dir = opts.WorkDir
	cmd.Env = buildEnv(b.withAccountEnv(opts.Env), hookEnv)
	b.autoApproveEnv = autoapprove.EnvironmentFromList(cmd.Env)
	acw, _ := envLast(cmd.Env, autoCompactWindowEnv)
	b.mu.Lock()
	b.autoCompactCeiling = acw == autoCompactWindowCeiling
	b.mu.Unlock()

	// Get pipes.
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		cmdCancel()
		return fmt.Errorf("ccstream: stdin pipe: %w", err)
	}
	// stdout is our own pipe, not cmd.StdoutPipe: cmd.Wait closes a
	// StdoutPipe as soon as the process is reaped, discarding whatever CC
	// wrote that the reader has not read yet — including the
	// user_message_uuids acks that decide which inputs are redelivered
	// (#2334). With our own pipe the reader drains it to EOF; the waiter
	// closes it only if that takes longer than readerDrainWait.
	stdoutPipe, stdoutW, err := os.Pipe()
	if err != nil {
		cmdCancel()
		return fmt.Errorf("ccstream: stdout pipe: %w", err)
	}
	cmd.Stdout = stdoutW
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		cmdCancel()
		_ = stdoutPipe.Close()
		_ = stdoutW.Close()
		return fmt.Errorf("ccstream: stderr pipe: %w", err)
	}

	// Start the process.
	err = cmd.Start()
	// The child holds its own copy of the write end; ours must go, or the
	// reader would never see EOF.
	_ = stdoutW.Close()
	if err != nil {
		cmdCancel()
		_ = stdoutPipe.Close()
		return fmt.Errorf("ccstream: start: %w", err)
	}

	b.cmd = cmd
	b.writer = NewWriter(stdinPipe)
	b.cancel = cmdCancel
	b.done = make(chan struct{})
	// Before the reader goroutine starts: if the process dies at once the
	// reader reaches finalizeExit, which reads exitCh, and must see THIS
	// process's channel. A nil or stale one skips the wait for the reap and
	// loses the exit detail (#2883).
	b.waitCh = make(chan error, 1)
	b.exitCh = make(chan struct{})

	// Reader goroutine — dispatches CC stdout messages to handler methods.
	readerCtx, readerCancel := context.WithCancel(context.Background())
	// Store readerCancel so Close can stop reader + keep-alive independently
	// of the command context.
	origCancel := b.cancel
	b.cancel = func() {
		readerCancel()
		origCancel()
	}

	go func() {
		defer close(b.done)
		reader := NewReader(stdoutPipe, b)
		reader.Run(readerCtx)
	}()

	// Stderr capture goroutine.
	go b.captureStderr(stderrPipe)

	// Keep-alive goroutine.
	go b.runKeepAlive(readerCtx)

	// Process waiter goroutine — reaps the subprocess and logs exit status.
	// Without this, a dead subprocess becomes a zombie until Close() is called.
	//
	// This goroutine is the AUTHORITATIVE source of "process is dead". The
	// reader goroutine may exit silently (ctx cancelled, partial line, etc.)
	// and miss the death; cmd.Wait() cannot. After logging, we invoke
	// finalizeExit to guarantee in-flight turn cleanup and `running=false`
	// run exactly once, even if the reader path also reaches OnReaderStopped.
	readerDone := b.done
	go func() {
		err := cmd.Wait()
		b.exitErr = err // store for OnError; read after exitCh is closed
		close(b.exitCh)

		b.mu.Lock()
		closing := b.closing
		b.mu.Unlock()

		switch {
		case err == nil:
			b.logger().Infof("process exited cleanly (status 0)")
		case exitIsExpected(err, closing):
			// closeInner() sets b.closing before it interrupts/closes stdin to
			// shut CC down. An interrupt sent after a clean turn end has
			// nothing to abort, but CC keys its exit code on the last result
			// message's is_error flag — the abort can still flip a success
			// result to error_during_execution, so exit 0 becomes exit 1 even
			// though nothing went wrong. Not a crash: log it quietly.
			b.logger().Infof("process exited during close: %s", describeExitError(err))
		default:
			b.logger().Warnf("process exited: %s", describeExitError(err))
		}

		// Let the reader dispatch everything the process wrote before it
		// died (#2334): an ack still in the pipe decides an input as
		// consumed, and handing back before it is read redelivers a message
		// CC already has. The reader normally hits EOF at once and finalizes
		// itself with the full picture; a descendant still holding stdout
		// keeps it from EOF, so the wait is bounded and the pipe is then
		// closed under it.
		select {
		case <-readerDone:
		case <-time.After(readerDrainWait):
			b.logger().Warnf("stdout not at EOF %s after the process exited (a descendant holds it?) — closing it", readerDrainWait)
		}
		_ = stdoutPipe.Close()

		// Drive cleanup regardless of whether the reader goroutine notices.
		// finalizeExit is idempotent — if OnReaderStopped already ran, this
		// is a no-op.
		b.finalizeExit(err)
		b.waitCh <- err
	}()

	// Send initialize control request with system prompt.
	// Save the request ID so OnControlResponse can detect the response
	// and close readyCh. For fresh sessions (no --resume), CC responds
	// with a control_response rather than emitting system/init.
	initReqID := newRequestID()
	b.mu.Lock()
	b.initReqID = initReqID
	b.mu.Unlock()
	if err := b.writer.SendControl(initReqID, &InitializeRequest{
		Subtype:      "initialize",
		SystemPrompt: opts.SystemPrompt,
	}); err != nil {
		if !transportGone(err) {
			return fmt.Errorf("ccstream: send initialize: %w", err)
		}
		// The subprocess died between cmd.Start and this write — a CC that
		// exits before the handshake (bad --resume, bad flags, auth failure,
		// an exit-code test stub). Which goroutine notices first is a pure
		// scheduling race: if we get here first the write lands in the pipe
		// buffer and succeeds; if the waiter goroutine's cmd.Wait returns
		// first it closes our end of the stdin pipe (os/exec closes the
		// parent's pipe ends on Wait) and this write fails with ErrClosed —
		// or EPIPE if the kernel tore down the read end before that.
		//
		// Both orderings mean exactly one thing: the process is gone. Do NOT
		// report it as a distinct Start failure, or the observable outcome of
		// a pre-handshake death would depend on which goroutine won
		// (TestL2_Failures_BackendExitsNonZeroBeforeHandshake flaked on exactly
		// this). Fall through with the backend started-but-not-running so the
		// death is reported through the single dead-backend path every other
		// early-exit already uses: WaitReady returns "subprocess exited before
		// init", IsRunning() reports false, and DelegatedManager respawns on
		// the next turn.
		b.logger().Warnf("subprocess died before the initialize handshake: %v", err)
	}
	// Off until a user's turn asks for it (#2922). It cannot be off at launch:
	// CC reads the launch env value once, and a false there can never come back.
	if b.promptSuggestions {
		b.writePromptSuggestionSwitch(false)
	}

	// Claim `running` only if no finalize path has already declared the
	// process dead. finalizeExit (reached from either the waiter or the
	// reader goroutine) sets running=false; setting it back to true here
	// would hand DelegatedManager a corpse it believes is live — the same
	// scheduling race as above, one step later. b.finalized and b.running are
	// written under b.mu by both sides, so the last writer is always the
	// truthful one.
	b.mu.Lock()
	if !b.finalized {
		b.running = true
	}
	b.mu.Unlock()

	return nil
}

// transportGone reports whether err means the stdin pipe to the subprocess no
// longer exists — the process died and something already tore the pipe down.
// Matched with errors.Is on the sentinels rather than on message text: the
// error travels through json.Encoder and fs.PathError, and a future transport
// could reformat the string while keeping the sentinel intact.
//
//   - os.ErrClosed      os/exec's Wait closed the parent's pipe end ("file
//     already closed"); also io/fs.ErrClosed.
//   - syscall.EPIPE     the read end is gone ("broken pipe").
//   - io.ErrClosedPipe  same condition from an in-process io.Pipe (tests).
//   - syscall.EBADF     the fd was closed under an in-flight write (see
//     Writer.Close, which deliberately closes the fd to evict a wedged Send).
func transportGone(err error) bool {
	return errors.Is(err, os.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, io.ErrClosedPipe) ||
		errors.Is(err, syscall.EBADF)
}

// Close shuts down the Claude Code subprocess gracefully.
func (b *Backend) Close() error {
	b.closeOnce.Do(b.closeInner)
	return nil
}

// Kill ends the CC process at once, for a stopped spawn (#3303,
// delegator.Killer): it interrupts the turn, closes stdin and sends SIGTERM
// without Close's grace wait. Verified live on CC 2.1.325 (probe in the
// #3303 notes): after an interrupt, and after stdin is closed, CC still runs
// a user message it had queued (it made a Bash call 1.5 s later); SIGTERM
// right away stops it, and --resume of the session works after it and does
// not replay the queued message. Input CC never consumed is dropped
// (handBackPending), so foci does not redeliver it either. Every process CC
// started ends with it (endProcessTree, #3401).
func (b *Backend) Kill() error {
	b.mu.Lock()
	b.killing = true
	b.endTree = true
	b.mu.Unlock()
	return b.Close()
}

// closeInner runs the shutdown kill-ladder exactly once (guarded by closeOnce).
// It is gated on the subprocess having been started — NOT on `running` — so a
// backend that a finalize path already marked dead (running=false) while its
// process is still alive is still reaped rather than leaked (P1-9).
func (b *Backend) closeInner() {
	b.mu.Lock()
	started := b.cmd != nil
	b.running = false
	b.closing = true
	b.mu.Unlock()

	// Cancel any foreground subagent tailers so their goroutines don't outlive
	// the process. Safe even if never started.
	b.subagentTailMu.Lock()
	mgr := b.subagentTailMgr
	b.subagentTailMu.Unlock()
	mgr.stopAll()

	// Never started (e.g. a unit-test backend, or Start failed before launch):
	// nothing to tear down.
	if !started {
		return
	}

	pid := 0
	if b.cmd.Process != nil {
		pid = b.cmd.Process.Pid
	}
	b.logger().Infof("closing CC subprocess (pid=%d)", pid)

	// A stopped spawn's processes (#3401): walked while CC still runs, so a
	// background shell CC kills on its way out is not reparented out of
	// reach, and ended once CC has exited.
	b.mu.Lock()
	endTree := b.endTree
	b.mu.Unlock()
	var tree []proctree.Proc
	if endTree {
		tree = proctree.Descendants(pid)
	}

	// Try graceful shutdown: only send an interrupt if a turn is in flight.
	// CC's interrupt handler aborts the per-turn AbortController; sent after
	// a clean turn end it cascades through stale post-turn async work and
	// flips CC's exit code from 0 to 1 (CC keys exit code on the last result
	// message's is_error flag — the abort can replace a success result with
	// an error_during_execution one). Closing stdin alone is sufficient to
	// shut CC down cleanly when there's nothing to abort.
	if b.IsTurnInFlight() {
		// Best-effort, non-blocking: if a write is wedged on a hung pipe we must
		// not block here — Close (below) evicts it. (P2-4.)
		_ = b.writer.TrySendInterrupt()
	}
	_ = b.writer.Close()

	// Kill (#3303): no grace, so CC cannot run the input it has queued.
	b.mu.Lock()
	killing := b.killing
	b.mu.Unlock()
	if killing && b.cmd.Process != nil {
		b.logger().Infof("killing CC subprocess (pid=%d): SIGTERM without a grace wait", pid)
		_ = b.cmd.Process.Signal(syscall.SIGTERM)
	}

	// Wait for process exit with timeout. The waiter goroutine (launched in
	// Start) calls cmd.Wait() and sends the result to waitCh. If the process
	// already exited, this returns immediately.
	//
	// Every wait has a bounded timeout, including the final one after SIGKILL.
	// This is a permanent liveness invariant, not a workaround: an unbounded
	// `<-waitCh` here holds m.mu in the caller (ResetSession / Get), so if the
	// waiter goroutine ever fails to report — for ANY reason — the whole agent
	// freezes until manual restart. The cap guarantees Close always returns so
	// callers can release locks and respawn, trading a possible (OS-reaped)
	// zombie-process leak for that guarantee.
	//
	// The original trigger was the #749 lock-ordering deadlock, where the
	// waiter stalled inside finalizeExit behind handler callbacks holding
	// locks. That root cause is fixed (commit a2e6b7bc) and has logged zero
	// stalls since 2026-05-17. The cap stays regardless: it is the backstop
	// for whatever the next unforeseen stall turns out to be.
	select {
	case _ = <-b.waitCh:
		b.logger().Infof("CC subprocess (pid=%d) exited", pid)
	case <-time.After(closeGracefulWait):
		// SIGTERM. After foci cancelled the turn, a slow exit is expected (CC
		// in an API retry loop ignores stdin close and SIGTERM), so the
		// rungs log at INFO; the caller logged the cancel's cause (#3353).
		ladderf := b.logger().Warnf
		if b.interruptedTurn.Load() {
			ladderf = b.logger().Infof
		}
		ladderf("process (pid=%d) did not exit after %s, sending SIGTERM", pid, closeGracefulWait)
		if b.cmd.Process != nil {
			_ = b.cmd.Process.Signal(syscall.SIGTERM)
		}
		select {
		case _ = <-b.waitCh:
		case <-time.After(closeSigtermWait):
			// SIGKILL.
			ladderf("process (pid=%d) did not exit after SIGTERM, sending SIGKILL", pid)
			if b.cmd.Process != nil {
				_ = b.cmd.Process.Kill()
			}
			select {
			case _ = <-b.waitCh:
			case <-time.After(closeSigkillWait):
				// Liveness backstop — the waiter goroutine stalled. Process is
				// already SIGKILL'd so the OS will reap it; we just stop
				// waiting for the goroutine to confirm. Without this cap, m.mu
				// in the caller is held forever and no further messages can be
				// processed for this agent. Reaching here is unexpected post-#749
				// (zero occurrences since the a2e6b7bc fix) — if it fires, it is
				// a NEW stall worth investigating, not the known deadlock.
				b.logger().Warnf("waiter goroutine did not report after SIGKILL within %s — abandoning wait (possible zombie)", closeSigkillWait)
			}
		}
	}

	if endTree {
		b.endProcessTree(pid, tree)
	}

	// Cancel reader + keep-alive goroutines.
	if b.cancel != nil {
		b.cancel()
	}

	// Wait for reader goroutine to exit.
	if b.done != nil {
		<-b.done
	}

	// No hook cleanup needed — the CC subprocess exits with our
	// --settings temp file still on disk, but it's owned by CC and the
	// content-hash path is stable so it naturally de-dupes across
	// backend restarts.
}

// WaitReady blocks until the init message is received from CC, the
// subprocess reader exits (e.g. CC died before init — happens when
// --resume points at a missing session and CC exits non-zero), or the
// caller's context expires. Returning an error on early-exit lets
// DelegatedManager's retry-without-resume path fire immediately rather
// than burning the full ready-timeout budget waiting for an init that
// can no longer arrive.
func (b *Backend) WaitReady(ctx context.Context) error {
	select {
	case <-b.readyCh:
		return nil
	case <-b.done:
		return fmt.Errorf("ccstream: subprocess exited before init")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// OnReaderStopped handles the reader goroutine exiting for any reason, including
// expected shutdown (Close), clean process exit (io.EOF), or unexpected errors
// (broken pipe, scanner errors). It logs the reader's observation, then defers
// the actual cleanup to finalizeExit so the work runs exactly once even if the
// waiter goroutine (cmd.Wait) reached the same conclusion first.
func (b *Backend) OnReaderStopped(err error) {

	b.mu.Lock()
	expected := b.closing
	b.mu.Unlock()

	if expected {
		b.logger().Infof("subprocess reader stopped (session closing)")
	} else {
		b.logger().Warnf("subprocess reader stopped: %v", err)
	}

	b.finalizeExit(err)
}

// finalizeExit performs the one-shot cleanup when the CC subprocess has died.
//
// Two independent goroutines can observe process death: the waiter goroutine
// (cmd.Wait returns) and the reader goroutine (scanner EOF / read error / ctx
// cancel). Historically only OnReaderStopped did the cleanup, so any failure
// mode that caused the reader to exit silently (ctx cancelled, partial-line
// read stuck, etc.) left the backend wedged: `running=true` so DelegatedManager
// kept handing back the corpse, and any in-flight turn handler hung on
// CompletionChan forever.
//
// finalizeExit is gated by sync.Once so whichever path notices first wins and
// the other becomes a no-op. The waiter goroutine is the authoritative source
// of truth (cmd.Wait cannot lie), but OnReaderStopped also calls in for the
// case where the reader sees EOF before cmd.Wait has returned.
//
// Reset in Restart() before the subprocess is relaunched.
func (b *Backend) finalizeExit(reason error) {
	b.finalizeOnce.Do(func() {
		// The process is gone: its transcript is complete, so the ledger
		// adapter drains it and flushes. Off this goroutine — it is bounded,
		// but teardown must not wait on it.
		if lg := b.ledger.Load(); lg != nil {
			go lg.close()
		}

		// Instrumentation: bracket the cleanup so we can see whether it
		// completed and where time goes when the waiter-goroutine
		// signalling chain stalls (TODO #749). Should be sub-millisecond
		// in the happy path; >1s indicates a callback or lock issue.
		start := time.Now()
		b.logger().Debugf("finalizeExit: enter reason=%v", reason)
		defer func() {
			b.logger().Debugf("finalizeExit: exit elapsed=%s", time.Since(start))
		}()

		b.mu.Lock()
		expected := b.closing
		b.running = false
		b.finalized = true
		b.mu.Unlock()
		// Refuse new tracked writes from here on: every write either made it
		// into pendingInputs before this line (and is handed back below) or is
		// refused and re-routed by its caller (#2050).
		b.turnMu.Lock()
		b.inputsClosed = true
		b.turnMu.Unlock()
		b.logger().Debugf("finalizeExit: post-mu elapsed=%s", time.Since(start))

		// If the waiter goroutine has set exitErr, prefer its detail for the
		// user-visible message. Wait briefly in case finalizeExit was invoked
		// from the reader path before cmd.Wait returned. The waiter writes
		// exitErr immediately before closing exitCh, so the read is only
		// happens-before-safe once we've received from exitCh — snapshot it
		// inside the receive arm. On the timeout path the waiter hasn't
		// finished, so exitErr stays nil (detail unknown) rather than racing on
		// b.exitErr. exitCh is nil when finalizeExit is called from a unit test
		// that bypasses Start; skip the wait in that case.
		var exitErr error
		reaped := true
		if b.exitCh != nil {
			select {
			case <-b.exitCh:
				exitErr = b.exitErr
			case <-time.After(2 * time.Second):
				reaped = false
				b.logger().Debugf("finalizeExit: exitCh wait timed out (waiter goroutine has not set exitErr) elapsed=%s", time.Since(start))
			}
		}
		b.logger().Debugf("finalizeExit: post-exitCh-wait elapsed=%s", time.Since(start))

		// Hand back what the process never consumed. Only once it has been
		// reaped — until then it could still write its transcript, which is
		// what decides consumed vs undelivered. Done before OnTurnComplete, so
		// the redeliveries queue ahead of anything that arrives after the
		// turn ends (#2050), and the inbox runs them in that order (#2362).
		// A message that arrived during the turn, before the death, is
		// queued ahead of them: it runs first (or, a user message heading
		// the queue, takes the later user messages into its batch).
		if reaped {
			b.handBackPending()
		} else {
			exitCh := b.exitCh
			go func() {
				<-exitCh
				b.handBackPending()
			}()
		}

		if !expected && exitErr != nil {
			b.logger().Warnf("process exit detail: %s", describeExitError(exitErr))
		}

		// Drain any in-flight turn so callers waiting on CompletionChan or
		// WaitForTurn don't block forever. The subprocess is gone, so no
		// idle event will ever complete this turn — claim it here.
		b.turnMu.Lock()
		turn := b.turnEvents
		b.turnEvents = nil
		b.turnActive = false
		b.turnAutonomous = false
		b.stashedResult = nil
		b.stashedResultMsg = nil
		b.redispatchInFlight = false
		resultCh := b.turnResultCh
		b.turnMu.Unlock()
		b.drainEdgeCallbacks()
		b.agents.ClearAll() // subprocess gone: pending agents can never complete
		b.logger().Debugf("finalizeExit: post-turnMu turn_nil=%v turn_otc_nil=%v elapsed=%s", turn == nil, turn == nil || turn.OnTurnComplete == nil, time.Since(start))

		if turn != nil {
			// Its process is gone, so nothing more spends on it (R8).
			b.ledger.Load().turnEnded(turn.TurnID)
		}
		if turn != nil && turn.OnTurnComplete != nil {
			var msg, cause string
			if expected {
				msg = "Session closed while turn was in flight"
				cause = msg
			} else {
				cause = fmt.Sprintf("CC process exited unexpectedly: %v", reason)
				if exitErr != nil && exitErr != reason {
					cause += " (" + describeExitError(exitErr) + ")"
				}
				msg = "Error: " + cause
			}
			b.logger().Debugf("finalizeExit: pre-OnTurnComplete elapsed=%s", time.Since(start))
			// The turn did not finish: it is reported as interrupted, not as
			// a completion carrying the notice, so a spawn cut by a shutdown
			// is kept for resume rather than finalized (#3070).
			turn.OnTurnComplete(&delegator.TurnResult{Text: msg, Interrupted: delegator.TurnInterrupted(cause)})
			b.logger().Debugf("finalizeExit: post-OnTurnComplete elapsed=%s", time.Since(start))
		}

		if b.typingFunc != nil {
			b.logger().Debugf("finalizeExit: pre-typingFunc(false) elapsed=%s", time.Since(start))
			b.typingFunc(false)
			b.logger().Debugf("finalizeExit: post-typingFunc(false) elapsed=%s", time.Since(start))
		}

		// Unblock WaitForTurn.
		if resultCh != nil {
			select {
			case resultCh <- &ResultMessage{Subtype: "error_during_execution", IsError: true}:
			default:
			}
		}
	})
}

// runKeepAlive sends periodic keep-alive messages to CC's stdin.
//
// NOTE: As of CC 1.x, CC silently ignores keep_alive messages in --pipe mode
// (structuredIO.ts drops them). This goroutine runs but has no observable
// effect. The original intent was to prevent idle timeout, but CC's pipe
// transport has no idle timeout to prevent. Kept for forward-compatibility
// in case CC adds pipe-mode keepalive handling.
func (b *Backend) runKeepAlive(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if err := b.writer.SendKeepAlive(); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// captureStderr reads CC's stderr line by line and logs it. CC's stderr
// can contain progress info, warnings, and errors. Lines containing "error"
// or "fatal" are logged at warn level; everything else at debug.
//
// The 1MB buffer was chosen to match the stdout reader's old 1MB cap; the
// stdout reader has had no line cap since #1278 (reader.go). The buffer stops
// a misbehaving subprocess writing one long stderr line from stalling its own
// stderr pipe below 1MB: bufio.Scanner with default 64KB buffer
// would return ErrTooLong and this goroutine would exit, causing the pipe
// to fill and the subprocess to block on its next stderr write — wedging
// the whole turn before stdout ever delivered a single envelope.
func (b *Backend) captureStderr(r io.Reader) {
	scanner := bufio.NewScanner(r)
	const maxLine = 1 << 20 // 1MB; see the doc comment above
	scanner.Buffer(make([]byte, 0, 64*1024), maxLine)
	for scanner.Scan() {
		line := scanner.Text()
		if line == "" {
			continue
		}
		lower := strings.ToLower(line)
		if strings.Contains(lower, "error") || strings.Contains(lower, "fatal") || strings.Contains(lower, "panic") {
			b.logger().Warnf("stderr: %s", line)
		} else {
			b.logger().Debugf("stderr: %s", line)
		}
		// Secondary 401 detection: a dead token can surface on stderr rather
		// than as an error result. The re-login gate single-flights, so firing
		// alongside OnResult is harmless (#843).
		if isAuthFailure(line) {
			b.fireAuthFailure(line)
		}
	}
	// Surface scanner-level errors (e.g. ErrTooLong on a >1MB line). Without
	// this the goroutine exited silently and the subprocess's stderr pipe
	// would back up. EOF is the normal exit when the subprocess closes
	// stderr — don't warn on that. A closed-pipe race during teardown (the
	// process waiter's cmd.Wait reaps the child and closes stderr while this
	// read is in flight) is likewise expected and benign — finalizeExit is
	// idempotent for exactly this case — so it's not worth a warning either.
	if err := scanner.Err(); err != nil && !errors.Is(err, os.ErrClosed) {
		b.logger().Warnf("stderr capture stopped: %v", err)
	}
}

// exitIsExpected reports whether a nonzero subprocess exit is an expected
// side effect of our own Close()/interrupt path (closing=true) rather than
// an unexpected crash. See the waiter goroutine in Start for why an
// interrupt sent after a clean turn end can still flip CC's exit code from
// 0 to 1.
func exitIsExpected(err error, closing bool) bool {
	return err != nil && closing
}

// describeExitError returns a human-readable description of a process exit
// error including exit code, signal, and stderr snippet when available.
func describeExitError(err error) string {
	if err == nil {
		return "exit status 0"
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		return err.Error()
	}

	ps := exitErr.ProcessState
	ws, ok := ps.Sys().(syscall.WaitStatus)
	if !ok {
		return fmt.Sprintf("exit code %d", exitErr.ExitCode())
	}

	var parts []string
	if ws.Exited() {
		parts = append(parts, fmt.Sprintf("exit code %d", ws.ExitStatus()))
	}
	if ws.Signaled() {
		parts = append(parts, fmt.Sprintf("signal %s", ws.Signal()))
		if ws.CoreDump() {
			parts = append(parts, "core dumped")
		}
	}

	// Include a stderr snippet if the ExitError captured any.
	if len(exitErr.Stderr) > 0 {
		snippet := string(exitErr.Stderr)
		if len(snippet) > 512 {
			snippet = snippet[:512] + "…"
		}
		parts = append(parts, fmt.Sprintf("stderr: %s", snippet))
	}

	if len(parts) == 0 {
		return err.Error()
	}
	return strings.Join(parts, ", ")
}

// unattendedPermissionArgs returns the CC permission flags for a session
// nobody watches.
//
//   - backend_config.skip_permissions (an operator's explicit choice) launches
//     with --dangerously-skip-permissions, as before.
//   - A batch session (StartOptions.SkipPermissions) launches in CC's auto
//     mode (--permission-mode auto): CC's classifier allows or denies each
//     tool call itself (Dick's ruling 2026-10-27). Probed on claude 2.1.311
//     with --print, stream-json and --permission-prompt-tool stdio: a
//     classifier block and a safetyCheck rm both came back as CC's own
//     system/permission_denied event and a denied tool_result; no
//     can_use_tool request reached the host. Anything that does reach foci
//     still goes to answerUnattended (rules, then deny). A model without
//     auto mode (claude-haiku-4-5 in the probe) starts with no error and
//     reports permissionMode "default" in its init event; its asks then all
//     reach foci and answerUnattended decides them.
//
// The operator's flag wins when both apply. Neither → no flag.
//
// A batch's BatchAccess refines this. A parent-access batch (spawn character)
// launches exactly as the agent's sessions do: no auto mode, the operator's
// flag only if set, so it can do what the agent can and its other asks reach
// answerUnattended (or, for a spawn whose asks go up to its spawner, #2684,
// a prompt: batch is false for it and it launches as any session). A
// restricted batch (spawn raw / explore) gets restrictedBatchArgs and never
// the operator's flag, whether or not it is unattended.
func unattendedPermissionArgs(cfgSkip, batch bool, access delegator.BatchAccess) []string {
	switch {
	case restrictedBatch(access):
		return restrictedBatchArgs(access)
	case cfgSkip:
		return []string{"--dangerously-skip-permissions"}
	case batch && access == delegator.BatchAccessParent:
		return nil
	case batch:
		return []string{"--permission-mode", "auto"}
	default:
		return nil
	}
}

// requestedPermissionMode returns the value of --permission-mode in args, or
// "" when there is none. --dangerously-skip-permissions is not counted: the
// mode CC reports for it was not probed, so foci sets no expectation for it.
func requestedPermissionMode(args []string) string {
	for i, a := range args {
		if a == "--permission-mode" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// addDirArgs returns one "--add-dir <dir>" pair per entry of the agent's
// backend_config.add_dirs (#3123), read from source now so a config edit
// reaches the next launch. Claude Code then treats each as a working
// directory for its file and Bash tools. A restricted batch (spawn raw,
// explore) gets none: it is confined to its own folder on purpose, like the
// agent's allowed_tools it also does not get. The flag is variadic in Claude
// Code; repeating it per entry keeps every value bound to its own flag.
func addDirArgs(source func() []string, access delegator.BatchAccess) []string {
	if source == nil || restrictedBatch(access) {
		return nil
	}
	var args []string
	for _, d := range source() {
		if d != "" {
			args = append(args, "--add-dir", d)
		}
	}
	return args
}
