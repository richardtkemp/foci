package app

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// connectBurst counts what the hello handler (and anything else) queues to one
// socket while that handler runs: frames and bytes per frame type, the peak
// queue depth, how often the queue was full, and whether the socket stalled.
// It is instrumentation only (#3407): it never changes what is sent. One INFO
// line per hello summarises it, so the frame types that fill the sendBuffer
// queue on a reconnect can be named from the log instead of from the code.
type connectBurst struct {
	mu        sync.Mutex
	start     time.Time
	byType    map[string]*burstTypeStat
	frames    int
	bytes     int
	peak      int // highest len(c.send) seen right after a queued frame
	firstFull int // 1-based ordinal of the frame that first found the queue full; 0 = never
	fullWaits int // enqueue found the queue full and had to block
	refused   int // enqueueReplay found the queue full and stopped the replay
	stalled   bool
}

type burstTypeStat struct {
	frames int
	bytes  int
}

// envelopeType reads the envelope type from an encoded wire without a JSON decode:
// fap.Encode marshals fap.Envelope, whose first field is `t`, so every server
// wire starts `{"t":"<type>"`. Anything else is reported as "?".
func envelopeType(wire string) string {
	const prefix = `{"t":"`
	if !strings.HasPrefix(wire, prefix) {
		return "?"
	}
	rest := wire[len(prefix):]
	if i := strings.IndexByte(rest, '"'); i > 0 {
		return rest[:i]
	}
	return "?"
}

// queued records one frame put on the socket queue; depth is len(c.send) after it.
func (b *connectBurst) queued(wire string, depth int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	t := envelopeType(wire)
	s := b.byType[t]
	if s == nil {
		s = &burstTypeStat{}
		b.byType[t] = s
	}
	s.frames++
	s.bytes += len(wire)
	b.frames++
	b.bytes += len(wire)
	if depth > b.peak {
		b.peak = depth
	}
}

// full records that a frame found the queue full (before it was queued, refused
// or the socket stalled). replay distinguishes enqueueReplay's refusal.
func (b *connectBurst) full(replay bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.firstFull == 0 {
		b.firstFull = b.frames + 1
	}
	if replay {
		b.refused++
	} else {
		b.fullWaits++
	}
}

func (b *connectBurst) markStalled() {
	b.mu.Lock()
	b.stalled = true
	b.mu.Unlock()
}

// beginBurst starts counting this socket's queued frames. A later hello on the
// same socket replaces the counter.
func (c *wsClient) beginBurst() {
	c.burst.Store(&connectBurst{start: time.Now(), byType: make(map[string]*burstTypeStat)})
}

// endBurst stops counting and logs the one INFO summary line for this hello.
func (c *wsClient) endBurst(paletteRefs bool, resume, features int) {
	b := c.burst.Swap(nil)
	if b == nil {
		return
	}
	appLog.Infof("%s", b.summary(c.device(), c.ip, paletteRefs, resume, features, cap(c.send)))
}

// summary formats the line. Types are sorted by bytes, largest first, so the
// frame type that filled the queue leads.
func (b *connectBurst) summary(device, ip string, paletteRefs bool, resume, features, capacity int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	types := make([]string, 0, len(b.byType))
	for t := range b.byType {
		types = append(types, t)
	}
	sort.Slice(types, func(i, j int) bool {
		si, sj := b.byType[types[i]], b.byType[types[j]]
		if si.bytes != sj.bytes {
			return si.bytes > sj.bytes
		}
		return types[i] < types[j]
	})
	parts := make([]string, len(types))
	for i, t := range types {
		s := b.byType[t]
		parts[i] = fmt.Sprintf("%s:%d/%dB", t, s.frames, s.bytes)
	}
	return fmt.Sprintf("connect burst: device=%s ip=%s paletteRefs=%t resume=%d features=%d frames=%d bytes=%d peak=%d/%d first_full=%d full_waits=%d replay_refused=%d stalled=%t took=%s by_type=[%s]",
		device, ip, paletteRefs, resume, features, b.frames, b.bytes, b.peak, capacity,
		b.firstFull, b.fullWaits, b.refused, b.stalled,
		time.Since(b.start).Round(time.Millisecond), strings.Join(parts, " "))
}
