// Package realtimefake is a fake Fish Realtime server for tests (#3465),
// built from Fish's documented protocol
// (https://docs.fish.audio/api-reference/endpoint/websocket/realtime.md):
// the handshake (Authorization: Bearer <key>, ?model=), session.created as
// the first server event, and JSON client events. A test drives the server
// side of each conversation by hand: it reads the client's events and sends
// the server events it wants the client to see.
package realtimefake

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// Server is one fake realtime endpoint.
type Server struct {
	*httptest.Server

	// Key is the API key the fake accepts; Model the model it accepts.
	Key   string
	Model string
	// Refuse, when set, answers every conversation with this error code
	// instead of session.created, then closes it (no_free_session).
	Refuse string

	conns chan *Conn
}

// New starts a fake accepting key and model.
func New(key, model string) *Server {
	s := &Server{Key: key, Model: model, conns: make(chan *Conn, 8)}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	return s
}

// URL is the ws:// endpoint to dial.
func (s *Server) URL() string { return "ws" + strings.TrimPrefix(s.Server.URL, "http") }

// Next waits for the next conversation (nil after timeout).
func (s *Server) Next(timeout time.Duration) *Conn {
	select {
	case c := <-s.conns:
		return c
	case <-time.After(timeout):
		return nil
	}
}

var upgrader = websocket.Upgrader{}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer "+s.Key {
		http.Error(w, "invalid key", http.StatusUnauthorized)
		return
	}
	if r.URL.Query().Get("model") != s.Model {
		w.Header().Set("x-fish-error-code", "invalid_model_parameter")
		http.Error(w, "bad model", http.StatusBadRequest)
		return
	}
	ws, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	if s.Refuse != "" {
		_ = ws.WriteJSON(map[string]any{"type": "error", "error": map[string]any{"type": "server_error", "code": s.Refuse, "message": "refused"}})
		_ = ws.Close()
		return
	}
	c := &Conn{ws: ws, events: make(chan map[string]any, 1024), closed: make(chan struct{})}
	if err := c.Send(map[string]any{"type": "session.created", "session": map[string]any{}}); err != nil {
		_ = ws.Close()
		return
	}
	go c.read()
	s.conns <- c
}

// Conn is the server side of one conversation.
type Conn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex
	events  chan map[string]any
	closed  chan struct{}
}

func (c *Conn) read() {
	defer close(c.closed)
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			return
		}
		var m map[string]any
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		select {
		case c.events <- m:
		default: // a test that does not read audio must not stall the client
		}
	}
}

// Send sends one server event.
func (c *Conn) Send(ev map[string]any) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	return c.ws.WriteJSON(ev)
}

// Closed is closed when the client ends the conversation.
func (c *Conn) Closed() <-chan struct{} { return c.closed }

// Close ends the conversation from the server side.
func (c *Conn) Close() error { return c.ws.Close() }

// Expect waits up to timeout for the next client event of type typ, skipping
// others (audio appends included). nil on timeout or close.
func (c *Conn) Expect(typ string, timeout time.Duration) map[string]any {
	deadline := time.After(timeout)
	for {
		select {
		case m := <-c.events:
			if m["type"] == typ {
				return m
			}
		case <-deadline:
			return nil
		case <-c.closed:
			// Drain what arrived before the close.
			for {
				select {
				case m := <-c.events:
					if m["type"] == typ {
						return m
					}
				default:
					return nil
				}
			}
		}
	}
}

// Audio is a response.output_audio.delta carrying pcm.
func Audio(pcm []byte) map[string]any {
	return map[string]any{"type": "response.output_audio.delta", "delta": base64.StdEncoding.EncodeToString(pcm)}
}

// FunctionCall is a response.function_call_arguments.done.
func FunctionCall(callID, name, args string) map[string]any {
	return map[string]any{"type": "response.function_call_arguments.done", "call_id": callID, "name": name, "arguments": args}
}

// ResponseDone is a response.done with status and token counts.
func ResponseDone(status string, in, out int) map[string]any {
	return map[string]any{"type": "response.done", "response": map[string]any{
		"status": status, "output": []any{},
		"usage": map[string]any{"total_tokens": in + out, "input_tokens": in, "output_tokens": out},
	}}
}

// Event is a bare server event of type typ with extra fields.
func Event(typ string, kv ...any) map[string]any {
	m := map[string]any{"type": typ}
	for i := 0; i+1 < len(kv); i += 2 {
		k, _ := kv[i].(string)
		m[k] = kv[i+1]
	}
	return m
}
