package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/fap"
	"foci/internal/tools"
)

// klwpHub is a hub whose pushes are recorded, and one phone that said hello with
// the klwp_image push feature and then lost its socket.
func klwpHub(t *testing.T) (*Hub, *pushRecorder) {
	t.Helper()
	h := newTestHub()
	h.blobs = newBlobStore(t.TempDir())
	h.images = loadHeldImages("", h.blobs, nil)
	h.images.retryWait = time.Millisecond
	p, rec := newRecordingPusher(t, h.tokens)
	h.pusher = p
	h.tokens.hello("phone", "tok-phone", []string{featureKlwpImagePush}, time.Now())
	return h, rec
}

func phoneConnects(t *testing.T, h *Hub) *wsClient {
	t.Helper()
	c := fakeClientFor(h)
	h.addClient(c)
	h.dispatchInbound(c, []byte(`{"t":"hello","id":"x","d":{"client":{"os":"Android 17","deviceId":"phone"},"pushToken":"tok-phone","features":["tool:client","klwpImagePush"]}}`))
	return c
}

// nextInvoke returns the next tool.invoke on c, or fails.
func nextInvoke(t *testing.T, c *wsClient) (inv fap.ToolInvoke, args map[string]string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case wire := <-c.send:
			var env struct {
				T string          `json:"t"`
				D json.RawMessage `json:"d"`
			}
			if err := json.Unmarshal(wire, &env); err != nil {
				t.Fatal(err)
			}
			if env.T != fap.TypeToolInvoke {
				continue
			}
			if err := json.Unmarshal(env.D, &inv); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(inv.Args, &args); err != nil {
				t.Fatal(err)
			}
			return inv, args
		case <-deadline:
			t.Fatal("the phone got no tool.invoke")
		}
	}
}

func noInvoke(t *testing.T, c *wsClient) {
	t.Helper()
	deadline := time.After(100 * time.Millisecond)
	for {
		select {
		case wire := <-c.send:
			if strings.Contains(string(wire), `"`+fap.TypeToolInvoke+`"`) {
				t.Fatalf("unexpected tool.invoke: %s", wire)
			}
		case <-deadline:
			return
		}
	}
}

func answer(h *Hub, inv fap.ToolInvoke, phoneError string) {
	res := fap.ToolResult{InvocationID: inv.InvocationID, Status: fap.ToolStatusCompleted, Output: json.RawMessage(`{"fetched":true}`)}
	if phoneError != "" {
		res = fap.ToolResult{InvocationID: inv.InvocationID, Status: fap.ToolStatusError, Error: phoneError}
	}
	h.deliverToolResult(res)
}

type sendOutcome struct {
	res fap.ToolResult
	err error
}

func sendImageAsync(h *Hub, budget time.Duration, variable, content string) <-chan sendOutcome {
	out := make(chan sendOutcome, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		res, err := h.SendKlwpImage(ctx, "ag", variable, strings.NewReader(content), "image/png")
		out <- sendOutcome{res, err}
	}()
	return out
}

// mustWait sends an image nobody answers for and checks that it is waiting.
func mustWait(t *testing.T, h *Hub, variable, content string) time.Time {
	t.Helper()
	o := <-sendImageAsync(h, 50*time.Millisecond, variable, content)
	var w *tools.KlwpImageWaiting
	if !errors.As(o.err, &w) {
		t.Fatalf("outcome %+v, want waiting", o)
	}
	return w.Until
}

func mustBecome(t *testing.T, what string, cond func() bool) {
	t.Helper()
	if !eventually(3*time.Second, cond) {
		t.Fatal("never: " + what)
	}
}

func blobCount(h *Hub) int {
	h.blobs.mu.Lock()
	defer h.blobs.mu.Unlock()
	return len(h.blobs.blobs)
}

