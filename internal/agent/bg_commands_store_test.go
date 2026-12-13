package agent

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/session"
)

// bgTrackerMockDM is a mockBackendDM with a real SubagentTracker behind
// SetOnSubagentRunning, closed the way ccstream's finalizeExit closes it: the
// process is gone, so the tracker is cleared (#3347).
type bgTrackerMockDM struct {
	*mockBackendDM
	tracker delegator.SubagentTracker
}

func (m *bgTrackerMockDM) SetOnSubagentRunning(fn func([]delegator.RunningSubagent)) {
	m.tracker.OnRunning = fn
}

func (m *bgTrackerMockDM) Close() error {
	m.tracker.ClearAll()
	return m.mockBackendDM.Close()
}

type bgNoticeLog struct {
	mu      sync.Mutex
	notices map[string][]string
}

func (l *bgNoticeLog) got(sk string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.notices[sk]
}

func newBgManager(t *testing.T, idx *session.SessionIndex) (*DelegatedManager, *[]*bgTrackerMockDM, *bgNoticeLog) {
	t.Helper()
	var mocks []*bgTrackerMockDM
	mgr, _ := newTestManager(t, idx)
	mgr.NewBackend = func() (delegator.Delegator, error) {
		be := &bgTrackerMockDM{mockBackendDM: &mockBackendDM{running: true}}
		mocks = append(mocks, be)
		return be, nil
	}
	lg := &bgNoticeLog{notices: map[string][]string{}}
	mgr.BgKilledNotify = func(sk, text string) {
		lg.mu.Lock()
		lg.notices[sk] = append(lg.notices[sk], text)
		lg.mu.Unlock()
	}
	return mgr, &mocks, lg
}

const bgSK = "test-agent/c1"

func bgRecords(t *testing.T, idx *session.SessionIndex, sk string) []bgCommandRecord {
	t.Helper()
	m := &DelegatedManager{SessionIndex: idx, AgentID: "test-agent"}
	m.bgMu.Lock()
	defer m.bgMu.Unlock()
	return m.loadBgCommandsLocked(sk)
}

// The record follows the session's running background commands: a command is
// recorded when it starts and dropped when it ends; a subagent is not.
func TestBgCommands_RecordFollowsRunningCommands(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	mgr, mocks, _ := newBgManager(t, idx)
	if _, err := mgr.Get(context.Background(), bgSK); err != nil {
		t.Fatal(err)
	}
	tr := &(*mocks)[0].tracker
	tr.AddEntry(delegator.TrackedSubagent{ID: "toolu_cmd", Description: "poll loop", Kind: delegator.SubagentKindCommand, Command: "while true; do sleep 60; done"})
	tr.AddEntry(delegator.TrackedSubagent{ID: "toolu_agent", Description: "a subagent", Kind: delegator.SubagentKindAgent})

	recs := bgRecords(t, idx, bgSK)
	if len(recs) != 1 || recs[0].ID != "toolu_cmd" || recs[0].Description != "poll loop" || recs[0].Command == "" || recs[0].Started.IsZero() {
		t.Fatalf("record = %+v, want only the background command, with its command line and start", recs)
	}

	tr.Remove("toolu_cmd")
	if recs := bgRecords(t, idx, bgSK); len(recs) != 0 {
		t.Fatalf("record after the command ended = %+v, want none", recs)
	}
}

// A CC process that ends while foci keeps running (a /reset, an idle close)
// clears the record: no restart killed anything.
func TestBgCommands_ResetClearsRecord(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	mgr, mocks, _ := newBgManager(t, idx)
	if _, err := mgr.Get(context.Background(), bgSK); err != nil {
		t.Fatal(err)
	}
	(*mocks)[0].tracker.AddEntry(delegator.TrackedSubagent{ID: "c", Description: "watch", Kind: delegator.SubagentKindCommand})
	mgr.ResetSession(bgSK)
	if recs := bgRecords(t, idx, bgSK); len(recs) != 0 {
		t.Fatalf("record after a reset = %+v, want none", recs)
	}
}

// The shutdown freezes the record before it closes the backends, so the
// tracker's clear as each process exits leaves it for the next process.
func TestBgCommands_ShutdownKeepsRecord(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	mgr, mocks, _ := newBgManager(t, idx)
	if _, err := mgr.Get(context.Background(), bgSK); err != nil {
		t.Fatal(err)
	}
	(*mocks)[0].tracker.AddEntry(delegator.TrackedSubagent{ID: "c", Description: "watch", Kind: delegator.SubagentKindCommand})

	a := &Agent{AgentID: "test-agent", DelegatedManager: mgr}
	a.MarkTurnsCut()
	mgr.Close()

	if recs := bgRecords(t, idx, bgSK); len(recs) != 1 || recs[0].ID != "c" {
		t.Fatalf("record after shutdown = %+v, want the running command kept", recs)
	}
}

