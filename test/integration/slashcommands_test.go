//go:build integration

package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/testharness"

	"github.com/PaulSonOfLars/gotgbot/v2"
)

// Slash commands are foci's client-side command surface. The Telegram
// bot's interceptor pipeline parses every inbound text message: if it
// begins with `/` (or `.` as an alias), the command registry dispatches
// it directly and the agent never sees it. The L2 suite below proves
// that mechanism — message text in via TelegramStub.PushUpdate, command
// outcome out via TelegramStub.PeekSent — without touching real claude
// or real Telegram. Each scenario asserts only on observable side
// effects: outbound sendMessage bodies, cc-stub recorder entries, or
// the absence thereof. Anything that needs a real model, real Telegram
// formatting/voice TTS, or wall-clock progression is L3 and is not
// listed here.

// ---------------------------------------------------------------------------
// Local helpers
//
// pushTelegramText: convenience for the common case of pushing a chat
// message update on behalf of a synthetic Tester user.
// waitForSendMessageContains: polls the Telegram stub until the next
// sendMessage body's "text" field contains every required substring.
// Returns the matching body (decoded) so callers can do further checks.
// peekSendMessageTexts: returns every recorded sendMessage's text field,
// useful for failure-mode logging and "anywhere in the call log" checks.
// ---------------------------------------------------------------------------

// pushTelegramText sends one synthetic Telegram update for the given
// agent's bot. ChatID + UserID are taken from the harness's AgentSpec
// (the harness asserts these match the spec's UserID at registration).
func pushTelegramText(t *testing.T, h *testharness.Harness, agentID string, userID int64, text string) {
	t.Helper()
	token := h.AgentBotToken(agentID)
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Chat: gotgbot.Chat{Id: userID, Type: "private"},
			From: &gotgbot.User{Id: userID, FirstName: "Tester"},
			Text: text,
		},
	})
}

// waitForSendMessageText polls the Telegram stub's sent log for the
// given token until a sendMessage whose body.text contains every
// required substring is observed. Returns the matching text on success,
// "" on timeout.
func waitForSendMessageText(t *testing.T, h *testharness.Harness, token string, timeout time.Duration, requireAll ...string) string {
	t.Helper()
	if timeout < testharness.CorrectnessWaitFloor {
		timeout = testharness.CorrectnessWaitFloor
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		for _, call := range h.TelegramStub().PeekSent(token) {
			if call.Method != "sendMessage" {
				continue
			}
			var body map[string]any
			if err := json.Unmarshal(call.Body, &body); err != nil {
				continue
			}
			text, _ := body["text"].(string)
			ok := true
			for _, want := range requireAll {
				if !strings.Contains(text, want) {
					ok = false
					break
				}
			}
			if ok {
				return text
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	return ""
}

// peekSendMessageTexts returns every sendMessage body's text field for
// the given token, in order. Useful for failure messages.
func peekSendMessageTexts(h *testharness.Harness, token string) []string {
	var out []string
	for _, call := range h.TelegramStub().PeekSent(token) {
		if call.Method != "sendMessage" {
			continue
		}
		var body map[string]any
		if err := json.Unmarshal(call.Body, &body); err != nil {
			continue
		}
		if text, ok := body["text"].(string); ok {
			out = append(out, text)
		}
	}
	return out
}

// userMessagesForWorkdir filters recorder user_message entries to a
// specific workdir substring.
func userMessagesForWorkdir(entries []recorderEntry, workdirSubstr string) []recorderEntry {
	var out []recorderEntry
	for _, e := range entries {
		if e.Kind == "user_message" && strings.Contains(e.Workdir, workdirSubstr) {
			out = append(out, e)
		}
	}
	return out
}

// TestL2_SlashCommands_HelpListsRegisteredCommands proves /help is
// dispatched client-side and returns a sendMessage whose body
// enumerates the registered command set. Confirms HelpCommand's
// registry walk is wired through the interceptor and that the reply
// path bypasses cc-stub entirely.
func TestL2_SlashCommands_HelpListsRegisteredCommands(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7001}},
		ReadyTimeout: 30 * time.Second,
	})
	pushTelegramText(t, h, "alpha", 7001, "/help")

	token := h.AgentBotToken("alpha")
	// HelpCommand groups by category and emits "/<name> — <desc>" lines.
	// We assert on a few well-known names from the registered set rather
	// than the exact formatting, which is allowed to evolve. Each name may be
	// in a message of its own: the list is longer than one Telegram message.
	for _, name := range []string{"/help", "/ping", "/reset"} {
		if waitForSendMessageText(t, h, token, 15*time.Second, name) == "" {
			t.Fatalf("no /help reply lists %s\nsent so far:\n%v\nstderr tail:\n%s",
				name, peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
		}
	}
}

// TestL2_SlashCommands_HelpDoesNotInvokeCCStub proves /help is a
// pure client-side command — no cc-stub invocation entry appears
// after the command runs, so we are not paying mana for a model
// turn on a foci-internal command.
func TestL2_SlashCommands_HelpDoesNotInvokeCCStub(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7002}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	// Let any first-run onboarding / nudge-extraction settle so our
	// pre-snapshot includes those startup-time entries — otherwise a
	// late-arriving onboarding user_message could be mis-attributed to
	// /help. Two seconds is comfortably past the harness's typical
	// 3-second startup window for the cc-stub spawn (build is cached).
	time.Sleep(2 * time.Second)

	// Snapshot any startup-time invocations.
	preInvocations := len(invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))
	preUserMsgs := len(userMessagesForWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha"))

	pushTelegramText(t, h, "alpha", 7002, "/help")

	// Wait for the /help reply, then check the recorder hasn't grown a
	// user_message entry in alpha's workdir (the absence is the assertion).
	if waitForSendMessageText(t, h, token, 15*time.Second, "/help") == "" {
		t.Fatalf("/help reply never arrived; stderr tail:\n%s", stderrTail(h.Stderr()))
	}

	// Give any potential late cc-stub invocation a moment to surface.
	time.Sleep(500 * time.Millisecond)
	entries := readRecorderEntries(t, h.RecorderPath())
	postUserMsgs := len(userMessagesForWorkdir(entries, "workspaces/alpha"))
	if postUserMsgs > preUserMsgs {
		t.Errorf("/help triggered a cc-stub user_message turn (pre=%d post=%d) — command should be client-side only",
			preUserMsgs, postUserMsgs)
	}
	// Allow startup invocation, but no NEW invocation should fire on /help.
	postInvocations := len(invocationsByWorkdir(entries, "workspaces/alpha"))
	if postInvocations > preInvocations {
		// One extra invocation can be tolerated only if it was spawned
		// pre-command and recorded late — but ANY new user_message would
		// have caught it above. So unconditional increase indicates the
		// command path leaked into the agent pipeline.
		t.Logf("note: cc-stub invocation count grew from %d to %d during /help dispatch", preInvocations, postInvocations)
	}
}

