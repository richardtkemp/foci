package app

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"foci/internal/fap"
	"foci/internal/livecall"
	"foci/internal/turnevent"
)

// Live voice calls (#3465): GET /app/call?agentId=<id>&conversationId=<conv>
// &rate=<hz>, a WebSocket. The app streams the caller's microphone; foci runs
// the call (internal/livecall) and streams the agent's voice back. The wire
// contract is docs/LIVE-CALL.md, agreed with the app (#3470):
//
//	app → foci  binary: mic audio, PCM16 LE mono at rate (default 16000),
//	            sent continuously, silence included
//	app → foci  {"type":"hangup"}
//	foci → app  binary: agent audio, PCM16 LE mono at outputRate (24000)
//	foci → app  {"type":"ready","callId","inputRate","outputRate"},
//	            {"type":"interrupt"}, {"type":"state","state"},
//	            {"type":"handoffs","pending"}, {"type":"caption","role","text"},
//	            {"type":"error","message"}, {"type":"closed","reason"}
//
// The transcript is written into the conversation as message frames with
// callId set (fap.ServerMessage.CallID).

// featureLiveCall is the hello capability an app reads to show its call
// button: at least one agent can take a call.
const featureLiveCall = "liveCall"

const (
	// liveCallMaxFrame caps one inbound frame (100 ms at 48 kHz is 9600
	// bytes; this allows far larger chunks and stops a flood).
	liveCallMaxFrame  = 256 << 10
	liveCallWriteWait = 10 * time.Second
	// liveCallQueue is the outbound frame queue: agent audio arrives in
	// pieces of up to 320 ms, so this holds well over a minute.
	liveCallQueue = 512
)

var liveCallUpgrader = websocket.Upgrader{
	ReadBufferSize:  16384,
	WriteBufferSize: 16384,
	CheckOrigin:     checkOrigin,
}

// liveCallSet tracks the conversations with a live call: one call per chat.
type liveCallSet struct {
	mu    sync.Mutex
	convs map[string]bool
}

// claim marks convID as in a call; false when it already is.
func (s *liveCallSet) claim(convID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.convs[convID] {
		return false
	}
	if s.convs == nil {
		s.convs = map[string]bool{}
	}
	s.convs[convID] = true
	return true
}

// active reports whether convID has a live call.
func (s *liveCallSet) active(convID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.convs[convID]
}

func (s *liveCallSet) release(convID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.convs, convID)
}

// liveCallAvailable reports whether any agent can take a call.
func (h *Hub) liveCallAvailable() bool {
	h.mu.RLock()
	conns := make([]*appConn, 0, len(h.agents))
	for _, conn := range h.agents {
		conns = append(conns, conn)
	}
	h.mu.RUnlock()
	for _, conn := range conns {
		if conn.liveCall.CanCall() {
			return true
		}
	}
	return false
}

