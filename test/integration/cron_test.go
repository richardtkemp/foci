//go:build integration

package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/provision"
	"foci/internal/testharness"

	"github.com/PaulSonOfLars/gotgbot/v2"
)

// Cron / scheduled-trigger tests for the L2 layer.
//
// foci has three families of "fires-on-its-own" machinery, all of which
// reach foci's agent dispatch path without a Telegram message arriving:
//
//  1. Internal periodic timers in internal/periodic — keepalive,
//     background work, reflection, consolidation. Each ticks every 30s
//     and decides whether to fire based on config interval, in-flight
//     state, mana/rate-limit gating, etc.
//
//  2. Wake reminders via the `remind` tool (internal/tools/remind.go +
//     buildWakeScheduler in cmd/foci-gw/agents_notify.go). An agent
//     schedules a deferred message to itself, which fires via a
//     time.After goroutine and lands as an injected turn.
//
//  3. External system cron entries provisioned from
//     shared/crontab.template via internal/provision/crontab.go. These
//     shell out to `foci branch --oneshot`, so L2 can drive them by
//     invoking the same CLI path.
//
// Per the README, L2 stays away from real time-warp: tests configure
// short intervals (via the config writer) or pre-seed in-memory state
// so the next tick fires. Tests requiring hour-scale waits or true
// wall-clock fidelity belong in L3.

// gwSocketPath derives the foci-gw Unix socket path from the harness's
// known layout. The harness creates `tempDir/data/foci-gw.sock` (writes
// data_dir=tempDir/data in the test config; foci-gw's default socket
// path is "<data_dir>/foci-gw.sock"). The recorder path lives at
// tempDir/cc-recorder.jsonl, so we recover tempDir by taking its dir.
func gwSocketPath(h *testharness.Harness) string {
	return h.SocketPath()
}

// gwUnixClient returns an *http.Client that dials the foci-gw Unix
// socket. Same-user peer credentials are checked by the gateway; the
// test process is the same user that spawned foci-gw so the check
// passes. Use base URL "http://foci-gw" — the host is ignored.
func gwUnixClient(sockPath string) *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				return net.Dial("unix", sockPath)
			},
		},
	}
}

// waitForSocket polls until the gateway's unix socket is reachable.
func waitForSocket(t *testing.T, sockPath string, timeout time.Duration) {
	t.Helper()
	if timeout < testharness.CorrectnessWaitFloor {
		timeout = testharness.CorrectnessWaitFloor
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fi, err := os.Lstat(sockPath); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for gateway socket at %s", sockPath)
}

// TestL2_Cron_KeepaliveFiresAtConfiguredInterval proves the keepalive
// timer in internal/periodic dispatches a branch session with the
// keepalive prompt when the cache-age threshold is crossed. With a
// sub-minute interval set in the test config and the cache age forced
// past it, the next 30s tick should call branchFn("keepalive", ...),
// which routes through Agent.Branch and spawns cc-stub in the agent's
// workdir. The recorder should show an extra invocation for the agent
// without any Telegram update having been pushed.
func TestL2_Cron_KeepaliveFiresAtConfiguredInterval(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5301

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ExtraConfigTOML: "\n[keepalive]\nenabled = true\ninterval = \"1s\"\n",
		ReadyTimeout:    30 * time.Second,
	})

	// Keepalive requires a default parent session before it can fire
	// (defaultParentKey returns "" otherwise). Push one Telegram message
	// to create that session and consume the initial cc-stub script.
	scriptBody, err := json.Marshal(map[string]any{
		"text": "bootstrap",
	})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})

	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("initial user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Settle the bootstrap turn before counting.
	time.Sleep(500 * time.Millisecond)

	// The keepalive scheduler ticks every 30s (internal/periodic
	// tickInterval). With interval=1s, the cache-age threshold is already
	// crossed; the next tick after the bootstrap turn should fire
	// keepalive. For the delegated (claude-code) backend keepalive does
	// NOT spawn a new cc-stub process — it injects the keepalive prompt
	// into the running main session as a user_message. So we assert on
	// user_message TextPrefix carrying the keepalive prompt marker.
	// Poll for the keepalive marker rather than sleeping a fixed tick +
	// buffer: it lands on the first scheduler tick after the bootstrap
	// turn, so return as soon as it appears. The ceiling stays generous
	// enough to tolerate a missed first tick under load.
	if _, ok := waitForUserMessageContaining(t, h, "alpha", 40*time.Second, "[KEEPALIVE]"); !ok {
		t.Fatalf("keepalive prompt never reached cc-stub as user_message; stderr:\n%s",
			stderrTail(h.Stderr()))
	}
}

// TestL2_Cron_KeepaliveSkippedWhenCachingUnavailable proves the
// keepalive guard at the top of maybeKeepalive: if the provider client
// reports caching is unavailable (or the explicit cachingOverride is
// false), no branch is dispatched even after the interval elapses. The
// stub backend exposes no real caching, so configuring keepalive
// without a caching-capable model should leave the recorder free of
// keepalive invocations across multiple ticks.
func TestL2_Cron_KeepaliveSkippedWhenCachingUnavailable(t *testing.T) {
	testharness.ParallelWait(t)
	// SCOPE: API-backend behaviour. The caching gate evaluates
	// r.cachingOverride or r.client.IsCachingAvailable() at runtime
	// (internal/periodic/keepalive.go:294-301). For L2's claude-code
	// (delegated) backend the provider client isn't the path that
	// reflects real caching capability — the test would be asserting
	// against a stub, not the real gate. The interesting behaviour lives
	// on the direct-API path (claude-anthropic backend) where
	// provider.Client.IsCachingAvailable() is a real signal.
	//
	// Not covered for delegated backends. Unblock by either:
	//   - adding a non-delegated L2 mode (harness backend selection), or
	//   - covering the gate logic with a unit test against the Runner
	//     in internal/periodic.
	t.Skip("SCOPE: keepalive's caching gate is API-backend behaviour; L2 uses the claude-code (delegated) backend. Not tested for delegated backends. See comment above for unblock paths.")
}

// TestL2_Cron_KeepaliveSkippedWhenTurnInFlight proves the in-flight
// guard added by TODO #760: if a user turn is mid-flight on the parent
// session when keepalive is DUE, the runner defers rather than firing.
//
// It observes the gate's DECISION, not the keepalive turn. In this harness
// the fork of the parent fails (cc-stub keeps no transcript), so keepalive
// falls back to an in-place inject, which the session inbox serialises
// behind the in-flight turn. A keepalive the gate wrongly let through would
// therefore still reach cc-stub only after the held turn ended, so no
// recorder timestamp can tell a correct gate from a broken one (#2084). The
// gate's decision is in foci.log: "firing keepalive" when it lets one
// through, and (at DEBUG) "due but turn in flight" when a due keepalive is
// deferred because of the in-flight turn.
//
// Every step waits on an event, never on elapsed time: the held turn is
// open until the test releases it, and it is released only once the
// deferral line has been logged while it was open.
func TestL2_Cron_KeepaliveSkippedWhenTurnInFlight(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5302

	logDir := t.TempDir()
	eventLog := filepath.Join(logDir, "foci.log")
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ExtraConfigTOML: scopedLoggingTOML(logDir, eventLog, false) + "level = \"DEBUG\"\n" +
			"\n[keepalive]\nenabled = true\ninterval = \"1s\"\n",
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")
	push := func(text string) {
		h.TelegramStub().PushUpdate(token, gotgbot.Update{
			Message: &gotgbot.Message{
				Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
				From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
				Text: text,
			},
		})
	}
	readLog := func() string {
		b, err := os.ReadFile(eventLog)
		if err != nil {
			t.Fatalf("read foci.log: %v", err)
		}
		return string(b)
	}
	const (
		fired    = "firing keepalive for agent alpha"
		deferred = "skip keepalive: due but turn in flight on "
	)
	// until polls cond until it holds; the deadline is a hang guard only.
	until := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s\nrecorder:\n%s", what, recorderTail(t, h.RecorderPath()))
			}
			time.Sleep(50 * time.Millisecond)
		}
	}

	// Bootstrap a parent session so keepalive has a default to fire on.
	push("bootstrap session")
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	markers := filepath.Join(h.TempDir(), "keepalive-hold")
	if err := os.MkdirAll(markers, 0o755); err != nil {
		t.Fatalf("mkdir markers: %v", err)
	}
	for attempt := 1; ; attempt++ {
		if attempt > 5 {
			t.Fatalf("a keepalive was still queued at the start of every held turn — never got to observe the gate")
		}
		started := filepath.Join(markers, fmt.Sprintf("started-%d", attempt))
		release := filepath.Join(markers, fmt.Sprintf("release-%d", attempt))
		holdText := fmt.Sprintf("hold turn %d for keepalive test", attempt)

		// Hold the turn open until released. cc-stub caps one Bash call at
		// 10s but the turn stays in flight across its tool_uses, so a chain
		// of waits holds for up to a minute; the last reports if it ran out.
		wait := fmt.Sprintf("until [ -e %q ]; do sleep 0.05; done", release)
		tools := []map[string]any{{"name": "Bash", "input": map[string]any{"command": fmt.Sprintf("touch %q; %s", started, wait)}}}
		for range 5 {
			tools = append(tools, map[string]any{"name": "Bash", "input": map[string]any{"command": wait}})
		}
		tools = append(tools, map[string]any{"name": "Bash", "input": map[string]any{"command": fmt.Sprintf("[ -e %q ] || echo HOLD-EXPIRED", release)}})
		hangBody, err := json.Marshal(map[string]any{"match": holdText, "text": "holding", "tool_uses": tools})
		if err != nil {
			t.Fatalf("marshal hang script: %v", err)
		}
		h.WriteCCStubScript(t, "alpha", hangBody)
		push(holdText)

		until("the held turn to start", func() bool { _, err := os.Stat(started); return err == nil })
		// The hold turn is in flight from here until release. Everything
		// logged after this offset was decided while it was.
		logAtStart := readLog()
		off := len(logAtStart)

		// A keepalive the gate let through while the session was IDLE, just
		// before the hold arrived, may still be queued behind the hold (its
		// line is logged, its prompt not yet delivered). Legitimate — but it
		// keeps keepaliveRunning set, so the gate is not evaluated this
		// hold. Release and try again rather than read that as a verdict.
		if strings.Count(logAtStart, fired) > countUserMessagesContaining(t, h, "alpha", "[KEEPALIVE]") {
			if err := os.WriteFile(release, nil, 0o600); err != nil {
				t.Fatalf("release: %v", err)
			}
			until("the queued keepalive to run", func() bool {
				return strings.Count(readLog(), fired) == countUserMessagesContaining(t, h, "alpha", "[KEEPALIVE]")
			})
			continue
		}

		// The gate's verdict on a DUE keepalive during the hold.
		var during string
		until("the gate to decide on a due keepalive during the hold", func() bool {
			during = readLog()[off:]
			return strings.Contains(during, fired) || strings.Contains(during, deferred)
		})
		if strings.Contains(during, fired) {
			holdExpired(t, h)
			t.Fatalf("keepalive fired while the held turn was in flight — the in-flight guard did not defer it\n%s", during)
		}

		t.Logf("attempt %d: gate deferred a due keepalive while the turn was held", attempt)
		if err := os.WriteFile(release, nil, 0o600); err != nil {
			t.Fatalf("release: %v", err)
		}
		// The deferral was a deferral, not a drop: once the turn ends, the
		// keepalive fires, and it is still the first one since the hold began.
		until("keepalive to fire after the hold", func() bool { return strings.Contains(readLog()[off:], fired) })
		return
	}
}

