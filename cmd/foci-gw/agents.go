package main

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"foci/internal/agent"
	"foci/internal/app"
	"foci/internal/command"
	"foci/internal/compaction"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/log"
	mcpkg "foci/internal/mcp"
	"foci/internal/memory"
	"foci/internal/memsearch"
	"foci/internal/periodic"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/secrets"
	"foci/internal/secrets/bitwarden"
	"foci/internal/session"
	"foci/internal/skills"
	"foci/internal/suggestion"

	"foci/internal/tools"
	"foci/internal/tools/shell"
	"foci/internal/voice"
	"foci/internal/workspace"
	"foci/shared/prompts"
)

// agentInstance holds all per-agent state.
type agentInstance struct {
	id               string
	ag               *agent.Agent
	cmds             *command.Registry
	cc               command.CommandContext
	registry         *tools.Registry
	bootstrap        *workspace.Bootstrap
	agentCfg         config.AgentConfig
	resolved         *config.LiveValue[*config.ResolvedAgentConfig] // hot-swappable pre-merged agent+global config; read via LiveConfig()
	promptSearchDirs []string                                       // directories to search for prompt files
	skillsDirs       *skills.LiveDirs                               // skill directories (shared, extra, per-agent) for reload + reflection detection; swapped live by liveApplySkillsAddrs
	tmuxClearAll     func()                                         // clears tmux tool state (watches, owned sessions)
	tmuxWatchCount   func() int                                     // returns number of active tmux watches
	kaRunner         *periodic.Runner                               // keepalive & background work timer
	models           *liveModels                                    // the live [models.*] table this agent's lookups read (#3439); nil = the config's own (tests)
	fallback         *liveFallback                                  // the API agent's model fallback resolver, swapped by the live [groups]/[models] applier (#3439); nil for a delegated agent
	// cancel ends the agent's own context, the parent of every goroutine
	// its build started (periodic runner, warning dispatchers, notifiers):
	// the live stop of this one agent (#2787). nil for a test instance.
	cancel     context.CancelFunc
	mcpManager *mcpkg.Manager // nil if no MCP servers configured
	// suggestionSender posts server-originated suggestions (#1321). Built in
	// shared.finalize with an empty registry — no concrete suggestion ships yet —
	// so this is the exposure point for the first call site (the SR
	// onboarding suggestion, a later ticket). Write-only for now, like bootstrap.
	suggestionSender *suggestion.Sender
	// platforms names every platform the agent has a connection on, including
	// one still connecting in the background (#2043) — the answer to "which
	// platforms is this agent on", which the ConnectionManager (live
	// connections only) cannot give at startup.
	platforms []string

	// periodicRederive recomputes the runner's live-tunable settings from a
	// freshly loaded config (set by setupPeriodic, called from liveapply.go).
	periodicRederive func(*config.Config, config.AgentConfig) periodic.Settings

	// Test-only override fields. Used by the env-gated testharness
	// control socket (see testharness_control.go). Production code never
	// writes these; the periodic closures consult them only when the
	// matching pointer/atomic indicates an override is set. Both fields
	// are accessed concurrently from the periodic-fire goroutine and
	// from the control-socket handler, so use atomics throughout.
	//
	// testActiveWorkOverride: -1 means unset (fall back to tmuxWatchCount),
	// any value ≥ 0 means HasActiveWorkFn should return that value.
	// testCanFireOverride: nil means unset (fall back to
	// CanFireBackgroundOperation), non-nil means CanFireFunc should
	// return its allowed/reason verbatim.
	// stopped: when true the agentResolverFn returns nil for this
	// instance's ID, simulating a stopped bot for session_router /
	// session_notify drop-path testing.
	testActiveWorkOverride atomic.Int64
	testCanFireOverride    atomic.Pointer[testCanFireState]
	stopped                atomic.Bool
}

