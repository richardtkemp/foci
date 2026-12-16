package ccstream

import (
	"bytes"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"foci/internal/proctree"
)

// standInCC starts a process that, like CC with a background Bash call,
// has a shell running a loop of its own children below it: an sh running
// two sleeps. exitOnEOF makes it exit when its stdin closes (CC closed
// gracefully); otherwise it lives until signalled. It waits until the tree
// is there and returns the stand-in and the processes below it.
func standInCC(t *testing.T, exitOnEOF bool) (*Backend, []proctree.Proc) {
	t.Helper()
	tail := "exec sleep 3600"
	if exitOnEOF {
		tail = "exec cat >/dev/null"
	}
	cmd := exec.Command("/bin/sh", "-c", `/bin/sh -c '/bin/sleep 3601 & /bin/sleep 3602 & wait' & `+tail)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	var tree []proctree.Proc
	deadline := time.Now().Add(10 * time.Second)
	for {
		tree = proctree.Descendants(cmd.Process.Pid)
		if len(tree) >= 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stand-in's tree never formed: %v", proctree.Strings(tree))
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Cleanup(func() {
		for _, p := range tree {
			_ = syscall.Kill(p.PID, syscall.SIGKILL)
		}
		_ = cmd.Process.Kill()
	})
	var w = NewWriter(nopWriteCloser{&bytes.Buffer{}})
	if exitOnEOF {
		w = NewWriter(stdin)
	}
	b := &Backend{writer: w, cmd: cmd, waitCh: waitCh, done: closedDone(), cancel: func() {}}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()
	return b, tree
}

// running lists the procs of tree that still run (a zombie, which signal 0
// still reaches, counts as ended once its parent is gone).
func running(tree []proctree.Proc) []string {
	var out []string
	for _, p := range tree {
		deadline := time.Now().Add(3 * time.Second)
		for syscall.Kill(p.PID, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if syscall.Kill(p.PID, 0) == nil {
			out = append(out, p.String())
		}
	}
	return out
}

// #3401 (Cam, work Mac, 15 Dec): a stopped spawn's shell loop and its
// children outlived CC. Kill ends every process CC started, descendants
// included, and Ended names them. Fail-arm: without Kill's endTree the
// sh and its sleeps are reparented and run on.
func TestKill_EndsProcessTree(t *testing.T) {
	b, tree := standInCC(t, false)
	if err := b.Kill(); err != nil {
		t.Fatal(err)
	}
	if left := running(tree); len(left) > 0 {
		t.Fatalf("still running after Kill: %v", left)
	}
	ended := strings.Join(b.Ended(), "\n")
	for _, want := range []string{"sleep 3601", "sleep 3602"} {
		if !strings.Contains(ended, want) {
			t.Errorf("Ended() = %q, want it to name %q", b.Ended(), want)
		}
	}
}

// #3401 (NUC, 7 Dec): a gentle stop ends with EndAll: CC closes gracefully
// (stdin EOF), then every process it started ends. Fail-arm: EndAll as a
// plain Close leaves the tree running.
func TestEndAll_ClosesThenEndsProcessTree(t *testing.T) {
	b, tree := standInCC(t, true)
	if got := strings.Join(b.Processes(), "\n"); !strings.Contains(got, "sleep 3601") {
		t.Fatalf("Processes() = %q, want the background loop's sleeps", got)
	}
	start := time.Now()
	ended := b.EndAll()
	if took := time.Since(start); took >= closeGracefulWait {
		t.Errorf("EndAll took %s: the stand-in should have exited on stdin EOF", took)
	}
	if left := running(tree); len(left) > 0 {
		t.Fatalf("still running after EndAll: %v", left)
	}
	if len(ended) < 3 {
		t.Errorf("EndAll() = %q, want the sh and its two sleeps", ended)
	}
}

// A plain Close (an idle or finished session, not a stop) ends no process
// CC started: the ruling covers stopped spawns only.
func TestClose_LeavesProcessTree(t *testing.T) {
	b, tree := standInCC(t, true)
	_ = b.Close()
	for _, p := range tree {
		if syscall.Kill(p.PID, 0) != nil {
			t.Errorf("%s ended on a plain Close", p)
		}
	}
	if got := b.Ended(); len(got) != 0 {
		t.Errorf("Ended() after Close = %q, want nothing", got)
	}
}
