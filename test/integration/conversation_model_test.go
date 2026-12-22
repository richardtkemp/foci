//go:build integration

package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"foci/internal/testharness"
)

// TestL2_ConversationModel_RestartAndCompaction (#3508) runs the whole chain
// against a cc-stub whose alias "stub", the harness's configured model, moves as
// a Claude Code upgrade moves "opus": a chat
// keeps its exact model across a foci restart, a compaction moves it in the
// same process, a compaction followed by a restart launches on the name.
func TestL2_ConversationModel_RestartAndCompaction(t *testing.T) {
	testharness.ParallelWait(t)
	const userID = 35081
	names := filepath.Join(t.TempDir(), "names.json")
	release := func(model string) {
		t.Helper()
		if err := os.WriteFile(names, []byte(fmt.Sprintf(`{"stub":%q}`, model)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	release("claude-stub-5-5")
	h := testharness.StartGateway(t, testharness.HarnessOptions{
		Agents: []testharness.AgentSpec{{ID: "alpha", UserID: userID,
			ExtraEnv: map[string]string{"CCSTUB_EMIT_COMPACT_BOUNDARY": "1", "CCSTUB_MODEL_NAMES": names}}},
		ReadyTimeout: 30 * time.Second,
	})
	token := h.AgentBotToken("alpha")

	say := func(marker string) {
		t.Helper()
		pushUserMessage(t, h, "alpha", userID, marker)
		if !waitForUserMessage(t, h, "workspaces/alpha", marker, 30*time.Second) {
			t.Fatalf("%s never reached cc-stub; recorder:\n%s\nstderr:\n%s", marker, recorderTail(t, h.RecorderPath()), stderrTail(h.Stderr()))
		}
		if waitForSendMessageContaining(h, token, marker, 20*time.Second) == "" {
			t.Fatalf("%s was never answered; stderr:\n%s", marker, stderrTail(h.Stderr()))
		}
	}
	compact := func() {
		t.Helper()
		h.TelegramStub().DrainSent(token) // an earlier compaction's reply does not count
		sendText(h, token, userID, userID, "/compact run")
		if waitForSendMessageContaining(h, token, "compacted", 20*time.Second) == "" {
			t.Fatalf("compaction never completed; stderr:\n%s", stderrTail(h.Stderr()))
		}
	}
	launches := func() []recorderEntry {
		t.Helper()
		var out []recorderEntry
		for _, e := range invocationsByWorkdir(readRecorderEntries(t, h.RecorderPath()), "workspaces/alpha") {
			if !isBatchInvocation(e) {
				out = append(out, e)
			}
		}
		return out
	}
	wantLast := func(when, model string) {
		t.Helper()
		l := launches()
		if len(l) == 0 || l[len(l)-1].Model != model {
			t.Errorf("%s: last launch on %q, want %q; launches:\n%s", when, lastModel(l), model, invocationsTail(l))
		}
	}

	say("MARKER_3508_FIRST")
	wantLast("first launch", "stub")

	release("claude-stub-5-6")
	if err := h.Restart(); err != nil {
		t.Fatal(err)
	}
	say("MARKER_3508_RESUMED")
	wantLast("resumed after the upgrade", "claude-stub-5-5")

	n := len(launches())
	compact()
	say("MARKER_3508_COMPACTED")
	if got := len(launches()); got != n {
		t.Errorf("the compaction restarted the process: %d launches, want %d:\n%s", got, n, invocationsTail(launches()))
	}
	if sw := modelEntries(t, h, "set_model"); len(sw) != 1 || sw[0].Model != "claude-stub-5-6" {
		t.Errorf("set_model requests = %+v, want one to claude-stub-5-6", sw)
	}

	release("claude-stub-6")
	if err := h.Restart(); err != nil {
		t.Fatal(err)
	}
	say("MARKER_3508_AGAIN")
	wantLast("resumed after the move", "claude-stub-5-6")

	compact()
	if err := h.Restart(); err != nil {
		t.Fatal(err)
	}
	say("MARKER_3508_COMPACTED_THEN_RESTARTED")
	wantLast("compacted, then restarted", "stub")
	if t.Failed() {
		t.Logf("recorder:\n%s\nstderr:\n%s", recorderTail(t, h.RecorderPath()), stderrTail(h.Stderr()))
	}
}

func lastModel(l []recorderEntry) string {
	if len(l) == 0 {
		return ""
	}
	return l[len(l)-1].Model
}

// modelEntries returns alpha's recorder entries of kind.
func modelEntries(t *testing.T, h *testharness.Harness, kind string) []recorderEntry {
	t.Helper()
	var out []recorderEntry
	for _, e := range readRecorderEntries(t, h.RecorderPath()) {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}
