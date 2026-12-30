package tools

import (
	"context"
	"errors"
	osexec "os/exec"
	"strings"
	"sync/atomic"
	"testing"
)

func runCloseSession(t *testing.T, tool *Tool, sessionKey string) string {
	t.Helper()
	return runCloseSessionArgs(t, tool, sessionKey, `{}`)
}

func runCloseSessionArgs(t *testing.T, tool *Tool, sessionKey, args string) string {
	t.Helper()
	ctx := context.Background()
	if sessionKey != "" {
		ctx = WithSessionKey(ctx, sessionKey)
	}
	res, err := tool.Execute(ctx, []byte(args))
	if err != nil {
		return "Error: " + err.Error()
	}
	return res.Text
}

// TestCloseSession_ClosesCallingSession: the tool hands the closer the
// calling session's agent and full key, and reports each outcome distinctly.
func TestCloseSession_ClosesCallingSession(t *testing.T) {
	type call struct{ agent, key string }
	var calls []call
	n, closeErr := 1, error(nil)
	tool := NewCloseSessionTool(func(agentID, sessionKey string) (int, error) {
		calls = append(calls, call{agentID, sessionKey})
		return n, closeErr
	}, func(string, string) (int, error) { return 1, nil })
	if !tool.ExecExport {
		t.Error("close_session must be exec-exported (foci_close_session on CC)")
	}

	if out := runCloseSession(t, tool, "clutch/c42"); !strings.HasPrefix(out, "Closed this chat") {
		t.Errorf("open chat: result = %q", out)
	}
	if len(calls) != 1 || calls[0] != (call{"clutch", "clutch/c42"}) {
		t.Fatalf("closer calls = %+v, want one for clutch clutch/c42", calls)
	}

	n = 0
	if out := runCloseSession(t, tool, "clutch/c42"); !strings.HasPrefix(out, "Nothing to close") {
		t.Errorf("not open: result = %q", out)
	}

	n, closeErr = 0, errors.New("app provider not running")
	if out := runCloseSession(t, tool, "clutch/c42"); !strings.Contains(out, "app provider not running") {
		t.Errorf("closer error: result = %q", out)
	}
}

// TestCloseSession_NoSessionKey: without a session on the context the tool
// refuses and never calls the closer.
func TestCloseSession_NoSessionKey(t *testing.T) {
	called := false
	tool := NewCloseSessionTool(func(string, string) (int, error) { called = true; return 1, nil },
		func(string, string) (int, error) { called = true; return 1, nil })
	if out := runCloseSession(t, tool, ""); !strings.HasPrefix(out, "Error: no session key") {
		t.Errorf("result = %q", out)
	}
	if called {
		t.Error("closer called without a session key")
	}
}

// TestCloseSession_MarksReadByDefault (#2592, #3595): a close hands the reader
// the calling session, even when nothing was open (an already-closed chat can
// still hold the unread reply), and each reader outcome is reported. No
// arguments, a null and an explicit true all mean the same.
func TestCloseSession_MarksReadByDefault(t *testing.T) {
	for _, args := range []string{``, `{}`, `{"mark_read":null}`, `{"mark_read":true}`} {
		t.Run("args "+args, func(t *testing.T) { checkCloseMarksRead(t, args) })
	}
}

func checkCloseMarksRead(t *testing.T, args string) {
	t.Helper()
	type call struct{ agent, key string }
	var reads []call
	closed, marked, readErr := 1, 1, error(nil)
	tool := NewCloseSessionTool(func(string, string) (int, error) { return closed, nil },
		func(agentID, sessionKey string) (int, error) {
			reads = append(reads, call{agentID, sessionKey})
			return marked, readErr
		})

	out := runCloseSessionArgs(t, tool, "clutch/c42", args)
	if !strings.HasPrefix(out, "Closed this chat") || !strings.Contains(out, "marked read once this turn ends") {
		t.Errorf("open chat: result = %q", out)
	}
	if len(reads) != 1 || reads[0] != (call{"clutch", "clutch/c42"}) {
		t.Fatalf("reader calls = %+v, want one for clutch clutch/c42", reads)
	}

	closed = 0
	if out := runCloseSessionArgs(t, tool, "clutch/c42", args); !strings.HasPrefix(out, "Nothing to close") ||
		!strings.Contains(out, "marked read once this turn ends") {
		t.Errorf("already closed: result = %q", out)
	}
	if len(reads) != 2 {
		t.Errorf("reader calls = %d, want the already-closed chat marked too", len(reads))
	}

	marked = 0
	if out := runCloseSessionArgs(t, tool, "clutch/c42", args); !strings.Contains(out, "Nothing to mark read") {
		t.Errorf("no chat: result = %q", out)
	}

	readErr = errors.New("app provider not running")
	if out := runCloseSessionArgs(t, tool, "clutch/c42", args); !strings.Contains(out, "cannot mark it read: app provider not running") {
		t.Errorf("reader error: result = %q", out)
	}
}

