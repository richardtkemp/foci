package app

import (
	"database/sql"
	"encoding/json"
	"strings"
	"sync"

	"foci/internal/config"
	"foci/internal/fap"
)

// Per-device tool-call and thinking content (#3478, #2316). Dick, 2026-12-16:
// each phone or desktop app keeps its own choice (Q3); the device tells the
// server, the server sends only what that device wants, and a change affects
// new turns only (Q4); the app ignores the display.show_tool_calls and
// display.show_thinking config keys (Q5); a device that never chose gets
// neither (Q6); a per-chat /settings value still wins over every device (Q11).
//
// The flow:
//
//  1. A device reports its choice (fap.DisplayPut). handleDisplayPut keeps it
//     in deviceDisplays, keyed by the hello's device id, and in the frame
//     store's app_device_display table, so it outlives the socket and a
//     restart.
//  2. When a turn (or a live call) starts, appConn.displayAudiences fixes who
//     gets its content: the per-chat override for every device, else each
//     reported device's own choice (fap.DisplayAudience). Nobody = no
//     emitter, so the turn sends exactly what it sent before #999.
//  3. The emitters (toolCallEmitter, thinkingEmitter) put the audience into
//     the canonical frame: one seq, one buffer and store entry per frame, as
//     every durable frame has.
//  4. Every path that hands a stored frame to a device (convBinding.sendThen's
//     fan-out, replayTo, ServeReplay) passes it through deviceFrameView, which
//     gives that device the frame in its own mode, or a conversation.ack at
//     the same seq when it gets nothing. The ack keeps the device's seq stream
//     contiguous, so a device that gets fewer frames sees no gap and no
//     resync.
//
// Spawns use the same flow with a second pair of choices (#3509; Dick,
// 2026-12-22: "spawns should have a separate setting"): their frames carry the
// spawn's GroupKey, their audience is fixed when a run of the spawn starts
// (spawnContents), and neither the chat's own choice nor its per-chat
// override touches them.

// featureDeviceDisplay is the server capability (#3478): it accepts
// display.put and can send thinking frames.
const featureDeviceDisplay = "deviceDisplay"

// featureThinking is the ClientHello capability to receive thinking frames
// (#3478). A client without it gets a conversation.ack at the same seq.
const featureThinking = "thinking"

// featureSpawnContent is the ClientHello capability to show a spawn's
// tool.call and thinking frames in the spawn's view (#3509). A client without
// it would put them in the chat, so it gets a conversation.ack instead.
const featureSpawnContent = "spawnContent"

// deviceDisplay is one device's reported choice. The spawn values are "" for
// an app that does not report them (it predates #3509), which gives it none.
type deviceDisplay struct {
	ToolCalls      string
	Thinking       string
	SpawnToolCalls string
	SpawnThinking  string
}

// normalised maps every value to a display mode, but keeps an unreported
// spawn value "".
func (v deviceDisplay) normalised() deviceDisplay {
	v.ToolCalls, v.Thinking = normDisplay(v.ToolCalls), normDisplay(v.Thinking)
	if v.SpawnToolCalls != "" {
		v.SpawnToolCalls = normDisplay(v.SpawnToolCalls)
	}
	if v.SpawnThinking != "" {
		v.SpawnThinking = normDisplay(v.SpawnThinking)
	}
	return v
}

func (v deviceDisplay) chat() (tool, think string)  { return v.ToolCalls, v.Thinking }
func (v deviceDisplay) spawn() (tool, think string) { return v.SpawnToolCalls, v.SpawnThinking }

// deviceDisplays holds every device's last reported choice. The zero value is
// ready to use: the map is loaded from the frame store on first use, so a hub
// built after a restart (or in a test, with a store set later) reads what an
// earlier hub stored.
type deviceDisplays struct {
	mu     sync.Mutex
	loaded bool
	byDev  map[string]deviceDisplay
}

// normDisplay maps a reported value to a display mode: preview, full, or off
// for anything else (a missing or unknown value is off).
func normDisplay(v string) string {
	switch v {
	case fap.DisplayPreview, fap.DisplayFull:
		return v
	}
	return fap.DisplayOff
}

// loadLocked fills byDev from store once. Caller holds d.mu.
func (d *deviceDisplays) loadLocked(store *frameStore) {
	if d.byDev == nil {
		d.byDev = make(map[string]deviceDisplay)
	}
	if d.loaded {
		return
	}
	d.loaded = true
	for id, v := range store.loadDeviceDisplays() {
		d.byDev[id] = v
	}
}

// put records deviceID's choice and persists it.
func (d *deviceDisplays) put(store *frameStore, deviceID string, v deviceDisplay) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadLocked(store)
	d.byDev[deviceID] = v
	store.putDeviceDisplay(deviceID, v)
}