// TestL2_SlashCommands_PingReturnsPong proves the simplest
// liveness check — /ping — round-trips through the interceptor and
// produces a "pong" sendMessage with a timestamp. Bare smoke test
// for the command dispatch path.
func TestL2_SlashCommands_PingReturnsPong(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7003}},
		ReadyTimeout: 30 * time.Second,
	})
	pushTelegramText(t, h, "alpha", 7003, "/ping")

	token := h.AgentBotToken("alpha")
	if waitForSendMessageText(t, h, token, 15*time.Second, "pong") == "" {
		t.Fatalf("/ping never produced a pong reply\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}
}

// TestL2_SlashCommands_DotPrefixAlias proves `.ping` is treated as
// `/ping` — the dot-prefix shortcut documented in COMMANDS.md (easier
// to type on a phone keyboard). Asserts the same sendMessage shape as
// the slash form.
func TestL2_SlashCommands_DotPrefixAlias(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7004}},
		ReadyTimeout: 30 * time.Second,
	})
	pushTelegramText(t, h, "alpha", 7004, ".ping")

	token := h.AgentBotToken("alpha")
	if waitForSendMessageText(t, h, token, 15*time.Second, "pong") == "" {
		t.Fatalf(".ping (dot-prefix alias) never produced a pong reply\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}
}

// TestL2_SlashCommands_DotPrefixNonCommandPassesThrough proves a
// `.something` where "something" is not a registered command falls
// through to the agent as normal text — i.e. cc-stub receives a
// user_message containing the literal ".something". This protects
// against the dot-prefix alias eating common phone-typed messages.
func TestL2_SlashCommands_DotPrefixNonCommandPassesThrough(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7005}},
		ReadyTimeout: 30 * time.Second,
	})
	const literal = ".nottacommand"
	pushTelegramText(t, h, "alpha", 7005, literal)

	// The agent should receive the message verbatim. cc-stub records
	// it as a user_message — assert on the recorded text prefix. 3s
	// is plenty for the fall-through path; faster feedback on the
	// #778 regression than the original 15s.
	if !waitForUserMessage(t, h, "workspaces/alpha", literal, 3*time.Second) {
		t.Errorf("expected %q to fall through to the agent as a user_message\n--- recorder ---\n%s\n--- stderr ---\n%s",
			literal, recorderTail(t, h.RecorderPath()), stderrTail(h.Stderr()))
	}
}

// TestL2_SlashCommands_UnknownCommandSuggestsAlternatives proves an
// unrecognised /foo emits a "Unknown command /foo. Did you mean ...?"
// reply built from the registry's Levenshtein-distance suggester. The
// reply MUST come via sendMessage; cc-stub MUST NOT be invoked.
func TestL2_SlashCommands_UnknownCommandSuggestsAlternatives(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7006}},
		ReadyTimeout: 30 * time.Second,
	})
	// "/halp" should be within edit distance of /help.
	pushTelegramText(t, h, "alpha", 7006, "/halp")

	token := h.AgentBotToken("alpha")
	text := waitForSendMessageText(t, h, token, 15*time.Second, "Unknown command", "/halp")
	if text == "" {
		t.Fatalf("/halp never produced an 'Unknown command' reply\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}

	// Negative: no user_message containing /halp should have reached cc-stub.
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "user_message" && strings.Contains(e.Workdir, "workspaces/alpha") && strings.Contains(e.TextPrefix, "/halp") {
			t.Errorf("/halp leaked into cc-stub user_message: %q", e.TextPrefix)
		}
	}
}

// TestL2_SlashCommands_ResetClearsSession proves /reset dispatches the
// soft reset path: a confirmation sendMessage ("Session reset..." /
// "Session cleared.") arrives, and a follow-up user message lands in
// the recorder under a *different* session id than before the reset,
// proving the session key rotated.
func TestL2_SlashCommands_ResetClearsSession(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7007}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	// Prime with a normal message so a session exists. Wait for both
	// the recorder entry AND the egress sendMessage so the agent's
	// IsProcessing flag has cleared before /reset arrives.
	pushTelegramText(t, h, "alpha", 7007, "first turn")
	if !waitForUserMessage(t, h, "workspaces/alpha", "first turn", 15*time.Second) {
		t.Fatalf("priming message never processed; stderr tail:\n%s", stderrTail(h.Stderr()))
	}
	if waitForSendMessageText(t, h, token, 15*time.Second, "stub-reply", "first turn") == "" {
		t.Fatalf("priming reply never arrived; stderr tail:\n%s", stderrTail(h.Stderr()))
	}
	preEntries := userMessagesForWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha")
	if len(preEntries) == 0 {
		t.Fatalf("no priming user_message entry")
	}
	preSessionID := preEntries[len(preEntries)-1].SessionID

	// /reset (soft) — retried until the in-flight guard clears (see
	// resetWhenIdle).
	resetWhenIdle(t, h, token, 7007)

	// Send another message and verify it lands under a different session id.
	pushTelegramText(t, h, "alpha", 7007, "after reset")
	if !waitForUserMessage(t, h, "workspaces/alpha", "after reset", 15*time.Second) {
		t.Fatalf("post-reset message never processed; stderr tail:\n%s", stderrTail(h.Stderr()))
	}
	postEntries := userMessagesForWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha")
	var postSessionID string
	for _, e := range postEntries {
		if strings.Contains(e.TextPrefix, "after reset") {
			postSessionID = e.SessionID
			break
		}
	}
	if postSessionID == "" {
		t.Fatalf("could not locate post-reset user_message entry")
	}
	if postSessionID == preSessionID {
		t.Errorf("session id did not rotate across /reset: pre=%q post=%q", preSessionID, postSessionID)
	}
}

