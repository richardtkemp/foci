package session

import (
	"path/filepath"
	"testing"
)

// TestPlatformForSession proves the ## Platform section is keyed on the
// durable chat claim (identity), not connection liveness (routing): a claimed
// chat resolves to its owning platform, a branch key resolves identically to
// its parent (byte-identical prompts → cache sharing, docs/CACHING.md), and
// chat-less or unclaimed keys yield "" (no section) instead of a fallback
// platform's guidance.
func TestPlatformForSession(t *testing.T) {
	t.Parallel()
	idx, err := NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("NewSessionIndex: %v", err)
	}
	defer idx.Close()

	const agentID = "main"
	const chatID = int64(12345)
	// Simulate chatmeta's first-contact registration of platform ownership.
	if err := idx.SetChatMetadata(agentID, "telegram", chatID, "registered", "true"); err != nil {
		t.Fatalf("SetChatMetadata: %v", err)
	}

	parentKey := NewChatSessionKey(agentID, chatID)
	if got := idx.PlatformForSession(agentID, parentKey); got != "telegram" {
		t.Errorf("claimed chat: got %q, want telegram", got)
	}
	// A branch key carries the parent's chat ID, so it must resolve to the
	// same platform — the prompt-prefix cache-sharing property.
	branchKey := parentKey + "/b1700000000"
	if got := idx.PlatformForSession(agentID, branchKey); got != "telegram" {
		t.Errorf("branch key: got %q, want telegram (same as parent)", got)
	}
	// Named session: no chat ID in the key → no platform, no section.
	if got := idx.PlatformForSession(agentID, agentID+"/research"); got != "" {
		t.Errorf("named session: got %q, want empty", got)
	}
	// Chat with no registered claim (first message not yet processed).
	if got := idx.PlatformForSession(agentID, NewChatSessionKey(agentID, 999)); got != "" {
		t.Errorf("unclaimed chat: got %q, want empty", got)
	}
	// Nil index (test agents / no persistence).
	if got := (*SessionIndex)(nil).PlatformForSession(agentID, parentKey); got != "" {
		t.Errorf("nil index: got %q, want empty", got)
	}
}