// With no live socket a push wakes the phone, and the same call returns the
// phone's answer once it has reconnected. The push says nothing about the image.
func TestKlwpImage_NoSocketWakesThePhone(t *testing.T) {
	h, rec := klwpHub(t)
	out := sendImageAsync(h, 5*time.Second, "daypage", "private")
	rec.waitFor(t, "tok-phone", 1)
	push := rec.pushes()[0]
	if len(push.Data) != 1 || push.Data["type"] != pushTypeKlwpImage {
		t.Errorf("push data %v, want only its type", push.Data)
	}
	if push.Android["priority"] != "high" || push.Android["ttl"] == nil {
		t.Errorf("push android %v, want high priority and a ttl", push.Android)
	}

	inv, args := nextInvoke(t, phoneConnects(t, h))
	if inv.Tool != "client" || inv.Action != "klwp_image" || len(args) != 2 || args["variable"] != "daypage" {
		t.Errorf("invoke %+v %v", inv, args)
	}
	if meta, ok := h.blobs.get(args["blob"]); !ok {
		t.Error("the image is not there for the phone to fetch")
	} else if b, _ := os.ReadFile(meta.path); string(b) != "private" || meta.mime != "image/png" {
		t.Errorf("blob %q %s", b, meta.mime)
	}
	select {
	case o := <-out:
		t.Fatalf("returned %+v before the phone answered", o)
	case <-time.After(30 * time.Millisecond):
	}
	answer(h, inv, "")
	if o := <-out; o.err != nil || string(o.res.Output) != `{"fetched":true}` {
		t.Errorf("outcome %+v, want the phone's answer", o)
	}
	if blobCount(h) != 0 {
		t.Error("the image is still on the server")
	}
}

// A connected phone needs no push.
func TestKlwpImage_LiveSocket(t *testing.T) {
	h, rec := klwpHub(t)
	c := phoneConnects(t, h)
	out := sendImageAsync(h, 5*time.Second, "daypage", "x")
	inv, _ := nextInvoke(t, c)
	answer(h, inv, "klwp_image is switched off in the foci app on this phone")
	if o := <-out; o.err != nil || !strings.Contains(o.res.Error, "switched off") {
		t.Errorf("outcome %+v, want the phone's refusal", o)
	}
	if blobCount(h) != 0 || len(rec.pushes()) != 0 {
		t.Errorf("%d blobs, %d pushes; want none", blobCount(h), len(rec.pushes()))
	}
}

// Out of time, the image waits, and goes out with the phone's next hello.
func TestKlwpImage_WaitsForTheNextHello(t *testing.T) {
	h, _ := klwpHub(t)
	until := mustWait(t, h, "daypage", "x")
	if left := time.Until(until); left > blobTTL || left < blobTTL-time.Minute {
		t.Errorf("limit in %s, want the blob TTL", left)
	}
	c := phoneConnects(t, h)
	inv, _ := nextInvoke(t, c)
	answer(h, inv, "")
	mustBecome(t, "the image left the server", func() bool { return blobCount(h) == 0 })
	noInvoke(t, phoneConnects(t, h))
}

// Past its limit a waiting image is dropped, not delivered.
func TestKlwpImage_ExpiresAtItsLimit(t *testing.T) {
	h, _ := klwpHub(t)
	mustWait(t, h, "daypage", "x")
	h.blobs.ttl = 0
	noInvoke(t, phoneConnects(t, h))
	if blobCount(h) != 0 {
		t.Error("the expired image is still on the server")
	}
}

// Only the newest image of a variable waits; other variables keep theirs.
func TestKlwpImage_NewestWins(t *testing.T) {
	h, _ := klwpHub(t)
	first := sendImageAsync(h, 5*time.Second, "daypage", "old")
	mustBecome(t, "the first is held", func() bool { return len(h.images.held("phone")) == 1 })
	mustWait(t, h, "daypage", "new")
	if o := <-first; !errors.Is(o.err, tools.ErrKlwpImageReplaced) {
		t.Errorf("first call: %+v, want replaced", o)
	}
	mustWait(t, h, "other", "third")
	c := phoneConnects(t, h)
	got := map[string]string{}
	for range 2 {
		_, args := nextInvoke(t, c)
		meta, ok := h.blobs.get(args["blob"])
		if !ok {
			t.Fatal("no blob for a waiting image")
		}
		b, _ := os.ReadFile(meta.path)
		got[args["variable"]] = string(b)
	}
	noInvoke(t, c)
	if got["daypage"] != "new" || got["other"] != "third" {
		t.Errorf("delivered %v", got)
	}
}

