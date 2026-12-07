package app

import (
	"context"
	"fmt"
	"testing"

	"foci/internal/command"
	"foci/internal/fap"
	"foci/internal/platform"
)

// refsHub builds a hub whose agent "ag" has a palette of "ping" (always) and
// "only" (visible only in the session *onlyKey names; an empty key means no
// session sees it). It binds n conversations c0..c(n-1) and one socket c,
// not yet attached.
func refsHub(t *testing.T, n int, onlyKey *string) (*Hub, []*convBinding, *wsClient) {
	t.Helper()
	h := newTestHub()
	h.deps = platform.ProviderDeps{SessionIndex: newTestIndex(t)}
	reg := command.NewRegistry()
	reg.Register(&command.Command{Name: "ping", Execute: noopCmd})
	reg.Register(&command.Command{
		Name:    "only",
		Execute: noopCmd,
		Visible: func(_ context.Context, req command.Request, _ command.CommandContext) bool {
			return *onlyKey != "" && req.SessionKey == *onlyKey
		},
	})
	h.agents["ag"] = &appConn{hub: h, agentID: "ag", commands: reg}
	h.agentOrder = append(h.agentOrder, "ag")
	c := fakeClientFor(h)
	h.clients[c] = struct{}{}
	var bs []*convBinding
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("c%d", i)
		b := withIdent(&convBinding{convID: id, chatID: int64(100 + i), seen: map[string]struct{}{}}, "ag", "ag/"+id)
		h.convs[id] = b
		bs = append(bs, b)
	}
	return h, bs, c
}

func noopCmd(_ context.Context, _ command.Request, _ command.CommandContext) (command.Response, error) {
	return command.Response{}, nil
}

// sendHello sends a ClientHello on c, with the paletteRefs feature when refs.
// Each socket reports its own device id: two sockets of one device evict
// each other.
func sendHello(h *Hub, c *wsClient, refs bool) {
	feats, dev := "", "legacy"
	if refs {
		feats, dev = `,"features":["`+featurePaletteRefs+`"]`, "refs"
	}
	h.dispatchInbound(c, []byte(`{"t":"hello","id":"x","d":{"client":{"deviceId":"`+dev+`"}`+feats+`}}`))
}

// attachAll attaches c to every binding, as a hello's resume does.
func attachAll(bs []*convBinding, c *wsClient) {
	for _, b := range bs {
		b.attach(c)
	}
}

type paletteFrames struct {
	palettes  []map[string]any // palette frames
	commands  []map[string]any // commands frames
	hello     map[string]any   // the last hello frame
	paletteBy map[string]bool  // palette ids defined
}

func drainPalettes(t *testing.T, c *wsClient) paletteFrames {
	t.Helper()
	out := paletteFrames{paletteBy: map[string]bool{}}
	for _, f := range drain(t, c) {
		switch f.t {
		case fap.TypePalette:
			out.palettes = append(out.palettes, f.d)
			out.paletteBy[f.d["id"].(string)] = true
		case fap.TypeCommands:
			out.commands = append(out.commands, f.d)
		case fap.TypeHello:
			out.hello = f.d
		}
	}
	return out
}

// rosterPointers returns the agent's default paletteId and each
// conversation's own paletteId from a hello frame.
func rosterPointers(t *testing.T, hello map[string]any) (string, map[string]string) {
	t.Helper()
	if hello == nil {
		t.Fatal("no hello frame")
	}
	a := hello["agents"].([]any)[0].(map[string]any)
	def, _ := a["paletteId"].(string)
	convs := map[string]string{}
	for _, ci := range a["conversations"].([]any) {
		m := ci.(map[string]any)
		p, _ := m["paletteId"].(string)
		convs[m["id"].(string)] = p
	}
	return def, convs
}

func commandNames(cmds any) map[string]bool {
	m := map[string]bool{}
	list, _ := cmds.([]any)
	for _, x := range list {
		m[x.(map[string]any)["name"].(string)] = true
	}
	return m
}

