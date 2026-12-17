package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/session"
	"foci/internal/tools"
)

// TestToolTable_BroadcastWiring drives the broadcast row (#3486) through
// registerTools with a real session index: it exists only with the app
// platform (only the app has open chats, as for close_session), and its
// recipients are the app's persisted open set resolved through the index,
// less the sender, a spawn, and a chat of an agent this gateway does not run.
func TestToolTable_BroadcastWiring(t *testing.T) {
	t.Parallel()
	idx, err := session.NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatalf("NewSessionIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	set := func(agentID string, chat int64, key, val string) {
		t.Helper()
		if err := idx.SetChatMetadata(agentID, "app", chat, key, val); err != nil {
			t.Fatal(err)
		}
	}
	set("alpha", 1, "conv_id", "conv-sender")
	set("alpha", 2, "conv_id", "conv-peer")
	set("alpha", 3, "conv_id", "conv-spawn")
	set("alpha", 3, "session_key", "alpha/c1/b9")
	set("beta", 4, "conv_id", "conv-other-agent")
	set("gone", 5, "conv_id", "conv-no-agent")
	set("beta", 6, "conv_id", "conv-closed")
	if err := idx.SetSystemState(session.SystemStateOpenChats,
		`["conv-sender","conv-peer","conv-spawn","conv-other-agent","conv-no-agent"]`); err != nil {
		t.Fatal(err)
	}
	idx.Upsert(session.SessionIndexEntry{SessionKey: "alpha/c1/b9", SessionType: session.SessionTypeSpawn})
	idx.Upsert(session.SessionIndexEntry{SessionKey: session.NewChatSessionKey("alpha", 2), SessionType: session.SessionTypeChat})

	var mu sync.Mutex
	var delivered []string
	deliver := func(key, _ string, origin *tools.AgentOrigin) {
		mu.Lock()
		defer mu.Unlock()
		if !origin.Broadcast {
			t.Errorf("%s: delivered without origin.Broadcast", key)
		}
		delivered = append(delivered, key)
	}

	for _, withApp := range []bool{false, true} {
		for _, path := range []toolPath{pathAPI, pathExec} {
			p := minimalSetupParams(t, "alpha")
			p.sessionIndex = idx
			p.agentResolverFn = func(id string) *agentInstance {
				if id == "alpha" || id == "beta" {
					return &agentInstance{id: id}
				}
				return nil
			}
			if withApp {
				p.cfg.Platforms = append(p.cfg.Platforms, config.PlatformConfig{ID: "app"})
			}
			registry := tools.NewRegistry()
			registerTools(&toolDeps{
				p:             p,
				path:          path,
				registry:      registry,
				connMgr:       stubConnMgr{},
				agLazy:        func() *agent.Agent { return nil },
				wakeFn:        stubWakeFn,
				out:           &toolOutputs{},
				sessionNotify: deliver,
			})
			tool := registry.Get("broadcast")
			if got := tool != nil; got != withApp {
				t.Fatalf("app=%v path=%v: broadcast registered = %v, want %v", withApp, path, got, withApp)
			}
			if tool == nil {
				continue
			}
			if !tool.ExecExport {
				t.Errorf("path=%v: broadcast not exec-exported (no foci_broadcast)", path)
			}
			mu.Lock()
			delivered = nil
			mu.Unlock()
			ctx := tools.WithSessionKey(context.Background(), session.NewChatSessionKey("alpha", 1))
			params, _ := json.Marshal(map[string]string{"message": "need the host quiet"})
			res, err := tool.Execute(ctx, params)
			if err != nil {
				t.Fatalf("path=%v: Execute: %v", path, err)
			}
			mu.Lock()
			got := slices.Clone(delivered)
			mu.Unlock()
			sort.Strings(got)
			want := []string{session.NewChatSessionKey("alpha", 2), session.NewChatSessionKey("beta", 4)}
			sort.Strings(want)
			if !slices.Equal(got, want) {
				t.Errorf("path=%v: delivered to %v, want %v (result %q)", path, got, want, res.Text)
			}
			if !strings.Contains(res.Text, "Broadcast to 2 open session(s)") {
				t.Errorf("path=%v: result = %q", path, res.Text)
			}
		}
	}
}
