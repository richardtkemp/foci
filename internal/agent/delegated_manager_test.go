package agent

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/session"
	"foci/internal/tools"
)

// ---------------------------------------------------------------------------
// mockBackendDM implements delegator.Delegator for DelegatedManager tests.
// Every method is a no-op or records calls unless overridden via function
// fields. This keeps tests focused on the manager logic, not the backend.
// ---------------------------------------------------------------------------
type mockBackendDM struct {
	mu sync.Mutex

	started     bool
	closed      bool
	interrupted bool
	startErr    error
	startOpts   delegator.StartOptions

	permPromptFunc   delegator.PermissionPromptFunc
	questionFunc     delegator.PermissionPromptFunc // captured by SetQuestionPromptFunc (#2275)
	onPermCleared    func()
	cancelListeners  map[string][]func(reason string)
	onSessionReady   func(string)
	typingFunc       func(bool)
	onSubagentStatus func(string)
	sessionID        string
	sessionFilePath  string
	waitReadyErr     error
	waitReadyDelay   time.Duration
	turnInFlight     bool
	running          bool
	waitForTurnErr   error
	waitForTurnBlock chan struct{} // if non-nil, WaitForTurn blocks until closed
	sendToPaneFn     func(context.Context, string, *mockHandler) (*delegator.TurnResult, error)
	sessionEvents    *delegator.SessionEvents
	sendCommandFn    func(context.Context, string) error
	closeFn          func() error
	subagents        []delegator.RunningSubagent // RunningSubagents (#3149)
	awaitingAuto     bool                        // AwaitingAutonomousRun (#3149)
}

func (m *mockBackendDM) Start(_ context.Context, opts delegator.StartOptions) error {
	m.mu.Lock()
	if m.startErr != nil {
		m.mu.Unlock()
		return m.startErr
	}
	m.started = true
	m.startOpts = opts
	ready, id := m.onSessionReady, m.sessionID
	m.mu.Unlock()
	// Report the session ID before Start returns, as codex and opencode do.
	// ccstream reports it from its reader, which handles the init before the
	// turn's events and which Close waits for: no backend reports it from a
	// goroutine that nothing orders with the turn (#3513). Without m.mu,
	// because the manager takes its own lock in the callback and calls
	// SessionID while holding it.
	if ready != nil && id != "" {
		ready(id)
	}
	return nil
}

func (m *mockBackendDM) SendToPane(ctx context.Context, text string, handler *mockHandler) (*delegator.TurnResult, error) {
	if m.sendToPaneFn != nil {
		return m.sendToPaneFn(ctx, text, handler)
	}
	// Default: immediately complete the turn via handler.
	result := &delegator.TurnResult{Text: "ok"}
	if handler != nil && handler.OnTurnComplete != nil {
		handler.OnTurnComplete(result)
	}
	return result, nil
}

func (m *mockBackendDM) WaitForTurn(ctx context.Context) error {
	if m.waitForTurnBlock != nil {
		select {
		case <-m.waitForTurnBlock:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return m.waitForTurnErr
}

func (m *mockBackendDM) IsTurnInFlight() bool { return m.turnInFlight }

func (m *mockBackendDM) CheckReady(_ context.Context) (bool, error) { return true, nil }
func (m *mockBackendDM) StatusDetail() string                       { return "" }

func (m *mockBackendDM) SendCommand(ctx context.Context, cmd string) error {
	if m.sendCommandFn != nil {
		return m.sendCommandFn(ctx, cmd)
	}
	return nil
}

// Inject delegates to the existing SendToPane / SendCommand mocks based on
// inj.Source so existing tests don't need rewriting. Routing mirrors
// production's Inject: SourceUser routes to SendToPane at idle (begin
// turn) or SendCommand mid-turn (follow-up); slash commands route to
// SendCommand directly.
//
// Production callers (turn_delegated.go) pass inj.Turn (TurnEvents) for
// bookkeeping and install delivery via AttachSessionEvents; we recombine the
// two into a mockHandler for the SendToPane test seam so the existing test
// surface (which invokes handler.OnTurnComplete) keeps working without churn.
func (m *mockBackendDM) ImmediateInject(ctx context.Context, inj delegator.Inject) error {
	m.mu.Lock()
	se := m.sessionEvents
	m.mu.Unlock()
	handler := &mockHandler{}
	if inj.Turn != nil {
		if handler.OnTurnComplete == nil {
			handler.OnTurnComplete = inj.Turn.OnTurnComplete
		}
		if handler.PostToolNudgeFunc == nil {
			handler.PostToolNudgeFunc = inj.Turn.PostToolNudgeFunc
		}
		if handler.PreAnswerNudgeFunc == nil {
			handler.PreAnswerNudgeFunc = inj.Turn.PreAnswerNudgeFunc
		}
	}
	if se != nil {
		if handler.OnText == nil {
			handler.OnText = se.OnText
		}
		if handler.OnTextDelta == nil {
			handler.OnTextDelta = se.OnTextDelta
		}
		if handler.OnThinkingDelta == nil {
			handler.OnThinkingDelta = se.OnThinkingDelta
		}
		if handler.OnToolStart == nil {
			handler.OnToolStart = se.OnToolStart
		}
		if handler.OnToolEnd == nil {
			handler.OnToolEnd = se.OnToolEnd
		}
	}
	switch inj.Source {
	case delegator.SourceUser, delegator.SourceSteer:
		if !m.IsTurnInFlight() {
			_, err := m.SendToPane(ctx, inj.Text, handler)
			return err
		}
		return m.SendCommand(ctx, inj.Text)
	case delegator.SourceSystem:
		// Mirrors production: system input never folds into an in-flight
		// turn — reject so the caller waits and retries.
		if m.IsTurnInFlight() {
			return delegator.ErrTurnInFlight
		}
		_, err := m.SendToPane(ctx, inj.Text, handler)
		return err
	case delegator.SourceCompact, delegator.SourcePass:
		return m.SendCommand(ctx, inj.Text)
	}
	return nil
}

func (m *mockBackendDM) IsRunning() bool { return m.running }

func (m *mockBackendDM) SetPermissionPromptFunc(fn delegator.PermissionPromptFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.permPromptFunc = fn
}

// SetQuestionPromptFunc makes the mock a delegator.QuestionPromptSetter, so
// the manager's question wiring (setBackendCallbacks) can be observed (#2275).
func (m *mockBackendDM) SetQuestionPromptFunc(fn delegator.PermissionPromptFunc) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.questionFunc = fn
}

func (m *mockBackendDM) SetOnPromptsCleared(fn func()) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onPermCleared = fn
}

func (m *mockBackendDM) RegisterPromptCancelListener(requestID string, fn func(reason string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cancelListeners == nil {
		m.cancelListeners = make(map[string][]func(reason string))
	}
	m.cancelListeners[requestID] = append(m.cancelListeners[requestID], fn)
}

func (m *mockBackendDM) SetOnSessionReady(fn func(string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onSessionReady = fn
}

func (m *mockBackendDM) SetTypingFunc(fn func(bool)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.typingFunc = fn
}

// SetOnSubagentStatus, SetOnSubagentRunning and RunningSubagents make the mock
// a delegator.SubagentReporter, which the manager wires via As; providing them
// lets the routing test observe the wiring.
func (m *mockBackendDM) SetOnSubagentStatus(fn func(detail string)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onSubagentStatus = fn
}

func (m *mockBackendDM) SetOnSubagentRunning(func([]delegator.RunningSubagent)) {}

func (m *mockBackendDM) RunningSubagents() []delegator.RunningSubagent {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.subagents
}

func (m *mockBackendDM) AwaitingAutonomousRun() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.awaitingAuto
}

func (m *mockBackendDM) AttachSessionEvents(events *delegator.SessionEvents) {
	m.mu.Lock()
	m.sessionEvents = events
	m.mu.Unlock()
}

func (m *mockBackendDM) Interrupt(_ context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.interrupted = true
	return nil
}

func (m *mockBackendDM) SessionID() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessionID
}

func (m *mockBackendDM) SessionFilePath() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sessionFilePath
}

func (m *mockBackendDM) WaitReady(ctx context.Context) error {
	if m.waitReadyDelay > 0 {
		select {
		case <-time.After(m.waitReadyDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return m.waitReadyErr
}

func (m *mockBackendDM) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	if m.closeFn != nil {
		return m.closeFn()
	}
	return nil
}

// wasClosed returns true if Close was called.
func (m *mockBackendDM) wasClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// wasInterrupted returns true if Interrupt was called.
func (m *mockBackendDM) wasInterrupted() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.interrupted
}

// ---------------------------------------------------------------------------
// newTestManager creates a DelegatedManager wired up with mock factories.
// Each call to NewBackend returns a fresh mockBackendDM and appends it to
// the returned slice for inspection. The optional idx enables resume-ID
// persistence (pass nil to disable).
// ---------------------------------------------------------------------------
func newTestManager(t *testing.T, idx *session.SessionIndex) (*DelegatedManager, *[]*mockBackendDM) {
	t.Helper()
	var mocks []*mockBackendDM
	mgr := &DelegatedManager{
		NewBackend: func() (delegator.Delegator, error) {
			be := &mockBackendDM{running: true}
			mocks = append(mocks, be)
			return be, nil
		},
		StartOpts:    delegator.StartOptions{WorkDir: t.TempDir()},
		AgentID:      "test-agent",
		SessionIndex: idx,
		IdleTimeout:  time.Hour, // don't idle-reap during tests
	}
	t.Cleanup(func() { mgr.Close() })
	return mgr, &mocks
}

// newTestSessionIndex creates a SessionIndex backed by a temp SQLite file.
func newTestSessionIndex(t *testing.T) *session.SessionIndex {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "state.db")
	idx, err := session.NewSessionIndex(dbPath)
	if err != nil {
		t.Fatalf("NewSessionIndex: %v", err)
	}
	t.Cleanup(func() { idx.Close() })
	return idx
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestGet_ConcurrentSameKeySpawnsOne(t *testing.T) {
	t.Parallel()
	// Proves that many concurrent Get calls for the same session key spawn
	// exactly one backend (not one per caller) and all callers receive the same
	// instance — the singleflight serialization of creation. Run with -race to
	// also catch the unsynchronized creation the old code allowed. (P2-3.)
	var created int32
	var mu sync.Mutex
	var mocks []*mockBackendDM
	mgr := &DelegatedManager{
		NewBackend: func() (delegator.Delegator, error) {
			atomic.AddInt32(&created, 1)
			// Widen the creation window so concurrent callers reliably overlap
			// between the lookup-miss and the insert (the racy gap).
			time.Sleep(20 * time.Millisecond)
			be := &mockBackendDM{running: true}
			mu.Lock()
			mocks = append(mocks, be)
			mu.Unlock()
			return be, nil
		},
		StartOpts:   delegator.StartOptions{WorkDir: t.TempDir()},
		AgentID:     "test-agent",
		IdleTimeout: time.Hour,
	}
	t.Cleanup(func() { mgr.Close() })

	const N = 24
	var wg sync.WaitGroup
	backends := make([]delegator.Delegator, N)
	errs := make([]error, N)
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			backends[i], errs[i] = mgr.Get(context.Background(), "test-agent/c1")
		}(i)
	}
	wg.Wait()

	for i, e := range errs {
		if e != nil {
			t.Fatalf("Get[%d]: %v", i, e)
		}
	}
	if got := atomic.LoadInt32(&created); got != 1 {
		t.Errorf("NewBackend called %d times, want exactly 1", got)
	}
	for i := 1; i < N; i++ {
		if backends[i] != backends[0] {
			t.Errorf("Get[%d] returned a different backend instance", i)
		}
	}
}

