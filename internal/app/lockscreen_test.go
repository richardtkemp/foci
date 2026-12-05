package app

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"foci/internal/fap"
)

// lockClient is a live socket whose hello advertised the lock screen feature.
func lockClient(h *Hub, device string) *wsClient {
	c := deviceClient(h, device)
	c.features = featureSet([]string{featureLockScreen})
	return c
}

// lockFrames returns, for each lockscreen frame queued for c, the lock's id
// ("" for "no lock") and its message.
func lockFrames(t *testing.T, c *wsClient) [][2]string {
	t.Helper()
	var out [][2]string
	for _, f := range drain(t, c) {
		if f.t != fap.TypeLockScreen {
			continue
		}
		raw, present := f.d["lock"]
		if !present {
			t.Fatalf("lockscreen frame without a lock field: %v", f.d)
		}
		if raw == nil {
			out = append(out, [2]string{"", ""})
			continue
		}
		l := raw.(map[string]any)
		out = append(out, [2]string{l["id"].(string), l["message"].(string)})
	}
	return out
}

// eventKinds lists the hub's events oldest first as "kind lock device".
func eventKinds(h *Hub) []string {
	evs := h.lockScreenStatus(LockScreenMaxEvents).Events
	out := []string{}
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		s := e.Kind + " " + e.LockID
		if e.Device != "" {
			s += " " + e.Device
		}
		out = append(out, s)
	}
	return out
}

func stopLockTimer(t *testing.T, h *Hub) {
	t.Cleanup(func() { h.lockScreen.stop() })
}

// A start reaches every capable device with its message and end time, is not
// sent to a client without the feature, and the caller's answer names the
// devices that can show it.
func TestLockScreenStart_BroadcastsToCapableDevicesOnly(t *testing.T) {
	h := newTestHub()
	stopLockTimer(t, h)
	mac, phone := lockClient(h, "mac"), lockClient(h, "phone")
	old := deviceClient(h, "old")

	res, err := h.startLockScreen("Stand up", 20*time.Minute, "polaris")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*wsClient{"mac": mac, "phone": phone} {
		if got := lockFrames(t, c); !reflect.DeepEqual(got, [][2]string{{res.Lock.ID, "Stand up"}}) {
			t.Errorf("%s frames = %v, want one lock %s", name, got, res.Lock.ID)
		}
	}
	if got := drain(t, old); len(got) != 0 {
		t.Errorf("incapable client got %v, want nothing", got)
	}
	if !reflect.DeepEqual(res.Devices, []string{"mac", "phone"}) {
		t.Errorf("devices = %v, want [mac phone]", res.Devices)
	}
	if d := res.Lock.Until.Sub(res.Lock.StartedAt); d != 20*time.Minute {
		t.Errorf("until - started = %s, want 20m", d)
	}
	st := h.lockScreenStatus(0)
	if st.Lock == nil || st.Lock.ID != res.Lock.ID || st.Lock.Message != "Stand up" {
		t.Fatalf("status lock = %+v, want %s", st.Lock, res.Lock.ID)
	}
	if len(st.Events) != 1 || st.Events[0].Kind != LockScreenStarted || !strings.Contains(st.Events[0].Detail, "polaris") {
		t.Errorf("events = %+v, want one started naming polaris", st.Events)
	}
}

// Bad input is refused before anything is shown.
func TestLockScreenStart_Validates(t *testing.T) {
	h := newTestHub()
	phone := lockClient(h, "phone")
	for _, tc := range []struct {
		msg string
		d   time.Duration
	}{
		{"", time.Minute},
		{"   ", time.Minute},
		{"x", 0},
		{"x", -time.Second},
		{"x", LockScreenMaxDuration + time.Second},
		{strings.Repeat("é", LockScreenMaxMessageRunes+1), time.Minute},
	} {
		if _, err := h.startLockScreen(tc.msg, tc.d, ""); err == nil {
			t.Errorf("start(%d runes, %s) = nil error, want refusal", len([]rune(tc.msg)), tc.d)
		}
	}
	if got := drain(t, phone); len(got) != 0 {
		t.Errorf("refused starts sent %v", got)
	}
	if _, err := h.startLockScreen(strings.Repeat("é", LockScreenMaxMessageRunes), time.Minute, ""); err != nil {
		t.Errorf("message at the limit refused: %v", err)
	}
	h.lockScreen.stop()
}

