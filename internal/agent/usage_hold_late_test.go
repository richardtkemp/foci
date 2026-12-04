package agent

import (
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/session"
	"foci/internal/usagehold"
)

// #3360 (Dick 2026-12-04, Q29 "Wait, but notify"): input a usage hold held
// is delivered at the lift with a note telling the session it was sent while
// its account was on a usage hold and is late.

// peekLateNote reads the note left for sk without taking it.
func peekLateNote(a *Agent, sk string) string {
	v, _ := a.usageHold.lateNotes.Load(sk)
	s, _ := v.(string)
	return s
}

func lateHoldAgent(t *testing.T) *Agent {
	t.Helper()
	a, cancel := startedAgent(t)
	t.Cleanup(cancel)
	reg := usagehold.New()
	a.DelegatedManager = &DelegatedManager{BackendType: "claude-code"}
	putOnAccount(a, "", reg, nil)
	a.StartUsageHold()
	t.Cleanup(a.StopUsageHold)
	return a
}

// A spawn's message (async_notify) the hold parks runs at the lift with the
// late note set for its turn; one that was never held runs without it.
func TestUsageHold_LateNote_HeldInjection(t *testing.T) {
	a := lateHoldAgent(t)
	const sk = "test/s"
	var mu sync.Mutex
	notes := map[string]string{}
	run := func(name string) func() {
		return func() {
			mu.Lock()
			notes[name] = peekLateNote(a, sk)
			mu.Unlock()
		}
	}
	got := func(name string) (string, bool) {
		mu.Lock()
		defer mu.Unlock()
		n, ok := notes[name]
		return n, ok
	}

	a.Enqueue(Envelope{SessionKey: sk, Inject: &InjectMeta{Trigger: "async_notify", Run: run("before")}})
	if !waitFor(time.Second, func() bool { _, ok := got("before"); return ok }) {
		t.Fatal("an injection with no hold did not run")
	}
	if n, _ := got("before"); n != "" {
		t.Errorf("an injection the hold never held got the late note %q", n)
	}

	testAcct(a).ObserveUsage(weekly(0.98))
	a.Enqueue(Envelope{SessionKey: sk, Inject: &InjectMeta{Trigger: "async_notify", Run: run("held")}})
	if waitFor(300*time.Millisecond, func() bool { _, ok := got("held"); return ok }) {
		t.Fatal("the injection ran during the hold")
	}
	testAcct(a).ObserveUsage(weekly(0.50))
	if !waitFor(3*time.Second, func() bool { _, ok := got("held"); return ok }) {
		t.Fatal("the held injection did not run at the lift")
	}
	n, _ := got("held")
	for _, want := range []string{"[delivered late]", "usage hold", "The message below", "late."} {
		if !strings.Contains(n, want) {
			t.Errorf("late note = %q, want it to contain %q", n, want)
		}
	}
	if left := peekLateNote(a, sk); left != "" {
		t.Errorf("the note outlived its injection's run: %q", left)
	}
}

// Held user messages released at the lift run as one turn whose late note
// counts them.
func TestUsageHold_LateNote_HeldUserBatch(t *testing.T) {
	a := lateHoldAgent(t)
	const sk = "test/s"
	var mu sync.Mutex
	var seen []string
	a.SetTurnObserver(func(sk string, _ []Envelope) {
		mu.Lock()
		seen = append(seen, peekLateNote(a, sk))
		mu.Unlock()
	})
	d := &recordingDriver{}
	testAcct(a).ObserveUsage(weekly(0.98))
	a.Enqueue(Envelope{SessionKey: sk, Text: "M1", Driver: d})
	a.Enqueue(Envelope{SessionKey: sk, Text: "M2", Driver: d})
	parked := func() int {
		inb := a.lookupInbox(sk)
		if inb == nil {
			return 0
		}
		return inb.usageHeldLen()
	}
	if !waitFor(time.Second, func() bool { return parked() == 2 }) {
		t.Fatalf("parked = %d, want the two messages held", parked())
	}
	testAcct(a).ObserveUsage(weekly(0.50))
	if !waitFor(3*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return len(seen) == 1 }) {
		t.Fatal("the held messages did not run at the lift")
	}
	mu.Lock()
	n := seen[0]
	mu.Unlock()
	if !strings.Contains(n, "[delivered late]") || !strings.Contains(n, "The 2 messages below") {
		t.Errorf("late note = %q, want one naming the 2 held messages", n)
	}
}