func TestGet_LazyCreation(t *testing.T) {
	t.Parallel()
	// Proves that Get creates a new backend on first call and returns the same
	// backend on subsequent calls with the same session key base.
	mgr, mocks := newTestManager(t, nil)

	be1, err := mgr.Get(context.Background(), "test-agent/c123")
	if err != nil {
		t.Fatalf("Get #1: %v", err)
	}
	if be1 == nil {
		t.Fatal("Get #1 returned nil backend")
	}
	if len(*mocks) != 1 {
		t.Fatalf("expected 1 mock created, got %d", len(*mocks))
	}

	// Same session key returns the same backend (no new mock created).
	be2, err := mgr.Get(context.Background(), "test-agent/c123")
	if err != nil {
		t.Fatalf("Get #2: %v", err)
	}
	if be1 != be2 {
		t.Error("expected same backend for same session key")
	}
	if len(*mocks) != 1 {
		t.Errorf("expected still 1 mock, got %d", len(*mocks))
	}

	// Different session key creates a separate backend.
	be3, err := mgr.Get(context.Background(), "test-agent/c999")
	if err != nil {
		t.Fatalf("Get #3 (different key): %v", err)
	}
	if be1 == be3 {
		t.Error("expected different backend for different session key")
	}
	if len(*mocks) != 2 {
		t.Errorf("expected 2 mocks after different key, got %d", len(*mocks))
	}
}

func TestGet_DifferentKeys(t *testing.T) {
	t.Parallel()
	// Proves that different session key bases produce different backends.
	mgr, mocks := newTestManager(t, nil)

	be1, err := mgr.Get(context.Background(), "test-agent/c123")
	if err != nil {
		t.Fatalf("Get key1: %v", err)
	}
	be2, err := mgr.Get(context.Background(), "test-agent/c456")
	if err != nil {
		t.Fatalf("Get key2: %v", err)
	}

	if be1 == be2 {
		t.Error("different session keys should produce different backends")
	}
	if len(*mocks) != 2 {
		t.Errorf("expected 2 mocks, got %d", len(*mocks))
	}
}

func TestGet_ResumePath(t *testing.T) {
	t.Parallel()
	// Proves that a saved session UUID is loaded and passed as ResumeSessionID
	// on the next Get() call for that session key.
	idx := newTestSessionIndex(t)
	mgr, mocks := newTestManager(t, idx)

	// Simulate a previously saved session UUID.
	base := "test-agent/c789"
	if err := idx.SetSessionMetadata(base, "cc_resume_id", "saved-uuid-123"); err != nil {
		t.Fatalf("SetSessionMetadata: %v", err)
	}

	_, err := mgr.Get(context.Background(), base)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mock := (*mocks)[0]
	if mock.startOpts.ResumeSessionID != "saved-uuid-123" {
		t.Errorf("ResumeSessionID = %q, want %q", mock.startOpts.ResumeSessionID, "saved-uuid-123")
	}
}

func TestGet_EffortFuncResolvedPerSession(t *testing.T) {
	t.Parallel()
	// Proves the cold-launch effort plumbing (#840): EffortFunc is invoked with
	// the session key at each Start and its result populates opts.Effort, so a
	// relaunch re-establishes the level (apply_flag_settings is runtime-only).
	// Per-session — each key resolves its own effort.
	mgr, mocks := newTestManager(t, nil)
	mgr.StartOpts.EffortFunc = func(sk string) string {
		switch sk {
		case "test-agent/c1":
			return "max"
		case "test-agent/c2":
			return "" // no override → empty, backend omits --effort
		default:
			return "high"
		}
	}

	if _, err := mgr.Get(context.Background(), "test-agent/c1"); err != nil {
		t.Fatalf("Get c1: %v", err)
	}
	if _, err := mgr.Get(context.Background(), "test-agent/c2"); err != nil {
		t.Fatalf("Get c2: %v", err)
	}

	if got := (*mocks)[0].startOpts.Effort; got != "max" {
		t.Errorf("c1 effort = %q, want %q", got, "max")
	}
	if got := (*mocks)[1].startOpts.Effort; got != "" {
		t.Errorf("c2 effort = %q, want empty", got)
	}
}

func TestGet_ResumeFailsFallsBackToFresh(t *testing.T) {
	t.Parallel()
	// Proves that when Start with a resume ID fails, the manager retries
	// without the resume ID and succeeds.
	idx := newTestSessionIndex(t)

	var callCount int
	var noticeKey, noticeText string
	var noticeCalls int
	mgr := &DelegatedManager{
		NewBackend: func() (delegator.Delegator, error) {
			callCount++
			be := &mockBackendDM{running: true}
			if callCount == 1 {
				// First backend: fail on Start with resume.
				be.startErr = errors.New("stale session")
			}
			return be, nil
		},
		StartOpts:    delegator.StartOptions{WorkDir: t.TempDir()},
		AgentID:      "test-agent",
		SessionIndex: idx,
		IdleTimeout:  time.Hour,
		SystemNoticeFunc: func(sessionKey, text string) {
			noticeCalls++
			noticeKey, noticeText = sessionKey, text
		},
	}
	t.Cleanup(func() { mgr.Close() })

	base := "test-agent/c111"
	if err := idx.SetSessionMetadata(base, "cc_resume_id", "stale-uuid"); err != nil {
		t.Fatalf("SetSessionMetadata: %v", err)
	}

	be, err := mgr.Get(context.Background(), base)
	if err != nil {
		t.Fatalf("Get should succeed after retry: %v", err)
	}
	if be == nil {
		t.Fatal("Get returned nil backend")
	}
	if callCount != 2 {
		t.Errorf("expected 2 NewBackend calls (first fail + retry), got %d", callCount)
	}
	// The user must be told their old session couldn't be resumed.
	if noticeCalls != 1 {
		t.Errorf("expected exactly 1 resume-missed notice, got %d", noticeCalls)
	}
	if noticeKey != base {
		t.Errorf("notice sessionKey = %q, want %q", noticeKey, base)
	}
	if !contains(noticeText, "stale-uuid") {
		t.Errorf("notice should mention the missing resume id, got: %q", noticeText)
	}
}

func TestGet_NewBackendError(t *testing.T) {
	t.Parallel()
	// Proves that Get returns an error when NewBackend fails.
	mgr := &DelegatedManager{
		NewBackend: func() (delegator.Delegator, error) {
			return nil, errors.New("factory broken")
		},
		StartOpts: delegator.StartOptions{WorkDir: t.TempDir()},
		AgentID:   "test-agent",
	}

	_, err := mgr.Get(context.Background(), "test-agent/c999")
	if err == nil {
		t.Fatal("expected error from Get when NewBackend fails")
	}
	if got := err.Error(); !contains(got, "factory broken") {
		t.Errorf("error should contain cause, got: %s", got)
	}
}

func TestGet_StartError_NoResume(t *testing.T) {
	t.Parallel()
	// Proves that Start errors without a resume ID propagate directly.
	mgr := &DelegatedManager{
		NewBackend: func() (delegator.Delegator, error) {
			return &mockBackendDM{startErr: errors.New("start failed"), running: true}, nil
		},
		StartOpts: delegator.StartOptions{WorkDir: t.TempDir()},
		AgentID:   "test-agent",
	}

	_, err := mgr.Get(context.Background(), "test-agent/c555")
	if err == nil {
		t.Fatal("expected error from Get when Start fails")
	}
	if got := err.Error(); !contains(got, "start failed") {
		t.Errorf("error should contain 'start failed', got: %s", got)
	}
}

func TestGet_SetsLabelFromBase(t *testing.T) {
	t.Parallel()
	// Proves that the StartOptions.Label is derived from the session key base
	// with slashes replaced by dashes.
	mgr, mocks := newTestManager(t, nil)

	_, err := mgr.Get(context.Background(), "myagent/c42")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mock := (*mocks)[0]
	want := "myagent-c42"
	if mock.startOpts.Label != want {
		t.Errorf("Label = %q, want %q", mock.startOpts.Label, want)
	}
}

func TestStopSession_InterruptsBackend(t *testing.T) {
	t.Parallel()
	// Proves that StopSession calls Interrupt on the correct backend.
	mgr, mocks := newTestManager(t, nil)

	_, err := mgr.Get(context.Background(), "test-agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if err := mgr.StopSession(context.Background(), "test-agent/c1"); err != nil {
		t.Fatalf("StopSession: %v", err)
	}

	if !(*mocks)[0].wasInterrupted() {
		t.Error("expected Interrupt to be called")
	}
}

func TestStopSession_NoBackend(t *testing.T) {
	t.Parallel()
	// Proves that StopSession returns an error when no backend exists.
	mgr, _ := newTestManager(t, nil)

	err := mgr.StopSession(context.Background(), "test-agent/nonexistent")
	if err == nil {
		t.Fatal("expected error for missing backend")
	}
}

func TestSetPermissionPending_And_IsPermissionPending(t *testing.T) {
	t.Parallel()
	// Proves that SetPermissionPending(true) makes IsPermissionPending return
	// true, and SetPermissionPending(false) clears it.
	mgr, _ := newTestManager(t, nil)
	sk := "test-agent/c1"

	_, err := mgr.Get(context.Background(), sk)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if mgr.IsPermissionPending(sk) {
		t.Error("should not be pending initially")
	}

	mgr.SetPermissionPending(sk, true)
	if !mgr.IsPermissionPending(sk) {
		t.Error("should be pending after SetPermissionPending(true)")
	}

	mgr.SetPermissionPending(sk, false)
	if mgr.IsPermissionPending(sk) {
		t.Error("should not be pending after SetPermissionPending(false)")
	}
}

func TestSetPermissionPending_NoBackend(t *testing.T) {
	t.Parallel()
	// Proves that SetPermissionPending is a no-op when no backend exists.
	mgr, _ := newTestManager(t, nil)
	mgr.SetPermissionPending("test-agent/nonexistent", true) // should not panic
}

func TestIsPermissionPending_NoBackend(t *testing.T) {
	t.Parallel()
	// Proves that IsPermissionPending returns false when no backend exists.
	mgr, _ := newTestManager(t, nil)
	if mgr.IsPermissionPending("test-agent/nonexistent") {
		t.Error("should return false for missing backend")
	}
}

func TestWaitForPermission_ImmediateReturn(t *testing.T) {
	t.Parallel()
	// Proves that WaitForPermission returns immediately when no permission
	// prompt is pending.
	mgr, _ := newTestManager(t, nil)
	sk := "test-agent/c1"

	_, err := mgr.Get(context.Background(), sk)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	// Should return immediately since not pending.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := mgr.WaitForPermission(ctx, sk); err != nil {
		t.Fatalf("WaitForPermission: %v", err)
	}
}