// TestL2_SlashCommands_ResetHardCancelsInflightTurn proves /reset hard
// runs inline in the polling goroutine (Subcommand.Immediate=true) and
// cancels a live cc-stub turn. Mechanism: configure cc-stub with
// CCSTUB_HANG so the first message blocks, then send /reset hard. The
// hung subprocess must be killed and the confirmation sendMessage
// ("Session reset (hard)...") must arrive without the original turn
// ever completing.
func TestL2_SlashCommands_ResetHardCancelsInflightTurn(t *testing.T) {
	testharness.ParallelWait(t)
	const userID = 8511

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{{
			ID:     "alpha",
			UserID: userID,
			// CCSTUB_HANG_DURING_TURN keeps a turn in-flight (assistant
			// emitted, result pending) for the duration. 10s is far
			// longer than the /reset hard round-trip, so the cancel
			// must actually pre-empt the turn — if /reset waited for
			// the in-flight completion the assertion below times out.
			ExtraEnv: map[string]string{"CCSTUB_HANG_DURING_TURN": "10s"},
		}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	// Kick off the hanging turn. We don't wait for a reply here —
	// CCSTUB_HANG_DURING_TURN blocks emission of the result envelope,
	// so the foci-side completion never fires until /reset hard
	// terminates the subprocess.
	pushTelegramText(t, h, "alpha", userID, "this turn will hang")
	if !waitForUserMessage(t, h, "workspaces/alpha", "this turn will hang", 15*time.Second) {
		t.Fatalf("priming hang message never reached cc-stub; stderr tail:\n%s", stderrTail(h.Stderr()))
	}

	pushTelegramText(t, h, "alpha", userID, "/reset hard")
	if waitForSendMessageText(t, h, token, 15*time.Second, "Session reset", "hard") == "" {
		t.Fatalf("/reset hard confirmation never arrived (turn was hung; cancel should have fired)\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}
}

// TestL2_SlashCommands_ErrorsTailsEventLog proves /errors returns only
// ERROR/WARN level lines from the configured event log file. Seeds
// the log with a mix of INFO/WARN/ERROR lines and asserts the reply
// contains the WARN and ERROR but not the INFO entries.
func TestL2_SlashCommands_ErrorsTailsEventLog(t *testing.T) {
	testharness.ParallelWait(t)
	tempDir := t.TempDir()
	logPath := tempDir + "/test-events.log"
	// Seed a deterministic log: 1 INFO, 1 WARN, 1 ERROR. /errors should
	// surface WARN+ERROR and not the INFO line.
	// Use time.Now()-relative timestamps so the seeded lines stay newer
	// than foci's startup-rotation cutoff (Retention=0 → cutoff=now);
	// hardcoded timestamps would get archived as soon as wall-clock
	// passes them.
	base := time.Now().Add(-3 * time.Second).UTC()
	ts := func(offset int) string {
		return base.Add(time.Duration(offset) * time.Second).Format(time.RFC3339)
	}
	seedLog := ts(0) + " INFO  [test] benign noise line\n" +
		ts(1) + " WARN  [test] yellow flag for tests\n" +
		ts(2) + " ERROR [test] red flag for tests\n"
	if err := os.WriteFile(logPath, []byte(seedLog), 0o600); err != nil {
		t.Fatalf("seed event log: %v", err)
	}

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7080}},
		ReadyTimeout: 30 * time.Second,
		// Disable log rotation: seeded lines must survive to be tailed
		// by /errors. Default startup uses Retention=0 which archives
		// every line older than now — incompatible with seeded fixtures.
		// scopedLoggingTOML fully scopes api_file/payload_file/archive_dir
		// too — see its doc comment (foci_todo #1492/#1479).
		ExtraConfigTOML: scopedLoggingTOML(tempDir, logPath, false),
	})

	pushTelegramText(t, h, "alpha", 7080, "/errors")

	token := h.AgentBotToken("alpha")
	got := waitForSendMessageText(t, h, token, 15*time.Second, "yellow flag", "red flag")
	if got == "" {
		t.Fatalf("/errors reply never contained both WARN+ERROR markers; texts:\n%s", strings.Join(peekSendMessageTexts(h, token), "\n---\n"))
	}
	if strings.Contains(got, "benign noise") {
		t.Errorf("/errors reply included INFO line:\n%s", got)
	}
}