// holdExpired fails the test if the held turn's wait chain ran out before
// the test released it: the turn then ended on its own, so a keepalive after
// that point says nothing about the in-flight guard.
func holdExpired(t *testing.T, h *testharness.Harness) {
	t.Helper()
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "bash_tool_use" && strings.Contains(e.BashOutput, "HOLD-EXPIRED") {
			t.Fatalf("the held turn ran out before release — the hold was not open for the whole window")
		}
	}
}

// TestL2_Cron_KeepaliveDoesNotReplyToTelegram proves a keepalive tick
// produces no user-visible Telegram message: the "[KEEPALIVE] … respond
// with [[NO_RESPONSE]]" prompt is injected, the agent honours it by
// answering with the silencing sentinel, and foci's egress must swallow
// that reply on every delivery path (in-turn sink AND the late-delivery
// fallback) so nothing reaches the chat.
//
// FIDELITY NOTE — this test relies on cc-stub faithfully modelling a
// keepalive-honouring agent. The keepalive ping INSTRUCTS the agent to
// reply "[[NO_RESPONSE]]" and nothing else; in production the model does
// exactly that and foci strips the sentinel to "" (internal/platform:
// StripSilencingSuffix), so no message is delivered. cc-stub used to
// ECHO the prompt back instead ("stub-reply: …[KEEPALIVE]…") — a
// non-silent reply no real keepalive-honouring agent would emit. With the
// delegated (cc) backend the transcript fork is unavailable under the
// stub, so keepalive falls back to an in-place inject on the main
// (chat-bound) session; whether the echoed reply was swallowed then hinged
// on a pure timing race — if it landed before the turn's (silent) sink was
// attached it spilled into the late-delivery SessionSink (a real,
// deliberately-tested path, see TestL2_Egress_LateAssistantTextReachesTelegram)
// and reached Telegram. Under CPU contention that race flipped and the
// echo leaked. The fix lives in cc-stub (cmd/cc-stub/main.go): it now
// answers a "[KEEPALIVE]" ping with the same "[[NO_RESPONSE]]" sentinel a
// real agent uses, so the reply strips to "" on BOTH paths and "no reply"
// holds deterministically, independent of how fast the reply arrives
// relative to sink setup.
func TestL2_Cron_KeepaliveDoesNotReplyToTelegram(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5303

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ExtraConfigTOML: "\n[keepalive]\nenabled = true\ninterval = \"1s\"\n",
		ReadyTimeout:    30 * time.Second,
	})

	scriptBody, err := json.Marshal(map[string]any{"text": "bootstrap"})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Drive the bootstrap egress to a known-quiescent point BEFORE draining,
	// rather than sleeping a fixed interval: wait until the bootstrap reply has
	// actually landed on the Telegram stub. Only then is it safe to drain and
	// know that any sendMessage seen afterwards was emitted by a keepalive tick,
	// not a straggling bootstrap reply that a fixed sleep might have missed under
	// load. The bootstrap turn carries script text "bootstrap" (not the
	// "[KEEPALIVE]" marker), so it takes the stub's normal reply path and is
	// delivered verbatim — the faithful keepalive-silence rule does not apply.
	if waitForSendMessageContaining(h, token, "bootstrap", 20*time.Second) == "" {
		t.Fatalf("bootstrap reply never reached Telegram; sent calls:\n%s\nstderr:\n%s",
			sentCallsTail(h.TelegramStub(), token), stderrTail(h.Stderr()))
	}
	_ = h.TelegramStub().DrainSent(token)

	// Sanity: the keepalive prompt DID reach cc-stub as a user_message (else the
	// silence assertion would be a tautology).
	if _, ok := waitForUserMessageContaining(t, h, "alpha", 20*time.Second, "[KEEPALIVE]"); !ok {
		t.Fatalf("keepalive prompt never reached cc-stub as user_message — cannot meaningfully assert Telegram silence\n%s",
			recorderTail(t, h.RecorderPath()))
	}

	// Drive to a deterministic quiescent point instead of a fixed settle sleep:
	// wait until a SECOND keepalive has been injected. Keepalive ticks serialise
	// on the session (keepaliveRunning guard + EnqueueInjectWait), so a second
	// injection is proof the first keepalive turn ran to completion — INCLUDING
	// its reply egress. If that first reply were going to leak to Telegram, it
	// has already been delivered (or swallowed) by now; there is no in-flight
	// egress left to race the assertion.
	if !waitForKeepaliveCount(t, h, "alpha", 2, 30*time.Second) {
		t.Fatalf("keepalive never injected twice — cannot confirm a full keepalive turn completed\n%s",
			recorderTail(t, h.RecorderPath()))
	}

	// Assertion: a keepalive tick produced NO user-visible message. The keepalive
	// reply ([[NO_RESPONSE]]) strips to "" on every delivery path, and foci never
	// echoes the injected prompt itself back to the user — so there must be zero
	// sendMessage calls after the drain. A regression on either front (silencing
	// broken, or the injected prompt/echo delivered) surfaces here as a sendMessage.
	for _, call := range h.TelegramStub().PeekSent(token) {
		if call.Method != "sendMessage" {
			continue // typing indicators / getUpdates polling are not user-visible replies
		}
		t.Errorf("keepalive tick produced a user-visible sendMessage: %s", string(call.Body))
	}
}

// waitForKeepaliveCount polls the recorder until at least n user_message
// entries carrying the "[KEEPALIVE]" marker have been injected into the
// agent's session, or the timeout elapses. Keepalive ticks serialise on the
// session, so reaching count n proves n-1 keepalive turns ran to completion
// (including their reply egress) — a concrete quiescence signal that replaces
// a fixed settle sleep.
func waitForKeepaliveCount(t *testing.T, h *testharness.Harness, agentID string, n int, timeout time.Duration) bool {
	t.Helper()
	if timeout < testharness.CorrectnessWaitFloor {
		timeout = testharness.CorrectnessWaitFloor
	}
	wantWd := "workspaces/" + agentID
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		count := 0
		for _, e := range readRecorderEntries(t, h.RecorderPath()) {
			if e.Kind == "user_message" && strings.Contains(e.Workdir, wantWd) &&
				strings.Contains(e.TextPrefix, "[KEEPALIVE]") {
				count++
			}
		}
		if count >= n {
			return true
		}
		time.Sleep(100 * time.Millisecond)
	}
	return false
}

// TestL2_Cron_BackgroundFiresWhenIdleWithOpenTodos proves the
// background-work scheduler in internal/periodic fires when (a) the
// configured idle interval has elapsed since last interaction, (b)
// there's at least one open todo tagged "background", and (c) mana /
// rate-limit gating allows. The test seeds a background todo via the
// todo store path, leaves the agent idle past the interval, and
// asserts a recorder entry with the background prompt appears.
func TestL2_Cron_BackgroundFiresWhenIdleWithOpenTodos(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5305

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// Background enabled at 1s interval so the idle gate passes within
		// the test window. Disable reflection's interval + consolidation so
		// they don't add noise to the user_message stream we're scanning.
		ExtraConfigTOML: "\n[background]\nenabled = true\ninterval = \"1s\"\n\n[reflection]\ninterval_enabled = false\n\n[maintenance]\nconsolidation_enabled = false\n",
		ReadyTimeout:    30 * time.Second,
	})

	// Bootstrap turn seeds a background-tagged todo via the exec bridge.
	// The harness has no SeedTodo helper, but foci_todo is exported to
	// cc-stub's Bash tool_uses through the funcs.sh shell wiring — the
	// add lands in the agent's todo store, just like a real agent run.
	seedBash := `foci_todo add --text "background test todo" --tag background`
	scriptBody, err := json.Marshal(map[string]any{
		"text": "bootstrap with seed",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": seedBash}},
		},
	})
	if err != nil {
		t.Fatalf("marshal bootstrap script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Give the bash tool_use time to land the todo add before the first
	// scheduler tick. Then sleep one tickInterval + interval + buffer so
	// the T+30s tick sees idle > interval and a non-zero open todo count.
	time.Sleep(1 * time.Second)

	// In delegated mode, background work injects into the main session as
	// a user_message — same shape as keepalive. Marker is the first line
	// of background.md: "[background] # Background Work". Poll for it
	// rather than sleeping the full tick + buffer.
	if _, ok := waitForUserMessageContaining(t, h, "alpha", 40*time.Second, "[background]", "Background Work"); !ok {
		t.Fatalf("background prompt never reached cc-stub as user_message after seeding a background todo; stderr:\n%s",
			stderrTail(h.Stderr()))
	}
}

// TestL2_Cron_BackgroundSkippedWithNoOpenTodos proves the explicit
// "no open background todos" skip branch in maybeBackgroundWork: even
// when idle past the interval, with no qualifying todos the scheduler
// must not dispatch. Asserts the recorder shows no background-prompt
// invocation across multiple ticks when the todo store is empty.
func TestL2_Cron_BackgroundSkippedWithNoOpenTodos(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5304

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// Background enabled with a sub-minute interval so the idle gate
		// passes after the bootstrap turn settles. Background should
		// still skip because the per-agent todo store is empty. We also
		// disable reflection's interval + consolidation timers so they
		// don't contribute recorder growth unrelated to this assertion.
		ExtraConfigTOML: "\n[background]\nenabled = true\ninterval = \"1s\"\n\n[reflection]\ninterval_enabled = false\n\n[maintenance]\nconsolidation_enabled = false\n",
		ReadyTimeout:    30 * time.Second,
	})

	scriptBody, err := json.Marshal(map[string]any{"text": "bootstrap"})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})

	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	time.Sleep(500 * time.Millisecond)
	before := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))

	// A few fast ticks. With an empty todo store the scheduler must not
	// dispatch regardless of idle/interval state; a wrongful fire would land
	// within ~2 ticks, so 5s is an ample absence window.
	time.Sleep(5 * time.Second)

	after := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))
	if after != before {
		t.Errorf("background fired with no open todos: recorder entries before=%d after=%d; stderr:\n%s",
			before, after, stderrTail(h.Stderr()))
	}
}