func TestWaitForPermission_NoBackend(t *testing.T) {
	t.Parallel()
	// Proves that WaitForPermission returns nil when no backend exists.
	mgr, _ := newTestManager(t, nil)
	if err := mgr.WaitForPermission(context.Background(), "test-agent/none"); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

func TestWaitForPermission_BlocksAndUnblocks(t *testing.T) {
	t.Parallel()
	// Proves that WaitForPermission blocks when a permission prompt is pending
	// and unblocks when SetPermissionPending(false) is called.
	mgr, _ := newTestManager(t, nil)
	sk := "test-agent/c1"

	_, err := mgr.Get(context.Background(), sk)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mgr.SetPermissionPending(sk, true)

	var done atomic.Bool
	waitErr := make(chan error, 1)
	go func() {
		err := mgr.WaitForPermission(context.Background(), sk)
		done.Store(true)
		waitErr <- err
	}()

	// Give the goroutine time to block.
	time.Sleep(50 * time.Millisecond)
	if done.Load() {
		t.Fatal("WaitForPermission should be blocking")
	}

	// Clear permission — should unblock.
	mgr.SetPermissionPending(sk, false)

	select {
	case err := <-waitErr:
		if err != nil {
			t.Fatalf("WaitForPermission returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForPermission did not unblock after clearing permission")
	}
}

func TestWaitForPermission_ContextCancellation(t *testing.T) {
	t.Parallel()
	// Proves that WaitForPermission returns ctx.Err() when the context is
	// cancelled while waiting for a permission prompt to resolve.
	mgr, _ := newTestManager(t, nil)
	sk := "test-agent/c1"

	_, err := mgr.Get(context.Background(), sk)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mgr.SetPermissionPending(sk, true)

	ctx, cancel := context.WithCancel(context.Background())
	waitErr := make(chan error, 1)
	go func() {
		waitErr <- mgr.WaitForPermission(ctx, sk)
	}()

	// Give the goroutine time to enter the wait.
	time.Sleep(50 * time.Millisecond)

	cancel()

	select {
	case err := <-waitErr:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForPermission did not return on context cancellation")
	}
}

func TestResetSession_ClosesAndClears(t *testing.T) {
	t.Parallel()
	// Proves that ResetSession closes the backend, removes it from the map,
	// and clears the saved resume ID so the next Get creates a fresh session.
	idx := newTestSessionIndex(t)
	mgr, mocks := newTestManager(t, idx)

	sk := "test-agent/c1"

	// Pre-populate a resume ID.
	if err := idx.SetSessionMetadata(sk, "cc_resume_id", "some-uuid"); err != nil {
		t.Fatalf("SetSessionMetadata: %v", err)
	}

	_, err := mgr.Get(context.Background(), sk)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if mgr.Count() != 1 {
		t.Fatalf("Count = %d, want 1", mgr.Count())
	}

	firstMock := (*mocks)[0]
	mgr.ResetSession(sk)

	if !firstMock.wasClosed() {
		t.Error("expected backend to be closed")
	}
	if mgr.Count() != 0 {
		t.Errorf("Count = %d, want 0 after reset", mgr.Count())
	}

	// Resume ID should be cleared.
	val, _ := idx.GetSessionMetadata(sk, "cc_resume_id")
	if val != "" {
		t.Errorf("resume ID should be cleared, got %q", val)
	}
}

func TestResetSession_NoBackend(t *testing.T) {
	t.Parallel()
	// Proves that ResetSession is a no-op when no backend exists (no panic).
	mgr, _ := newTestManager(t, nil)
	mgr.ResetSession("test-agent/nonexistent") // should not panic
}

func TestBounceSession_ClosesButKeepsResumeID(t *testing.T) {
	t.Parallel()
	// Proves that BounceSession (#828 Part B) closes the backend and unmaps it
	// BUT keeps the saved resume ID — so the next Get respawns CC with --resume
	// <same session>, picking up the now-compacted conversation while Part A's
	// SystemPromptFunc rebuilds the prompt from disk. The opposite of
	// ResetSession, which clears the resume ID for a genuinely fresh session.
	idx := newTestSessionIndex(t)
	mgr, mocks := newTestManager(t, idx)

	sk := "test-agent/c1"
	if err := idx.SetSessionMetadata(sk, "cc_resume_id", "keep-this-uuid"); err != nil {
		t.Fatalf("SetSessionMetadata: %v", err)
	}

	if _, err := mgr.Get(context.Background(), sk); err != nil {
		t.Fatalf("Get: %v", err)
	}
	firstMock := (*mocks)[0]

	mgr.BounceSession(sk)

	if !firstMock.wasClosed() {
		t.Error("expected backend to be closed by bounce")
	}
	if mgr.Count() != 0 {
		t.Errorf("Count = %d, want 0 after bounce", mgr.Count())
	}
	// Resume ID must be PRESERVED — the key difference from ResetSession.
	if val, _ := idx.GetSessionMetadata(sk, "cc_resume_id"); val != "keep-this-uuid" {
		t.Errorf("resume ID = %q, want %q preserved across bounce", val, "keep-this-uuid")
	}
	// And the next Get must respawn resuming that same session.
	if _, err := mgr.Get(context.Background(), sk); err != nil {
		t.Fatalf("Get after bounce: %v", err)
	}
	if got := (*mocks)[1].startOpts.ResumeSessionID; got != "keep-this-uuid" {
		t.Errorf("post-bounce ResumeSessionID = %q, want %q (respawn must resume the kept session)", got, "keep-this-uuid")
	}
}

func TestBounceSession_NoBackend(t *testing.T) {
	t.Parallel()
	// Proves that BounceSession is a no-op when no backend exists (no panic).
	mgr, _ := newTestManager(t, nil)
	mgr.BounceSession("test-agent/nonexistent") // should not panic
}

func TestResetSession_DoesNotHoldManagerLockDuringClose(t *testing.T) {
	// Regression for the 2026-05-06 deadlock. ResetSession used to hold m.mu
	// across be.Close(), so a single stuck backend froze the entire agent —
	// every subsequent inbound message blocked on m.mu trying to look up its
	// session. This test installs a backend whose Close blocks, kicks off
	// ResetSession in a goroutine, and verifies that an unrelated session's
	// Get still completes promptly.
	t.Parallel()

	mgr, _ := newTestManager(t, nil)

	stuck := "test-agent/stuck"
	other := "test-agent/other"

	// Spawn the stuck backend.
	if _, err := mgr.Get(context.Background(), stuck); err != nil {
		t.Fatalf("Get(stuck): %v", err)
	}

	// Wire its Close to signal entry (deterministic "Close is now running"
	// event) and then block until we let it through. Replaces a fixed
	// sleep-and-hope that ResetSession had reached Close by some guessed
	// offset, which flaked under host load (#2000).
	closeEntered := make(chan struct{})
	release := make(chan struct{})
	mgr.mu.Lock()
	stuckMB := mgr.backends[stuck]
	mgr.mu.Unlock()
	stuckMock := stuckMB.be.(*mockBackendDM)
	stuckMock.mu.Lock()
	stuckMock.closeFn = func() error { close(closeEntered); <-release; return nil }
	stuckMock.mu.Unlock()

	// Reset in the background — Close will block.
	resetDone := make(chan struct{})
	go func() {
		mgr.ResetSession(stuck)
		close(resetDone)
	}()

	// Wait for ResetSession to actually enter Close before probing the
	// unrelated session — no sleep-and-hope needed.
	select {
	case <-closeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("ResetSession never entered Close within 5s")
	}

	// An unrelated session should still be reachable. If m.mu was held
	// during Close, this would block until we release Close below — a
	// generous multi-second hang-guard (not a precision check: the healthy
	// path resolves in microseconds) distinguishes "genuinely stuck" from
	// scheduler jitter under host load (#2000; was 500ms).
	getDone := make(chan error, 1)
	go func() {
		_, err := mgr.Get(context.Background(), other)
		getDone <- err
	}()

	select {
	case err := <-getDone:
		if err != nil {
			t.Fatalf("Get(other) while stuck close in progress: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Get(other) blocked while ResetSession's Close was in progress — m.mu is being held across Close")
	}

	// Let the stuck Close finish so the test goroutine cleans up.
	close(release)
	<-resetDone
}

func TestClose_ShutsDownAll(t *testing.T) {
	t.Parallel()
	// Proves that Close shuts down all managed backends and the idle reaper.
	mgr, mocks := newTestManager(t, nil)

	_, err := mgr.Get(context.Background(), "test-agent/c1")
	if err != nil {
		t.Fatalf("Get c1: %v", err)
	}
	_, err = mgr.Get(context.Background(), "test-agent/c2")
	if err != nil {
		t.Fatalf("Get c2: %v", err)
	}

	if mgr.Count() != 2 {
		t.Fatalf("Count = %d, want 2", mgr.Count())
	}

	mgr.Close()

	for i, m := range *mocks {
		if !m.wasClosed() {
			t.Errorf("mock[%d] was not closed", i)
		}
	}
	if mgr.Count() != 0 {
		t.Errorf("Count = %d after Close, want 0", mgr.Count())
	}
}

func TestClose_SavesResumeIDs(t *testing.T) {
	t.Parallel()
	// Proves that Close persists session UUIDs so backends can be resumed
	// after restart.
	idx := newTestSessionIndex(t)
	mgr, mocks := newTestManager(t, idx)

	_, err := mgr.Get(context.Background(), "test-agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	// Set a session ID on the mock so Close can save it.
	(*mocks)[0].mu.Lock()
	(*mocks)[0].sessionID = "uuid-to-save"
	(*mocks)[0].mu.Unlock()

	mgr.Close()

	// Verify the resume ID was persisted.
	val, err := idx.GetSessionMetadata("test-agent/c1", "cc_resume_id")
	if err != nil {
		t.Fatalf("GetSessionMetadata: %v", err)
	}
	if val != "uuid-to-save" {
		t.Errorf("saved resume ID = %q, want %q", val, "uuid-to-save")
	}
}

func TestCount(t *testing.T) {
	t.Parallel()
	// Proves Count returns the correct number of active backends.
	mgr, _ := newTestManager(t, nil)

	if mgr.Count() != 0 {
		t.Errorf("Count = %d, want 0", mgr.Count())
	}

	_, _ = mgr.Get(context.Background(), "test-agent/c1")
	if mgr.Count() != 1 {
		t.Errorf("Count = %d, want 1", mgr.Count())
	}

	_, _ = mgr.Get(context.Background(), "test-agent/c2")
	if mgr.Count() != 2 {
		t.Errorf("Count = %d, want 2", mgr.Count())
	}

	// Getting the same key again should not increase the count.
	_, _ = mgr.Get(context.Background(), "test-agent/c1")
	if mgr.Count() != 2 {
		t.Errorf("Count = %d after duplicate get, want 2", mgr.Count())
	}
}

func TestSessionFilePath(t *testing.T) {
	t.Parallel()
	// Proves that SessionFilePath returns the backend's path when present
	// and empty string when no backend exists.
	mgr, mocks := newTestManager(t, nil)

	// No backend yet.
	if got := mgr.SessionFilePath("test-agent/c1"); got != "" {
		t.Errorf("SessionFilePath = %q, want empty", got)
	}

	_, err := mgr.Get(context.Background(), "test-agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	// Set a path on the mock.
	(*mocks)[0].mu.Lock()
	(*mocks)[0].sessionFilePath = "/tmp/sessions/abc.jsonl"
	(*mocks)[0].mu.Unlock()

	if got := mgr.SessionFilePath("test-agent/c1"); got != "/tmp/sessions/abc.jsonl" {
		t.Errorf("SessionFilePath = %q, want %q", got, "/tmp/sessions/abc.jsonl")
	}
}

func TestWaitForTurn_Success(t *testing.T) {
	t.Parallel()
	// Proves that WaitForTurn delegates to the backend's WaitForTurn.
	mgr, _ := newTestManager(t, nil)
	sk := "test-agent/c1"

	_, err := mgr.Get(context.Background(), sk)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if err := mgr.WaitForTurn(context.Background(), sk); err != nil {
		t.Fatalf("WaitForTurn: %v", err)
	}
}

func TestWaitForTurn_NoBackend(t *testing.T) {
	t.Parallel()
	// Proves that WaitForTurn returns an error when no backend exists.
	mgr, _ := newTestManager(t, nil)

	err := mgr.WaitForTurn(context.Background(), "test-agent/none")
	if err == nil {
		t.Fatal("expected error for missing backend")
	}
}

func TestCloseIdle(t *testing.T) {
	t.Parallel()
	// Proves that closeIdle removes backends that have been idle longer than
	// the timeout and saves their resume IDs before closing.
	idx := newTestSessionIndex(t)
	mgr, mocks := newTestManager(t, idx)

	// Create two backends.
	_, err := mgr.Get(context.Background(), "test-agent/c1")
	if err != nil {
		t.Fatalf("Get c1: %v", err)
	}
	_, err = mgr.Get(context.Background(), "test-agent/c2")
	if err != nil {
		t.Fatalf("Get c2: %v", err)
	}

	// Set session IDs for resume persistence.
	(*mocks)[0].mu.Lock()
	(*mocks)[0].sessionID = "uuid-idle-1"
	(*mocks)[0].mu.Unlock()
	(*mocks)[1].mu.Lock()
	(*mocks)[1].sessionID = "uuid-idle-2"
	(*mocks)[1].mu.Unlock()

	// Make c1 idle by backdating its lastActive.
	mgr.mu.Lock()
	if mb, ok := mgr.backends["test-agent/c1"]; ok {
		mb.lastActive = time.Now().Add(-2 * time.Hour)
	}
	mgr.mu.Unlock()

	// closeIdle with 1-hour timeout should reap c1 but keep c2.
	mgr.closeIdle(time.Hour)

	if mgr.Count() != 1 {
		t.Errorf("Count = %d, want 1 after idle reap", mgr.Count())
	}
	if !(*mocks)[0].wasClosed() {
		t.Error("idle backend c1 should have been closed")
	}
	if (*mocks)[1].wasClosed() {
		t.Error("active backend c2 should NOT have been closed")
	}

	// Verify resume ID was saved for the idle backend.
	val, _ := idx.GetSessionMetadata("test-agent/c1", "cc_resume_id")
	if val != "uuid-idle-1" {
		t.Errorf("saved resume ID = %q, want %q", val, "uuid-idle-1")
	}
}

// #3149 (Dick 2026-11-17: "kill the process just before the ask expires"):
// a spawn's backend whose turn waits on an unanswered prompt is judged by the prompt,
// not by idleness. It is kept while the prompt is younger than
// promptReapAfter, however long it has been idle, and closed (marked so its
// turn ends quietly) once the prompt is older, even with recent activity. A
// backend with no pending prompt is reaped at the idle timeout as before.
func TestCloseIdle_PendingPromptClosedJustBeforeItExpires(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	mgr, mocks := newTestManager(t, idx)
	mgr.PromptTTL = 3 * time.Hour
	const timeout = 3 * time.Hour

	keys := []string{"test-agent/young", "test-agent/old", "test-agent/plain", "test-agent/busy"}
	for _, k := range keys {
		if _, err := mgr.Get(context.Background(), k); err != nil {
			t.Fatalf("Get %s: %v", k, err)
		}
	}
	young, old, plain, busy := (*mocks)[0], (*mocks)[1], (*mocks)[2], (*mocks)[3]
	mgr.setBatchSpec("test-agent/plain", batchSpec{spawn: true})
	young.turnInFlight, old.turnInFlight, busy.turnInFlight = true, true, true
	for _, k := range []string{"test-agent/young", "test-agent/old", "test-agent/busy"} {
		mgr.SetPermissionPending(k, true)
		mgr.setBatchSpec(k, batchSpec{spawn: true})
	}

	mgr.mu.Lock()
	for k, mb := range mgr.backends {
		mb.lastActive = time.Now().Add(-50 * time.Hour) // idle past every timeout
		mb.permMu.Lock()
		switch k {
		case "test-agent/young":
			mb.permSince = time.Now().Add(-2*time.Hour - 40*time.Minute)
		case "test-agent/old":
			mb.permSince = time.Now().Add(-2*time.Hour - 55*time.Minute)
		case "test-agent/busy":
			mb.lastActive = time.Now() // recent activity does not keep it
			mb.permSince = time.Now().Add(-2*time.Hour - 55*time.Minute)
		}
		mb.permMu.Unlock()
	}
	mgr.mu.Unlock()

	mgr.closeIdle(timeout)

	if young.wasClosed() {
		t.Error("a backend whose prompt has waited 2h40m of a 3h TTL was reaped; want it kept until just before expiry")
	}
	if !mgr.IsPermissionPending("test-agent/young") {
		t.Error("the kept backend's pending prompt was cleared")
	}
	if !old.wasClosed() {
		t.Error("a backend whose prompt has waited 2h55m of a 3h TTL was not reaped before the expiry")
	}
	if !busy.wasClosed() {
		t.Error("a backend whose prompt is about to expire was kept because of recent activity")
	}
	if !plain.wasClosed() {
		t.Error("an idle backend with no pending prompt was not reaped at the idle timeout")
	}
	if waited, ok := mgr.takePromptReaped(old); !ok || waited < 2*time.Hour+55*time.Minute {
		t.Errorf("takePromptReaped(old) = %v, %v; want the 2h55m wait marked", waited, ok)
	}
	if _, ok := mgr.takePromptReaped(plain); ok {
		t.Error("a normal idle reap was marked as a prompt reap")
	}
	if _, ok := mgr.takePromptReaped(young); ok {
		t.Error("a kept backend was marked as a prompt reap")
	}
}

// #3149: the reaper must get to a waiting backend before the gateway's
// hourly sweep expires its prompt (the sweep expires prompts older than the
// TTL), so the reap point plus one reaper period stays below the TTL.
func TestPromptReapAfter_OneReaperTickBeforeTheTTL(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ ttl, timeout time.Duration }{
		{3 * time.Hour, 3 * time.Hour},
		{3 * time.Hour, 30 * time.Minute},
		{3 * time.Hour, 48 * time.Hour},
		{24 * time.Hour, 3 * time.Hour},
		{time.Hour, 20 * time.Minute},
	} {
		m := &DelegatedManager{PromptTTL: tc.ttl}
		after := m.promptReapAfter(tc.timeout)
		if after <= 0 || after+idleReapPeriod(tc.timeout) >= tc.ttl {
			t.Errorf("ttl %v, idle timeout %v: reap after %v, period %v; want a tick before the TTL", tc.ttl, tc.timeout, after, idleReapPeriod(tc.timeout))
		}
	}
}

// #3149: when a backend prompt expires, ClosePromptExpired closes the
// backend still waiting on it (marked, resume ID kept) so the expiry does not
// deny it and resume the turn. With no prompt pending it closes nothing and
// the caller denies as before.
func TestClosePromptExpired(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	mgr, mocks := newTestManager(t, idx)
	for _, k := range []string{"test-agent/waiting", "test-agent/free", "test-agent/chat", "test-agent/bg"} {
		if _, err := mgr.Get(context.Background(), k); err != nil {
			t.Fatalf("Get %s: %v", k, err)
		}
	}
	waiting, free, chat, bg := (*mocks)[0], (*mocks)[1], (*mocks)[2], (*mocks)[3]
	waiting.turnInFlight, chat.turnInFlight, bg.turnInFlight = true, true, true
	waiting.sessionID = "sid-waiting"
	bg.subagents = []delegator.RunningSubagent{{ID: "t1"}}
	for _, k := range []string{"test-agent/waiting", "test-agent/chat", "test-agent/bg"} {
		mgr.SetPermissionPending(k, true)
	}
	for _, k := range []string{"test-agent/waiting", "test-agent/free", "test-agent/bg"} {
		mgr.setBatchSpec(k, batchSpec{spawn: true})
	}

	// Q95 "Spawns only": a non-spawn session's expired prompt is denied as
	// before. Q96 "Skip if work running": so is a spawn's with background work.
	if mgr.ClosePromptExpired("test-agent/chat") || chat.wasClosed() {
		t.Error("ClosePromptExpired closed a non-spawn session; want it left for the deny")
	}
	if mgr.ClosePromptExpired("test-agent/bg") || bg.wasClosed() {
		t.Error("ClosePromptExpired closed a spawn with background work running; want it left for the deny")
	}

	if mgr.ClosePromptExpired("test-agent/free") {
		t.Error("ClosePromptExpired closed a backend with no pending prompt")
	}
	if free.wasClosed() {
		t.Error("a backend with no pending prompt was closed")
	}
	if mgr.ClosePromptExpired("test-agent/missing") {
		t.Error("ClosePromptExpired reported a close for a session with no backend")
	}
	if !mgr.ClosePromptExpired("test-agent/waiting") {
		t.Fatal("ClosePromptExpired did not close the backend waiting on the expired prompt")
	}
	if !waiting.wasClosed() {
		t.Error("the waiting backend was not closed")
	}
	if _, ok := mgr.takePromptReaped(waiting); !ok {
		t.Error("the closed backend's turn was not marked to end quietly")
	}
	if v, _ := idx.GetSessionMetadata("test-agent/waiting", session.MetaKeyCCResumeID); v != "sid-waiting" {
		t.Errorf("resume ID = %q, want sid-waiting kept", v)
	}
}

// #3149 rulings 3-4 (Dick 2026-11-17, Q95 "Spawns only", Q96 "Skip if work
// running"): the quiet close before a prompt expires applies only to a
// spawn's session with no background work. A non-spawn session, or a spawn
// with subagents, background shells or an autonomous run, keeps today's
// rule: reaped only at the idle timeout, unmarked, so the expiry denies its
// prompt and the agent carries on.
func TestCloseIdle_QuietPromptCloseSpawnsOnlyWithoutBackgroundWork(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	mgr, mocks := newTestManager(t, idx)
	mgr.PromptTTL = 3 * time.Hour
	const timeout = 3 * time.Hour

	keys := []string{"test-agent/chat", "test-agent/chatidle", "test-agent/sub", "test-agent/auto", "test-agent/spawn"}
	for _, k := range keys {
		if _, err := mgr.Get(context.Background(), k); err != nil {
			t.Fatalf("Get %s: %v", k, err)
		}
		mgr.SetPermissionPending(k, true)
	}
	chat, chatIdle, sub, auto, spawn := (*mocks)[0], (*mocks)[1], (*mocks)[2], (*mocks)[3], (*mocks)[4]
	for _, mb := range []*mockBackendDM{chat, chatIdle, sub, auto, spawn} {
		mb.turnInFlight = true
	}
	sub.subagents = []delegator.RunningSubagent{{ID: "bg-shell", Kind: "bash"}}
	auto.awaitingAuto = true
	for _, k := range []string{"test-agent/sub", "test-agent/auto", "test-agent/spawn"} {
		mgr.setBatchSpec(k, batchSpec{spawn: true})
	}

	mgr.mu.Lock()
	for k, mb := range mgr.backends {
		mb.lastActive = time.Now().Add(-time.Hour) // inside the idle timeout
		if k == "test-agent/chatidle" {
			mb.lastActive = time.Now().Add(-50 * time.Hour)
		}
		mb.permMu.Lock()
		mb.permSince = time.Now().Add(-2*time.Hour - 55*time.Minute) // past promptReapAfter
		mb.permMu.Unlock()
	}
	mgr.mu.Unlock()

	mgr.closeIdle(timeout)

	if chat.wasClosed() {
		t.Error("a non-spawn session with a prompt about to expire was closed; want today's behaviour (deny at expiry)")
	}
	if sub.wasClosed() {
		t.Error("a spawn with background work running was closed quietly; want today's behaviour")
	}
	if auto.wasClosed() {
		t.Error("a spawn awaiting an autonomous run was closed quietly; want today's behaviour")
	}
	if !spawn.wasClosed() {
		t.Error("a spawn with no background work was not closed before its prompt expired")
	}
	if !chatIdle.wasClosed() {
		t.Error("a non-spawn session idle past the timeout was not reaped (normal reaps unchanged)")
	}
	if _, ok := mgr.takePromptReaped(chatIdle); ok {
		t.Error("a normal idle reap of a non-spawn session was marked as a quiet prompt close")
	}
	if _, ok := mgr.takePromptReaped(spawn); !ok {
		t.Error("the quiet close of a spawn was not marked")
	}
}

func TestCloseIdle_DoesNotHoldManagerLockDuringClose(t *testing.T) {
	// Regression for TODO #749 root cause. closeIdle used to hold m.mu across
	// be.Close(). The ccstream waiter goroutine, on its way to send waitCh,
	// passes through the bounded typingFunc wrapper at SetTypingFunc — which
	// calls sk() to read mb.sessionKey. sk() takes m.mu. With m.mu held by
	// closeIdle, the waiter blocked, the 2s typingFunc timer never armed
	// (sk() ran synchronously before the timer), and Close took the full
	// 5s+2s bounded-shutdown fallback. Mirrors
	// TestResetSession_DoesNotHoldManagerLockDuringClose.
	t.Parallel()

	mgr, _ := newTestManager(t, nil)

	stuck := "test-agent/stuck"
	other := "test-agent/other"

	// Spawn the stuck backend.
	if _, err := mgr.Get(context.Background(), stuck); err != nil {
		t.Fatalf("Get(stuck): %v", err)
	}

	// Wire its Close to signal entry and block until we let it through, and
	// backdate lastActive so closeIdle picks it up.
	closeEntered := make(chan struct{})
	release := make(chan struct{})
	mgr.mu.Lock()
	stuckMB := mgr.backends[stuck]
	stuckMB.lastActive = time.Now().Add(-2 * time.Hour)
	mgr.mu.Unlock()
	stuckMock := stuckMB.be.(*mockBackendDM)
	stuckMock.mu.Lock()
	stuckMock.closeFn = func() error { close(closeEntered); <-release; return nil }
	stuckMock.mu.Unlock()

	// Run closeIdle in the background — Close on the stuck backend will block.
	closeDone := make(chan struct{})
	go func() {
		mgr.closeIdle(time.Hour)
		close(closeDone)
	}()

	// Wait for closeIdle to actually enter the stuck Close — no
	// sleep-and-hope needed (#2000).
	select {
	case <-closeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("closeIdle never entered Close within 5s")
	}

	// An unrelated session should still be reachable. If m.mu was held
	// during Close, this would block until we release Close below — a
	// generous multi-second hang-guard (not a precision check) distinguishes
	// "genuinely stuck" from scheduler jitter under host load (#2000; was
	// 500ms).
	getDone := make(chan error, 1)
	go func() {
		_, err := mgr.Get(context.Background(), other)
		getDone <- err
	}()

	select {
	case err := <-getDone:
		if err != nil {
			t.Fatalf("Get(other) while stuck close in progress: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Get(other) blocked while closeIdle's Close was in progress — m.mu is being held across Close")
	}

	// Let the stuck Close finish so the test goroutine cleans up.
	close(release)
	<-closeDone
}

func TestClose_DoesNotHoldManagerLockDuringBackendClose(t *testing.T) {
	// Regression for TODO #749 root cause. Manager Close used to hold m.mu
	// across be.Close(). Same deadlock as closeIdle — at foci shutdown the
	// waiter goroutine would block on m.mu via the bounded typingFunc
	// wrapper's sk() call. This test installs a backend whose Close blocks,
	// fires manager Close in a goroutine, and proves that taking m.mu
	// from another goroutine succeeds promptly (the lock is no longer held
	// during the slow Close).
	t.Parallel()

	mgr, _ := newTestManager(t, nil)

	stuck := "test-agent/stuck"
	if _, err := mgr.Get(context.Background(), stuck); err != nil {
		t.Fatalf("Get(stuck): %v", err)
	}

	closeEntered := make(chan struct{})
	release := make(chan struct{})
	mgr.mu.Lock()
	stuckMB := mgr.backends[stuck]
	mgr.mu.Unlock()
	stuckMock := stuckMB.be.(*mockBackendDM)
	stuckMock.mu.Lock()
	stuckMock.closeFn = func() error { close(closeEntered); <-release; return nil }
	stuckMock.mu.Unlock()

	closeDone := make(chan struct{})
	go func() {
		mgr.Close()
		close(closeDone)
	}()

	// Wait for Close to actually enter the stuck backend's Close — no
	// sleep-and-hope needed (#2000).
	select {
	case <-closeEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("manager Close never entered the stuck backend's Close within 5s")
	}

	// m.mu must be acquirable while the slow Close runs. A generous
	// multi-second hang-guard (not a precision check) distinguishes
	// "genuinely stuck" from scheduler jitter under host load (#2000; was
	// 500ms).
	lockAcquired := make(chan struct{})
	go func() {
		mgr.mu.Lock()
		_ = len(mgr.backends) // touch mu-guarded state to prove the lock is free
		mgr.mu.Unlock()
		close(lockAcquired)
	}()

	select {
	case <-lockAcquired:
		// good
	case <-time.After(5 * time.Second):
		t.Fatal("m.mu still held while manager Close's slow be.Close was in progress")
	}

	close(release)
	<-closeDone
}

func TestGet_TypingFuncBoundedWhenManagerLockHeld(t *testing.T) {
	t.Parallel()
	// Defense-in-depth regression for TODO #749. Even if a future caller
	// regresses and holds m.mu across be.Close (the original bug), the
	// typingFunc wrapper must still return when its typingFuncTimeout bound
	// fires — because sk() now runs inside the inner goroutine, so the outer
	// select's timer fires regardless of what the inner goroutine is blocked
	// on. The bound is fired by the test (typingTimer seam, #2537) rather
	// than waited out: what is proven is that the wrapper returns on it while
	// m.mu is held, not the bound's 2s length.
	mgr, mocks := newTestManager(t, nil)
	mgr.TypingFunc = func(sk string, typing bool, _ *TypingStage) {}
	expire := make(chan time.Time)
	mgr.typingTimer = func() <-chan time.Time { return expire }

	if _, err := mgr.Get(context.Background(), "test-agent/c1"); err != nil {
		t.Fatalf("Get: %v", err)
	}

	mock := (*mocks)[0]
	mock.mu.Lock()
	tf := mock.typingFunc
	mock.mu.Unlock()
	if tf == nil {
		t.Fatal("typingFunc not set on backend")
	}

	// Hold m.mu — sk() inside the wrapper's inner goroutine will block on this.
	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	done := make(chan struct{})
	go func() {
		tf(false) // must return on the bound despite m.mu being held
		close(done)
	}()

	// Fire the bound. The send completes only once the wrapper is in its
	// select: if sk() ran outside the inner goroutine the wrapper would be
	// stuck on m.mu before ever reaching it, and this hang-guard fails.
	select {
	case expire <- time.Time{}:
	case <-time.After(10 * time.Second):
		t.Fatal("the wrapper never reached its bounded wait — sk() is running outside the inner goroutine and blocking on m.mu")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("tf did not return after its bound fired")
	}
}

func TestGet_TypingFuncRouting(t *testing.T) {
	t.Parallel()
	// Proves that SetTypingFunc is called on the backend with a function that
	// routes typing state through TypingFunc with the correct session key.
	var gotKey string
	var gotTyping bool
	mgr, mocks := newTestManager(t, nil)
	mgr.TypingFunc = func(sk string, typing bool, _ *TypingStage) {
		gotKey = sk
		gotTyping = typing
	}

	_, err := mgr.Get(context.Background(), "test-agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mock := (*mocks)[0]
	mock.mu.Lock()
	tf := mock.typingFunc
	mock.mu.Unlock()
	if tf == nil {
		t.Fatal("typingFunc not set on backend")
	}

	tf(true)
	if gotKey != "test-agent/c1" {
		t.Errorf("TypingFunc sessionKey = %q, want %q", gotKey, "test-agent/c1")
	}
	if !gotTyping {
		t.Error("TypingFunc typing = false, want true")
	}
}

func TestGet_SubagentStatusFuncRouting(t *testing.T) {
	t.Parallel()
	// Proves setBackendCallbacks wires the backend's SetOnSubagentStatus (reached
	// via type assertion, since it is not on the Delegator interface) to route the
	// running-subagent detail through SubagentStatusFunc with the correct session
	// key — the fix for the ccstream gap where OnStatus was never wired.
	var gotKey, gotDetail string
	mgr, mocks := newTestManager(t, nil)
	mgr.SubagentStatusFunc = func(sk, detail string) {
		gotKey = sk
		gotDetail = detail
	}

	_, err := mgr.Get(context.Background(), "test-agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mock := (*mocks)[0]
	mock.mu.Lock()
	ss := mock.onSubagentStatus
	mock.mu.Unlock()
	if ss == nil {
		t.Fatal("onSubagentStatus not wired on backend")
	}

	ss("build docs, run tests")
	if gotKey != "test-agent/c1" {
		t.Errorf("SubagentStatusFunc sessionKey = %q, want %q", gotKey, "test-agent/c1")
	}
	if gotDetail != "build docs, run tests" {
		t.Errorf("SubagentStatusFunc detail = %q, want %q", gotDetail, "build docs, run tests")
	}
}

func TestGet_TypingFuncBoundedWhenDownstreamHangs(t *testing.T) {
	t.Parallel()
	// Proves that when the manager's TypingFunc hangs (e.g. Telegram
	// SetChatTyping waiting on a stale connection), the wrapper returned by
	// SetTypingFunc returns when its typingFuncTimeout bound fires instead of
	// blocking indefinitely. This is the defense-in-depth fix for TODO #749 — a
	// fire-and-forget call should never wedge its caller. The bound is fired by
	// the test (typingTimer seam, #2537) once the downstream call is known to
	// be hanging, so no 2s wait is spent.
	mgr, mocks := newTestManager(t, nil)
	hangCh := make(chan struct{})
	defer close(hangCh)
	entered := make(chan struct{}, 1)
	mgr.TypingFunc = func(sk string, typing bool, _ *TypingStage) {
		entered <- struct{}{}
		<-hangCh // block until test cleanup
	}
	expire := make(chan time.Time, 1)
	mgr.typingTimer = func() <-chan time.Time { return expire }

	_, err := mgr.Get(context.Background(), "test-agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mock := (*mocks)[0]
	mock.mu.Lock()
	tf := mock.typingFunc
	mock.mu.Unlock()
	if tf == nil {
		t.Fatal("typingFunc not set on backend")
	}

	done := make(chan struct{})
	go func() {
		tf(false) // returns on the bound, not after the hung downstream
		close(done)
	}()
	// The downstream call was really made (the wrapper did not bypass it)...
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("downstream TypingFunc was never invoked")
	}
	// ...and while it hangs, the wrapper has not returned: only the bound
	// can release it.
	select {
	case <-done:
		t.Fatal("tf returned while the downstream call hangs and before its bound fired")
	default:
	}
	expire <- time.Time{}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("tf did not return after its bound fired — bounded-timeout fix not working")
	}
}

func TestGet_TypingFuncReturnsImmediatelyWhenFast(t *testing.T) {
	t.Parallel()
	// Proves that when the manager's TypingFunc returns promptly, the wrapper
	// returns shortly after — no unnecessary delay introduced by the
	// bounded-timeout machinery.
	mgr, mocks := newTestManager(t, nil)
	mgr.TypingFunc = func(sk string, typing bool, _ *TypingStage) {
		// Return immediately.
	}

	_, err := mgr.Get(context.Background(), "test-agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mock := (*mocks)[0]
	mock.mu.Lock()
	tf := mock.typingFunc
	mock.mu.Unlock()
	if tf == nil {
		t.Fatal("typingFunc not set on backend")
	}

	start := time.Now()
	tf(true)
	elapsed := time.Since(start)
	// Widened from 100ms: the wrapper's internal goroutine dispatch/select
	// can be delayed by scheduler jitter under host load even though the
	// downstream call itself is a no-op; this only needs to distinguish
	// "near-instant" from "hit the 2s typingFuncTimeout", not measure
	// precise overhead (#2000).
	if elapsed > 2*time.Second {
		t.Errorf("tf with fast downstream took %s — wrapper should be near-zero overhead", elapsed)
	}
}

func TestGet_PermissionPromptFuncRouting(t *testing.T) {
	t.Parallel()
	// Proves that SetPermissionPromptFunc is called on the backend, and when
	// invoked it both sets permission pending and calls the manager's func.
	var gotKey, gotReqID, gotText, gotSummary, gotAttachment string
	mgr, mocks := newTestManager(t, nil)
	mgr.PermissionPromptFunc = func(sk, reqID, text, summary, attachmentPath string, choices []delegator.PromptChoice) {
		gotKey = sk
		gotReqID = reqID
		gotText = text
		gotSummary = summary
		gotAttachment = attachmentPath
	}

	sk := "test-agent/c1"
	_, err := mgr.Get(context.Background(), sk)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mock := (*mocks)[0]
	mock.mu.Lock()
	ppf := mock.permPromptFunc
	mock.mu.Unlock()
	if ppf == nil {
		t.Fatal("permissionPromptFunc not set on backend")
	}

	ppf("req-1", "Allow edit?", "Edit foo.go", "plan.md", nil)

	if gotKey != sk {
		t.Errorf("sessionKey = %q, want %q", gotKey, sk)
	}
	if gotReqID != "req-1" {
		t.Errorf("requestID = %q, want %q", gotReqID, "req-1")
	}
	if gotText != "Allow edit?" {
		t.Errorf("text = %q, want %q", gotText, "Allow edit?")
	}
	if gotSummary != "Edit foo.go" {
		t.Errorf("summary = %q, want %q", gotSummary, "Edit foo.go")
	}
	if gotAttachment != "plan.md" {
		t.Errorf("attachmentPath = %q, want %q", gotAttachment, "plan.md")
	}

	// Permission should now be pending.
	if !mgr.IsPermissionPending(sk) {
		t.Error("permission should be pending after prompt")
	}
}

func TestGet_OnPermissionClearedCallback(t *testing.T) {
	t.Parallel()
	// Proves that the OnPermissionCleared callback on the backend correctly
	// clears the permission pending state in the manager.
	mgr, mocks := newTestManager(t, nil)
	sk := "test-agent/c1"

	_, err := mgr.Get(context.Background(), sk)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	// Set pending manually.
	mgr.SetPermissionPending(sk, true)
	if !mgr.IsPermissionPending(sk) {
		t.Fatal("should be pending")
	}

	// Fire the callback the backend would call.
	mock := (*mocks)[0]
	mock.mu.Lock()
	opc := mock.onPermCleared
	mock.mu.Unlock()
	if opc == nil {
		t.Fatal("onPermCleared not set on backend")
	}
	opc()

	if mgr.IsPermissionPending(sk) {
		t.Error("permission should be cleared after callback")
	}
}

func TestGet_OnSessionReadyPersistsUUID(t *testing.T) {
	t.Parallel()
	// Proves that the OnSessionReady callback persists the session UUID via
	// the SessionIndex.
	idx := newTestSessionIndex(t)
	mgr, mocks := newTestManager(t, idx)

	_, err := mgr.Get(context.Background(), "test-agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mock := (*mocks)[0]
	mock.mu.Lock()
	osr := mock.onSessionReady
	mock.mu.Unlock()
	if osr == nil {
		t.Fatal("onSessionReady not set on backend")
	}

	osr("new-session-uuid-42")

	val, err := idx.GetSessionMetadata("test-agent/c1", "cc_resume_id")
	if err != nil {
		t.Fatalf("GetSessionMetadata: %v", err)
	}
	if val != "new-session-uuid-42" {
		t.Errorf("persisted UUID = %q, want %q", val, "new-session-uuid-42")
	}
}

// A closing process can still report its session id: Claude Code does at every
// run and folded message, and runs its queued input after an interrupt. After a
// reset that report must not bring the dropped conversation back (#3513); a
// close that keeps the conversation still records it.
func TestSessionReadyWhileClosing(t *testing.T) {
	t.Parallel()
	const sk = "test-agent/c1"
	for _, tc := range []struct {
		name  string
		close func(*DelegatedManager)
		want  string
	}{
		{"reset", func(m *DelegatedManager) { m.ResetSession(sk) }, ""},
		{"bounce", func(m *DelegatedManager) { m.BounceSession(sk) }, "uuid-late"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			idx := newTestSessionIndex(t)
			mgr, mocks := newTestManager(t, idx)
			if _, err := mgr.Get(context.Background(), sk); err != nil {
				t.Fatalf("Get: %v", err)
			}
			mock := (*mocks)[0]
			mock.onSessionReady("uuid-old")
			mock.closeFn = func() error {
				mock.onSessionReady("uuid-late")
				return nil
			}
			tc.close(mgr)
			if !mock.wasClosed() {
				t.Fatal("the backend was not closed")
			}
			if got := mgr.loadResumeID(sk); got != tc.want {
				t.Errorf("resume ID after the close = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestResetSession_ClearsPermission(t *testing.T) {
	t.Parallel()
	// Proves that ResetSession unblocks any WaitForPermission waiters by
	// clearing the permission state before closing, and tells them the
	// backend closed.
	mgr, _ := newTestManager(t, nil)
	sk := "test-agent/c1"

	_, err := mgr.Get(context.Background(), sk)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mgr.SetPermissionPending(sk, true)

	waitErr := make(chan error, 1)
	go func() {
		waitErr <- mgr.WaitForPermission(context.Background(), sk)
	}()

	// Give the waiter time to block.
	time.Sleep(50 * time.Millisecond)

	mgr.ResetSession(sk)

	select {
	case err := <-waitErr:
		// The closed backend is not an answer (#3231): the waiter is told
		// its backend is gone instead of proceeding to write to it.
		if !errors.Is(err, delegator.ErrBackendClosed) {
			t.Fatalf("WaitForPermission after reset: %v, want ErrBackendClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForPermission did not unblock after ResetSession")
	}
}

func TestClose_ClearsPermissions(t *testing.T) {
	t.Parallel()
	// Proves that Close unblocks any WaitForPermission waiters on all backends.
	mgr, _ := newTestManager(t, nil)
	sk := "test-agent/c1"

	_, err := mgr.Get(context.Background(), sk)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	mgr.SetPermissionPending(sk, true)

	waitErr := make(chan error, 1)
	go func() {
		waitErr <- mgr.WaitForPermission(context.Background(), sk)
	}()

	time.Sleep(50 * time.Millisecond)

	mgr.Close()

	select {
	case err := <-waitErr:
		// The closed backend is not an answer (#3231): the waiter is told
		// its backend is gone instead of proceeding to write to it.
		if !errors.Is(err, delegator.ErrBackendClosed) {
			t.Fatalf("WaitForPermission after Close: %v, want ErrBackendClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("WaitForPermission did not unblock after Close")
	}
}

func TestGet_StartOptionsPassthrough(t *testing.T) {
	t.Parallel()
	// Proves that global StartOpts fields (WorkDir, SystemPrompt, Model) are
	// passed through to the backend, while Label and SessionKey are overridden.
	mgr, mocks := newTestManager(t, nil)
	mgr.StartOpts = delegator.StartOptions{
		WorkDir:      "/workspace",
		SystemPrompt: "You are helpful.",
		Model:        "opus",
	}

	_, err := mgr.Get(context.Background(), "agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	opts := (*mocks)[0].startOpts
	if opts.WorkDir != "/workspace" {
		t.Errorf("WorkDir = %q, want %q", opts.WorkDir, "/workspace")
	}
	if opts.SystemPrompt != "You are helpful." {
		t.Errorf("SystemPrompt = %q, want %q", opts.SystemPrompt, "You are helpful.")
	}
	if opts.Model != "opus" {
		t.Errorf("Model = %q, want %q", opts.Model, "opus")
	}
	if opts.Label != "agent-c1" {
		t.Errorf("Label = %q, want %q", opts.Label, "agent-c1")
	}
	if opts.SessionKey != "agent/c1" {
		t.Errorf("SessionKey = %q, want %q", opts.SessionKey, "agent/c1")
	}
}

func TestGet_SystemPromptFuncOverridesStatic(t *testing.T) {
	t.Parallel()
	// Part A (#828/#706): a non-nil SystemPromptFunc returning a non-empty
	// string takes precedence over the static SystemPrompt at session-start,
	// so a fresh session picks up character-file edits made after agent setup.
	mgr, mocks := newTestManager(t, nil)
	calls := 0
	mgr.StartOpts = delegator.StartOptions{
		WorkDir:      "/workspace",
		SystemPrompt: "STALE prompt frozen at setup",
		SystemPromptFunc: func(string) string {
			calls++
			return "FRESH prompt rebuilt from disk"
		},
	}

	_, err := mgr.Get(context.Background(), "agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if calls != 1 {
		t.Errorf("SystemPromptFunc called %d times, want 1 (once per session-start)", calls)
	}
	if got := (*mocks)[0].startOpts.SystemPrompt; got != "FRESH prompt rebuilt from disk" {
		t.Errorf("SystemPrompt = %q, want the rebuilt prompt (func should win over static)", got)
	}
}

func TestGet_SystemPromptFuncEmptyFallsBackToStatic(t *testing.T) {
	t.Parallel()
	// If SystemPromptFunc yields empty (e.g. a transient disk read failure),
	// the static SystemPrompt is preserved rather than shipping an empty prompt.
	mgr, mocks := newTestManager(t, nil)
	mgr.StartOpts = delegator.StartOptions{
		WorkDir:          "/workspace",
		SystemPrompt:     "STATIC fallback prompt",
		SystemPromptFunc: func(string) string { return "" },
	}

	_, err := mgr.Get(context.Background(), "agent/c1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got := (*mocks)[0].startOpts.SystemPrompt; got != "STATIC fallback prompt" {
		t.Errorf("SystemPrompt = %q, want the static fallback (empty func result must not clobber)", got)
	}
}

func TestBackendTurnInFlight(t *testing.T) {
	t.Parallel()
	// Proves BackendTurnInFlight reports the running backend's turnActive
	// (the signal the inbox uses to steer a follow-up into an adopted autonomous
	// run rather than dispatch a router-clobbering fresh turn, #1274) and is
	// non-creating: no live backend, or a stopped one, reports false.
	mgr := &DelegatedManager{AgentID: "test-agent", backends: map[string]*managedBackend{}}

	if mgr.BackendTurnInFlight("test-agent/absent") {
		t.Error("absent session: want false")
	}

	mgr.backends["test-agent/stopped"] = &managedBackend{
		be:         &mockBackendDM{running: false, turnInFlight: true},
		sessionKey: "test-agent/stopped",
	}
	if mgr.BackendTurnInFlight("test-agent/stopped") {
		t.Error("stopped backend: want false (non-creating / not live)")
	}

	mgr.backends["test-agent/idle"] = &managedBackend{
		be:         &mockBackendDM{running: true, turnInFlight: false},
		sessionKey: "test-agent/idle",
	}
	if mgr.BackendTurnInFlight("test-agent/idle") {
		t.Error("running idle backend: want false")
	}

	mgr.backends["test-agent/active"] = &managedBackend{
		be:         &mockBackendDM{running: true, turnInFlight: true},
		sessionKey: "test-agent/active",
	}
	if !mgr.BackendTurnInFlight("test-agent/active") {
		t.Error("running in-flight backend: want true")
	}
}

func TestLoadResumeID_NilIndex(t *testing.T) {
	t.Parallel()
	// Proves that loadResumeID returns empty string when SessionIndex is nil.
	mgr := &DelegatedManager{}
	if got := mgr.loadResumeID("any/key"); got != "" {
		t.Errorf("loadResumeID = %q, want empty", got)
	}
}

func TestSaveResumeID_NilIndex(t *testing.T) {
	t.Parallel()
	// Proves that saveResumeID is a no-op when SessionIndex is nil (no panic).
	mgr := &DelegatedManager{}
	mgr.saveResumeID("any/key", "some-uuid") // should not panic
}

func TestSaveResumeID_EmptySessionID(t *testing.T) {
	t.Parallel()
	// Proves that saveResumeID is a no-op when sessionID is empty.
	idx := newTestSessionIndex(t)
	mgr := &DelegatedManager{
		SessionIndex: idx,
		AgentID:      "test-agent",
	}
	mgr.saveResumeID("any/key", "") // should not panic or write

	val, _ := idx.GetAgentMetadata("test-agent", "cc_session:any/key")
	if val != "" {
		t.Errorf("expected no value saved, got %q", val)
	}
}

func TestClearResumeID(t *testing.T) {
	t.Parallel()
	// Proves that clearResumeID removes the stored session UUID so subsequent
	// loads return empty.
	idx := newTestSessionIndex(t)
	mgr := &DelegatedManager{AgentID: "test-agent", SessionIndex: idx}

	base := "test-agent/c1"
	mgr.saveResumeID(base, "some-uuid")
	if got := mgr.loadResumeID(base); got != "some-uuid" {
		t.Fatalf("loadResumeID before clear = %q, want %q", got, "some-uuid")
	}

	mgr.clearResumeID(base)
	if got := mgr.loadResumeID(base); got != "" {
		t.Errorf("loadResumeID after clear = %q, want empty", got)
	}
}

func TestClearResumeID_NilIndex(t *testing.T) {
	t.Parallel()
	// Proves that clearResumeID is a no-op when SessionIndex is nil.
	mgr := &DelegatedManager{AgentID: "test-agent"}
	mgr.clearResumeID("test-agent/c1") // should not panic
}

func TestRemapSession_MovesBackendAndResumeID(t *testing.T) {
	t.Parallel()
	// Proves that RemapSession moves both the live backend map entry and the
	// persisted cc_resume_id row from oldKey to newKey, leaving the old key
	// clean — the primitive the reflection-branch handoff is built on.
	idx := newTestSessionIndex(t)
	mgr, _ := newTestManager(t, idx)

	oldKey := "test-agent/c1"
	newKey := "test-agent/c1/b1700000000"

	be, err := mgr.Get(context.Background(), oldKey)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	mgr.saveResumeID(oldKey, "resume-uuid-123")

	mgr.RemapSession(oldKey, newKey)

	if _, ok := mgr.getManaged(oldKey); ok {
		t.Error("backend still mapped under old key after remap")
	}
	mb, ok := mgr.getManaged(newKey)
	if !ok {
		t.Fatal("backend not mapped under new key after remap")
	}
	if mb.be != be {
		t.Error("remapped entry is not the same backend instance")
	}
	if mb.sessionKey != newKey {
		t.Errorf("managed sessionKey = %q, want %q (reply routing must follow the new key)", mb.sessionKey, newKey)
	}

	if got := mgr.loadResumeID(newKey); got != "resume-uuid-123" {
		t.Errorf("resume ID under new key = %q, want resume-uuid-123", got)
	}
	if got := mgr.loadResumeID(oldKey); got != "" {
		t.Errorf("resume ID under old key = %q, want empty after remap", got)
	}
}

func TestRemapSession_ReattachesDeliveryToNewKey(t *testing.T) {
	t.Parallel()
	// Proves RemapSession re-points session-scoped delivery (SessionEvents) from
	// oldKey to newKey. SessionEvents are bound to a router keyed by the string
	// captured at acquisition (#1068 — attached once, never per turn); without a
	// re-attach the backend keeps emitting into oldKey's router while the branch
	// turn that now drives it registers its (NopSink) sink on newKey's router,
	// so session-end reflection/memory text leaks through oldKey's late-delivery
	// fallback to the app instead of being suppressed.
	idx := newTestSessionIndex(t)
	mgr, _ := newTestManager(t, idx)

	var mu sync.Mutex
	var attaches []string // sessionKeys AttachDelivery was called with, in order
	mgr.AttachDelivery = func(_ delegator.Delegator, sk string) {
		mu.Lock()
		attaches = append(attaches, sk)
		mu.Unlock()
	}

	oldKey := "test-agent/c1"
	newKey := "test-agent/c1/b1700000000"

	if _, err := mgr.Get(context.Background(), oldKey); err != nil {
		t.Fatalf("Get: %v", err)
	}
	mgr.RemapSession(oldKey, newKey)

	mu.Lock()
	defer mu.Unlock()
	// First attach is acquisition (oldKey); the remap must add a second for newKey.
	if len(attaches) < 2 {
		t.Fatalf("AttachDelivery called %d time(s) %v, want a re-attach after remap", len(attaches), attaches)
	}
	if last := attaches[len(attaches)-1]; last != newKey {
		t.Errorf("last AttachDelivery key = %q, want %q (delivery must follow the backend to the new key)", last, newKey)
	}
}

func TestRemapSession_NoOpGuards(t *testing.T) {
	t.Parallel()
	// Proves that RemapSession does nothing when oldKey == newKey or newKey is
	// empty — the backend stays where it is and the resume ID row is untouched.
	idx := newTestSessionIndex(t)
	mgr, _ := newTestManager(t, idx)

	key := "test-agent/c1"
	if _, err := mgr.Get(context.Background(), key); err != nil {
		t.Fatalf("Get: %v", err)
	}
	mgr.saveResumeID(key, "resume-uuid-123")

	mgr.RemapSession(key, key)
	mgr.RemapSession(key, "")

	if _, ok := mgr.getManaged(key); !ok {
		t.Error("backend lost after no-op remaps")
	}
	if got := mgr.loadResumeID(key); got != "resume-uuid-123" {
		t.Errorf("resume ID = %q, want resume-uuid-123 after no-op remaps", got)
	}
}

func TestSessionEnd_FreshBridgePathDiffersFromRemapped(t *testing.T) {
	t.Parallel()
	// #1120 end-to-end: on /reset the live backend is remapped onto a branch key
	// (to finish memory formation in the background) while a fresh backend takes
	// over the original key. Their exec bridges must NOT share a socket path — if
	// they did, reaping the dying branch would close the fresh session's bridge
	// and kill its foci_* tools.
	idx := newTestSessionIndex(t)
	mgr, _ := newTestManager(t, idx)
	mgr.StartOpts.ExecRegistry = tools.NewRegistry() // wire bridges for this test

	rootKey := "test-agent/c1"
	branchKey := "test-agent/c1/b1700000000"

	if _, err := mgr.Get(context.Background(), rootKey); err != nil {
		t.Fatalf("Get(root): %v", err)
	}
	mbOld, ok := mgr.getManaged(rootKey)
	if !ok || mbOld.bridge == nil {
		t.Fatal("root backend has no exec bridge — ExecRegistry not wired")
	}
	oldSock := mbOld.bridge.SockPath()

	// /reset: remap the live backend onto the branch key (background memory)...
	mgr.RemapSession(rootKey, branchKey)
	// ...and a fresh backend takes over the original key.
	if _, err := mgr.Get(context.Background(), rootKey); err != nil {
		t.Fatalf("Get(root, fresh): %v", err)
	}
	mbFresh, ok := mgr.getManaged(rootKey)
	if !ok || mbFresh.bridge == nil {
		t.Fatal("fresh backend has no exec bridge")
	}
	freshSock := mbFresh.bridge.SockPath()

	if freshSock == oldSock {
		t.Fatalf("fresh session bridge %q matches the remapped backend's %q — reaping the branch would kill the live session's tools (#1120)", freshSock, oldSock)
	}
}

func TestGet_RetryAfterInitDeath(t *testing.T) {
	t.Parallel()
	// Proves that when a backend starts successfully but dies during init
	// (WaitReady fails + IsRunning returns false) and a resume ID was used,
	// the manager clears the stale resume ID and retries without --resume.
	idx := newTestSessionIndex(t)

	var callCount atomic.Int32
	mgr := &DelegatedManager{
		NewBackend: func() (delegator.Delegator, error) {
			n := int(callCount.Add(1))
			be := &mockBackendDM{running: true}
			if n == 1 {
				// First backend: simulate dying during init.
				// WaitReady returns error, IsRunning returns false.
				be.waitReadyErr = context.DeadlineExceeded
				be.running = false // dead after Start returns
			}
			// Second backend: healthy.
			return be, nil
		},
		StartOpts:    delegator.StartOptions{WorkDir: t.TempDir()},
		AgentID:      "test-agent",
		SessionIndex: idx,
		IdleTimeout:  time.Hour,
	}
	t.Cleanup(func() { mgr.Close() })

	// Seed a resume ID.
	base := "test-agent/c222"
	if err := idx.SetSessionMetadata(base, "cc_resume_id", "stale-uuid"); err != nil {
		t.Fatalf("SetSessionMetadata: %v", err)
	}

	be, err := mgr.Get(context.Background(), base)
	if err != nil {
		t.Fatalf("Get should succeed after retry: %v", err)
	}
	if be == nil {
		t.Fatal("Get returned nil backend")
	}

	// Should have created 2 backends: first died, second succeeded.
	if got := int(callCount.Load()); got != 2 {
		t.Errorf("expected 2 NewBackend calls, got %d", got)
	}

	// The stale resume ID should have been cleared.
	if got := mgr.loadResumeID(base); got != "" {
		t.Errorf("resume ID should be cleared after init death retry, got %q", got)
	}
}

func TestGet_NoRetryAfterInitDeath_WithoutResumeID(t *testing.T) {
	t.Parallel()
	// Proves that when a backend dies during init but no resume ID was used,
	// no retry is attempted (there's nothing to clear).
	var callCount atomic.Int32
	mgr := &DelegatedManager{
		NewBackend: func() (delegator.Delegator, error) {
			callCount.Add(1)
			be := &mockBackendDM{
				running:      false, // dead
				waitReadyErr: context.DeadlineExceeded,
			}
			return be, nil
		},
		StartOpts:   delegator.StartOptions{WorkDir: t.TempDir()},
		AgentID:     "test-agent",
		IdleTimeout: time.Hour,
	}
	t.Cleanup(func() { mgr.Close() })

	// No resume ID stored — no retry should happen.
	_, err := mgr.Get(context.Background(), "test-agent/c333")
	if err != nil {
		t.Fatalf("Get should not error (proceeds anyway): %v", err)
	}

	if got := int(callCount.Load()); got != 1 {
		t.Errorf("expected 1 NewBackend call (no retry), got %d", got)
	}
}

func TestSetBackendCallbacks(t *testing.T) {
	t.Parallel()
	// Proves that setBackendCallbacks wires up callback types on a backend.
	var typingKey string
	var typingState bool

	mgr := &DelegatedManager{
		AgentID: "test-agent",
		TypingFunc: func(sk string, typing bool, _ *TypingStage) {
			typingKey = sk
			typingState = typing
		},
	}

	be := &mockBackendDM{running: true}
	mb := &managedBackend{be: be, sessionKey: "test-agent/c1"}
	mgr.setBackendCallbacks(mb)

	be.mu.Lock()
	tf := be.typingFunc
	osr := be.onSessionReady
	opc := be.onPermCleared
	be.mu.Unlock()

	if tf == nil {
		t.Fatal("typingFunc not set")
	}
	tf(true)
	if typingKey != "test-agent/c1" || !typingState {
		t.Errorf("typingFunc routed to key=%q state=%v", typingKey, typingState)
	}

	if osr == nil {
		t.Fatal("onSessionReady not set")
	}

	if opc == nil {
		t.Fatal("onPermCleared not set")
	}
}

// TestRegisterPromptCancelListener_Routing proves that
// DelegatedManager.RegisterPromptCancelListener routes through to the
// session's backend so per-prompt cancel listeners installed by the platform
// layer reach the right ccstream backend instance. This replaces the
// pre-Phase-2 PermissionCancelFunc global-callback chain.
func TestRegisterPromptCancelListener_Routing(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	mgr, mocks := newTestManager(t, idx)

	if _, err := mgr.Get(context.Background(), "sk-cancel"); err != nil {
		t.Fatalf("Get: %v", err)
	}

	called := 0
	var gotReason string
	mgr.RegisterPromptCancelListener("sk-cancel", "req-9", func(reason string) {
		called++
		gotReason = reason
	})

	// Inspect the mock backend's recorded listener and fire it.
	be := (*mocks)[0]
	be.mu.Lock()
	listeners := be.cancelListeners["req-9"]
	be.mu.Unlock()
	if len(listeners) != 1 {
		t.Fatalf("listener count for req-9 = %d, want 1", len(listeners))
	}
	listeners[0]("tool request cancelled by follow-up message")

	if called != 1 {
		t.Errorf("listener called %d times, want 1", called)
	}
	if gotReason == "" {
		t.Error("reason not propagated to listener")
	}
}

// TestRegisterPromptCancelListener_UnknownSession proves that registering a
// listener for a session that has no managed backend is a silent no-op.
func TestRegisterPromptCancelListener_UnknownSession(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	mgr, _ := newTestManager(t, idx)

	// No panic, no error — just no-op.
	mgr.RegisterPromptCancelListener("nonexistent-sk", "req-x", func(string) {
		t.Error("listener should not fire for unknown session")
	})
}

func TestCacheTTL(t *testing.T) {
	t.Parallel()
	mgr, _ := newTestManager(t, nil)

	mgr.Spec.CacheTTL = time.Hour
	if got := mgr.CacheTTL("test-agent/c1"); got != 0 {
		t.Errorf("no live backend: got %v, want 0", got)
	}
	mgr.Spec.CacheTTL = 0

	if _, err := mgr.Get(context.Background(), "test-agent/c1"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got := mgr.CacheTTL("test-agent/c1"); got != 0 {
		t.Errorf("backend reporting 0: got %v, want 0", got)
	}

	mgr.Spec.CacheTTL = time.Hour
	if got := mgr.CacheTTL("test-agent/c1"); got != time.Hour {
		t.Errorf("backend reporting 1h: got %v, want 1h", got)
	}
}

// contains is a test helper that checks if a string contains a substring.
func contains(s, sub string) bool {
	return len(s) >= len(sub) && searchString(s, sub)
}

func searchString(s, sub string) bool {
	for i := 0; i <= len(s)-len(sub); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// TestResumeMissedNotice pins the wording rule: retention is blamed only when
// the last use is known and older than the retention period; every other
// case is a plain not-found.
func TestResumeMissedNotice(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 9, 9, 0, 0, 0, time.UTC)
	old := now.Add(-31 * 24 * time.Hour)
	recent := now.Add(-2 * 24 * time.Hour)
	const day30 = 30 * 24 * time.Hour
	cases := []struct {
		name      string
		lastUse   time.Time
		known     bool
		retention time.Duration
		wantMaybe bool
	}{
		{"idle past retention", old, true, day30, true},
		{"used within retention", recent, true, day30, false},
		{"last use unknown", time.Time{}, false, day30, false},
		{"retention unknown", old, true, 0, false},
	}
	for _, c := range cases {
		got := resumeMissedNotice("uuid-1", c.lastUse, c.known, c.retention, now)
		if !contains(got, "uuid-1") || !contains(got, "not found") || !contains(got, "Starting fresh") {
			t.Errorf("%s: notice missing fixed parts: %q", c.name, got)
		}
		if hasMaybe := contains(got, "retention"); hasMaybe != c.wantMaybe {
			t.Errorf("%s: mentions retention = %v, want %v: %q", c.name, hasMaybe, c.wantMaybe, got)
		}
		if c.wantMaybe && !contains(got, "2026-08-09") {
			t.Errorf("%s: retention notice should name the last-use date: %q", c.name, got)
		}
	}
}

// TestGet_ResumeFallback_NoticeUsesLastUse proves the manager feeds LastUseFunc
// and ResumeRetention into the notice on the real fallback path.
func TestGet_ResumeFallback_NoticeUsesLastUse(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	var callCount int
	var noticeText string
	mgr := &DelegatedManager{
		NewBackend: func() (delegator.Delegator, error) {
			callCount++
			be := &mockBackendDM{running: true}
			if callCount == 1 {
				be.startErr = errors.New("stale session")
			}
			return be, nil
		},
		StartOpts:        delegator.StartOptions{WorkDir: t.TempDir()},
		AgentID:          "test-agent",
		SessionIndex:     idx,
		IdleTimeout:      time.Hour,
		SystemNoticeFunc: func(_, text string) { noticeText = text },
		LastUseFunc:      func(string) (time.Time, bool) { return time.Now().Add(-45 * 24 * time.Hour), true },
		Spec:             delegator.Spec{ResumeRetention: func(map[string]string) time.Duration { return 30 * 24 * time.Hour }},
	}
	t.Cleanup(func() { mgr.Close() })
	base := "test-agent/c222"
	if err := idx.SetSessionMetadata(base, "cc_resume_id", "stale-uuid"); err != nil {
		t.Fatalf("SetSessionMetadata: %v", err)
	}
	if _, err := mgr.Get(context.Background(), base); err != nil {
		t.Fatalf("Get should succeed after retry: %v", err)
	}
	if !contains(noticeText, "retention") || !contains(noticeText, "stale-uuid") {
		t.Errorf("notice should blame retention for a 45-day-idle session, got: %q", noticeText)
	}
}

// TestGet_QuestionPromptFuncRouting proves the manager wires
// QuestionPromptFunc to a backend that implements QuestionPromptSetter
// (#2275): the installed function receives the backend's CURRENT session key
// and does the same SetPermissionPending bookkeeping as the permission one,
// so a blocking question still gates WaitForPermission.
func TestGet_QuestionPromptFuncRouting(t *testing.T) {
	t.Parallel()
	var gotKey, gotReqID, gotText string
	mgr, mocks := newTestManager(t, nil)
	mgr.QuestionPromptFunc = func(sk, reqID, text, summary, attachmentPath string, choices []delegator.PromptChoice) {
		gotKey = sk
		gotReqID = reqID
		gotText = text
	}

	sk := "test-agent/c1"
	if _, err := mgr.Get(context.Background(), sk); err != nil {
		t.Fatalf("Get: %v", err)
	}

	mock := (*mocks)[0]
	mock.mu.Lock()
	qf := mock.questionFunc
	mock.mu.Unlock()
	if qf == nil {
		t.Fatal("question prompt func not set on backend implementing QuestionPromptSetter")
	}

	qf("req-q1", "Which colour?", "", "", nil)

	if gotKey != sk {
		t.Errorf("sessionKey = %q, want %q", gotKey, sk)
	}
	if gotReqID != "req-q1" {
		t.Errorf("requestID = %q, want %q", gotReqID, "req-q1")
	}
	if gotText != "Which colour?" {
		t.Errorf("text = %q, want %q", gotText, "Which colour?")
	}
	// Same bookkeeping as a permission prompt: pending gates WaitForPermission
	// while the question is outstanding.
	if !mgr.IsPermissionPending(sk) {
		t.Error("permission should be pending after a question prompt (shared pending gate)")
	}
}

// TestGet_QuestionPromptFuncSkippedWithoutSetter proves a backend that does
// NOT implement delegator.QuestionPromptSetter is left alone when
// QuestionPromptFunc is set: no panic, no wiring — that backend keeps
// presenting its questions through the permission function (#2275).
func TestGet_QuestionPromptFuncSkippedWithoutSetter(t *testing.T) {
	t.Parallel()
	called := false
	mgr := &DelegatedManager{
		NewBackend: func() (delegator.Delegator, error) {
			return &mockBackendDT{}, nil // implements Delegator, not QuestionPromptSetter
		},
		StartOpts:   delegator.StartOptions{WorkDir: t.TempDir()},
		AgentID:     "test-agent",
		IdleTimeout: time.Hour,
		QuestionPromptFunc: func(sk, reqID, text, summary, attachmentPath string, choices []delegator.PromptChoice) {
			called = true
		},
	}
	t.Cleanup(func() { mgr.Close() })

	if _, err := mgr.Get(context.Background(), "test-agent/c1"); err != nil {
		t.Fatalf("Get: %v", err)
	}
	if called {
		t.Error("QuestionPromptFunc should not be invoked merely by wiring; the setter is absent")
	}
}
