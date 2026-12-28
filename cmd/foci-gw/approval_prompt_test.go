package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/configapprove"
	"foci/internal/platform"
)

// noAppDevice is an appPromptFn with no device to show the prompt.
func noAppDevice(string, string, string, string, string, bool, []platform.ButtonChoice, func(string)) bool {
	return false
}

// promptConn records the button messages posted to a chat.
type promptConn struct {
	buttonStubConn
	texts []string
}

func (c *promptConn) SendTextWithButtons(text string, _ []platform.ButtonChoice, _ string) (string, error) {
	c.texts = append(c.texts, text)
	return "m-1", nil
}

// TestConfigApproval_AppWideThenAgentChat: a config change request is shown
// like a sudo approval. With a capable app device it is the app-wide dialog
// and nothing is posted to any chat; without one it goes to the agent's chat.
func TestConfigApproval_AppWideThenAgentChat(t *testing.T) {
	newService := func(t *testing.T, app appPromptFn, conn platform.Connection) (*configapprove.Service, string) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "foci.toml")
		if err := os.WriteFile(path, []byte(approveTestConfig), 0o600); err != nil {
			t.Fatal(err)
		}
		agents := registryOf(t, &agentInstance{id: testAgentID, ag: &agent.Agent{}})
		return newConfigApproveService(app, &config.Config{}, path, agents, oneConnMgr{conn: conn}), path
	}
	sub := configapprove.Submission{AgentID: testAgentID, SessionKey: "test-agent/app/1", Op: configapprove.OpSet, Path: "agent_loop.max_tool_loops", Value: "20"}

	for _, tc := range []struct {
		choice string
		want   configapprove.Outcome
	}{{"approve", configapprove.Applied}, {"deny", configapprove.Denied}} {
		t.Run("dialog "+tc.choice, func(t *testing.T) {
			conn := &promptConn{}
			var text string
			var answer func(string)
			svc, path := newService(t, func(_, _, body, _, _ string, noWait bool, _ []platform.ButtonChoice, onChoice func(string)) bool {
				text, answer = body, onChoice
				if !noWait {
					t.Error("a config change keeps the 3 s wait")
				}
				return true
			}, conn)
			st := svc.Submit(sub)
			if st.Outcome != configapprove.Pending || answer == nil {
				t.Fatalf("submit = %+v, dialog shown = %t", st, answer != nil)
			}
			if !strings.Contains(text, "agent_loop.max_tool_loops") {
				t.Errorf("dialog text = %q", text)
			}
			answer(tc.choice)
			got, _ := svc.Wait(t.Context(), st.ID, 30*time.Second)
			if got.Outcome != tc.want {
				t.Fatalf("after %s = %+v, want %s", tc.choice, got, tc.want)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if written := strings.Contains(string(data), "max_tool_loops = 20"); written != (tc.want == configapprove.Applied) {
				t.Errorf("file written = %t after %s", written, tc.choice)
			}
			if len(conn.texts) != 0 {
				t.Errorf("chat messages = %q, want none", conn.texts)
			}
		})
	}

	t.Run("no app device: agent chat", func(t *testing.T) {
		conn := &promptConn{}
		svc, _ := newService(t, noAppDevice, conn)
		st := svc.Submit(sub)
		if st.Outcome != configapprove.Pending || len(conn.texts) != 1 {
			t.Fatalf("submit = %+v, chat messages = %d, want pending and 1", st, len(conn.texts))
		}
		if _, err := svc.Cancel(testAgentID, st.ID); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("nowhere to show it: failed", func(t *testing.T) {
		svc, _ := newService(t, noAppDevice, nil)
		if st := svc.Submit(sub); st.Outcome != configapprove.Failed {
			t.Fatalf("submit = %+v, want failed", st)
		}
	})
}