// A second start replaces the first (the plain behaviour while unruled):
// devices get the new lock and the log says which one replaced which.
func TestLockScreenStart_ReplacesRunningLock(t *testing.T) {
	h := newTestHub()
	stopLockTimer(t, h)
	phone := lockClient(h, "phone")
	a, _ := h.startLockScreen("one", time.Hour, "")
	b, err := h.startLockScreen("two", time.Hour, "")
	if err != nil {
		t.Fatal(err)
	}
	if b.Replaced != a.Lock.ID {
		t.Errorf("replaced = %q, want %q", b.Replaced, a.Lock.ID)
	}
	if got := lockFrames(t, phone); !reflect.DeepEqual(got, [][2]string{{a.Lock.ID, "one"}, {b.Lock.ID, "two"}}) {
		t.Errorf("frames = %v", got)
	}
	want := []string{"started " + a.Lock.ID, "replaced " + a.Lock.ID, "started " + b.Lock.ID}
	if got := eventKinds(h); !reflect.DeepEqual(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

// Cancel ends the lock on every device; with none running it does nothing.
func TestLockScreenCancel(t *testing.T) {
	h := newTestHub()
	stopLockTimer(t, h)
	phone := lockClient(h, "phone")
	if id := h.cancelLockScreen("x"); id != "" {
		t.Fatalf("cancel with none running = %q, want empty", id)
	}
	if got := drain(t, phone); len(got) != 0 {
		t.Fatalf("cancel with none running sent %v", got)
	}
	a, _ := h.startLockScreen("one", time.Hour, "")
	drain(t, phone)
	if id := h.cancelLockScreen("polaris"); id != a.Lock.ID {
		t.Fatalf("cancel = %q, want %q", id, a.Lock.ID)
	}
	if got := lockFrames(t, phone); !reflect.DeepEqual(got, [][2]string{{"", ""}}) {
		t.Errorf("frames after cancel = %v, want one no-lock", got)
	}
	if st := h.lockScreenStatus(0); st.Lock != nil {
		t.Errorf("status lock after cancel = %+v, want nil", st.Lock)
	}
	if got := eventKinds(h); !reflect.DeepEqual(got, []string{"started " + a.Lock.ID, "cancelled " + a.Lock.ID}) {
		t.Errorf("events = %v", got)
	}
}

// The end timer fires at the lock's end: devices are told there is no lock
// and the log records "ended".
func TestLockScreen_EndsAtItsTime(t *testing.T) {
	h := newTestHub()
	stopLockTimer(t, h)
	phone := lockClient(h, "phone")
	a, _ := h.startLockScreen("one", time.Hour, "")
	drain(t, phone)
	// Move the clock past the end and re-arm: the timer fires at once.
	base := time.Now()
	lockScreenNow = func() time.Time { return base.Add(2 * time.Hour) }
	t.Cleanup(func() { lockScreenNow = time.Now })
	h.lockScreen.mu.Lock()
	cur := h.lockScreen.cur
	h.lockScreen.setLocked(h, cur)
	h.lockScreen.mu.Unlock()

	deadline := time.Now().Add(10 * time.Second)
	for {
		h.lockScreen.mu.Lock()
		done := h.lockScreen.cur == nil
		h.lockScreen.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lock did not end within 10s of its end time")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := lockFrames(t, phone); !reflect.DeepEqual(got, [][2]string{{"", ""}}) {
		t.Errorf("frames after end = %v, want one no-lock", got)
	}
	if got := eventKinds(h); !reflect.DeepEqual(got, []string{"started " + a.Lock.ID, "ended " + a.Lock.ID}) {
		t.Errorf("events = %v", got)
	}
}

// A timer left from a replaced lock must not end its successor.
func TestLockScreen_StaleTimerDoesNothing(t *testing.T) {
	h := newTestHub()
	stopLockTimer(t, h)
	a, _ := h.startLockScreen("one", time.Hour, "")
	b, _ := h.startLockScreen("two", time.Hour, "")
	h.expireLockScreen(a.Lock.ID)
	if st := h.lockScreenStatus(0); st.Lock == nil || st.Lock.ID != b.Lock.ID {
		t.Fatalf("lock after a stale expiry = %+v, want %s", st.Lock, b.Lock.ID)
	}
}

// A device that connects mid-lock is sent it after its hello; with none
// running it is told so (a screen held from before an offline end drops).
func TestLockScreenPush_OnHello(t *testing.T) {
	h := newTestHub()
	stopLockTimer(t, h)
	late := lockClient(h, "late")
	h.pushLockScreen(late)
	if got := lockFrames(t, late); !reflect.DeepEqual(got, [][2]string{{"", ""}}) {
		t.Errorf("push with none = %v, want one no-lock", got)
	}
	a, _ := h.startLockScreen("one", time.Hour, "")
	drain(t, late)
	h.pushLockScreen(late)
	if got := lockFrames(t, late); !reflect.DeepEqual(got, [][2]string{{a.Lock.ID, "one"}}) {
		t.Errorf("push mid-lock = %v", got)
	}
	old := deviceClient(h, "old")
	h.pushLockScreen(old)
	if got := drain(t, old); len(got) != 0 {
		t.Errorf("incapable client got %v", got)
	}
}

// A device's "shown" is recorded once per lock however often it shows it;
// "bypassed" is recorded with the device; an event for another lock or of
// an unknown kind is dropped. A bypass leaves the lock running for the
// other devices (ruling Q33).
func TestLockScreenEvent_Records(t *testing.T) {
	h := newTestHub()
	stopLockTimer(t, h)
	phone, mac := lockClient(h, "phone"), lockClient(h, "mac")
	a, _ := h.startLockScreen("one", time.Hour, "")
	drain(t, phone)
	drain(t, mac)

	h.handleLockScreenEvent(phone, fap.LockScreenEvent{LockID: a.Lock.ID, Kind: "shown"})
	h.handleLockScreenEvent(phone, fap.LockScreenEvent{LockID: a.Lock.ID, Kind: "shown"})
	h.handleLockScreenEvent(mac, fap.LockScreenEvent{LockID: a.Lock.ID, Kind: "shown"})
	h.handleLockScreenEvent(phone, fap.LockScreenEvent{LockID: "other", Kind: "bypassed"})
	h.handleLockScreenEvent(phone, fap.LockScreenEvent{LockID: a.Lock.ID, Kind: "dismissed"})
	h.handleLockScreenEvent(phone, fap.LockScreenEvent{LockID: a.Lock.ID, Kind: "bypassed"})

	want := []string{
		"started " + a.Lock.ID,
		"shown " + a.Lock.ID + " phone",
		"shown " + a.Lock.ID + " mac",
		"bypassed " + a.Lock.ID + " phone",
	}
	if got := eventKinds(h); !reflect.DeepEqual(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	if st := h.lockScreenStatus(0); st.Lock == nil || st.Lock.ID != a.Lock.ID {
		t.Errorf("lock after one device's bypass = %+v, want still %s", st.Lock, a.Lock.ID)
	}
	if got := drain(t, mac); len(got) != 0 {
		t.Errorf("a bypass sent the other device %v, want nothing", got)
	}
}

// A lock survives a restart: a new hub on the same store restores it, re-arms
// it and sends it after a hello; the event log carries over.
func TestLockScreen_SurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), defaultLockScreenStoreFile)
	st1, err := newLockScreenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	h1 := newTestHub()
	h1.lockScreen.store = st1
	a, _ := h1.startLockScreen("Take a break!", time.Hour, "polaris")
	h1.lockScreen.stop()

	st2, err := newLockScreenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	h2 := newTestHub()
	h2.lockScreen.store = st2
	h2.restoreLockScreen()
	stopLockTimer(t, h2)
	if h2.lockScreen.timer == nil {
		t.Error("restored lock has no end timer")
	}
	c := lockClient(h2, "phone")
	h2.pushLockScreen(c)
	if got := lockFrames(t, c); !reflect.DeepEqual(got, [][2]string{{a.Lock.ID, "Take a break!"}}) {
		t.Errorf("push after restart = %v", got)
	}
	if got := eventKinds(h2); !reflect.DeepEqual(got, []string{"started " + a.Lock.ID}) {
		t.Errorf("events after restart = %v", got)
	}
}

// A lock whose time passed while the gateway was down is recorded as ended
// at its end time and not restored.
func TestLockScreen_EndedWhileDown(t *testing.T) {
	path := filepath.Join(t.TempDir(), defaultLockScreenStoreFile)
	st, err := newLockScreenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(-time.Minute).UnixMilli()
	if err := st.saveCurrent(&fap.LockScreenInfo{ID: "L1", Message: "m", StartedAt: until - 1000, Until: until}); err != nil {
		t.Fatal(err)
	}
	h := newTestHub()
	h.lockScreen.store = st
	h.restoreLockScreen()
	stopLockTimer(t, h)
	res := h.lockScreenStatus(0)
	if res.Lock != nil {
		t.Errorf("lock = %+v, want none", res.Lock)
	}
	if len(res.Events) != 1 || res.Events[0].Kind != LockScreenEnded || res.Events[0].At.UnixMilli() != until {
		t.Errorf("events = %+v, want one ended at %d", res.Events, until)
	}
	if cur, _ := st.loadCurrent(); cur != nil {
		t.Errorf("stored lock = %+v, want deleted", cur)
	}
}
