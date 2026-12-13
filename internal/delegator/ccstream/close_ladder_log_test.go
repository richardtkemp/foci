package ccstream

import (
	"bytes"
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// TestClose_LadderLogLevel is #3353: after foci interrupted the turn (a
// timed-out keepalive), CC stuck in an API retry loop ignores stdin close and
// SIGTERM. The SIGTERM and SIGKILL rungs are then an expected consequence of
// the cancel and log at INFO; without an interrupt they stay WARN. A new turn
// clears the mark.
//
// Not t.Parallel(): it mutates the package-global close waits and the
// process-global log output.
func TestClose_LadderLogLevel(t *testing.T) {
	prevG, prevT, prevK := closeGracefulWait, closeSigtermWait, closeSigkillWait
	closeGracefulWait = 50 * time.Millisecond
	closeSigtermWait = 50 * time.Millisecond
	closeSigkillWait = 2 * time.Second
	t.Cleanup(func() {
		closeGracefulWait = prevG
		closeSigtermWait = prevT
		closeSigkillWait = prevK
	})

	for _, tc := range []struct {
		name        string
		interrupt   bool
		turnAfter   bool // a new turn begins after the interrupt
		wantWarning bool
	}{
		{"interrupted turn: INFO", true, false, false},
		{"no interrupt: WARN", false, false, true},
		{"interrupt, then a new turn: WARN", true, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, warned := captureLogs(t)
			// A process that ignores SIGTERM, as CC in an API retry loop does.
			cmd := exec.Command("sh", "-c", `trap "" TERM; while :; do sleep 0.05; done`)
			if err := cmd.Start(); err != nil {
				t.Fatalf("start: %v", err)
			}
			waitCh := make(chan error, 1)
			go func() { waitCh <- cmd.Wait() }()
			t.Cleanup(func() { _ = cmd.Process.Kill() })
			time.Sleep(50 * time.Millisecond) // let sh install its trap

			var buf bytes.Buffer
			b := &Backend{
				writer: NewWriter(nopWriteCloser{&buf}),
				cmd:    cmd,
				waitCh: waitCh,
				done:   closedDone(),
				cancel: func() {},
			}
			if tc.interrupt {
				if err := b.Interrupt(context.Background()); err != nil {
					t.Fatalf("Interrupt: %v", err)
				}
			}
			if tc.turnAfter {
				b.turnMu.Lock()
				b.beginTurnLocked(nil)
				b.turnMu.Unlock()
			}
			_ = b.Close()

			ladder := linesWith(out, "did not exit after")
			if len(ladder) != 2 {
				t.Fatalf("ladder lines = %d, want 2 (SIGTERM and SIGKILL rungs):\n%s", len(ladder), out.String())
			}
			var ladderWarns []string
			for _, w := range warned() {
				if strings.Contains(w, "did not exit after") {
					ladderWarns = append(ladderWarns, w)
				}
			}
			if tc.wantWarning && len(ladderWarns) != 2 {
				t.Errorf("ladder WARNs = %v, want both rungs at WARN", ladderWarns)
			}
			if !tc.wantWarning && len(ladderWarns) != 0 {
				t.Errorf("ladder WARNs = %v, want none after an interrupted turn", ladderWarns)
			}
		})
	}
}
