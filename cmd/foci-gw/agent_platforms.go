package main

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"foci/internal/agent"
	"foci/internal/app"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/log"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/route"
	"foci/internal/session"
	"foci/internal/tempdir"
	"foci/internal/tools"
)

var (
	agentLog     = log.NewComponentLogger("agent")
	askLog       = log.NewComponentLogger("ask")
	askgwLog     = log.NewComponentLogger("askgw")
	bitwardenLog = log.NewComponentLogger("bitwarden")
	branchLog    = log.NewComponentLogger("branch")
	configLog    = log.NewComponentLogger("config")
	httpLog      = log.

		// wireAgentPlatformCallbacks wires notification callbacks from the agent to all
		// platform connections. Uses the Messaging facade for fan-out — zero platform-specific types.
		NewComponentLogger("http")
	keepaliveLog = log.NewComponentLogger("keepalive")
	ledgerLog    = log.NewComponentLogger("ledger")
	mainLog      = log.NewComponentLogger("main")
	modelinfoLog = log.NewComponentLogger("modelinfo")
	nudgeLog     = log.NewComponentLogger("nudge")
	remindLog    = log.NewComponentLogger("remind")
	keepLog      = log.NewComponentLogger("tempkeep")
	securityLog  = log.NewComponentLogger("security")
	setupLog     = log.NewComponentLogger(

		// Register ALL platform connections with agent
		"setup")
	startupLog             = log.NewComponentLogger("startup")
	testharness_controlLog = log.NewComponentLogger("testharness_control")
	warningLog             = log.NewComponentLogger(

		// broadcastNotify fans a notice out to every live connection for this
		// agent (route.Broadcast — the delivery set behind PolicyBroadcast).
		"warning")
)

