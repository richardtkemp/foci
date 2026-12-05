package ccstream

import (
	"bytes"
	"os/exec"
	"syscall"
	"testing"
	"time"
)

// #3303: Kill gives the process no grace. Closed gracefully, CC first runs
// a user message it had queued (tool calls included) before it exits on
// stdin EOF; Kill sends SIGTERM at once. The stand-in is a process that,
// like CC with queued work, does not exit on stdin EOF. Fail-arm: without
// the killing branch in closeInner the process lives through the whole
// closeGracefulWait, and is reaped only by its SIGTERM.
func TestKill_NoGraceWait(t *testing.T) {
	cmd := exec.Command("sleep", "3600")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	waitCh := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		waitCh <- cmd.Wait()
		close(exited)
	}()
	var buf bytes.Buffer
	b := &Backend{
		writer: NewWriter(nopWriteCloser{&buf}),
		cmd:    cmd,
		waitCh: waitCh,
		done:   closedDone(),
		cancel: func() {},
	}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()

	start := time.Now()
	go func() { _ = b.Kill() }()
	select {
	case <-exited:
	case <-time.After(closeGracefulWait + closeSigtermWait + 10*time.Second): // hang-guard
		t.Fatal("process never exited after Kill")
	}
	if took := time.Since(start); took >= closeGracefulWait {
		t.Errorf("process exited after %s, want before closeGracefulWait (%s): Kill must not wait for a graceful exit", took, closeGracefulWait)
	}
	if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Errorf("process state = %v, want ended by SIGTERM", cmd.ProcessState)
	}
}