// TestHelloPaletteRefs_OneDefinitionForSharedPalette is the #3403 core: a
// hello with N conversations that share one palette sends that palette once,
// not once per conversation. Before #3403 every attached conversation got its
// own full Commands frame (1,446 on the work Mac), which stalled the socket.
func TestHelloPaletteRefs_OneDefinitionForSharedPalette(t *testing.T) {
	const n = 20
	none := ""
	h, bs, c := refsHub(t, n, &none)
	attachAll(bs, c)
	sendHello(h, c, true)

	got := drainPalettes(t, c)
	if len(got.palettes) != 1 {
		t.Errorf("hello sent %d palette definitions for %d conversations sharing one palette, want 1", len(got.palettes), n)
	}
	if len(got.commands) != 0 {
		t.Errorf("hello sent %d per-conversation commands frames to a paletteRefs client, want 0", len(got.commands))
	}
	def, convs := rosterPointers(t, got.hello)
	if def == "" || !got.paletteBy[def] {
		t.Errorf("agent default paletteId = %q, defined = %v", def, got.paletteBy)
	}
	if len(convs) != n {
		t.Errorf("roster lists %d conversations, want %d", len(convs), n)
	}
	for id, p := range convs {
		if p != "" {
			t.Errorf("conversation %s carries paletteId %q though it has the agent's default", id, p)
		}
	}
}

// TestHelloPaletteRefs_DifferentConversationGetsPointer: a conversation whose
// palette differs from its agent's default carries a pointer in the roster,
// and its palette is defined too.
func TestHelloPaletteRefs_DifferentConversationGetsPointer(t *testing.T) {
	only := "ag/c3"
	h, bs, c := refsHub(t, 5, &only)
	attachAll(bs, c)
	sendHello(h, c, true)

	got := drainPalettes(t, c)
	if len(got.palettes) != 2 {
		t.Errorf("sent %d palette definitions, want 2 (default + the one differing conversation)", len(got.palettes))
	}
	def, convs := rosterPointers(t, got.hello)
	p := convs["c3"]
	if p == "" || p == def || !got.paletteBy[p] {
		t.Errorf("c3 paletteId = %q (default %q, defined %v), want its own defined palette", p, def, got.paletteBy)
	}
	for id, q := range convs {
		if id != "c3" && q != "" {
			t.Errorf("conversation %s carries paletteId %q, want none", id, q)
		}
	}
	for _, f := range got.palettes {
		has := commandNames(f["commands"])["only"]
		if (f["id"] == p) != has {
			t.Errorf("palette %v: has /only = %t, want it only in c3's palette", f["id"], has)
		}
	}
	if len(got.commands) != 0 {
		t.Errorf("sent %d commands frames, want 0", len(got.commands))
	}
}

// TestHelloLegacyClient_KeepsPerConversationPalettes: a client without the
// paletteRefs feature still gets a full Commands frame per conversation and
// never a palette frame (an older app shows "update needed" for an unknown
// frame type).
func TestHelloLegacyClient_KeepsPerConversationPalettes(t *testing.T) {
	const n = 4
	none := ""
	h, bs, c := refsHub(t, n, &none)
	attachAll(bs, c)
	sendHello(h, c, false)

	got := drainPalettes(t, c)
	if len(got.palettes) != 0 {
		t.Errorf("legacy client got %d palette frames, want 0", len(got.palettes))
	}
	perConv := map[string]bool{}
	for _, f := range got.commands {
		if _, ok := f["paletteId"]; ok {
			t.Errorf("legacy client got a pointer frame: %v", f)
		}
		if !commandNames(f["commands"])["ping"] {
			t.Errorf("legacy commands frame lacks the palette: %v", f)
		}
		perConv[f["conversationId"].(string)] = true
	}
	if len(perConv) != n {
		t.Errorf("legacy client got palettes for %d conversations, want %d", len(perConv), n)
	}
}

