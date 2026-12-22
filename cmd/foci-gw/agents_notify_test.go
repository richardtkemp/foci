package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/delegator"
	"foci/internal/log"
	"foci/internal/memory"
	"foci/internal/platform"
	"foci/internal/turnevent"
)

// TestLogInjectionErrorSeverity is the regression test for #1442: an inject
// failing because the backend's transport closed concurrently with the write
// (delegator.ErrBackendClosed, e.g. ccstream's writer racing its own
// teardown) is transient and self-healing — DelegatedManager respawns the
// backend on the very next Get — and must log at WARN so it stops tripping
// the novel-ERROR health check. A genuine failure (any other error) must
// still log at ERROR — this is log-severity hygiene, not a "never alert"
// suppression.
//
// Red without the fix: before wrapping errWriterClosed in
// delegator.ErrBackendClosed and adding the errors.Is branch in
// logInjectionError, both cases logged at ERROR and this test's first
// assertion failed.
func TestLogInjectionErrorSeverity(t *testing.T) {
	t.Parallel()
	logs := captureLog(t, log.WARN)
	session := "test/" + runToken("severity")

	closedErr := fmt.Errorf("ccstream: send user message: %w", delegator.ErrBackendClosed)
	logInjectionError("async_notify", closedErr, "error for session %s", session)

	genuineErr := errors.New("boom")
	logInjectionError("async_notify", genuineErr, "error for session %s", session)

	entries := logs.Lines("session " + session)
	if len(entries) != 2 {
		t.Fatalf("got %d WARN/ERROR lines for this run %v, want 2", len(entries), entries)
	}
	if entries[0].Level != log.WARN {
		t.Errorf("backend-closed error logged at %v, want WARN (self-healing race, not a real failure)", entries[0].Level)
	}
	if entries[1].Level != log.ERROR {
		t.Errorf("genuine error logged at %v, want ERROR", entries[1].Level)
	}
}

// TestLogInjectionErrorInterruptedIsWarn is the regression test for #3415: an
// injected turn whose backend ended under it (delegator.ErrTurnInterrupted,
// e.g. ccstream's "Session closed while turn was in flight" when a session
// bounces) usually has its input handed back and redelivered, and the log
// site cannot tell whether it will be. Dick 2026-12-19 ruled it logs at
// WARN, not ERROR, so it stops tripping the daily health check.
func TestLogInjectionErrorInterruptedIsWarn(t *testing.T) {
	t.Parallel()
	logs := captureLog(t, log.WARN)
	session := "test/" + runToken("interrupted")

	interrupted := delegator.TurnInterrupted("Session closed while turn was in flight")
	logInjectionError("async_notify", interrupted, "error for session %s", session)

	// A wrapped interrupted error (as a caller might add context) is the same case.
	wrapped := fmt.Errorf("turn: %w", interrupted)
	logInjectionError("async_notify", wrapped, "error for session %s", session)

	entries := logs.Lines("session " + session)
	if len(entries) != 2 {
		t.Fatalf("got %d WARN/ERROR lines for this run %v, want 2", len(entries), entries)
	}
	for i, e := range entries {
		if e.Level != log.WARN {
			t.Errorf("entry %d: interrupted turn logged at %v, want WARN", i, e.Level)
		}
	}
}

// stubConnMgr implements platform.ConnectionManager for tests.
// Set agentID and sessionKey to make AllForAgent return a stub connection.
type stubConnMgr struct {
	agentID    string
	sessionKey string
}

func (s stubConnMgr) Primary(string) platform.Connection { return nil }
func (s stubConnMgr) AllForAgent(agentID string) []platform.Connection {
	if s.agentID != "" && agentID == s.agentID && s.sessionKey != "" {
		return []platform.Connection{&stubConn{sessionKey: s.sessionKey}}
	}
	return nil
}
func (s stubConnMgr) ForSession(string) platform.Connection                  { return nil }
func (s stubConnMgr) ForSessionOrPrimary(string, string) platform.Connection { return nil }
func (s stubConnMgr) AcquireFacet(string) (platform.Connection, bool)        { return nil, false }
func (s stubConnMgr) HasFacet(string) bool                                   { return false }
func (s stubConnMgr) StartAll(context.Context)                               {}
func (s stubConnMgr) Wait()                                                  {}

// stubConn is a minimal Connection that returns a fixed session key.
type stubConn struct{ sessionKey string }

