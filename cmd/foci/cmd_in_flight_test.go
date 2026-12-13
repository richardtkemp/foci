package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// inFlightServer answers GET /in-flight with body and records the query.
func inFlightServer(t *testing.T, body string, gotQuery *string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/in-flight" {
			t.Errorf("path = %q, want /in-flight", r.URL.Path)
		}
		*gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return s
}

// TestStatusInFlight_ExitCodes proves foci status --in-flight (#3331)
// succeeds when nothing is in flight and asks for exit 3 when something is,
// covers every agent unless -a names one (FOCI_AGENT is not read), and leaves
// out the caller's own turn and background commands unless --include-self.
func TestStatusInFlight_ExitCodes(t *testing.T) {
	t.Setenv("FOCI_AGENT", "envagent")
	t.Setenv("FOCI_SESSION_KEY", "a/me")
	var q string

	idle := inFlightServer(t, `{"agents":["a","b"],"in_flight":[]}`, &q)
	if err := cmdStatus(idle.URL, []string{"--in-flight"}); err != nil {
		t.Fatalf("idle: err = %v, want nil", err)
	}
	if q != "" {
		t.Errorf("idle query = %q, want none (all agents; FOCI_AGENT not read)", q)
	}

	busy := inFlightServer(t, `{"agents":["a"],"in_flight":[{"agent":"a","session":"a/c1","kind":"turn","detail":"user"}]}`, &q)
	err := cmdStatus(busy.URL, []string{"--in-flight", "-a", "a"})
	if code, ok := exitCodeOf(err); !ok || code != exitInFlightBusy {
		t.Fatalf("busy: err = %v, want exit %d", err, exitInFlightBusy)
	}
	if q != "agent=a" {
		t.Errorf("busy query = %q, want agent=a", q)
	}

	// Only the caller's own turn and command: idle, unless --include-self.
	self := inFlightServer(t, `{"agents":["a"],"in_flight":[`+
		`{"agent":"a","session":"a/me","kind":"turn"},`+
		`{"agent":"a","session":"a/me","kind":"bg_command","detail":"until foci status --in-flight"}]}`, &q)
	if err := cmdStatus(self.URL, []string{"--in-flight"}); err != nil {
		t.Errorf("own work only: err = %v, want nil", err)
	}
	if code, ok := exitCodeOf(cmdStatus(self.URL, []string{"--in-flight", "--include-self"})); !ok || code != exitInFlightBusy {
		t.Errorf("--include-self: want exit %d", exitInFlightBusy)
	}

	// A failed request is an ordinary error (exit 1), not "busy".
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `unknown agent: "zz"`, http.StatusBadRequest)
	}))
	defer bad.Close()
	err = cmdStatus(bad.URL, []string{"--in-flight", "-a", "zz"})
	if _, ok := exitCodeOf(err); ok || err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Errorf("bad request: err = %v, want a plain HTTP 400 error", err)
	}

	if err := cmdStatus(idle.URL, []string{"--in-flight", "--bogus"}); err == nil || !strings.Contains(err.Error(), "--bogus") {
		t.Errorf("unknown flag: err = %v, want it named", err)
	}
}

// TestDropOwnSession keeps the caller's subagents and spawns: they die on a
// deploy and are not the check itself.
func TestDropOwnSession(t *testing.T) {
	items := []inFlightItem{
		{Session: "a/me", Kind: "turn"},
		{Session: "a/me", Kind: "bg_command"},
		{Session: "a/me", Kind: "subagent"},
		{Session: "a/me", Kind: "spawn"},
		{Session: "a/other", Kind: "turn"},
	}
	kept, dropped := dropOwnSession(items, "a/me")
	if dropped != 2 || len(kept) != 3 {
		t.Fatalf("kept %v dropped %d, want 3 kept, 2 dropped", kept, dropped)
	}
	if kept, dropped := dropOwnSession(items, ""); dropped != 0 || len(kept) != len(items) {
		t.Errorf("no self: kept %d dropped %d, want all kept", len(kept), dropped)
	}
}