// TestL2_Cron_BackgroundCooldownPreventsSelfChaining proves the
// post-completion cooldown enforced by maybeBackgroundWork: the
// scheduler refuses to start another background session within the
// configured interval of the last one ending. This is the regression
// net for the orphaned-tmux-child accumulation bug — without the
// cooldown, each completed background session would immediately trigger
// the next. The test runs one background session, then verifies the
// next tick declines despite open todos remaining.
func TestL2_Cron_BackgroundCooldownPreventsSelfChaining(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5306

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// interval=10s doubles as the idle gate AND the post-completion
		// cooldown. With the test's fast tick: the idle gate opens ~10s after
		// bootstrap → one fire (ends ~1s later); the cooldown then blocks
		// re-firing until ~10s after that end. We poll for the fire, then hold
		// well inside the cooldown and assert it stayed at exactly 1. Without
		// the cooldown the next tick would re-fire immediately (idle is also
		// ≥ interval).
		ExtraConfigTOML: "\n[background]\nenabled = true\ninterval = \"10s\"\n\n[reflection]\ninterval_enabled = false\n\n[maintenance]\nconsolidation_enabled = false\n",
		ReadyTimeout:    30 * time.Second,
	})

	// Seed two background todos so the bg session has work even after
	// notionally completing one (cc-stub doesn't actually close todos —
	// the queue stays open — but seeding two makes the intent explicit).
	seedBash := `foci_todo add --text "bg todo A" --tag background && foci_todo add --text "bg todo B" --tag background`
	scriptBody, err := json.Marshal(map[string]any{
		"text": "bootstrap with seed",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": seedBash}},
		},
	})
	if err != nil {
		t.Fatalf("marshal bootstrap script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Wait for the first background fire (idle gate opens ~10s after
	// bootstrap). Polling makes the test robust to bootstrap-timing variance.
	if _, ok := waitForUserMessageContaining(t, h, "alpha", 25*time.Second, "[background]", "Background Work"); !ok {
		t.Fatalf("background never fired within 25s\n%s", recorderTail(t, h.RecorderPath()))
	}

	// Hold well inside the 10s cooldown (which starts when that session ends)
	// and confirm the scheduler did NOT self-chain a second fire despite the
	// idle gate still being open and todos remaining.
	time.Sleep(6 * time.Second)

	count := 0
	for _, e := range userMessagesForWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha") {
		if strings.Contains(e.TextPrefix, "[background]") && strings.Contains(e.TextPrefix, "Background Work") {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected exactly 1 background fire (cooldown must block self-chaining); got %d\n%s",
			count, recorderTail(t, h.RecorderPath()))
	}
}

// TestL2_Cron_BackgroundSkippedWhileActiveTmuxWatches proves the
// hasActiveWorkFn gate: when the callback returns >0, the background
// scheduler defers regardless of idle time or open todos.
//
// Driver: the harness's testharness control socket pins the agent's
// HasActiveWorkFn return value via h.SetActiveWork. Production
// inst.tmuxWatchCount is nil for delegated agents — the override is
// the only path that exercises this gate from L2.
func TestL2_Cron_BackgroundSkippedWhileActiveTmuxWatches(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5306

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// Background enabled at 1s interval so the idle gate would
		// otherwise pass within the test window — we're proving the
		// HasActiveWork gate alone blocks dispatch.
		ExtraConfigTOML: "\n[background]\nenabled = true\ninterval = \"1s\"\n\n[reflection]\ninterval_enabled = false\n\n[maintenance]\nconsolidation_enabled = false\n",
		ReadyTimeout:    30 * time.Second,
	})

	// Pin HasActiveWorkFn to 1 BEFORE any tick can fire. The override
	// survives across all subsequent ticks until cleared.
	if err := h.SetActiveWork("alpha", 1); err != nil {
		t.Fatalf("SetActiveWork: %v", err)
	}

	// Seed a qualifying background todo so without the gate this test
	// would fire (matches TestL2_Cron_BackgroundFiresWhenIdleWithOpenTodos).
	seedBash := `foci_todo add --text "background test todo" --tag background`
	scriptBody, err := json.Marshal(map[string]any{
		"text": "bootstrap with seed",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": seedBash}},
		},
	})
	if err != nil {
		t.Fatalf("marshal bootstrap script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// A few fast ticks. With HasActiveWork pinned to 1 the background
	// scheduler must not dispatch despite an open background todo and the
	// idle gate having passed; a wrongful fire would land within ~2 ticks.
	time.Sleep(5 * time.Second)

	for _, e := range userMessagesForWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha") {
		if strings.Contains(e.TextPrefix, "[background]") && strings.Contains(e.TextPrefix, "Background Work") {
			t.Fatalf("background fired despite HasActiveWork override pinned to 1\nmatching entry: %q\nstderr:\n%s", e.TextPrefix, stderrTail(h.Stderr()))
		}
	}
}

// TestL2_Cron_ReflectionFiresOnInterval proves the periodic reflection
// pass dispatches a branch session with the reflection prompt for each
// session reported as needing reflection by SessionIndex. After a
// Telegram message creates an active session, a configured short
// reflection interval should cause the next eligible tick to branch
// from that session key and run the reflection prompt in cc-stub. The
// assertion is a recorder entry whose text prefix matches the
// reflection prompt header.
func TestL2_Cron_ReflectionFiresOnInterval(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5302

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// interval=5s: with the fast tick, the lastReflection time-gate opens
		// ~5s after boot and the first tick after bootstrap finds idle well
		// under the 5s interval, so reflection fires without a warm-up refresh.
		// Reflection SKIPS when sinceLastInteraction > interval (dormant
		// sessions).
		ExtraConfigTOML: "\n[reflection]\ninterval = \"5s\"\n",
		ReadyTimeout:    30 * time.Second,
	})

	// Bootstrap so SessionIndex has a session to consider.
	scriptBody, err := json.Marshal(map[string]any{"text": "bootstrap"})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}
	// Wait for the bootstrap turn to fully complete (reply delivered) before
	// sending the next message. A message that arrives while the delegated
	// session's turn is still in-flight is handled as a steer/follow-up and
	// bypasses RegisterSessionIndex, so it wouldn't advance last_activity_at.
	if _, ok := waitForSentMethod(h, token, "sendMessage", 15*time.Second); !ok {
		t.Fatalf("bootstrap reply never sent (turn did not complete); stderr:\n%s", stderrTail(h.Stderr()))
	}
	// The reply send fires mid-turn (streaming/final text); doneInFlight
	// runs slightly later when OrchestrateFullTurn returns. Sleep briefly so
	// the bootstrap turn is fully closed before the next message — otherwise
	// the delegated backend treats the 2nd message as a steer/follow-up and
	// skips RegisterSessionIndex, so last_activity_at wouldn't advance.
	time.Sleep(2 * time.Second)

	// A second interaction is required to make the session reflection-eligible.
	// Since #945, upsertLocked seeds last_reflection = last_activity at birth,
	// so the bootstrap above (which IS the creation activity) leaves
	// last_activity == last_reflection and the session is never "due". This
	// fresh turn's RegisterSessionIndex advances last_activity past the seed.
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "second ping to advance activity",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "second ping to advance activity", 15*time.Second) {
		t.Fatalf("second interaction never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// The first tick after the activity advance, once the lastReflection
	// time-gate has elapsed (~5s), fires the pass. Poll for the reflection
	// marker rather than sleeping a fixed window.
	if _, ok := waitForUserMessageContaining(t, h, "alpha", 25*time.Second, "Reflection Pass"); !ok {
		t.Fatalf("reflection prompt never reached cc-stub as user_message; stderr:\n%s",
			stderrTail(h.Stderr()))
	}
}

// TestL2_Cron_ReflectionStampPreventsImmediateRefire proves reflection
// does not immediately re-fire after a pass: once a session has been
// reflected, subsequent ticks within the configured interval skip it (the
// lastReflection time-gate, backed by SessionIndex's reflected-stamp). The
// test keeps the session warm across the window so neither dormancy nor the
// idle gate is what blocks the re-fire. (Fully isolating the stamp from the
// time-gate would need a SessionIndex.MarkReflected harness helper; this
// asserts the observable no-immediate-refire contract.)
//
// This was previously skipped as infeasible with the hardcoded 30s tick —
// you couldn't have "first tick fires" (interval ≤ tick) and "next tick
// skips via the time-gate" (interval > tick gap) at once. A configurable
// fast tick makes interval comfortably larger than the tick gap.
func TestL2_Cron_ReflectionStampPreventsImmediateRefire(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5305

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// interval=10s: the time-gate opens ~10s after boot and fires once;
		// re-firing is then blocked until ~10s after that fire. We assert well
		// inside that window. consolidation_enabled=false isolates reflection.
		ExtraConfigTOML: "\n[reflection]\ninterval = \"10s\"\n\n[maintenance]\nconsolidation_enabled = false\n",
		ReadyTimeout:    30 * time.Second,
	})

	scriptBody, err := json.Marshal(map[string]any{"text": "bootstrap"})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}
	// Advance the session past its #945-seeded last_reflection with a second
	// interaction so the first reflection pass can fire. Wait for the bootstrap
	// turn to complete (reply delivered) and let doneInFlight fire so the next
	// message starts a fresh turn (advancing last_activity_at) rather than
	// steering. See TestL2_Cron_ReflectionFiresOnInterval for the rationale.
	if _, ok := waitForSentMethod(h, token, "sendMessage", 15*time.Second); !ok {
		t.Fatalf("bootstrap reply never sent (turn did not complete); stderr:\n%s", stderrTail(h.Stderr()))
	}
	time.Sleep(2 * time.Second)
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "second ping to advance activity",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "second ping to advance activity", 15*time.Second) {
		t.Fatalf("second interaction never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	countReflectionInjects := func() int {
		n := 0
		for _, e := range userMessagesForWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha") {
			if strings.Contains(e.TextPrefix, "Reflection Pass") {
				n++
			}
		}
		return n
	}

	// Wait for the first reflection pass (time-gate opens ~10s after boot).
	if _, ok := waitForUserMessageContaining(t, h, "alpha", 25*time.Second, "Reflection Pass"); !ok {
		t.Fatalf("reflection did not fire within 25s; stderr:\n%s", stderrTail(h.Stderr()))
	}
	afterFirst := countReflectionInjects()

	// Keep the session warm: a refresh re-stamps it as needing reflection AND
	// resets the idle gate, so neither dormancy nor idle can explain the
	// absence of a re-fire. Then hold well inside the interval — reflection
	// must NOT re-fire on the intervening ticks.
	refreshBody, _ := json.Marshal(map[string]any{"text": "refresh"})
	h.WriteCCStubScript(t, "alpha", refreshBody)
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "keep session warm",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "keep session warm", 15*time.Second) {
		t.Fatalf("refresh never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}
	time.Sleep(4 * time.Second)

	if afterSecond := countReflectionInjects(); afterSecond != afterFirst {
		t.Errorf("reflection re-fired within its interval despite a recent pass: afterFirst=%d afterSecond=%d; stderr:\n%s",
			afterFirst, afterSecond, stderrTail(h.Stderr()))
	}
}

// TestL2_Cron_ReflectionForksMidTurnPastCap proves the cap holds through a
// long turn (#3315, Dick 2026-12-01: "prefer reflection at turn boundaries,
// but obey the max 1hr wait for long turns"): a session whose turn runs past
// reflection.interval after its oldest unreflected activity is forked while
// the turn still runs (Claude Code forks), rather than waiting for the turn
// boundary. The unit tests (TestMaybeReflection_TurnInFlight) cover the
// turn-boundary wait before the cap. A real ccstream fork needs a CC
// transcript, which cc-stub does not write, so this asserts the
// scheduler's decision and dispatch.
func TestL2_Cron_ReflectionForksMidTurnPastCap(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5306
	const hangMarker = "REFL_DEFER_HOLD"

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// interval=2s: the held turn passes the cap ~2s after it starts,
		// well inside the 9s hold. Disable consolidation so its timer
		// doesn't muddy the count.
		ExtraConfigTOML: "\n[reflection]\ninterval = \"2s\"\n\n[maintenance]\nconsolidation_enabled = false\n",
		ReadyTimeout:    30 * time.Second,
	})

	// Bootstrap so the agent has a session at all.
	bootstrapBody, err := json.Marshal(map[string]any{"text": "bootstrap"})
	if err != nil {
		t.Fatalf("marshal bootstrap: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", bootstrapBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// The bootstrap reply must be out before the held turn, or the held
	// message steers the bootstrap turn instead of starting its own.
	if _, ok := waitForSentMethod(h, token, "sendMessage", 15*time.Second); !ok {
		t.Fatalf("bootstrap reply never sent (turn did not complete); stderr:\n%s", stderrTail(h.Stderr()))
	}
	time.Sleep(2 * time.Second)

	// Second turn: hold the session in flight for 9s (under cc-stub's 10s
	// Bash cap), past the 2s cap. Bash sleep is the canonical hold pattern
	// (see TestL2_Cron_WakeReminderWaitsForActiveTurn).
	//
	// The script is bound to the hold message (match). The bootstrap's
	// activity can already make the session due during the sleep above, so
	// a turn-boundary reflection may run in place first (cc-stub has no
	// transcript to fork). Unbound, that reflection turn took this script
	// and held for 9s itself, and the hold message then ran unscripted and
	// ended at once, so no turn was ever held past the cap (#3329).
	holdText := "hold the turn open"
	hangBash := fmt.Sprintf(`echo %s; sleep 9`, hangMarker)
	hangBody, err := json.Marshal(map[string]any{
		"match": holdText,
		"text":  "holding",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": hangBash}},
		},
	})
	if err != nil {
		t.Fatalf("marshal hang: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", hangBody)

	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: holdText,
		},
	})

	// Wait for the hang's user_message to be recorded (proves the turn
	// started).
	if !waitForUserMessage(t, h, "workspaces/alpha", holdText, 15*time.Second) {
		t.Fatalf("hang turn never started; stderr:\n%s", stderrTail(h.Stderr()))
	}
	held := time.Now()

	// The scheduler must decide to fork while the 9s turn still runs.
	// cc-stub writes no CC transcript, so the fork itself falls back to an
	// in-place turn (which waits for the turn's end): this asserts the
	// scheduling decision, not the ccstream fork, which its own tests cover.
	const decided = "past the 2s cap with a turn in flight: forking it mid-turn"
	const fired = "firing reflection for agent alpha"
	for out := h.Stderr(); !strings.Contains(out, decided) || !strings.Contains(out, fired); out = h.Stderr() {
		if time.Since(held) >= 8*time.Second {
			t.Fatalf("no mid-turn reflection fired within 8s of a turn held past the 2s cap; stderr:\n%s", stderrTail(out))
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// TestL2_Cron_ReflectionDisabledWhenIntervalEnabledFalse proves the
// IntervalEnabled=false config path: even with eligible sessions and a
// short interval, the scheduler returns immediately without
// dispatching. Asserts the recorder shows zero reflection invocations.
func TestL2_Cron_ReflectionDisabledWhenIntervalEnabledFalse(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5303

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// interval_enabled=false but interval=1s so the time gate would
		// otherwise permit firing. The IntervalEnabled gate must short-
		// circuit before the interval check is even consulted.
		// consolidation_enabled=false suppresses the sibling memory-
		// consolidation timer that otherwise fires on the first tick
		// and would create recorder growth unrelated to this assertion.
		ExtraConfigTOML: "\n[reflection]\ninterval_enabled = false\ninterval = \"1s\"\n\n[maintenance]\nconsolidation_enabled = false\n",
		ReadyTimeout:    30 * time.Second,
	})

	scriptBody, err := json.Marshal(map[string]any{"text": "bootstrap"})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})

	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	time.Sleep(500 * time.Millisecond)
	before := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))

	// A few fast ticks. Since IntervalEnabled=false, reflection must not
	// dispatch regardless of how long the interval has elapsed; a wrongful
	// fire would land within ~2 ticks.
	time.Sleep(5 * time.Second)

	after := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))
	if after != before {
		t.Errorf("reflection fired despite interval_enabled=false: recorder entries before=%d after=%d; stderr:\n%s",
			before, after, stderrTail(h.Stderr()))
	}
}

