package app

import (
	"context"
	"fmt"
	"sync"
	"time"

	"foci/internal/tools"
)

// Reaching a phone whose app is closed for a phone action (#3560). The call is
// never held or replayed: only the waiting call itself sends its tool.invoke, so
// a phone that connects after the call gave up has nothing to run.

const (
	// phoneWakeWait bounds how long a call waits for a phone to be reachable. The
	// rest of the tool's 60 s budget is for the action: location alone may take 20 s.
	phoneWakeWait = 35 * time.Second

	// phonePingWait is how long a connected phone has to answer a ping before it is
	// woken by push too. A socket that died without a close counts as connected
	// for up to pongWait, and a call written to it would be lost.
	phonePingWait = 3 * time.Second
)

// phoneWaits tells waiting calls that a device's socket has just proved alive,
// by its hello or by a pong.
type phoneWaits struct {
	wakeWait time.Duration
	pingWait time.Duration

	mu      sync.Mutex
	waiting map[chan *wsClient]string // → device id
}

func newPhoneWaits() *phoneWaits {
	return &phoneWaits{wakeWait: phoneWakeWait, pingWait: phonePingWait, waiting: make(map[chan *wsClient]string)}
}

// expect returns a channel that gets the device's socket once it is heard from.
// The caller must call stop.
func (w *phoneWaits) expect(deviceID string) (heard <-chan *wsClient, stop func()) {
	ch := make(chan *wsClient, 1)
	w.mu.Lock()
	w.waiting[ch] = deviceID
	w.mu.Unlock()
	return ch, func() {
		w.mu.Lock()
		delete(w.waiting, ch)
		w.mu.Unlock()
	}
}

func (w *phoneWaits) heardFrom(c *wsClient) {
	if !c.canRunTool(tools.ClientDeviceTool) { // also a socket before its hello
		return
	}
	id := c.device()
	w.mu.Lock()
	defer w.mu.Unlock()
	for ch, want := range w.waiting {
		if want == id {
			select {
			case ch <- c:
			default:
			}
		}
	}
}

// reachPhone returns a socket for an action that may wake the phone: the live
// one once it answers a ping, else the one the phone opens after a push. A phone
// that cannot be woken is used as it is, or is today's no-phone error.
func (h *Hub) reachPhone(ctx context.Context, action string) (*wsClient, error) {
	live := h.clientForTool(tools.ClientDeviceTool)
	var deviceID, token string
	var ok bool
	if h.pusher != nil {
		if live != nil {
			deviceID = live.device()
			token, ok = h.tokens.klwpToken(deviceID)
		} else {
			deviceID, token, ok = h.tokens.klwpTarget(nil)
		}
	}
	if !ok {
		if live != nil {
			return live, nil
		}
		return nil, h.noPhoneError()
	}

	until := time.Now().Add(h.phoneWaits.wakeWait)
	timeout := time.NewTimer(h.phoneWaits.wakeWait)
	defer timeout.Stop()
	heard, stop := h.phoneWaits.expect(deviceID)
	defer stop()

	if live == nil {
		live = h.clientForDevice(deviceID) // it said hello just before expect
	}
	if live != nil {
		live.ping()
		silent := time.NewTimer(h.phoneWaits.pingWait)
		defer silent.Stop()
		select {
		case c := <-heard:
			return c, nil
		case <-live.done:
		case <-silent.C:
		case <-ctx.Done():
			return nil, phoneNotReached(ctx)
		}
	}

	app_toolLog.Debugf("waking phone device=%s for action=%s connected=%t", deviceID, action, live != nil)
	if err := h.pusher.pushPhoneCall(token, until); err != nil {
		return nil, fmt.Errorf("%w: the push to wake it failed (%w)", tools.ErrPhoneNotReached, err)
	}
	select {
	case c := <-heard:
		return c, nil
	case <-timeout.C:
		app_toolLog.Warnf("phone device=%s did not connect within %s for action=%s", deviceID, h.phoneWaits.wakeWait, action)
		return nil, fmt.Errorf("%w within %s of a push; it may be off or have no network", tools.ErrPhoneNotReached, h.phoneWaits.wakeWait)
	case <-ctx.Done():
		return nil, phoneNotReached(ctx)
	}
}

// phoneNotReached is the error of a call that ended before it was sent.
func phoneNotReached(ctx context.Context) error {
	return fmt.Errorf("%w before the call ended (%w)", tools.ErrPhoneNotReached, ctx.Err())
}

func (h *Hub) noPhoneError() error {
	if len(h.snapshotClients()) == 0 {
		return ErrNoConnectedDevice
	}
	return ErrNoLiveDevice
}