// TestRenderInFlight shows one line per item with its age, or one idle line.
func TestRenderInFlight(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	var b bytes.Buffer
	renderInFlight(&b, []string{"a", "b"}, []inFlightItem{}, now)
	if got := b.String(); got != "idle: nothing in flight (agents: a, b)\n" {
		t.Errorf("idle = %q", got)
	}
	b.Reset()
	renderInFlight(&b, []string{"a"}, []inFlightItem{
		{Agent: "a", Session: "a/c1", Kind: "turn", Detail: "user tool=Bash", Started: now.Add(-90 * time.Second), Counted: true},
		{Agent: "a", Session: "a/c1", Kind: "autonomous_run", Counted: true},
	}, now)
	got := b.String()
	for _, want := range []string{"in flight: 2 (agents: a)", "a/c1", "turn", "1m30s", "user tool=Bash", "autonomous_run"} {
		if !strings.Contains(got, want) {
			t.Errorf("render %q lacks %q", got, want)
		}
	}
}

// TestStatusInFlight_Keepalive proves a keepalive turn is listed but does not
// make the gate busy (Dick 2026-12-11: "You don't have to wait on account of
// a keepalive"), unless --include-keepalive; other work beside it still does.
func TestStatusInFlight_Keepalive(t *testing.T) {
	t.Setenv("FOCI_SESSION_KEY", "")
	var q string
	ka := inFlightServer(t, `{"agents":["cam"],"in_flight":[`+
		`{"agent":"cam","session":"cam/b1","kind":"turn","detail":"keepalive","trigger":"keepalive"}]}`, &q)
	if err := cmdStatus(ka.URL, []string{"--in-flight"}); err != nil {
		t.Errorf("keepalive only: err = %v, want nil (not counted)", err)
	}
	if code, ok := exitCodeOf(cmdStatus(ka.URL, []string{"--in-flight", "--include-keepalive"})); !ok || code != exitInFlightBusy {
		t.Errorf("--include-keepalive: want exit %d", exitInFlightBusy)
	}

	// A keepalive fork's background command, or a user turn, still counts.
	mixed := inFlightServer(t, `{"agents":["cam"],"in_flight":[`+
		`{"agent":"cam","session":"cam/b1","kind":"turn","trigger":"keepalive"},`+
		`{"agent":"cam","session":"cam/b1","kind":"bg_command","detail":"sleep 600"}]}`, &q)
	if code, ok := exitCodeOf(cmdStatus(mixed.URL, []string{"--in-flight"})); !ok || code != exitInFlightBusy {
		t.Errorf("keepalive + bg_command: want exit %d", exitInFlightBusy)
	}
}

// TestMarkCountedAndRender: only a keepalive TURN is uncounted, and the
// report marks it and reads idle when nothing else is in flight.
func TestMarkCountedAndRender(t *testing.T) {
	items := []inFlightItem{
		{Agent: "cam", Session: "cam/b1", Kind: "turn", Detail: "keepalive", Trigger: "keepalive"},
		{Agent: "cam", Session: "cam/c1", Kind: "turn", Detail: "user", Trigger: "user"},
		{Agent: "cam", Session: "cam/b1", Kind: "spawn", Trigger: "keepalive"}, // not a turn: counted
	}
	if busy := markCounted(items, false); busy != 2 || items[0].Counted || !items[1].Counted || !items[2].Counted {
		t.Errorf("markCounted(false) busy=%d items=%+v, want 2 with only the keepalive turn uncounted", busy, items)
	}
	if busy := markCounted(items, true); busy != 3 {
		t.Errorf("markCounted(true) busy=%d, want 3", busy)
	}

	only := []inFlightItem{items[0]}
	markCounted(only, false)
	var b bytes.Buffer
	renderInFlight(&b, []string{"cam"}, only, time.Now())
	got := b.String()
	for _, want := range []string{"idle: nothing counted in flight (agents: cam)", "keepalive (not counted"} {
		if !strings.Contains(got, want) {
			t.Errorf("render %q lacks %q", got, want)
		}
	}
}