// A socket that dies before the answer: the phone is woken again, and its next
// socket is given the same image. The call still gets the answer.
func TestKlwpImage_SocketLostBeforeTheAnswer(t *testing.T) {
	h, rec := klwpHub(t)
	c := phoneConnects(t, h)
	out := sendImageAsync(h, 5*time.Second, "daypage", "x")
	_, first := nextInvoke(t, c)
	c.close()
	rec.waitFor(t, "tok-phone", 1)
	inv, second := nextInvoke(t, phoneConnects(t, h))
	if first["blob"] != second["blob"] {
		t.Errorf("blob %s, then %s", first["blob"], second["blob"])
	}
	answer(h, inv, "")
	if o := <-out; o.err != nil || o.res.Status != fap.ToolStatusCompleted {
		t.Errorf("outcome %+v", o)
	}
}

// After the call, a failed download is tried again, a bounded number of times;
// any other refusal ends the wait.
func TestKlwpImage_AfterTheCall(t *testing.T) {
	const fetchFailed = tools.KlwpFetchFailedPrefix + " from the server (timeout)"
	h, _ := klwpHub(t)
	mustWait(t, h, "daypage", "x")
	c := phoneConnects(t, h)
	for range heldImageTries {
		inv, _ := nextInvoke(t, c)
		answer(h, inv, fetchFailed)
	}
	noInvoke(t, c)
	c.close()
	inv, _ := nextInvoke(t, phoneConnects(t, h)) // still held: the phone's own hello brings it
	answer(h, inv, "klwp_image is switched off in the foci app on this phone")
	mustBecome(t, "the refused image left the server", func() bool { return blobCount(h) == 0 })
}

// During the call a failed download is the call's error, as with any refusal.
func TestKlwpImage_FetchFailureDuringTheCall(t *testing.T) {
	h, _ := klwpHub(t)
	c := phoneConnects(t, h)
	out := sendImageAsync(h, 5*time.Second, "daypage", "x")
	inv, _ := nextInvoke(t, c)
	answer(h, inv, tools.KlwpFetchFailedPrefix+" from the server (timeout)")
	if o := <-out; o.res.Status != fap.ToolStatusError {
		t.Errorf("outcome %+v, want the error", o)
	}
	noInvoke(t, c)
}

// No phone that handles the push: the no-phone errors, and nothing is held or
// pushed. A phone whose app predates the action is such a phone.
func TestKlwpImage_NoPhoneToWake(t *testing.T) {
	h, rec := klwpHub(t)
	h.tokens.hello("phone", "tok-phone", []string{featureAlarmPush, featureToolPrefix + "client"}, time.Now())
	if o := <-sendImageAsync(h, time.Second, "daypage", "x"); !errors.Is(o.err, ErrNoConnectedDevice) {
		t.Errorf("old app: %+v, want ErrNoConnectedDevice", o)
	}
	helloClient(t, h, "mac", "Mac OS X 15.5")
	if o := <-sendImageAsync(h, time.Second, "daypage", "x"); !errors.Is(o.err, ErrNoLiveDevice) || errors.Is(o.err, ErrNoConnectedDevice) {
		t.Errorf("desktop only: %+v, want ErrNoLiveDevice", o)
	}
	if blobCount(h) != 0 || len(rec.pushes()) != 0 {
		t.Errorf("%d blobs, %d pushes; want none", blobCount(h), len(rec.pushes()))
	}
}