// LiveConfig returns the agent's current resolved config. It is hot-swapped by
// the config re-resolve applier (liveapply.go), so callers must read through
// it on each use rather than caching the returned pointer — that is what makes
// a field consumed here live-appliable. The returned *ResolvedAgentConfig is an
// immutable snapshot; never mutate it in place.
func (inst *agentInstance) LiveConfig() *config.ResolvedAgentConfig {
	return inst.resolved.Load()
}

// testCanFireState is the override payload for CanFireFunc when set
// via the testharness control socket. Used only by tests.
type testCanFireState struct {
	allowed bool
	reason  string
}

// setupParams holds the shared resources needed by each agent.
type setupParams struct {
	acfg            config.AgentConfig
	cfg             *config.Config
	models          *liveModels // the live [models.*] table (#3439); nil = cfg.Models (tests)
	resolved        *config.ResolvedAgentConfig
	resolvedLive    *config.LiveValue[*config.ResolvedAgentConfig] // hot-swappable; same instance as agentInstance.resolved once finalize() runs
	configPath      string
	clientProvider  provider.ClientProvider
	sessions        *session.Store
	store           *secrets.Store
	bwStore         *bitwarden.Store
	memBackends     map[string]memory.Searcher
	memSources      func() map[string]memory.SourceConfig // the agent's memory sources now (#3337, live); nil = from cfg/acfg (tests)
	convReader      *memory.ConversationReader
	ownIndex        *memsearch.Index // own-material index (#3185); nil = the memory search excludes the asking session's own rows whole
	reminderStore   *memory.ReminderStore
	scratchpadStore *memory.Scratchpad
	todoStore       *memory.TodoStore
	taskListStore   *memory.TaskListStore
	sessionIndex    *session.SessionIndex
	tts             *ttsRegistry
	stt             *sttRegistry // batch and hands-free (#3018) STT, live (#3042)
	braveKey        string
	gwSocketPath    string                    // Unix socket path for same-user CLI auth (injected into child env as FOCI_GW_SOCK)
	skillLoader     *skills.Loader            // shared across all agents so the shared skills dir is scanned/warned once, not once per agent
	globalTurnLimit *agent.TurnLimiter        // gateway-wide user-turn cap (#2281); built ONCE in main from [behavior] max_concurrent_turns_all_agents, same pointer for every agent; nil = unlimited
	liveSessions    *agent.LiveSessionLimiter // gateway-wide live-backend count and cap (#2280); built ONCE in main from [sessions] max_live_sessions, same pointer for every delegated agent; nil in tests = a private limiter per agent

	startTime       time.Time
	ctx             context.Context
	agentListFn     func() []command.AgentInfo
	agentResolverFn func(agentID string) *agentInstance
	// startAgentFn starts an agent /agents new has just written to
	// foci.toml, live (#963). nil = no live start (the wizard then says to
	// /restart).
	startAgentFn func(agentID string) ([]string, error)
	// renameAgentFn carries out /agents rename (#2787). nil = unavailable.
	renameAgentFn command.AgentRenameFn
	// deleteAgentFn carries out /agents delete (#3210). nil = unavailable.
	deleteAgentFn command.AgentDeleteFn
	connMgr       platform.ConnectionManager
	plat          *platform.Messaging
}

