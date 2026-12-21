package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/memory"
)

func TestTodoToolBatchTransitionDone(t *testing.T) {
	// Proves that multiple IDs can be transitioned to done in a single call using the ids array.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id1, _ := store.Add("agent1", "Task 1", "high", "")
	id2, _ := store.Add("agent1", "Task 2", "medium", "")
	id3, _ := store.Add("agent1", "Task 3", "low", "")

	params := map[string]interface{}{
		"action": "transition",
		"state":  "done",
		"ids":    []int64{id1, id2, id3},
		"reason": "batch completed",
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("batch transition: %v", err)
	}
	if result == "" {
		t.Error("expected non-empty result")
	}

	items, _ := store.List("agent1", "done", nil, "", "", false, 0)
	if len(items) != 3 {
		t.Errorf("expected 3 done items, got %d", len(items))
	}
}

func TestTodoToolBatchEdit(t *testing.T) {
	// Proves that batch edit updates all specified items to the new priority simultaneously.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id1, _ := store.Add("agent1", "Task 1", "high", "")
	id2, _ := store.Add("agent1", "Task 2", "medium", "")
	id3, _ := store.Add("agent1", "Task 3", "low", "")

	params := map[string]interface{}{
		"action":   "edit",
		"ids":      []int64{id1, id2, id3},
		"priority": "high",
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("batch edit: %v", err)
	}
	if result == "" {
		t.Error("expected non-empty result")
	}

	items, _ := store.List("agent1", "", nil, "", "", false, 0)
	for _, item := range items {
		if item.Priority != "high" {
			t.Errorf("item %d priority = %q, want high", item.ID, item.Priority)
		}
	}
}

func TestTodoToolEditAppend(t *testing.T) {
	// Canonical bare-tool path: action=edit with append=true appends to text.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "First", "medium", "")
	params := map[string]interface{}{
		"action": "edit",
		"id":     id,
		"text":   "Second",
		"append": true,
	}
	if _, err := executeTodoTool(tool, params); err != nil {
		t.Fatalf("edit append: %v", err)
	}
	item, _ := store.Get("agent1", id)
	if want := "First\nSecond"; item.Text != want {
		t.Errorf("text = %q, want %q", item.Text, want)
	}
}

func TestTodoToolEditAppendDefaultsReplace(t *testing.T) {
	// Without append (default false), text replaces — zero behaviour change.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "First", "medium", "")
	params := map[string]interface{}{
		"action": "edit",
		"id":     id,
		"text":   "Replaced",
	}
	if _, err := executeTodoTool(tool, params); err != nil {
		t.Fatalf("edit replace: %v", err)
	}
	item, _ := store.Get("agent1", id)
	if item.Text != "Replaced" {
		t.Errorf("text = %q, want %q", item.Text, "Replaced")
	}
}

func TestTodoToolEditTitlePrependsWhenNoneExists(t *testing.T) {
	// #1714: an item created without the *Title* convention (plain text) gets
	// the title prepended as a new bold line ahead of the untouched body.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "cause not established — investigation ongoing", "high", "")
	params := map[string]interface{}{
		"action": "edit",
		"id":     id,
		"title":  "cause established: ask-deferral starvation",
	}
	if _, err := executeTodoTool(tool, params); err != nil {
		t.Fatalf("edit title: %v", err)
	}
	item, _ := store.Get("agent1", id)
	want := "*cause established: ask-deferral starvation*\n\ncause not established — investigation ongoing"
	if item.Text != want {
		t.Errorf("text = %q, want %q", item.Text, want)
	}
}

func TestTodoToolEditTitleReplacesExistingTitleLine(t *testing.T) {
	// An item created via `add --title` carries the *Title* convention —
	// editing title must swap only that line, leaving the body untouched.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "*cause not established*\n\nSee logs at 09:53.", "high", "")
	params := map[string]interface{}{
		"action": "edit",
		"id":     id,
		"title":  "cause established",
	}
	if _, err := executeTodoTool(tool, params); err != nil {
		t.Fatalf("edit title: %v", err)
	}
	item, _ := store.Get("agent1", id)
	want := "*cause established*\n\nSee logs at 09:53."
	if item.Text != want {
		t.Errorf("text = %q, want %q", item.Text, want)
	}
}

func TestTodoToolEditTitleOnTitleOnlyItem(t *testing.T) {
	// An item that is JUST a title (add --title with no body) stays title-only.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "*old headline*", "high", "")
	params := map[string]interface{}{
		"action": "edit",
		"id":     id,
		"title":  "new headline",
	}
	if _, err := executeTodoTool(tool, params); err != nil {
		t.Fatalf("edit title: %v", err)
	}
	item, _ := store.Get("agent1", id)
	if want := "*new headline*"; item.Text != want {
		t.Errorf("text = %q, want %q", item.Text, want)
	}
}

