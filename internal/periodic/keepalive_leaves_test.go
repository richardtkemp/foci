package periodic

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

	"foci/internal/config"
	"foci/internal/log"
	"foci/internal/session"
)

// TestKeepaliveTargets_OpenLeaves: keepalive warms an open depth leaf like an
// open chat, within max_user_idle counted from the later of the user's last
// message in it and its fan-out (#3529).
func TestKeepaliveTargets_OpenLeaves(t *testing.T) {
	const chat, leaf = "test/c1", "test/c1/b100"
	const none = time.Duration(-1)
	cases := []struct {
		name     string
		warmOff  bool          // warm_open_app_chats off
		notOpen  bool          // the leaf has reported: not in the open set
		noChats  bool          // no app chat is open
		fanned   time.Duration // the leaf's fan-out, this long ago
		userIdle time.Duration // the user's last message in it; none = never
		touch    time.Duration // the leaf's last cache touch
		want     bool
	}{
		{name: "task leaf the user never wrote in", fanned: 3 * time.Hour, userIdle: none, touch: 56 * time.Minute, want: true},
		{name: "user answered recently in an old leaf", fanned: 200 * time.Hour, userIdle: time.Hour, touch: 56 * time.Minute, want: true},
		{name: "past the limit, never written in", fanned: 97 * time.Hour, userIdle: none, touch: 56 * time.Minute},
		{name: "past the limit since the last message", fanned: 200 * time.Hour, userIdle: 97 * time.Hour, touch: 56 * time.Minute},
		{name: "reported", notOpen: true, fanned: 3 * time.Hour, userIdle: time.Hour, touch: 56 * time.Minute},
		{name: "warm_open_app_chats off", warmOff: true, fanned: 3 * time.Hour, userIdle: time.Hour, touch: 56 * time.Minute},
		{name: "root chat closed", noChats: true, fanned: 3 * time.Hour, userIdle: none, touch: 56 * time.Minute, want: true},
		{name: "not due", fanned: 3 * time.Hour, userIdle: none, touch: 10 * time.Minute},
		{name: "already cold", fanned: 3 * time.Hour, userIdle: none, touch: 61 * time.Minute},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			idx, err := session.NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = idx.Close() })
			idx.Upsert(session.SessionIndexEntry{SessionKey: leaf, CreatedAt: now.Add(-tc.fanned), SessionType: session.SessionTypeDepth, Status: session.SessionStatusActive})
			idx.TouchCacheTouch(leaf, now.Add(-tc.touch))
			if tc.userIdle != none {
				idx.TouchUserActivity(leaf, now.Add(-tc.userIdle))
			}
			r := &Runner{
				log:          log.NewComponentLogger("keepalive:test"),
				agentID:      "test",
				kaCfg:        config.ResolvedKeepalive{Enabled: true, Interval: "55m", WarmOpenAppChats: !tc.warmOff, MaxUserIdle: "96h"},
				sessionIndex: idx,
				cacheTTL:     time.Hour,
				agent:        &fakeBackgroundAgent{sessionKeyFn: func() string { return chat }},
				openChatSessionsFn: func() []string {
					if tc.noChats {
						return nil
					}
					return []string{chat}
				},
				openLeavesFn: func() map[string]time.Time {
					if tc.notOpen {
						return nil
					}
					return map[string]time.Time{leaf: now.Add(-tc.fanned)}
				},
			}
			targets, why := r.keepaliveTargetsAt(55*time.Minute, now)
			if got := slices.Contains(targets, leaf); got != tc.want {
				t.Errorf("leaf warmed = %v, want %v (targets %v, why %q)", got, tc.want, targets, why)
			}
			if !slices.Contains(r.keepaliveCandidates(), chat) {
				t.Errorf("candidates %v lost the chat %s", r.keepaliveCandidates(), chat)
			}
		})
	}
}
