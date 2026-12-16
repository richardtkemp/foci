// Package livecall runs live voice calls (#3465): the caller speaks with the
// agent in real time through the app, and a realtime speech-to-speech model
// (Fish Audio's Realtime1-Mini) is the agent in the call. foci holds the one
// realtime connection of a call: the app streams its microphone to foci, foci
// relays it to the model and the model's audio back to the app, runs the
// model's tools, hands slow work to the chat's normal agent, writes the
// transcript into the chat and books the cost.
//
// This file is the realtime connection. The protocol is the OpenAI Realtime
// API with the GA event names, as Fish Realtime documents it:
//
//   - https://docs.fish.audio/api-reference/endpoint/websocket/realtime.md
//     (connect: GET wss://api.fish.audio/v1/realtime?model=realtime-1-mini
//     with "Authorization: Bearer <key>"; one connection is one conversation;
//     session.update, input_audio_buffer.append, conversation.item.create,
//     response.create; the server events below; errors and close codes)
//
// The events foci reads: session.created / session.updated; the caller's
// input_audio_buffer.speech_started / speech_stopped; response.created,
// response.output_audio.delta (base64 PCM16 mono at the output rate),
// response.output_audio_transcript.done, response.function_call_arguments.done
// (call_id, name, arguments) and response.done (status, usage);
// conversation.item.input_audio_transcription.completed (the caller's words,
// when transcription is on); and error. Everything else is ignored.
package livecall

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"foci/internal/log"
)

var callLog = log.NewComponentLogger("livecall")

// Realtime server event types foci reads.
const (
	EvSessionCreated      = "session.created"
	EvSessionUpdated      = "session.updated"
	EvSpeechStarted       = "input_audio_buffer.speech_started"
	EvSpeechStopped       = "input_audio_buffer.speech_stopped"
	EvResponseCreated     = "response.created"
	EvAudioDelta          = "response.output_audio.delta"
	EvAudioTranscriptDone = "response.output_audio_transcript.done"
	EvFunctionCallDone    = "response.function_call_arguments.done"
	EvResponseDone        = "response.done"
	EvCallerTranscript    = "conversation.item.input_audio_transcription.completed"
	EvError               = "error"
)

// Response statuses in response.done.
const (
	StatusCompleted = "completed"
	StatusCancelled = "cancelled"
	StatusFailed    = "failed"
)

// rtDialTimeout bounds the WebSocket handshake. Fish answers with
// session.created, or with no_free_session after waiting up to 10 s for a
// free session, so the handshake itself is quick.
const rtDialTimeout = 15 * time.Second

// rtWriteWait bounds one write to the realtime socket.
const rtWriteWait = 10 * time.Second

// rtEventBuffer is the depth of the event channel. Audio deltas arrive in
// pieces of up to 320 ms; the call reads them at once.
const rtEventBuffer = 256

