package agent

import (
	"context"
	"testing"
	"time"

	"foci/internal/tools"
)

// TestRunInference_SpawnSendRunSkipsPendingHold is the #3399 repro: a parent's
// spawn_send to a spawn that ended its turn while its own background command
// runs resumes it with a system turn on its branch. Dick 2026-12-16: that turn
// "must run at once, not wait for that work (#2792 hold)". The backend refuses
// a pending-work system begin unless it carries PendingWorkExempt, exactly as
// ccstream's tryBegin does, and the work stays pending for the whole test.
// RED before #3399: the turn is refused and waits for the #2792 limit.
func TestRunInference_SpawnSendRunSkipsPendingHold(t *testing.T) {
	t.Parallel()
	be := &mockBackendDT{sessionFile: "/tmp/s.jsonl", refusePending: true}
	be.setAwaiting(true) // the spawn's background command runs throughout
	waits := 0
	be.waitForTurnFn = func(ctx context.Context) error {
		waits++
		select {
		case <-time.After(testGatePoll):
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// A limit no test waits out: a held turn fails at the ctx deadline below.
	a := &Agent{Model: "test-model", DelegatedManager: newMockDelegatedManager(t, be), pendingHoldMax: time.Hour}

	ctx, cancel := context.WithTimeout(tools.WithSpawnSendRun(context.Background()), 10*time.Second)
	defer cancel()
	ts := NewTurnState(ctx, "test/s", []string{"[message from your spawner] go on"}, nil)
	ts.Prompt = "[message from your spawner] go on"
	ts.StartedAt = time.Now()
	if err := (&DelegatedTransport{sharedTurnOps{agent: a}}).RunInference(ts); err != nil {
		t.Fatalf("RunInference: %v (held behind the spawn's pending background work)", err)
	}
	injects := be.InjectsRecorded()
	if waits != 0 || len(injects) != 1 {
		t.Fatalf("waits=%d begin attempts=%d, want 0 waits and 1 begin: a spawn_send run waits for no background work", waits, len(injects))
	}
	if !injects[0].PendingWorkExempt {
		t.Error("the spawn_send run's begin carried PendingWorkExempt=false")
	}
}

// TestRunInference_SpawnSendRunControl is the control: the same system turn
// without the spawn_send mark is still refused while the work is pending
// (#1068, #2792), so the test above can fail.
func TestRunInference_SpawnSendRunControl(t *testing.T) {
	t.Parallel()
	be := &mockBackendDT{sessionFile: "/tmp/s.jsonl", refusePending: true}
	be.setAwaiting(true)
	be.waitForTurnFn = func(ctx context.Context) error {
		be.setAwaiting(false) // the work ends after the first refusal
		return nil
	}
	a := &Agent{Model: "test-model", DelegatedManager: newMockDelegatedManager(t, be), pendingHoldMax: time.Hour}

	ts := NewTurnState(context.Background(), "test/s", []string{"go on"}, nil)
	ts.Prompt = "go on"
	ts.StartedAt = time.Now()
	if err := (&DelegatedTransport{sharedTurnOps{agent: a}}).RunInference(ts); err != nil {
		t.Fatalf("RunInference: %v", err)
	}
	injects := be.InjectsRecorded()
	if len(injects) != 2 || injects[0].PendingWorkExempt || injects[1].PendingWorkExempt {
		t.Fatalf("begin attempts = %d (want 2: refused for the pending work, then begun after it ended, neither exempt)", len(injects))
	}
}
