package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"sync"
	"time"

	"foci/internal/fap"
	"foci/internal/tools"
)

// Images on their way to the user's KLWP wallpaper (foci_client klwp_image,
// #3547). An image is held on the server, in the blob store, from the call until
// the phone has answered for it. The phone closes its socket soon after the user
// leaves the app, so when none is live a push wakes the app, which reconnects;
// every hello from the phone is given what is held for it. The call reports what
// the phone answered, or, when its time runs out first, that the image waits.

const (
	// defaultHeldImagesFile lists the held images, relative to data_dir, so a
	// gateway restart does not lose one that waits for the phone.
	defaultHeldImagesFile = "app-held-images.json"

	// heldImageTries bounds the wakes and the repeats this server starts by
	// itself for one image. After them it still goes out with the phone's own
	// next hello.
	heldImageTries = 5

	// heldImageRetryWait is the pause before an image the phone could not
	// download is offered again on the same socket.
	heldImageRetryWait = time.Minute
)

// heldImage is one image waiting for a phone. The exported fields are saved.
type heldImage struct {
	Variable string    `json:"variable"`
	BlobID   string    `json:"blobId"`
	DeviceID string    `json:"deviceId"` // the one phone it goes to
	Created  time.Time `json:"created"`

	// Guarded by heldImages.mu.
	calling bool      // the klwp_image call still waits for the answer
	client  *wsClient // the socket it is being sent on, nil = none
	tries   int

	done chan struct{} // closed once settled; res and err are final then
	res  fap.ToolResult
	err  error
}

// heldImages holds at most one image per Kustom variable: a newer one replaces
// it. The phone also refuses an image older than the one it shows (blob ids sort
// by time), which covers two that were already on their way.
type heldImages struct {
	path      string // "" = in memory only
	blobs     *blobStore
	retryWait time.Duration

	mu    sync.Mutex
	items map[string]*heldImage // by variable
}

// loadHeldImages returns the images saved to path that can still be delivered.
func loadHeldImages(path string, blobs *blobStore, paired func(deviceID string) bool) *heldImages {
	s := &heldImages{path: path, blobs: blobs, retryWait: heldImageRetryWait, items: make(map[string]*heldImage)}
	if path == "" {
		return s
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			appLog.Warnf("held images %s: %v (starting empty)", path, err)
		}
		return s
	}
	var list []*heldImage
	if err := json.Unmarshal(data, &list); err != nil {
		appLog.Warnf("held images %s: %v (starting empty)", path, err)
		return s
	}
	for _, it := range list {
		if it == nil || !time.Now().Before(s.until(it)) || !paired(it.DeviceID) {
			continue
		}
		if _, ok := blobs.get(it.BlobID); !ok {
			continue
		}
		it.done = make(chan struct{})
		s.items[it.Variable] = it
	}
	return s
}

// until is when a held image is given up: the blob store drops it then.
func (s *heldImages) until(it *heldImage) time.Time { return it.Created.Add(s.blobs.ttl) }

// add holds an image and replaces the variable's last one.
func (s *heldImages) add(it *heldImage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.items[it.Variable]; old != nil {
		s.settleLocked(old, fap.ToolResult{}, tools.ErrKlwpImageReplaced)
	}
	s.items[it.Variable] = it
	s.saveLocked()
}

// settle ends an image's wait and deletes it from the server. Only the first
// call for an image counts.
func (s *heldImages) settle(it *heldImage, res fap.ToolResult, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settleLocked(it, res, err)
	s.saveLocked()
}

func (s *heldImages) settleLocked(it *heldImage, res fap.ToolResult, err error) {
	select {
	case <-it.done:
		return
	default:
	}
	it.res, it.err = res, err
	close(it.done)
	if s.items[it.Variable] == it {
		delete(s.items, it.Variable)
	}
	s.blobs.remove(it.BlobID)
}

// leave ends the call's wait while the image stays held. It reports false when
// the image settled first, so the call returns that answer.
func (s *heldImages) leave(it *heldImage) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-it.done:
		return false
	default:
		it.calling = false
		return true
	}
}