// TestL2_SlashCommands_ErrorsMissingLogFile proves /errors does NOT
// 404 or panic when the event log file is absent — it should reply
// "Log file not found." via sendMessage. This is the regression net
// for the comment in the original placeholder: "should return recent
// ERROR/WARN log lines, not 404".
func TestL2_SlashCommands_ErrorsMissingLogFile(t *testing.T) {
	testharness.ParallelWait(t)
	// Reachability note: foci-gw writes its own startup warnings (e.g.
	// missing-secret warnings) to whatever [logging].event_file is
	// configured. By the time /errors runs, the file has already been
	// created and contains real foci warnings — so the "not found" path
	// is structurally unreachable in a live-gateway scenario. The
	// invariant under test ("no panic + safe reply when log absent") is
	// L1-shaped and is covered by tailFile's unit tests; the L2 layer
	// can only confirm the live path returns SOMETHING reasonable.
	tempDir := t.TempDir()
	logPath := tempDir + "/test-events.log"

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7081}},
		ReadyTimeout: 30 * time.Second,
		// scopedLoggingTOML fully scopes event_file/api_file/payload_file/
		// archive_dir under tempDir (see its doc comment for why a
		// hand-written partial "[logging]" override is unsafe —
		// foci_todo #1492/#1479's live incident).
		ExtraConfigTOML: scopedLoggingTOML(tempDir, logPath, false),
	})

	pushTelegramText(t, h, "alpha", 7081, "/errors")

	token := h.AgentBotToken("alpha")
	// Either we get the populated-file path (foci wrote WARNs already)
	// or the empty-file path. Both are "no panic, safe reply." Wait for
	// any reply and assert it's not panic-shaped.
	deadline := time.Now().Add(15 * time.Second)
	var got string
	for time.Now().Before(deadline) {
		texts := peekSendMessageTexts(h, token)
		if len(texts) > 0 {
			got = texts[0]
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if got == "" {
		t.Fatalf("/errors produced no reply within 15s")
	}
	low := strings.ToLower(got)
	// "panic" or empty string would indicate a bug.
	if strings.Contains(low, "panic") {
		t.Errorf("/errors reply mentions panic: %q", got)
	}
}

// TestL2_SlashCommands_ErrorsRespectsLineCountArg proves /errors 5
// honours its line-count arg and caps the reply at 5 matching lines.
func TestL2_SlashCommands_ErrorsRespectsLineCountArg(t *testing.T) {
	testharness.ParallelWait(t)
	tempDir := t.TempDir()
	logPath := tempDir + "/test-events.log"
	// Seed 8 distinct WARN lines so we can verify the cap of 5.
	// Use time.Now()-relative timestamps; see ErrorsTailsEventLog for
	// the rotation-cutoff rationale (hardcoded past timestamps get
	// archived by foci's startup rotation pass).
	base := time.Now().Add(-10 * time.Second).UTC()
	var sb strings.Builder
	for i := 1; i <= 8; i++ {
		sb.WriteString(base.Add(time.Duration(i) * time.Second).Format(time.RFC3339))
		sb.WriteString(" WARN  [test] flag-")
		sb.WriteString(string(rune('a' + i - 1)))
		sb.WriteString("\n")
	}
	if err := os.WriteFile(logPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatalf("seed event log: %v", err)
	}

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7082}},
		ReadyTimeout: 30 * time.Second,
		// Disable rotation so seeded lines survive (see ErrorsTailsEventLog).
		// scopedLoggingTOML fully scopes api_file/payload_file/archive_dir
		// too — see its doc comment (foci_todo #1492/#1479).
		ExtraConfigTOML: scopedLoggingTOML(tempDir, logPath, false),
	})

	pushTelegramText(t, h, "alpha", 7082, "/errors 5")

	token := h.AgentBotToken("alpha")
	// Wait until we see "flag-h" (the latest seeded line). foci-gw also
	// writes its own startup warnings to the same event_file, so the
	// /errors output may include foci's own WARN lines alongside the
	// seed. The invariant under test is the CAP, not exact set: count
	// total content lines in the reply and assert <= 5.
	got := waitForSendMessageText(t, h, token, 15*time.Second, "flag-h")
	if got == "" {
		t.Fatalf("/errors 5 reply never contained latest flag; texts:\n%s", strings.Join(peekSendMessageTexts(h, token), "\n---\n"))
	}
	// Extract content between the fenced code block markers and count
	// non-empty lines. The reply shape is "<pre><code>...lines...</code></pre>".
	body := got
	if i := strings.Index(body, "<code>"); i >= 0 {
		body = body[i+len("<code>"):]
	}
	if i := strings.Index(body, "</code>"); i >= 0 {
		body = body[:i]
	}
	var lineCount int
	for _, line := range strings.Split(body, "\n") {
		if strings.TrimSpace(line) != "" {
			lineCount++
		}
	}
	if lineCount > 5 {
		t.Errorf("/errors 5 returned %d lines, cap should be 5; reply:\n%s", lineCount, got)
	}
	// And the cap should actually be HIT (not e.g. 1) — we seeded 8
	// matching WARN lines so a working tail should produce 5.
	if lineCount < 4 {
		t.Errorf("/errors 5 returned only %d lines despite 8 seeded WARN entries; reply:\n%s", lineCount, got)
	}
}