// setupAgent wires up a single agent with its own tools, commands, bootstrap, and bot.
// This is the unified entry point for both API and delegated agents.
func setupAgent(p setupParams) *agentInstance {
	acfg := p.acfg

	// --- Shared preamble ---
	shared := resolveSharedSetup(p)
	p = shared.p // p.resolved is now set

	ag := shared.newAgent()

	// Universal configuration (compaction, warnings, model defaults, etc.)
	compactor, compactionThreshold := buildCompactor(p, nil)
	configureUniversal(ag, p, compactor)

	// Wake scheduler is transport-independent: build the goroutine machinery
	// here so both API and delegated transports can register the remind tool
	// into their own registries below. The stored wakes are re-armed after
	// the tools (restorePendingWakes).
	agLazy := func() *agent.Agent { return ag }
	shared.wakeScheduleFn, shared.wakeCancelFn = buildWakeScheduler(agLazy, p.reminderStore, acfg.ID, p.ctx, p.connMgr)

	// Transport-specific configuration
	isDelegated := acfg.IsDelegated()
	var fp finalizeParams
	var ok bool

	if isDelegated {
		if !delegator.IsRegistered(acfg.Backend) {
			log.NewComponentLogger("agent:"+acfg.ID).Errorf("backend %q not registered (missing blank import?)", acfg.Backend)
			return nil
		}
		fp, ok = configureDelegated(ag, p, shared, acfg.Backend, acfg.BackendConfig)
	} else {
		fp, ok = configureAPI(ag, p, shared, compactor)
	}
	if !ok {
		return nil
	}
	// Armed here, run later (agentRestorePhases): an overdue wake fires at
	// once, and its turn must find the chat it delivers to (#3131). The depth
	// manager a fired wake's owner is resolved through (#2647) is built by the
	// tool registration above.
	reminderStore, wakeSchedule := p.reminderStore, shared.wakeScheduleFn
	ag.WakeRestore = func() { restorePendingWakes(reminderStore, acfg.ID, wakeSchedule) }

	fp.compactionThreshold = compactionThreshold
	return shared.finalize(ag, fp)
}