func TestTodoToolEditEmptyTitleIsNoop(t *testing.T) {
	// #1714: a title must never be settable to empty — neither by omission nor
	// by explicitly passing "". Since priority is also supplied, the edit as a
	// whole succeeds; only the title is left alone.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "*keep me*\n\nbody", "medium", "")
	params := map[string]interface{}{
		"action":   "edit",
		"id":       id,
		"title":    "",
		"priority": "high",
	}
	if _, err := executeTodoTool(tool, params); err != nil {
		t.Fatalf("edit: %v", err)
	}
	item, _ := store.Get("agent1", id)
	if want := "*keep me*\n\nbody"; item.Text != want {
		t.Errorf("text = %q, want %q (empty title must be a no-op)", item.Text, want)
	}
	if item.Priority != "high" {
		t.Errorf("priority = %q, want high", item.Priority)
	}
}

func TestTodoToolEditTitleRejectsAppend(t *testing.T) {
	// title composes a whole new document from the CURRENT text; combining it
	// with append (which is defined in terms of a text fragment) doesn't have
	// a sensible meaning, so it's rejected rather than guessed at.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "body", "medium", "")
	params := map[string]interface{}{
		"action": "edit",
		"id":     id,
		"title":  "new title",
		"append": true,
		"text":   "more",
	}
	if _, err := executeTodoTool(tool, params); err == nil {
		t.Error("expected error: title cannot be combined with append")
	}
}

func TestTodoToolEditTitleWithTextReplace(t *testing.T) {
	// title and a --text replace in the same call: the new title wraps the
	// NEW text, not the old one.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "*old title*\n\nold body", "medium", "")
	params := map[string]interface{}{
		"action": "edit",
		"id":     id,
		"title":  "new title",
		"text":   "new body",
	}
	if _, err := executeTodoTool(tool, params); err != nil {
		t.Fatalf("edit: %v", err)
	}
	item, _ := store.Get("agent1", id)
	if want := "*new title*\n\nnew body"; item.Text != want {
		t.Errorf("text = %q, want %q", item.Text, want)
	}
}

func TestTodoToolEditAppendRequiresText(t *testing.T) {
	// append=true with no text is rejected.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "First", "medium", "")
	params := map[string]interface{}{
		"action": "edit",
		"id":     id,
		"append": true,
	}
	if _, err := executeTodoTool(tool, params); err == nil {
		t.Error("expected error: append requires text")
	}
}

func TestTodoToolBatchRemove(t *testing.T) {
	// Proves that batch remove deletes only the specified items, leaving others intact.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id1, _ := store.Add("agent1", "Task 1", "high", "")
	id2, _ := store.Add("agent1", "Task 2", "medium", "")
	store.Add("agent1", "Keep me", "low", "")

	params := map[string]interface{}{
		"action": "remove",
		"ids":    []int64{id1, id2},
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("batch remove: %v", err)
	}
	if result == "" {
		t.Error("expected non-empty result")
	}

	items, _ := store.List("agent1", "", nil, "", "", false, 0)
	if len(items) != 1 {
		t.Errorf("expected 1 remaining item, got %d", len(items))
	}
}

func TestTodoToolBatchBothIdAndIds(t *testing.T) {
	// Proves that providing both id and ids in the same request is rejected as ambiguous.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id1, _ := store.Add("agent1", "Task 1", "high", "")

	params := map[string]interface{}{
		"action": "transition",
		"state":  "done",
		"id":     id1,
		"ids":    []int64{id1},
		"reason": "should fail",
	}
	_, err := executeTodoTool(tool, params)
	if err == nil {
		t.Error("expected error when both id and ids provided")
	}
}

func TestTodoToolBatchPartialFailure(t *testing.T) {
	// Proves that a batch operation with some invalid IDs succeeds for valid ones and reports
	// failures without returning a Go error, allowing partial progress.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id1, _ := store.Add("agent1", "Task 1", "high", "")
	invalidID := int64(9999)
	id2, _ := store.Add("agent1", "Task 2", "medium", "")

	params := map[string]interface{}{
		"action": "transition",
		"state":  "done",
		"ids":    []int64{id1, invalidID, id2},
		"reason": "partial test",
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("batch transition should not return error on partial failure: %v", err)
	}

	if result == "" {
		t.Error("expected non-empty result")
	}

	items, _ := store.List("agent1", "done", nil, "", "", false, 0)
	if len(items) != 2 {
		t.Errorf("expected 2 done items (valid ones), got %d", len(items))
	}
}