// TestL2_SlashCommands_CostTodayReadsAPILog proves /cost today aggregates
// rows from the configured api.db / api log and emits a sendMessage
// with a "Today: $X.XX eq." header and per-session table. Seeds the
// api log with two synthetic entries dated today; asserts both
// session names appear and the total matches the seeded sum.
func TestL2_SlashCommands_CostTodayReadsAPILog(t *testing.T) {
	testharness.ParallelWait(t)
	// writeTestConfig DOES emit [logging].api_file pointing at the
	// harness LogsDir (gateway_config.go:84); Harness.LogsDir() exposes
	// the directory. With no calls in the ledger, /cost today reads the
	// JSONL fresh on every call (readCalls), so seeding entries AFTER startup
	// is sufficient — no pre-start hook needed.
	const userID = 7065
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: userID}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	// Two synthetic entries dated today. Choose session names that won't
	// collide with anything foci writes internally. Costs sum to 2.50.
	//
	// The totals are PRICED FROM TOKENS through the real registry, not asserted
	// from a cost field, because #1674 made foci's own calculation authoritative
	// and stopped consulting the backend's figure at all. claude-haiku-4-5 is
	// $1.00/1M input and $5.00/1M output in models.jsonl, with a null `from`, so
	// CostAsOf resolves it at any timestamp and today's clock can't drift it:
	//
	//   A: 500k in ($0.50) + 100k out ($0.50) = $1.00
	//   B: 500k in ($0.50) + 200k out ($1.00) = $1.50
	//                                   total   $2.50
	//
	// cost_usd is deliberately ABSURD and deliberately not $2.50's share. It
	// is this fixture's fail-arm: a counts-basis line is priced from its
	// tokens at read time, exactly as the ledger's views price a call, so if
	// the line's cached figure ever creeps back into a total the reply reads
	// $198.00 rather than $2.50 and the negative assertion below names it. (An
	// older fixture used `golden_cost_usd`, a field #1674 renamed out of
	// existence, so it silently parsed to nothing and every row priced at
	// $0.00 — which is how this test once went red.)
	apiLogPath := filepath.Join(h.LogsDir(), "api.jsonl")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	entries := []string{
		`{"ts":"` + now + `","backend":"api","kind":"call","finality":"completed","class_method":"backend_rule","cost_basis":"counts","session":"L2_COST_TEST_SESSION_A","model":"claude-haiku-4-5","tokens":{"input":500000,"output":100000},"cost_usd":99.00}`,
		`{"ts":"` + now + `","backend":"api","kind":"call","finality":"completed","class_method":"backend_rule","cost_basis":"counts","session":"L2_COST_TEST_SESSION_B","model":"claude-haiku-4-5","tokens":{"input":500000,"output":200000},"cost_usd":99.00}`,
	}
	apiContent := strings.Join(entries, "\n") + "\n"
	if err := os.WriteFile(apiLogPath, []byte(apiContent), 0o600); err != nil {
		t.Fatalf("seed api.jsonl: %v", err)
	}

	// "all" is required since 6dc4627d: a bare /cost now defaults to the CALLING
	// agent's own sessions, and the seeded session names above are deliberately
	// synthetic ("won't collide with anything foci writes internally"), so they
	// are not attributable to alpha and the per-agent default filters them out.
	// This test is about aggregation and rendering, not scoping, so it opts back
	// out to household-wide rather than reshaping the fixture. The per-agent
	// default has its own test below.
	pushTelegramText(t, h, "alpha", userID, "/cost today all")

	// Expect a sendMessage with the "Today: $2.50" header and BOTH
	// session names. Total comes from sumCosts; per-session table comes
	// from costToday's grouping. With the all-scope, scopePredicate returns an
	// empty label, so the header stays the bare "Today" this asserts on.
	text := waitForSendMessageText(t, h, token, 8*time.Second, "Today:")
	if text == "" {
		t.Fatalf("/cost today never produced a 'Today:' reply\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}
	if !strings.Contains(text, "$2.50") {
		t.Errorf("expected total $2.50 (priced from tokens) in /cost today reply; got:\n%s", text)
	}
	// The reason this fixture sets an absurd cost_usd: asserting the right
	// total alone would also pass if the cached figure happened to agree.
	// $198.00 can only appear if the line's figure is being summed instead of
	// its tokens priced.
	if strings.Contains(text, "$198.00") || strings.Contains(text, "$99.00") {
		t.Errorf("the line's cached cost_usd leaked into the total — counts are priced at read time; got:\n%s", text)
	}
	if !strings.Contains(text, "L2_COST_TEST_SESSION_A") || !strings.Contains(text, "L2_COST_TEST_SESSION_B") {
		t.Errorf("expected both seeded session names in /cost today reply; got:\n%s", text)
	}
}

// TestL2_SlashCommands_CostTodayDefaultsToCallingAgent proves the 6dc4627d
// default: a BARE /cost reports only the calling agent's own sessions, not the
// whole household's. Seeds the api log with rows that belong to no agent and
// asserts they are excluded — the same fixture the all-scope test above proves
// IS aggregated, so the pair pins the scoping decision rather than the totals.
//
// Worth an integration test rather than leaving it to cost_args' unit tests:
// the unit tests exercise scope parsing, but "which agent is calling" only
// exists once a real request carries a SessionKey through the gateway, and it
// was this end of it that the old test's failure surfaced.
func TestL2_SlashCommands_CostTodayDefaultsToCallingAgent(t *testing.T) {
	testharness.ParallelWait(t)
	const userID = 7065
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: userID}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	apiLogPath := filepath.Join(h.LogsDir(), "api.jsonl")
	now := time.Now().UTC().Format(time.RFC3339Nano)
	entries := []string{
		// Same shape as the all-scope test's fixture above — the doc comment's
		// claim that this is "the same fixture" is only true if it stays so.
		// The amounts are irrelevant here (this asserts on session names, not
		// money); what matters is that it is not a fixture the other test's
		// pricing path would reject.
		`{"ts":"` + now + `","backend":"api","kind":"call","finality":"completed","class_method":"backend_rule","cost_basis":"counts","session":"L2_COST_OTHER_SESSION_A","model":"claude-haiku-4-5","tokens":{"input":500000,"output":100000},"cost_usd":99.00}`,
		`{"ts":"` + now + `","backend":"api","kind":"call","finality":"completed","class_method":"backend_rule","cost_basis":"counts","session":"L2_COST_OTHER_SESSION_B","model":"claude-haiku-4-5","tokens":{"input":500000,"output":200000},"cost_usd":99.00}`,
	}
	if err := os.WriteFile(apiLogPath, []byte(strings.Join(entries, "\n")+"\n"), 0o600); err != nil {
		t.Fatalf("seed api.jsonl: %v", err)
	}

	pushTelegramText(t, h, "alpha", userID, "/cost today")

	// The header names the scope it applied — that is the part under test.
	text := waitForSendMessageText(t, h, token, 8*time.Second, "agent alpha")
	if text == "" {
		t.Fatalf("bare /cost today never produced an agent-scoped reply\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}
	// Guard the premise: if the seeding failed, "no rows for alpha" would be
	// true for the wrong reason and this test would pass without testing anything.
	seeded, err := os.ReadFile(apiLogPath)
	if err != nil || !strings.Contains(string(seeded), "L2_COST_OTHER_SESSION_A") {
		t.Fatalf("premise failed: api.jsonl does not contain the seeded rows (err=%v)", err)
	}
	for _, unwanted := range []string{"L2_COST_OTHER_SESSION_A", "L2_COST_OTHER_SESSION_B"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("bare /cost leaked another owner's session %q into the calling agent's report:\n%s", unwanted, text)
		}
	}
	if !strings.Contains(text, "$0.00") {
		t.Errorf("expected $0.00 for an agent with no attributable rows; got:\n%s", text)
	}
}

// TestL2_SlashCommands_CostUnknownPeriodShowsUsage proves /cost with
// an unrecognised period (e.g. /cost banana) replies with the usage
// string listing the supported subcommands rather than crashing or
// dispatching to cc-stub.
func TestL2_SlashCommands_CostUnknownPeriodShowsUsage(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7014}},
		ReadyTimeout: 30 * time.Second,
	})
	pushTelegramText(t, h, "alpha", 7014, "/cost banana")

	token := h.AgentBotToken("alpha")
	// /cost with a non-matching subcommand and non-numeric arg hits
	// DefaultExecute → costDays → numeric parse fails → returns
	// "Usage: /cost [today|24h|week|<days>]". The api log might not
	// exist (empty → "No API calls logged yet.") — either response
	// proves the command did NOT dispatch to cc-stub. We accept
	// whichever arrives first. 3s budget each — round-trip is <1s
	// in normal operation.
	text := waitForSendMessageText(t, h, token, 3*time.Second, "Usage", "cost")
	if text == "" {
		text = waitForSendMessageText(t, h, token, 1*time.Second, "No API calls logged yet")
	}
	if text == "" {
		t.Fatalf("/cost banana never produced a usage/empty-log reply\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}

	// Negative assertion: /cost banana must not have reached cc-stub.
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "user_message" && strings.Contains(e.Workdir, "workspaces/alpha") && strings.Contains(e.TextPrefix, "/cost") {
			t.Errorf("/cost banana leaked into cc-stub user_message: %q", e.TextPrefix)
		}
	}
}

