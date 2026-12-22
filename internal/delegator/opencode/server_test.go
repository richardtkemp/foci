package opencode

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"foci/internal/procx"
)

// stubBinary returns the absolute path to testdata/opc-stub. Tests pass
// this via serverConfig.binaryPath so Server.Start launches the stub
// instead of looking up "opencode" via $PATH.
//
// Absolute (not "testdata/opc-stub") because Server.Start sets cmd.Dir
// to the agent's workdir, and the kernel resolves a relative binary
// path against cmd.Dir — not the test's CWD. An absolute path makes the
// binary resolvable regardless of subprocess workdir.
func stubBinary(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	return filepath.Join(wd, "testdata", "opc-stub")
}

// newTestServer returns a Server configured to use the opc-stub binary,
// ready to be passed to Start (or for tests to drive directly).
func newTestServer(t *testing.T, agentID string) *Server {
	t.Helper()
	return newServer(agentID, serverConfig{
		workDir:    t.TempDir(),
		binaryPath: stubBinary(t),
		hostname:   "127.0.0.1",
		port:       0,
	})
}

// ---------------------------------------------------------------------------
// Start
// ---------------------------------------------------------------------------

func TestServer_Start_LaunchesSubprocess(t *testing.T) {
	// Verifies the launch path: Start spawns the stub subprocess, the
	// health probe fails (stub doesn't serve HTTP), and Start tears down
	// + reaps the subprocess on its way out. The error must mention the
	// probe so we know the launch actually ran.
	srv := newTestServer(t, "agent-launch")
	// The stub ignores dispose, so the courtesy wait before SIGTERM is pure
	// delay in this test (#2540); the teardown under test is the SIGTERM and
	// reap that follow it.
	srv.closeGracefulWait = 10 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	err := srv.Start(ctx)
	if err == nil {
		t.Fatal("Start should fail — stub doesn't serve HTTP")
	}
	if !strings.Contains(err.Error(), "health probe") &&
		!strings.Contains(err.Error(), "context deadline exceeded") {
		t.Errorf("err = %v, want it to mention health probe or ctx deadline", err)
	}

	// Subprocess must be reaped by Start's tear-down.
	select {
	case <-srv.done:
	case <-time.After(2 * time.Second):
		t.Fatal("subprocess not reaped after Start failure")
	}
}

func TestServer_Start_PicksFreePort(t *testing.T) {
	// Verifies pickFreePort returns distinct ports across calls. The
	// kernel's bind(0) allocator gives unique ports; this test pins that
	// behaviour so a regression (e.g. hardcoded port) fails loudly.
	//
	// #1461: pickFreePort itself closes its probe listener before
	// returning (so the caller can hand the port to a subprocess), which
	// means a freshly-returned port is immediately free again. Under the
	// full parallel suite, dozens of OTHER packages are concurrently
	// doing the same bind(0)-then-close dance (httptest servers, other
	// pickFreePort callers, ...); with enough of that churn the kernel
	// can hand the exact port we just released to a concurrent caller,
	// who frees it again in time for a LATER iteration of THIS loop to
	// draw it a second time — a real, reproduced-under-load duplicate,
	// not a hardcoded-port regression. (Verified: a standalone harness
	// mirroring this loop against 64 goroutines hammering pickFreePort
	// hit ~0.76% duplicate-within-10-draws without the pin below, 0/32000
	// with it.) Fix: pin every port we're handed by re-listening on it
	// immediately, so nothing else can be assigned it until we release it
	// — the assertion no longer depends on system-wide port-churn timing.
	seen := make(map[int]bool)
	var pins []net.Listener
	defer func() {
		for _, l := range pins {
			_ = l.Close()
		}
	}()
	for i := 0; i < 10; i++ {
		p, err := pickFreePort("127.0.0.1")
		if err != nil {
			t.Fatalf("pickFreePort: %v", err)
		}
		if seen[p] {
			t.Errorf("port %d returned twice", p)
		}
		seen[p] = true

		pin, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			t.Fatalf("pin port %d: %v", p, err)
		}
		pins = append(pins, pin)
	}
}

