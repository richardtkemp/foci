package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"foci/internal/config"
	"foci/internal/fap"
	"foci/internal/platform"
	"foci/internal/tools"

	"github.com/gorilla/websocket"
)

func callPhone(h *Hub, action string) <-chan sendOutcome {
	out := make(chan sendOutcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		res, err := h.InvokeTool(ctx, "ag", tools.ClientDeviceTool, action, json.RawMessage(`{"number":"secret"}`))
		out <- sendOutcome{res, err}
	}()
	return out
}

func mustGetAnswer(t *testing.T, out <-chan sendOutcome) {
	t.Helper()
	if o := <-out; o.err != nil || string(o.res.Output) != `{"fetched":true}` {
		t.Errorf("outcome %+v, want the phone's answer", o)
	}
}

// With the app closed a push wakes the phone, and the call returns the phone's
// answer. The push names neither the action nor its data, and does not take the
// place of the wake of a held klwp_image.
func TestPhoneWake_AppClosed(t *testing.T) {
	h, rec := klwpHub(t)
	out := callPhone(h, "location")
	rec.waitFor(t, "tok-phone", 1)
	push := rec.pushes()[0]
	if len(push.Data) != 1 || push.Data["type"] != pushTypeKlwpImage {
		t.Errorf("push data %v, want only the type the app knows", push.Data)
	}
	if push.Android["priority"] != "high" || push.Android["collapse_key"] == pushTypeKlwpImage {
		t.Errorf("push android %v, want high priority and its own collapse key", push.Android)
	}
	if ttl, _ := time.ParseDuration(push.Android["ttl"].(string)); ttl <= 0 || ttl > phoneWakeWait {
		t.Errorf("push ttl %v, want no longer than the call waits", push.Android["ttl"])
	}
	inv, _ := nextInvoke(t, phoneConnects(t, h))
	if inv.Tool != "client" || inv.Action != "location" {
		t.Errorf("invoke %+v", inv)
	}
	answer(h, inv, "")
	mustGetAnswer(t, out)
}

// A phone that connects after the call failed has nothing to run.
func TestPhoneWake_TooLateRunsNothing(t *testing.T) {
	h, rec := klwpHub(t)
	h.phoneWaits.wakeWait = 50 * time.Millisecond
	o := <-callPhone(h, "call")
	if !errors.Is(o.err, tools.ErrPhoneNotReached) {
		t.Fatalf("err = %v, want ErrPhoneNotReached", o.err)
	}
	if len(rec.pushes()) != 1 {
		t.Errorf("%d pushes, want 1", len(rec.pushes()))
	}
	noInvoke(t, phoneConnects(t, h))
}

// A caller that goes away while the phone is being woken leaves nothing behind.
func TestPhoneWake_CallerGone(t *testing.T) {
	h, rec := klwpHub(t)
	ctx, cancel := context.WithCancel(context.Background())
	out := make(chan error, 1)
	go func() {
		_, err := h.InvokeTool(ctx, "ag", tools.ClientDeviceTool, "ring_phone", nil)
		out <- err
	}()
	rec.waitFor(t, "tok-phone", 1)
	cancel()
	if err := <-out; !errors.Is(err, tools.ErrPhoneNotReached) {
		t.Errorf("err = %v, want ErrPhoneNotReached", err)
	}
	noInvoke(t, phoneConnects(t, h))
}

// No push, and today's error, for an action that needs the app on screen or has
// its own push route, and for an app that cannot be woken this way.
func TestPhoneWake_NoPush(t *testing.T) {
	h, rec := klwpHub(t)
	for _, action := range []string{"set_timer", "open_url", "set_alarm"} {
		if o := <-callPhone(h, action); !errors.Is(o.err, ErrNoConnectedDevice) {
			t.Errorf("%s: err = %v, want ErrNoConnectedDevice", action, o.err)
		}
	}
	h.tokens.hello("phone", "tok-phone", []string{featureAlarmPush}, time.Now())
	if o := <-callPhone(h, "location"); !errors.Is(o.err, ErrNoConnectedDevice) {
		t.Errorf("old app: err = %v, want ErrNoConnectedDevice", o.err)
	}
	if n := len(rec.pushes()); n != 0 {
		t.Errorf("%d pushes, want none", n)
	}
}