// TestCloseSession_LeaveUnread (#3595): mark_read=false closes the chat and
// never touches its read state.
func TestCloseSession_LeaveUnread(t *testing.T) {
	closes := 0
	tool := NewCloseSessionTool(func(string, string) (int, error) { closes++; return 1, nil },
		func(string, string) (int, error) {
			t.Error("reader called with mark_read=false")
			return 1, nil
		})
	out := runCloseSessionArgs(t, tool, "clutch/c42", `{"mark_read":false}`)
	if !strings.HasPrefix(out, "Closed this chat") || strings.Contains(out, "read") {
		t.Errorf("result = %q, want the plain close", out)
	}
	if closes != 1 {
		t.Errorf("closer calls = %d, want 1", closes)
	}
}

// TestCloseSession_ShellFlags (#3595): through the real shell function and
// bridge, a bare foci_close_session and the older --mark-read both mark the
// chat read, and --no-mark-read leaves it unread.
func TestCloseSession_ShellFlags(t *testing.T) {
	t.Parallel()
	for _, bin := range []string{"bash", "jq"} {
		if _, err := osexec.LookPath(bin); err != nil {
			t.Skipf("%s not found", bin)
		}
	}
	binDir := buildFociCall(t)
	for _, c := range []struct {
		command  string
		wantRead bool
	}{
		{`foci_close_session`, true},
		{`foci_close_session --mark-read`, true},
		{`foci_close_session --no-mark-read`, false},
		{`foci_close_session '{"mark_read":false}'`, false},
	} {
		t.Run(c.command, func(t *testing.T) {
			t.Parallel()
			var closes, reads atomic.Int32
			tool := NewCloseSessionTool(func(string, string) (int, error) { closes.Add(1); return 1, nil },
				func(string, string) (int, error) { reads.Add(1); return 1, nil })
			ctx := WithSessionKey(context.Background(), "clutch/c42")
			stdout, stderr, err := runToolShellCtx(t, ctx, binDir, tool, c.command)
			if err != nil || !strings.HasPrefix(stdout, "Closed this chat") {
				t.Fatalf("run error = %v, stdout = %q, stderr = %q; want the chat closed", err, stdout, stderr)
			}
			if closes.Load() != 1 || (reads.Load() == 1) != c.wantRead {
				t.Errorf("closer calls = %d, reader calls = %d; want 1 close, marked read = %v", closes.Load(), reads.Load(), c.wantRead)
			}
		})
	}
}

// TestCloseSession_RefusedInDepthLeaf (#2623, Dick 2026-10-28: "Close
// session, yes block"): a depth leaf's chat belongs to the tree, so the leaf
// may not close it — before or after it reports. The root chat still can.
func TestCloseSession_RefusedInDepthLeaf(t *testing.T) {
	h := newDepthHarness(t, nil)
	kids := h.fanout(t, depthRoot, "Alpha", "Beta")
	var closed []string
	tool := NewCloseSessionTool(func(_, sessionKey string) (int, error) {
		closed = append(closed, sessionKey)
		return 1, nil
	}, func(string, string) (int, error) { return 1, nil })

	check := func(key, when string) {
		t.Helper()
		out := runCloseSessionArgs(t, tool, key, `{"mark_read":true}`)
		if !strings.Contains(out, "depth leaf") || !strings.Contains(out, "depth_report") {
			t.Errorf("%s: result = %q, want a refusal naming the depth leaf and depth_report", when, out)
		}
	}
	check(kids[0], "open leaf")
	if err := h.report(t, kids[0], "done"); err != nil {
		t.Fatalf("report: %v", err)
	}
	check(kids[0], "reported leaf")
	if len(closed) != 0 {
		t.Fatalf("closer called for %v; a leaf must not close its chat", closed)
	}

	if out := runCloseSession(t, tool, depthRoot); !strings.HasPrefix(out, "Closed this chat") {
		t.Errorf("root: result = %q, want it closed", out)
	}
	if len(closed) != 1 || closed[0] != depthRoot {
		t.Errorf("closer calls = %v, want only the root", closed)
	}
}