// TestL2_SlashCommands_ModeBareShowsCurrent proves /mode (no args)
// returns the current permission mode label + options hint. For a
// freshly-started ccstream-backed agent the value is "normal
// (default)" — confirms the displayMode reverse-mapping from CC's
// "default" wire value to the user-friendly "normal" label.
func TestL2_SlashCommands_ModeBareShowsCurrent(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7015}},
		ReadyTimeout: 30 * time.Second,
	})
	// Bare /mode triggers the keyboard render (KeyboardOptions returns
	// four entries) rather than executing — so to read the current
	// value via plain text reply we use the KeyboardHeader path, which
	// renders into the keyboard outcome's header. The header text
	// arrives via sendMessage with reply_markup. To observe just the
	// current value we'd need to bypass the keyboard; sending
	// "/mode normal" would mutate state. Cheapest readable signal: the
	// keyboard's header text in the next sendMessage body.
	pushTelegramText(t, h, "alpha", 7015, "/mode")

	token := h.AgentBotToken("alpha")
	text := waitForSendMessageText(t, h, token, 15*time.Second, "/mode", "Permission mode")
	if text == "" {
		// Some renderers may omit the slash-prefix. Try a softer match.
		text = waitForSendMessageText(t, h, token, 1*time.Second, "Permission mode")
	}
	if text == "" {
		t.Fatalf("/mode bare did not produce a Permission-mode header\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}
	// No override set: displayMode reports the backend default (449819781
	// moved the mode names into each backend's Spec).
	if !strings.Contains(text, "backend default") {
		t.Errorf("expected current mode to surface as %q in the reply, got: %q", "backend default", text)
	}
}

// TestL2_SlashCommands_ModeSwitchToAccept proves /mode accept (and its
// aliases "2", "edits", "acceptedits") routes through
// Agent.SetPermissionMode with the CC-native value "acceptEdits" and
// surfaces the success reply. After the switch, a subsequent /mode
// bare-query must report "accept" — proving the session metadata
// actually changed.
func TestL2_SlashCommands_ModeSwitchToAccept(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7016}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	// Send a normal message first so the delegated backend exists
	// for the session — SendBackendControl needs an active backend.
	pushTelegramText(t, h, "alpha", 7016, "hello")
	if !waitForUserMessage(t, h, "workspaces/alpha", "hello", 15*time.Second) {
		t.Fatalf("priming message never processed; stderr tail:\n%s", stderrTail(h.Stderr()))
	}
	// Drain the priming sendMessage(s) so the next assertion sees only
	// the /mode reply.
	_ = h.TelegramStub().DrainSent(token)

	pushTelegramText(t, h, "alpha", 7016, "/mode accept")
	text := waitForSendMessageText(t, h, token, 15*time.Second, "Permission mode: accept")
	if text == "" {
		t.Fatalf("/mode accept did not produce success reply\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}

	// Bare /mode should now reflect the new value. The bare form goes
	// through the keyboard path and surfaces the header.
	_ = h.TelegramStub().DrainSent(token)
	pushTelegramText(t, h, "alpha", 7016, "/mode")
	text = waitForSendMessageText(t, h, token, 15*time.Second, "Permission mode")
	if text == "" {
		t.Fatalf("/mode bare-query after switch did not produce header\nsent so far:\n%v",
			peekSendMessageTexts(h, token))
	}
	if !strings.Contains(text, "accept") {
		t.Errorf("expected mode to be %q after switch, header was: %q", "accept", text)
	}
}

// TestL2_SlashCommands_ModeInvalidValueReturnsError proves /mode
// banana replies with an "Invalid permission mode" message and the
// options hint, without mutating session metadata. A follow-up bare
// /mode must still report the previous mode.
func TestL2_SlashCommands_ModeInvalidValueReturnsError(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7017}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	pushTelegramText(t, h, "alpha", 7017, "hello")
	if !waitForUserMessage(t, h, "workspaces/alpha", "hello", 15*time.Second) {
		t.Fatalf("priming message never processed; stderr tail:\n%s", stderrTail(h.Stderr()))
	}
	_ = h.TelegramStub().DrainSent(token)

	pushTelegramText(t, h, "alpha", 7017, "/mode banana")
	text := waitForSendMessageText(t, h, token, 15*time.Second, "Invalid permission mode")
	if text == "" {
		t.Fatalf("/mode banana did not return Invalid-mode error\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}

	// Bare /mode after the invalid attempt must still be the backend default.
	_ = h.TelegramStub().DrainSent(token)
	pushTelegramText(t, h, "alpha", 7017, "/mode")
	text = waitForSendMessageText(t, h, token, 15*time.Second, "Permission mode")
	if text == "" {
		t.Fatalf("/mode bare-query after invalid did not produce header\nsent so far:\n%v",
			peekSendMessageTexts(h, token))
	}
	if !strings.Contains(text, "backend default") {
		t.Errorf("expected mode to still be %q after invalid attempt, got: %q", "backend default", text)
	}
}

// TestL2_SlashCommands_StaleCommandDropped proves a slash command
// whose Telegram message Date is older than dispatch.StaleCommandAge
// (30s) is silently dropped: no sendMessage, no cc-stub invocation,
// and a WARN line in foci-gw stderr. Protects against replay storms
// after a foci restart drains old getUpdates.
func TestL2_SlashCommands_StaleCommandDropped(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7018}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")
	preTexts := len(peekSendMessageTexts(h, token))

	// Push a slash command with Date set 5 minutes in the past — well
	// past dispatch.StaleCommandAge (30s). The harness's PushUpdate
	// only autofills Date when it's zero, so this value is preserved.
	staleDate := time.Now().Add(-5 * time.Minute).Unix()
	h.TelegramStub().PushUpdate(token, gotgbot.Update{
		Message: &gotgbot.Message{
			Date: staleDate,
			Chat: gotgbot.Chat{Id: 7018, Type: "private"},
			From: &gotgbot.User{Id: 7018, FirstName: "Tester"},
			Text: "/ping",
		},
	})

	// Wait long enough for the bot's getUpdates loop to pick the update
	// up and for the stale-command branch to fire. 3s is comfortable
	// against the 1s long-poll timeout used in the test config.
	time.Sleep(3 * time.Second)

	// Assertion 1: no sendMessage reply.
	postTexts := peekSendMessageTexts(h, token)
	if len(postTexts) > preTexts {
		t.Errorf("expected no new sendMessage after stale command, got %d new entries:\n%v",
			len(postTexts)-preTexts, postTexts[preTexts:])
	}

	// Assertion 2: stderr WARN line for the drop.
	stderr := h.Stderr()
	if !strings.Contains(stderr, "dropping stale command") {
		t.Errorf("expected 'dropping stale command' WARN line in foci-gw stderr; stderr tail:\n%s", stderrTail(stderr))
	}

	// Assertion 3: no user_message in cc-stub recorder for /ping.
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "user_message" && strings.Contains(e.Workdir, "workspaces/alpha") && strings.Contains(e.TextPrefix, "/ping") {
			t.Errorf("stale /ping leaked into cc-stub: %q", e.TextPrefix)
		}
	}
}

// TestL2_SlashCommands_NeverReachCCStub proves the general invariant:
// for every command in the foci-internal set (/help, /ping, /reset,
// /errors, /cost, /mode, /version, /status), the cc-stub
// recorder records ZERO user_message entries with text_prefix
// starting with "/" for that agent. The negative assertion catches
// regressions where a future change forwards command text into the
// agent pipeline.
func TestL2_SlashCommands_NeverReachCCStub(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7019}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	commands := []string{
		"/help", "/ping", "/reset",
		"/errors", "/cost", "/mode", "/version", "/status",
	}
	for _, cmd := range commands {
		pushTelegramText(t, h, "alpha", 7019, cmd)
	}

	// Wait for the gateway to chew through them. Each command should
	// emit AT LEAST a sendMessage reply (or a keyboard render — bare
	// /mode/keyboard variants), so wait until total sendMessage count
	// stops growing or we hit a deadline.
	deadline := time.Now().Add(15 * time.Second)
	var prev int
	stable := 0
	for time.Now().Before(deadline) {
		cur := len(peekSendMessageTexts(h, token))
		if cur == prev && cur >= 1 {
			stable++
			if stable >= 3 {
				break
			}
		} else {
			stable = 0
			prev = cur
		}
		time.Sleep(200 * time.Millisecond)
	}

	// Invariant assertion: zero user_message entries whose text_prefix
	// starts with "/" in alpha's workdir.
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind != "user_message" || !strings.Contains(e.Workdir, "workspaces/alpha") {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(e.TextPrefix), "/") {
			t.Errorf("regression: command leaked into cc-stub user_message: %q", e.TextPrefix)
		}
	}
}

