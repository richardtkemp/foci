package main

import (
	"context"
	"testing"

	"foci/internal/agent"
	"foci/internal/route"
)

// #3343: an async /send (or /webhook) is answered 202 "queued", so its stored
// form is kept from enqueue until it runs; a branch turn and a deferred send
// have no stored form (their own records cover them) and keep nothing.
func TestDeliverBufferedQueued_AsyncSendKeptUntilRun(t *testing.T) {
	cases := []struct {
		logTag string
		want   bool
	}{
		{"http", true},
		{"branch", false},
		{"defersend", false},
	}
	for _, tc := range cases {
		t.Run(tc.logTag, func(t *testing.T) {
			ag := &agent.Agent{}
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			ag.StartInbox(ctx)
			var got *agent.Envelope
			ag.SetEnqueueObserver(func(env agent.Envelope) { got = &env })
			inst := &agentInstance{id: "scout", ag: ag}
			deliverBufferedQueued(inst, nil, context.Background(), "scout/c42", "FOLD", tc.logTag, true, route.PolicyFallback)
			if got == nil || got.Inject == nil {
				t.Fatal("no injection enqueued")
			}
			if got.Inject.KeepUntilRun != tc.want || (got.Inject.Durable != nil) != tc.want {
				t.Errorf("KeepUntilRun=%v Durable=%v, want both %v", got.Inject.KeepUntilRun, got.Inject.Durable != nil, tc.want)
			}
		})
	}
}
