package tools

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"foci/internal/session"
)

type broadcastCapture struct {
	mu      sync.Mutex
	keys    []string
	msgs    []string
	origins []AgentOrigin
}

func (c *broadcastCapture) deliver(key, msg string, origin *AgentOrigin) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys = append(c.keys, key)
	c.msgs = append(c.msgs, msg)
	c.origins = append(c.origins, *origin)
}

func runBroadcast(t *testing.T, tool *Tool, sender, message string) (ToolResult, error) {
	t.Helper()
	ctx := WithSessionKey(context.Background(), sender)
	params, _ := json.Marshal(map[string]string{"message": message})
	return tool.Execute(ctx, params)
}

// TestBroadcast_Recipients pins who receives a broadcast (#3486, Dick
// 2026-12-17): every open session, of every live agent, the sender excluded;
// never a spawn, a depth leaf or a system session; never a session of an
// agent this gateway does not run.
func TestBroadcast_Recipients(t *testing.T) {
	t.Parallel()
	types := map[string]session.SessionType{
		"clutch/c1":     session.SessionTypeChat,
		"clutch/c2":     session.SessionTypeChat,
		"clutch/f3":     session.SessionTypeFacet,
		"cam/c9":        session.SessionTypeChat,
		"clutch/c1/b1":  session.SessionTypeSpawn,
		"clutch/c1/d1":  session.SessionTypeDepth,
		"clutch/c1/r1":  session.SessionTypeReflection,
		"clutch/c1/k1":  session.SessionTypeKeepalive,
		"clutch/c1/bg1": session.SessionTypeBackgroundTask,
		"gone/c5":       session.SessionTypeChat,
		// "scout/c7" has no index row: legacy unknown, a recipient.
	}
	open := map[string]bool{}
	for k := range types {
		open[k] = true
	}
	open["scout/c7"] = true

	var got broadcastCapture
	tool := NewBroadcastTool(BroadcastDeps{
		OpenSessions: func() (map[string]bool, error) { return open, nil },
		SessionType: func(k string) session.SessionType {
			if t, ok := types[k]; ok {
				return t
			}
			return session.SessionTypeUnknown
		},
		AgentLive: func(a string) bool { return a != "gone" },
		Deliver:   got.deliver,
	})

	res, err := runBroadcast(t, tool, "clutch/c1", "need the host quiet")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	want := []string{"cam/c9", "clutch/c2", "clutch/f3", "scout/c7"}
	if !slices.Equal(got.keys, want) {
		t.Fatalf("recipients = %v, want %v", got.keys, want)
	}
	for _, k := range want {
		if !strings.Contains(res.Text, k) {
			t.Errorf("result does not name recipient %s: %q", k, res.Text)
		}
	}
	for i, o := range got.origins {
		if !o.Broadcast {
			t.Errorf("%s: origin.Broadcast not set (the delivery would keep the holds)", got.keys[i])
		}
		if o.SessionKey != "clutch/c1" || o.Text != "need the host quiet" {
			t.Errorf("%s: origin = %+v, want sender clutch/c1 and the raw message", got.keys[i], o)
		}
		if o.NotifyCaller {
			t.Errorf("%s: NotifyCaller set: a broadcast routes nothing back to the sender", got.keys[i])
		}
		// The sender is named in both forms, so a recipient can answer with
		// send_to_session; only the standalone form says [[NO_RESPONSE]].
		if !strings.Contains(got.msgs[i], "BROADCAST FROM SESSION clutch/c1") || !strings.Contains(got.msgs[i], "need the host quiet") {
			t.Errorf("%s: message = %q", got.keys[i], got.msgs[i])
		}
		if !strings.Contains(got.msgs[i], "[[NO_RESPONSE]]") {
			t.Errorf("%s: standalone message lacks the [[NO_RESPONSE]] instruction", got.keys[i])
		}
		if !strings.Contains(o.SteerText, "session_key clutch/c1") || strings.Contains(o.SteerText, "[[NO_RESPONSE]]") {
			t.Errorf("%s: steer text = %q", got.keys[i], o.SteerText)
		}
	}
}

// TestBroadcast_NoRecipients: an open set holding only the sender sends
// nothing and says so; it is not an error.
func TestBroadcast_NoRecipients(t *testing.T) {
	t.Parallel()
	var got broadcastCapture
	tool := NewBroadcastTool(BroadcastDeps{
		OpenSessions: func() (map[string]bool, error) { return map[string]bool{"clutch/c1": true}, nil },
		Deliver:      got.deliver,
	})
	res, err := runBroadcast(t, tool, "clutch/c1", "hi")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if len(got.keys) != 0 || !strings.Contains(res.Text, "nothing was sent") {
		t.Fatalf("delivered %v, result %q", got.keys, res.Text)
	}
}

// TestBroadcast_Refusals: an unreadable open set, an empty message and a
// reflection/keepalive sender (#1409) are refused, delivering nothing.
func TestBroadcast_Refusals(t *testing.T) {
	t.Parallel()
	open := func() (map[string]bool, error) { return map[string]bool{"clutch/c2": true}, nil }
	cases := []struct {
		name string
		deps BroadcastDeps
		msg  string
		want string
	}{
		{"unreadable open set", BroadcastDeps{OpenSessions: func() (map[string]bool, error) { return nil, errors.New("boom") }}, "hi", "could not read the open sessions"},
		{"empty message", BroadcastDeps{OpenSessions: open}, "  ", "message is required"},
		{"keepalive sender", BroadcastDeps{OpenSessions: open, SessionType: func(k string) session.SessionType {
			if k == "clutch/c1" {
				return session.SessionTypeKeepalive
			}
			return session.SessionTypeChat
		}}, "hi", "disabled in reflection/keepalive"},
	}
	for _, c := range cases {
		var got broadcastCapture
		c.deps.Deliver = got.deliver
		_, err := runBroadcast(t, NewBroadcastTool(c.deps), "clutch/c1", c.msg)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
		if len(got.keys) != 0 {
			t.Errorf("%s: delivered to %v", c.name, got.keys)
		}
	}
}

// TestBroadcast_TargetState: a recipient that cannot run a turn now still
// gets the message and the sender is told; one CheckTarget refuses (an
// archived chat) is skipped and named.
func TestBroadcast_TargetState(t *testing.T) {
	t.Parallel()
	var got broadcastCapture
	n := NewAsyncNotifier(func(string, string, string, string, *AgentOrigin) {}).WithTargetCheck(func(k string) (string, error) {
		switch k {
		case "cam/c9":
			return "usage limit until 14:00", nil
		case "clutch/c2":
			return "", &session.ArchivedSessionError{SessionKey: k}
		}
		return "", nil
	})
	tool := NewBroadcastTool(BroadcastDeps{
		OpenSessions: func() (map[string]bool, error) {
			return map[string]bool{"cam/c9": true, "clutch/c2": true, "scout/c7": true}, nil
		},
		Deliver:  got.deliver,
		Notifier: n,
	})
	res, err := runBroadcast(t, tool, "clutch/c1", "done, go ahead")
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if want := []string{"cam/c9", "scout/c7"}; !slices.Equal(got.keys, want) {
		t.Fatalf("delivered %v, want %v", got.keys, want)
	}
	if !strings.Contains(res.Text, "usage limit until 14:00") || !strings.Contains(res.Text, "Not sent to: clutch/c2") {
		t.Errorf("result = %q", res.Text)
	}
}
