package ccstream

import (
	"context"
	"time"

	"foci/internal/delegator"
)

// Quiet: a spawn's gentle stop (#3372, delegator.Quieter).
//
// One interrupt ends the turn in flight, but Claude Code then runs a user
// message it had already queued (a spawn_send steered in before the stop) as
// a new ask in the same run, tool calls included, and only then goes idle.
// Live probe (CC 2.1.325, notes of #3372): after the interrupt's
// error_during_execution result CC emits NO session_state_changed before the
// queued ask; its first sign is the ask's assistant message (a tool_use),
// about 1 s later. An interrupt written as soon as that message is read
// rejected the tool call before it ran; one from a 100 ms poll came too late
// (the Bash had run). So Quiet interrupts at once on each sign of a new ask
// after a result (a top-level message_start stream event, a top-level
// assistant message, or a run CC opens), and is done when CC's run loop goes
// idle with no input of foci's still unconsumed. The process lives on, and
// with it its background shells and subagents: an input CC has already queued
// can still slip a tool call in between interrupts (accepted in the ruling).

// quietBackstop is how often Quiet interrupts again while a turn is still in
// flight, in case an interrupt was written where CC ignores it.
var quietBackstop = 2 * time.Second

// quietRun is one gentle stop in progress.
type quietRun struct {
	// armed: the last interrupt's ask has ended (a result came), so the
	// next sign of an ask is a new one and gets its own interrupt.
	armed bool
	done  chan struct{}
}

var _ delegator.Quieter = (*Backend)(nil)

// Quiet implements delegator.Quieter: it interrupts the turn, and every ask
// CC starts after it, until CC's run loop is idle with no input of foci's
// unconsumed, or ctx ends (its error is returned then). Without
// session_state_changed events (no idle signal) it interrupts while foci's
// turn is in flight instead.
func (b *Backend) Quiet(ctx context.Context) error {
	if !b.IsRunning() {
		return nil
	}
	b.turnMu.Lock()
	q := b.quiet
	if q == nil {
		if !b.quietBusyLocked() {
			b.turnMu.Unlock()
			return nil
		}
		q = &quietRun{done: make(chan struct{})}
		b.quiet = q
	}
	b.turnMu.Unlock()

	b.logger().Infof("quiet: interrupting until CC is idle (a gentle stop)")
	b.quietInterrupt("start")
	t := time.NewTicker(quietBackstop)
	defer t.Stop()
	for {
		select {
		case <-q.done:
			b.logger().Infof("quiet: CC is idle")
			return nil
		case <-b.exitChan():
			b.endQuiet(q)
			return nil
		case <-ctx.Done():
			b.endQuiet(q)
			b.logger().Infof("quiet: gave up before CC went idle: %v", context.Cause(ctx))
			return context.Cause(ctx)
		case <-t.C:
			b.turnMu.Lock()
			busy := b.quietBusyLocked()
			inFlight := b.turnActive || b.ccRunning
			b.turnMu.Unlock()
			if !busy {
				b.endQuiet(q)
				return nil
			}
			if inFlight {
				b.quietInterrupt("backstop")
			}
		}
	}
}

// exitChan is closed once the process has exited; nil (never ready) before Start.
func (b *Backend) exitChan() <-chan struct{} {
	return b.exitCh
}

// quietBusyLocked reports whether CC still has work Quiet must end: its run
// loop runs (or, without session-state events, foci's turn does), or an
// input foci wrote is unconsumed (CC starts a run for it). Caller holds turnMu.
func (b *Backend) quietBusyLocked() bool {
	if len(b.pendingInputs) > 0 {
		return true
	}
	if b.stateEventsSeen {
		return b.ccRunning || b.turnActive
	}
	return b.turnActive
}

// endQuiet ends q, if it is still the gentle stop in progress.
func (b *Backend) endQuiet(q *quietRun) {
	b.turnMu.Lock()
	defer b.turnMu.Unlock()
	if b.quiet == q {
		b.quiet = nil
		close(q.done)
	}
}

// quietInterrupt writes an interrupt for the gentle stop. A plain write
// (Interrupt waits for no answer), so the reader goroutine may call it.
func (b *Backend) quietInterrupt(why string) {
	b.logger().Infof("quiet: interrupt (%s)", why)
	if err := b.writer.SendInterrupt(); err != nil {
		b.logger().Infof("quiet: interrupt (%s): %v", why, err)
	}
}

// quietOnResult arms the gentle stop: the ask it interrupted has ended.
// Reader goroutine.
func (b *Backend) quietOnResult() {
	b.turnMu.Lock()
	if b.quiet != nil {
		b.quiet.armed = true
	}
	b.turnMu.Unlock()
}

// quietOnAsk interrupts a new ask CC began during the gentle stop, once per
// ask. Reader goroutine.
func (b *Backend) quietOnAsk(sign string) {
	b.turnMu.Lock()
	q := b.quiet
	fire := q != nil && q.armed
	if fire {
		q.armed = false
	}
	b.turnMu.Unlock()
	if fire {
		b.quietInterrupt(sign)
	}
}

// quietOnState follows CC's run loop for the gentle stop: a run it opens is
// interrupted at once; at idle the stop is done unless an input foci wrote
// is still unconsumed (CC runs it next). Reader goroutine, after the idle's
// own handling (onSessionIdle sweeps the consumed inputs first).
func (b *Backend) quietOnState(state string) {
	b.turnMu.Lock()
	q := b.quiet
	if q == nil {
		b.turnMu.Unlock()
		return
	}
	switch state {
	case "running":
		q.armed = false
		b.turnMu.Unlock()
		b.quietInterrupt("CC opened a run")
		return
	case "idle":
		if len(b.pendingInputs) == 0 && !b.turnActive {
			b.quiet = nil
			close(q.done)
		} else {
			q.armed = true
		}
	}
	b.turnMu.Unlock()
}