// configureAPI wires up API-specific agent state: model resolution, client,
// tools, bootstrap, streaming, spawn tool, etc. Returns a finalizeParams for
// the shared finalize postamble, and false if setup fails.
func configureAPI(ag *agent.Agent, p setupParams, shared *sharedAgentSetup, compactor *compaction.Compactor) (finalizeParams, bool) {
	acfg := p.acfg
	groupResolver := shared.groupResolver
	promptSearchDirs := shared.promptSearchDirs

	gc := p.resolved.Groups // static-cfg:ignore: initial construction only — a live [groups]/[models] edit reaches the resolvers and the default model through applyAgentModels (live_models.go, #3439)

	// Resolve agent's primary model via the chat call site
	primaryResolved := groupResolver.ResolveCall(config.CallChat)
	if primaryResolved == nil {
		log.NewComponentLogger("agent:" + acfg.ID).Errorf("cannot resolve chat model (agent skipped)")
		return finalizeParams{}, false
	}
	defaultEndpoint := primaryResolved.Endpoint
	defaultFormat := primaryResolved.Format
	resolvedModel := primaryResolved.Developer + "/" + primaryResolved.ModelID
	primaryCacheStrategy := primaryResolved.CacheStrategy
	if primaryCacheStrategy == "" {
		primaryCacheStrategy = "auto"
	}

	// Resolve the API client for this agent's endpoint+format
	client := p.clientProvider.GetClient(defaultEndpoint, defaultFormat)
	if client == nil {
		log.NewComponentLogger("agent:"+acfg.ID).Errorf("endpoint %q unavailable for model %q (format: %s)", defaultEndpoint, primaryResolved.ModelID, defaultFormat)
		return finalizeParams{}, false
	}

	// Fallback resolver for automatic model failover. It lives in a holder
	// the live [groups.fallbacks]/[models.*] applier replaces (#3439), so
	// every consumer holds the one fallbackFn and follows the swap; with no
	// fallbacks configured it reports none, as a nil func did.
	fallback := newLiveFallback(config.NewFallbackResolver(gc.Fallbacks, nil, p.modelsOf()))
	var fallbackFn provider.FallbackFunc = fallback.Func

	// Set fallback on the compactor now that we have the resolved fallbackFn
	if compactor != nil {
		compactor.FallbackFunc = fallbackFn
	}

	connMgr := p.connMgr

	// agLazy closure for tools that need a reference to the agent
	agLazy := func() *agent.Agent { return ag }

	// Per-agent tool registry and supporting services
	registry := tools.NewRegistry()
	notifier := newAsyncNotifier(agLazy, acfg.ID, p.agentResolverFn, p.ctx, connMgr, app.DeliverAgentMessage)
	agentStore := p.store.ForAgent(acfg.ID)

	// Bootstrap and skills — computed before tool registration because the spawn
	// tool needs the bootstrap.
	bs := setupBootstrapAndSkills(p, agentStore)

	blockedPaths := resolveBlockedPaths(acfg, p.cfg)
	if len(blockedPaths) > 0 {
		setupLog.Infof("agent %s: %d blocked write/edit path(s) configured", acfg.ID, len(blockedPaths))
	}
	ttsRepls := voice.MergeReplacements(p.cfg.Voice.TTSReplacements, acfg.Voice.TTSReplacements)
	resolvedLive := p.resolvedLive
	agentTTS := func() voice.TTS {
		vc := resolvedLive.Load().Voice
		return p.tts.Resolve(vc.TTSPreference(), vc.TTSRate, ttsRepls)
	}

	// Register all tools from the single data-driven table (see tool_table.go),
	// which is the one source of truth shared with the delegated exec path.
	out := &toolOutputs{}
	registerTools(&toolDeps{
		p:          p,
		path:       pathAPI,
		registry:   registry,
		agentStore: agentStore,
		notifier:   notifier,
		connMgr:    connMgr,
		agLazy:     agLazy,
		summariser: tools.NewAPISummariser(client, p.clientProvider, groupResolver, fallbackFn, func() int { return p.resolvedLive.Load().Summary.MaxSummaryInputChars }).
			WithRoutingFor(config.RoutingFor(modelDefaultsFn(p.modelsFn()))),
		wakeFn:           shared.wakeScheduleFn,
		wakeCancelFn:     shared.wakeCancelFn,
		sessionNotify:    newSessionNotifyFn(p.agentResolverFn, p.ctx, connMgr, "session_notify", app.DeliverAgentMessage),
		askDeliver:       newAskDeliverFn(p.agentResolverFn, p.ctx, connMgr),
		askUserDeliver:   newAskUserDeliverFn(p.agentResolverFn, p.ctx, connMgr),
		agentTTS:         agentTTS,
		blockedPaths:     blockedPaths,
		skillsDirs:       bs.skillsDirs,
		client:           client,
		groupResolver:    groupResolver,
		fallbackFn:       fallbackFn,
		bootstrap:        bs.bootstrap,
		promptSearchDirs: promptSearchDirs,
		resolvedModel:    resolvedModel,
		defaultFormat:    defaultFormat,
		out:              out,
	})
	ag.AskRouter = out.askRouter
	if out.spawner != nil {
		ag.SpawnAdopt = out.spawner.AdoptSpawns     // #3163: every agent's, before any SpawnRestore
		ag.SpawnRestore = out.spawner.RestoreSpawns // #2589: main runs it once the platforms are up
	}
	if out.depth != nil {
		ag.DepthRestore = out.depth.Restore // #2588: main runs it once the platforms are up
		ag.DepthOnReset = out.depth.OnReset
	}

	// Per-agent environment block, rebuilt per session so the ## Platform block
	// matches the session's messaging platform (resolved from the durable chat
	// claim — see SessionIndex.PlatformForSession) and its content tracks a live config
	// edit. Crontab count is a subprocess spawn (crontab -l), too expensive to
	// re-run per session — captured once from the startup value of
	// Environment.Enabled; a live edit that turns Environment on after startup
	// renders with crontabCount=0 until restart.
	crontabCount := 0
	if p.resolved.Environment.Enabled { // static-cfg:ignore: startup-only gate for an expensive subprocess spawn, see comment above
		crontabCount = countCrontabJobs()
	}
	envSessionIdx := p.sessionIndex
	envAgentID := acfg.ID
	envBlockFunc := func(sessionKey string, spawn bool) string {
		rc := resolvedLive.Load()
		if !rc.Environment.Enabled {
			return ""
		}
		sessionPlatform := envSessionIdx.PlatformForSession(envAgentID, sessionKey)
		return buildEnvironmentAPI(acfg, p.configPath, p.cfg, rc, crontabCount, p.plat.ActivePlatformNames(), shared.promptSearchDirs, sessionPlatform, spawn)
	}

	// API-specific agent fields. Some of these (MaxToolLoops, MaxResultChars,
	// MaxSummaryInputChars, …) are the Bucket-B static-field-as-fallback
	// pattern — LiveConfigFn takes over when set. Others (DuplicateMessages,
	// BatchPartial*, SummaryContext*, MaxImagePixels, AutoSummarise,
	// MaxOutputTokens) have no live getter yet and are genuinely still
	// restart-required — a candidate for a future pass, not fixed here.
	al := p.resolved.Loop    // static-cfg:ignore: see comment above
	sc := p.resolved.Summary // static-cfg:ignore: see comment above

	ag.Client = client
	ag.ClientProvider = p.clientProvider
	ag.Tools = registry
	ag.ServerTools = out.serverTools
	ag.EnvironmentBlockFunc = envBlockFunc
	ag.DailyDigestFunc = dailyDigestFunc(acfg.Workspace, func() bool { return resolvedLive.Load().MemorySearch.DailyDigest })
	ag.AsyncNotifier = notifier
	ag.Model = resolvedModel
	ag.Format = defaultFormat
	ag.Endpoint = defaultEndpoint
	ag.ExtraSystemBlocks = bs.extraSystemBlocks
	ag.CacheStrategy = primaryCacheStrategy
	ag.DuplicateMessages = al.DuplicateMessages
	ag.BatchPartialAssistantMessages = al.BatchPartialAssistantMessages
	ag.BatchPartialJoiner = al.BatchPartialJoiner
	ag.MaxResultChars = sc.MaxResultChars
	ag.ToolResultTempDir = p.cfg.Tools.TempDir
	setupUserShell(ag, p, registry)
	ag.GroupResolver = groupResolver
	ag.FallbackFunc = fallbackFn
	ag.SummaryContextTurns = sc.SummaryContextTurns
	ag.SummaryContextChars = sc.SummaryContextChars
	ag.MaxSummaryChars = sc.MaxSummaryChars
	ag.MaxSummaryInputChars = sc.MaxSummaryInputChars
	ag.MaxImagePixels = sc.MaxImagePixels
	ag.AutoSummarise = sc.AutoSummarise
	ag.MaxToolLoops = al.MaxToolLoops
	ag.MaxOutputTokens = al.MaxOutputTokens
	ag.Streaming = al.Streaming // static-cfg:ignore: fallback, LiveConfigFn takes over — see comment above

	// Post-creation agent configuration (API-specific)
	setupRedaction(ag, p, agentStore)

	// How restored input runs without its platform message: a restart's
	// resume of a cut turn and the queued messages it restores (#2999). The
	// usage hold that also uses it (#2491) follows delegated backends only.
	wireUsageHeldRestore(ag, p.ctx, p.connMgr, acfg.ID, p.agentResolverFn, app.DeliverAgentMessage)

	return finalizeParams{
		bootstrap:      bs.bootstrap,
		registry:       registry,
		skillRegistry:  bs.skillRegistry,
		serverTools:    out.serverTools,
		client:         client,
		clientProvider: p.clientProvider,
		fallbackFn:     fallbackFn,
		fallback:       fallback,
		tmuxTool:       out.tmuxTool,
		tmuxClearAll:   out.tmuxClearAll,
		tmuxWatchCount: out.tmuxWatchCount,
		ttsRepls:       ttsRepls,
		mcpManager:     out.mcpMgr,
		skillsDirs:     bs.skillsDirs,
	}, true
}