func (c *stubConn) SessionKey() string                              { return c.sessionKey }
func (c *stubConn) PlatformName() string                            { return "test" }
func (c *stubConn) DefaultSessionKey() string                       { return c.sessionKey }
func (c *stubConn) SessionKeyForChat(int64) string                  { return c.sessionKey }
func (c *stubConn) SetSessionKey(string)                            {}
func (c *stubConn) SetSessionKeyDirect(string)                      {}
func (c *stubConn) SetChatID(int64)                                 {}
func (c *stubConn) ChatID() int64                                   { return 0 }
func (c *stubConn) Username() string                                { return "test" }
func (c *stubConn) SendText(string) error                           { return nil }
func (c *stubConn) SendDocument(string, string) error               { return nil }
func (c *stubConn) SendVoice(string) error                          { return nil }
func (c *stubConn) SendVideo(string, string) error                  { return nil }
func (c *stubConn) SendPhoto(string, string) error                  { return nil }
func (c *stubConn) SendAudio(string, string) error                  { return nil }
func (c *stubConn) SendAnimation(string, string) error              { return nil }
func (c *stubConn) SendVoiceData([]byte) error                      { return nil }
func (c *stubConn) SendTextToChat(int64, string) error              { return nil }
func (c *stubConn) SendDocumentToChat(int64, string, string) error  { return nil }
func (c *stubConn) SendVoiceToChat(int64, string) error             { return nil }
func (c *stubConn) SendVideoToChat(int64, string, string) error     { return nil }
func (c *stubConn) SendPhotoToChat(int64, string, string) error     { return nil }
func (c *stubConn) SendAudioToChat(int64, string, string) error     { return nil }
func (c *stubConn) SendAnimationToChat(int64, string, string) error { return nil }
func (c *stubConn) SendVoiceDataToChat(int64, []byte) error         { return nil }
func (c *stubConn) SendInjectedMessage(string, string) error        { return nil }
func (c *stubConn) SendToSession(string, string) error              { return nil }
func (c *stubConn) SendNotification(string)                         {}
func (c *stubConn) SendNotificationDirect(string) string            { return "" }
func (c *stubConn) SetTyping(bool)                                  {}

