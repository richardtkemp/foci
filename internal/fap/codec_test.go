package fap

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"
)

// decode the wire string back into a generic map to assert exact field names —
// the Kotlin client decodes by these exact keys, so names are the contract.
func wireFields(t *testing.T, wire string) (env map[string]any, d map[string]any) {
	t.Helper()
	if err := json.Unmarshal([]byte(wire), &env); err != nil {
		t.Fatalf("envelope not valid JSON: %v", err)
	}
	if raw, ok := env["d"]; ok && raw != nil {
		b, _ := json.Marshal(raw)
		_ = json.Unmarshal(b, &d)
	}
	return env, d
}

func TestEncode_EnvelopeShape(t *testing.T) {
	wire, err := Encode(TextDelta{ConversationID: "c1", TurnID: "t1", Text: "hi"}, 5, 3, "ID123", "2026-06-25T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	env, d := wireFields(t, wire)
	if env["t"] != "text.delta" {
		t.Errorf("t = %v, want text.delta", env["t"])
	}
	if env["id"] != "ID123" {
		t.Errorf("id = %v, want ID123", env["id"])
	}
	// seq/ack are floats through the generic decoder.
	if env["seq"].(float64) != 5 || env["ack"].(float64) != 3 {
		t.Errorf("seq/ack = %v/%v, want 5/3", env["seq"], env["ack"])
	}
	if env["v"].(float64) != 1 {
		t.Errorf("v = %v, want 1", env["v"])
	}
	if d["conversationId"] != "c1" || d["turnId"] != "t1" || d["text"] != "hi" {
		t.Errorf("payload fields wrong: %v", d)
	}
}

func TestEncode_OmitsZeroReliabilityFields(t *testing.T) {
	wire, err := Encode(Pong{}, 0, 0, "X", "2026-06-25T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	env, _ := wireFields(t, wire)
	if _, ok := env["seq"]; ok {
		t.Error("seq should be omitted when 0")
	}
	if _, ok := env["ack"]; ok {
		t.Error("ack should be omitted when 0")
	}
}

func TestEncode_TokensInFieldName(t *testing.T) {
	// Tokens.In must serialize as "in" (a Kotlin keyword, @SerialName-mapped).
	wire, err := Encode(Meta{ConversationID: "c1", Model: "opus", Tokens: &Tokens{In: 10, Out: 20, CR: 30, CW: 40}}, 0, 0, "X", "ts")
	if err != nil {
		t.Fatal(err)
	}
	_, d := wireFields(t, wire)
	tok, ok := d["tokens"].(map[string]any)
	if !ok {
		t.Fatalf("tokens missing: %v", d)
	}
	if tok["in"].(float64) != 10 {
		t.Errorf("tokens.in = %v, want 10", tok["in"])
	}
	if _, bad := tok["input"]; bad {
		t.Error("tokens must use wire name 'in', not 'input'")
	}
}

func TestEncode_OptionalPointersOmitted(t *testing.T) {
	// A Meta with only the required conversationId must omit every nil optional.
	wire, err := Encode(Meta{ConversationID: "c1"}, 0, 0, "X", "ts")
	if err != nil {
		t.Fatal(err)
	}
	_, d := wireFields(t, wire)
	for _, k := range []string{"model", "prevCostUsd", "tokens", "gap"} {
		if _, present := d[k]; present {
			t.Errorf("optional %q should be omitted when unset", k)
		}
	}
	if d["conversationId"] != "c1" {
		t.Errorf("conversationId missing")
	}
}

func TestDecode_ClientMessage(t *testing.T) {
	wire := `{"t":"message","id":"abc","seq":7,"ack":2,"ts":"2026-06-25T00:00:00Z","v":1,"d":{"conversationId":"c1","text":"hello","replyTo":"m9"}}`
	in, err := Decode(wire)
	if err != nil {
		t.Fatal(err)
	}
	if in.T != "message" || in.ID != "abc" || in.Seq != 7 || in.Ack != 2 {
		t.Errorf("envelope meta wrong: %+v", in)
	}
	msg, ok := in.Frame.(ClientMessage)
	if !ok {
		t.Fatalf("frame type = %T, want ClientMessage", in.Frame)
	}
	if msg.ConversationID != "c1" || msg.Text != "hello" || msg.ReplyTo != "m9" {
		t.Errorf("decoded message wrong: %+v", msg)
	}
}

func TestDecode_ConversationRename(t *testing.T) {
	wire := `{"t":"conversation.rename","id":"r1","seq":3,"ack":1,"v":1,"d":{"conversationId":"c1","title":"Holiday plans"}}`
	in, err := Decode(wire)
	if err != nil {
		t.Fatal(err)
	}
	rn, ok := in.Frame.(ConversationRename)
	if !ok {
		t.Fatalf("frame type = %T, want ConversationRename", in.Frame)
	}
	if rn.ConversationID != "c1" || rn.Title != "Holiday plans" || rn.Claim {
		t.Errorf("decoded rename wrong: %+v", rn)
	}
	// claim (#2709) decodes when present.
	in, err = Decode(`{"t":"conversation.rename","id":"r2","seq":4,"ack":1,"v":1,"d":{"conversationId":"c1","title":"x","claim":true}}`)
	if err != nil {
		t.Fatal(err)
	}
	if rn, _ := in.Frame.(ConversationRename); !rn.Claim {
		t.Errorf("claim not decoded: %+v", in.Frame)
	}
}

func TestDecode_PayloadlessFrames(t *testing.T) {
	for _, tc := range []struct {
		wire string
		want any
	}{
		{`{"t":"ping","id":"a"}`, Ping{}},
		{`{"t":"ping","id":"a","d":{}}`, Ping{}},
		{`{"t":"conversation.list","id":"a"}`, ConversationList{}},
	} {
		in, err := Decode(tc.wire)
		if err != nil {
			t.Fatalf("%s: %v", tc.wire, err)
		}
		if in.Frame != tc.want {
			t.Errorf("%s: frame = %#v, want %#v", tc.wire, in.Frame, tc.want)
		}
	}
}

func TestDecode_InteractiveResponse(t *testing.T) {
	wire := `{"t":"interactive.response","id":"r1","d":{"conversationId":"c1","promptId":"p1","data":"allow"}}`
	in, err := Decode(wire)
	if err != nil {
		t.Fatal(err)
	}
	resp, ok := in.Frame.(InteractiveResponse)
	if !ok {
		t.Fatalf("frame type = %T, want InteractiveResponse", in.Frame)
	}
	if resp.PromptID != "p1" || resp.Data != "allow" {
		t.Errorf("decoded response wrong: %+v", resp)
	}
}

func TestDecode_InteractiveProgress(t *testing.T) {
	wire := `{"t":"interactive.progress","id":"r2","d":{"conversationId":"c1","promptId":"p1","index":2,"answer":"qa:1"}}`
	in, err := Decode(wire)
	if err != nil {
		t.Fatal(err)
	}
	p, ok := in.Frame.(InteractiveProgress)
	if !ok {
		t.Fatalf("frame type = %T, want InteractiveProgress", in.Frame)
	}
	if p.PromptID != "p1" || p.Index != 2 || p.Answer != "qa:1" {
		t.Errorf("decoded progress wrong: %+v", p)
	}
}

func TestDecode_ClientHello(t *testing.T) {
	wire := `{"t":"hello","id":"h1","d":{"client":{"app":"foci","os":"android","version":"1.0","deviceId":"dev-9"},"pushToken":"ptok","resume":[{"conversationId":"c1","ack":7}]}}`
	in, err := Decode(wire)
	if err != nil {
		t.Fatal(err)
	}
	hello, ok := in.Frame.(ClientHello)
	if !ok {
		t.Fatalf("frame type = %T, want ClientHello", in.Frame)
	}
	if hello.Client.DeviceID != "dev-9" || hello.PushToken != "ptok" {
		t.Errorf("client/pushToken wrong: %+v", hello)
	}
	if len(hello.Resume) != 1 || hello.Resume[0].ConversationID != "c1" || hello.Resume[0].Ack != 7 {
		t.Errorf("resume points wrong: %+v", hello.Resume)
	}
}

func TestDecode_Command(t *testing.T) {
	in, err := Decode(`{"t":"command","id":"x","d":{"conversationId":"c1","name":"help","args":"foo"}}`)
	if err != nil {
		t.Fatal(err)
	}
	cmd, ok := in.Frame.(Command)
	if !ok {
		t.Fatalf("frame type = %T, want Command", in.Frame)
	}
	if cmd.Name != "help" || cmd.Args != "foo" || cmd.ConversationID != "c1" {
		t.Errorf("command decoded wrong: %+v", cmd)
	}
}

func TestDecode_ConversationOpen(t *testing.T) {
	in, err := Decode(`{"t":"conversation.open","id":"x","d":{"agentId":"ag","sessionKey":"ag/work/1"}}`)
	if err != nil {
		t.Fatal(err)
	}
	co, ok := in.Frame.(ConversationOpen)
	if !ok {
		t.Fatalf("frame type = %T, want ConversationOpen", in.Frame)
	}
	if co.AgentID != "ag" || co.SessionKey != "ag/work/1" {
		t.Errorf("conversation.open decoded wrong: %+v", co)
	}
}

func TestDecode_ConversationOpenSet(t *testing.T) {
	in, err := Decode(`{"t":"conversation.openSet","id":"x","d":{"conversationIds":["c1","c2"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	os, ok := in.Frame.(ConversationOpenSet)
	if !ok {
		t.Fatalf("frame type = %T, want ConversationOpenSet", in.Frame)
	}
	if len(os.ConversationIDs) != 2 || os.ConversationIDs[0] != "c1" || os.ConversationIDs[1] != "c2" {
		t.Errorf("conversation.openSet decoded wrong: %+v", os)
	}
}

// A pre-#1737 client still sends `open` on its resume points. Removing a wire field
// is only safe if the older sender keeps working, and this is the whole of that
// guarantee: encoding/json ignores unknown object keys unless DisallowUnknownFields
// is set, which Decode does not set. Deleting the field's test along with the field
// would have left that resting on a default nobody had checked.
func TestDecode_ClientHelloIgnoresLegacyResumeOpen(t *testing.T) {
	in, err := Decode(`{"t":"hello","id":"x","d":{"resume":[{"conversationId":"c1","ack":3,"open":true},{"conversationId":"c2","ack":1}]}}`)
	if err != nil {
		t.Fatal(err)
	}
	h, ok := in.Frame.(ClientHello)
	if !ok {
		t.Fatalf("frame type = %T, want ClientHello", in.Frame)
	}
	if len(h.Resume) != 2 {
		t.Fatalf("resume points decoded wrong: %+v", h.Resume)
	}
	if h.Resume[0].ConversationID != "c1" || h.Resume[0].Ack != 3 {
		t.Errorf("legacy `open` key disturbed the point it rode on: %+v", h.Resume[0])
	}
	if h.Resume[1].ConversationID != "c2" || h.Resume[1].Ack != 1 {
		t.Errorf("resume[1] decoded wrong: %+v", h.Resume[1])
	}
}

func TestDecode_ClientTypingAndRead(t *testing.T) {
	in, err := Decode(`{"t":"typing","id":"x","d":{"conversationId":"c1","on":true}}`)
	if err != nil {
		t.Fatal(err)
	}
	if ty, ok := in.Frame.(ClientTyping); !ok || !ty.On || ty.ConversationID != "c1" {
		t.Errorf("typing decoded wrong: %#v", in.Frame)
	}

	in, err = Decode(`{"t":"read","id":"x","d":{"conversationId":"c1","messageId":"m9"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if rd, ok := in.Frame.(Read); !ok || rd.MessageID != "m9" || rd.ConversationID != "c1" {
		t.Errorf("read decoded wrong: %#v", in.Frame)
	}
}

func TestDecode_UnknownFrameIsIgnoredNotFatal(t *testing.T) {
	in, err := Decode(`{"t":"future.frame","id":"a","d":{"whatever":1}}`)
	if err != nil {
		t.Fatalf("unknown frame must not error: %v", err)
	}
	if in.Frame != nil {
		t.Errorf("unknown frame must decode to nil Frame, got %#v", in.Frame)
	}
	if in.T != "future.frame" {
		t.Errorf("envelope t lost: %q", in.T)
	}
}

func TestDecode_ToolResult(t *testing.T) {
	cases := []struct {
		name string
		wire string
		want ToolResult
	}{
		{
			"completed",
			`{"t":"tool.result","id":"r","ts":"t","d":{"invocationId":"inv-1","status":"completed","output":{"battery":82}}}`,
			ToolResult{InvocationID: "inv-1", Status: "completed", Output: json.RawMessage(`{"battery":82}`)},
		},
		{
			"pending no output",
			`{"t":"tool.result","id":"r","ts":"t","d":{"invocationId":"inv-1","status":"pending"}}`,
			ToolResult{InvocationID: "inv-1", Status: "pending"},
		},
		{
			"error",
			`{"t":"tool.result","id":"r","ts":"t","d":{"invocationId":"inv-1","status":"error","error":"Tasker not installed"}}`,
			ToolResult{InvocationID: "inv-1", Status: "error", Error: "Tasker not installed"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, err := Decode(tc.wire)
			if err != nil {
				t.Fatalf("Decode: %v", err)
			}
			got, ok := in.Frame.(ToolResult)
			if !ok {
				t.Fatalf("Frame type = %T, want ToolResult", in.Frame)
			}
			if got.InvocationID != tc.want.InvocationID {
				t.Errorf("InvocationID: got %q want %q", got.InvocationID, tc.want.InvocationID)
			}
			if got.Status != tc.want.Status {
				t.Errorf("Status: got %q want %q", got.Status, tc.want.Status)
			}
			if tc.want.Error != "" && got.Error != tc.want.Error {
				t.Errorf("Error: got %q want %q", got.Error, tc.want.Error)
			}
			if tc.want.Output != nil && string(got.Output) != string(tc.want.Output) {
				t.Errorf("Output: got %s want %s", got.Output, tc.want.Output)
			}
		})
	}
}

func TestDecode_MalformedEnvelopeErrors(t *testing.T) {
	if _, err := Decode(`not json`); err == nil {
		t.Error("expected error on malformed envelope")
	}
}

func TestRoundTrip_HelloServer(t *testing.T) {
	h := HelloServer{
		Version: 1,
		Caps:    Caps{Versions: []int{1}, Push: []string{"fcm"}, Features: []string{"voice"}},
		Agents: []AgentInfo{{
			ID: "clutch", Name: "Clutch",
			Conversations: []ConversationInfo{{ID: "conv1", SessionKey: "clutch/c123", Title: "Main", LastSeq: 9, Activity: "thinking", ActivityDetail: "grep", Archived: true}},
		}},
	}
	wire, err := Encode(h, 0, 0, "X", "ts")
	if err != nil {
		t.Fatal(err)
	}
	// Re-decode the payload as the same struct to prove field-name symmetry.
	var env Envelope
	if err := json.Unmarshal([]byte(wire), &env); err != nil {
		t.Fatal(err)
	}
	var back HelloServer
	if err := json.Unmarshal(env.D, &back); err != nil {
		t.Fatal(err)
	}
	if back.Agents[0].Conversations[0].SessionKey != "clutch/c123" {
		t.Errorf("round-trip lost sessionKey: %+v", back)
	}
	if back.Agents[0].Conversations[0].Activity != "thinking" {
		t.Errorf("round-trip lost activity: %+v", back)
	}
	if back.Agents[0].Conversations[0].ActivityDetail != "grep" {
		t.Errorf("round-trip lost activityDetail: %+v", back)
	}
	if !back.Agents[0].Conversations[0].Archived {
		t.Errorf("round-trip lost archived: %+v", back)
	}
	if back.Caps.Push[0] != "fcm" {
		t.Errorf("round-trip lost caps.push: %+v", back.Caps)
	}
}

// TestEncode_AllServerFrames encodes one of every server->app frame and
// asserts its envelope `t` and that it is valid JSON. This pins the complete
// FAP v1 server frame set (including types not yet emitted by the echo slice)
// against the Kotlin client's decoder, which selects a serializer by `t`.
func TestEncode_AllServerFrames(t *testing.T) {
	cost := 0.12
	final := "done"
	frames := []ServerFrame{
		HelloServer{Version: 1, Caps: Caps{Versions: []int{1}, Speech: []SpeechSource{{ID: "groq", Kind: "api"}}}},
		TurnStart{ConversationID: "c", TurnID: "t"},
		PromptSuggestion{ConversationID: "c", Text: "run the tests"},
		TextDelta{ConversationID: "c", TurnID: "t", Text: "x"},
		TextEnd{ConversationID: "c", TurnID: "t", MessageID: "m", FinalText: &final},
		ServerMessage{ConversationID: "c", MessageID: "m", Role: "agent", Text: "hi"},
		Notification{ConversationID: "c", Text: "n", Level: "info"},
		Notification{ConversationID: "c", MessageID: "m", Text: "n", Level: "info", DetailBlobID: "b"},
		Activity{ConversationID: "c", Kind: "tool", Detail: "Bash"},
		Media{ConversationID: "c", MessageID: "m", BlobID: "b", MIME: "image/png"},
		Interactive{ConversationID: "c", PromptID: "p", Text: "ok?", Choices: []Choice{{Label: "Y", Data: "p:0"}}, ExpiresAt: "2026-01-01T00:00:00Z"},
		InteractiveEdit{ConversationID: "c", PromptID: "p", Text: "done"},
		InteractiveRemove{ConversationID: "c", PromptID: "p"},
		WizardStep{ConversationID: "c", WizardID: "w", StepID: "s", Title: "/agents new", Step: Question{Text: "Name?"}},
		WizardEnd{ConversationID: "c", WizardID: "w", Status: WizardDone, Text: "created"},
		Meta{ConversationID: "c", Model: "opus", Gap: "5m", PrevCostUsd: &cost, Tokens: &Tokens{In: 1}},
		ErrorFrame{Code: "boom", Message: "bad"},
		Pong{},
		ToolInvoke{InvocationID: "inv", Tool: "android", Action: "list", Args: json.RawMessage(`{}`)},
		ConversationForeground{ConversationID: "c"},
		PinSync{ConversationID: "c", MessageIDs: []string{"m1", "m2"}},
		PinSync{ConversationID: "c", MessageIDs: []string{"m1"}, Labels: map[string]string{"m1": "L"}},
		PinsAll{Conversations: []PinGroup{{ConversationID: "c", AgentID: "a", Title: "t", Pins: []PinnedMessage{{MessageID: "m", Label: "L", Snippet: "s", SentMs: 1}}}}},
		PinSummary{RequestID: "r", MessageID: "m", Summary: "flight times for Athens"},
		PinSummary{RequestID: "r", MessageID: "m"},
		SubagentSummary{ConversationID: "c", ID: "toolu_1", Summary: "Reading the config loader"},
		MessageInfo{RequestID: "r", ConversationID: "c", MessageID: "m", Note: "not recorded"},
		Sections{RequestID: "r", ConversationID: "c", Sections: []ChatSection{{MessageID: "m", Title: "Setup", StartMs: 1}}},
		ScrollSync{ConversationID: "c", MessageID: "m", Following: false},
		ConvPinSync{ConversationID: "c", Pinned: true},
		CheckboxSync{DocumentID: "b", Lines: []int{1}},
		ReadSnapshot{Items: []ReadSync{{ConversationID: "c", MessageID: "m"}}},
		DraftSnapshot{Items: []DraftSync{{ConversationID: "c", Text: "hi"}}},
		ScrollSnapshot{Items: []ScrollSync{{ConversationID: "c", Following: true}}},
		PinSnapshot{Items: []PinSync{{ConversationID: "c", MessageIDs: []string{"m"}}}},
		ConvPinSnapshot{Items: []ConvPinSync{{ConversationID: "c", Pinned: true}}},
		ViewingSync{ConversationIDs: []string{"c"}},
		ConversationAck{ConversationID: "c"},
		MessageConsumed{ConversationID: "c", MessageID: "m"},
		MessageEdit{ConversationID: "c", MessageID: "m", Text: "t"},
		Reminders{ConversationID: "c", Reminders: []PendingReminder{{ID: 1, Text: "x", DueAtMs: 1, State: "pending"}}},
		AskgwPrompts{Prompts: []AskgwPrompt{{PromptID: "p", Text: "t", Choices: []Choice{{Label: "Yes", Data: "y"}}}}},
		LockScreen{Lock: &LockScreenInfo{ID: "l", Message: "m", StartedAt: 1, Until: 2}},
		ToolCall{ConversationID: "c", ToolCallID: "tc", Name: "exec", State: ToolCallRunning, Mode: "full", Args: `{}`},
		Thinking{ConversationID: "c", ThinkingID: "th", Mode: "preview", Text: "hm"},
		Palette{ID: "00000000000000ab", Commands: []CommandInfo{{Name: "status"}}},
		Commands{ConversationID: "c", Commands: []CommandInfo{}, PaletteID: "00000000000000ab"},
	}
	for _, f := range frames {
		wire, err := Encode(f, 0, 0, "id", "ts")
		if err != nil {
			t.Errorf("%s: encode error: %v", f.Type(), err)
			continue
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(wire), &env); err != nil {
			t.Errorf("%s: invalid JSON: %v", f.Type(), err)
			continue
		}
		if env["t"] != f.Type() {
			t.Errorf("envelope t = %v, want %v", env["t"], f.Type())
		}
	}
}

// TestEncode_RemindersWire pins the Reminders frame's field names, which the
// Kotlin client decodes by name (#2600), and that an empty list encodes as []
// (the "none left" signal), not null.
func TestEncode_RemindersWire(t *testing.T) {
	wire, err := Encode(Reminders{ConversationID: "c", Reminders: []PendingReminder{
		{ID: 7, Text: "check build", DueAtMs: 1761650000000, State: "held"},
	}}, 0, 0, "id", "ts")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"t":"reminders"`, `"conversationId":"c"`, `"id":7`, `"text":"check build"`, `"dueAtMs":1761650000000`, `"state":"held"`} {
		if !strings.Contains(wire, want) {
			t.Errorf("wire %s missing %s", wire, want)
		}
	}
	empty, err := Encode(Reminders{ConversationID: "c", Reminders: []PendingReminder{}}, 0, 0, "id", "ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(empty, `"reminders":[]`) {
		t.Errorf("empty list wire %s, want reminders:[]", empty)
	}
}

// TestEncode_AskgwPromptsWire pins the askgw.prompts field names, which the
// Kotlin client decodes by name (#2707), and that an empty list encodes as []
// (the "none pending, close any dialog" signal), never null.
func TestEncode_AskgwPromptsWire(t *testing.T) {
	wire, err := Encode(AskgwPrompts{Prompts: []AskgwPrompt{
		{PromptID: "askgw-a1-q0", Header: "Sudo", Text: "Run `ls`?", Choices: []Choice{{Label: "Approve", Data: "opt:0"}}},
	}}, 0, 0, "id", "ts")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"t":"askgw.prompts"`, `"promptId":"askgw-a1-q0"`, `"header":"Sudo"`, `"text":"Run ` + "`ls`" + `?"`, `"label":"Approve"`, `"data":"opt:0"`} {
		if !strings.Contains(wire, want) {
			t.Errorf("wire %s missing %s", wire, want)
		}
	}
	if strings.Contains(wire, "noWait") {
		t.Errorf("wire %s carries noWait; absent means the app waits", wire)
	}
	quick, err := Encode(AskgwPrompts{Prompts: []AskgwPrompt{{PromptID: "c", NoWait: true}}}, 0, 0, "id", "ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(quick, `"noWait":true`) {
		t.Errorf("wire %s missing noWait", quick)
	}
	empty, err := Encode(AskgwPrompts{Prompts: []AskgwPrompt{}}, 0, 0, "id", "ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(empty, `"prompts":[]`) {
		t.Errorf("empty list wire %s, want prompts:[]", empty)
	}
}

// TestDecode_AskgwResponse pins the app->server askgw answer's field names (#2707).
func TestDecode_AskgwResponse(t *testing.T) {
	in, err := Decode(`{"t":"askgw.response","id":"i1","d":{"promptId":"askgw-a1-q0","data":"opt:1"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(AskgwResponse)
	if !ok || f.PromptID != "askgw-a1-q0" || f.Data != "opt:1" {
		t.Fatalf("frame = %#v, want AskgwResponse{askgw-a1-q0, opt:1}", in.Frame)
	}
}

// TestEncode_LockScreenWire pins the lockscreen field names, which the Kotlin
// client decodes by name (#3365), and that "no lock" encodes as lock:null.
func TestEncode_LockScreenWire(t *testing.T) {
	wire, err := Encode(LockScreen{Lock: &LockScreenInfo{ID: "L1", Message: "Stand up", StartedAt: 1000, Until: 2000}}, 0, 0, "id", "ts")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"t":"lockscreen"`, `"id":"L1"`, `"message":"Stand up"`, `"startedAt":1000`, `"until":2000`} {
		if !strings.Contains(wire, want) {
			t.Errorf("wire %s missing %s", wire, want)
		}
	}
	none, err := Encode(LockScreen{}, 0, 0, "id", "ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(none, `"lock":null`) {
		t.Errorf("no-lock wire %s, want lock:null", none)
	}
}

// TestDecode_LockScreenEvent pins the app->server lock screen event's field
// names (#3365).
func TestDecode_LockScreenEvent(t *testing.T) {
	in, err := Decode(`{"t":"lockscreen.event","id":"i1","d":{"lockId":"L1","kind":"bypassed"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(LockScreenEvent)
	if !ok || f.LockID != "L1" || f.Kind != LockScreenEventBypassed {
		t.Fatalf("frame = %#v, want LockScreenEvent{L1, bypassed}", in.Frame)
	}
}

func TestNewULID_Format(t *testing.T) {
	id := NewULID()
	if len(id) != 26 {
		t.Fatalf("ULID len = %d, want 26 (%q)", len(id), id)
	}
	const valid = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
	for _, c := range id {
		if !strings.ContainsRune(valid, c) {
			t.Errorf("ULID has non-Crockford char %q in %q", c, id)
		}
	}
	// Two ULIDs must differ (entropy) and sort by time (monotonic prefix).
	if a, b := NewULID(), NewULID(); a == b {
		t.Errorf("two ULIDs collided: %q", a)
	}
}

func TestULIDTime_RoundTrip(t *testing.T) {
	before := time.Now()
	id := NewULID()
	after := time.Now()

	got, ok := ULIDTime(id)
	if !ok {
		t.Fatalf("ULIDTime(%q) rejected a real NewULID() output", id)
	}
	// ULID timestamp resolution is 1ms; got must land within [before, after]
	// truncated/rounded to that resolution.
	if got.Before(before.Truncate(time.Millisecond)) || got.After(after) {
		t.Errorf("ULIDTime(%q) = %v, want within [%v, %v]", id, got, before, after)
	}
}

func TestULIDTime_RejectsMalformed(t *testing.T) {
	cases := []string{
		"",
		"too-short",
		"not-a-ulid-at-all-junk-nam", // 26 chars, but not Crockford
		strings.Repeat("0", 25),      // wrong length
		strings.Repeat("!", 26),      // right length, invalid alphabet throughout
	}
	for _, id := range cases {
		if _, ok := ULIDTime(id); ok {
			t.Errorf("ULIDTime(%q) = ok, want rejected", id)
		}
	}
}

// TestDecode_PinPut proves the app->server half of message-pin sync decodes, so
// the Kotlin encoder's field names are pinned on this side too (#1882).
func TestDecode_PinPut(t *testing.T) {
	in, err := Decode(`{"t":"pin.put","id":"i1","d":{"conversationId":"c1","messageId":"m7","pinned":true}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(PinPut)
	if !ok {
		t.Fatalf("frame = %T, want PinPut", in.Frame)
	}
	if f.ConversationID != "c1" || f.MessageID != "m7" || !f.Pinned {
		t.Errorf("decoded = %+v, want c1/m7/true", f)
	}
}

// An absent "pinned" must decode as false (an unpin), matching the peer's
// default-filling decoder rather than erroring.
func TestDecode_PinPut_DefaultsUnpinned(t *testing.T) {
	in, err := Decode(`{"t":"pin.put","id":"i1","d":{"conversationId":"c1","messageId":"m7"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if f := in.Frame.(PinPut); f.Pinned {
		t.Errorf("absent pinned decoded as %v, want false", f.Pinned)
	}
}

// TestDecode_PinPut_Label pins the label field of a labelled pin (#2670), and
// that an old app's frame (no label) decodes with an empty label.
func TestDecode_PinPut_Label(t *testing.T) {
	in, err := Decode(`{"t":"pin.put","id":"i1","d":{"conversationId":"c1","messageId":"m7","pinned":true,"label":"flight times"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if f := in.Frame.(PinPut); f.Label != "flight times" || !f.Pinned {
		t.Errorf("decoded = %+v, want label %q", f, "flight times")
	}
	in, err = Decode(`{"t":"pin.put","id":"i1","d":{"conversationId":"c1","messageId":"m7","pinned":true}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if f := in.Frame.(PinPut); f.Label != "" {
		t.Errorf("old-app frame label = %q, want empty", f.Label)
	}
}

// TestDecode_PinSummarize pins the app->server half of the pin-label summary
// (#2956): the Kotlin encoder's field names, checked on this side too.
func TestDecode_PinSummarize(t *testing.T) {
	in, err := Decode(`{"t":"pin.summarize","id":"i1","d":{"requestId":"r1","conversationId":"c1","messageId":"m7","text":"hello there"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(PinSummarize)
	if !ok {
		t.Fatalf("frame = %T, want PinSummarize", in.Frame)
	}
	want := PinSummarize{RequestID: "r1", ConversationID: "c1", MessageID: "m7", Text: "hello there"}
	if f != want {
		t.Errorf("decoded = %+v, want %+v", f, want)
	}
}

// TestEncode_PinSummary pins the server->app answer's field names, and that a
// failed summary leaves the summary field off the wire.
func TestEncode_PinSummary(t *testing.T) {
	wire, err := Encode(PinSummary{RequestID: "r1", MessageID: "m7", Summary: "s"}, 0, 0, "", "")
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if !strings.Contains(wire, `"t":"pin.summary"`) || !strings.Contains(wire, `"requestId":"r1"`) ||
		!strings.Contains(wire, `"messageId":"m7"`) || !strings.Contains(wire, `"summary":"s"`) {
		t.Errorf("wire = %s", wire)
	}
	wire, err = Encode(PinSummary{RequestID: "r1", MessageID: "m7"}, 0, 0, "", "")
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if strings.Contains(wire, `"summary"`) {
		t.Errorf("empty summary on the wire: %s", wire)
	}
}

// TestDecode_SubagentSummarize pins the app->server half of the Stop-view
// summaries (#2960): the Kotlin encoder's field names.
func TestDecode_SubagentSummarize(t *testing.T) {
	in, err := Decode(`{"t":"subagent.summarize","id":"i1","d":{"conversationId":"c1","ids":["toolu_a","spawn-b"]}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(SubagentSummarize)
	if !ok {
		t.Fatalf("frame = %T, want SubagentSummarize", in.Frame)
	}
	if f.ConversationID != "c1" || len(f.IDs) != 2 || f.IDs[0] != "toolu_a" || f.IDs[1] != "spawn-b" {
		t.Errorf("decoded = %+v", f)
	}
}

// TestEncode_SubagentSummary pins the server->app answer's field names.
func TestEncode_SubagentSummary(t *testing.T) {
	wire, err := Encode(SubagentSummary{ConversationID: "c1", ID: "toolu_a", Summary: "Reading the parser"}, 0, 0, "", "")
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	for _, want := range []string{`"t":"subagent.summary"`, `"conversationId":"c1"`, `"id":"toolu_a"`, `"summary":"Reading the parser"`} {
		if !strings.Contains(wire, want) {
			t.Errorf("wire = %s, missing %s", wire, want)
		}
	}
}

// TestDecode_MessageInfoGet pins the app->server half of Message info
// (#2992): the Kotlin encoder's field names.
func TestDecode_MessageInfoGet(t *testing.T) {
	in, err := Decode(`{"t":"message.info.get","id":"i1","d":{"requestId":"r1","conversationId":"c1","messageId":"m1"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(MessageInfoGet)
	if !ok {
		t.Fatalf("frame = %T, want MessageInfoGet", in.Frame)
	}
	if f.RequestID != "r1" || f.ConversationID != "c1" || f.MessageID != "m1" {
		t.Errorf("decoded = %+v", f)
	}
}

// TestEncode_MessageInfo pins the server->app answer's field names, which the
// Kotlin decoder mirrors, and that an unrecorded figure is absent, not 0.
func TestEncode_MessageInfo(t *testing.T) {
	calls, cost := int64(3), 0.25
	wire, err := Encode(MessageInfo{
		RequestID: "r1", ConversationID: "c1", MessageID: "m1", SessionKey: "a/c1", ServerSentMs: 5,
		Turn: &MessageTurnInfo{TurnID: "a/c1@1", Messages: 2, Tokens: map[string]int64{"output": 9}, Calls: &calls,
			CostUsd: &cost, UnpricedCalls: 1, WaitMs: &calls, SpawnsRecorded: true,
			Spawns: []MessageSpawnInfo{{SpawnID: "spawn-1", Name: "scout", Mode: "character", SessionKey: "a/c1/b1", StartedMs: 7, InTurnCost: true}}},
		Voice: &MessageVoiceInfo{Provider: "groq", SynthesisMs: 800},
		User:  &MessageUserInfo{DeviceSentMs: 1, ServerReceivedMs: 2, AgentReceivedMs: 3, Delivery: "joined", TurnID: "a/c1@1", DeliveredMs: 4},
	}, 0, 0, "", "")
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	for _, want := range []string{`"t":"message.info"`, `"requestId":"r1"`, `"sessionKey":"a/c1"`, `"serverSentMs":5`,
		`"turnId":"a/c1@1"`, `"messages":2`, `"tokens":{"output":9}`, `"calls":3`, `"costUsd":0.25`, `"unpricedCalls":1`,
		`"spawns":[{"spawnId":"spawn-1","name":"scout","mode":"character","sessionKey":"a/c1/b1","startedMs":7,"inTurnCost":true}]`,
		`"spawnsRecorded":true`, `"waitMs":3`, `"deliveredMs":4`, `"provider":"groq"`, `"synthesisMs":800`,
		`"deviceSentMs":1`, `"serverReceivedMs":2`, `"agentReceivedMs":3`, `"delivery":"joined"`} {
		if !strings.Contains(wire, want) {
			t.Errorf("wire = %s, missing %s", wire, want)
		}
	}
	for _, absent := range []string{`"toolCalls"`, `"generationMs"`, `"contextTokens"`, `"note"`} {
		if strings.Contains(wire, absent) {
			t.Errorf("wire = %s, has unrecorded %s", wire, absent)
		}
	}
}

// TestDecode_PinsList proves the payload-less all-pins request decodes, with
// or without a "d" (#2670).
func TestDecode_PinsList(t *testing.T) {
	for _, w := range []string{`{"t":"pins.list","id":"i1"}`, `{"t":"pins.list","id":"i1","d":{}}`} {
		in, err := Decode(w)
		if err != nil {
			t.Fatalf("decode %s: %v", w, err)
		}
		if _, ok := in.Frame.(PinsList); !ok {
			t.Errorf("decode %s: frame = %T, want PinsList", w, in.Frame)
		}
	}
}

// TestEncode_PinSync_UnlabelledOmitsLabels: an unlabelled set's wire is the
// same bytes an old server sent, so an old app sees nothing new (#2670).
func TestEncode_PinSync_UnlabelledOmitsLabels(t *testing.T) {
	w, err := Encode(PinSync{ConversationID: "c", MessageIDs: []string{"m1"}}, 1, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(w, "labels") {
		t.Errorf("unlabelled PinSync wire carries labels: %s", w)
	}
}

// TestDecode_ScrollPut pins the app->server half of scroll-position sync's
// field names on this side too (#2144).
func TestDecode_ScrollPut(t *testing.T) {
	in, err := Decode(`{"t":"scroll.put","id":"i1","d":{"conversationId":"c1","messageId":"m7","following":false}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(ScrollPut)
	if !ok {
		t.Fatalf("frame = %T, want ScrollPut", in.Frame)
	}
	if f.ConversationID != "c1" || f.MessageID != "m7" || f.Following {
		t.Errorf("decoded = %+v, want c1/m7/false", f)
	}
}

// A following put may omit messageId entirely.
func TestDecode_ScrollPut_FollowingWithoutMessage(t *testing.T) {
	in, err := Decode(`{"t":"scroll.put","id":"i1","d":{"conversationId":"c1","following":true}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if f := in.Frame.(ScrollPut); !f.Following || f.MessageID != "" {
		t.Errorf("decoded = %+v, want following with no message", f)
	}
}

// TestDecode_ConvPinPut proves the app->server half of conversation-pin sync
// decodes, so the Kotlin encoder's field names are pinned on this side too
// (#2313). Not to be confused with TestDecode_PinPut: this is the roster's
// conversation pin, not a message pin.
func TestDecode_ConvPinPut(t *testing.T) {
	in, err := Decode(`{"t":"convpin.put","id":"i1","d":{"conversationId":"c1","pinned":true}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(ConvPinPut)
	if !ok {
		t.Fatalf("frame = %T, want ConvPinPut", in.Frame)
	}
	if f.ConversationID != "c1" || !f.Pinned {
		t.Errorf("decoded = %+v, want c1/true", f)
	}
}

// An absent "pinned" must decode as false (an unpin), matching the peer's
// default-filling decoder rather than erroring.
func TestDecode_ConvPinPut_DefaultsUnpinned(t *testing.T) {
	in, err := Decode(`{"t":"convpin.put","id":"i1","d":{"conversationId":"c1"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if f := in.Frame.(ConvPinPut); f.Pinned {
		t.Errorf("absent pinned decoded as %v, want false", f.Pinned)
	}
}

// TestEncode_ConvPinSync pins the server->app half of conversation-pin sync:
// envelope `t` and the payload keys the Kotlin decoder selects by (#2313).
func TestEncode_ConvPinSync(t *testing.T) {
	wire, err := Encode(ConvPinSync{ConversationID: "c1", Pinned: true}, 0, 0, "X", "ts")
	if err != nil {
		t.Fatal(err)
	}
	env, d := wireFields(t, wire)
	if env["t"] != "convpin.sync" {
		t.Errorf("t = %v, want convpin.sync", env["t"])
	}
	if d["conversationId"] != "c1" || d["pinned"] != true {
		t.Errorf("payload = %v, want conversationId=c1 pinned=true", d)
	}
}

// TestDecode_CheckboxPut pins the app->server half of checkbox-state sync's
// field names on this side too (#1360), so the Kotlin encoder's keys cannot
// drift from the Go decoder's.
func TestDecode_CheckboxPut(t *testing.T) {
	in, err := Decode(`{"t":"checkbox.put","id":"i1","d":{"documentId":"blob-01J","lines":[3,7,12]}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(CheckboxPut)
	if !ok {
		t.Fatalf("frame = %T, want CheckboxPut", in.Frame)
	}
	if f.DocumentID != "blob-01J" || len(f.Lines) != 3 || f.Lines[0] != 3 || f.Lines[1] != 7 || f.Lines[2] != 12 {
		t.Errorf("decoded = %+v, want blob-01J/[3 7 12]", f)
	}
}

// An absent "lines" is a valid clear (nothing checked), not an error — matching
// the peer's default-filling decoder rather than erroring.
func TestDecode_CheckboxPut_AbsentLinesIsClear(t *testing.T) {
	in, err := Decode(`{"t":"checkbox.put","id":"i1","d":{"documentId":"blob-01J"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(CheckboxPut)
	if !ok {
		t.Fatalf("frame = %T, want CheckboxPut", in.Frame)
	}
	if f.DocumentID != "blob-01J" || len(f.Lines) != 0 {
		t.Errorf("decoded = %+v, want blob-01J with no lines (a clear)", f)
	}
}

// A non-integer lines entry (a fraction, a string) fails the decode itself —
// the "line indexes are integers" limit row, enforced at the wire layer where
// []int lives, so the frame is dropped before any handler could store or fan
// it out.
func TestDecode_CheckboxPut_RejectsNonIntegerLines(t *testing.T) {
	for name, wire := range map[string]string{
		"fraction": `{"t":"checkbox.put","id":"i1","d":{"documentId":"blob-01J","lines":[3,1.5]}}`,
		"string":   `{"t":"checkbox.put","id":"i1","d":{"documentId":"blob-01J","lines":["7"]}}`,
	} {
		if _, err := Decode(wire); err == nil {
			t.Errorf("%s: decode = nil error, want a reject (line indexes are integers)", name)
		}
	}
}

// TestEncode_CheckboxSync pins the server->app half of checkbox-state sync:
// envelope `t` and the payload keys the Kotlin decoder selects by (#1360). An
// empty state must encode as "lines":[] (never null), so a clear round-trips
// as an applicable absolute state.
func TestEncode_CheckboxSync(t *testing.T) {
	wire, err := Encode(CheckboxSync{DocumentID: "blob-01J", Lines: []int{3, 7}}, 0, 0, "X", "ts")
	if err != nil {
		t.Fatal(err)
	}
	env, d := wireFields(t, wire)
	if env["t"] != "checkbox.sync" {
		t.Errorf("t = %v, want checkbox.sync", env["t"])
	}
	if d["documentId"] != "blob-01J" {
		t.Errorf("documentId = %v, want blob-01J", d["documentId"])
	}
	lines, ok := d["lines"].([]any)
	if !ok || len(lines) != 2 || lines[0].(float64) != 3 || lines[1].(float64) != 7 {
		t.Errorf("lines = %v, want [3 7]", d["lines"])
	}

	wire, err = Encode(CheckboxSync{DocumentID: "blob-01J", Lines: []int{}}, 0, 0, "X", "ts")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wire, `"lines":[]`) {
		t.Errorf("empty state encoded as %s, want \"lines\":[] (never null)", wire)
	}
}

// TestDecode_ViewingPut pins the app->server viewing report's field name (#2202);
// an absent conversationId is the "viewing nothing" report.
func TestDecode_ViewingPut(t *testing.T) {
	in, err := Decode(`{"t":"viewing.put","id":"i1","d":{"conversationId":"c1"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(ViewingPut)
	if !ok || f.ConversationID != "c1" {
		t.Fatalf("frame = %#v, want ViewingPut{c1}", in.Frame)
	}
	in, err = Decode(`{"t":"viewing.put","id":"i2","d":{}}`)
	if err != nil {
		t.Fatalf("decode empty: %v", err)
	}
	if f := in.Frame.(ViewingPut); f.ConversationID != "" {
		t.Errorf("empty put decoded as %+v, want none", f)
	}
}

// TestDecode_VoiceModePut pins the app->server persistent voice-mode report's
// field name (#3047); an absent list is the "no chat in voice mode" report.
func TestDecode_VoiceModePut(t *testing.T) {
	in, err := Decode(`{"t":"voicemode.put","id":"i1","d":{"conversationIds":["c1","c2"]}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(VoiceModePut)
	if !ok || len(f.ConversationIDs) != 2 || f.ConversationIDs[0] != "c1" || f.ConversationIDs[1] != "c2" {
		t.Fatalf("frame = %#v, want VoiceModePut{[c1 c2]}", in.Frame)
	}
	in, err = Decode(`{"t":"voicemode.put","id":"i2","d":{}}`)
	if err != nil {
		t.Fatalf("decode empty: %v", err)
	}
	if f := in.Frame.(VoiceModePut); len(f.ConversationIDs) != 0 {
		t.Errorf("empty put decoded as %+v, want none", f)
	}
}

// TestDecode_DisplayPut pins the app->server per-device display report's
// field names (#3478); an absent value is off (the server normalises it).
func TestDecode_DisplayPut(t *testing.T) {
	in, err := Decode(`{"t":"display.put","id":"i1","d":{"toolCalls":"preview","thinking":"full"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(DisplayPut)
	if !ok || f.ToolCalls != DisplayPreview || f.Thinking != DisplayFull {
		t.Fatalf("frame = %#v, want DisplayPut{preview full}", in.Frame)
	}
	in, err = Decode(`{"t":"display.put","id":"i2","d":{}}`)
	if err != nil {
		t.Fatalf("decode empty: %v", err)
	}
	if f := in.Frame.(DisplayPut); f != (DisplayPut{}) {
		t.Errorf("empty put decoded as %+v", f)
	}
	// The separate spawn choice (#3509).
	in, err = Decode(`{"t":"display.put","id":"i3","d":{"spawnToolCalls":"full","spawnThinking":"off"}}`)
	if err != nil {
		t.Fatalf("decode spawn choice: %v", err)
	}
	if f := in.Frame.(DisplayPut); f != (DisplayPut{SpawnToolCalls: DisplayFull, SpawnThinking: DisplayOff}) {
		t.Errorf("spawn choice decoded as %+v", f)
	}
}

// TestSpawnContent_Wire pins the fields that tag a content frame as a spawn's
// (#3509), and that the chat's own frames carry neither.
func TestSpawnContent_Wire(t *testing.T) {
	for _, tc := range []struct{ spawn, chat ServerFrame }{
		{ToolCall{GroupKey: "spawn-1", RunIndex: 1}, ToolCall{}},
		{Thinking{GroupKey: "spawn-1", RunIndex: 1}, Thinking{}},
	} {
		w, err := Encode(tc.spawn, 3, 0, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(w, `"groupKey":"spawn-1","runIndex":1`) {
			t.Errorf("wire %s lacks the spawn", w)
		}
		if w, _ = Encode(tc.chat, 3, 0, "", ""); strings.Contains(w, "groupKey") || strings.Contains(w, "runIndex") {
			t.Errorf("chat wire %s names a spawn", w)
		}
	}
}

// TestThinking_Wire pins the thinking frame's field names (#3478) and that the
// server-internal audience and the empty optionals are omitted.
func TestThinking_Wire(t *testing.T) {
	w, err := Encode(Thinking{ConversationID: "c", ThinkingID: "th", Mode: DisplayFull, Text: "abc", TextTruncated: true, TextBytes: 9}, 3, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"t":"thinking"`, `"conversationId":"c"`, `"thinkingId":"th"`, `"mode":"full"`, `"text":"abc"`, `"textTruncated":true`, `"textBytes":9`} {
		if !strings.Contains(w, want) {
			t.Errorf("wire %s lacks %s", w, want)
		}
	}
	w, _ = Encode(Thinking{ConversationID: "c", ThinkingID: "th", Mode: DisplayPreview}, 4, 0, "", "")
	for _, absent := range []string{"audience", "textTruncated", "textBytes", `"text"`} {
		if strings.Contains(w, absent) {
			t.Errorf("wire %s carries %s", w, absent)
		}
	}
}

// TestToolCall_RoundTrip pins the tool.call wire (#999): field names the
// client decodes by, omitted-when-empty optionals, and an encode→decode round
// trip of both halves of a call.
func TestToolCall_RoundTrip(t *testing.T) {
	frames := []ToolCall{
		{ConversationID: "c", ToolCallID: "tc1", Name: "exec", State: ToolCallRunning, Mode: "preview",
			Args: `{"command":"ls €"}`, ArgsTruncated: true, ArgsBytes: 9000},
		{ConversationID: "c", ToolCallID: "tc1", Name: "exec", State: ToolCallDone, Mode: "preview",
			Result: "out", ResultTruncated: true, ResultBytes: 20000, IsError: true},
	}
	for _, f := range frames {
		wire, err := Encode(f, 7, 0, "id", "ts")
		if err != nil {
			t.Fatal(err)
		}
		env, d := wireFields(t, wire)
		if env["t"] != "tool.call" || env["seq"] != float64(7) {
			t.Fatalf("envelope = %v", env)
		}
		for _, k := range []string{"conversationId", "toolCallId", "name", "state", "mode"} {
			if _, ok := d[k]; !ok {
				t.Errorf("%s frame missing %q: %s", f.State, k, wire)
			}
		}
		var e Envelope
		if err := json.Unmarshal([]byte(wire), &e); err != nil {
			t.Fatal(err)
		}
		var back ToolCall
		if err := json.Unmarshal(e.D, &back); err != nil {
			t.Fatal(err)
		}
		if back != f {
			t.Errorf("round trip: got %+v, want %+v", back, f)
		}
	}
	// A start carries no result keys, a completion no args keys.
	start, _ := Encode(ToolCall{ConversationID: "c", ToolCallID: "x", Name: "n", State: ToolCallRunning, Mode: "full"}, 1, 0, "", "")
	for _, k := range []string{`"result"`, `"isError"`, `"argsTruncated"`, `"resultBytes"`} {
		if strings.Contains(start, k) {
			t.Errorf("start frame carries %s: %s", k, start)
		}
	}
}

// preToolCallClientDecode models the client decoder as it stood before #999
// (foci-client FapCodec.decodeServer + InboundFrameDispatcher.conversationIdOf):
// an unknown `t` decodes to an UnknownServerFrame, never an error, and its
// conversationId is read from the raw payload so the frame still advances the
// resume mark. Returns (known, conversationId, err).
func preToolCallClientDecode(wire string, known map[string]bool) (bool, string, error) {
	var env Envelope
	if err := json.Unmarshal([]byte(wire), &env); err != nil {
		return false, "", err
	}
	var p map[string]json.RawMessage
	if err := json.Unmarshal(env.D, &p); err != nil {
		return false, "", err
	}
	var conv string
	_ = json.Unmarshal(p["conversationId"], &conv)
	return known[env.T], conv, nil
}

// A decoder that does not know tool.call ignores it without error: the
// server's own (app→server) decoder returns no frame and no error, and a
// pre-#999 client decoder sees an unknown type that still carries its
// conversationId (so it cannot pin that client's resume mark).
func TestToolCall_UnknownToOldDecoders(t *testing.T) {
	wire, err := Encode(ToolCall{ConversationID: "c9", ToolCallID: "x", Name: "n", State: ToolCallRunning, Mode: "full"}, 3, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	in, err := Decode(wire)
	if err != nil || in.Frame != nil || in.T != TypeToolCall {
		t.Fatalf("Decode(tool.call) = %+v, %v; want ignored (nil frame, no error)", in, err)
	}
	preKnown := map[string]bool{TypeMessage: true, TypeActivity: true, TypeConversationAck: true}
	known, conv, err := preToolCallClientDecode(wire, preKnown)
	if err != nil || known || conv != "c9" {
		t.Fatalf("old client decode = known %v conv %q err %v; want unknown, conv c9, no error", known, conv, err)
	}
}

// A shell chit is a notification with one optional key; shell.cancel decodes to
// its value type, as every client frame must for the hub's type switch (#2812).
func TestShellCommandFrames(t *testing.T) {
	code := 0
	wire, err := Encode(Notification{ConversationID: "c", MessageID: "m", Text: "$ ls", Shell: &ShellCommand{RunID: "r", State: "exited", Command: "ls", ExitCode: &code}}, 1, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"t":"notification"`, `"shell":{`, `"exitCode":0`} {
		if !strings.Contains(wire, want) {
			t.Errorf("wire %s lacks %s", wire, want)
		}
	}
	plain, err := Encode(Notification{ConversationID: "c", Text: "x"}, 1, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(plain, "shell") {
		t.Errorf("a plain notification carries the key: %s", plain)
	}
	in, err := Decode(`{"t":"shell.cancel","id":"e","seq":1,"v":` + strconv.Itoa(ProtocolVersion) + `,"d":{"conversationId":"c","runId":"r"}}`)
	if err != nil {
		t.Fatal(err)
	}
	f, ok := in.Frame.(ShellCancel)
	if !ok || f.ConversationID != "c" || f.RunID != "r" {
		t.Errorf("frame = %#v", in.Frame)
	}
}

// TestDecode_SectionsGet pins the app->server half of the chat sections pair
// (#2993): the Kotlin encoder's field names.
func TestDecode_SectionsGet(t *testing.T) {
	in, err := Decode(`{"t":"sections.get","id":"i1","d":{"requestId":"r1","conversationId":"c1"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	f, ok := in.Frame.(SectionsGet)
	if !ok {
		t.Fatalf("frame = %T, want SectionsGet", in.Frame)
	}
	if f.RequestID != "r1" || f.ConversationID != "c1" {
		t.Errorf("decoded = %+v", f)
	}
}

// TestEncode_Sections pins the server->app answer's field names, which the
// Kotlin decoder mirrors, and that no sections encode as [] (never null).
func TestEncode_Sections(t *testing.T) {
	wire, err := Encode(Sections{RequestID: "r1", ConversationID: "c1",
		Sections: []ChatSection{{MessageID: "m1", Title: "Wiring the hub", StartMs: 5}}}, 0, 0, "", "")
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	for _, want := range []string{`"t":"sections"`, `"requestId":"r1"`, `"conversationId":"c1"`,
		`"sections":[{"messageId":"m1","title":"Wiring the hub","startMs":5}]`} {
		if !strings.Contains(wire, want) {
			t.Errorf("wire = %s, missing %s", wire, want)
		}
	}
	wire, err = Encode(Sections{RequestID: "r2", ConversationID: "c1", Sections: []ChatSection{}}, 0, 0, "", "")
	if err != nil {
		t.Fatalf("encode empty: %v", err)
	}
	if !strings.Contains(wire, `"sections":[]`) {
		t.Errorf("empty wire = %s, want sections:[]", wire)
	}
}

// TestEncode_CommandAliases pins the #3370 wire form: a command's aliases go
// out as "aliases", and a command with none omits the key (an older app and a
// byte-identical palette for unaliased commands).
func TestEncode_CommandAliases(t *testing.T) {
	wire, err := Encode(Commands{ConversationID: "c1", Commands: []CommandInfo{
		{Name: "reset", Aliases: []string{"clear"}},
		{Name: "status"},
	}}, 0, 0, "X", "2026-06-25T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	_, d := wireFields(t, wire)
	cmds := d["commands"].([]any)
	reset := cmds[0].(map[string]any)
	if a, ok := reset["aliases"].([]any); !ok || len(a) != 1 || a[0] != "clear" {
		t.Errorf("reset aliases = %v, want [clear]", reset["aliases"])
	}
	if _, ok := cmds[1].(map[string]any)["aliases"]; ok {
		t.Errorf("status carries aliases key: %v", cmds[1])
	}
}

// TestEncode_PaletteRefsWire pins the #3403 wire form the Kotlin client
// decodes by name: a palette definition carries "id" and "commands"; a
// pointer Commands frame carries "paletteId" and an empty (not null)
// "commands"; a legacy Commands frame carries no "paletteId" key.
func TestEncode_PaletteRefsWire(t *testing.T) {
	wire, err := Encode(Palette{ID: "p1", Commands: []CommandInfo{{Name: "status"}}}, 0, 0, "X", "2026-06-25T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	env, d := wireFields(t, wire)
	if env["t"] != TypePalette || d["id"] != "p1" {
		t.Errorf("palette wire = %s", wire)
	}
	if cmds, ok := d["commands"].([]any); !ok || len(cmds) != 1 {
		t.Errorf("palette commands = %v", d["commands"])
	}

	wire, err = Encode(Commands{ConversationID: "c1", Commands: []CommandInfo{}, PaletteID: "p1"}, 0, 0, "X", "2026-06-25T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wire, `"paletteId":"p1"`) || !strings.Contains(wire, `"commands":[]`) {
		t.Errorf("pointer wire = %s, want paletteId and commands:[]", wire)
	}

	wire, err = Encode(Commands{ConversationID: "c1", Commands: []CommandInfo{{Name: "status"}}}, 0, 0, "X", "2026-06-25T00:00:00Z")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(wire, "paletteId") {
		t.Errorf("legacy wire carries paletteId: %s", wire)
	}
}

// TestUsageAccountFrames pins both halves of the Usage dialog's question which
// login a conversation is on: the field names the Kotlin codec uses.
func TestUsageAccountFrames(t *testing.T) {
	in, err := Decode(`{"t":"usage.account.get","id":"i1","d":{"requestId":"r1","conversationId":"c1"}}`)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if f, ok := in.Frame.(UsageAccountGet); !ok || f.RequestID != "r1" || f.ConversationID != "c1" {
		t.Errorf("decoded = %#v", in.Frame)
	}
	got, err := json.Marshal(UsageAccount{RequestID: "r1", ConversationID: "c1", AccountID: "/a"})
	if want := `{"requestId":"r1","conversationId":"c1","accountId":"/a"}`; err != nil || string(got) != want {
		t.Errorf("wire = %s (%v), want %s", got, err, want)
	}
}