// TestPaletteChange_ReachesEveryClient: a live palette change reaches a
// paletteRefs client (definition once, then a pointer per conversation) and a
// legacy client (the full list) attached to the same conversations.
func TestPaletteChange_ReachesEveryClient(t *testing.T) {
	none := ""
	h, bs, refs := refsHub(t, 2, &none)
	legacy := fakeClientFor(h)
	h.clients[legacy] = struct{}{}
	attachAll(bs, refs)
	attachAll(bs, legacy)
	sendHello(h, refs, true)
	sendHello(h, legacy, false)
	// Seed the broadcast change detection, then clear the sockets.
	for _, b := range bs {
		h.pushCommands(b)
	}
	drainPalettes(t, refs)
	drainPalettes(t, legacy)

	h.agents["ag"].commands.Register(&command.Command{Name: "pong", Execute: noopCmd})
	for _, b := range bs {
		h.pushCommands(b)
	}

	r := drainPalettes(t, refs)
	if len(r.palettes) != 1 {
		t.Errorf("refs client got %d definitions for one new palette, want 1", len(r.palettes))
	}
	if len(r.commands) != 2 {
		t.Fatalf("refs client got %d pointer frames, want 2", len(r.commands))
	}
	for _, f := range r.commands {
		p, _ := f["paletteId"].(string)
		if p == "" || !r.paletteBy[p] {
			t.Errorf("pointer %v does not name the defined palette %v", f, r.paletteBy)
		}
	}
	if len(r.palettes) > 0 && !commandNames(r.palettes[0]["commands"])["pong"] {
		t.Errorf("new definition lacks the new command: %v", r.palettes[0])
	}

	l := drainPalettes(t, legacy)
	if len(l.palettes) != 0 || len(l.commands) != 2 {
		t.Fatalf("legacy client got %d palettes, %d commands; want 0, 2", len(l.palettes), len(l.commands))
	}
	for _, f := range l.commands {
		if !commandNames(f["commands"])["pong"] {
			t.Errorf("legacy frame lacks the new command: %v", f)
		}
	}
}

// TestCatchUp_PalettePointerForChangeAfterRoster: a palette that changed
// between the hello's roster build and the attach reaches the socket as a
// pointer in the catch-up; unchanged conversations get nothing.
func TestCatchUp_PalettePointerForChangeAfterRoster(t *testing.T) {
	only := ""
	h, bs, c := refsHub(t, 3, &only)
	c.features = featureSet([]string{featurePaletteRefs})
	roster := h.pushRoster(c)
	drainPalettes(t, c)

	// c1's palette changes after the roster: its session now sees "only".
	only = "ag/c1"
	h.pushCommands(bs[1]) // nobody attached yet: reaches no socket
	attachAll(bs, c)
	h.catchUpTransient(c, roster)

	got := drainPalettes(t, c)
	if len(got.commands) != 1 || got.commands[0]["conversationId"] != "c1" {
		t.Fatalf("catch-up sent commands %v, want one pointer for c1", got.commands)
	}
	p, _ := got.commands[0]["paletteId"].(string)
	if p == "" || !got.paletteBy[p] {
		t.Errorf("catch-up pointer %q not defined (defined %v)", p, got.paletteBy)
	}
}

// TestPushHelloAll_DefinesPalettesOncePerSocket: a roster broadcast defines
// each palette on a paletteRefs socket once; a second broadcast re-sends no
// definition the socket already holds.
func TestPushHelloAll_DefinesPalettesOncePerSocket(t *testing.T) {
	none := ""
	h, bs, c := refsHub(t, 3, &none)
	c.features = featureSet([]string{featurePaletteRefs})
	attachAll(bs, c)

	h.pushHelloAll()
	if got := drainPalettes(t, c); len(got.palettes) != 1 || got.hello == nil {
		t.Fatalf("first broadcast: %d definitions, hello %v; want 1 and a hello", len(got.palettes), got.hello != nil)
	}
	h.pushHelloAll()
	if got := drainPalettes(t, c); len(got.palettes) != 0 {
		t.Errorf("second broadcast re-sent %d definitions, want 0", len(got.palettes))
	}
}