// TestL2_Cron_ConsolidationFiresOnLongerInterval proves consolidation
// dispatches as a batch run (delegated) or via branchFn (API) with
// the memory-consolidation prompt. With a short ConsolidationTime
// and recent interaction, the scheduler should call the batch path
// once per interval. Asserts on the recorder for a consolidation
// prompt invocation in the agent's workdir.
func TestL2_Cron_ConsolidationFiresOnLongerInterval(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5307

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// Disable the interval-reflection timer to isolate consolidation,
		// then enable consolidation with a sub-minute interval so it
		// fires within the test window.
		ExtraConfigTOML: "\n[reflection]\ninterval_enabled = false\n\n[maintenance]\nconsolidation_enabled = true\nconsolidation_time = \"1s\"\n",
		ReadyTimeout:    30 * time.Second,
	})

	scriptBody, err := json.Marshal(map[string]any{"text": "bootstrap"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})

	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	time.Sleep(500 * time.Millisecond)
	before := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))

	// The first 30s tick should see consolidation_time elapsed and
	// dispatch the consolidation branch (a new invocation). No Telegram
	// update is pushed in this window so any recorder growth comes from
	// consolidation — poll for that growth rather than sleeping the full
	// tick + buffer.
	if _, ok := waitForInvocationCount(t, h, "workspaces/alpha", before+1, 40*time.Second); !ok {
		t.Fatalf("consolidation did not fire: before=%d; stderr:\n%s",
			before, stderrTail(h.Stderr()))
	}
}

