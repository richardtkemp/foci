package main

import (
	"context"
	"path/filepath"
	"sync"

	"foci/internal/agent"
	"foci/internal/command"
	"foci/internal/compaction"
	"foci/internal/config"
	"foci/internal/log"
	mcpkg "foci/internal/mcp"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/route"
	"foci/internal/skills"
	"foci/internal/suggestion"
	"foci/internal/timeutil"
	"foci/internal/tools"
	"foci/internal/workspace"
	"foci/shared/prompts"
)

// connResolver returns a platform.ConnResolver — a thunk that re-resolves the
// live connection for (sessionKey, agentID) every time it is called. Interactive
// prompts (ask, permission/AskUserQuestion) store this rather than a connection
// captured up front, so a callback registered now stays correct across the
// connection coming and going: a platform reconnect, or a restart where a
// persisted prompt is re-registered before the platform connection is back up.
// Resolving lazily at fire time is the same pattern the notify path already uses
// (see newSessionNotifyFn); this is the canonical default-chat builder — the
// session-chat counterpart is sessionChatResolver, and which prompt uses which
// is: permission/approval prompts and askgw go through this one (the default
// chat, Dick's 2026-10-09 ruling), questions the agent asks its own user (the
// ask tool, backend AskUserQuestion/elicitation/opencode question) go through
// sessionChatResolver (#2275).
func connResolver(connMgr platform.ConnectionManager, sessionKey, agentID string) platform.ConnResolver {
	return func() platform.Connection {
		return connMgr.ForSessionOrPrimary(sessionKey, agentID)
	}
}

// sessionChatResolver is connResolver's session-chat counterpart: the thunk it
// returns re-resolves the live connection for (sessionKey, agentID) on every
// call and, when that connection can address a SPECIFIC session's chat
// (platform.SessionButtonSender — Telegram/Discord), wraps it so the three
// ButtonSender operations post to and edit in the asking session's chat
// instead of the connection's default one. A question the agent asks its own
// user must land in that user's chat: on a shared primary bot the default chat
// belongs to someone else, and a typed answer only feeds the session it is
// typed into (#2275).
//
// A connection without SessionButtonSender (the app, already session-bound) is
// returned UNCHANGED, so its other prompt capabilities
// (InteractiveHeaderSetter, InteractiveRemover, BatchButtonSender) keep working
// exactly as today. Like connResolver, resolution stays lazy: the resolver is
// re-invoked at edit time (cancel/expiry), never captured up front.
func sessionChatResolver(connMgr platform.ConnectionManager, sessionKey, agentID string) platform.ConnResolver {
	return func() platform.Connection {
		conn := connMgr.ForSessionOrPrimary(sessionKey, agentID)
		if conn == nil {
			return nil
		}
		if sb, ok := conn.(platform.SessionButtonSender); ok {
			return &sessionChatConn{Connection: conn, sb: sb, sessionKey: sessionKey}
		}
		return conn
	}
}

// sessionChatConn adapts a platform.SessionButtonSender connection so its
// ButtonSender methods address the chat owning sessionKey (see
// sessionChatResolver); every other Connection method forwards unchanged.
//
// It deliberately forwards only the Connection surface: Telegram and Discord
// implement none of the other optional prompt interfaces
// (InteractiveHeaderSetter, InteractiveRemover, BatchButtonSender,
// DetailAttacher are app-only today), so the wrapper hides no capability. If a
// chat platform ever implements one of those, this wrapper must forward it
// too or that capability is silently lost on the wrapped path.
type sessionChatConn struct {
	platform.Connection
	sb         platform.SessionButtonSender
	sessionKey string
}

func (c *sessionChatConn) SendTextWithButtons(text string, buttons []platform.ButtonChoice, callbackPrefix string) (string, error) {
	return c.sb.SendTextWithButtonsToSession(c.sessionKey, text, buttons, callbackPrefix)
}

func (c *sessionChatConn) EditMessageText(msgID, text string) error {
	return c.sb.EditMessageTextInSession(c.sessionKey, msgID, text)
}

func (c *sessionChatConn) EditMessageWithButtons(msgID, text string, buttons []platform.ButtonChoice, callbackPrefix string) error {
	return c.sb.EditMessageWithButtonsInSession(c.sessionKey, msgID, text, buttons, callbackPrefix)
}

// The session-addressed surface forwards too, so the wrapper itself satisfies
// platform.SessionButtonSender and callers that ask "does this connection
// address chats?" (e.g. the prompt-attachment routing) get the same answer as
// for the raw connection.
func (c *sessionChatConn) SendTextWithButtonsToSession(sessionKey, text string, buttons []platform.ButtonChoice, callbackPrefix string) (string, error) {
	return c.sb.SendTextWithButtonsToSession(sessionKey, text, buttons, callbackPrefix)
}

