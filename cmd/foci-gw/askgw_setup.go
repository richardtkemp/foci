package main

import (
	"time"

	"foci/internal/app"
	"foci/internal/askgw"
	"foci/internal/config"
	"foci/internal/platform"
	"foci/internal/route"
)

func setupAskgw(cfg *config.Config, agents *agentRegistry, connMgr platform.ConnectionManager) *askgw.Server {
	if !cfg.Askgw.Enabled {
		return nil
	}

	// An id from the startup config (or a client that has not seen a live
	// rename) resolves through gwAgentRenames to the id it runs under (#2787).
	resolveAgent := func(frameAgent string) string {
		if frameAgent != "" {
			return gwAgentRenames.resolve(frameAgent)
		}
		if cfg.Askgw.DefaultAgent != "" {
			return gwAgentRenames.resolve(cfg.Askgw.DefaultAgent)
		}
		if cfg.MasterAgent != "" {
			return gwAgentRenames.resolve(cfg.MasterAgent)
		}
		if inst, ok := agents.Default(); ok {
			return inst.id
		}
		return ""
	}

	resolveSession := func(frameAgent string) (agentID, sessionKey string) {
		agentID = resolveAgent(frameAgent)
		if agentID == "" {
			return "", ""
		}
		inst, _ := agents.Get(agentID)
		if inst == nil {
			return agentID, ""
		}
		sk := defaultSessionKeyFor(inst.ag, agentID)
		return agentID, sk
	}

	cancelPrompt := func(msgID, finalText string) {
		if err := closeApprovalPrompt(msgID, finalText); err != nil {
			askgwLog.Warnf("cancel prompt %s: %v", msgID, err)
		}
	}

	// editMessage renders a `notify` frame onto the answered ask's own
	// message, in place — same session-aware edit preference the compaction
	// notify path uses (agent_platforms.go): SessionNotifier where the
	// transport supports per-session edits (Telegram/Discord), else a plain
	// ButtonSender edit (app, already session-bound via its connection).
	editMessage := func(agentID, sessionKey, msgID, text string) bool {
		conn := connMgr.ForSessionOrPrimary(sessionKey, agentID)
		if conn == nil {
			return false
		}
		if sn, ok := conn.(platform.SessionNotifier); ok {
			return sn.EditNotificationInSession(sessionKey, msgID, text) == nil
		}
		if bs, ok := conn.(platform.ButtonSender); ok {
			return bs.EditMessageText(msgID, text) == nil
		}
		return false
	}

	// notifyFallback posts a standalone message when editMessage can't
	// (platform msgID unknown, or the edit itself failed).
	notifyFallback := func(agentID, sessionKey, text string) {
		route.NotifySessionChat(connMgr, agentID, sessionKey, text)
	}

	timeout := time.Duration(cfg.Askgw.DefaultTimeoutSecs) * time.Second

	srv, err := askgw.NewServer(askgw.ServerDeps{
		SocketPath:     cfg.Askgw.SocketPath,
		AllowedUIDs:    cfg.Askgw.AllowedUIDs,
		MaxFrameBytes:  cfg.Askgw.MaxFrameBytes,
		DefaultTimeout: timeout,
		Group:          cfg.Askgw.ResolvedGroup(),
		Present:        askgwPresentFn(app.PresentAskgwPrompt, connMgr),
		EditMessage:    editMessage,
		NotifyFallback: notifyFallback,
		CancelPrompt:   cancelPrompt,
		ResolveSession: resolveSession,
	})
	if err != nil {
		askgwLog.Errorf("config error: %v", err)
		return nil
	}
	if err := srv.Start(); err != nil {
		askgwLog.Errorf("failed to start: %v", err)
		return nil
	}
	return srv
}
