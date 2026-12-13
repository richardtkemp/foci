package app

import (
	"context"
	"testing"

	"foci/internal/agent"
	"foci/internal/fap"
	"foci/internal/turnevent"
)

// TestAppSink_FinalNoticeIsSystemMessage (#3005): a turn whose final text is
// foci's notice ("Max tool call depth reached.", TurnComplete.Notice)
// shows in the app as a system message, never as the agent's reply.
func TestAppSink_FinalNoticeIsSystemMessage(t *testing.T) {
	h := newTestHub()
	b := h.ensureBinding(nil, "arnix", "conv-1")
	client := fakeClient()
	b.attach(client)

	conn := &appConn{hub: h, agentID: "arnix"}
	sink, cleanup := conn.NewTurnSink(agent.Envelope{SessionKey: b.key()})
	if sink == nil {
		t.Fatal("NewTurnSink returned a nil sink for a live binding")
	}
	defer cleanup()

	sink.Emit(context.Background(), turnevent.TurnComplete{FinalText: "Max tool call depth reached.", Notice: "Max tool call depth reached."})

	var msgs []decoded
	for _, f := range drain(t, client) {
		if f.t == fap.TypeMessage || f.t == fap.TypeTextEnd {
			msgs = append(msgs, f)
		}
	}
	if len(msgs) != 1 || msgs[0].t != fap.TypeMessage {
		t.Fatalf("text frames = %v, want exactly one message", types(msgs))
	}
	if msgs[0].d["role"] != "system" || msgs[0].d["text"] != "Max tool call depth reached." {
		t.Errorf("message = %v, want the notice with role system", msgs[0].d)
	}
}

// TestAppSink_FinalNoticeAfterStreamedReply (#3005): a turn that already
// delivered text and then hits the notice still shows the notice, as a system
// message after the reply; the reply keeps the agent role.
func TestAppSink_FinalNoticeAfterStreamedReply(t *testing.T) {
	h := newTestHub()
	b := h.ensureBinding(nil, "arnix", "conv-1")
	client := fakeClient()
	b.attach(client)

	conn := &appConn{hub: h, agentID: "arnix"}
	sink, cleanup := conn.NewTurnSink(agent.Envelope{SessionKey: b.key()})
	defer cleanup()

	ctx := context.Background()
	sink.Emit(ctx, turnevent.TextBlock{Text: "working on it", Phase: turnevent.PhaseIntermediate})
	sink.Emit(ctx, turnevent.TurnComplete{FinalText: "Max tool call depth reached.", Notice: "Max tool call depth reached."})

	var roles, texts []string
	for _, f := range drain(t, client) {
		if f.t != fap.TypeMessage {
			continue
		}
		r, _ := f.d["role"].(string)
		x, _ := f.d["text"].(string)
		roles, texts = append(roles, r), append(texts, x)
	}
	if len(texts) != 2 || texts[0] != "working on it" || roles[0] != "agent" ||
		texts[1] != "Max tool call depth reached." || roles[1] != "system" {
		t.Errorf("messages = %q roles %q, want the agent reply then the system notice", texts, roles)
	}
}

// Characterisation: an ordinary final text (no Notice) is still the
// agent's reply.
func TestAppSink_FinalTextWithoutNoticeIsAgent(t *testing.T) {
	h := newTestHub()
	b := h.ensureBinding(nil, "arnix", "conv-1")
	client := fakeClient()
	b.attach(client)

	conn := &appConn{hub: h, agentID: "arnix"}
	sink, cleanup := conn.NewTurnSink(agent.Envelope{SessionKey: b.key()})
	defer cleanup()

	sink.Emit(context.Background(), turnevent.TurnComplete{FinalText: "a reply"})

	for _, f := range drain(t, client) {
		if f.t == fap.TypeMessage && f.d["role"] != "agent" {
			t.Errorf("message = %v, want role agent", f.d)
		}
	}
}

// TestAppSink_NoticeAfterReplyInFinalText (#3352): a final text that is the
// agent's reply followed by a notice Claude Code synthesised shows the reply
// as the agent's, once, and the notice as a system message after it.
func TestAppSink_NoticeAfterReplyInFinalText(t *testing.T) {
	const notice = "API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"
	for _, streamed := range []bool{false, true} {
		h := newTestHub()
		b := h.ensureBinding(nil, "arnix", "conv-1")
		client := fakeClient()
		b.attach(client)

		conn := &appConn{hub: h, agentID: "arnix"}
		sink, cleanup := conn.NewTurnSink(agent.Envelope{SessionKey: b.key()})

		ctx := context.Background()
		if streamed {
			sink.Emit(ctx, turnevent.TextBlock{Text: "Checking the log.", Phase: turnevent.PhaseIntermediate})
		}
		sink.Emit(ctx, turnevent.TurnComplete{FinalText: "Checking the log.\n\n" + notice, Notice: notice})

		var roles, texts []string
		for _, f := range drain(t, client) {
			var x string
			switch f.t {
			case fap.TypeMessage:
				x, _ = f.d["text"].(string)
			case fap.TypeTextEnd:
				x, _ = f.d["final_text"].(string)
			default:
				continue
			}
			r, _ := f.d["role"].(string)
			if f.t == fap.TypeTextEnd {
				r = "agent"
			}
			roles, texts = append(roles, r), append(texts, x)
		}
		if len(texts) != 2 || texts[0] != "Checking the log." || roles[0] != "agent" ||
			texts[1] != notice || roles[1] != "system" {
			t.Errorf("streamed=%v: messages = %q roles %q, want the agent reply then the system notice", streamed, texts, roles)
		}
		cleanup()
	}
}