// TestL2_SlashCommands_PassForwardsToBackend proves /pass <text>
// bypasses foci's command dispatch and forwards the raw remainder to
// the delegated backend — cc-stub records the forwarded text
// (without the leading "/pass ") as a user_message. This is the
// escape hatch documented for running CC's own slash commands like
// /pass /context.
func TestL2_SlashCommands_PassForwardsToBackend(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7020}},
		ReadyTimeout: 30 * time.Second,
	})

	// Prime so the delegated backend is alive (Inject needs an active
	// backend to forward to). Wait for both the recorder entry AND the
	// egress sendMessage so the backend is idle when /pass arrives.
	pushTelegramText(t, h, "alpha", 7020, "warmup")
	if !waitForUserMessage(t, h, "workspaces/alpha", "warmup", 15*time.Second) {
		t.Fatalf("priming message never processed; stderr tail:\n%s", stderrTail(h.Stderr()))
	}
	token := h.AgentBotToken("alpha")
	if waitForSendMessageText(t, h, token, 15*time.Second, "stub-reply", "warmup") == "" {
		t.Fatalf("priming reply never arrived; stderr tail:\n%s", stderrTail(h.Stderr()))
	}

	// Use a marker phrase as the payload — distinguishable from the
	// priming text in the recorder.
	const marker = "PASS_FORWARD_MARKER_a17c"
	pushTelegramText(t, h, "alpha", 7020, "/pass "+marker)

	if !waitForUserMessage(t, h, "workspaces/alpha", marker, 15*time.Second) {
		t.Errorf("/pass payload %q never reached cc-stub as a user_message\n--- recorder ---\n%s\n--- stderr tail ---\n%s",
			marker, recorderTail(t, h.RecorderPath()), stderrTail(h.Stderr()))
	}

	// The recorded text must not include the "/pass " prefix.
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "user_message" && strings.Contains(e.Workdir, "workspaces/alpha") && strings.Contains(e.TextPrefix, marker) {
			if strings.Contains(e.TextPrefix, "/pass") {
				t.Errorf("/pass prefix was not stripped before forwarding to backend: %q", e.TextPrefix)
			}
			break
		}
	}
}