// TestL2_Cron_ConsolidationSkippedWhileReflectionRunning proves the
// "reflection running" guard in maybeConsolidation: if a reflection
// pass is in flight when the consolidation tick fires, consolidation
// defers. Test forces overlap by scripting cc-stub to hang during
// reflection and asserts consolidation only runs after reflection
// completes.
func TestL2_Cron_ConsolidationSkippedWhileReflectionRunning(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5307

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// Reflection at interval=5s (fires a few seconds after bootstrap, idle
		// still under interval), consolidation enabled at interval=1s so its
		// time-gate trivially passes every tick. Each tick runs maybeReflection
		// before maybeConsolidation — so when reflection is mid-flight,
		// consolidation sees reflectionRunning=true and must defer.
		ExtraConfigTOML: "\n[reflection]\ninterval = \"5s\"\n\n[maintenance]\nconsolidation_enabled = true\nconsolidation_time = \"1s\"\n",
		ReadyTimeout:    30 * time.Second,
	})

	scriptBody, err := json.Marshal(map[string]any{"text": "bootstrap"})
	if err != nil {
		t.Fatalf("marshal bootstrap script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}
	// Advance the session past its #945-seeded last_reflection with a second
	// interaction so it becomes reflection-eligible. Wait for the bootstrap
	// turn to complete (reply delivered) and let doneInFlight fire before the
	// next message — otherwise the delegated backend steers it and skips
	// RegisterSessionIndex, so last_activity_at wouldn't advance. See
	// TestL2_Cron_ReflectionFiresOnInterval for the full rationale.
	if _, ok := waitForSentMethod(h, token, "sendMessage", 15*time.Second); !ok {
		t.Fatalf("bootstrap reply never sent (turn did not complete); stderr:\n%s", stderrTail(h.Stderr()))
	}
	time.Sleep(2 * time.Second)

	// Arm the HANG script so the upcoming reflection turn keeps
	// reflectionRunning true for ~8s — long enough that several consolidation
	// ticks (interval=1s) land inside the window and MUST defer. branchFn
	// (delegated) blocks until cc-stub finishes the turn. One `sleep 8` stays
	// under cc-stub's 10s Bash cap. It is armed BEFORE the second ping and
	// bound to the reflection prompt (match): reflection becomes eligible the
	// moment that ping registers, so arming after seeing the ping raced the
	// reflection turn — which then ran unscripted and closed at once (#2079).
	hangBody, _ := json.Marshal(map[string]any{
		"match": "Reflection Pass",
		"text":  "reflecting (held open)",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": "sleep 8"}},
		},
	})
	h.WriteCCStubScript(t, "alpha", hangBody)

	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "second ping to advance activity",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "second ping to advance activity", 15*time.Second) {
		t.Fatalf("second interaction never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Poll for the reflection fire (the turn that runs the hang), capturing
	// when it started.
	reflEntry, ok := waitForUserMessageContaining(t, h, "alpha", 25*time.Second, "Reflection Pass")
	if !ok {
		t.Fatalf("reflection user_message never recorded — test cannot prove gate\n%s",
			recorderTail(t, h.RecorderPath()))
	}
	reflectionTS, _ := time.Parse(time.RFC3339Nano, reflEntry.Timestamp)

	// Wait for the first invocation after the reflection prompt: the ~8s
	// hang must finish first. Polled, not a fixed sleep (#3328): when the
	// second ping's turn is still running at the 5s cap (slow -race runs),
	// the reflection is dispatched mid-turn, falls back in place (cc-stub has
	// no transcript to fork) and stamps the time it was dispatched. The end
	// of that turn then counts as unreflected activity already past the cap,
	// so a second reflection fires on the first tick after the hang ends and
	// holds consolidation off for one more short turn. That is the scheduler
	// working as designed at a 5s cap; a fixed 12s read came before the late
	// consolidation could run.
	var consolidationTS time.Time
	deadline := time.Now().Add(40 * time.Second)
	for consolidationTS.IsZero() && time.Now().Before(deadline) {
		for _, e := range readRecorderEntries(t, h.RecorderPath()) {
			if e.Kind != "invocation" || !strings.Contains(e.Workdir, "workspaces/alpha") {
				continue
			}
			ts, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
			// Skip startup invocations (nudge-rule batch run, etc.) by
			// requiring the invocation to land AFTER the reflection prompt
			// was injected.
			if ts.After(reflectionTS) {
				consolidationTS = ts
				break
			}
		}
		if consolidationTS.IsZero() {
			time.Sleep(200 * time.Millisecond)
		}
	}
	if consolidationTS.IsZero() {
		t.Fatalf("no consolidation invocation recorded after reflection — gate may be over-blocking, OR consolidation interval mis-configured\n%s",
			recorderTail(t, h.RecorderPath()))
	}
	// The first post-reflection invocation must arrive AFTER the ~8s hang
	// ended. If it appeared during the hang window, the reflectionRunning gate
	// (or the in-flight gate) didn't engage and consolidation fired while
	// reflection was mid-flight.
	gap := consolidationTS.Sub(reflectionTS)
	if gap < 6*time.Second {
		t.Errorf("first post-reflection invocation %s after reflection — gate did not defer past reflection's in-flight window\n%s",
			gap.Round(time.Second), recorderTail(t, h.RecorderPath()))
	}
}

// TestL2_Cron_ConsolidationTimestampPersistsAcrossRestart proves the
// SessionIndex.SetAgentMetadata("consolidation_last", ...) write at
// the end of maybeConsolidation survives a foci-gw restart: a second
// harness pointed at the same DataDir should pick up the timestamp
// and refuse to fire consolidation again within the configured
// interval. Asserts at most one consolidation invocation across both
// processes.
func TestL2_Cron_ConsolidationTimestampPersistsAcrossRestart(t *testing.T) {
	testharness.ParallelHeavy(t)
	const testUserID = 5310
	// Strategy: a long consolidation_time (24h) so a SECOND consolidation
	// would only fire if the persisted timestamp is NOT loaded on restart. A
	// fresh agent now anchors lastConsolidation to boot (it no longer fires
	// immediately), so we SEED an overdue consolidation_last (48h ago, ≥ 2×
	// interval, guaranteed past nextFire) to make the first consolidation fire
	// promptly. That fire rewrites consolidation_last to ~now. After Restart
	// the new Runner reads it and computes nextFire ~a day ahead, so every
	// post-restart tick must skip. (A 24h interval also makes the post-fire
	// nextFire's Truncate-boundary alignment essentially never coincide with
	// the few-second restart window — the 1h interval this test used was ~2%
	// alignment-flaky.)
	//
	// Harness.Restart() reuses h.configPath (and therefore h.dataDir), so the
	// SessionIndex sqlite file persists across the restart. The recorder file
	// is shared across spawns, so invocations from both processes accumulate
	// to the same JSONL.
	overdue := time.Now().Add(-48 * time.Hour).Format(time.RFC3339)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ExtraConfigTOML:   "\n[reflection]\ninterval_enabled = false\n\n[maintenance]\nconsolidation_enabled = true\nconsolidation_time = \"24h\"\n",
		SeedAgentMetadata: map[string]map[string]string{"alpha": {"consolidation_last": overdue}},
		ReadyTimeout:      30 * time.Second,
		// This test counts the startup nudge-rule batch run as one of its 3
		// expected invocations (nudge + bootstrap + consolidation) and relies
		// on the post-restart boot reusing the cached rules (adding no nudge
		// invocation). Opt into extraction so that logic holds — the harness
		// suppresses it by default.
		EnableNudgeExtraction: true,
	})

	scriptBody, err := json.Marshal(map[string]any{"text": "bootstrap"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	// Bootstrap the agent so its last user activity is recent (consolidation's
	// consolidation_max_idle guard skips when idle > 1h).
	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// The seeded overdue timestamp makes consolidation fire on the first cron
	// tick; that fire rewrites consolidation_last via SetAgentMetadata. Three
	// invocations on first boot: the startup nudge-rule batch run, the bootstrap
	// turn, then the first consolidation — poll for all three so we KNOW
	// consolidation has fired (a count of 2 is only nudge + bootstrap). The
	// post-restart boot reuses the cached nudge rules, so it adds no nudge
	// invocation; any post-restart growth is a consolidation.
	firstEntries, ok := waitForInvocationCount(t, h, "workspaces/alpha", 3, 25*time.Second)
	if !ok {
		t.Fatalf("expected 3 invocations (nudge + bootstrap + first consolidation) before restart; got %d. stderr:\n%s",
			len(firstEntries), stderrTail(h.Stderr()))
	}
	firstInvocations := len(firstEntries)

	// The invocation is recorded when consolidation DISPATCHES, but
	// consolidation_last is persisted only after the batch run completes. Settle
	// briefly so the timestamp is on disk before we restart — otherwise the
	// new process races the write and re-fires (the bug this test guards
	// would be indistinguishable from that race).
	time.Sleep(3 * time.Second)

	// Restart foci-gw — same DataDir, fresh subprocess. Runner re-init
	// reads consolidation_last from the persisted SessionIndex.
	if err := h.Restart(); err != nil {
		t.Fatalf("Restart: %v", err)
	}

	// Observe several cron ticks post-restart. With consolidation_time =
	// "24h" and a fresh lastConsolidation loaded from disk pointing at ~seconds
	// ago, nextFire is ~a day in the future, so every tick must skip. Had the
	// persisted value been ignored, a re-fire would land within ~2 ticks.
	time.Sleep(6 * time.Second)
	secondInvocations := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))
	if secondInvocations > firstInvocations {
		// The persisted timestamp would mean nextFire is ~1h ahead, so
		// no consolidation should fire. Any growth implies the persisted
		// value did not gate the second process.
		t.Errorf("consolidation fired after restart despite persisted timestamp: before=%d after=%d. Persisted consolidation_last was ignored.\n--- recorder ---\n%s\n--- stderr ---\n%s",
			firstInvocations, secondInvocations,
			recorderTail(t, h.RecorderPath()), stderrTail(h.Stderr()))
	}
}

// TestL2_Cron_WakeReminderFiresAfterDelay proves the remind tool's
// wake path end-to-end via the exec bridge: scripted cc-stub runs
// `foci_remind --text "wake me" --when 2s --wake true`, which writes
// a row to ReminderStore and spawns a time.After goroutine. After the
// delay, buildWakeScheduler.wakeScheduleFn injects a SCHEDULED WAKE
// turn into the originating session. Asserts the recorder shows a
// user_message containing the SCHEDULED WAKE header plus the original
// reminder text.
func TestL2_Cron_WakeReminderFiresAfterDelay(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5101
	const reminderText = "MARKER_WAKE_FIRES_AFTER_DELAY"

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ReadyTimeout: 30 * time.Second,
	})

	// Script alpha's cc-stub: on the next user message, the assistant
	// emits a Bash tool_use running foci_remind ... --wake. The exec
	// bridge dispatches to the remind tool, which schedules the wake
	// via buildWakeScheduler's time.After goroutine.
	bashCmd := fmt.Sprintf(`foci_remind --text %q --when 2s --wake`, reminderText)
	scriptBody, err := json.Marshal(map[string]any{
		"text": "scheduling wake",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": bashCmd}},
		},
	})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "please set a wake",
		},
	})

	// Wait for the wake to fire (2s delay + injection time + processing).
	// The injected user message will carry "[SCHEDULED WAKE @ ..." plus
	// the reminder text in its body.
	if !waitForUserMessage(t, h, "workspaces/alpha", "SCHEDULED WAKE", 20*time.Second) {
		t.Fatalf("SCHEDULED WAKE never landed in alpha's workdir\n--- recorder ---\n%s\n--- stderr tail ---\n%s",
			recorderTail(t, h.RecorderPath()), stderrTail(h.Stderr()))
	}
	// Also verify the reminder text reaches the user_message body.
	found := false
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "user_message" && strings.Contains(e.Workdir, "workspaces/alpha") &&
			strings.Contains(e.TextPrefix, "SCHEDULED WAKE") && strings.Contains(e.TextPrefix, reminderText) {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("SCHEDULED WAKE injection lacked reminder text %q in body\n%s",
			reminderText, recorderTail(t, h.RecorderPath()))
	}
}

// TestL2_Cron_WakeReminderSurvivesRestart proves
// ReminderStore.PendingWakes + buildWakeScheduler's restore loop:
// when a wake is scheduled, foci-gw is stopped before it fires, and a
// fresh foci-gw is started against the same DataDir, the pending wake
// should be re-scheduled and still fire. The injected turn lands in
// the second process's recorder.
func TestL2_Cron_WakeReminderSurvivesRestart(t *testing.T) {
	testharness.ParallelHeavy(t)
	const testUserID = 5400
	const reminderText = "MARKER_WAKE_SURVIVES_RESTART"

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{{
			ID:     "alpha",
			UserID: testUserID,
		}},
		ReadyTimeout: 30 * time.Second,
	})

	// Schedule a wake far enough in the future that we can shut down +
	// restart before it fires. The reminder lives in ReminderStore
	// (per-agent SQLite under workspace .data) which persists across
	// restart.
	scheduleBash := fmt.Sprintf(`foci_remind --text %q --when 10s --wake`, reminderText)
	scheduleBody, err := json.Marshal(map[string]any{
		"text": "scheduled",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": scheduleBash}},
		},
	})
	if err != nil {
		t.Fatalf("marshal schedule script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scheduleBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "schedule the wake",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "schedule the wake", 15*time.Second) {
		t.Fatalf("schedule turn never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Sanity: the wake hasn't fired yet (only ~2s have passed).
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if strings.Contains(e.TextPrefix, "SCHEDULED WAKE") && strings.Contains(e.TextPrefix, reminderText) {
			t.Fatalf("wake fired before restart — interval too short to exercise the survival path")
		}
	}

	// Shut down the first foci-gw and start a fresh one against the
	// same data_dir / configPath / workspaces. buildWakeScheduler in
	// the new process must call ReminderStore.PendingWakes at startup
	// and re-arm the persisted wake.
	if err := h.Restart(); err != nil {
		t.Fatalf("Restart(): %v", err)
	}

	// Wait for the SCHEDULED WAKE injection to land in the second
	// process. Budget: 10s original delay + a few seconds of restart
	// overhead — total ~15s.
	deadline := time.Now().Add(15 * time.Second)
	var fired bool
	for time.Now().Before(deadline) {
		for _, e := range readRecorderEntries(t, h.RecorderPath()) {
			if e.Kind == "user_message" && strings.Contains(e.Workdir, "workspaces/alpha") &&
				strings.Contains(e.TextPrefix, "SCHEDULED WAKE") &&
				strings.Contains(e.TextPrefix, reminderText) {
				fired = true
				break
			}
		}
		if fired {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if !fired {
		t.Errorf("SCHEDULED WAKE did not fire after restart — persistence/restore path may be broken; stderr (post-restart):\n%s\nrecorder:\n%s",
			stderrTail(h.Stderr()), recorderTail(t, h.RecorderPath()))
	}
}

// TestL2_Cron_WakeReminderRejectsNegativeDelay proves the
// resolveWakeDuration validation: when the cc-stub script invokes
// `foci_remind ... --when -5s --wake true`, the tool returns an error
// without writing to ReminderStore or scheduling a goroutine. Asserts
// the recorder shows no SCHEDULED WAKE injection and the tool exec
// produced a non-zero result.
func TestL2_Cron_WakeReminderRejectsNegativeDelay(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5102

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ReadyTimeout: 30 * time.Second,
	})

	bashCmd := `foci_remind --text "bad" --when -5s --wake`
	scriptBody, err := json.Marshal(map[string]any{
		"text": "trying invalid wake",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": bashCmd}},
		},
	})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "kick off bad wake",
		},
	})

	// First, wait for the initial user_message to be recorded so we
	// know the bash tool_use has run.
	if !waitForUserMessage(t, h, "workspaces/alpha", "kick off bad wake", 15*time.Second) {
		t.Fatalf("initial user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Now wait a reasonable window and assert NO SCHEDULED WAKE landed.
	// The negative delay would have fired ~5s ago if it were honoured.
	time.Sleep(2 * time.Second)
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "user_message" && strings.Contains(e.Workdir, "workspaces/alpha") &&
			strings.Contains(e.TextPrefix, "SCHEDULED WAKE") {
			t.Errorf("unexpected SCHEDULED WAKE injection with negative delay: %+v", e)
		}
	}
}

