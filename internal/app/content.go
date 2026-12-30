package app

import (
	"sync"

	"foci/internal/fap"
	"foci/internal/turnevent"
)

// contentEmitter turns one run's events into its transcript content frames:
// tool.call (toolcalls.go) and thinking (thinking.go). It is the one path to
// both, for a chat's turn (appSink), a live call (liveCallToolEvents) and a
// spawn (spawnContents, #3509). A nil half has no audience and sends nothing.
type contentEmitter struct {
	toolCalls *toolCallEmitter
	thinking  *thinkingEmitter
}

// spawnRun names the spawn run a content frame belongs to (#3509): the group
// key and run index of its SubagentStart. Zero = the chat's own turn.
type spawnRun struct {
	groupKey string
	runIndex int
}

// newContentEmitter builds the emitter of one run on b for the audiences
// resolved at its start (nil = nobody).
func (c *appConn) newContentEmitter(b *convBinding, spawn spawnRun, tool, think *fap.DisplayAudience) contentEmitter {
	var e contentEmitter
	if tool != nil {
		e.toolCalls = newToolCallEmitter(b, spawn, tool, c.redact)
	}
	if think != nil {
		e.thinking = newThinkingEmitter(b, spawn, think, c.redact)
	}
	return e
}

// observe sends what ev completes. Any text or tool event ends the open
// thinking block, so the blocks sit in order among the calls and the text.
func (e contentEmitter) observe(ev turnevent.Event) {
	switch ev := ev.(type) {
	case turnevent.ThinkingDelta:
		if e.thinking != nil {
			e.thinking.delta(ev)
		}
	case turnevent.ThinkingBlock:
		if e.thinking != nil {
			e.thinking.block(ev)
		}
	case turnevent.ToolCall:
		e.flush()
		if e.toolCalls != nil {
			e.toolCalls.call(ev)
		}
	case turnevent.ToolResult:
		e.flush()
		if e.toolCalls != nil {
			e.toolCalls.result(ev)
		}
	case turnevent.TextDelta, turnevent.TextBlock, turnevent.TurnComplete:
		e.flush()
	}
}

// flush sends the open thinking block, if any.
func (e contentEmitter) flush() { e.thinking.flush() }

// spawnContents holds the content emitter of each running spawn (#3509). The
// zero value is ready to use.
type spawnContents struct {
	mu   sync.Mutex
	runs map[spawnContentKey]*spawnContent
}

type spawnContentKey struct{ sessionKey, id string }

// spawnContent is one spawn's emitter. Its events can come from two
// goroutines (its own run, and one its backend started by itself).
type spawnContent struct {
	mu sync.Mutex
	contentEmitter
}

// start fixes who gets the content of the spawn run that starts now: each
// device by its spawn choice. With nobody there is no emitter.
func (s *spawnContents) start(h *Hub, b *convBinding, sessionKey, id string, runIndex int) {
	key := spawnContentKey{sessionKey, id}
	tool, think := h.display.audiences(h.frames, deviceDisplay.spawn)
	conn := h.PrimaryBot(b.agent())
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, key)
	if conn == nil || (tool == nil && think == nil) {
		return
	}
	if s.runs == nil {
		s.runs = make(map[spawnContentKey]*spawnContent)
	}
	s.runs[key] = &spawnContent{contentEmitter: conn.newContentEmitter(b, spawnRun{groupKey: id, runIndex: runIndex}, tool, think)}
}

// with runs fn on the spawn's emitter, if it has one.
func (s *spawnContents) with(sessionKey, id string, fn func(contentEmitter)) {
	s.mu.Lock()
	c := s.runs[spawnContentKey{sessionKey, id}]
	s.mu.Unlock()
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c.contentEmitter)
}

// end sends the spawn's open thinking block and forgets its emitter.
func (s *spawnContents) end(sessionKey, id string) {
	s.with(sessionKey, id, contentEmitter.flush)
	s.mu.Lock()
	delete(s.runs, spawnContentKey{sessionKey, id})
	s.mu.Unlock()
}