func TestTodoToolSingleIdStillWorks(t *testing.T) {
	// Proves backward compatibility: the singular id field still works for single-item transitions.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Single task", "high", "")

	params := map[string]interface{}{
		"action": "transition",
		"state":  "done",
		"id":     id,
		"reason": "finished",
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("single transition: %v", err)
	}
	if result == "" {
		t.Error("expected non-empty result")
	}

	items, _ := store.List("agent1", "done", nil, "", "", false, 0)
	if len(items) != 1 {
		t.Errorf("expected 1 done item, got %d", len(items))
	}
}

func TestTodoToolGet(t *testing.T) {
	// Proves that get returns the full formatted representation of a single item including
	// its ID, text, priority, and tag.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Test task", "high", "urgent")

	params := map[string]interface{}{
		"action": "get",
		"id":     id,
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if result == "" {
		t.Error("expected non-empty result")
	}
	if !strings.Contains(result, "#") || !strings.Contains(result, "Test task") {
		t.Errorf("result should contain id and text, got: %s", result)
	}
	if !strings.Contains(result, "`high`") {
		t.Errorf("result should contain priority, got: %s", result)
	}
	if !strings.Contains(result, "urgent") {
		t.Errorf("result should contain tag, got: %s", result)
	}
}

func TestTodoToolGetCompleted(t *testing.T) {
	// Proves that getting a completed item shows the [x] marker and the close reason.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Done task", "medium", "")
	store.Complete("agent1", id, "finished")

	params := map[string]interface{}{
		"action": "get",
		"id":     id,
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !strings.Contains(result, "[x]") {
		t.Errorf("completed item should show [x], got: %s", result)
	}
	if !strings.Contains(result, "finished") {
		t.Errorf("result should contain close reason, got: %s", result)
	}
}

func TestTodoToolGetNotFound(t *testing.T) {
	// Proves that getting a non-existent ID returns an error.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	params := map[string]interface{}{
		"action": "get",
		"id":     9999,
	}
	_, err := executeTodoTool(tool, params)
	if err == nil {
		t.Error("expected error for non-existent id")
	}
}

func TestTodoToolGetMissingId(t *testing.T) {
	// Proves that get without an id parameter returns a validation error.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	params := map[string]interface{}{
		"action": "get",
	}
	_, err := executeTodoTool(tool, params)
	if err == nil {
		t.Error("expected error when id is missing")
	}
}

func TestTodoToolGetWrongAgent(t *testing.T) {
	// Proves that an agent cannot retrieve todo items belonging to a different agent, enforcing ownership.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent2", "Other agent task", "high", "")

	params := map[string]interface{}{
		"action": "get",
		"id":     id,
	}
	_, err := executeTodoTool(tool, params)
	if err == nil {
		t.Error("expected error when getting todo from different agent")
	}
}

func TestTodoToolTransitionDropped(t *testing.T) {
	// Proves that transitioning to "dropped" marks the item as dropped and it appears in the dropped list.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Will drop", "medium", "")

	params := map[string]interface{}{
		"action": "transition",
		"state":  "dropped",
		"id":     id,
		"reason": "no longer relevant",
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("transition to dropped: %v", err)
	}
	if !strings.Contains(result, "dropped") {
		t.Errorf("expected 'dropped' in result, got: %s", result)
	}

	items, _ := store.List("agent1", "dropped", nil, "", "", false, 0)
	if len(items) != 1 {
		t.Errorf("expected 1 dropped item, got %d", len(items))
	}
}

func TestTodoToolTransitionReopen(t *testing.T) {
	// Proves that transitioning a completed item back to "open" clears completed_at and close_reason.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Reopen me", "high", "")
	store.Complete("agent1", id, "done prematurely")

	params := map[string]interface{}{
		"action": "transition",
		"state":  "open",
		"id":     id,
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("transition to open: %v", err)
	}
	if !strings.Contains(result, "open") {
		t.Errorf("expected 'open' in result, got: %s", result)
	}

	item, _ := store.Get("agent1", id)
	if item.Status != "open" {
		t.Errorf("status = %q, want open", item.Status)
	}
	if item.CompletedAt != nil {
		t.Error("completed_at should be nil after reopen")
	}
	if item.CloseReason != "" {
		t.Errorf("close_reason should be empty after reopen, got %q", item.CloseReason)
	}
}