// TestL2_Cron_WakeReminderRejectsUnparseableWhen proves the catch-all
// branch in resolveWakeDuration: an unrecognised `when` value (not a
// Go duration, not RFC3339, not a YYYY-MM-DD date, not a known tag)
// fails the tool call. Asserts the tool returns "cannot parse when ..."
// and no DB row or goroutine is created.
func TestL2_Cron_WakeReminderRejectsUnparseableWhen(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5103

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ReadyTimeout: 30 * time.Second,
	})

	// "next_friday_at_3pm" matches none of the supported formats.
	bashCmd := `foci_remind --text "what" --when "next_friday_at_3pm" --wake`
	scriptBody, err := json.Marshal(map[string]any{
		"text": "trying unparseable when",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": bashCmd}},
		},
	})
	if err != nil {
		t.Fatalf("marshal script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bad when arg",
		},
	})

	if !waitForUserMessage(t, h, "workspaces/alpha", "bad when arg", 15*time.Second) {
		t.Fatalf("initial user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Give any (incorrect) schedule a chance to fire. Then assert nothing did.
	time.Sleep(2 * time.Second)
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "user_message" && strings.Contains(e.Workdir, "workspaces/alpha") &&
			strings.Contains(e.TextPrefix, "SCHEDULED WAKE") {
			t.Errorf("unexpected SCHEDULED WAKE for unparseable when: %+v", e)
		}
	}

	// The tool should have surfaced a parse error to stderr (cc-stub
	// tees Bash output to stderr). Look for the canonical message body.
	if !strings.Contains(h.Stderr(), "cannot parse when") {
		t.Errorf("expected 'cannot parse when' in foci-gw stderr; tail:\n%s", stderrTail(h.Stderr()))
	}
}

// TestL2_Cron_WakeReminderRoutesToOriginatingSession proves the
// session-key threading in wakeScheduleFn: when the reminder is
// scheduled from agent A's session S1, the fired wake must inject into
// S1 specifically — not into "the most recent session on A" if A has
// since served other sessions. Test creates two sessions on one agent,
// schedules a wake from the older one, drives traffic to the newer
// one, and asserts the wake lands in the older session's recorder
// entries (matched by session_id).
func TestL2_Cron_WakeReminderRoutesToOriginatingSession(t *testing.T) {
	testharness.ParallelWait(t)
	// NOTE: the previous skip claimed "allowed_users rejects messages
	// from other chat IDs" — that's inaccurate. allowed_users gates on
	// the sender's user_id (Update.Message.From.Id), not the chat id.
	// Two different Telegram chats from the same user produce two
	// distinct session keys (foci's session key includes the chat_id),
	// so a single AgentSpec.UserID is sufficient.
	const testUserID = 5320
	const chatA = 5320 // older session
	const chatB = 5321 // newer session
	const reminderText = "MARKER_ROUTE_TO_ORIGIN"

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{{
			ID:     "alpha",
			UserID: testUserID,
		}},
		ReadyTimeout: 30 * time.Second,
	})

	token := h.AgentBotToken("alpha")
	sendFromChat := func(chatID int64, text string) {
		h.TelegramStub().PushUpdate(token, gotgbot.Update{
			Message: &gotgbot.Message{
				Chat: gotgbot.Chat{Id: chatID, Type: "private"},
				From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
				Text: text,
			},
		})
	}

	// Session A (older): schedule a wake from this chat.
	scheduleBash := fmt.Sprintf(`foci_remind --text %q --when 3s --wake`, reminderText)
	scheduleBody, err := json.Marshal(map[string]any{
		"text": "scheduled-from-A",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": scheduleBash}},
		},
	})
	if err != nil {
		t.Fatalf("marshal schedule script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scheduleBody)
	sendFromChat(chatA, "schedule from session A")
	if !waitForUserMessage(t, h, "workspaces/alpha", "schedule from session A", 15*time.Second) {
		t.Fatalf("schedule turn (A) never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Capture session A's cc-stub session_id from the schedule turn's
	// user_message entry. Each foci session_key spawns its own cc-stub
	// subprocess with a distinct session_id, so session_id is a stable
	// proxy for "which foci session".
	sessionAID := ""
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "user_message" && strings.Contains(e.TextPrefix, "schedule from session A") {
			sessionAID = e.SessionID
			break
		}
	}
	if sessionAID == "" {
		t.Fatalf("could not capture session A's cc-stub session_id from recorder")
	}

	// Drive traffic to session B between schedule and fire. This
	// ensures "most recent active session" != "originating session"
	// so the routing assertion is meaningful.
	sendFromChat(chatB, "traffic to session B before wake fires")
	if !waitForUserMessage(t, h, "workspaces/alpha", "traffic to session B before wake fires", 15*time.Second) {
		t.Fatalf("session B turn never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	sessionBID := ""
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "user_message" && strings.Contains(e.TextPrefix, "traffic to session B before wake fires") {
			sessionBID = e.SessionID
			break
		}
	}
	if sessionBID == "" || sessionBID == sessionAID {
		t.Fatalf("session B did not spawn a distinct cc-stub subprocess (got session_id=%q, A=%q)",
			sessionBID, sessionAID)
	}

	// Wait for the SCHEDULED WAKE injection to land. Cap at 12s — the
	// 3s wake delay plus some slack for scheduler tick cadence.
	deadline := time.Now().Add(12 * time.Second)
	var wakeEntry recorderEntry
	for time.Now().Before(deadline) {
		for _, e := range readRecorderEntries(t, h.RecorderPath()) {
			if e.Kind == "user_message" && strings.Contains(e.Workdir, "workspaces/alpha") &&
				strings.Contains(e.TextPrefix, "SCHEDULED WAKE") &&
				strings.Contains(e.TextPrefix, reminderText) {
				wakeEntry = e
				break
			}
		}
		if wakeEntry.Kind != "" {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if wakeEntry.Kind == "" {
		t.Fatalf("SCHEDULED WAKE never landed; recorder:\n%s", recorderTail(t, h.RecorderPath()))
	}

	// The wake must route to session A (the originator), not session
	// B (the most-recent). The cc-stub session_id distinguishes them.
	if wakeEntry.SessionID != sessionAID {
		t.Errorf("SCHEDULED WAKE routed to wrong cc-stub session: got session_id=%q, expected %q (session A originator); session B id was %q",
			wakeEntry.SessionID, sessionAID, sessionBID)
	}
}

// TestL2_Cron_WakeReminderWaitsForActiveTurn proves the per-session
// in-flight wait in wakeScheduleFn: when the wake delay elapses
// while a user turn is still being processed on the target session,
// the injection waits rather than racing the active turn. Test
// schedules a 1s wake, immediately sends a Telegram message that
// scripts cc-stub to hang for 3s, and asserts the SCHEDULED WAKE
// user_message appears only after the held turn's user_message.
func TestL2_Cron_WakeReminderWaitsForActiveTurn(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5104
	const reminderText = "MARKER_WAKE_WAITS_FOR_TURN"
	const hangMarker = "HOLD_TURN_OPEN"

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ReadyTimeout: 30 * time.Second,
	})

	// First turn: schedule a wake with a delay long enough that we can
	// reliably push the hold-turn message and have it enter processing
	// before the wake timer expires. cc-stub's script writes a tool_use
	// that runs foci_remind, then returns immediately. After this the
	// stub file is auto-deleted (one-shot).
	scheduleBash := fmt.Sprintf(`foci_remind --text %q --when 4s --wake`, reminderText)
	scheduleBody, err := json.Marshal(map[string]any{
		"text": "scheduled",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": scheduleBash}},
		},
	})
	if err != nil {
		t.Fatalf("marshal schedule script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scheduleBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "schedule the wake",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "schedule the wake", 15*time.Second) {
		t.Fatalf("schedule turn never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Second turn: pin the session by sending a message whose Bash
	// tool_use sleeps 6s. This holds the turn in-flight while the
	// 4s wake delay elapses; wakeScheduleFn's per-session in-flight wait
	// should defer the injection until this turn completes. The 6s > 4s gap
	// ensures the wake's timer fires while we're still in-flight, so
	// the in-flight wait actually engages.
	hangBash := fmt.Sprintf(`echo %s; sleep 6`, hangMarker)
	hangBody, err := json.Marshal(map[string]any{
		"text": "holding turn",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": hangBash}},
		},
	})
	if err != nil {
		t.Fatalf("marshal hang script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", hangBody)

	holdTurnText := "hold the turn open"
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: holdTurnText,
		},
	})

	// Both the hold-turn user_message AND the SCHEDULED WAKE should
	// eventually appear, with the hold-turn FIRST (its timestamp is
	// strictly earlier because the wake had to wait for it to finish).
	deadline := time.Now().Add(25 * time.Second)
	var holdTS, wakeTS time.Time
	for time.Now().Before(deadline) {
		holdTS, wakeTS = time.Time{}, time.Time{}
		for _, e := range readRecorderEntries(t, h.RecorderPath()) {
			if e.Kind != "user_message" || !strings.Contains(e.Workdir, "workspaces/alpha") {
				continue
			}
			ts, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
			if strings.Contains(e.TextPrefix, holdTurnText) && holdTS.IsZero() {
				holdTS = ts
			}
			if strings.Contains(e.TextPrefix, "SCHEDULED WAKE") && strings.Contains(e.TextPrefix, reminderText) && wakeTS.IsZero() {
				wakeTS = ts
			}
		}
		if !holdTS.IsZero() && !wakeTS.IsZero() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if holdTS.IsZero() {
		t.Fatalf("hold-turn user_message never recorded\n%s", recorderTail(t, h.RecorderPath()))
	}
	if wakeTS.IsZero() {
		t.Fatalf("SCHEDULED WAKE never recorded\n%s", recorderTail(t, h.RecorderPath()))
	}
	if !wakeTS.After(holdTS) {
		t.Errorf("wake fired (%s) before/equal to hold-turn user_message (%s) — in-flight wait not respected",
			wakeTS.Format(time.RFC3339Nano), holdTS.Format(time.RFC3339Nano))
	}
}

// TestL2_Cron_RemindToolUnavailableWithoutWakeFn proves the negative
// path documented in agents_delegated_test.go: when reminderStore is
// nil (reminders disabled), buildWakeScheduler returns nil and the
// remind tool must not be registered. Scripted cc-stub running
// `foci_remind ...` should see an "unknown tool" / missing exec
// bridge function rather than a successful schedule. Asserts the
// recorder shows no SCHEDULED WAKE injection regardless of how long
// the test waits.
func TestL2_Cron_RemindToolUnavailableWithoutWakeFn(t *testing.T) {
	testharness.ParallelWait(t)
	// INFEASIBLE for L2 as written. The nil-reminderStore branch exists
	// only as a unit-test construct (agents_delegated_test.go:79 omits
	// p.reminderStore). In production, initStandaloneStores (memory_init.go:62)
	// unconditionally creates the store and log.Fatalf's on failure — there
	// is no path that reaches a running foci-gw with reminderStore == nil.
	// The "read-only workspace .data" idea from the previous skip exits the
	// gateway before ready (Fatalf), so the L2 startup observation fails too.
	//
	// To unblock, foci would need a real config opt-out for reminders (e.g.
	// `[reminders] enabled = false`), and initStandaloneStores would have to
	// honour it by skipping reminderStore creation. That's a small foci-side
	// change — not just harness scaffolding. Covered already by the agents-
	// shared unit test at agents_notify_test.go:260 which exercises the nil-
	// store branch of buildWakeScheduler directly.
	t.Skip("INFEASIBLE: foci has no production opt-out for reminderStore. The nil-store branch exists only as a unit-test construct (agents_delegated_test.go:79). Covered by agents_notify_test.go:260. Unblock: add `[reminders] enabled = false` config + skip-on-false in initStandaloneStores (memory_init.go:62).")
}

// TestL2_Cron_GenerateCrontabRendersAgentPlaceholders proves the
// crontab generator path that foci-install runs: with the agent spec
// + shared/crontab.template, GenerateCrontab returns one line per
// non-comment template entry with AGENT_NAME / HOMEDIR / WORKSPACE
// substituted. L2 drives this via the foci CLI subcommand (no real
// crontab is touched — AppendCrontab is overridden in tests).
// Asserts the rendered lines contain the agent id and the agent's
// resolved workspace path.
func TestL2_Cron_GenerateCrontabRendersAgentPlaceholders(t *testing.T) {
	testharness.ParallelWait(t)
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "crontab.template")
	template := `# header comment, must be stripped
40 2 * * 1 foci branch --oneshot -a AGENT_NAME -mf HOMEDIR/shared/prompts/x.md 2>&1 >> HOMEDIR/logs/cron.log
*/30 * * * * foci send -a AGENT_NAME --workspace WORKSPACE "[ping]"
`
	if err := os.WriteFile(templatePath, []byte(template), 0o644); err != nil {
		t.Fatalf("write template: %v", err)
	}

	spec := provision.AgentSpec{
		ID:      "ruslan",
		HomeDir: "/home/foci",
	}
	lines, err := provision.GenerateCrontab(templatePath, spec, 0)
	if err != nil {
		t.Fatalf("GenerateCrontab: %v", err)
	}
	if len(lines) != 2 {
		t.Fatalf("expected 2 non-comment lines, got %d: %v", len(lines), lines)
	}

	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, "AGENT_NAME") || strings.Contains(joined, "HOMEDIR") || strings.Contains(joined, "WORKSPACE") {
		t.Errorf("placeholders not all replaced:\n%s", joined)
	}
	for _, want := range []string{"ruslan", "/home/foci", "/home/foci/ruslan"} {
		if !strings.Contains(joined, want) {
			t.Errorf("rendered crontab missing %q:\n%s", want, joined)
		}
	}
	for _, l := range lines {
		if strings.HasPrefix(l, "#") {
			t.Errorf("comment leaked into output: %q", l)
		}
	}
}

// TestL2_Cron_GenerateCrontabStaggersMultipleAgents proves
// StaggerCrontabLine: when GenerateCrontab is called with
// existingAgentCount>0, the absolute minute fields are offset by
// existingAgentCount*3 (mod 60) while */N interval fields are left
// alone. Test generates entries for three agents and asserts the
// minute fields differ by the stagger offset.
func TestL2_Cron_GenerateCrontabStaggersMultipleAgents(t *testing.T) {
	testharness.ParallelWait(t)
	tmpDir := t.TempDir()
	templatePath := filepath.Join(tmpDir, "crontab.template")
	template := `0 4 * * * foci branch --oneshot -a AGENT_NAME -mf HOMEDIR/p.md
*/30 * * * * foci send -a AGENT_NAME "[ping]"
15 * * * * foci branch --oneshot -a AGENT_NAME -mf HOMEDIR/q.md
`
	if err := os.WriteFile(templatePath, []byte(template), 0o644); err != nil {
		t.Fatalf("write template: %v", err)
	}

	// Three agents: existingAgentCount values 0, 1, 2 (offsets 0, 3, 6).
	minuteFields := func(line string) string {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			return ""
		}
		return fields[0]
	}

	// Agent 0 (offset 0): first line minute "0", second "*/30", third "15".
	agent0, err := provision.GenerateCrontab(templatePath, provision.AgentSpec{ID: "alpha", HomeDir: "/h"}, 0)
	if err != nil {
		t.Fatalf("GenerateCrontab 0: %v", err)
	}
	if got := minuteFields(agent0[0]); got != "0" {
		t.Errorf("agent0 line0 minute = %q, want 0", got)
	}
	if got := minuteFields(agent0[1]); got != "*/30" {
		t.Errorf("agent0 line1 minute = %q, want */30", got)
	}
	if got := minuteFields(agent0[2]); got != "15" {
		t.Errorf("agent0 line2 minute = %q, want 15", got)
	}

	// Agent 1 (offset 3): absolutes shift, */30 unchanged.
	agent1, err := provision.GenerateCrontab(templatePath, provision.AgentSpec{ID: "beta", HomeDir: "/h"}, 1)
	if err != nil {
		t.Fatalf("GenerateCrontab 1: %v", err)
	}
	if got := minuteFields(agent1[0]); got != "3" {
		t.Errorf("agent1 line0 minute = %q, want 3", got)
	}
	if got := minuteFields(agent1[1]); got != "*/30" {
		t.Errorf("agent1 line1 minute = %q, want */30 (interval untouched)", got)
	}
	if got := minuteFields(agent1[2]); got != "18" {
		t.Errorf("agent1 line2 minute = %q, want 18", got)
	}

	// Agent 2 (offset 6): another shift.
	agent2, err := provision.GenerateCrontab(templatePath, provision.AgentSpec{ID: "gamma", HomeDir: "/h"}, 2)
	if err != nil {
		t.Fatalf("GenerateCrontab 2: %v", err)
	}
	if got := minuteFields(agent2[0]); got != "6" {
		t.Errorf("agent2 line0 minute = %q, want 6", got)
	}
	if got := minuteFields(agent2[2]); got != "21" {
		t.Errorf("agent2 line2 minute = %q, want 21", got)
	}
}