func (c *sessionChatConn) EditMessageTextInSession(sessionKey, msgID, text string) error {
	return c.sb.EditMessageTextInSession(sessionKey, msgID, text)
}

func (c *sessionChatConn) EditMessageWithButtonsInSession(sessionKey, msgID, text string, buttons []platform.ButtonChoice, callbackPrefix string) error {
	return c.sb.EditMessageWithButtonsInSession(sessionKey, msgID, text, buttons, callbackPrefix)
}

// sharedAgentSetup holds resolved config and helpers shared by both the
// traditional API agent path and the delegated transport path.
type sharedAgentSetup struct {
	p                setupParams
	promptSearchDirs []string
	groupResolver    *config.GroupResolver
	// wakeScheduleFn is the agent's scheduled-wake callback, built once
	// transport-independently in setupAgent. Nil when reminderStore is nil
	// (reminder support disabled). Used by both transports to register the
	// remind tool into their respective registries.
	wakeScheduleFn tools.ScheduleWakeFn
	// wakeCancelFn cancels a pending wake by id. Built alongside
	// wakeScheduleFn and nil under the same condition — a scheduled wake is
	// an in-process timer, so cancelling requires the scheduler that owns it.
	wakeCancelFn tools.CancelWakeFn
}

// resolveSharedSetup performs the common preamble for all agent types:
// config resolution, prompt search dirs, and group resolver creation.
func resolveSharedSetup(p setupParams) *sharedAgentSetup {
	p.resolved = config.Resolve(p.cfg, p.acfg)       // static-cfg:ignore: the definition site — this IS the initial snapshot resolvedLive wraps
	p.resolvedLive = config.NewLiveValue(p.resolved) // static-cfg:ignore: the definition site — see comment above

	promptSearchDirs := []string{
		filepath.Join(p.acfg.Workspace, "prompts"),
		filepath.Join(filepath.Dir(p.acfg.Workspace), "shared", "prompts"),
	}

	// Delegated agents (claude-code, etc.) route all LLM work through the
	// backend and never resolve a model group — so they get no resolver at all.
	// A nil groupResolver cascades cleanly: configureAPI never runs for them,
	// command/tool deps see nil (their call sites are nil-guarded), and the
	// prompt-diff command runs as a RunBatch on the agent's backend. Building one
	// here would also trip the resolver's no-API-agent guard on every use.
	var groupResolver *config.GroupResolver
	if !p.acfg.IsDelegated() {
		groupResolver = config.NewGroupResolver(p.resolved.Groups, p.modelsOf(), p.cfg.HasAPIAgent()) // static-cfg:ignore: initial construction only — live edits arrive via GroupResolver.Update(), registered per-agent in registerLiveAppliers (liveapply.go)
	}

	return &sharedAgentSetup{
		p:                p,
		promptSearchDirs: promptSearchDirs,
		groupResolver:    groupResolver,
	}
}

// newAgent creates an Agent struct with fields common to all agent types.
// Caller sets path-specific fields (Client, Tools, DelegatedManager, etc.) before
// calling finalize.
func (s *sharedAgentSetup) newAgent() *agent.Agent {
	acfg := s.p.acfg
	return &agent.Agent{
		Log:               log.NewComponentLogger("agent:" + acfg.ID),
		Sessions:          s.p.sessions,
		Reminders:         s.p.reminderStore,
		TaskListStore:     s.p.taskListStore,
		TodoStore:         s.p.todoStore,
		ScratchpadStore:   s.p.scratchpadStore,
		AgentID:           acfg.ID,
		Workspace:         acfg.Workspace,
		SessionIndex:      s.p.sessionIndex,
		MessageTransforms: agent.CompileTransforms(resolveMessageTransforms(acfg, s.p.cfg)),
		PromptSearchDirs:  s.promptSearchDirs,
		// These all have live getters (reflection()/keepalive()/
		// backgroundConfig()/maintenance()/effectiveShowToolCalls()/statusline())
		// that prefer LiveConfigFn when set; these static fields are only the
		// nil-LiveConfigFn fallback for direct-constructed agents (tests).
		Reflection:      s.p.resolved.Reflection,  // static-cfg:ignore: fallback, LiveConfigFn takes over — see comment above
		Keepalive:       s.p.resolved.Keepalive,   // static-cfg:ignore: fallback, LiveConfigFn takes over — see comment above
		Background:      s.p.resolved.Background,  // static-cfg:ignore: fallback, LiveConfigFn takes over — see comment above
		Maintenance:     s.p.resolved.Maintenance, // static-cfg:ignore: fallback, LiveConfigFn takes over — see comment above
		DefaultPlatform: s.p.cfg.DefaultPlatformFor(s.p.acfg.ID),
		ShowToolCalls:   resolveShowToolCalls(s.p.resolved), // static-cfg:ignore: see comment above
		Statusline:      s.p.resolved.Display.Statusline,    // static-cfg:ignore: see comment above
	}
}

