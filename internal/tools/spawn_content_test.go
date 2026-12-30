package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"foci/internal/provider"
	"foci/internal/turnevent"
)

// contentObserver also records SpawnContent events and SpawnText, in order.
type contentObserver struct {
	ownerEventObserver
}

func (o *contentObserver) SpawnContent(parent, id string, ev turnevent.Event) {
	text := fmt.Sprintf("%T", ev)
	switch e := ev.(type) {
	case turnevent.ToolCall:
		text = "call " + e.ID + " " + string(e.Args)
	case turnevent.ToolResult:
		text = fmt.Sprintf("result %s %s %v", e.ID, e.Output, e.IsError)
	case turnevent.ThinkingDelta:
		text = "delta " + e.Delta
	case turnevent.ThinkingBlock:
		text = "block " + e.Text
	case turnevent.TurnComplete:
		text = "complete"
	}
	o.add("content", parent, id, text)
}

// TestSpawnTextSink_ForwardsContent proves a spawn's tool calls, results and
// thinking reach the observer whole, through the owner routing, in order with
// its text (#3509). Before, a call was reduced to one summary line and the
// rest was dropped.
func TestSpawnTextSink_ForwardsContent(t *testing.T) {
	t.Parallel()
	inner := &contentObserver{}
	tr := NewSpawnTracker()
	sink := &spawnTextSink{BufferSink: turnevent.NewBufferSink(), obs: ownedObserver{inner: inner, t: tr}, tracker: tr, parent: "p", id: "s"}
	ctx := context.Background()
	for _, ev := range []turnevent.Event{
		turnevent.ThinkingDelta{Delta: "hm"},
		turnevent.ToolCall{ID: "t1", Name: "Bash", Args: json.RawMessage(`{"command":"ls"}`)},
		turnevent.ToolResult{ID: "t1", Name: "Bash", Output: "a"},
		turnevent.ThinkingBlock{Text: "so"},
		turnevent.TextBlock{Text: "done"},
		turnevent.TurnComplete{FinalText: "done"},
	} {
		sink.Emit(ctx, ev)
	}
	want := []string{
		"content p s delta hm",
		`content p s call t1 {"command":"ls"}`,
		"tool p s",
		"content p s result t1 a false",
		"content p s block so",
		"text p s done",
		"content p s complete",
	}
	if got := inner.snapshot(); !slices.Equal(got, want) {
		t.Fatalf("events =\n%q\nwant\n%q", got, want)
	}

	sink.detached.Store(true)
	sink.Emit(ctx, turnevent.ToolCall{ID: "t2", Name: "Bash"})
	if got := inner.snapshot(); len(got) != len(want) {
		t.Errorf("a detached run still reports: %q", got[len(want):])
	}
}

// TestSpawnOneShot_ReportsResultsAndThinking proves an API one-shot reports
// its thinking and each call's result, not only the call (#3509).
func TestSpawnOneShot_ReportsResultsAndThinking(t *testing.T) {
	t.Parallel()
	client := &spawnRoutingClient{responses: []*provider.MessageResponse{
		{StopReason: "tool_use", Content: []provider.ContentBlock{
			{Type: "thinking", Thinking: "look first"},
			{Type: "tool_use", ID: "a", Name: "ok", Input: json.RawMessage(`{}`)},
			{Type: "tool_use", ID: "b", Name: "bad", Input: json.RawMessage(`{}`)},
			{Type: "tool_use", ID: "c", Name: "missing", Input: json.RawMessage(`{}`)},
		}},
		{StopReason: "end_turn", Content: append([]provider.ContentBlock{{Type: "thinking", Thinking: "now answer"}}, provider.TextContent("answer")...)},
	}}
	obs := &contentObserver{}
	tee := &spawnTextSink{BufferSink: turnevent.NewBufferSink(), obs: obs, tracker: NewSpawnTracker(), parent: "p", id: "s"}
	tool := func(name string, res ToolResult, err error) *Tool {
		return &Tool{Name: name, Execute: func(context.Context, json.RawMessage) (ToolResult, error) { return res, err }}
	}
	_, err := spawnOneShot(turnevent.WithTee(context.Background(), tee), oneShotParams{
		client: client, model: "m", format: "anthropic", prompt: "go", maxLoops: 3, maxResultChars: 1000,
		tools: map[string]*Tool{"ok": tool("ok", TextResult("fine"), nil), "bad": tool("bad", ToolResult{}, fmt.Errorf("boom"))},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := eventsFor(obs.snapshot(), "content", "s")
	want := []string{
		"p block look first",
		"p call a {}", "p result a fine false",
		"p call b {}", "p result b Error: boom true",
		"p call c {}", "p result c Unknown tool: missing true",
		"p block now answer",
		"p complete",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("content =\n%q\nwant\n%q", got, want)
	}
}