func TestTodoToolReopenAction(t *testing.T) {
	// Proves that the canonical "reopen" action (the CLI-facing surface added
	// for #1437) transitions a done item back to open and clears
	// completed_at/close_reason — without requiring a "reason" param, since
	// reopen isn't a close action. Before #1437, "reopen" wasn't a recognized
	// action at all (only the undocumented "transition"+state="open" pair
	// worked), so this reproduces the reported gap.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Reopen me via canonical action", "high", "")
	store.Complete("agent1", id, "closed too soon")

	params := map[string]interface{}{
		"action": "reopen",
		"id":     id,
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if !strings.Contains(result, "open") {
		t.Errorf("expected 'open' in result, got: %s", result)
	}

	item, _ := store.Get("agent1", id)
	if item.Status != "open" {
		t.Errorf("status = %q, want open", item.Status)
	}
	if item.CompletedAt != nil {
		t.Error("completed_at should be nil after reopen")
	}
	if item.CloseReason != "" {
		t.Errorf("close_reason should be empty after reopen, got %q", item.CloseReason)
	}
}

func TestTodoToolStartAction(t *testing.T) {
	// Proves that the canonical "start" action (added alongside "reopen" for
	// #1437) transitions an open item to started.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Start me via canonical action", "medium", "")

	params := map[string]interface{}{
		"action": "start",
		"id":     id,
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !strings.Contains(result, "started") {
		t.Errorf("expected 'started' in result, got: %s", result)
	}

	item, _ := store.Get("agent1", id)
	if item.Status != "started" {
		t.Errorf("status = %q, want started", item.Status)
	}
}

func TestTodoToolTransitionAliases(t *testing.T) {
	// Proves that "cancelled" and "canceled" are accepted as aliases for "dropped".
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	for _, alias := range []string{"cancelled", "canceled"} {
		id, _ := store.Add("agent1", "Task for "+alias, "medium", "")
		params := map[string]interface{}{
			"action": "transition",
			"state":  alias,
			"id":     id,
			"reason": "testing alias",
		}
		_, err := executeTodoTool(tool, params)
		if err != nil {
			t.Errorf("alias %q failed: %v", alias, err)
			continue
		}
		item, _ := store.Get("agent1", id)
		if item.Status != "dropped" {
			t.Errorf("alias %q: status = %q, want dropped", alias, item.Status)
		}
	}
}

func TestTodoToolTransitionMissingReason(t *testing.T) {
	// Proves that transitioning to "done" without a reason is rejected as a validation error.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "No reason", "medium", "")

	params := map[string]interface{}{
		"action": "transition",
		"state":  "done",
		"id":     id,
	}
	_, err := executeTodoTool(tool, params)
	if err == nil {
		t.Error("expected error when reason is missing for done transition")
	}
}

func TestTodoToolCompleteBackCompat(t *testing.T) {
	// Proves that the legacy "complete" action still works as an alias for transitioning to "done".
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Old style", "medium", "")

	params := map[string]interface{}{
		"action": "complete",
		"id":     id,
		"reason": "back compat",
	}
	_, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("complete back-compat: %v", err)
	}

	item, _ := store.Get("agent1", id)
	if item.Status != "done" {
		t.Errorf("status = %q, want done", item.Status)
	}
}

func TestTodoToolStartedAliases(t *testing.T) {
	// Proves that all started aliases (wip, in_progress, working, in-progress, etc.) normalize to "started".
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	for _, alias := range []string{"started", "in_progress", "in-progress", "wip", "working"} {
		id, _ := store.Add("agent1", "Task for "+alias, "medium", "")
		params := map[string]interface{}{
			"action": "transition",
			"state":  alias,
			"id":     id,
		}
		_, err := executeTodoTool(tool, params)
		if err != nil {
			t.Errorf("alias %q failed: %v", alias, err)
			continue
		}
		item, _ := store.Get("agent1", id)
		if item.Status != "started" {
			t.Errorf("alias %q: status = %q, want started", alias, item.Status)
		}
	}
}

func TestTodoToolStartedMarker(t *testing.T) {
	// Proves that a started item shows the [>] marker when retrieved.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Active task", "high", "")
	store.Transition("agent1", id, "started", "")

	params := map[string]interface{}{
		"action": "get",
		"id":     id,
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if !strings.Contains(result, "[>]") {
		t.Errorf("started item should show [>], got: %s", result)
	}
}

func TestTodoToolStartedNoReasonRequired(t *testing.T) {
	// Proves that transitioning to started does not require a reason, unlike done/dropped.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Start working", "medium", "")

	params := map[string]interface{}{
		"action": "transition",
		"state":  "started",
		"id":     id,
	}
	_, err := executeTodoTool(tool, params)
	if err != nil {
		t.Errorf("started should not require reason, got: %v", err)
	}
}

func TestTodoToolStatusFilterStarted(t *testing.T) {
	// Proves that filtering by started (and its aliases) shows only started items
	// and excludes open items.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id1, _ := store.Add("agent1", "Open task", "medium", "")
	id2, _ := store.Add("agent1", "WIP task", "medium", "")
	_ = id1
	store.Transition("agent1", id2, "started", "")

	for _, alias := range []string{"started", "wip", "in-progress"} {
		params := map[string]interface{}{
			"action": "list",
			"status": alias,
		}
		result, err := executeTodoTool(tool, params)
		if err != nil {
			t.Errorf("list with status %q: %v", alias, err)
			continue
		}
		if !strings.Contains(result, "WIP task") {
			t.Errorf("list with status %q should show WIP task, got: %s", alias, result)
		}
		if strings.Contains(result, "Open task") {
			t.Errorf("list with status %q should not show Open task, got: %s", alias, result)
		}
	}
}

func TestTodoToolListTruncationNotice(t *testing.T) {
	// #1957: a capped `list` result must say so — otherwise it's
	// byte-for-byte identical to a complete one, and a reader has no way to
	// tell "no more matches" from "44% of them didn't fit".
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	for i := 0; i < 5; i++ {
		store.Add("agent1", "Task", "medium", "")
	}

	// Capped: limit=2 against 5 matching rows must announce the total.
	capped, err := executeTodoTool(tool, map[string]interface{}{
		"action": "list",
		"limit":  2,
	})
	if err != nil {
		t.Fatalf("list limit=2: %v", err)
	}
	if !strings.Contains(capped, "showing 2 of 5") {
		t.Errorf("capped list result missing truncation notice, got: %s", capped)
	}

	// Uncapped: limit >= total rows must NOT show a truncation notice.
	uncapped, err := executeTodoTool(tool, map[string]interface{}{
		"action": "list",
		"limit":  10,
	})
	if err != nil {
		t.Fatalf("list limit=10: %v", err)
	}
	if strings.Contains(uncapped, "showing") {
		t.Errorf("uncapped list result should not carry a truncation notice, got: %s", uncapped)
	}
}

func TestTodoToolSearchTruncationNotice(t *testing.T) {
	// #1957, search side: Search has no cheap exact total (bleve doesn't
	// index status/tags/priority), so the bar is a bare "may be truncated"
	// marker rather than an exact count — but it must still fire whenever
	// the limit was actually hit.
	t.Parallel()
	dir := t.TempDir()
	memDir := filepath.Join(dir, "memory")
	if err := os.MkdirAll(memDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	idx, err := memory.NewBleveIndex(filepath.Join(dir, "search.bleve"), map[string]memory.SourceConfig{
		"memory": {Dir: memDir, Weight: 1.0},
	}, 0, 0.1)
	if err != nil {
		t.Fatalf("NewBleveIndex: %v", err)
	}
	defer idx.Close()

	store := newTestTodoStore(t)
	store.SetSearchIndex(idx)
	tool := NewTodoTool(store, "agent1", nil)

	for i := 0; i < 5; i++ {
		store.Add("agent1", "Deploy the new release", "medium", "")
	}

	capped, err := executeTodoTool(tool, map[string]interface{}{
		"action": "search",
		"query":  "deploy",
		"limit":  2,
	})
	if err != nil {
		t.Fatalf("search limit=2: %v", err)
	}
	if !strings.Contains(capped, "may be truncated at the --limit of 2") {
		t.Errorf("capped search result missing truncation notice, got: %s", capped)
	}

	uncapped, err := executeTodoTool(tool, map[string]interface{}{
		"action": "search",
		"query":  "deploy",
		"limit":  10,
	})
	if err != nil {
		t.Fatalf("search limit=10: %v", err)
	}
	if strings.Contains(uncapped, "truncated") {
		t.Errorf("uncapped search result should not carry a truncation notice, got: %s", uncapped)
	}
}

func executeTodoTool(tool *Tool, params map[string]interface{}) (string, error) {
	raw, _ := json.Marshal(params)
	result, err := tool.Execute(context.Background(), raw)
	return result.Text, err
}

func TestTodoToolListWithSort(t *testing.T) {
	// Proves that sort=created returns items newest-first by default,
	// reverse=true flips to oldest-first, and sort=updated returns
	// most-recently-modified first.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id1, _ := store.Add("agent1", "First", "medium", "")
	time.Sleep(time.Millisecond)
	store.Add("agent1", "Second", "medium", "")
	time.Sleep(time.Millisecond)
	store.Add("agent1", "Third", "medium", "")

	// Test sort by created (default: newest first)
	params := map[string]interface{}{
		"action": "list",
		"sort":   "created",
	}
	result, err := executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("list with sort=created: %v", err)
	}
	items := strings.Split(strings.TrimSpace(result), "\n---\n")
	if len(items) < 1 {
		t.Fatal("expected at least one item in result")
	}
	// First item should be the newest (Third).
	if !strings.Contains(items[0], "Third") {
		t.Errorf("first item should contain Third (newest), got: %s", items[0])
	}

	// Test sort by created with reverse=true (oldest first)
	params = map[string]interface{}{
		"action":  "list",
		"sort":    "created",
		"reverse": true,
	}
	result, err = executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("list with sort=created reverse: %v", err)
	}
	items = strings.Split(strings.TrimSpace(result), "\n---\n")
	if !strings.Contains(items[0], "First") {
		t.Errorf("first item should contain First (oldest), got: %s", items[0])
	}

	// Test sort by updated (edit one task to make it most recent)
	time.Sleep(time.Millisecond)
	store.Edit("agent1", id1, "Updated First", "", "", false, false)
	params = map[string]interface{}{
		"action": "list",
		"sort":   "updated",
	}
	result, err = executeTodoTool(tool, params)
	if err != nil {
		t.Fatalf("list with sort=updated: %v", err)
	}
	items = strings.Split(strings.TrimSpace(result), "\n---\n")
	if len(items) < 1 {
		t.Fatal("expected at least one item in result")
	}
	// First item should contain the updated task (newest)
	if !strings.Contains(items[0], "Updated First") {
		t.Errorf("first item should contain Updated First (newest), got: %s", items[0])
	}
}

func TestTodoToolListDefaultExcludesDoneDropped(t *testing.T) {
	// Verifies that list without a status filter excludes done and dropped items.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	store.Add("agent1", "Open task", "medium", "")
	id2, _ := store.Add("agent1", "Done task", "medium", "")
	id3, _ := store.Add("agent1", "Dropped task", "medium", "")
	store.Add("agent1", "In-progress task", "medium", "")

	store.Complete("agent1", id2, "finished")
	store.Transition("agent1", id3, "dropped", "not needed")
	store.Transition("agent1", 4, "started", "")

	result, err := executeTodoTool(tool, map[string]interface{}{"action": "list"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(result, "Open task") {
		t.Errorf("should include open task, got: %s", result)
	}
	if !strings.Contains(result, "In-progress task") {
		t.Errorf("should include in-progress task, got: %s", result)
	}
	if strings.Contains(result, "Done task") {
		t.Errorf("should exclude done task, got: %s", result)
	}
	if strings.Contains(result, "Dropped task") {
		t.Errorf("should exclude dropped task, got: %s", result)
	}
}

func TestTodoToolListAllIncludesDoneDropped(t *testing.T) {
	// Verifies that list with status=all includes done and dropped items.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	store.Add("agent1", "Open task", "medium", "")
	id2, _ := store.Add("agent1", "Done task", "medium", "")
	id3, _ := store.Add("agent1", "Dropped task", "medium", "")

	store.Complete("agent1", id2, "finished")
	store.Transition("agent1", id3, "dropped", "not needed")

	result, err := executeTodoTool(tool, map[string]interface{}{"action": "list", "status": "all"})
	if err != nil {
		t.Fatalf("list all: %v", err)
	}
	if !strings.Contains(result, "Open task") {
		t.Errorf("should include open task, got: %s", result)
	}
	if !strings.Contains(result, "Done task") {
		t.Errorf("should include done task, got: %s", result)
	}
	if !strings.Contains(result, "Dropped task") {
		t.Errorf("should include dropped task, got: %s", result)
	}
}

func TestTodoToolListDefaultNoActive(t *testing.T) {
	// Verifies that list with no active items shows appropriate message.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id1, _ := store.Add("agent1", "Done task", "medium", "")
	store.Complete("agent1", id1, "finished")

	result, err := executeTodoTool(tool, map[string]interface{}{"action": "list"})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if !strings.Contains(result, "No active todos") {
		t.Errorf("expected 'No active todos', got: %s", result)
	}
}

func TestNormalizeStatusFilter(t *testing.T) {
	// Verifies normalizeStatusFilter maps correctly, including new "all" and "active" values.
	t.Parallel()
	tests := []struct {
		input string
		want  string
	}{
		{"", "active"},
		{"all", ""},
		{"active", "active"},
		{"open", "open"},
		{"started", "started"},
		{"in_progress", "started"},
		{"wip", "started"},
		{"done", "done"},
		{"completed", "done"},
		{"dropped", "dropped"},
		{"cancelled", "dropped"},
		{"closed", "closed"},
		{"Closed", "closed"},
	}
	for _, tt := range tests {
		got, err := normalizeStatusFilter(tt.input)
		if err != nil || got != tt.want {
			t.Errorf("normalizeStatusFilter(%q) = %q, %v; want %q", tt.input, got, err, tt.want)
		}
	}
	// An unknown value used to pass through and match nothing (#2817).
	if got, err := normalizeStatusFilter("clsoed"); err == nil {
		t.Errorf("normalizeStatusFilter(typo) = %q, nil; want an error", got)
	}
}

func newTestTodoStore(t *testing.T) *memory.TodoStore {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "todo_test.db")
	store, err := memory.NewTodoStore(dbPath)
	if err != nil {
		t.Fatalf("NewTodoStore: %v", err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

// TestTodoRejectsUnknownSort: an unrecognised --sort VALUE must be an error, not a
// silent fallback.
//
// The SQL path's default arm is PRIORITY, so any value that is not a case there —
// a typo, or `relevance` which only search understands — quietly returned priority
// order instead. That is worse than a hard failure: the caller gets a well-formed,
// plausibly-ordered list that answers a different question than the one asked.
// Found via `--sort id` before it existed (217d8772), which returned priority order
// with id as the tiebreak and read as working.
func TestTodoRejectsUnknownSort(t *testing.T) {
	t.Parallel()
	store := newTestTodoStore(t)
	store.Add("agent1", "a task", "high", "")

	for _, tc := range []struct {
		name, action, sort string
		wantErr            bool
	}{
		{"list: typo", "list", "creaetd", true},
		{"list: relevance is search-only", "list", "relevance", true},
		{"list: valid", "list", "id", false},
		{"list: empty means default", "list", "", false},
		{"search: typo", "search", "prioroty", true},
		{"search: relevance", "search", "relevance", false},
		{"search: valid", "search", "id", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			if tc.action == "list" {
				_, err = todoList(store, "agent1", "", "", "", tc.sort, false, 0, false, 0)
			} else {
				_, err = todoSearch(store, "agent1", "task", "", tc.sort, false, 0, false, 0)
			}
			// Asserted on the SENTINEL rather than on error/no-error: search needs a
			// bleve index this store has not got, so an accepted sort still fails
			// downstream. Wiring bleve in would test the search stack, not the
			// validation, and would hide the case where validation stopped running.
			got := ""
			if err != nil {
				got = err.Error()
			}
			rejected := strings.Contains(got, "unknown sort")
			if tc.wantErr && !rejected {
				t.Fatalf("sort=%q on %s: not rejected (err=%v)", tc.sort, tc.action, err)
			}
			if !tc.wantErr && rejected {
				t.Fatalf("sort=%q on %s: wrongly rejected: %v", tc.sort, tc.action, err)
			}
			// A rejection has to say what IS allowed, or the caller's next guess is
			// as blind as the first — the whole point of #1778's flag listing.
			if tc.wantErr && !strings.Contains(got, "valid:") {
				t.Errorf("sort=%q: error does not list the valid values: %v", tc.sort, err)
			}
		})
	}
}

func TestTodoToolPriorityAliasesCoercedOrRejected(t *testing.T) {
	// #2071: the tool path coerces an alias (echoing the canonical value) and
	// rejects an unmappable one before a bulk edit touches any item.
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	result, err := executeTodoTool(tool, map[string]interface{}{"action": "add", "text": "t", "priority": "Med"})
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if !strings.Contains(result, "(medium)") {
		t.Errorf("add echo = %q, want it to name the canonical (medium)", result)
	}

	id2, _ := store.Add("agent1", "t2", "low", "")
	_, err = executeTodoTool(tool, map[string]interface{}{"action": "edit", "ids": []int64{1, id2}, "priority": "critical", "text": "x"})
	if err == nil || !strings.Contains(err.Error(), "high, medium, low") {
		t.Fatalf("edit critical: err = %v, want an error listing high, medium, low", err)
	}
	for _, id := range []int64{1, id2} {
		if item, _ := store.Get("agent1", id); item.Text == "x" {
			t.Errorf("#%d text changed by a rejected edit", id)
		}
	}

	if _, err := executeTodoTool(tool, map[string]interface{}{"action": "edit", "ids": []int64{1, id2}, "priority": "hi"}); err != nil {
		t.Fatalf("edit hi: %v", err)
	}
	for _, id := range []int64{1, id2} {
		if item, _ := store.Get("agent1", id); item.Priority != "high" {
			t.Errorf("#%d priority = %q, want high", id, item.Priority)
		}
	}
}

func TestTodoToolEditTagNamesRemovedTags(t *testing.T) {
	// --tag REPLACES the tag set, so a tag the caller did not repeat is dropped
	// silently unless the result says so (Dick, 2026-09-30).
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	id, _ := store.Add("agent1", "Task", "medium", "codex,foci")
	result, err := executeTodoTool(tool, map[string]interface{}{
		"action": "edit", "id": id, "tag": "triaged,foci",
	})
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	if !strings.Contains(result, "removed: codex") {
		t.Errorf("result %q does not name the removed tag codex", result)
	}
	if strings.Contains(result, "removed: foci") || strings.Contains(result, "removed: codex,foci") {
		t.Errorf("result %q names a kept tag as removed", result)
	}

	// Adding only (nothing dropped) must not claim a removal.
	result, err = executeTodoTool(tool, map[string]interface{}{
		"action": "edit", "id": id, "tag": "triaged,foci,more",
	})
	if err != nil {
		t.Fatalf("edit: %v", err)
	}
	if strings.Contains(result, "removed") {
		t.Errorf("result %q claims a removal when none happened", result)
	}
}

// TestTodoToolEditAddRemoveTag is #2198: add_tag / remove_tag change ONE tag
// against each item's own current set, where tag REPLACES the whole set. The
// bulk case is the point: two items with different tag sets each keep theirs.
func TestTodoToolEditAddRemoveTag(t *testing.T) {
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent1", nil)

	a, _ := store.Add("agent1", "A", "medium", "foci,bug")
	b, _ := store.Add("agent1", "B", "medium", "codex")
	c, _ := store.Add("agent1", "C", "medium", "")

	result, err := executeTodoTool(tool, map[string]interface{}{
		"action": "edit", "ids": []int64{a, b, c}, "add_tag": "triaged",
	})
	if err != nil {
		t.Fatalf("edit add_tag: %v", err)
	}
	for id, want := range map[int64]string{a: "foci,bug,triaged", b: "codex,triaged", c: "triaged"} {
		if item, _ := store.Get("agent1", id); item.Tags != want {
			t.Errorf("#%d tags after add_tag = %q, want %q", id, item.Tags, want)
		}
	}
	if strings.Contains(result, "removed:") {
		t.Errorf("add-only edit claims a removal: %q", result)
	}

	// Adding a tag already present is a no-op, not a duplicate.
	if _, err := executeTodoTool(tool, map[string]interface{}{"action": "edit", "id": a, "add_tag": "foci"}); err != nil {
		t.Fatalf("edit re-add: %v", err)
	}
	if item, _ := store.Get("agent1", a); item.Tags != "foci,bug,triaged" {
		t.Errorf("re-adding an existing tag: tags = %q, want unchanged", item.Tags)
	}

	// remove_tag drops just that tag (comma form removes several); add+remove
	// combine in one call.
	result, err = executeTodoTool(tool, map[string]interface{}{
		"action": "edit", "id": a, "remove_tag": "bug,triaged", "add_tag": "done-ish",
	})
	if err != nil {
		t.Fatalf("edit remove_tag: %v", err)
	}
	if item, _ := store.Get("agent1", a); item.Tags != "foci,done-ish" {
		t.Errorf("tags after remove+add = %q, want %q", item.Tags, "foci,done-ish")
	}
	if !strings.Contains(result, "removed: bug,triaged") {
		t.Errorf("result %q does not name the removed tags", result)
	}

	// Removing the last tag leaves an empty set.
	if _, err := executeTodoTool(tool, map[string]interface{}{"action": "edit", "id": c, "remove_tag": "triaged"}); err != nil {
		t.Fatalf("edit remove last: %v", err)
	}
	if item, _ := store.Get("agent1", c); item.Tags != "" {
		t.Errorf("removing the only tag: tags = %q, want empty", item.Tags)
	}

	// Ambiguous combinations are refused, and change nothing.
	for name, params := range map[string]map[string]interface{}{
		"tag+add_tag":     {"action": "edit", "id": b, "tag": "x", "add_tag": "y"},
		"tag+remove_tag":  {"action": "edit", "id": b, "tag": "x", "remove_tag": "codex"},
		"add+remove same": {"action": "edit", "id": b, "add_tag": "q", "remove_tag": "q"},
	} {
		if _, err := executeTodoTool(tool, params); err == nil {
			t.Errorf("%s: want an error, got none", name)
		}
	}
	if item, _ := store.Get("agent1", b); item.Tags != "codex,triaged" {
		t.Errorf("a refused edit changed #%d tags to %q", b, item.Tags)
	}
}

// TestTodoClosingRequiresReason is a characterisation test: complete and
// drop refuse an empty reason with the exact message (now via the shared
// memory.RequireCloseReason — one rule with the gateway's close route),
// reopen and start need none, and a refused close leaves the item open.
func TestTodoClosingRequiresReason(t *testing.T) {
	t.Parallel()

	for _, action := range []string{"complete", "drop"} {
		store := newTestTodoStore(t)
		tool := NewTodoTool(store, "agent1", nil)
		id, _ := store.Add("agent1", "needs a reason", "medium", "")

		_, err := executeTodoTool(tool, map[string]interface{}{"action": action, "id": id})
		if err == nil {
			t.Fatalf("%s without a reason: want an error, got none", action)
		}
		want := "reason is required when transitioning to"
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%s without a reason: error = %q, want it to contain %q", action, err.Error(), want)
		}
		if item, _ := store.Get("agent1", id); item.Status != "open" {
			t.Errorf("%s without a reason changed #%d to %q, want still open", action, id, item.Status)
		}
	}

	for _, action := range []string{"reopen", "start"} {
		store := newTestTodoStore(t)
		tool := NewTodoTool(store, "agent1", nil)
		id, _ := store.Add("agent1", "no reason needed", "medium", "")

		if _, err := executeTodoTool(tool, map[string]interface{}{"action": action, "id": id}); err != nil {
			t.Errorf("%s without a reason: unexpected error %v", action, err)
		}
	}
}