// take claims an image for one socket. False when it is settled or already
// being sent there. A newer socket of the phone takes over from an older one.
func (s *heldImages) take(it *heldImage, c *wsClient) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-it.done:
		return false
	default:
	}
	if it.client == c {
		return false
	}
	it.client = c
	return true
}

// retry reports whether the server may start another try for an image that
// socket c still has, and counts it. dropped gives up c's claim.
func (s *heldImages) retry(it *heldImage, c *wsClient, dropped bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if it.client != c {
		return false
	}
	it.tries++
	ok := it.tries < heldImageTries
	if dropped || !ok {
		it.client = nil
	}
	return ok
}

func (s *heldImages) isCalling(it *heldImage) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return it.calling
}

// held lists the images waiting for a device ("" = every device), and gives up
// the expired ones.
func (s *heldImages) held(deviceID string) []*heldImage {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*heldImage
	expired := false
	for _, it := range s.items {
		if !time.Now().Before(s.until(it)) {
			s.settleLocked(it, fap.ToolResult{}, errHeldImageExpired)
			expired = true
		} else if deviceID == "" || it.DeviceID == deviceID {
			out = append(out, it)
		}
	}
	if expired {
		s.saveLocked()
	}
	return out
}

// forget drops what is held for a revoked device.
func (s *heldImages) forget(deviceID string) {
	if deviceID == "" {
		return
	}
	for _, it := range s.held(deviceID) {
		s.settle(it, fap.ToolResult{}, errors.New("the phone was unpaired"))
	}
}

func (s *heldImages) saveLocked() {
	if s.path == "" {
		return
	}
	list := make([]*heldImage, 0, len(s.items))
	for _, it := range s.items {
		list = append(list, it)
	}
	data, err := json.Marshal(list)
	if err != nil {
		appLog.Errorf("held images marshal: %v", err)
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		appLog.Errorf("held images write: %v", err)
		return
	}
	if err := os.Rename(tmp, s.path); err != nil {
		appLog.Errorf("held images rename: %v", err)
	}
}

var errHeldImageExpired = errors.New("the phone did not take the image in time")

// SendKlwpImage sends an image to the phone and returns the phone's answer. With
// no live socket it wakes the phone last opened by push. When ctx ends first the
// image stays held and the error is a *tools.KlwpImageWaiting. The errors of
// InvokeTool say that no phone can take it; nothing is held then.
func (h *Hub) SendKlwpImage(ctx context.Context, agentID, variable string, image io.Reader, mimeType string) (fap.ToolResult, error) {
	client := h.clientForTool(tools.ClientDeviceTool)
	var deviceID, token string
	if client != nil {
		deviceID = client.device()
	} else {
		var ok bool
		if deviceID, token, ok = h.klwpPushTarget(); !ok {
			if len(h.snapshotClients()) == 0 {
				return fap.ToolResult{}, ErrNoConnectedDevice
			}
			return fap.ToolResult{}, ErrNoLiveDevice
		}
	}
	meta, err := h.blobs.put(image, kindForMIME(mimeType), "", mimeType)
	if err != nil {
		return fap.ToolResult{}, fmt.Errorf("could not prepare the image: %w. Nothing was sent to the phone", err)
	}
	it := &heldImage{
		Variable: variable, BlobID: meta.id, DeviceID: deviceID, Created: meta.created,
		calling: true, done: make(chan struct{}),
	}
	if client == nil {
		// Before add, so that a failed push leaves the variable's waiting image alone.
		if err := h.pusher.pushKlwpImage(token, h.images.until(it)); err != nil {
			h.blobs.remove(it.BlobID)
			return fap.ToolResult{}, fmt.Errorf("the foci app is not connected and the push to the phone failed (%w). The wallpaper is unchanged", err)
		}
	}
	h.images.add(it)
	app_toolLog.Debugf("klwp image blob=%s device=%s live=%t agent=%s", it.BlobID, deviceID, client != nil, agentID)
	if client != nil {
		h.offerImage(client, it)
	} else {
		// The phone may have said hello before add; a later hello finds the image.
		h.offerHeldImages(h.clientForDevice(deviceID))
	}
	select {
	case <-it.done:
	case <-ctx.Done():
		if h.images.leave(it) {
			return fap.ToolResult{}, &tools.KlwpImageWaiting{Until: h.images.until(it)}
		}
	}
	return it.res, it.err
}