// TestL2_Cron_BranchOneshotEndToEnd proves the external-cron contract
// rendered into the crontab template: `foci branch --oneshot -a <agent>
// -mf <prompt-file>` reaches foci-gw via the local unix socket, the
// gateway dispatches a branch session on the agent, and cc-stub
// records an invocation with the prompt body. This is the L2 hook
// for any system-cron-driven workflow (the weekly character review
// in the template, future scheduled jobs).
func TestL2_Cron_BranchOneshotEndToEnd(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5201
	const promptBody = "MARKER_BRANCH_ONESHOT_PROMPT"

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ReadyTimeout: 30 * time.Second,
	})

	// Prime alpha so the gateway has an active session to branch from.
	// /branch errors with 412 "no active session" otherwise.
	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "priming alpha",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "priming alpha", 15*time.Second) {
		t.Fatalf("priming message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// `foci branch --oneshot -a alpha -mf <file>` ultimately POSTs to
	// /branch with {agent: "alpha", text: <file contents>, no_compact:true,
	// no_reset_hook: true, silent: true, async: true}. We drive the HTTP
	// side directly via the unix socket — this exercises the same gateway
	// path the CLI takes, which is the L2 unit under test.
	sockPath := gwSocketPath(h)
	waitForSocket(t, sockPath, 5*time.Second)

	body := map[string]any{
		"agent":         "alpha",
		"text":          promptBody,
		"no_compact":    true,
		"no_reset_hook": true,
		"silent":        true,
		"async":         true,
	}
	bodyBytes, _ := json.Marshal(body)
	client := gwUnixClient(sockPath)
	resp, err := client.Post("http://foci-gw/branch", "application/json", strings.NewReader(string(bodyBytes)))
	if err != nil {
		t.Fatalf("POST /branch: %v", err)
	}
	defer resp.Body.Close()
	// Async dispatch returns 202 Accepted; sync would be 200 OK. Either
	// indicates the gateway accepted the work — failure modes are 4xx/5xx.
	if resp.StatusCode != http.StatusAccepted && resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /branch: status %d", resp.StatusCode)
	}

	if !waitForUserMessage(t, h, "workspaces/alpha", promptBody, 20*time.Second) {
		t.Fatalf("branch --oneshot prompt never reached cc-stub\n%s\n%s",
			recorderTail(t, h.RecorderPath()), stderrTail(h.Stderr()))
	}
}

// TestL2_Cron_BranchOneshotRejectsUnknownAgent proves the gateway
// rejects a `foci branch --oneshot -a <missing>` call with a clear
// error rather than silently dropping it. Asserts the CLI exits
// non-zero with a message naming the missing agent, and no recorder
// invocation is created.
func TestL2_Cron_BranchOneshotRejectsUnknownAgent(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5202

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ReadyTimeout: 30 * time.Second,
	})

	// Snapshot recorder entry count before the bad call so we can
	// assert nothing new lands.
	before := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))

	sockPath := gwSocketPath(h)
	waitForSocket(t, sockPath, 5*time.Second)
	client := gwUnixClient(sockPath)

	body := map[string]any{
		"agent":         "nonexistent-agent",
		"text":          "should be rejected",
		"no_compact":    true,
		"no_reset_hook": true,
		"silent":        true,
		"async":         true,
	}
	bodyBytes, _ := json.Marshal(body)
	resp, err := client.Post("http://foci-gw/branch", "application/json", strings.NewReader(string(bodyBytes)))
	if err != nil {
		t.Fatalf("POST /branch: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("POST /branch for missing agent: status %d, want 400", resp.StatusCode)
	}
	respBytes := make([]byte, 4096)
	n, _ := resp.Body.Read(respBytes)
	respText := string(respBytes[:n])
	if !strings.Contains(respText, "nonexistent-agent") {
		t.Errorf("error body did not name the missing agent: %q", respText)
	}

	// Give the gateway time to NOT do work.
	time.Sleep(2 * time.Second)
	after := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))
	if after != before {
		t.Errorf("rejected /branch still produced recorder entries (before=%d after=%d)", before, after)
	}
}