// After a restart each root session with a recorded command started under
// the last process gets one notice naming it, and the record is gone. A
// command this process started is not reported and stays recorded; another
// agent's session and a branch get no notice.
func TestRestoreKilledBgCommands(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	before := bgProcessStart.Add(-time.Hour)
	seed := &DelegatedManager{SessionIndex: idx, AgentID: "test-agent"}
	seed.bgMu.Lock()
	seed.saveBgCommandsLocked(bgSK, []bgCommandRecord{
		{ID: "old1", Description: "poll loop", Command: "while sleep 60; do check; done", Started: before},
		{ID: "old2", Started: before},
		{ID: "new", Description: "this process", Started: time.Now().Add(time.Minute)},
	})
	seed.saveBgCommandsLocked("other-agent/c1", []bgCommandRecord{{ID: "x", Started: before}})
	seed.saveBgCommandsLocked("test-agent/c1/b1709596800", []bgCommandRecord{{ID: "y", Started: before}})
	seed.bgMu.Unlock()

	mgr, _, lg := newBgManager(t, idx)
	mgr.RestoreKilledBgCommands()

	got := lg.got(bgSK)
	if len(got) != 1 {
		t.Fatalf("notices for %s = %q, want exactly one", bgSK, got)
	}
	for _, want := range []string{"killed the background commands", "poll loop", "while sleep 60; do check; done", "background command (started", "start it again"} {
		if !strings.Contains(got[0], want) {
			t.Errorf("notice lacks %q:\n%s", want, got[0])
		}
	}
	if strings.Contains(got[0], "this process") {
		t.Errorf("notice names a command this process started:\n%s", got[0])
	}
	if recs := bgRecords(t, idx, bgSK); len(recs) != 1 || recs[0].ID != "new" {
		t.Errorf("record after restore = %+v, want only this process's command", recs)
	}
	if n := lg.got("other-agent/c1"); len(n) != 0 {
		t.Errorf("another agent's session was told: %q", n)
	}
	if n := lg.got("test-agent/c1/b1709596800"); len(n) != 0 {
		t.Errorf("a branch was told: %q", n)
	}
	if recs := bgRecords(t, idx, "test-agent/c1/b1709596800"); len(recs) != 0 {
		t.Errorf("branch record after restore = %+v, want dropped", recs)
	}
	if recs := bgRecords(t, idx, "other-agent/c1"); len(recs) != 1 {
		t.Errorf("another agent's record = %+v, want it left for that agent", recs)
	}

	mgr.RestoreKilledBgCommands()
	if got := lg.got(bgSK); len(got) != 1 {
		t.Errorf("a second restore told the session again: %q", got)
	}
}

// A spawn's branch takes the notice into its resume turn (TakeUndelivered),
// after its undelivered inputs, and the record is gone.
func TestTakeUndelivered_CarriesKilledBgNotice(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	mgr, _, lg := newBgManager(t, idx)
	const branch = "test-agent/c1/b1709596800"
	mgr.upsertUndelivered(branch, delegator.PendingInput{ID: "a", Text: "first"})
	mgr.bgMu.Lock()
	mgr.saveBgCommandsLocked(branch, []bgCommandRecord{{ID: "c", Description: "build watch", Started: bgProcessStart.Add(-time.Minute)}})
	mgr.bgMu.Unlock()

	got := mgr.TakeUndelivered(branch)
	if len(got) != 2 || got[0] != "first" || !strings.Contains(got[1], "build watch") || !strings.Contains(got[1], "killed the background command ") {
		t.Fatalf("TakeUndelivered = %q, want the input then the killed-command notice", got)
	}
	if recs := bgRecords(t, idx, branch); len(recs) != 0 {
		t.Errorf("record after TakeUndelivered = %+v, want none", recs)
	}
	mgr.RestoreKilledBgCommands()
	if n := lg.got(branch); len(n) != 0 {
		t.Errorf("branch told again by the restore: %q", n)
	}
}

func TestBgCommands_RemapMovesRecord(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	mgr, mocks, _ := newBgManager(t, idx)
	if _, err := mgr.Get(context.Background(), bgSK); err != nil {
		t.Fatal(err)
	}
	(*mocks)[0].tracker.AddEntry(delegator.TrackedSubagent{ID: "c", Kind: delegator.SubagentKindCommand})
	const newKey = "test-agent/c1/b1709596800"
	mgr.RemapSession(bgSK, newKey)
	if recs := bgRecords(t, idx, bgSK); len(recs) != 0 {
		t.Errorf("old key record after remap = %+v, want none", recs)
	}
	if recs := bgRecords(t, idx, newKey); len(recs) != 1 || recs[0].ID != "c" {
		t.Errorf("new key record after remap = %+v, want the command", recs)
	}
}