// checkFirstRun determines whether a first-run onboarding prompt should be
// injected for an agent. Returns the prompt message if injection is needed,
// empty string otherwise. Uses session index agent_metadata to track completion.
func checkFirstRun(idx *session.SessionIndex, acfg config.AgentConfig) string {
	if idx == nil {
		return ""
	}

	// Already completed — nothing to do
	val, err := idx.GetAgentMetadata(acfg.ID, "first_run_completed")
	if err == nil && val == "true" {
		return ""
	}

	// First run — inject the onboarding prompt
	prompt := prompts.FirstRun()
	if prompt == "" {
		return ""
	}

	mainLog.Infof("agent %s: first run detected, injecting onboarding prompt", acfg.ID)
	return prompt
}

// readAndConsumeWelcomeFile checks for a welcome/changelog file written by
// setup.sh on update. If found, returns the file contents and deletes the file.
// Returns empty string if no file exists or file is empty.
func readAndConsumeWelcomeFile(path string) string {
	if path == "" {
		return ""
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "" // file doesn't exist — normal for non-update starts
	}
	content := strings.TrimSpace(string(data))
	if err := os.Remove(path); err != nil {
		mainLog.Warnf("remove welcome file: %v", err)
	}
	if content == "" {
		return ""
	}

	mainLog.Infof("found welcome file (%d bytes)", len(content))
	return content
}