// parseCallRate reads the rate query parameter: the default when empty, ok
// false when it is not a whole number of Hz in the accepted range.
func parseCallRate(s string) (int, bool) {
	if s == "" {
		return livecall.DefaultInputRate, true
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < livecall.MinRate || n > livecall.MaxRate {
		return 0, false
	}
	return n, true
}

// ServeLiveCall handles GET /app/call (see the protocol above). Authenticated
// like /app/stt/stream. Refusals come before the upgrade as plain HTTP
// statuses, so the app can tell the user why.
func (h *Hub) ServeLiveCall(w http.ResponseWriter, r *http.Request) {
	dev, ok := h.authenticate(w, r)
	if !ok {
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	q := r.URL.Query()
	agentID, convID := q.Get("agentId"), q.Get("conversationId")
	if agentID == "" || convID == "" {
		http.Error(w, "agentId and conversationId required", http.StatusBadRequest)
		return
	}
	rate, ok := parseCallRate(q.Get("rate"))
	if !ok {
		http.Error(w, "rate must be 8000 to 48000", http.StatusBadRequest)
		return
	}
	conn := h.PrimaryBot(agentID)
	if conn == nil {
		http.Error(w, "unknown agent", http.StatusNotFound)
		return
	}
	if !conn.liveCall.CanCall() {
		http.Error(w, "live calls are not configured for this agent", http.StatusNotFound)
		return
	}
	b := h.ensureBinding(nil, agentID, convID)
	if b.agent() != agentID {
		http.Error(w, "the conversation belongs to another agent", http.StatusBadRequest)
		return
	}
	if !h.liveCalls.claim(convID) {
		http.Error(w, "a call is already live in this conversation", http.StatusConflict)
		return
	}
	defer h.liveCalls.release(convID)

	callID := fap.NewULID()
	setup, err := conn.liveCall.Prepare(livecall.Request{
		ToolEvent:  liveCallToolEvents(conn, b),
		SessionKey: b.key(),
		CallID:     callID,
		InputRate:  rate,
		Recent:     func(limit int) []livecall.ContextMessage { return h.recentCallContext(convID, limit) },
		Transcript: func(l livecall.Line) {
			b.send(fap.ServerMessage{ConversationID: convID, MessageID: fap.NewULID(), Role: transcriptRole(l.Role), Text: l.Text, CallID: callID})
		},
	})
	if err != nil {
		appLog.Warnf("live call: agent=%s conv=%s: %v", agentID, convID, err)
		http.Error(w, "the call could not start", http.StatusServiceUnavailable)
		return
	}

	ws, err := liveCallUpgrader.Upgrade(w, r, nil)
	if err != nil {
		appLog.Warnf("live call upgrade: %v", err)
		return
	}
	ws.SetReadLimit(liveCallMaxFrame)
	sock := newCallSocket(ws)
	defer sock.close()

	call := livecall.New(setup, sock)
	go func() {
		// The app's side: audio goes to the call; hangup or a dead socket
		// ends it.
		defer call.Hangup()
		for {
			mt, data, err := ws.ReadMessage()
			if err != nil {
				return
			}
			switch mt {
			case websocket.BinaryMessage:
				call.AppendAudio(data)
			case websocket.TextMessage:
				var m struct {
					Type string `json:"type"`
				}
				if json.Unmarshal(data, &m) == nil && m.Type == "hangup" {
					return
				}
			}
		}
	}()

	ctx := h.deps.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	started := time.Now()
	appLog.Infof("live call %s: device=%s agent=%s conv=%s rate=%d started", callID, dev.DeviceID, agentID, convID, rate)
	reason := call.Run(ctx, callID)
	appLog.Infof("live call %s: ended after %s: %s", callID, time.Since(started).Round(time.Second), reason)
}

// liveCallToolEvents shows a call's tool calls in its chat as any turn's
// are (#3476 R3): tool.call frames by the same emitter, to the same audience
// (each device's choice, or the chat's per-chat override, #3478), resolved
// when the call starts. nil when no device gets them.
func liveCallToolEvents(conn *appConn, b *convBinding) func(turnevent.Event) {
	tool, _ := conn.displayAudiences(b.key())
	if tool == nil {
		return nil
	}
	tc := newToolCallEmitter(b, tool, conn.redact)
	return func(ev turnevent.Event) {
		switch e := ev.(type) {
		case turnevent.ToolCall:
			tc.call(e)
		case turnevent.ToolResult:
			tc.result(e)
		}
	}
}

// transcriptRole is the chat message role of a call line: the voice agent's
// lines are the agent's messages ("agent", as every agent message in the
// chat), the caller's are "user".
func transcriptRole(role string) string {
	if role == livecall.RoleAssistant {
		return "agent"
	}
	return role
}

// recentCallContext is the chat's newest limit messages for a call's start,
// oldest first: whole messages from the user and the agent, earlier calls'
// lines included.
func (h *Hub) recentCallContext(convID string, limit int) []livecall.ContextMessage {
	msgs := h.frames.LastMessagesAfter(convID, 0, limit)
	out := make([]livecall.ContextMessage, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, livecall.ContextMessage{User: m.user, Text: m.text})
	}
	return out
}

// callFrame is one outbound frame of a call socket.
type callFrame struct {
	audio     []byte
	control   []byte
	interrupt bool
}

// callSocket is the app side of a call (livecall.Caller): one writer
// goroutine, fed by a queue, so the call's loop never waits on the network.
type callSocket struct {
	ws     *websocket.Conn
	out    chan callFrame
	done   chan struct{}
	closed sync.Once
	mu     sync.Mutex // guards out against a send after close
	shut   bool
}

func newCallSocket(ws *websocket.Conn) *callSocket {
	s := &callSocket{ws: ws, out: make(chan callFrame, liveCallQueue), done: make(chan struct{})}
	go s.writeLoop()
	return s
}

func (s *callSocket) enqueue(f callFrame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.shut {
		return
	}
	select {
	case s.out <- f:
	default:
		appLog.Warnf("live call: app socket queue full, frame dropped")
	}
}

// SendAudio queues agent audio.
func (s *callSocket) SendAudio(pcm []byte) { s.enqueue(callFrame{audio: pcm}) }

// SendControl queues a control message. An interrupt also drops the agent
// audio still queued here, so the caller's barge-in silences the agent at
// once.
func (s *callSocket) SendControl(c livecall.Control) {
	b, err := json.Marshal(c)
	if err != nil {
		return
	}
	s.enqueue(callFrame{control: b, interrupt: c.Type == livecall.CtlInterrupt})
}

func (s *callSocket) writeLoop() {
	defer close(s.done)
	for f := range s.out {
		if f.interrupt {
			s.dropQueuedAudio()
		}
		mt, data := websocket.BinaryMessage, f.audio
		if f.control != nil {
			mt, data = websocket.TextMessage, f.control
		}
		_ = s.ws.SetWriteDeadline(time.Now().Add(liveCallWriteWait))
		if err := s.ws.WriteMessage(mt, data); err != nil {
			// The app is gone; drain so enqueue never blocks.
			for range s.out {
			}
			return
		}
	}
}

// dropQueuedAudio discards the queued audio frames, keeping control frames
// in order.
func (s *callSocket) dropQueuedAudio() {
	var keep []callFrame
drain:
	for {
		select {
		case f, ok := <-s.out:
			if !ok {
				break drain
			}
			if f.control != nil {
				keep = append(keep, f)
			}
		default:
			break drain
		}
	}
	for _, f := range keep {
		_ = s.ws.SetWriteDeadline(time.Now().Add(liveCallWriteWait))
		if err := s.ws.WriteMessage(websocket.TextMessage, f.control); err != nil {
			return
		}
	}
}

// close flushes the queued frames (the closed message included), then closes
// the socket.
func (s *callSocket) close() {
	s.closed.Do(func() {
		s.mu.Lock()
		s.shut = true
		close(s.out)
		s.mu.Unlock()
		select {
		case <-s.done:
		case <-time.After(liveCallWriteWait):
		}
		_ = s.ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
		_ = s.ws.Close()
	})
}
