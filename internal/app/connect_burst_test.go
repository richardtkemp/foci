package app

import (
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"foci/internal/fap"
	flog "foci/internal/log"
)

// TestConnectBurst_OneInfoLinePerHello guards #3407: each hello logs exactly
// one INFO line summarising what was queued to the socket, by frame type, and
// whether the hello advertised paletteRefs.
func TestConnectBurst_OneInfoLinePerHello(t *testing.T) {
	for _, tc := range []struct {
		name     string
		features string
		want     string
	}{
		{"with paletteRefs", `,"features":["paletteRefs"]`, "paletteRefs=true"},
		{"without paletteRefs", ``, "paletteRefs=false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf lockedBuffer
			flog.SetOutput(&buf)
			flog.SetLevel(flog.INFO) // the line must survive the production level
			t.Cleanup(func() { flog.SetOutput(os.Stderr); flog.SetLevel(flog.INFO) })

			h := newTestHub()
			c := newWsClient(nil, h, "198.51.100.7")
			c.deviceID = "burst-dev"

			hello := `{"v":1,"t":"` + fap.TypeHello + `","id":"h1","seq":1,"d":{"client":` +
				`{"app":"foci-android","os":"Android 14","version":"1.4.2","deviceId":"burst-dev"}` +
				tc.features + `}}`
			h.dispatchInbound(c, []byte(hello))

			out := buf.String()
			if n := strings.Count(out, "connect burst:"); n != 1 {
				t.Fatalf("want exactly one connect burst line, got %d:\n%s", n, out)
			}
			queued := len(c.send)
			if queued == 0 {
				t.Fatal("the hello queued nothing — test premise broken")
			}
			for _, want := range []string{
				tc.want,
				"device=burst-dev",
				"ip=198.51.100.7",
				"frames=" + strconv.Itoa(queued) + " ",
				"peak=" + strconv.Itoa(queued) + "/256",
				"stalled=false",
				fap.TypeHello + ":1/", // the server hello is in the by-type list
			} {
				if !strings.Contains(out, want) {
					t.Errorf("connect burst line lacks %q:\n%s", want, out)
				}
			}
			if c.burst.Load() != nil {
				t.Error("burst counter still active after the hello")
			}
		})
	}
}

// TestConnectBurst_CountsFullQueueAndStall drives the full-queue paths: a
// refused replay, a blocking enqueue that stalls, and the ordinal of the frame
// that first found the queue full.
func TestConnectBurst_CountsFullQueueAndStall(t *testing.T) {
	h := newTestHub()
	c := newWsClient(nil, h, "203.0.113.1")
	c.blockWait = 10 * time.Millisecond
	c.beginBurst()

	for i := 0; i < cap(c.send); i++ {
		c.enqueue(`{"t":"activity","id":"x"}`)
	}
	if c.enqueueReplay(`{"t":"message","id":"r"}`) {
		t.Fatal("replay accepted on a full queue — test premise broken")
	}
	c.enqueue(`{"t":"commands","id":"y"}`)

	b := c.burst.Load()
	got := b.summary("d", "ip", false, 0, 0, cap(c.send))
	for _, want := range []string{
		"frames=256 ",
		"peak=256/256",
		"first_full=257",
		"full_waits=1",
		"replay_refused=1",
		"stalled=true",
		"activity:256/" + strconv.Itoa(256*len(`{"t":"activity","id":"x"}`)) + "B",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "commands:") || strings.Contains(got, "message:") {
		t.Errorf("frames that were never queued are counted:\n%s", got)
	}
}

func TestEnvelopeType(t *testing.T) {
	for in, want := range map[string]string{
		`{"t":"hello","id":"1"}`: "hello",
		`{"t":"","id":"1"}`:      "?",
		`{"id":"1","t":"hello"}`: "?",
		`filler`:                 "?",
	} {
		if got := envelopeType(in); got != want {
			t.Errorf("envelopeType(%q) = %q, want %q", in, got, want)
		}
	}
	// The real encoder must produce the prefix envelopeType relies on.
	wire, err := fap.Encode(fap.HelloServer{Version: fap.ProtocolVersion}, 0, 0, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := envelopeType(wire); got != fap.TypeHello {
		t.Errorf("envelopeType(Encode(HelloServer)) = %q, want %q (wire %s)", got, fap.TypeHello, wire)
	}
}
