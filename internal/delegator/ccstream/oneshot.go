package ccstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"

	"foci/internal/procx"
	"foci/internal/tempdir"
)

// oneshotQuery starts a throwaway `claude` process (binary bin, environment
// env, extraArgs after the stream-json flags), sends it one control request
// and returns the response payload. The process never runs a turn, so it makes
// no model call, and it is killed before this returns. purpose names the query
// in errors; ctx bounds the whole of it, process start included.
func oneshotQuery(ctx context.Context, purpose, bin string, env, extraArgs []string, what string, req any) (json.RawMessage, error) {
	// A stable-but-unique scratch cwd: CC always creates a per-cwd session
	// transcript even in one-shot -p mode, so a fresh dir per call is
	// deliberate (never shares/pollutes a real project's or session's
	// history) and is removed immediately after. SpawnMkdir (not Mkdir):
	// this is exactly the "spawn isolation sandbox" case its doc comment
	// describes — a throwaway subprocess's scratch cwd.
	scratch, err := tempdir.SpawnMkdir("cc-" + purpose + "-oneshot-*")
	if err != nil {
		return nil, fmt.Errorf("ccstream: %s oneshot: scratch dir: %w", purpose, err)
	}
	defer func() { _ = os.RemoveAll(scratch) }()

	// Operator: a scratch Claude Code process with the agent's binary and
	// login.
	cmd := procx.Spawn(ctx, procx.Operator, bin, append([]string{
		"--print",
		"--input-format", "stream-json",
		"--output-format", "stream-json",
		"--permission-prompt-tool", "stdio",
		"--verbose",
	}, extraArgs...)...)
	cmd.Dir = scratch
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, fmt.Errorf("ccstream: %s oneshot: stdin pipe: %w", purpose, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, fmt.Errorf("ccstream: %s oneshot: stdout pipe: %w", purpose, err)
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("ccstream: %s oneshot: start claude: %w", purpose, err)
	}
	// Always tear the scratch process down — this is a fire-once query, never
	// a session left running.
	defer func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()

	// Route control_response lines to the caller by request_id. No live
	// Backend exists here, so this reads inline rather than dispatching
	// through Backend.OnControlResponse's pendingControls map.
	resCh := make(chan json.RawMessage, 4)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 {
				continue
			}
			var env struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(line, &env) != nil || env.Type != "control_response" {
				continue
			}
			cp := make([]byte, len(line))
			copy(cp, line)
			select {
			case resCh <- cp:
			case <-ctx.Done():
				return
			}
		}
	}()

	w := NewWriter(stdin)

	// Handshake: CC won't answer most control requests before its own
	// initialize round trip completes (verified — see
	// verify-cc-stream-hooks skill's control_test_harness.py precedent).
	// Wait for its control_response before sending the query, rather than a
	// fixed sleep.
	if _, err := oneshotRoundTrip(ctx, w, resCh, readerDone, purpose, "initialize", &InitializeRequest{Subtype: "initialize"}); err != nil {
		return nil, err
	}
	return oneshotRoundTrip(ctx, w, resCh, readerDone, purpose, what, req)
}

// oneshotRoundTrip sends one control request and waits for its response.
//
// A write failure that only means "the transport is already gone"
// (transportGone) is deliberately NOT returned. The one-shot subprocess can
// die at any point before the handshake completes — a `claude` that exits on
// bad flags, a failed auth check, a missing binary's shell wrapper — and which
// side notices first is a pure scheduling race:
//
//   - the write wins: the line lands in the pipe buffer and succeeds, then the
//     reader hits EOF on stdout and waitForControlResponseRaw reports
//     "claude exited before responding";
//   - the death wins: the kernel has already torn down the pipe's read end and
//     the write fails with EPIPE ("broken pipe").
//
// Measured, not assumed: with the child exiting immediately, a write issued in
// the same scheduling instant succeeds, and one issued 5ms later fails with
// EPIPE. Both orderings mean exactly one thing, so both must report it the same
// way — otherwise /mana's error text depends on a coin flip. Falling through to
// the wait produces the single canonical message from the reader's EOF.
//
// Note the sentinel differs from Start's version of this race (8a2391d4), which
// saw os.ErrClosed: there a concurrent waiter goroutine's cmd.Wait closed the
// PARENT's end of the pipe. Here cmd.Wait is deferred to teardown, so nothing
// closes our end and only the kernel's EPIPE is reachable. transportGone
// matches both, so it applies unchanged.
//
// A transport-gone write followed by a child that somehow stays alive with its
// stdout open would block here rather than erroring immediately; the whole call
// is bounded by the caller's ctx, and CC does not close its stdin while
// running in stream-json input mode.
func oneshotRoundTrip(ctx context.Context, w *Writer, resCh <-chan json.RawMessage, readerDone <-chan struct{}, purpose, what string, req any) (json.RawMessage, error) {
	reqID := newRequestID()
	if err := w.SendControl(reqID, req); err != nil && !transportGone(err) {
		return nil, fmt.Errorf("ccstream: %s oneshot: send %s: %w", purpose, what, err)
	}
	raw, err := waitForControlResponseRaw(ctx, resCh, readerDone, reqID)
	if err != nil {
		return nil, fmt.Errorf("ccstream: %s oneshot: %s: %w", purpose, what, err)
	}
	return raw, nil
}

// waitForControlResponseRaw blocks until a control_response for reqID
// arrives, the reader goroutine exits (CC died), or ctx expires. Returns the
// success payload's raw `response.response` bytes.
func waitForControlResponseRaw(ctx context.Context, resCh <-chan json.RawMessage, readerDone <-chan struct{}, reqID string) (json.RawMessage, error) {
	for {
		select {
		case line := <-resCh:
			var inb controlResponseInbound
			if err := json.Unmarshal(line, &inb); err != nil {
				continue // malformed line — keep waiting
			}
			if inb.Response.RequestID != reqID {
				continue // some other in-flight request's response
			}
			if inb.Response.Subtype != "success" {
				if inb.Response.Error != "" {
					return nil, fmt.Errorf("%s", inb.Response.Error)
				}
				return nil, fmt.Errorf("returned subtype %q", inb.Response.Subtype)
			}
			return inb.Response.Response, nil
		case <-readerDone:
			return nil, fmt.Errorf("claude exited before responding")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}