func TestServer_HealthProbe_HappyPath(t *testing.T) {
	// Verifies the probe's happy path against a real httptest.Server.
	// Tests the GET /global/health + JSON decode + healthy==true check
	// without needing a subprocess.
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"healthy": true, "version": "test"}`)
	}))
	defer hs.Close()

	srv := &Server{baseURL: hs.URL}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := srv.healthProbe(ctx); err != nil {
		t.Fatalf("healthProbe: %v", err)
	}
}

func TestServer_HealthProbe_Timeout(t *testing.T) {
	// Verifies healthProbe surfaces ctx.DeadlineExceeded when the server
	// never responds 200. Stub returns 500 forever.
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer hs.Close()

	srv := &Server{baseURL: hs.URL}
	prev := healthProbeInterval
	healthProbeInterval = 10 * time.Millisecond
	defer func() { healthProbeInterval = prev }()

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := srv.healthProbe(ctx); err == nil {
		t.Fatal("healthProbe should have timed out")
	}
}

func TestServer_HealthProbe_SubprocessDeath(t *testing.T) {
	// Verifies healthProbe returns early when the subprocess dies (rather
	// than waiting for ctx). We simulate death by closing srv.done.
	hs := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		time.Sleep(time.Minute) // hang
	}))
	defer hs.Close()

	srv := &Server{baseURL: hs.URL}
	srv.done = make(chan struct{})
	go func() {
		time.Sleep(20 * time.Millisecond)
		close(srv.done)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.healthProbe(ctx); err == nil {
		t.Fatal("healthProbe should have returned an error on subprocess death")
	}
}

// ---------------------------------------------------------------------------
// Close
// ---------------------------------------------------------------------------

func TestServer_buildCmdEnv_IncludesExtraEnv(t *testing.T) {
	// Verifies the subprocess environment includes the exec bridge's
	// BASH_ENV + FOCI_SOCK so the LLM can call foci_todo etc. via the
	// bash tool. Also verifies OPENCODE_SERVER_PASSWORD is present when
	// set. Tests the env-building logic without spawning a subprocess.
	srv := &Server{
		serverPassword: "s3cret",
		extraEnv: map[string]string{
			"BASH_ENV":  "/tmp/foci_funcs.sh",
			"FOCI_SOCK": "/tmp/foci_sock",
		},
	}
	env := srv.buildCmdEnv()

	has := func(prefix string) bool {
		for _, e := range env {
			if strings.HasPrefix(e, prefix) {
				return true
			}
		}
		return false
	}

	if !has("BASH_ENV=/tmp/foci_funcs.sh") {
		t.Error("BASH_ENV missing from subprocess env — exec bridge won't work")
	}
	if !has("FOCI_SOCK=/tmp/foci_sock") {
		t.Error("FOCI_SOCK missing from subprocess env — exec bridge won't work")
	}
	if !has("OPENCODE_SERVER_PASSWORD=s3cret") {
		t.Error("OPENCODE_SERVER_PASSWORD missing from subprocess env")
	}
}

func TestServer_buildCmdEnv_NoExtraEnv(t *testing.T) {
	// Verifies buildCmdEnv works with no extraEnv (the default — no exec
	// bridge configured, or pre-Step-17 behaviour).
	srv := &Server{}
	env := srv.buildCmdEnv()
	// Should have at least the parent process's env (PATH etc.).
	if len(env) == 0 {
		t.Error("buildCmdEnv returned empty env")
	}
	// Should NOT have BASH_ENV or FOCI_SOCK.
	for _, e := range env {
		if strings.HasPrefix(e, "BASH_ENV=") || strings.HasPrefix(e, "FOCI_SOCK=") {
			t.Errorf("unexpected exec bridge env var in default buildCmdEnv: %s", e)
		}
	}
}

// TestServer_buildCmdEnv_NpmAuditOff (#3451): npm's audit is off for the
// opencode server even when the operator's environment turns it on, and a
// per-agent backend_config.env value wins.
func TestServer_buildCmdEnv_NpmAuditOff(t *testing.T) {
	t.Setenv("npm_config_audit", "true")
	if got := lastEnvValue((&Server{}).buildCmdEnv(), "npm_config_audit"); got != "false" {
		t.Errorf("npm_config_audit = %q, want false: a new agent's first session times out", got)
	}
	s := &Server{extraEnv: map[string]string{"npm_config_audit": "true"}}
	if got := lastEnvValue(s.buildCmdEnv(), "npm_config_audit"); got != "true" {
		t.Errorf("npm_config_audit = %q, want the per-agent true", got)
	}
}

// fakeBash points lookBash at a fixed path (or a lookup failure) for one test.
func fakeBash(t *testing.T, path string, err error) {
	t.Helper()
	old := lookBash
	t.Cleanup(func() { lookBash = old })
	lookBash = func() (string, error) { return path, err }
}

func TestServer_buildCmdEnv_ZshShellBecomesBash(t *testing.T) {
	// #2601: on macOS the operator SHELL is zsh, opencode's bash tool runs
	// $SHELL, and zsh never reads BASH_ENV, so every foci_* call failed.
	t.Setenv("SHELL", "/bin/zsh")
	fakeBash(t, "/opt/x/bash", nil)
	env := (&Server{}).buildCmdEnv()
	if got := lastEnvValue(env, "SHELL"); got != "/opt/x/bash" {
		t.Errorf("SHELL = %q, want /opt/x/bash: opencode's bash tool would run zsh and miss BASH_ENV", got)
	}
}

func TestServer_buildCmdEnv_BashShellUnchanged(t *testing.T) {
	// Linux: SHELL is already bash, so the env is left exactly as it was.
	t.Setenv("SHELL", "/bin/bash")
	fakeBash(t, "/opt/x/bash", nil)
	env := (&Server{}).buildCmdEnv()
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, "SHELL=") {
			n++
		}
	}
	if got := lastEnvValue(env, "SHELL"); got != "/bin/bash" || n != 1 {
		t.Errorf("SHELL = %q across %d entries, want the operator's /bin/bash once", got, n)
	}
}

func TestServer_buildCmdEnv_ExtraEnvShellWins(t *testing.T) {
	// A per-agent backend_config.env SHELL overrides foci's bash default.
	t.Setenv("SHELL", "/bin/zsh")
	fakeBash(t, "/opt/x/bash", nil)
	env := (&Server{extraEnv: map[string]string{"SHELL": "/usr/local/bin/fish"}}).buildCmdEnv()
	if got := lastEnvValue(env, "SHELL"); got != "/usr/local/bin/fish" {
		t.Errorf("SHELL = %q, want the per-agent /usr/local/bin/fish", got)
	}
}

func TestServer_buildCmdEnv_NoBashKeepsShell(t *testing.T) {
	// No bash on the operator PATH: leave SHELL alone rather than name a
	// shell that cannot run.
	t.Setenv("SHELL", "/bin/zsh")
	fakeBash(t, "", os.ErrNotExist)
	env := (&Server{}).buildCmdEnv()
	if got := lastEnvValue(env, "SHELL"); got != "/bin/zsh" {
		t.Errorf("SHELL = %q, want the operator's /bin/zsh", got)
	}
}

func TestServer_Close_NotStarted(t *testing.T) {
	// Verifies Close on a never-Started Server is a no-op (no panic).
	srv := newTestServer(t, "agent-nostart")
	if err := srv.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

func TestServer_Close_Idempotent(t *testing.T) {
	// Verifies the closeOnce gate: multiple Close calls are safe.
	srv := newTestServer(t, "agent-idempotent")
	for i := 0; i < 3; i++ {
		if err := srv.Close(); err != nil {
			t.Errorf("Close[%d]: %v", i, err)
		}
	}
}

func TestServer_Close_BoundedWait(t *testing.T) {
	// Verifies Close returns within bounded time even when the subprocess
	// ignores SIGTERM. We launch a stub that ignores signals by setting
	// OPC_STUB_EXIT_CODE=0 — wait, that exits immediately. Instead we
	// launch a plain sleep that won't catch SIGTERM, forcing SIGKILL.
	//
	// Shrink the timeouts so the test runs fast. The assertion is that
	// Close returns well under 2s.
	srv := newTestServer(t, "agent-bounded")
	srv.closeGracefulWait = 200 * time.Millisecond
	srv.closeSigtermWait = 200 * time.Millisecond
	srv.closeSigkillWait = 200 * time.Millisecond
	if err := launchStubDirectly(t, srv); err != nil {
		t.Fatalf("launchStubDirectly: %v", err)
	}

	start := time.Now()
	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	elapsed := time.Since(start)

	// Bound: graceful + sigterm + sigkill ≈ 600ms with shrunk timeouts, plus
	// real signal delivery and process-reap syscalls (this is a genuine
	// subprocess, not a stub struct). What this guards against is Close
	// hanging forever — not landing within a tight multiple of the shrunk
	// worst-case, which scheduler/syscall jitter under a loaded host (other
	// agents' builds, lint, clickhouse) can blow through even when nothing
	// is actually stuck. A generous multiple with a seconds floor keeps the
	// "must terminate" guarantee without that fragility (mirrors ccstream's
	// TestClose_BoundedWaitWhenWaiterStalls, #1978).
	worst := srv.closeGracefulWait + srv.closeSigtermWait + srv.closeSigkillWait
	margin := 20 * worst
	if margin < 2*time.Second {
		margin = 2 * time.Second
	}
	if elapsed > margin {
		t.Errorf("Close took %s; expected bounded (~%s ceiling, worst-case ~%s)", elapsed, margin, worst)
	}
	select {
	case <-srv.done:
	case <-time.After(margin):
		t.Error("subprocess not reaped after Close")
	}
}

func TestServer_Close_GracefulDisposeBeforeSIGTERM(t *testing.T) {
	// Verifies the kill ladder's first rung: Close POSTs /instance/dispose
	// while the subprocess is still alive, and only THEN signals it with
	// SIGTERM. The Server must be genuinely started (s.cmd set) — a bare
	// struct literal makes closeInner return at its `!started` guard before
	// either rung runs, which is how this test once passed with the dispose
	// POST deleted (#2001).
	//
	// The subprocess is a plain `sleep`: default SIGTERM disposition, so it
	// dies the instant it is signalled and its wait status names the signal.
	// That makes both halves observable without any shell trap latency:
	//   - "dispose came first": when the POST arrives, the process must not
	//     have died. Close is blocked inside that POST, so under the correct
	//     ordering the process CANNOT die while the handler holds it — the
	//     handler's window only bounds how long a wrong ordering (SIGTERM
	//     already sent) gets to show itself; it can never fail the good arm.
	//   - "SIGTERM followed": the process's exit status is signal SIGTERM,
	//     i.e. the ladder reached rung 3 rather than dying some other way.
	srv := newTestServer(t, "agent-dispose")
	// The courtesy wait after dispose is pure delay here (sleep ignores
	// dispose); shrink it. The SIGTERM/SIGKILL waits keep their defaults so
	// a loaded host can't push a SIGTERM death past closeSigtermWait into
	// the SIGKILL rung.
	srv.closeGracefulWait = 50 * time.Millisecond

	if err := launchDirectly(t, srv, "sleep", "600"); err != nil {
		t.Fatalf("launchDirectly: %v", err)
	}

	// Captured before the handler exists, so its reads are ordered after the
	// write by goroutine creation rather than by the socket (invisible to -race).
	procDone := srv.done

	var (
		mu                sync.Mutex
		disposeCalls      int
		diedBeforeDispose bool
	)
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/instance/dispose" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		died := false
		select {
		case <-procDone:
			died = true
		case <-time.After(300 * time.Millisecond):
		}
		mu.Lock()
		disposeCalls++
		if died {
			diedBeforeDispose = true
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer hs.Close()
	srv.baseURL = hs.URL

	if err := srv.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-srv.done:
	case <-time.After(10 * time.Second):
		t.Fatal("subprocess not reaped after Close")
	}

	mu.Lock()
	defer mu.Unlock()
	if disposeCalls != 1 {
		t.Fatalf("POST /instance/dispose calls = %d, want 1", disposeCalls)
	}
	if diedBeforeDispose {
		t.Error("subprocess was already dead when dispose arrived — SIGTERM was sent before the dispose POST")
	}
	ws, ok := srv.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
		t.Errorf("subprocess exit = %v, want killed by SIGTERM (ladder rung after dispose)", srv.cmd.ProcessState)
	}
}

// ---------------------------------------------------------------------------
// finalizeExit — synthesised session.error dispatch
// ---------------------------------------------------------------------------

func TestServer_FinalizeExit_DispatchesSessionErrorToBackends(t *testing.T) {
	// Verifies finalizeExit synthesises a session.error rawEvent and
	// pushes it to every registered Backend's events channel — so the
	// Step 7 OnSessionError handler can complete any in-flight turn
	// rather than hanging on a stream that will never deliver.
	//
	// Without this dispatch, a subprocess death would silently wedge
	// every active session (the SSE stream is gone but no event signals
	// it).
	srv := &Server{
		agentID:  "agent-finalize",
		sessions: map[string]*Backend{},
	}
	be1 := &Backend{sessionID: "sess-1", events: make(chan rawEvent, 1)}
	be2 := &Backend{sessionID: "sess-2", events: make(chan rawEvent, 1)}
	srv.sessions["sess-1"] = be1
	srv.sessions["sess-2"] = be2

	srv.finalizeExit(errors.New("subprocess died"))

	// Both Backends should have received a session.error event.
	for _, be := range []*Backend{be1, be2} {
		select {
		case ev := <-be.events:
			if ev.Type != EventSessionError {
				t.Errorf("%s event.Type = %q, want %q", be.sessionID, ev.Type, EventSessionError)
			}
		case <-time.After(time.Second):
			t.Errorf("%s did not receive session.error event", be.sessionID)
		}
	}
}

func TestServer_FinalizeExit_ExpectedCloseDifferentMessage(t *testing.T) {
	// Verifies the synthesised event's error data distinguishes "expected
	// Close" from "unexpected death" so Step 7's handler can render the
	// right user-visible message ("session closed" vs "subprocess died
	// unexpectedly"). We mark s.closing=true to simulate the Close path.
	srv := &Server{
		agentID:  "agent-expected",
		sessions: map[string]*Backend{},
		closing:  true,
	}
	be := &Backend{sessionID: "sess-x", events: make(chan rawEvent, 1)}
	srv.sessions["sess-x"] = be

	srv.finalizeExit(nil)

	select {
	case ev := <-be.events:
		// Decode the payload and check the message.
		var payload eventSessionError
		if err := json.Unmarshal(ev.Properties, &payload); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if payload.Error == nil {
			t.Fatal("payload.Error nil")
		}
		var data struct {
			Message string `json:"message"`
		}
		if err := json.Unmarshal(payload.Error.Data, &data); err != nil {
			t.Fatalf("decode data: %v", err)
		}
		if data.Message != "session closed" {
			t.Errorf("message = %q, want %q", data.Message, "session closed")
		}
	case <-time.After(time.Second):
		t.Fatal("did not receive session.error event")
	}
}

func TestServer_FinalizeExit_Idempotent(t *testing.T) {
	// Verifies finalizeExit is sync.Once-gated — calling it twice (e.g.
	// once from the waiter goroutine, once from OnSubscriberStopped)
	// dispatches session.error exactly once per Backend.
	srv := &Server{
		agentID:  "agent-once",
		sessions: map[string]*Backend{},
	}
	be := &Backend{sessionID: "sess-once", events: make(chan rawEvent, 5)}
	srv.sessions["sess-once"] = be

	srv.finalizeExit(errors.New("first"))
	srv.finalizeExit(errors.New("second"))

	// Should have received exactly one event.
	count := 0
	for {
		select {
		case <-be.events:
			count++
		default:
			goto done
		}
	}
done:
	if count != 1 {
		t.Errorf("finalizeExit dispatched %d events, want 1", count)
	}
}

// ---------------------------------------------------------------------------
// Server pool
// ---------------------------------------------------------------------------

func TestServer_Pool_LazyStartPerAgent(t *testing.T) {
	// Verifies the pool returns the same *Server for repeated acquires
	// of one agent, and different *Servers for different agents.
	resetTestPool(t)

	s1 := insertLiveServerForTest("agent-A")
	s2 := insertLiveServerForTest("agent-A")
	if s1 != s2 {
		t.Error("acquire(agent-A) twice should return same *Server")
	}

	s3 := insertLiveServerForTest("agent-B")
	if s3 == s1 {
		t.Error("acquire(agent-B) should return a different *Server")
	}
}

func TestServer_Pool_RefcountShutdown(t *testing.T) {
	// Verifies refcounting: release decrements but doesn't trigger pool
	// removal until refcount hits zero; second release does. (The actual
	// bounded-shutdown Close is exercised in TestServer_Close_BoundedWait
	// against a real subprocess; here we just pin pool semantics.)
	resetTestPool(t)

	srv := insertLiveServerForTest("agent-rc")
	// Two acquires → refcount is 2.
	insertLiveServerForTest("agent-rc")

	// First release: refcount 1, server stays.
	releaseServer("agent-rc", srv)
	if _, ok := lookupTestPool("agent-rc"); !ok {
		t.Error("Server removed from pool after first release (refcount was 2 → 1)")
	}

	// Second release: refcount 0, server removed (Close spawned in goroutine).
	releaseServer("agent-rc", srv)
	if _, ok := lookupTestPool("agent-rc"); ok {
		t.Error("Server not removed from pool after refcount hit zero")
	}
}

func TestServer_Pool_ReleaseDoesNotBlockOnClose(t *testing.T) {
	// Verifies releaseServer returns immediately even when Close will be
	// slow (subprocess wedged). Critical: a slow close must not block
	// acquireServer for an unrelated agent.
	resetTestPool(t)

	srv := insertLiveServerForTest("agent-slow")
	// insertLiveServerForTest builds this Server without a real subprocess
	// (no s.cmd), so Close's kill ladder isn't actually exercised here — the
	// property genuinely under test is that releaseServer's own bookkeeping
	// (pool mutex + map delete) plus the `go func(){ s.Close() }()` dispatch
	// return promptly, not any particular kill-ladder duration. A generous
	// bound (rather than a tight tens-of-ms one) tolerates ordinary
	// scheduler jitter under a loaded host without weakening what's actually
	// being asserted: that this path is non-blocking by construction.
	start := time.Now()
	releaseServer("agent-slow", srv)
	elapsed := time.Since(start)
	if elapsed > time.Second {
		t.Errorf("releaseServer took %s; should return immediately (Close runs in goroutine)", elapsed)
	}

	// Concurrent acquire for a different agent must not block on the
	// slow close of agent-slow.
	done := make(chan struct{})
	go func() {
		insertLiveServerForTest("agent-other")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("acquire for agent-other blocked on slow close of agent-slow")
	}
}

func TestServer_Pool_AcquireEvictsDeadAndRespawns(t *testing.T) {
	// Verifies the core fix: a DEAD pooled Server is evicted and acquireServer
	// spawns a fresh one rather than handing the corpse back. Uses the
	// opc-stub binary so Start runs through its real launch path; the health
	// probe fails (stub serves no HTTP), so acquireServer returns an error —
	// but the assertion is about the POOL, not the spawn outcome: the dead
	// entry must be gone, and a fresh *Server (≠ the dead one) must have been
	// constructed and attempted.
	resetTestPool(t)

	// Pool a dead Server (running=false) under agent-dead.
	dead := newServer("agent-dead", serverConfig{workDir: "/tmp"})
	dead.refCount = 1
	dead.running = false // dead
	serverPoolMu.Lock()
	serverPool["agent-dead"] = dead
	serverPoolMu.Unlock()

	if dead.isAlive() {
		t.Fatal("precondition: dead server should report not alive")
	}

	cfg := serverConfig{
		workDir:    t.TempDir(),
		binaryPath: stubBinary(t),
		hostname:   "127.0.0.1",
		port:       0,
	}
	// OPC_STUB_EXIT_CODE makes the fresh subprocess exit immediately, so
	// Start's health probe returns the subprocess-death error promptly
	// (acquireServer passes context.Background(), so without an early death
	// the probe would loop forever). We only need the spawn to be ATTEMPTED
	// — the assertion is about the pool, not Start's success.
	got, err := acquireServer("agent-dead", cfg, map[string]string{"OPC_STUB_EXIT_CODE": "1"})
	if err == nil {
		t.Logf("acquireServer unexpectedly succeeded (got=%p) — fine for this test", got)
	}
	if got == dead {
		t.Fatal("acquireServer returned the DEAD pooled server — the bug is not fixed")
	}
	// The dead entry must no longer be the pooled server: it was either
	// deleted (spawn failed before re-insert) or replaced by the fresh one.
	if cur, ok := lookupTestPool("agent-dead"); ok && cur == dead {
		t.Fatal("dead server still pooled after acquireServer — not evicted")
	}
}

func TestServer_Pool_AcquireWritesPluginsBeforeSpawn(t *testing.T) {
	// Invariant: acquireServer materialises the foci workspace plugins
	// (session-env routing + blank-system) BEFORE it spawns the subprocess, at
	// the single spawn chokepoint — so EVERY spawner (interactive Start, the
	// cleanup scope, any future caller) gets a fully-wired server by construction.
	// Regression for the batch-spawn gap: a batch that spawns the shared server
	// first must not strand later interactive sessions on a plugin-less server
	// (no per-session FOCI_SOCK/BASH_ENV override → misrouted session tools).
	// Uses the opc-stub with an immediate exit so Start fails fast; the plugin
	// files must exist regardless of the spawn outcome (they're written first).
	resetTestPool(t)

	workDir := t.TempDir()
	cfg := serverConfig{
		workDir:    workDir,
		binaryPath: stubBinary(t),
		hostname:   "127.0.0.1",
		port:       0,
	}
	_, _ = acquireServer("agent-plugin-invariant", cfg, map[string]string{"OPC_STUB_EXIT_CODE": "1"})

	for _, fn := range []string{sessionEnvPluginFn, blankSystemPluginFn} {
		p := filepath.Join(workDir, ".opencode", "plugin", fn)
		if _, err := os.Stat(p); err != nil {
			t.Errorf("plugin %q not written before spawn: %v (acquireServer must ensure plugins on every spawn path)", fn, err)
		}
	}
}

func TestServer_Pool_AcquireReusesLiveServer(t *testing.T) {
	// Sanity counterpart: a LIVE pooled Server is reused (refcount bumped),
	// never respawned. Pins the happy path so the eviction fix doesn't
	// over-evict.
	resetTestPool(t)

	live := insertLiveServerForTest("agent-live") // running=true, refCount=1
	got, err := acquireServer("agent-live", serverConfig{}, nil)
	if err != nil {
		t.Fatalf("acquireServer on live server: %v", err)
	}
	if got != live {
		t.Error("acquireServer did not reuse the live pooled server")
	}
	if live.refCount != 2 {
		t.Errorf("refCount = %d, want 2 after second acquire", live.refCount)
	}
}

func TestServer_Pool_ReleaseStaleServerIsNoOp(t *testing.T) {
	// THE CORRUPTION CASE. Server A pooled with refCount=2 (sessions S1,S2).
	// A dies → finalizeExit evicts A. S3 acquires → fresh Server B pooled,
	// refCount=1. Then S1 releases its stale handle on A: releaseServer must
	// be a NO-OP — B's refCount stays 1, B is NOT closed/evicted.
	resetTestPool(t)

	// Server A, two sessions.
	a := insertLiveServerForTest("agent-corrupt") // refCount=1
	insertLiveServerForTest("agent-corrupt")      // refCount=2
	if a.refCount != 2 {
		t.Fatalf("precondition: A.refCount = %d, want 2", a.refCount)
	}

	// A dies → finalizeExit runs, clears running and evicts A from the pool.
	a.finalizeExit(errors.New("subprocess died"))
	if a.isAlive() {
		t.Error("A should report not alive after finalizeExit")
	}
	if cur, ok := lookupTestPool("agent-corrupt"); ok && cur == a {
		t.Fatal("finalizeExit did not evict dead server A from the pool")
	}

	// S3 acquires → a fresh Server B takes A's slot.
	b := insertLiveServerForTest("agent-corrupt") // fresh: refCount=1
	if b == a {
		t.Fatal("expected a fresh Server B after A's eviction")
	}
	if b.refCount != 1 {
		t.Fatalf("B.refCount = %d, want 1", b.refCount)
	}

	// S1 releases its STALE handle on A. Pool holds B≠A, so this must be a
	// no-op: B's refcount unchanged, B still pooled (not closed).
	releaseServer("agent-corrupt", a)

	if b.refCount != 1 {
		t.Errorf("B.refCount = %d after stale release of A; want 1 (corruption!)", b.refCount)
	}
	if cur, ok := lookupTestPool("agent-corrupt"); !ok || cur != b {
		t.Error("releasing stale A evicted/replaced the live Server B from the pool (corruption!)")
	}
}

func TestServer_FinalizeExit_EvictsFromPool(t *testing.T) {
	// Verifies finalizeExit proactively removes the dead Server from the
	// pool, so it's gone before the next acquireServer even runs.
	resetTestPool(t)

	s := insertLiveServerForTest("agent-evict") // pooled, running=true
	if _, ok := lookupTestPool("agent-evict"); !ok {
		t.Fatal("precondition: server should be pooled")
	}

	s.finalizeExit(errors.New("subprocess died"))

	if _, ok := lookupTestPool("agent-evict"); ok {
		t.Error("finalizeExit did not evict the dead server from the pool")
	}
}

func TestServer_FinalizeExit_DoesNotEvictSuccessor(t *testing.T) {
	// Verifies the guard in finalizeExit: if a respawn already replaced the
	// dead server in the pool, finalizeExit must NOT delete the successor.
	resetTestPool(t)

	dead := insertLiveServerForTest("agent-succ") // pooled
	// Simulate a respawn having already taken the slot: replace the pooled
	// entry with a different Server sharing the same agentID.
	successor := newServer("agent-succ", serverConfig{workDir: "/tmp"})
	successor.running = true
	successor.refCount = 1
	serverPoolMu.Lock()
	serverPool["agent-succ"] = successor
	serverPoolMu.Unlock()

	dead.finalizeExit(errors.New("subprocess died"))

	cur, ok := lookupTestPool("agent-succ")
	if !ok {
		t.Fatal("finalizeExit evicted the successor (pool empty) — guard failed")
	}
	if cur != successor {
		t.Error("pooled server is not the successor after dead.finalizeExit")
	}
}

// ---------------------------------------------------------------------------
// Test-only helpers (production code never uses these)
// ---------------------------------------------------------------------------

// launchStubDirectly spawns the opc-stub subprocess without going through
// Start's health-probe path. Used by tests that need a real child process
// for Close to kill but don't need HTTP readiness.
func launchStubDirectly(t *testing.T, s *Server) error {
	t.Helper()
	return launchDirectly(t, s, stubBinary(t))
}

// launchDirectly is launchStubDirectly for an arbitrary command, for tests
// that need a subprocess with different signal behaviour than opc-stub.
func launchDirectly(t *testing.T, s *Server, name string, args ...string) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	cmd := procx.Spawn(ctx, procx.Trusted, name, args...)
	cmd.Dir = s.workDir
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	s.cmd = cmd
	s.cancel = cancel
	s.done = make(chan struct{})
	s.waitCh = make(chan error, 1)
	go func() {
		err := cmd.Wait()
		s.waitCh <- err
		close(s.done)
	}()
	return nil
}

// resetTestPool clears the package-level serverPool so tests don't bleed
// state between each other.
func resetTestPool(t *testing.T) {
	t.Helper()
	serverPoolMu.Lock()
	serverPool = map[string]*Server{}
	serverPoolMu.Unlock()
}

// insertLiveServerForTest inserts a "started-looking" Server into the
// pool without spawning a subprocess. Pool-semantics tests use this to
// avoid needing real subprocess lifecycle.
func insertLiveServerForTest(agentID string) *Server {
	serverPoolMu.Lock()
	defer serverPoolMu.Unlock()
	if s, ok := serverPool[agentID]; ok {
		s.refCount++
		return s
	}
	s := newServer(agentID, serverConfig{workDir: "/tmp"})
	s.refCount = 1
	s.running = true
	serverPool[agentID] = s
	return s
}

// lookupTestPool returns the Server registered under agentID, if any.
func lookupTestPool(agentID string) (*Server, bool) {
	serverPoolMu.Lock()
	defer serverPoolMu.Unlock()
	s, ok := serverPool[agentID]
	return s, ok
}

// TestServer_Pool_AcquireDoesNotDoubleSpawn reproduces #1718: two concurrent
// acquires for the SAME agent each started their own subprocess, because the
// check ("is one pooled?") and the create ("start one") sat in two different
// critical sections with the pool saying nothing about the agent in between.
// Both subprocesses then opened the same SQLite store and one died with
// "database is locked" — 10 occurrences in 16 days, all on restarts.
//
// Asserted on OVERLAP, not on a spawn COUNT, because the fix serialises rather
// than deduplicates: two SEQUENTIAL spawns are correct here (the first fails —
// the stub serves no HTTP — so the second legitimately tries again), while two
// SIMULTANEOUS ones are the defect. A count cannot tell those apart. The stub
// records "S <pid> <ns>" / "E <pid> <ns>", so the test reconstructs each
// subprocess's real lifetime.
func TestServer_Pool_AcquireDoesNotDoubleSpawn(t *testing.T) {
	resetTestPool(t)

	markFile := filepath.Join(t.TempDir(), "marks")
	cfg := serverConfig{
		workDir:    t.TempDir(),
		binaryPath: stubBinary(t),
		hostname:   "127.0.0.1",
		port:       0,
	}
	// SLEEP_SECS keeps each subprocess alive ~0.3s, which is what makes the
	// window observable at all: acquireServer passes context.Background(), so the
	// health probe only returns when the subprocess dies. In production this
	// window is the full 13s health probe. 0.3s (was 1s, #2540) still dwarfs the
	// gap between two goroutines released together reaching their spawns, and
	// the fixed code serialises, so a short window can never fail it.
	env := map[string]string{"OPC_STUB_MARK": markFile, "OPC_STUB_SLEEP_SECS": "0.3"}

	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // release both at once, to actually contend
			_, _ = acquireServer("agent-race", cfg, env)
		}()
	}
	close(start)
	wg.Wait()

	type span struct{ start, end int64 }
	spans := map[string]*span{}
	raw, err := os.ReadFile(markFile)
	if err != nil {
		t.Fatalf("read stub marks: %v", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		ns, convErr := strconv.ParseInt(f[2], 10, 64)
		if convErr != nil {
			continue
		}
		sp, ok := spans[f[1]]
		if !ok {
			// end defaults to +inf so a subprocess with no E (killed hard) is
			// treated as still running — conservative, never hides an overlap.
			sp = &span{end: math.MaxInt64}
			spans[f[1]] = sp
		}
		if f[0] == "S" {
			sp.start = ns
		} else {
			sp.end = ns
		}
	}
	if len(spans) == 0 {
		t.Fatal("no subprocess was launched at all — the test proves nothing")
	}
	t.Logf("subprocesses launched: %d", len(spans))

	pids := make([]string, 0, len(spans))
	for pid := range spans {
		pids = append(pids, pid)
	}
	for i := 0; i < len(pids); i++ {
		for j := i + 1; j < len(pids); j++ {
			a, b := spans[pids[i]], spans[pids[j]]
			if a.start < b.end && b.start < a.end {
				t.Fatalf("two opencode subprocesses for one agent were alive at the same time (pids %s and %s) — #1718", pids[i], pids[j])
			}
		}
	}
}