// buildServerTool constructs an anthropic server tool config map with optional
// max_uses, allowed_domains, and blocked_domains fields.
func buildServerTool(toolType, toolName string, maxUses int, allowed, blocked []string) provider.ToolDef {
	cfg := map[string]interface{}{
		"type": toolType,
		"name": toolName,
	}
	if maxUses > 0 {
		cfg["max_uses"] = maxUses
	}
	if len(allowed) > 0 {
		cfg["allowed_domains"] = allowed
	}
	if len(blocked) > 0 {
		cfg["blocked_domains"] = blocked
	}
	return provider.NewServerTool(cfg)
}

// resolveMessageTransforms merges per-agent and global message transforms.
// Agent rules override matching global rules (by Find pattern); non-matching global rules fall through.
func resolveMessageTransforms(acfg config.AgentConfig, cfg *config.Config) []config.MessageTransform {
	return config.SuperveneSlice(acfg.MessageTransforms, cfg.MessageTransforms,
		func(t config.MessageTransform) string { return t.Find })
}

// resolveBlockedPaths merges per-agent and global blocked paths.
// Agent paths override matching global paths (by Path); non-matching global paths fall through.
func resolveBlockedPaths(acfg config.AgentConfig, cfg *config.Config) []config.BlockedPath {
	return config.SuperveneSlice(acfg.BlockedPaths, cfg.BlockedPaths,
		func(b config.BlockedPath) string { return b.Path })
}

// setupUserShell wires chat "!" commands (#2812): on every backend they run with
// foci's exec code, as the operator user in the workspace, under [tools]
// user_command_timeout (#3045), read live at each run.
func setupUserShell(ag *agent.Agent, p setupParams, registry *tools.Registry) {
	resolvedLive := p.resolvedLive
	cfg := p.cfg
	acfg := p.acfg
	ag.UserShell = &shell.UserRunner{
		Store:          p.store.ForAgent(acfg.ID),
		Bitwarden:      p.bwStore,
		WorkDir:        acfg.Workspace,
		Registry:       registry,
		SpillThreshold: func() int64 { return int64(resolvedLive.Load().Summary.MaxResultChars) },
		SpillTempDir:   cfg.Tools.TempDir,
		ExtraEnv:       execExtraEnv(p),
		Timeout:        userCommandTimeout,
	}
	ag.UserCommandOperators = func(platformID string) []string {
		return config.ResolveOperatorAccess(cfg, acfg, platformID).Users
	}
}