// configureUniversal sets agent fields that apply to both API and delegated
// agents: compaction, warning queue, model defaults, and
// turn-lock warning threshold. Call this after newAgent() and before the
// transport-specific configuration (configureAPI / configureDelegated).
func configureUniversal(ag *agent.Agent, p setupParams, compactor *compaction.Compactor) {
	// CompactionHandoffMsg/ReloadOnCompact/TurnLockWarnThreshold have no live
	// getter yet — genuinely restart-required, a candidate for a future pass.
	// (CompactionSummaryPrompt is no longer a config field: it resolves per-turn
	// from the agent's prompts dir via prompts.ResolvePrompt — see
	// agent.compactionSummaryPrompt.)
	cpc := p.resolved.Compaction // static-cfg:ignore: see comment above
	bc := p.resolved.Behavior    // static-cfg:ignore: see comment above

	ag.Compactor = compactor
	ag.CompactionHandoffMsg = cpc.CompactionHandoffMsg
	ag.ReloadOnCompact = cpc.ReloadOnCompact
	ag.TurnLockWarnThreshold = parseDurationDefault(bc.TurnLockWarnThreshold, 0)
	ag.ModelDefaultsFn = modelDefaultsFn(p.modelsFn())

	// Turn limits (#2281): the per-agent cap from the resolved behavior
	// cascade; the gateway-wide cap is the one shared limiter built in main.
	// Both nil when their limit is 0 (unlimited) — the inbox then takes no
	// slot at all.
	ag.TurnLimit = agent.NewTurnLimiter(bc.MaxConcurrentTurns) // static-cfg:ignore: sizes a FIFO semaphore at start-up, can't be live-resized
	ag.GlobalTurnLimit = p.globalTurnLimit

	// Reset lifecycle: orientation template resolver (closed over config for lazy resolution).
	resetOrientPath := config.DerefStr(config.First(p.acfg.Sessions.BranchOrientationHeadlessPrompt, p.cfg.Sessions.BranchOrientationHeadlessPrompt))
	resetSearchDirs := ag.PromptSearchDirs
	ag.ResetOrientTemplateFn = func() string {
		return prompts.ResolveOrientationTemplate(resetOrientPath, false, resetSearchDirs...)
	}
	ag.CanRunBackground = p.resolved.Background.CanRunBackground // static-cfg:ignore: fallback, LiveConfigFn takes over (bucket B)

	// Pre-compaction reflection (#3088). Registered here, for every
	// transport: it once sat in configureAPI only, so no delegated agent
	// (claude-code, codex, opencode) ran it from March to November 2026.
	// The orientation template resolves when the hook fires, the same way
	// as the reset path's (ResetOrientTemplateFn above).
	ag.CompactionMemoryFunc.Add(func(ctx context.Context, sessionKey string) {
		ag.FireCompactionMemory(ctx, sessionKey, ag.ResetOrientTemplateFn())
	})

	setupWarningQueue(ag, p.resolved, p.cfg) // static-cfg:ignore: queues hold their own live state, reconfigured via liveApplyWarningAddrs (#1225)
}

// finalizeParams holds optional values for finalize. Nil/zero fields are
// safe — finalize skips the corresponding setup. API agents populate all
// fields; delegated agents populate bootstrap + skillRegistry + skillsDirs
// and leave the API-only tool/client fields nil.
type finalizeParams struct {
	bootstrap           *workspace.Bootstrap
	registry            *tools.Registry // nil for delegated agents
	skillRegistry       *skills.Registry
	serverTools         []provider.ToolDef      // nil for delegated agents
	client              provider.Client         // nil for delegated agents
	clientProvider      provider.ClientProvider // nil for delegated agents
	fallbackFn          provider.FallbackFunc   // nil for delegated agents
	fallback            *liveFallback           // fallbackFn's resolver, swapped live (#3439); nil for delegated agents
	compactionThreshold float64                 // 0 for delegated agents
	tmuxTool            *tools.Tool             // nil for delegated agents
	tmuxClearAll        func()                  // nil for delegated agents
	tmuxWatchCount      func() int              // nil for delegated agents
	ttsRepls            map[string]string       // nil for delegated agents
	mcpManager          *mcpkg.Manager          // nil for delegated agents
	skillsDirs          *skills.LiveDirs
}