func TestPhoneWake_PushRefused(t *testing.T) {
	h, _ := klwpHub(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
	defer srv.Close()
	h.pusher.baseURL = srv.URL
	if o := <-callPhone(h, "health"); !errors.Is(o.err, tools.ErrPhoneNotReached) || !strings.Contains(o.err.Error(), "push") {
		t.Errorf("err = %v, want it to name the push", o.err)
	}
	noInvoke(t, phoneConnects(t, h))
}

// dialPhone connects a real websocket as the phone and says hello. The phone
// answers pings only while the test reads from the socket.
func dialPhone(t *testing.T, h *Hub, url, token string) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.DefaultDialer.Dial(url, http.Header{
		"Authorization":          {"Bearer " + token},
		"Sec-WebSocket-Protocol": {fap.Subprotocol},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	before := h.clientForDevice("phone")
	hello := `{"t":"hello","id":"x","d":{"client":{"os":"Android 17","deviceId":"phone"},"pushToken":"tok-phone","features":["tool:client","klwpImagePush"]}}`
	if err := conn.WriteMessage(websocket.TextMessage, []byte(hello)); err != nil {
		t.Fatal(err)
	}
	mustBecome(t, "the phone's hello", func() bool { c := h.clientForDevice("phone"); return c != nil && c != before })
	return conn
}

// invokesOn reads the phone's socket and returns the tool.invokes that arrive.
func invokesOn(conn *websocket.Conn) <-chan fap.ToolInvoke {
	out := make(chan fap.ToolInvoke, 8)
	go func() {
		defer close(out)
		for {
			_, data, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var env struct {
				T string         `json:"t"`
				D fap.ToolInvoke `json:"d"`
			}
			if json.Unmarshal(data, &env) == nil && env.T == fap.TypeToolInvoke {
				out <- env.D
			}
		}
	}()
	return out
}

func phoneServer(t *testing.T) (h *Hub, rec *pushRecorder, url, token string) {
	t.Helper()
	h, rec = klwpHub(t)
	h.deps = platform.ProviderDeps{Config: &config.Config{}}
	token = h.devices.pair("phone", "").Token
	setActiveHub(h)
	t.Cleanup(func() { setActiveHub(nil) })
	mux := http.NewServeMux()
	mux.HandleFunc("/app/ws", WSHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return h, rec, "ws" + strings.TrimPrefix(srv.URL, "http") + "/app/ws", token
}

// A connected phone that answers the ping gets the call at once, with no push.
func TestPhoneWake_LiveSocketNeedsNoPush(t *testing.T) {
	h, rec, url, token := phoneServer(t)
	h.phoneWaits.pingWait = 10 * time.Second // a loaded machine must not reach the push
	invokes := invokesOn(dialPhone(t, h, url, token))
	out := callPhone(h, "contact_lookup")
	answer(h, <-invokes, "")
	mustGetAnswer(t, out)
	if n := len(rec.pushes()); n != 0 {
		t.Errorf("%d pushes, want none", n)
	}
}

// A socket that is dead but still counts as connected does not swallow the call:
// the phone is woken, the call goes over its new socket, and nothing was sent on
// the old one, where it could arrive after the call has ended.
func TestPhoneWake_DeadSocketStillConnected(t *testing.T) {
	h, rec, url, token := phoneServer(t)
	h.phoneWaits.pingWait = 50 * time.Millisecond
	dead := dialPhone(t, h, url, token) // nobody reads it, so it answers no ping
	out := callPhone(h, "call")
	rec.waitFor(t, "tok-phone", 1)
	invokes := invokesOn(dialPhone(t, h, url, token))
	inv := <-invokes
	answer(h, inv, "")
	mustGetAnswer(t, out)
	for late := range invokesOn(dead) {
		t.Errorf("the dead socket was sent %+v", late)
	}
}

// The phone answers late, after the push: its old socket is good after all.
func TestPhoneWake_SlowPong(t *testing.T) {
	h, rec, url, token := phoneServer(t)
	h.phoneWaits.pingWait = 50 * time.Millisecond
	conn := dialPhone(t, h, url, token)
	out := callPhone(h, "clipboard")
	rec.waitFor(t, "tok-phone", 1)
	answer(h, <-invokesOn(conn), "")
	mustGetAnswer(t, out)
}