// offerHeldImages sends a phone every image held for it. Runs after each hello.
func (h *Hub) offerHeldImages(c *wsClient) {
	if c == nil || c.device() == "" || !c.canRunTool(tools.ClientDeviceTool) {
		return
	}
	for _, it := range h.images.held(c.device()) {
		h.offerImage(c, it)
	}
}

func (h *Hub) offerImage(c *wsClient, it *heldImage) {
	if h.images.take(it, c) {
		safeGo("klwp-image", func() { h.sendImage(c, it) })
	}
}

// sendImage has the phone on socket c show an image, and stays with it until the
// image is settled or the socket is gone.
func (h *Hub) sendImage(c *wsClient, it *heldImage) {
	args, _ := json.Marshal(map[string]string{"variable": it.Variable, "blob": it.BlobID})
	expiry := time.NewTimer(time.Until(h.images.until(it)))
	defer expiry.Stop()
	for {
		id := fap.NewULID()
		pending, deregister := h.toolCalls.register(id)
		c.sendRaw(fap.ToolInvoke{InvocationID: id, Tool: tools.ClientDeviceTool, Action: tools.KlwpImageAction, Args: args})
		answered := false
		for !answered {
			select {
			case res := <-pending.result:
				if res.Status == fap.ToolStatusPending {
					continue
				}
				// After the call has ended, "waiting" is what the agent was told, so a
				// failed download is tried again. Any other refusal is final.
				if h.images.isCalling(it) || res.Status != fap.ToolStatusError || !strings.HasPrefix(res.Error, tools.KlwpFetchFailedPrefix) {
					if res.Status == fap.ToolStatusError {
						app_toolLog.Warnf("klwp image blob=%s refused by device=%s: %s", it.BlobID, it.DeviceID, res.Error)
					}
					h.images.settle(it, res, nil)
					deregister()
					return
				}
				answered = true
			case <-c.done:
				deregister()
				if h.images.retry(it, c, true) {
					h.wakeForImage(it)
				}
				return
			case <-it.done:
				deregister()
				return
			case <-expiry.C:
				deregister()
				h.images.settle(it, fap.ToolResult{}, errHeldImageExpired)
				return
			}
		}
		deregister()
		if !h.images.retry(it, c, false) {
			return
		}
		select {
		case <-time.After(h.images.retryWait):
		case <-c.done: // the next pass of the loop sees it and wakes the phone
		case <-it.done:
			return
		}
	}
}

// wakeForImage pushes to the phone an image is held for, unless it has a socket.
func (h *Hub) wakeForImage(it *heldImage) {
	if h.pusher == nil || h.connectedDeviceIDs()[it.DeviceID] {
		return
	}
	if token, ok := h.tokens.klwpToken(it.DeviceID); ok {
		if err := h.pusher.pushKlwpImage(token, h.images.until(it)); err != nil {
			app_toolLog.Warnf("klwp image blob=%s: wake push: %v", it.BlobID, err)
		}
	}
}

// klwpPushTarget picks the phone to wake for an image when none is connected.
func (h *Hub) klwpPushTarget() (deviceID, token string, ok bool) {
	if h.pusher == nil {
		return "", "", false
	}
	return h.tokens.klwpTarget(h.connectedDeviceIDs())
}

// clientForDevice returns a device's newest live socket that said hello, or nil.
func (h *Hub) clientForDevice(deviceID string) *wsClient {
	var best *wsClient
	var bestAt time.Time
	for _, c := range h.snapshotClients() {
		c.mu.Lock()
		match, at := c.deviceID == deviceID && c.helloSeen, c.helloAt
		c.mu.Unlock()
		if match && (best == nil || at.After(bestAt)) {
			best, bestAt = c, at
		}
	}
	return best
}