// suggestionCommandDispatcher adapts runAgentCommand — the dispatch core
// POST /command and the deferred sweep use — to a suggestion action press. The
// reply is rendered through command.Response.DisplayText, the one renderer
// every platform command-reply path uses, so a command that answers in
// Parts (e.g. /config) shows its full output on the press edit instead of
// being flattened to "Done".
func suggestionCommandDispatcher(cmds *command.Registry, cc command.CommandContext, connMgr platform.ConnectionManager, agentID string) suggestion.CommandDispatcher {
	return func(ctx context.Context, sessionKey, line string) (string, bool) {
		resp, ok := runAgentCommand(ctx, cmds, cc, connMgr, agentID, sessionKey, line)
		return resp.DisplayText(), ok
	}
}

// skillsReloadFn returns the agent's ReloadSystemFn: re-load the skills from
// disk and render the prompt block. It reads ld on every call, so a live
// extra_dirs edit (#2657, liveApplySkillsAddrs) takes effect at the next
// reload — the delegated session start (SystemPromptFunc).
func skillsReloadFn(ld *skills.LiveDirs, workspace string) func() ([]provider.SystemBlock, int) {
	return func() ([]provider.SystemBlock, int) {
		reg := skills.LoadDirs(ld.Get())
		if reg.Len() == 0 {
			return nil, 0
		}
		return []provider.SystemBlock{{Type: "text", Text: reg.SystemBlock(workspace)}}, reg.Len()
	}
}