// get returns deviceID's choice and whether it ever reported one.
func (d *deviceDisplays) get(store *frameStore, deviceID string) (deviceDisplay, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadLocked(store)
	v, ok := d.byDev[deviceID]
	return v, ok
}

// audiences returns the per-device audiences of a turn (choice =
// deviceDisplay.chat) or a spawn run (deviceDisplay.spawn) that starts now: one
// for tool calls, one for thinking. nil = no device gets that content.
func (d *deviceDisplays) audiences(store *frameStore, choice func(deviceDisplay) (tool, think string)) (tool, think *fap.DisplayAudience) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.loadLocked(store)
	add := func(a **fap.DisplayAudience, id, mode string) {
		if mode == "" || mode == fap.DisplayOff {
			return
		}
		if *a == nil {
			*a = &fap.DisplayAudience{Devices: make(map[string]string)}
		}
		(*a).Devices[id] = mode
	}
	for id, v := range d.byDev {
		toolMode, thinkMode := choice(v)
		add(&tool, id, toolMode)
		add(&think, id, thinkMode)
	}
	return tool, think
}

// handleDisplayPut records the reporting device's choice (#3478). A socket
// with no device id (an un-helloed or id-less client) has nowhere to keep it.
func (h *Hub) handleDisplayPut(client *wsClient, f fap.DisplayPut) {
	client.mu.Lock()
	dev := client.deviceID
	client.mu.Unlock()
	v := deviceDisplay{ToolCalls: f.ToolCalls, Thinking: f.Thinking, SpawnToolCalls: f.SpawnToolCalls, SpawnThinking: f.SpawnThinking}.normalised()
	if dev == "" {
		appLog.Warnf("display.put from a socket with no device id: ignored")
		return
	}
	h.display.put(h.frames, dev, v)
	appLog.Infof("display: device=%s toolCalls=%s thinking=%s spawnToolCalls=%s spawnThinking=%s", dev, v.ToolCalls, v.Thinking, v.SpawnToolCalls, v.SpawnThinking)
}

// overrideAudience maps a per-chat override to the audience of every device:
// (nil, true) when the override turns the content off, (nil, false) when there
// is no override.
func overrideAudience(mode string) (*fap.DisplayAudience, bool) {
	switch mode {
	case "":
		return nil, false
	case fap.DisplayPreview, fap.DisplayFull:
		return &fap.DisplayAudience{All: mode}, true
	}
	return nil, true
}

// toolCallOverride maps a per-chat show_tool_calls value to a mode ("" = no
// override, "off" = off).
func toolCallOverride(v string) string {
	switch config.ToolCallDisplay(v) {
	case config.ToolCallPreview, config.ToolCallFull:
		return v
	case config.ToolCallOff:
		return fap.DisplayOff
	}
	return ""
}

// thinkingOverride maps a per-chat show_thinking value (off / compact / true)
// to a mode: compact and true both mean full (spec #3478 R4).
func thinkingOverride(v string) string {
	switch v {
	case "":
		return ""
	case "compact", "true":
		return fap.DisplayFull
	}
	return fap.DisplayOff
}

// displayAudiences resolves who gets a turn's tool calls and thinking, once,
// when the turn (or live call) starts. nil = nobody.
func (c *appConn) displayAudiences(sessionKey string) (tool, think *fap.DisplayAudience) {
	var ov struct{ tool, think string }
	if c.displayOverride != nil {
		d := c.displayOverride(sessionKey)
		ov.tool, ov.think = toolCallOverride(d.ShowToolCalls), thinkingOverride(d.ShowThinking)
	}
	devTool, devThink := c.hub.display.audiences(c.hub.frames, deviceDisplay.chat)
	tool, think = devTool, devThink
	if a, ok := overrideAudience(ov.tool); ok {
		tool = a
	}
	if a, ok := overrideAudience(ov.think); ok {
		think = a
	}
	return tool, think
}

// --- per-device egress ---

// deviceView is what one receiver of a frame is: its device id and the
// ClientHello features it can decode.
type deviceView struct {
	deviceID string
	has      func(feature string) bool
}

// clientView is a live socket's deviceView.
func clientView(client *wsClient) deviceView {
	client.mu.Lock()
	dev := client.deviceID
	client.mu.Unlock()
	return deviceView{deviceID: dev, has: func(f string) bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		_, ok := client.features[f]
		return ok
	}}
}

// httpView is the deviceView of an HTTP replay request by deviceID. With no
// socket to read the hello from, a device can decode the content frames when
// one of its live sockets advertised the feature, or when it ever sent a
// display.put (only a client that can decode both frames sends one; for
// featureSpawnContent, one with the spawn choice).
func (h *Hub) httpView(deviceID string) deviceView {
	return deviceView{deviceID: deviceID, has: func(f string) bool {
		if deviceID == "" {
			return false
		}
		if v, ok := h.display.get(h.frames, deviceID); ok && (f != featureSpawnContent || v.SpawnToolCalls != "") {
			return true
		}
		for _, c := range h.snapshotClients() {
			c.mu.Lock()
			_, ok := c.features[f]
			match := c.deviceID == deviceID
			c.mu.Unlock()
			if match && ok {
				return true
			}
		}
		return false
	}}
}

