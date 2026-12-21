package tools

import (
	"strings"
	"testing"
)

// #3388 (Dick, 2026-12-16, picked "Keep title, --text = body"): on an item
// with a bold *Title* line, edit --text without --title replaces only the
// body; the title stays. Before, --text replaced the whole stored text, so a
// multi-line value silently became the new title plus body (polaris #60).
func TestTodoToolEditTextKeepsTitle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name, old, text, want string
	}{
		{"multi-line value (polaris repro)", "*keep me*\n\nold body", "line A\nline B", "*keep me*\n\nline A\nline B"},
		{"one-line value", "*keep me*\n\nold body", "new body", "*keep me*\n\nnew body"},
		{"title-only item gains a body", "*keep me*", "new body", "*keep me*\n\nnew body"},
		// No bold title line: there is no title to keep, so --text replaces
		// the whole text exactly as before.
		{"untitled item", "plain first line\nmore", "line A\nline B", "line A\nline B"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			store := newTestTodoStore(t)
			tool := NewTodoTool(store, "agent1", nil)
			id, _ := store.Add("agent1", c.old, "medium", "")
			if _, err := executeTodoTool(tool, map[string]interface{}{"action": "edit", "id": id, "text": c.text}); err != nil {
				t.Fatalf("edit: %v", err)
			}
			item, _ := store.Get("agent1", id)
			if item.Text != c.want {
				t.Errorf("text = %q, want %q", item.Text, c.want)
			}
		})
	}
}

// A bulk --ids text edit keeps each item's OWN title.
func TestTodoToolEditTextKeepsEachTitleInBulk(t *testing.T) {
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)
	id1, _ := store.Add("agent1", "*one*\n\nb1", "medium", "")
	id2, _ := store.Add("agent1", "*two*", "medium", "")
	id3, _ := store.Add("agent1", "untitled", "medium", "")
	if _, err := executeTodoTool(tool, map[string]interface{}{"action": "edit", "ids": []int64{id1, id2, id3}, "text": "shared"}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	for id, want := range map[int64]string{id1: "*one*\n\nshared", id2: "*two*\n\nshared", id3: "shared"} {
		if item, _ := store.Get("agent1", id); item.Text != want {
			t.Errorf("#%d text = %q, want %q", id, item.Text, want)
		}
	}
}

// Append is unchanged: it adds to the end of the whole text, title included.
func TestTodoToolEditAppendKeepsTitleUnchanged(t *testing.T) {
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)
	id, _ := store.Add("agent1", "*t*\n\nbody", "medium", "")
	if _, err := executeTodoTool(tool, map[string]interface{}{"action": "edit", "id": id, "text": "more", "append": true}); err != nil {
		t.Fatalf("edit: %v", err)
	}
	if item, _ := store.Get("agent1", id); item.Text != "*t*\n\nbody\nmore" {
		t.Errorf("text = %q", item.Text)
	}
}

// The edit summary reports the body change and says the title was kept, so
// a caller used to the old whole-text behaviour sees what happened.
func TestTodoToolEditTextKeepsTitleSummary(t *testing.T) {
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)
	id, _ := store.Add("agent1", "*keep me*\n\nold body", "medium", "")
	out, err := executeTodoTool(tool, map[string]interface{}{"action": "edit", "id": id, "text": "new body"})
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	if !strings.Contains(out, "old body → new body") || !strings.Contains(out, `title "keep me" kept`) {
		t.Errorf("summary = %q", out)
	}
}