// The note reaches the turn's prompt above the user text, once.
func TestComposeTurnText_LateNoteOnce(t *testing.T) {
	a := newTestAgent(t)
	const sk = "test/s"
	defer a.setLateNote(sk, "[delivered late] marker")()
	p := a.composeTurnText(t.Context(), sk, "", []string{"hello"}, nil)
	got := p.JoinPrompt()
	if i, j := strings.Index(got, "[delivered late] marker"), strings.Index(got, "hello"); i < 0 || j < i {
		t.Errorf("prompt = %q, want the late note above the text", got)
	}
	if again := a.composeTurnText(t.Context(), sk, "", []string{"next"}, nil).JoinPrompt(); strings.Contains(again, "delivered late") {
		t.Errorf("the next turn got the note too: %q", again)
	}
}

func TestFormatLateness(t *testing.T) {
	t.Parallel()
	for d, want := range map[time.Duration]string{
		10 * time.Second:              "under a minute",
		4 * time.Minute:               "4m",
		26*time.Hour + 19*time.Minute: "26h 19m",
		2 * time.Hour:                 "2h",
	} {
		if got := formatLateness(d); got != want {
			t.Errorf("formatLateness(%s) = %q, want %q", d, got, want)
		}
	}
}

// The time the hold first held an input is stored with it, so a copy
// restored after a restart (known only by its id) is still dated: Cam's
// messages of 3 Dec were restored at a restart and ran a day later.
func TestUsageHold_LateNote_HeldAtSurvivesRestart(t *testing.T) {
	idx, err := session.NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("NewSessionIndex: %v", err)
	}
	defer idx.Close()
	a, stop := heldStoreAgent(t, usagehold.New(), idx)
	defer stop()
	const sk = "test/c1"
	at := time.Date(2026, 12, 3, 13, 40, 49, 0, time.UTC)
	env := Envelope{SessionKey: sk, Inject: &InjectMeta{Trigger: "async_notify", Durable: &DurableInject{Kind: "session_chat", Text: "suite done"}}}
	env.usageHeldAt = at
	a.storeUsageHeld(&env)
	restored := Envelope{SessionKey: sk, Inject: env.Inject}
	restored.SetUsageHeldID(env.usageHeldID)
	if got := a.usageHeldSince(restored); !got.Equal(at) {
		t.Errorf("restored copy held since %v, want %v", got, at)
	}
	note := a.lateDeliveryNote(sk, at, 1, at.Add(26*time.Hour+19*time.Minute))
	if !strings.Contains(note, "26h 19m late") {
		t.Errorf("note = %q, want it to say 26h 19m late", note)
	}
	// A record stored before the hold held it (a user injection is stored
	// as it is queued, #3197) gets the time added when the hold parks it.
	uenv := Envelope{SessionKey: sk, Inject: &InjectMeta{Trigger: "ask_grader", UserInput: true, Durable: &DurableInject{Kind: "ask", Text: "answer"}}}
	a.storeUsageHeld(&uenv)
	uenv.usageHeldAt = at
	a.storeUsageHeld(&uenv)
	ucopy := Envelope{SessionKey: sk}
	ucopy.SetUsageHeldID(uenv.usageHeldID)
	if got := a.usageHeldSince(ucopy); !got.Equal(at) {
		t.Errorf("user injection held since %v, want the time added on park, %v", got, at)
	}
}