// deviceFrameView returns wire as the device v must see it. Every frame but
// tool.call and thinking passes unchanged. A content frame becomes:
//   - a conversation.ack at the same seq/id/ts when the device cannot decode
//     its type (#999), or a spawn's content (#3509), or its audience gives
//     it nothing (#3478): a type every
//     client build drops silently, which still closes the seq so the
//     device's contiguous resume mark advances past it;
//   - otherwise the frame in the device's mode, without the server-internal
//     Audience.
//
// A content frame stored before #3478 has no Audience and keeps its own mode.
// The canonical wire stays in the buffer and the store, so another device
// that replays later still gets its own view.
func deviceFrameView(wire string, v deviceView) string {
	var feature string
	switch {
	case strings.HasPrefix(wire, `{"t":"`+fap.TypeToolCall+`"`):
		feature = featureToolCalls
	case strings.HasPrefix(wire, `{"t":"`+fap.TypeThinking+`"`):
		feature = featureThinking
	default:
		return wire
	}
	var env fap.Envelope
	if json.Unmarshal([]byte(wire), &env) != nil {
		return wire
	}
	var (
		frame    fap.ServerFrame
		convID   string
		mode     string
		groupKey string
	)
	switch env.T {
	case fap.TypeToolCall:
		var f fap.ToolCall
		if json.Unmarshal(env.D, &f) != nil {
			return wire
		}
		convID, groupKey = f.ConversationID, f.GroupKey
		if f.Audience == nil {
			mode = f.Mode
		} else {
			mode = f.Audience.ModeFor(v.deviceID)
			f.Mode, f.Audience = mode, nil
		}
		frame = f
	case fap.TypeThinking:
		var f fap.Thinking
		if json.Unmarshal(env.D, &f) != nil {
			return wire
		}
		convID, groupKey = f.ConversationID, f.GroupKey
		if f.Audience == nil {
			mode = f.Mode
		} else {
			mode = f.Audience.ModeFor(v.deviceID)
			f.Mode, f.Audience = mode, nil
		}
		frame = f
	default:
		return wire
	}
	if mode == "" || v.has == nil || !v.has(feature) || (groupKey != "" && !v.has(featureSpawnContent)) {
		frame = fap.ConversationAck{ConversationID: convID}
	}
	out, err := fap.Encode(frame, env.Seq, env.Ack, env.ID, env.TS)
	if err != nil {
		return wire
	}
	return out
}

// --- durable half (frame store) ---

// loadDeviceDisplays reads every stored device choice. nil store = none.
func (s *frameStore) loadDeviceDisplays() map[string]deviceDisplay {
	out := map[string]deviceDisplay{}
	if s == nil {
		return out
	}
	rows, err := s.db.Query(`SELECT device_id, tool_calls, thinking, spawn_tool_calls, spawn_thinking FROM app_device_display`)
	if err != nil {
		appLog.Errorf("frame store load device display: %v", err)
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		var v deviceDisplay
		if err := rows.Scan(&id, &v.ToolCalls, &v.Thinking, &v.SpawnToolCalls, &v.SpawnThinking); err != nil {
			appLog.Errorf("frame store load device display: %v", err)
			return out
		}
		out[id] = v.normalised()
	}
	if err := rows.Err(); err != nil && err != sql.ErrNoRows {
		appLog.Errorf("frame store load device display: %v", err)
	}
	return out
}

// putDeviceDisplay stores deviceID's choice, replacing any earlier one.
func (s *frameStore) putDeviceDisplay(deviceID string, v deviceDisplay) {
	if s == nil {
		return
	}
	if _, err := s.db.Exec(
		`INSERT INTO app_device_display (device_id, tool_calls, thinking, spawn_tool_calls, spawn_thinking) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (device_id) DO UPDATE SET tool_calls = excluded.tool_calls, thinking = excluded.thinking,
			spawn_tool_calls = excluded.spawn_tool_calls, spawn_thinking = excluded.spawn_thinking`,
		deviceID, v.ToolCalls, v.Thinking, v.SpawnToolCalls, v.SpawnThinking); err != nil {
		appLog.Errorf("frame store put device display (device=%s): %v", deviceID, err)
	}
}

// isDeviceContent reports whether frame is per-device content (#3478), which
// every device receives through deviceFrameView.
func isDeviceContent(frame fap.ServerFrame) bool {
	switch frame.(type) {
	case fap.ToolCall, fap.Thinking:
		return true
	}
	return false
}