// TestL2_Cron_BranchOneshotMalformedPromptFile proves the CLI surfaces
// a file-not-found / unreadable error when -mf points at a missing
// path, rather than dispatching with an empty prompt. Asserts the CLI
// exits non-zero with a path-related error and the recorder shows no
// branch invocation.
//
// Implementation note: cmdBranch's resolveMessage() reads the message
// file BEFORE issuing the HTTP /branch request, so the failure path is
// purely CLI-side. We don't need to wire the CLI's transport to the
// harness gateway — the file read fails before any connection attempt.
// We still pass --addr <unreachable> for hygiene to guarantee the CLI
// doesn't accidentally talk to a production foci-gw if one is running.
func TestL2_Cron_BranchOneshotMalformedPromptFile(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 9300}},
		ReadyTimeout: 30 * time.Second,
	})

	cliBin := h.FociCLI(t)
	missingPath := filepath.Join(h.TempDir(), "does-not-exist", "prompt.txt")

	// Snapshot recorder entries before invocation so we can assert no
	// NEW invocations follow (filters out any startup-time batch work).
	before := len(readRecorderEntries(t, h.RecorderPath()))

	cmd := exec.Command(cliBin,
		"--addr", "127.0.0.1:1", // unreachable; CLI should never reach it
		"branch",
		"-a", "alpha",
		"-mf", missingPath,
	)
	// Clear FOCI_* env that might leak from the test process (e.g.
	// FOCI_GW_SOCK pointing at production /home/foci/...).
	cmd.Env = []string{"HOME=" + h.TempDir(), "PATH=/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("CLI exit was 0 but should have failed on missing -mf path\nstdout+stderr:\n%s", string(out))
	}
	exitErr, ok := err.(*exec.ExitError)
	if !ok {
		t.Fatalf("CLI did not exit with ExitError (run failed at exec level): %v\noutput:\n%s", err, string(out))
	}
	if exitErr.ExitCode() == 0 {
		t.Fatalf("CLI exit code was 0 despite ExitError; want non-zero")
	}
	combined := string(out)
	if !strings.Contains(combined, "reading message file") {
		t.Errorf("CLI stderr/stdout missing expected file-read error tag.\ngot:\n%s", combined)
	}

	// Give any in-flight startup recorder writes ~500ms to settle, then
	// assert no new entries appeared as a side effect of the failed CLI run.
	time.Sleep(500 * time.Millisecond)
	after := len(readRecorderEntries(t, h.RecorderPath()))
	if after != before {
		t.Errorf("recorder grew across failed CLI run (before=%d after=%d) — CLI may have dispatched a branch despite the malformed -mf", before, after)
	}
}

// TestL2_Cron_RateLimitGateBlocksAllSchedulers proves the shared
// canFireFn / sessionKeyFn check at the top of every scheduler
// (background, reflection, consolidation): when the rate-limit/mana
// callback returns canFire=false with a reason, none of the three
// schedulers dispatch despite all other conditions being met.
//
// Driver: h.SetCanFire pins the agent's CanFireFunc return value via
// the testharness control socket. The override is checked before the
// final dispatch in maybeBackgroundWork, maybeReflection, and
// maybeConsolidation — all three sit downstream of the eligibility
// gates (open-todo count, idle-vs-interval, lastConsolidation), so
// the test still must set up eligible conditions to prove canFire is
// what's blocking.
func TestL2_Cron_RateLimitGateBlocksAllSchedulers(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5311

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		// All three schedulers enabled with short intervals. With the
		// canFire override locked to false, none should dispatch.
		ExtraConfigTOML: "\n[background]\nenabled = true\ninterval = \"1s\"\n\n[reflection]\ninterval = \"5s\"\n\n[maintenance]\nconsolidation_enabled = true\nconsolidation_time = \"1s\"\n",
		ReadyTimeout:    30 * time.Second,
	})

	// Pin canFire to (false, "test-block-all") BEFORE any tick fires.
	if err := h.SetCanFire("alpha", false, "test-block-all"); err != nil {
		t.Fatalf("SetCanFire: %v", err)
	}

	// Bootstrap turn seeds a background-tagged todo so the bg
	// open-todo gate is satisfied. Without the canFire block this
	// matches TestL2_Cron_BackgroundFiresWhenIdleWithOpenTodos.
	seedBash := `foci_todo add --text "background test todo" --tag background`
	scriptBody, err := json.Marshal(map[string]any{
		"text": "bootstrap with seed",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": seedBash}},
		},
	})
	if err != nil {
		t.Fatalf("marshal bootstrap script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", scriptBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap user message never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	time.Sleep(500 * time.Millisecond)
	beforeInvocations := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))

	// Refresh to keep reflection eligible (sinceLastInteraction < 5s interval)
	// so the reflection eligibility gate doesn't skip before canFire is
	// consulted — that would weaken the "canFire blocked reflection" claim.
	refreshBody, _ := json.Marshal(map[string]any{"text": "refresh"})
	h.WriteCCStubScript(t, "alpha", refreshBody)
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "keep session warm",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "keep session warm", 15*time.Second) {
		t.Fatalf("refresh never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}

	// Observe several ticks where all three schedulers are eligible (reflection
	// time-gate opens ~5s after boot; bg/consolidation every tick). With
	// canFire blocked, none should dispatch; a leak would land within ~2 ticks.
	time.Sleep(5 * time.Second)

	// Consolidation creates new invocations; bg + reflection inject
	// user_messages. Assert all three markers are absent.
	afterInvocations := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))
	if afterInvocations > beforeInvocations {
		t.Errorf("consolidation may have fired despite canFire=false: invocations before=%d after=%d\nstderr:\n%s",
			beforeInvocations, afterInvocations, stderrTail(h.Stderr()))
	}

	for _, e := range userMessagesForWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha") {
		if strings.Contains(e.TextPrefix, "[background]") && strings.Contains(e.TextPrefix, "Background Work") {
			t.Errorf("background fired despite canFire=false: %q\nstderr:\n%s", e.TextPrefix, stderrTail(h.Stderr()))
		}
		if strings.Contains(e.TextPrefix, "Reflection Pass") {
			t.Errorf("reflection fired despite canFire=false: %q\nstderr:\n%s", e.TextPrefix, stderrTail(h.Stderr()))
		}
	}
}

// TestL2_Cron_IncomingMessageDuringKeepaliveQueues proves the
// interaction between an ingress Telegram message and an in-flight
// keepalive branch: the user's message should not be dropped, and
// must process as a normal turn once the keepalive branch completes.
// This is the cron-side companion to the message-queueing behaviour
// documented in MEMORY for permission waits. Asserts both the
// keepalive recorder entry AND the user-message recorder entry are
// present, in that order.
func TestL2_Cron_IncomingMessageDuringKeepaliveQueues(t *testing.T) {
	testharness.ParallelWait(t)
	const testUserID = 5308

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{
			{ID: "alpha", UserID: testUserID},
		},
		ExtraConfigTOML: "\n[keepalive]\nenabled = true\ninterval = \"1s\"\n",
		ReadyTimeout:    30 * time.Second,
	})

	// Bootstrap with a quick script — keepalive needs a default parent
	// session before it can fire.
	bootstrapBody, err := json.Marshal(map[string]any{"text": "bootstrap"})
	if err != nil {
		t.Fatalf("marshal bootstrap script: %v", err)
	}
	h.WriteCCStubScript(t, "alpha", bootstrapBody)

	token := h.AgentBotToken("alpha")
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: "bootstrap session",
		},
	})
	if !waitForUserMessage(t, h, "workspaces/alpha", "bootstrap session", 15*time.Second) {
		t.Fatalf("bootstrap never processed; stderr:\n%s", stderrTail(h.Stderr()))
	}
	time.Sleep(500 * time.Millisecond)

	// Write a HANG script for the upcoming keepalive turn. branchFn
	// (delegated, keepalive) injects the [KEEPALIVE] prompt as a
	// user_message in the main session — cc-stub picks up this script to
	// script the response. One `sleep 8` (under cc-stub's 10s Bash cap) holds
	// the keepalive turn in-flight long enough to push during it.
	hangBody, _ := json.Marshal(map[string]any{
		"text": "keepalive-acknowledged",
		"tool_uses": []map[string]any{
			{"name": "Bash", "input": map[string]any{"command": "sleep 8"}},
		},
	})
	h.WriteCCStubScript(t, "alpha", hangBody)

	// Poll for the keepalive injection (fires within ~1-2s); its hang turn is
	// then in-flight for ~8s.
	if _, ok := waitForUserMessageContaining(t, h, "alpha", 25*time.Second, "[KEEPALIVE]"); !ok {
		t.Fatalf("keepalive prompt never reached cc-stub — cannot prove queuing behaviour\n%s",
			recorderTail(t, h.RecorderPath()))
	}

	// Push a Telegram message during the in-flight keepalive turn. foci's
	// receive path should queue it (not drop it) and process once the
	// keepalive turn completes.
	const userMsgText = "queued-during-keepalive"
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: testUserID, Type: "private"},
			From: &gotgbot.User{Id: testUserID, FirstName: "Tester"},
			Text: userMsgText,
		},
	})

	// Poll until the queued user message processes once the hang completes
	// (cc-stub default echo, no script needed).
	if _, ok := waitForUserMessageContaining(t, h, "alpha", 25*time.Second, userMsgText); !ok {
		t.Fatalf("user message %q never processed — was dropped instead of queued\n%s",
			userMsgText, recorderTail(t, h.RecorderPath()))
	}

	// Recorder should contain BOTH the keepalive prompt AND the user
	// message, with the keepalive arriving first.
	var keepaliveTS, userMsgTS time.Time
	for _, e := range userMessagesForWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha") {
		ts, _ := time.Parse(time.RFC3339Nano, e.Timestamp)
		if strings.Contains(e.TextPrefix, "[KEEPALIVE]") && keepaliveTS.IsZero() {
			keepaliveTS = ts
		}
		if strings.Contains(e.TextPrefix, userMsgText) && userMsgTS.IsZero() {
			userMsgTS = ts
		}
	}
	if keepaliveTS.IsZero() {
		t.Fatalf("keepalive prompt never reached cc-stub — cannot prove queuing behaviour\n%s",
			recorderTail(t, h.RecorderPath()))
	}
	if userMsgTS.IsZero() {
		t.Fatalf("user message %q never processed — was dropped instead of queued\n%s",
			userMsgText, recorderTail(t, h.RecorderPath()))
	}
	if !userMsgTS.After(keepaliveTS) {
		t.Errorf("user message arrived before/equal to keepalive (ka=%s user=%s) — queue order violated",
			keepaliveTS.Format(time.RFC3339Nano), userMsgTS.Format(time.RFC3339Nano))
	}
}