// finalize performs the common postamble: nudge rules, slash commands,
// server-originated suggestion sender, platform connections, nudge init, and
// instance assembly.
func (s *sharedAgentSetup) finalize(ag *agent.Agent, fp finalizeParams) *agentInstance {
	acfg := s.p.acfg
	p := s.p

	// Bootstrap — needed by both API (system prompt) and delegated (slash commands, /reset).
	ag.Bootstrap = fp.bootstrap

	// Reload lifecycle: skills/extra-blocks reload callback.
	if fp.skillsDirs != nil {
		reloadSkillsDirs := fp.skillsDirs
		ag.ReloadSystemFn = skillsReloadFn(reloadSkillsDirs, acfg.Workspace)
		ag.SkillDirs = reloadSkillsDirs
		notifyAgentID := acfg.ID
		ag.SkillChangeNotify = func(sessionKey, skillName, markdown string) {
			sendSkillGitReport(p.connMgr, notifyAgentID, sessionKey, skillName, markdown)
		}
		// Non-git-repo skill dirs keep the exact pre-#1404 plain-text path —
		// see skills.SplitByGitRepo / detectAndNotifySkillChanges.
		ag.SkillChangeNotifyText = func(sessionKey, text string) {
			route.NotifySessionChat(p.connMgr, notifyAgentID, sessionKey, text)
		}
	}

	// Nudge system.
	wsFileMode, _ := config.ParseFileMode(p.cfg.FileMode)
	setupNudgeSystem(ag, acfg, p.resolved.Nudge, p.sessions, fp.registry, fp.skillRegistry, wsFileMode) // static-cfg:ignore: NudgeConfig has no hot tags yet; NudgeReloadFunc solves a different problem (rules-from-disk reload), see bucket D (7cc4e649)

	// Slash commands.
	var configureFacet func(platform.Connection)
	var displayDefaultsFn func() platform.DisplaySettings
	var platforms []string

	lastMsgStore := command.NewLastMessageStore()
	cmds, cc := registerAgentCommands(cmdRegParams{
		ag:                  ag,
		acfg:                acfg,
		bootstrap:           fp.bootstrap,
		promptSearchDirs:    s.promptSearchDirs,
		compactionThreshold: fp.compactionThreshold,
		cfg:                 p.cfg,
		models:              p.models,
		configPath:          p.configPath,
		sessions:            p.sessions,
		sessionIndex:        p.sessionIndex,
		client:              fp.client,
		clientProvider:      fp.clientProvider,
		store:               p.store,
		bwStore:             p.bwStore,
		startTime:           p.startTime,
		todoStore:           p.todoStore,
		registry:            fp.registry,
		tmuxTool:            fp.tmuxTool,
		skillsDirs:          fp.skillsDirs,
		skillRegistry:       fp.skillRegistry,
		agentListFn:         p.agentListFn,
		startAgentFn:        p.startAgentFn,
		renameAgentFn:       p.renameAgentFn,
		deleteAgentFn:       p.deleteAgentFn,
		plat:                p.plat,
		connMgr:             p.connMgr,
		groupResolver:       s.groupResolver,
		fallbackFn:          fp.fallbackFn,
		resolved:            p.resolved, // static-cfg:ignore: plumbing — still consumed by deliberately-baked display/voice setup; resolvedLive is the live counterpart
		resolvedLive:        p.resolvedLive,
		configureFacet: func(conn platform.Connection) {
			if configureFacet != nil {
				configureFacet(conn)
			}
		},
		displayDefaultsFn: func() platform.DisplaySettings {
			if displayDefaultsFn != nil {
				return displayDefaultsFn()
			}
			return platform.DisplaySettings{}
		},
	}, lastMsgStore)

	// Server-originated suggestions (#1321): a per-agent registry — empty, since
	// no concrete suggestion ships in this change — and the sender later call
	// sites will use (exposed as agentInstance.suggestionSender). A button press
	// dispatches through runAgentCommand, the same dispatch core /command
	// and the deferred sweep use, on the suggestion's own session key; the
	// message resolves through the session-chat resolver so a suggestion lands
	// in the session's own chat (#2275's rule).
	suggestionSender, err := suggestion.NewSender(suggestion.SenderDeps{
		Registry: suggestion.NewRegistry(),
		Index:    p.sessionIndex,
		ConnFor: func(agentID, sessionKey string) platform.ConnResolver {
			return sessionChatResolver(p.connMgr, sessionKey, agentID)
		},
		Dispatch: suggestionCommandDispatcher(cmds, cc, p.connMgr, acfg.ID),
	})
	if err != nil {
		log.Fatalf("agent:"+acfg.ID, "suggestion sender: %v", err)
	}

	// Finalize tools (API agents only).
	if fp.registry != nil {
		fp.registry.FinalizeShellDescription()
		logRegisteredTools(fp.registry, fp.serverTools, acfg.ID)
	}

	// Platform connections.
	if p.plat != nil {
		platResult := setupPlatformConnections(ag, p, cmds, cc, lastMsgStore, fp.ttsRepls, s.promptSearchDirs)
		configureFacet = platResult.configureFacetFn
		displayDefaultsFn = platResult.displayDefaultsFn
		platforms = platResult.platforms
	}

	// Nudge: trigger initial extraction on first message.
	if ag.NudgeReloadFunc != nil {
		var nudgeInitOnce sync.Once
		ag.OnActivity.Add(func(sessionKey string) {
			nudgeInitOnce.Do(func() {
				ag.NudgeReloadFunc()
			})
		})
	}

	inst := &agentInstance{
		id:               acfg.ID,
		ag:               ag,
		cmds:             cmds,
		cc:               cc,
		registry:         fp.registry,
		bootstrap:        fp.bootstrap,
		agentCfg:         acfg,
		resolved:         p.resolvedLive,
		promptSearchDirs: s.promptSearchDirs,
		skillsDirs:       fp.skillsDirs,
		fallback:         fp.fallback,
		models:           p.models,
		tmuxClearAll:     fp.tmuxClearAll,
		tmuxWatchCount:   fp.tmuxWatchCount,
		mcpManager:       fp.mcpManager,
		suggestionSender: suggestionSender,
		platforms:        platforms,
	}
	// testActiveWorkOverride uses -1 as the "unset" sentinel so the
	// periodic HasActiveWorkFn closure can distinguish "test asked for
	// zero" from "test set no override". Production code never reads or
	// writes the override; tests drive it via the control socket.
	inst.testActiveWorkOverride.Store(-1)
	ag.LiveConfigFn = inst.LiveConfig
	return inst
}

// dailyDigestFunc returns the per-session daily-memory digest generator both
// prompt builders use (#2827): the headings of today's and yesterday's
// memory/YYYY-MM-DD.md, for a root chat session of an agent with
// memory.daily_digest on, else "". enabled is read at each call, so the flag
// applies from the next session start (hot:"session"). The builders call it
// once per session start (delegated: SystemPromptFunc; API: the per-session
// cached system blocks), so the text is a snapshot that does not move
// mid-session and bust the prompt cache.
func dailyDigestFunc(workspaceDir string, enabled func() bool) func(sessionKey string) string {
	return func(sessionKey string) string {
		if !enabled() || !workspace.IsUserChatSession(sessionKey) {
			return ""
		}
		return workspace.DailyMemoryDigest(workspaceDir, timeutil.Now())
	}
}