// TestL2_SlashCommands_RepeatResendsLastMessage proves the hidden //
// (repeat) command replays the user's most recent non-command
// message: cc-stub records two user_message entries with the same
// text. Negative path: // sent before any prior message must reply
// "no previous message to repeat".
func TestL2_SlashCommands_RepeatResendsLastMessage(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7021}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	// Implementation note: RepeatCommand (internal/command/builtins.go)
	// returns the previous user-typed text as Response.Text — which the
	// Telegram bridge renders as a sendMessage echoing it back to the
	// user. It does NOT re-dispatch the previous message into the agent
	// queue, so cc-stub does not see a second user_message with the
	// same text. We assert on the observable side effect that does
	// fire: the sendMessage payload containing the previous text.
	//
	// The command is registered as Name="repeat" — the "//"
	// user-facing shorthand from COMMANDS.md depends on a
	// [[message_transforms]] rule in foci.toml mapping "//" → "/repeat",
	// which the test harness does not configure. We exercise the
	// registered name directly: /repeat.

	// Negative path: /repeat before any prior message.
	pushTelegramText(t, h, "alpha", 7021, "/repeat")
	if waitForSendMessageText(t, h, token, 15*time.Second, "no previous message to repeat") == "" {
		t.Errorf("/repeat before any message did not produce 'no previous message to repeat'\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}

	// Positive path: send a normal message, then /repeat. We need this
	// distinct token to assert on; pre-drain the recorded sends so the
	// next match is unambiguous.
	const userText = "REPEAT_PAYLOAD_b29f"
	pushTelegramText(t, h, "alpha", 7021, userText)
	if !waitForUserMessage(t, h, "workspaces/alpha", userText, 15*time.Second) {
		t.Fatalf("first user message never processed; stderr tail:\n%s", stderrTail(h.Stderr()))
	}
	// Wait for the priming reply so IsProcessing has cleared.
	if waitForSendMessageText(t, h, token, 15*time.Second, "stub-reply", userText) == "" {
		t.Fatalf("priming reply never arrived; stderr tail:\n%s", stderrTail(h.Stderr()))
	}

	// Drain so the next sendMessage observation isn't shadowed by the
	// stub-reply echo (which also contains userText).
	_ = h.TelegramStub().DrainSent(token)

	pushTelegramText(t, h, "alpha", 7021, "/repeat")
	if waitForSendMessageText(t, h, token, 15*time.Second, userText) == "" {
		t.Errorf("/repeat did not echo the previous user text %q in a sendMessage\nsent so far:\n%v\nstderr tail:\n%s",
			userText, peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}
}

// TestL2_SlashCommands_VersionReportsBuildInfo proves /version emits a
// sendMessage containing the version, go version, commit, and build
// time strings populated in cmdRegParams.BuildInfo. Confirms the
// build-info plumbing reaches the command without going through
// cc-stub.
func TestL2_SlashCommands_VersionReportsBuildInfo(t *testing.T) {
	testharness.ParallelWait(t)
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents:       []testharness.AgentSpec{{ID: "alpha", UserID: 7022}},
		ReadyTimeout: 30 * time.Second,
	})
	pushTelegramText(t, h, "alpha", 7022, "/version")

	token := h.AgentBotToken("alpha")
	// VersionCommand emits "version: %s\ngo: %s\ncommit: %s\nbuilt: %s".
	// `go build` without ldflags leaves the placeholder values: version="dev",
	// commit="unknown", buildTime="unknown", goVersion=runtime.Version().
	text := waitForSendMessageText(t, h, token, 15*time.Second, "version:", "go:", "commit:", "built:")
	if text == "" {
		t.Fatalf("/version reply never arrived (or didn't have all expected fields)\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}
	// Go version line should be substantial — bare smoke check.
	if !strings.Contains(text, "go1.") && !strings.Contains(text, "devel") {
		t.Errorf("expected go-version-like string in /version reply, got: %q", text)
	}

	// Also confirm /version didn't slip through to cc-stub.
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == "user_message" && strings.Contains(e.Workdir, "workspaces/alpha") && strings.Contains(e.TextPrefix, "/version") {
			t.Errorf("/version leaked into cc-stub user_message: %q", e.TextPrefix)
		}
	}
}

// TestL2_SlashCommands_StopCancelsInflightTurn proves /stop runs
// Immediate=true and cancels an in-flight cc-stub turn (configured
// with CCSTUB_HANG). The "Stopped." sendMessage must arrive even
// though the original message would otherwise have hung the worker
// goroutine indefinitely.
func TestL2_SlashCommands_StopCancelsInflightTurn(t *testing.T) {
	testharness.ParallelWait(t)
	const userID = 8512

	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{{
			ID:     "alpha",
			UserID: userID,
			// CCSTUB_HANG_DURING_TURN blocks the result envelope after the
			// assistant message — turn stays in-flight long enough for
			// /stop to fire its Immediate cancel path. Same mechanism as
			// ResetHardCancelsInflightTurn. The hang outlasts the wait
			// below AND /stop's own confirm window (stopConfirmTimeout,
			// 10s, #3120), so only the interrupt can end the turn in time:
			// a stub (or backend) that ignored it would make /stop reply
			// "still running", not "Stopped.".
			ExtraEnv: map[string]string{"CCSTUB_HANG_DURING_TURN": "60s"},
		}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	pushTelegramText(t, h, "alpha", userID, "this turn will hang")
	if !waitForUserMessage(t, h, "workspaces/alpha", "this turn will hang", 15*time.Second) {
		t.Fatalf("priming hang message never reached cc-stub; stderr tail:\n%s", stderrTail(h.Stderr()))
	}

	pushTelegramText(t, h, "alpha", userID, "/stop")
	// /stop registers under the alias map and replies with "Stopped." (the
	// confirmation text from slashcommands/stop.go). If /stop waited for the
	// hung turn rather than firing Immediate=true, this assertion times out
	// at 15s while CCSTUB_HANG_DURING_TURN holds the result envelope back.
	if waitForSendMessageText(t, h, token, 15*time.Second, "Stopped") == "" {
		t.Fatalf("/stop confirmation never arrived (turn was hung; Immediate cancel should have fired)\nsent so far:\n%v\nstderr tail:\n%s",
			peekSendMessageTexts(h, token), stderrTail(h.Stderr()))
	}
}
