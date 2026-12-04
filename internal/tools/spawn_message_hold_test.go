package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// #3360: a background spawn whose spawner's session is on a usage hold is
// told, in send_to_spawner's result, that its message is queued behind the
// hold, when the spawner receives it, and that no reply comes before then
// (Dick 2026-12-04 20:10). The message is still delivered (it waits in the
// spawner's inbox).
func TestSendToSpawner_SpawnerOnUsageHoldIsToldQueued(t *testing.T) {
	t.Parallel()
	notifier, got := recordingNotifier()
	const why = "usage hold (lifts Fri 4 Dec 16:00)"
	notifier.WithTargetCheck(func(sk string) (string, error) {
		if sk == "msghold/imain" {
			return why, nil
		}
		return "", nil
	})
	var s *Spawner
	agent := &messagingAgent{tool: func() *Tool { return s.SendToSpawnerTool() }, text: "suite done, slot released"}
	cb := &characterBranches{}
	s = NewSpawner(SpawnDeps{AgentID: "msghold", MaxInherit: 1, Notifier: notifier, Tracker: NewSpawnTracker(), CharacterBranch: cb.create},
		func() SpawnAgent { return agent })
	ctx := WithSessionKey(context.Background(), "msghold/imain")
	if _, err := s.SpawnTool().Execute(ctx, json.RawMessage(`{"name":"holdmsg","prompt":"job","background":true}`)); err != nil {
		t.Fatal(err)
	}
	if m := recv(t, got, "the spawn's message"); m.session != "msghold/imain" || !strings.Contains(m.msg, "suite done, slot released") {
		t.Fatalf("message = %+v, want it still delivered to the spawner's session", m)
	}
	recv(t, got, "the [SPAWN RESULT]")
	r := agent.results()
	if len(r) != 1 {
		t.Fatalf("tool results = %q, want one", r)
	}
	for _, want := range []string{"Queued", "msghold/imain", why, "no reply", "before then"} {
		if !strings.Contains(r[0], want) {
			t.Errorf("tool said %q, want it to contain %q", r[0], want)
		}
	}
	if strings.HasPrefix(r[0], "Sent to your spawner") {
		t.Errorf("tool said %q: a held spawner's message must not read as received", r[0])
	}
}