// A push that FCM refuses is an error, and the image already waiting stays.
func TestKlwpImage_PushRefused(t *testing.T) {
	h, _ := klwpHub(t)
	mustWait(t, h, "daypage", "x")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadRequest) }))
	t.Cleanup(srv.Close)
	h.pusher.baseURL = srv.URL
	o := <-sendImageAsync(h, time.Second, "daypage", "y")
	if o.err == nil || !strings.Contains(o.err.Error(), "push to the phone failed") {
		t.Errorf("outcome %+v, want the push error", o)
	}
	if n := len(h.images.held("phone")); n != 1 || blobCount(h) != 1 {
		t.Errorf("%d held, %d blobs; want the first image", n, blobCount(h))
	}
}

// A waiting image and the phone's push feature survive a gateway restart; an
// unpaired phone's image does not, nor one whose file is gone.
func TestKlwpImage_SurvivesARestart(t *testing.T) {
	h, _ := klwpHub(t)
	dir := t.TempDir()
	h.images.path = filepath.Join(dir, defaultHeldImagesFile)
	h.tokens.path = filepath.Join(dir, defaultPushTokensFile)
	h.tokens.hello("phone", "tok-phone", []string{featureKlwpImagePush}, time.Now())
	mustWait(t, h, "daypage", "x")
	if fi, err := os.Stat(h.images.path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("saved list: %v %v", fi, err)
	}

	h2 := newTestHub()
	h2.tokens = loadPushTokens(h.tokens.path, nil)
	h2.blobs = newBlobStore(h.blobs.dir)
	if n := len(loadHeldImages(h.images.path, h2.blobs, func(string) bool { return false }).items); n != 0 {
		t.Errorf("%d images held for an unpaired phone", n)
	}
	if n := len(loadHeldImages(h.images.path, newBlobStore(t.TempDir()), func(string) bool { return true }).items); n != 0 {
		t.Errorf("%d images held without their file", n)
	}
	h2.images = loadHeldImages(h.images.path, h2.blobs, func(string) bool { return true })
	p, rec := newRecordingPusher(t, h2.tokens)
	h2.pusher = p
	for _, it := range h2.images.held("") { // as newHub does
		h2.wakeForImage(it)
	}
	rec.waitFor(t, "tok-phone", 1)
	inv, args := nextInvoke(t, phoneConnects(t, h2))
	if args["variable"] != "daypage" {
		t.Errorf("args %v", args)
	}
	answer(h2, inv, "")
	mustBecome(t, "the image left the server", func() bool { return blobCount(h2) == 0 })
	// The list is saved after the image's file is removed.
	mustBecome(t, "the saved list is empty", func() bool {
		b, _ := os.ReadFile(h.images.path)
		return string(b) == "[]"
	})
}

// Revoking the phone drops what waits for it.
func TestKlwpImage_RevokedPhone(t *testing.T) {
	h, _ := klwpHub(t)
	mustWait(t, h, "daypage", "x")
	h.images.forget("phone")
	if blobCount(h) != 0 || len(h.images.held("")) != 0 {
		t.Error("an image still waits for the revoked phone")
	}
}

// The waiting image is served to a paired device only.
func TestKlwpImage_BlobNeedsADeviceToken(t *testing.T) {
	h, devTok := secHub(t)
	h.pusher, _ = newRecordingPusher(t, h.tokens)
	h.tokens.hello("phone-1", "tok", []string{featureKlwpImagePush}, time.Now())
	mustWait(t, h, "daypage", "private")
	id := h.images.held("phone-1")[0].BlobID
	get := func(auth string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeBlobGet(w, secReq(http.MethodGet, "/app/blob/"+id, "", auth))
		return w
	}
	if w := get(""); w.Code != http.StatusUnauthorized || strings.Contains(w.Body.String(), "private") {
		t.Errorf("no token: code %d body %q, want 401", w.Code, w.Body)
	}
	if w := get("Bearer " + devTok); w.Code != http.StatusOK || w.Body.String() != "private" {
		t.Errorf("paired device: code %d body %q", w.Code, w.Body)
	}
}
