package app

import (
	"strings"

	"foci/internal/fap"
	"foci/internal/turnevent"
)

// Thinking transcript content on the app (#3478, ruling Q8 and 21:49): each
// thinking block of a turn becomes one thinking frame, in order with the
// turn's tool.call and text frames, for the devices that chose preview or
// full (or every device, under a per-chat show_thinking override). One
// thinkingEmitter per turn, built by appConn.NewTurnSink only when some
// device gets the turn's thinking; with nobody the sink has none and the
// thinking events only light the activity indicator, as before.
//
// Backends deliver thinking in one of two shapes, and the emitter treats them
// alike, with no per-backend code:
//   - streamed ThinkingDelta fragments (the direct-API stream, codex,
//     opencode), which the emitter joins;
//   - whole ThinkingBlock events (the direct-API non-streaming path).
//
// The direct-API streaming path sends BOTH for the same text: the deltas
// while the response streams, then each whole block once the response is
// complete (notifyResponseBlocks), after the reply's text. So once a turn has
// streamed a delta, its ThinkingBlock events are repeats and are dropped;
// a turn that never streams one uses the blocks.
//
// A block ends at the next text or tool event of the turn, or at the turn's
// end, and is sent then: consecutive thinking with nothing between is one
// block.

// thinkingTextMax bounds one thinking frame's text, in bytes of UTF-8.
//
// 16 KiB is about 4,000 tokens of English: the whole of a typical block
// between tool calls (a few hundred tokens) and the opening of the long
// planning block some models write before their first call, which is the
// part a glance needs; the full text stays in the session transcript. A busy
// turn writes a few dozen blocks, so its thinking stays within the same ~1 MiB
// of replayed frames the tool-call bounds allow (toolCallArgsMax), and one
// frame stays far under the 1 MiB-per-frame cap.
const thinkingTextMax = 16 << 10

// thinkingEmitter turns one turn's thinking events into thinking frames.
type thinkingEmitter struct {
	b        *convBinding
	spawn    spawnRun // as toolCallEmitter.spawn
	audience *fap.DisplayAudience
	redact   func(string) string

	buf      strings.Builder // the open block's text
	streamed bool            // a ThinkingDelta was seen this turn
}

func newThinkingEmitter(b *convBinding, spawn spawnRun, audience *fap.DisplayAudience, agentRedact func(string) string) *thinkingEmitter {
	return &thinkingEmitter{b: b, spawn: spawn, audience: audience, redact: contentRedactor(agentRedact)}
}

// delta adds a streamed fragment to the open block.
func (t *thinkingEmitter) delta(e turnevent.ThinkingDelta) {
	t.streamed = true
	t.buf.WriteString(e.Delta)
}

// block adds a whole block to the open block, unless the turn streams its
// thinking (then the block repeats deltas already taken).
func (t *thinkingEmitter) block(e turnevent.ThinkingBlock) {
	if t.streamed || e.Text == "" {
		return
	}
	if t.buf.Len() > 0 {
		t.buf.WriteString("\n\n")
	}
	t.buf.WriteString(e.Text)
}

// flush sends the open block, if it has any text, and closes it.
func (t *thinkingEmitter) flush() {
	if t == nil || t.buf.Len() == 0 {
		return
	}
	raw := t.buf.String()
	t.buf.Reset()
	if strings.TrimSpace(raw) == "" {
		return
	}
	text, cut, n := boundUTF8(t.redact(raw), thinkingTextMax)
	f := fap.Thinking{
		ConversationID: t.b.convID,
		GroupKey:       t.spawn.groupKey,
		RunIndex:       t.spawn.runIndex,
		ThinkingID:     fap.NewULID(),
		Text:           text,
		TextTruncated:  cut,
		Audience:       t.audience,
	}
	if cut {
		f.TextBytes = n
	}
	t.b.send(f)
}