// Usage is a response's token counts (for information: Fish bills per
// session second).
type Usage struct {
	TotalTokens  int `json:"total_tokens"`
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// ErrorInfo is an error event's error object.
type ErrorInfo struct {
	Type    string `json:"type"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Event is one server event, decoded into the fields foci reads.
type Event struct {
	Type string
	// Audio is a response.output_audio.delta's decoded PCM.
	Audio []byte
	// Transcript is the agent's (output_audio_transcript.done) or the
	// caller's (input_audio_transcription.completed) words.
	Transcript string
	// CallID, Name and Arguments are a function call's.
	CallID, Name, Arguments string
	// Status and Usage are a response.done's.
	Status string
	Usage  Usage
	// Error is an error event's error.
	Error *ErrorInfo
}

// wireEvent is the part of a server event foci decodes.
type wireEvent struct {
	Type       string     `json:"type"`
	Delta      string     `json:"delta"`
	Transcript string     `json:"transcript"`
	CallID     string     `json:"call_id"`
	Name       string     `json:"name"`
	Arguments  string     `json:"arguments"`
	Error      *ErrorInfo `json:"error"`
	Response   *struct {
		Status string `json:"status"`
		Usage  Usage  `json:"usage"`
	} `json:"response"`
}

// decodeEvent turns one server message into an Event. ok is false for a
// message that is not JSON.
func decodeEvent(data []byte) (Event, bool) {
	var w wireEvent
	if err := json.Unmarshal(data, &w); err != nil {
		return Event{}, false
	}
	ev := Event{Type: w.Type, Transcript: w.Transcript, CallID: w.CallID, Name: w.Name, Arguments: w.Arguments, Error: w.Error}
	switch w.Type {
	case EvAudioDelta:
		pcm, err := base64.StdEncoding.DecodeString(w.Delta)
		if err != nil {
			return Event{}, false
		}
		ev.Audio = pcm
	case EvResponseDone:
		if w.Response != nil {
			ev.Status = w.Response.Status
			ev.Usage = w.Response.Usage
		}
	}
	return ev, true
}

// Tool is one function tool as the realtime session declares it.
type Tool struct {
	Type        string          `json:"type"` // always "function"
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

// SessionConfig is the session.update foci sends before the first audio.
type SessionConfig struct {
	Instructions string
	Tools        []Tool
	// InputRate and OutputRate are the PCM16 sample rates of the caller's
	// audio and of the agent's (8000 to 48000 Hz).
	InputRate, OutputRate int
	// Voice is a Fish voice id; "" keeps the service's default voice.
	Voice string
	// TranscribeCaller turns on the caller transcripts, which the call
	// writes into the chat.
	TranscribeCaller bool
	// Tuning are the service's optional session settings.
	Tuning Tuning
}

// Tuning are Fish Realtime's optional session settings ("Session
// configuration" in its docs). A zero field is not sent: the service keeps
// its default.
type Tuning struct {
	// Eagerness is turn detection's eagerness: auto, low, medium or high.
	Eagerness string
	// Thinking is fish.thinking: whether the model thinks before answering.
	// (Fish has no session-level effort level: reasoning.effort in a
	// session.update only turns thinking on or off, #3473.)
	Thinking *bool
	// Language is fish.language, the language the agent speaks (BCP-47).
	Language string
	// TranscriptionLanguage is the caller transcripts' language (ISO 639-1).
	TranscriptionLanguage string
	// AudioLeadMs is fish.audio_lead_ms (0 to 500).
	AudioLeadMs *int
	// NoBackchannel is fish.no_backchannel.
	NoBackchannel *bool
}

// wire renders c as the session.update event.
func (c SessionConfig) wire() map[string]any {
	in := map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": c.InputRate}}
	t := c.Tuning
	if c.TranscribeCaller {
		tr := map[string]any{}
		if t.TranscriptionLanguage != "" {
			tr["language"] = t.TranscriptionLanguage
		}
		in["transcription"] = tr
	}
	if t.Eagerness != "" {
		// An object without create_response or interrupt_response resets
		// them to their defaults (true), which is what a call needs.
		in["turn_detection"] = map[string]any{"type": "semantic_vad", "eagerness": t.Eagerness}
	}
	out := map[string]any{"format": map[string]any{"type": "audio/pcm", "rate": c.OutputRate}}
	if c.Voice != "" {
		out["voice"] = c.Voice
	}
	tools := c.Tools
	if tools == nil {
		tools = []Tool{}
	}
	session := map[string]any{
		"type":         "realtime",
		"instructions": c.Instructions,
		"tools":        tools,
		"audio":        map[string]any{"input": in, "output": out},
	}
	fish := map[string]any{}
	if t.Thinking != nil {
		fish["thinking"] = *t.Thinking
	}
	if t.Language != "" {
		fish["language"] = t.Language
	}
	if t.AudioLeadMs != nil {
		fish["audio_lead_ms"] = *t.AudioLeadMs
	}
	if t.NoBackchannel != nil {
		fish["no_backchannel"] = *t.NoBackchannel
	}
	if len(fish) > 0 {
		session["fish"] = fish
	}
	return map[string]any{"type": "session.update", "session": session}
}

// Realtime is one open realtime conversation. Conn implements it; tests use
// realtimefake through the same Conn.
type Realtime interface {
	// Events delivers the server's events; it is closed when the connection
	// ends, after which Err says why (nil for a Close).
	Events() <-chan Event
	Err() error
	// AppendAudio sends caller audio (PCM16 LE at the session's input rate).
	AppendAudio(pcm []byte) error
	// AddMessage adds a text message of role (user, system or assistant) at
	// the end of the conversation without starting an answer.
	AddMessage(role, text string) error
	// AddToolOutput answers a function call.
	AddToolOutput(callID, output string) error
	// CreateResponse asks the agent to answer now. The service ignores it
	// while the agent talks or waits for tool results.
	CreateResponse() error
	// Close ends the conversation.
	Close() error
}

// Dialer opens realtime conversations.
type Dialer struct {
	// Endpoint is the realtime WebSocket URL, e.g.
	// wss://api.fish.audio/v1/realtime; Model goes in its model query
	// parameter.
	Endpoint string
	Model    string
	// APIKey is sent as "Authorization: Bearer <key>".
	APIKey string
}

// Dial opens a conversation, sends sess as its session.update, and waits for
// session.created. The conversation is billed from session.created until it
// closes.
func (d Dialer) Dial(ctx context.Context, sess SessionConfig) (*Conn, error) {
	u, err := url.Parse(d.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("realtime endpoint: %w", err)
	}
	q := u.Query()
	if d.Model != "" {
		q.Set("model", d.Model)
	}
	u.RawQuery = q.Encode()
	hdr := http.Header{}
	if d.APIKey != "" {
		hdr.Set("Authorization", "Bearer "+d.APIKey)
	}
	dialCtx, cancel := context.WithTimeout(ctx, rtDialTimeout)
	defer cancel()
	dialer := websocket.Dialer{HandshakeTimeout: rtDialTimeout, Proxy: http.ProxyFromEnvironment}
	callLog.Debugf("realtime dial: %s model=%s key=%s", u.Host, d.Model, log.FormatKeySuffix(d.APIKey))
	ws, resp, err := dialer.DialContext(dialCtx, u.String(), hdr)
	if err != nil {
		if resp != nil {
			_ = resp.Body.Close()
			return nil, fmt.Errorf("realtime handshake: HTTP %d (%s): %w", resp.StatusCode, resp.Header.Get("x-fish-error-code"), err)
		}
		return nil, fmt.Errorf("realtime dial: %w", err)
	}
	ws.SetReadLimit(rtMaxMessage)
	c := &Conn{ws: ws, events: make(chan Event, rtEventBuffer), done: make(chan struct{})}
	// The first server event is session.created, or an error (no free
	// session) after which the service closes the connection.
	if err := c.awaitCreated(dialCtx); err != nil {
		_ = ws.Close()
		return nil, err
	}
	if err := c.send(sess.wire()); err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("realtime session.update: %w", err)
	}
	go c.readLoop()
	go func() {
		select {
		case <-ctx.Done():
			_ = c.Close()
		case <-c.done:
		}
	}()
	return c, nil
}

// rtMaxMessage caps one server message. The service's own limit is 240 KiB
// per event; an audio delta is far smaller.
const rtMaxMessage = 1 << 20

// awaitCreated reads until session.created (or an error event) within ctx.
func (c *Conn) awaitCreated(ctx context.Context) error {
	if dl, ok := ctx.Deadline(); ok {
		_ = c.ws.SetReadDeadline(dl)
		defer func() { _ = c.ws.SetReadDeadline(time.Time{}) }()
	}
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			return fmt.Errorf("realtime: waiting for session.created: %w", err)
		}
		ev, ok := decodeEvent(data)
		if !ok {
			continue
		}
		switch ev.Type {
		case EvSessionCreated:
			return nil
		case EvError:
			if ev.Error != nil {
				return fmt.Errorf("realtime: session not started: %s: %s", ev.Error.Code, ev.Error.Message)
			}
			return errors.New("realtime: session not started")
		}
	}
}

// Conn is one open realtime conversation.
type Conn struct {
	ws      *websocket.Conn
	writeMu sync.Mutex // gorilla allows one concurrent writer

	events chan Event
	done   chan struct{}

	closeOnce sync.Once
	errMu     sync.Mutex
	err       error
}

var _ Realtime = (*Conn)(nil)

// ErrClosed is returned by a send on a closed conversation.
var ErrClosed = errors.New("realtime: conversation closed")

func (c *Conn) Events() <-chan Event { return c.events }

func (c *Conn) Err() error {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	return c.err
}

func (c *Conn) setErr(err error) {
	c.errMu.Lock()
	defer c.errMu.Unlock()
	if c.err == nil {
		c.err = err
	}
}

func (c *Conn) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

func (c *Conn) send(v any) error {
	if c.closed() {
		return ErrClosed
	}
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.ws.SetWriteDeadline(time.Now().Add(rtWriteWait))
	return c.ws.WriteMessage(websocket.TextMessage, b)
}

func (c *Conn) AppendAudio(pcm []byte) error {
	return c.send(map[string]any{"type": "input_audio_buffer.append", "audio": base64.StdEncoding.EncodeToString(pcm)})
}

func (c *Conn) AddMessage(role, text string) error {
	contentType := "input_text"
	if role == "assistant" {
		contentType = "output_text"
	}
	return c.send(map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{
			"type":    "message",
			"role":    role,
			"content": []map[string]any{{"type": contentType, "text": text}},
		},
	})
}

func (c *Conn) AddToolOutput(callID, output string) error {
	return c.send(map[string]any{
		"type": "conversation.item.create",
		"item": map[string]any{"type": "function_call_output", "call_id": callID, "output": output},
	})
}

func (c *Conn) CreateResponse() error {
	return c.send(map[string]any{"type": "response.create"})
}

// Close ends the conversation (the service stops billing it) and is safe to
// call more than once.
func (c *Conn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		close(c.done)
		c.writeMu.Lock()
		_ = c.ws.SetWriteDeadline(time.Now().Add(time.Second))
		_ = c.ws.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		c.writeMu.Unlock()
		err = c.ws.Close()
	})
	return err
}

// readLoop decodes server events until the connection ends.
func (c *Conn) readLoop() {
	defer close(c.events)
	for {
		_, data, err := c.ws.ReadMessage()
		if err != nil {
			if !c.closed() {
				c.setErr(fmt.Errorf("realtime connection: %w", err))
			}
			return
		}
		ev, ok := decodeEvent(data)
		if !ok {
			continue
		}
		select {
		case c.events <- ev:
		case <-c.done:
			return
		}
	}
}