func wireAgentPlatformCallbacks(
	ag *agent.Agent,
	acfg config.AgentConfig,
	resolvedLive *config.LiveValue[*config.ResolvedAgentConfig],
	connMgr platform.ConnectionManager,
	sessionIndex *session.SessionIndex,
) {

	for i, conn := range connMgr.AllForAgent(acfg.ID) {
		ag.AddPlatform(fmt.Sprintf("platform-%d", i), conn)
	}

	broadcastNotify := func(text string) {
		for _, conn := range route.Broadcast(connMgr, acfg.ID) {
			conn.SendNotification(text)
		}
	}

	// Cache bust alert (#2933): every booked call's cache read is checked
	// (accounting/cachewatch.go); a bust is posted to the session's chat, else
	// up the family tree, else the default chat. [notify] cache_bust_notify is
	// read at each bust, so the setting is live. The same gate keeps the bust's
	// WARN line out of every chat warning queue when the key is off (#3161).
	cacheBustOn := cacheBustNotifyLive(resolvedLive)
	registerCacheAlert(acfg.ID, newCacheAlertSink(backendPromptDeps{
		ag: ag, connMgr: connMgr, sessionIdx: sessionIndex, agentID: acfg.ID,
		live:           depthSessionLive,
		owner:          tools.SpawnBranchOwner,
		defaultSession: func() string { return defaultSessionKeyFor(ag, acfg.ID) },
	}, cacheBustOn), cacheBustOn)

	// Usage hold (#2491): each agent posts its own start/end notice in each
	// of its chats whose session is on the account (#3186): the default
	// chat and the open app chats, the chats quiet-hours compaction and the
	// hold's compaction consider.
	ag.UsageHoldNotifyFunc = func(sessionKey, text string) {
		route.NotifySessionChat(connMgr, acfg.ID, sessionKey, text)
	}
	ag.ChatSessionsFunc = func() []string {
		return append([]string{defaultSessionKeyFor(ag, acfg.ID)}, app.OpenSessionsForAgent(acfg.ID)...)
	}

	// Rate limit — broadcast to every surface
	ag.RateLimitFunc.Add(func(resetTime time.Time) {
		broadcastNotify(fmt.Sprintf("⚡ Rate limited (resets %s).", resetTime.Format(time.Kitchen)))
	})

	// Queued-turn notice (#2281) — the chat whose session must wait for a
	// turn-limit slot is told so (SessionNotifier where supported, so a
	// non-default Telegram/Discord DM gets it in its own chat). The inbox
	// fires this in its own goroutine, so a slow platform never stalls a
	// worker.
	ag.TurnQueuedNotifyFunc = func(sessionKey, text string) {
		route.NotifySessionChat(connMgr, acfg.ID, sessionKey, text)
	}

	// Refused typed answer (#2762) — the chat that typed it is told that the
	// backend prompt did not get the answer and is still waiting.
	ag.PromptAnswerRefusedNotifyFunc = func(sessionKey, text string) {
		route.NotifySessionChat(connMgr, acfg.ID, sessionKey, text)
	}

	// Context near full (#1306) — a system message in the session's own chat
	// when a turn leaves the context at 95% of the full window.
	ag.ContextNearFullNoticeFunc = func(sessionKey, text string) {
		sendSystemNotice(connMgr, acfg.ID, sessionKey, text)
	}

	// Message info (#2992): how each app message reached the agent, as the
	// inbox and turn transport decided it.
	ag.OnInputDelivery = func(_ string, refs []delegator.InputRef, outcome, turnID string, at time.Time) {
		for _, r := range refs {
			app.RecordMessageDelivery(r.ConversationID, r.MessageID, outcome, turnID, at)
		}
	}

	// Max tokens — broadcast to every surface
	ag.MaxTokensWarnFunc.Add(func(warn string) {
		broadcastNotify("⚠️ " + warn)
	})

	// Task list notify — per-platform resolution.
	ag.TaskListNotifyFunc.Add(func(sk, msg string) {
		if c := connMgr.ForSession(sk); c != nil {
			if resolvedLive.Load().PlatformNotify(c.PlatformName()).TaskListNotify {
				c.SendNotification(msg)
			}
		} else {
			for _, conn := range connMgr.AllForAgent(acfg.ID) {
				if resolvedLive.Load().PlatformNotify(conn.PlatformName()).TaskListNotify {
					conn.SendNotification(msg)
				}
			}
		}
	})

	// Compaction notify — per-platform resolution.
	// Start notifications use SendNotificationDirect to bypass turn buffering
	// so ⏳ arrives before the compaction completes (not batched with ✅).
	// The msg ID is stored so the completion notification can edit in-place.
	var compactionMsgIDs sync.Map // sessionKey → msgID string
	ag.CompactionStartFunc.Add(func(sk, msg string) {
		// Route to the connection owning THIS session, not a blind broadcast to the
		// default chat. ForSessionOrPrimary is platform-aware (returns the owning
		// platform's primary even for a non-default user), and a SessionNotifier
		// delivers to that user's chat rather than the default one (#911).
		c := connMgr.ForSessionOrPrimary(sk, acfg.ID)
		if c == nil || !resolvedLive.Load().PlatformNotify(c.PlatformName()).CompactionNotify {
			return
		}
		var msgID string
		if sn, ok := c.(platform.SessionNotifier); ok {
			msgID = sn.SendNotificationToSession(sk, msg)
		} else {
			msgID = c.SendNotificationDirect(msg)
		}
		if msgID != "" {
			compactionMsgIDs.Store(sk, msgID)
		}
	})
	ag.CompactionNotifyFunc.Add(func(sk, msg, summary string) {
		c := connMgr.ForSessionOrPrimary(sk, acfg.ID)
		if c == nil || !resolvedLive.Load().PlatformNotify(c.PlatformName()).CompactionNotify {
			return
		}
		// Try to edit the ⏳ start message in-place rather than sending a new one.
		// The edit must target the SESSION's chat (#911): editing in the default
		// chat would hit the wrong chat and Telegram would reject the msgID.
		if rawID, ok := compactionMsgIDs.LoadAndDelete(sk); ok {
			msgID := rawID.(string)
			// A summary is available and the connection supports attaching it
			// (currently app-only) — attach it to the existing message so the
			// client can render a tappable "view summary" chit. Falls through
			// to the plain edit below on failure (unknown/consumed msgID, etc).
			if summary != "" {
				if da, ok := c.(platform.DetailAttacher); ok {
					if err := da.AttachDetail(msgID, msg, summary); err == nil {
						agentLog.Debugf("compaction detail attached for session=%s msgID=%s", sk, msgID)
						return
					}
					agentLog.Debugf("compaction detail attach failed for session=%s msgID=%s, falling back to plain edit", sk, msgID)
				}
			}
			if sn, ok := c.(platform.SessionNotifier); ok {
				if err := sn.EditNotificationInSession(sk, msgID, msg); err == nil {
					agentLog.Debugf("compaction edit delivered for session=%s msgID=%s", sk, msgID)
					return
				}
				agentLog.Debugf("compaction edit failed for session=%s msgID=%s, falling back to new message", sk, msgID)
			} else if bs, ok := c.(platform.ButtonSender); ok {
				if err := bs.EditMessageText(msgID, msg); err == nil {
					agentLog.Debugf("compaction edit delivered for session=%s msgID=%s", sk, msgID)
					return
				}
				agentLog.Debugf("compaction edit failed for session=%s msgID=%s, falling back to new message", sk, msgID)
			}
		}
		// Fallback: send as a new message, session-aware where supported.
		if sn, ok := c.(platform.SessionNotifier); ok {
			sn.SendNotificationToSession(sk, msg)
		} else {
			c.SendNotification(msg)
		}
	})

	// Compaction debug — per-platform resolution.
	ag.CompactionDebugFunc.Add(func(sk, summary string) {
		c := connMgr.ForSession(sk)
		if c == nil {
			c = connMgr.Primary(acfg.ID)
		}
		if c == nil {
			return
		}
		if !resolvedLive.Load().PlatformNotify(c.PlatformName()).CompactionDebug {
			return
		}
		f, err := tempdir.Create("compaction-summary-*.md")
		if err != nil {
			agentLog.Warnf("compaction debug: create temp file: %v", err)
			return
		}
		if _, err := f.WriteString(summary); err != nil {
			_ = f.Close()
			_ = os.Remove(f.Name())
			agentLog.Warnf("compaction debug: write temp file: %v", err)
			return
		}
		_ = f.Close()
		if err := c.SendDocument(f.Name(), ""); err != nil {
			agentLog.Warnf("compaction debug: send document: %v", err)
		}
		_ = os.Remove(f.Name())
	})

	// Session activity tracking
	if sessionIndex != nil {
		ag.OnActivity.Add(func(sk string) { sessionIndex.TouchActivity(sk) })
	}
}

