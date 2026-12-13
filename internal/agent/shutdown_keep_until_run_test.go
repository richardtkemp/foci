package agent

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"foci/internal/usagehold"
)

// #3343 (NUC, 2026-12-03 05:00:02): cron's `foci send --background` reached
// the gateway while a deploy was shutting it down. The send was answered 202
// "queued", the inbox declined to run it ("injection not run ... shutting
// down"), and the next process never ran it: the nightly wiki fold was lost.
// An async send keeps its stored form from enqueue until it runs, so the next
// process runs it.

// asyncSend is an async HTTP send as the gateway builds it
// (deliverBufferedQueued): a system injection with a stored form, kept until
// it runs.
func asyncSend(sk string, ran *atomic.Int32) Envelope {
	return Envelope{SessionKey: sk, Inject: &InjectMeta{
		Trigger:      "http",
		Durable:      &DurableInject{Kind: "http_async", Trigger: "http", Text: "FOLD", Args: map[string]string{"log_tag": "http"}},
		KeepUntilRun: true,
		Run:          func() { ran.Add(1) },
	}}
}

// restoreAsyncSend wires a's inject restore as the gateway does for an async
// send: rebuilt under its stored id. It records what it rebuilt.
func restoreAsyncSend(a *Agent, ran *atomic.Int32) func() []DurableInject {
	var mu sync.Mutex
	var rebuilt []DurableInject
	a.UsageHeldInjectRestore = func(sk string, d DurableInject, id string) {
		mu.Lock()
		rebuilt = append(rebuilt, d)
		mu.Unlock()
		env := asyncSend(sk, ran)
		env.Inject.Durable = &d
		env.SetUsageHeldID(id)
		a.Enqueue(env)
	}
	return func() []DurableInject {
		mu.Lock()
		defer mu.Unlock()
		return append([]DurableInject(nil), rebuilt...)
	}
}

// TestAsyncSendAcceptedDuringShutdownRunsAfterRestart: a send accepted after
// the drain began is not run by this process, stays stored, and the next
// process runs it once and clears the store.
func TestAsyncSendAcceptedDuringShutdownRunsAfterRestart(t *testing.T) {
	idx := restoreOnceIdx(t)
	reg := usagehold.New()
	const sk = "test/c1"

	a1, stop1 := heldStoreAgent(t, reg, idx)
	a1.BeginShutdown()
	var ran1 atomic.Int32
	if !a1.Enqueue(asyncSend(sk, &ran1)) {
		t.Fatal("the send was refused at enqueue")
	}
	if !waitFor(2*time.Second, func() bool { return !a1.InboxHasPendingInput(sk) }) {
		t.Fatal("the worker never took the send")
	}
	stop1()
	if ran1.Load() != 0 {
		t.Fatal("the send ran after the drain began")
	}
	if got := storedHeld(a1, sk); len(got) != 1 || got[0].Inject == nil || got[0].Inject.Text != "FOLD" {
		t.Fatalf("stored after the shutdown declined it = %+v, want the send (the next process could not run it)", got)
	}

	a2, stop2 := heldStoreAgent(t, reg, idx)
	defer stop2()
	var ran2 atomic.Int32
	rebuilt := restoreAsyncSend(a2, &ran2)
	a2.RestoreUsageHeld()
	if got := rebuilt(); len(got) != 1 || got[0].Kind != "http_async" || got[0].Text != "FOLD" {
		t.Fatalf("rebuilt = %+v, want the send", got)
	}
	if !waitFor(3*time.Second, func() bool { return ran2.Load() == 1 }) {
		t.Fatal("the restored send did not run")
	}
	if !waitFor(time.Second, func() bool { return len(storedHeld(a2, sk)) == 0 }) {
		t.Errorf("stored after it ran = %+v, want none", storedHeld(a2, sk))
	}
}

// TestAsyncSendRunNowLeavesNothingStored: a send that runs leaves no record,
// so the next restart does not run it again.
func TestAsyncSendRunNowLeavesNothingStored(t *testing.T) {
	idx := restoreOnceIdx(t)
	reg := usagehold.New()
	const sk = "test/c1"
	a, stop := heldStoreAgent(t, reg, idx)
	defer stop()
	var ran atomic.Int32
	a.Enqueue(asyncSend(sk, &ran))
	if !waitFor(2*time.Second, func() bool { return ran.Load() == 1 }) {
		t.Fatal("the send did not run")
	}
	if got := storedHeld(a, sk); len(got) != 0 {
		t.Errorf("stored after it ran = %+v, want none", got)
	}
}

// TestDurableInjectWithoutKeepUntilRunNotStoredAtEnqueue: a system injection
// with a stored form but no KeepUntilRun (a session_chat injection) is stored
// only when the usage hold parks it, as before #3343: a shutdown that
// declines it leaves nothing.
func TestDurableInjectWithoutKeepUntilRunNotStoredAtEnqueue(t *testing.T) {
	idx := restoreOnceIdx(t)
	reg := usagehold.New()
	const sk = "test/c1"
	a, stop := heldStoreAgent(t, reg, idx)
	a.BeginShutdown()
	var ran atomic.Int32
	env := asyncSend(sk, &ran)
	env.Inject.KeepUntilRun = false
	env.Inject.Durable.Kind = "session_chat"
	a.Enqueue(env)
	if !waitFor(2*time.Second, func() bool { return !a.InboxHasPendingInput(sk) }) {
		t.Fatal("the worker never took the injection")
	}
	stop()
	if got := storedHeld(a, sk); len(got) != 0 {
		t.Errorf("stored = %+v, want none (only KeepUntilRun stores at enqueue)", got)
	}
}