func TestNewSessionNotifyFnParsesSlashKeys(t *testing.T) {
	// The resolver must receive the correct agent ID extracted from
	// slash-separated session keys like "clutch/c5970082313".
	// Before the fix, colon-splitting failed on this format.
	t.Parallel()

	var mu sync.Mutex
	var resolvedAgentID string
	resolverCalled := make(chan struct{}, 1)

	resolver := func(agentID string) *agentInstance {
		mu.Lock()
		resolvedAgentID = agentID
		mu.Unlock()
		resolverCalled <- struct{}{}
		return nil // stop processing
	}

	fn := newSessionNotifyFn(resolver, context.Background(), stubConnMgr{}, "session_notify", nil)
	fn("clutch/c5970082313", "test message", nil)

	select {
	case <-resolverCalled:
		mu.Lock()
		got := resolvedAgentID
		mu.Unlock()
		if got != "clutch" {
			t.Errorf("agent ID = %q, want %q", got, "clutch")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("resolver was not called — session key parsing likely failed")
	}
}

func TestNewSessionNotifyFnParsesBranchKeys(t *testing.T) {
	// Branch keys have a child segment; agent ID is the first segment.
	t.Parallel()

	var mu sync.Mutex
	var resolvedAgentID string
	resolverCalled := make(chan struct{}, 1)

	resolver := func(agentID string) *agentInstance {
		mu.Lock()
		resolvedAgentID = agentID
		mu.Unlock()
		resolverCalled <- struct{}{}
		return nil
	}

	fn := newSessionNotifyFn(resolver, context.Background(), stubConnMgr{}, "session_notify", nil)
	fn("fotini/c8792716180/b1741826300", "branch message", nil)

	select {
	case <-resolverCalled:
		mu.Lock()
		got := resolvedAgentID
		mu.Unlock()
		if got != "fotini" {
			t.Errorf("agent ID = %q, want %q", got, "fotini")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("resolver was not called — branch key parsing failed")
	}
}

func TestNewSessionNotifyFnRejectsGarbage(t *testing.T) {
	// Invalid keys should not call the resolver.
	t.Parallel()

	resolverCalled := make(chan struct{}, 1)
	resolver := func(agentID string) *agentInstance {
		resolverCalled <- struct{}{}
		return nil
	}

	fn := newSessionNotifyFn(resolver, context.Background(), stubConnMgr{}, "session_notify", nil)
	fn("not-a-valid-key", "bad message", nil)

	select {
	case <-resolverCalled:
		t.Fatal("resolver should not be called for an invalid session key")
	case <-time.After(200 * time.Millisecond):
		// Expected: resolver not called, error logged
	}
}

func TestNewSessionNotifyFnParsesIndependentKeys(t *testing.T) {
	// Independent session keys use 'i' type prefix.
	t.Parallel()

	var mu sync.Mutex
	var resolvedAgentID string
	resolverCalled := make(chan struct{}, 1)

	resolver := func(agentID string) *agentInstance {
		mu.Lock()
		resolvedAgentID = agentID
		mu.Unlock()
		resolverCalled <- struct{}{}
		return nil
	}

	fn := newSessionNotifyFn(resolver, context.Background(), stubConnMgr{}, "session_notify", nil)
	fn("myagent/i1709596800", "independent message", nil)

	select {
	case <-resolverCalled:
		mu.Lock()
		got := resolvedAgentID
		mu.Unlock()
		if got != "myagent" {
			t.Errorf("agent ID = %q, want %q", got, "myagent")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("resolver was not called")
	}
}

// TestNewAsyncNotifier_CrossAgentTarget_UsesResolver verifies that when the
// async notifier handles a session key owned by a different agent, it
// resolves the target's Agent via agentResolverFn rather than dispatching
// on the caller's Agent. This is the regression test for the cross-agent
// send_to_session bug: the caller's Agent has the wrong workdir / backend
// for the target's session, and dispatching there silently leaks a
// cross-workdir cc_resume_id that wedges the target's next turn.
func TestNewAsyncNotifier_CrossAgentTarget_UsesResolver(t *testing.T) {
	t.Parallel()

	resolverCalls := make(chan string, 4)
	resolver := func(aid string) *agentInstance {
		resolverCalls <- aid
		// Return nil so the notifier short-circuits with "unknown target
		// agent" — keeps the test from needing a fully-wired Agent.
		return nil
	}

	notifier := newAsyncNotifier(
		func() *agent.Agent { return nil }, // caller agent — unused on cross-agent path
		"caller",                           // caller's agentID
		resolver,
		context.Background(),
		stubConnMgr{},
		nil, // no chit deliverer — these tests drive no app frames
	)
	// reply_to=caller path: targetSession owned by "target", replyToSession owned by "caller".
	notifier.InjectToAgent("target/c42", "msg", "caller/c1", "test")

	select {
	case got := <-resolverCalls:
		if got != "target" {
			t.Errorf("resolver called with %q, want %q", got, "target")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("resolver was not called — cross-agent target was dispatched on the caller's Agent (bug regression)")
	}
}

// TestNewAsyncNotifier_SameAgentTarget_SkipsResolver verifies the same-agent
// fast path: when the target session belongs to the caller's agent, the
// resolver should NOT be consulted (it's a same-process dispatch, getAgent()
// already returns the right Agent).
func TestNewAsyncNotifier_SameAgentTarget_SkipsResolver(t *testing.T) {
	t.Parallel()

	resolverCalls := make(chan string, 4)
	resolver := func(aid string) *agentInstance {
		resolverCalls <- aid
		return nil
	}

	notifier := newAsyncNotifier(
		func() *agent.Agent { return nil },
		"caller",
		resolver,
		context.Background(),
		stubConnMgr{},
		nil, // no chit deliverer — these tests drive no app frames
	)
	// Same-agent target — resolver path should not fire.
	notifier.InjectToAgent("caller/c1", "msg", "caller/c2", "test")

	select {
	case got := <-resolverCalls:
		t.Errorf("resolver should not be called for same-agent target; got call with %q", got)
	case <-time.After(200 * time.Millisecond):
		// Expected: resolver not called.
	}
}

func TestBuildWakeSchedulerNilStore(t *testing.T) {
	// Without a reminderStore the scheduler is disabled — buildWakeScheduler
	// must return nil so callers can detect "reminders unsupported" and skip
	// remind-tool registration.
	t.Parallel()
	fn, cancelFn := buildWakeScheduler(func() *agent.Agent { return nil }, nil, "test", context.Background(), stubConnMgr{})
	if fn != nil {
		t.Errorf("buildWakeScheduler with nil store = non-nil, want nil")
	}
	if cancelFn != nil {
		t.Errorf("cancel fn with nil store = non-nil, want nil")
	}
}

func TestWakeCancelStopsTimerAndDismissesRow(t *testing.T) {
	// #1648: a scheduled wake lives in an in-process timer, so the cancel path
	// has to reach that timer — not just the DB row. Verifies the returned
	// cancel fn reports success, and that cancelling drives the goroutine's
	// Done branch which dismisses the stored row (so a later restart cannot
	// resurrect a wake the user cancelled).
	t.Parallel()
	rs, err := memory.NewReminderStore(filepath.Join(t.TempDir(), "reminders.db"))
	if err != nil {
		t.Fatalf("NewReminderStore: %v", err)
	}
	t.Cleanup(func() { rs.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fn, cancelFn := buildWakeScheduler(func() *agent.Agent { return &agent.Agent{} }, rs, "test", ctx, stubConnMgr{})
	if fn == nil || cancelFn == nil {
		t.Fatal("buildWakeScheduler returned nil fns despite valid store")
	}

	id, err := rs.AddWake("test", "test/main", "cancel me", "24h", time.Now().Add(24*time.Hour))
	if err != nil {
		t.Fatalf("AddWake: %v", err)
	}
	// Far enough out that it cannot fire on its own during the test.
	if err := fn(id, 24*time.Hour, "cancel me", "test/main"); err != nil {
		t.Fatalf("schedule: %v", err)
	}
	if pending, _ := rs.PendingWakes("test"); len(pending) != 1 {
		t.Fatalf("premise failed: %d pending rows before cancel, want 1", len(pending))
	}

	if !cancelFn(id) {
		t.Fatal("cancelFn returned false for a live wake")
	}

	// A second cancel finds no timer, straight away: cancelling claims the
	// map entry synchronously, so no wait on the wake goroutine is involved
	// (#2036 — this used to be checked after the row poll below, and flaked
	// when the goroutine had dismissed the row but not yet removed the entry).
	if cancelFn(id) {
		t.Error("second cancelFn returned true, want false (timer already removed)")
	}

	waitWakeRowsDismissed(t, rs, "test")
}

// TestWakeNoSessionReleasesTimer covers the fire path that finds no session to
// deliver to (#2036): it dismisses the row, and must also drop its map entry —
// otherwise the wake reads as live forever and a later cancel reports success
// for a timer that no longer exists.
func TestWakeNoSessionReleasesTimer(t *testing.T) {
	t.Parallel()
	rs, err := memory.NewReminderStore(filepath.Join(t.TempDir(), "reminders.db"))
	if err != nil {
		t.Fatalf("NewReminderStore: %v", err)
	}
	t.Cleanup(func() { rs.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// A nil agent resolves no session, so the wake takes the no-session path.
	fn, cancelFn := buildWakeScheduler(func() *agent.Agent { return nil }, rs, "test", ctx, stubConnMgr{})

	id, err := rs.AddWake("test", "", "nowhere to go", "1s", time.Now().Add(time.Second))
	if err != nil {
		t.Fatalf("AddWake: %v", err)
	}
	if err := fn(id, 0, "nowhere to go", ""); err != nil {
		t.Fatalf("schedule: %v", err)
	}

	waitWakeRowsDismissed(t, rs, "test")

	if cancelFn(id) {
		t.Error("cancelFn returned true for a wake that already fired and was dismissed")
	}
}

// waitWakeRowsDismissed blocks until agentID has no pending wake rows. The row
// is dismissed on the wake goroutine, so there is no event to wait on; the
// deadline is a hang guard only.
func waitWakeRowsDismissed(t *testing.T, rs *memory.ReminderStore, agentID string) {
	t.Helper()
	const hangGuard = 10 * time.Second
	deadline := time.Now().Add(hangGuard)
	for {
		pending, err := rs.PendingWakes(agentID)
		if err != nil {
			t.Fatalf("PendingWakes: %v", err)
		}
		if len(pending) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d wake row(s) still pending after %v, want dismissed", len(pending), hangGuard)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWakeCancelUnknownID(t *testing.T) {
	// Verifies cancelling an id that was never scheduled reports false rather
	// than panicking on a missing map entry.
	t.Parallel()
	rs, err := memory.NewReminderStore(filepath.Join(t.TempDir(), "reminders.db"))
	if err != nil {
		t.Fatalf("NewReminderStore: %v", err)
	}
	t.Cleanup(func() { rs.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, cancelFn := buildWakeScheduler(func() *agent.Agent { return &agent.Agent{} }, rs, "test", ctx, stubConnMgr{})
	if cancelFn(4242) {
		t.Error("cancelFn(unknown) = true, want false")
	}
}

func TestBuildWakeSchedulerReturnsCallback(t *testing.T) {
	// With a real reminderStore, buildWakeScheduler returns a callable
	// schedule function. The function must accept a wake without error so
	// tools.NewRemindTool can use it from any transport (API or delegated).
	t.Parallel()
	rs, err := memory.NewReminderStore(filepath.Join(t.TempDir(), "reminders.db"))
	if err != nil {
		t.Fatalf("NewReminderStore: %v", err)
	}
	t.Cleanup(func() { rs.Close() })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fn, _ := buildWakeScheduler(func() *agent.Agent { return &agent.Agent{} }, rs, "test", ctx, stubConnMgr{})
	if fn == nil {
		t.Fatal("buildWakeScheduler with valid store = nil, want non-nil")
	}
	// Schedule a wake far in the future so it never fires during the test.
	if err := fn(1, 24*time.Hour, "noop", ""); err != nil {
		t.Errorf("schedule fn returned error: %v", err)
	}
}

func TestBuildWakeSchedulerRestoresPending(t *testing.T) {
	// On agent startup, restorePendingWakes must restore any pending wakes
	// previously stored in the DB so reminders survive restarts. We pre-seed
	// the store with one due wake and verify the restore runs without panic
	// and without consuming the row (it runs synchronously).
	t.Parallel()
	rs, err := memory.NewReminderStore(filepath.Join(t.TempDir(), "reminders.db"))
	if err != nil {
		t.Fatalf("NewReminderStore: %v", err)
	}
	t.Cleanup(func() { rs.Close() })

	if _, err := rs.AddWake("test", "test/main", "morning routine", "24h", time.Now().Add(24*time.Hour)); err != nil {
		t.Fatalf("seed AddWake: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fn, _ := buildWakeScheduler(func() *agent.Agent { return &agent.Agent{} }, rs, "test", ctx, stubConnMgr{})
	if fn == nil {
		t.Fatal("buildWakeScheduler returned nil despite valid store")
	}
	restorePendingWakes(rs, "test", fn)

	pending, err := rs.PendingWakes("test")
	if err != nil {
		t.Fatalf("PendingWakes: %v", err)
	}
	if len(pending) != 1 {
		t.Errorf("PendingWakes returned %d rows, want 1 (restoration should not consume DB rows)", len(pending))
	}
}

// TestTurnSinkForConn_AppGetsDriverSink is the regression test for #1115: a
// turn injected into an app session (proactive error/warning dispatch, wakes,
// send_to_session) showed no status on Android. The app's SetTyping is a
// deliberate no-op because activity is owned by its per-turn appSink, so an
// injected turn rendered through a SessionSink delivered text but never sent an
// Activity frame. turnSinkForConn must hand an agent.Driver connection's own
// turn sink the turn's events, not a SessionSink around the connection.
func TestTurnSinkForConn_AppGetsDriverSink(t *testing.T) {
	t.Parallel()
	sessionKey, _ := initTestConvo(t)
	inner := turnevent.NewBufferSink()
	conn := &driverConn{stubConn: &stubConn{sessionKey: sessionKey}, inner: inner}

	sink, cleanup := turnSinkForConn(&agent.Agent{}, conn, sessionKey, "proactive_warning")
	if cleanup != nil {
		defer cleanup()
	}
	sink.Emit(context.Background(), turnevent.TurnStart{})
	sink.Emit(context.Background(), turnevent.TurnComplete{FinalText: "done"})

	if !inner.Done() || inner.FinalText() != "done" {
		t.Fatalf("driver sink saw no TurnComplete (done=%v text=%q): the injected turn bypassed the app's own sink, so no Activity frames reach the app (#1115)", inner.Done(), inner.FinalText())
	}
}

// TestNewAsyncNotifier_DeliverThenReportsShutdownRefusal: InjectToAgentThen
// reports a result the draining inbox refused as not taken, so a spawn keeps
// its persisted result for the next process (#2589).
func TestNewAsyncNotifier_DeliverThenReportsShutdownRefusal(t *testing.T) {
	t.Parallel()
	ag := &agent.Agent{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ag.StartInbox(ctx)
	ag.BeginShutdown()

	notifier := newAsyncNotifier(func() *agent.Agent { return ag }, "test", nil, ctx, stubConnMgr{}, nil)
	done := make(chan bool, 2)
	notifier.InjectToAgentThen("test/main", "[SPAWN RESULT] x", "async_notify", func(delivered bool) { done <- delivered })

	select {
	case delivered := <-done:
		if delivered {
			t.Fatal("a result refused by the shutdown drain was reported delivered")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no delivery report for a refused result")
	}
	select {
	case again := <-done:
		t.Fatalf("delivery reported twice (second: %v)", again)
	case <-time.After(100 * time.Millisecond):
	}
}
