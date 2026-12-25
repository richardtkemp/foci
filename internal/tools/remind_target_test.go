package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/memory"
)

// targetFixture is a remind tool over wakes of three chats: test/c1 (named),
// test/c2 (no name) and a branch of test/c1, plus a legacy row with no key.
func targetFixture(t *testing.T) (*Tool, map[string]int64) {
	t.Helper()
	rs, err := memory.NewReminderStore(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatalf("NewReminderStore: %v", err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	tool := NewRemindTool(rs, "test",
		func(int64, time.Duration, string, string) error { return nil },
		func(int64) bool { return true },
		WithChatName(func(sk string) string {
			if sk == "test/c1" {
				return "Mac deploys"
			}
			return ""
		}))
	ids := map[string]int64{}
	for i, key := range []string{"test/c1", "test/c2", "test/c1/b123", ""} {
		id, err := rs.AddWake("test", key, "wake "+key, "1h", time.Now().Add(time.Duration(i+1)*time.Hour))
		if err != nil {
			t.Fatalf("AddWake: %v", err)
		}
		ids[key] = id
	}
	return tool, ids
}

func lineOf(t *testing.T, text string, id int64) string {
	t.Helper()
	for _, l := range strings.Split(text, "\n") {
		if strings.Contains(l, fmt.Sprintf("id=%d ", id)) {
			return l
		}
	}
	t.Fatalf("no line for id %d in:\n%s", id, text)
	return ""
}

// #3531: from the list alone the agent can tell its own chat's wakes from
// another chat's, and name the other chat.
func TestRemindList_NamesOwningChat(t *testing.T) {
	t.Parallel()
	tool, ids := targetFixture(t)
	for caller, want := range map[string]map[string]string{
		"test/c1": {
			"test/c1":      "[this chat]",
			"test/c2":      "[another chat: test/c2]",
			"test/c1/b123": `[another chat: "branch of Mac deploys" (test/c1/b123)]`,
			"":             "[your default chat]",
		},
		"test/c2": {
			"test/c1": `[another chat: "Mac deploys" (test/c1)]`,
			"test/c2": "[this chat]",
		},
	} {
		res, err := tool.Execute(WithSessionKey(context.Background(), caller), json.RawMessage(`{"list":true}`))
		if err != nil {
			t.Fatalf("list from %s: %v", caller, err)
		}
		if !strings.Contains(res.Text, "4 pending wake(s) in all your chats: 1 in this chat, 3 elsewhere") {
			t.Errorf("from %s: header does not state the coverage:\n%s", caller, res.Text)
		}
		for key, label := range want {
			if l := lineOf(t, res.Text, ids[key]); !strings.Contains(l, label) {
				t.Errorf("from %s: wake of %q lists as %q, want %s", caller, key, l, label)
			}
		}
	}
}

// The JSON list and cancel carry the same facts.
func TestRemindJSON_NamesOwningChat(t *testing.T) {
	t.Parallel()
	tool, ids := targetFixture(t)
	ctx := WithOutputHints(WithSessionKey(context.Background(), "test/c2"), OutputHints{Format: OutputFormatJSON})
	type row struct {
		ID   int64   `json:"id"`
		This *bool   `json:"this_session"`
		Key  *string `json:"session_key"`
		Name *string `json:"session_name"`
	}
	check := func(what string, r row, this bool, key, name string) {
		t.Helper()
		if r.This == nil || r.Key == nil || r.Name == nil {
			t.Fatalf("%s: a target field is missing: %+v", what, r)
		}
		if *r.This != this || *r.Key != key || *r.Name != name {
			t.Errorf("%s: got %v %q %q, want %v %q %q", what, *r.This, *r.Key, *r.Name, this, key, name)
		}
	}
	res, err := tool.Execute(ctx, json.RawMessage(`{"list":true}`))
	if err != nil {
		t.Fatal(err)
	}
	var rows []row
	if err := json.Unmarshal([]byte(res.Text), &rows); err != nil {
		t.Fatalf("list JSON: %v\n%s", err, res.Text)
	}
	byID := map[int64]row{}
	for _, r := range rows {
		byID[r.ID] = r
	}
	check("own", byID[ids["test/c2"]], true, "test/c2", "")
	check("other", byID[ids["test/c1"]], false, "test/c1", "Mac deploys")
	check("legacy", byID[ids[""]], false, "", "")

	res, err = tool.Execute(ctx, json.RawMessage(fmt.Sprintf(`{"cancel":%d}`, ids["test/c1"])))
	if err != nil {
		t.Fatal(err)
	}
	var c row
	if err := json.Unmarshal([]byte(res.Text), &c); err != nil {
		t.Fatalf("cancel JSON: %v\n%s", err, res.Text)
	}
	check("cancel", c, false, "test/c1", "Mac deploys")
}

// Cancelling another chat's wake says whose it was.
func TestRemindCancel_NamesOwningChat(t *testing.T) {
	t.Parallel()
	tool, ids := targetFixture(t)
	res, err := tool.Execute(WithSessionKey(context.Background(), "test/c2"), json.RawMessage(fmt.Sprintf(`{"cancel":%d}`, ids["test/c1"])))
	if err != nil {
		t.Fatal(err)
	}
	if want := `of another chat: "Mac deploys" (test/c1)`; !strings.Contains(res.Text, want) {
		t.Errorf("cancel reply %q, want it to contain %s", res.Text, want)
	}
}

// A depth leaf's wake is named by the leaf's title.
func TestSessionLabel_DepthLeafTitle(t *testing.T) {
	h := newDepthHarness(t, nil)
	kids := h.fanout(t, depthRoot, "Alpha", "Beta")
	if got := sessionLabel(kids[0], nil); got != "Alpha" {
		t.Errorf("label of leaf %s = %q, want Alpha", kids[0], got)
	}
	if got := h.m.LeafTitle(depthRoot); got != "" {
		t.Errorf("LeafTitle(root) = %q, want empty", got)
	}
}
