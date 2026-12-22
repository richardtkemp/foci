package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// #3511: foci's Close under a running turn interrupts Claude Code, which
// ANSWERS the interrupt with a result (and its idle) before it exits. The
// tests above cover a CC that dies without a word; these cover the usual one.
// The lines are those CC 2.1.354 wrote to a live probe of that Close.
const (
	stubRunning  = `echo '{"type":"system","subtype":"session_state_changed","state":"running"}'; `
	stubIdle     = `echo '{"type":"system","subtype":"session_state_changed","state":"idle"}'; `
	stubPartial  = `echo '{"type":"assistant","message":{"id":"m1","role":"assistant","model":"stub-model","content":[{"type":"text","text":"Starting now."}]}}'; `
	stubAborted  = `echo '{"type":"result","subtype":"error_during_execution","is_error":true,"terminal_reason":"aborted_tools","stop_reason":"tool_use","num_turns":3}'; `
	stubQueued   = `echo '{"type":"assistant","message":{"id":"m2","role":"assistant","model":"stub-model","content":[{"type":"text","text":"TOUCHED"}]}}'; `
	stubFinished = `echo '{"type":"result","subtype":"success","is_error":false,"terminal_reason":"completed","stop_reason":"end_turn","result":"Starting now.","num_turns":1}'; `
)

// closeUnderAnsweringStub runs a turn on a stub CC that writes begin once it
// has the input and answer when the close's interrupt arrives, then exits at
// stdin EOF. The manager is closed, as a shutdown does, while the turn runs.
func closeUnderAnsweringStub(t *testing.T, begin, answer string) (*Agent, chan struct{}) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "running")
	a, _ := interruptedTurnAgent(t, stubInit+
		"while read -r line; do case \"$line\" in\n"+
		"*'\"type\":\"user\"'*) "+begin+": > '"+marker+"';;\n"+
		"*'\"subtype\":\"interrupt\"'*) "+answer+";;\n"+
		"esac; done\nexit 1\n")
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		for {
			if _, err := os.Stat(marker); err == nil {
				a.DelegatedManager.Close()
				return
			}
			select {
			case <-stop:
				return
			case <-time.After(10 * time.Millisecond):
			}
		}
	}()
	return a, closed
}

func TestDelegatedTurn_CloseAnsweredBeforeExitIsAnError(t *testing.T) {
	for _, tc := range []struct{ name, begin, answer string }{
		{"abort result", stubRunning + stubPartial, stubAborted + stubIdle},
		{"abort result, no state events", stubPartial, stubAborted},
		{"idle with no result", stubRunning + stubPartial, stubIdle},
		// CC runs a message it had queued after the interrupted ask, so the
		// last result before its idle is a success.
		{"abort result, then a queued message's success", stubRunning + stubPartial,
			stubAborted + stubQueued + stubFinished + stubIdle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := closeUnderAnsweringStub(t, tc.begin, tc.answer)
			err, buf := runInterruptedTurn(t, a)
			assertInterrupted(t, err, buf)
		})
	}
}

// A turn CC had finished when the close came is a finished turn: its result
// is read after foci began closing, but it is not the interrupt's answer.
func TestDelegatedTurn_FinishedAsCloseBeganIsASuccess(t *testing.T) {
	a, closed := closeUnderAnsweringStub(t, stubRunning+stubPartial, stubFinished+stubIdle)
	err, buf := runInterruptedTurn(t, a)
	if err != nil {
		t.Fatalf("HandleMessage = %v, want nil: CC finished the turn", err)
	}
	if !buf.Done() || buf.Err() != nil || !strings.Contains(buf.FinalText(), "Starting now.") {
		t.Fatalf("sink: done=%v err=%v text=%q, want the finished answer", buf.Done(), buf.Err(), buf.FinalText())
	}
	<-closed
}