// sessionBranchAdapter implements tools.SessionBrancher, routing forks through
// Agent.ForkSession (backend fork vs API branch) and session paths through the store.
type sessionBranchAdapter struct {
	store *session.Store
	ag    func() *agent.Agent
}

func (a *sessionBranchAdapter) ForkSession(ctx context.Context, parentKey string, opts tools.BranchOptions) (string, bool, error) {
	return a.ag().ForkSession(ctx, parentKey, session.BranchOptions{
		NoResetHook:         opts.NoResetHook,
		Persistent:          opts.Persistent,
		BranchType:          opts.BranchType,
		OrientationTemplate: opts.OrientationTemplate,
		Opening:             opts.Opening,
	})
}

func (a *sessionBranchAdapter) SessionPath(key string) (string, error) {
	return a.store.SessionPath(key)
}

// NewSpawnConversation implements tools.SpawnConversations (#2984): an API
// one-shot's conversation file is a fresh "spawn" branch of its parent, so it
// is an ordinary append-only session file.
func (a *sessionBranchAdapter) NewSpawnConversation(parent string) (string, error) {
	return a.store.CreateBranchWithOptions(parent, session.BranchOptions{
		NoResetHook: true,
		BranchType:  "spawn",
		Fresh:       true,
	})
}

// AppendSpawnConversation implements tools.SpawnConversations.
func (a *sessionBranchAdapter) AppendSpawnConversation(key string, msgs []provider.Message) error {
	return a.store.For(key).AppendAll(key, msgs)
}

// LoadSpawnConversation implements tools.SpawnConversations. The branch is
// fresh (branch point 0), so its own file is its whole conversation.
func (a *sessionBranchAdapter) LoadSpawnConversation(key string) ([]provider.Message, error) {
	return a.store.Load(key)
}

// ResetSpawnConversation implements tools.SpawnConversations (#2988): the
// unreadable file is rotated to an archive beside it and an empty one, with
// the same branch_meta (its first line, written at creation), takes its
// place under the same key.
func (a *sessionBranchAdapter) ResetSpawnConversation(key string) error {
	return a.store.For(key).Replace(key, nil)
}
