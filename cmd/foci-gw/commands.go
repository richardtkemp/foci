package main

// commands.go — slash command registration, extracted from setupAgent().
//
// registerAgentCommands creates the command registry for a single agent
// and builds the CommandContext that all commands share.

import (
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"foci/internal/agent"
	"foci/internal/app"
	"foci/internal/command"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/memory"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/secrets"
	"foci/internal/secrets/bitwarden"
	"foci/internal/session"
	"foci/internal/skills"
	"foci/internal/tools"
	"foci/internal/usagelog"
	"foci/internal/workspace"
)

// cmdRegParams holds all dependencies needed for slash command registration.
type cmdRegParams struct {
	// Per-agent state
	ag                  *agent.Agent
	acfg                config.AgentConfig
	bootstrap           *workspace.Bootstrap
	promptSearchDirs    []string
	compactionThreshold float64

	// Shared infrastructure
	cfg            *config.Config
	models         *liveModels // the live [models.*] table (#3439); nil = cfg.Models
	configPath     string
	sessions       *session.Store
	sessionIndex   *session.SessionIndex
	client         provider.Client
	clientProvider provider.ClientProvider
	store          *secrets.Store
	bwStore        *bitwarden.Store
	startTime      time.Time

	// Stores
	todoStore *memory.TodoStore

	// Tools & skills
	registry      *tools.Registry
	tmuxTool      *tools.Tool
	skillsDirs    *skills.LiveDirs
	skillRegistry *skills.Registry

	// Cross-agent
	agentListFn   func() []command.AgentInfo
	startAgentFn  func(agentID string) ([]string, error) // /agents new live start (#963); nil = none
	renameAgentFn command.AgentRenameFn                  // /agents rename live rename (#2787); nil = none
	deleteAgentFn command.AgentDeleteFn                  // /agents delete live delete (#3210); nil = none

	// Platform
	plat              *platform.Messaging
	connMgr           platform.ConnectionManager
	configureFacet    func(platform.Connection)
	displayDefaultsFn func() platform.DisplaySettings

	// Model groups
	groupResolver *config.GroupResolver
	fallbackFn    provider.FallbackFunc

	// Pre-resolved agent+global config
	resolved     *config.ResolvedAgentConfig
	resolvedLive *config.LiveValue[*config.ResolvedAgentConfig]
}

// pprofGate is the process-global live-toggle gate for /debug/pprof/*.
// Seeded from [debug] enable_pprof at startup; toggled at runtime via
// /misc pprof or the /-/pprof admin endpoint.
var pprofGate atomic.Bool

// liveApplyConfigEdit runs the live applier for one /config set or unset
// file edit, so a hot field takes effect without a restart. It is the
// command package's ConfigSetDeps.LiveApplyFn, called after a successful
// write: live=false (no applier) and an error both mean the value takes
// effect only at the next restart, and the chat reply says so (#3243). A
// failed apply is also logged here.
func liveApplyConfigEdit(target config.SetTarget) (bool, error) {
	if gwLiveApply == nil {
		return false, nil // no live-apply registry: nothing was pushed
	}
	section := target.Section
	if section == "agents" { // file target → registry section
		section = "agent"
	}
	live, applyErr := gwLiveApply.Apply(section, target.Key)
	if applyErr != nil {
		configLog.Warnf("%s.%s written but live apply failed (takes effect on restart): %v", section, target.Key, applyErr)
	}
	return live, applyErr
}

// registerAgentCommands creates and populates the command registry for an agent.
func registerAgentCommands(p cmdRegParams, lastMsgStore *command.LastMessageStore) (*command.Registry, command.CommandContext) {
	cmds := command.NewRegistry()

	// Build ConfigSetDeps (needs registry reference for wizard activation)
	configSetDeps := &command.ConfigSetDeps{
		Registry:        cmds,
		ConfigPath:      p.configPath,
		AgentID:         p.acfg.ID,
		AgentIDsFn:      func() []string { return agentIDs(p.agentListFn) },
		SectionsFn:      config.FieldSections,
		FieldsInSection: config.FieldsInSection,
		LookupFn:        config.LookupField,
		SetInFileFn: func(path string, target config.SetTarget, value string) (string, error) {
			fm, _ := config.ParseFileMode(p.cfg.FileMode)
			return config.SetInFile(path, target, value, fm)
		},
		RequestApprovalFn: requestConfigApproval,
		UnsetInFileFn: func(path string, target config.SetTarget) (string, error) {
			fm, _ := config.ParseFileMode(p.cfg.FileMode)
			return config.UnsetInFile(path, target, fm)
		},
		// The command code calls the live applier after each successful
		// write above, so its reply reports the real outcome (#3243).
		LiveApplyFn: liveApplyConfigEdit,
		EffectiveValueFn: func(section, key string) string {
			return config.LookupValue(p.cfg, p.acfg, section, key)
		},
		// /config get <agent> <key> can be asked about ANY running agent, so
		// resolve the agent's row in the startup config by id — the same walk
		// the live appliers do over cfg.Agents (liveapply.go) — and feed it
		// through config.AgentRunningValue, the same running rung the app
		// config editor uses, so the two surfaces cannot disagree. An id
		// with no row yields "" (the running rung is skipped).
		AgentRunningValueFn: func(agentID, key string) string {
			for _, acfg := range p.cfg.Agents {
				if acfg.ID == agentID {
					return config.AgentRunningValue(p.cfg, acfg, key)
				}
			}
			return ""
		},
	}

	// Build SecretsDeps (needs registry reference for wizard activation)
	secretsDeps := &command.SecretsDeps{
		Registry: cmds,
		Store:    p.store,
	}

	// Build AndroidDeps (registry reference for the /android onboarding wizard).
	// MintPairKey reaches the live app hub at call time (#862): a single-use,
	// in-memory pairing key replaces the old persisted master key.
	androidDeps := &command.AndroidDeps{Registry: cmds, MintPairKey: app.MintActivePairKey}

	// Build AgentNewDeps
	cmdFileMode, _ := config.ParseFileMode(p.cfg.FileMode)
	agentNewDeps := &command.AgentNewDeps{
		Registry:    cmds,
		ConfigPath:  p.configPath,
		DefaultsDir: filepath.Join(filepath.Dir(p.acfg.Workspace), "shared"),
		HomeDir:     filepath.Dir(p.acfg.Workspace),
		FileMode:    cmdFileMode,
		ListFn:      p.agentListFn,
		StartAgent:  p.startAgentFn,
		PreFlightFn: func(agentID string) []string {
			if p.plat == nil {
				return nil
			}
			return p.plat.AgentPreFlight(agentID)
		},
		ResolveModel: func(input string) string {
			resolved, err := config.ResolveModel(input, "", modelsTable(p.models, p.cfg))
			if err != nil {
				return input
			}
			return resolved.Developer + "/" + resolved.ModelID
		},
		AvailableBackends: delegator.SupportedNames(),
		// The same load + Validate the next start runs (main.go), so the
		// wizard never writes a block that start would refuse (#2976).
		CheckConfig: func(content string) error {
			return config.CheckFileContent(content, p.configPath, delegator.RegisteredNames())
		},
		RequestApproval: requestActionApproval,
	}

	// Construct the CommandContext
	cc := command.CommandContext{
		Agent:            p.ag,
		Sessions:         p.sessions,
		Bootstrap:        p.bootstrap,
		SessionIndex:     p.sessionIndex,
		Config:           p.cfg,
		AgentConfig:      p.acfg,
		Client:           p.client,
		ClientProvider:   p.clientProvider,
		ConnMgr:          p.connMgr,
		PromptSearchDirs: p.promptSearchDirs,
		APILogPath:       p.cfg.Logging.APIFile,
		EventLogPath:     p.cfg.Logging.EventFile,
		ConfigPath:       p.configPath,
		GroupResolver:    p.groupResolver,
		FallbackFunc:     p.fallbackFn,
		ToolsRegistry:    p.registry,
		TmuxTool:         p.tmuxTool,
		BuildInfo: command.BuildInfo{
			Version:   version,
			GoVersion: goVersion,
			GitCommit: gitCommit,
			BuildTime: buildTime,
		},
		StartTime:             p.startTime,
		CompactionThreshold:   p.compactionThreshold,
		ActivityFunc:          app.ResolvedActivity,
		ModelMetaFn:           modelMetaFn(modelsGetter(p.models, p.cfg)),
		SecretsStore:          p.store,
		BitwardenStore:        p.bwStore,
		BitwardenEnabled:      p.cfg.Bitwarden.Enabled,
		AgentListFn:           p.agentListFn,
		AgentRenameFn:         p.renameAgentFn,
		AgentDeleteFn:         p.deleteAgentFn,
		LastMessageStore:      lastMsgStore,
		TodoStore:             p.todoStore,
		ConfigSetDeps:         configSetDeps,
		AgentNewDeps:          agentNewDeps,
		SecretsDeps:           secretsDeps,
		AndroidDeps:           androidDeps,
		TokenCountCache:       command.NewTokenCountCache(),
		ConfigureFacet:        p.configureFacet,
		MintFacetConversation: app.MintFacetConversation,
		Resolved:              p.resolved, // static-cfg:ignore: plumbing — kept for any consumer that needs the frozen snapshot specifically; ResolvedLive is the live counterpart
		ResolvedLive:          p.resolvedLive,
		PprofControl:          pprofControl,
	}

	// Register all commands
	cmds.Register(command.PingCommand())
	cmds.Register(command.StatusCommand())
	cmds.Register(command.CacheCommand())
	cmds.Register(command.LastCommand())
	cmds.Register(command.CostCommand())
	cmds.Register(command.ContextCommand())
	cmds.Register(command.ResetCommand())
	cmds.Register(command.ModelCommand())
	cmds.Register(command.EffortCommand())
	cmds.Register(command.ThinkingCommand())
	cmds.Register(command.SpeedCommand())
	cmds.Register(command.ModeCommand())
	cmds.Register(command.DisplayCommand())
	cmds.Register(command.OverridesCommand())
	cmds.Register(command.ToolsCommand())
	cmds.Register(command.ConfigCommand())
	cmds.Register(command.PromptsCommand())
	cmds.Register(command.LogCommand())
	cmds.Register(command.ErrorsCommand())
	cmds.Register(command.VersionCommand())
	cmds.Register(command.HelpCommand(cmds))
	cmds.Register(command.CompactCommand())
	cmds.Register(command.RestartCommand())
	cmds.Register(command.SecretsCommand())
	cmds.Register(command.BitwardenCommand())
	cmds.Register(command.SessionsCommand())
	cmds.Register(command.AgentsCommand())
	cmds.Register(command.AndroidCommand())
	cmds.Register(command.PairKeyCommand())
	cmds.Register(command.RepeatCommand())
	cmds.Register(command.PassCommand(p.acfg.Backend))
	cmds.Register(command.TodoCommand())

	// /plan — put the coding-agent backend into plan mode. Registered iff the
	// configured backend contributed a plan delivery via delegator.RegisterPlan
	// (ccstream and opencode do). The delivery mechanism lives with each
	// backend, not as a string switch here (#857).
	if delivery, ok := delegator.PlanDeliveryFor(p.acfg.Backend); ok {
		cmds.Register(command.PlanCommand(delivery))
	}

	// /mana (alias /usage) — the backend's plan usage. Registered iff the
	// backend's Spec carries a UsageQuery (claude-code, codex). Each query
	// reports only this agent's own account (#1543; for Claude Code its own
	// login, read with its env and binary, #3104 Q20): no agent is shown
	// another backend's or another login's numbers, and a backend with no
	// usage source gets no /mana.
	//
	// A backend declaring CapLimitReset (claude-code #3043, codex #3379) also gets
	// /limit_reset, and its /usage lifts the rate-limit gate and usage hold
	// when the read shows usage available.
	limitReset := false
	if spec, ok := delegator.SpecFor(p.acfg.Backend); ok {
		limitReset = spec.Supports(delegator.CapLimitReset)
	}
	usageTargetOf := func(cc command.CommandContext, sessionKey string) delegator.UsageTarget {
		return usageTarget(p.cfg, p.acfg, cc.Agent.AccountFor(sessionKey))
	}
	usageHistoryOf := func(cc command.CommandContext, sessionKey string) *usagelog.Binding {
		return cc.Agent.AccountFor(sessionKey).Readings(p.acfg.ID)
	}
	if query, ok := delegator.UsageQueryFor(p.acfg.Backend); ok {
		// The usage history (#3103): a fresh read is stored, and /mana
		// cached answers from the stored figures of this agent's account.
		// Both are asked per request: /mana in a chat reads and shows the
		// account of that chat's session (#3186, Dick 2026-11-19: "Only
		// this chat's account").
		cmds.Register(command.ManaCommand(query, usageTargetOf, limitReset, usageHistoryOf))
	}
	if limitReset {
		cmds.Register(command.LimitResetCommand())
	}
	// /usage_reset uses one of the account's banked resets (#3519).
	if spec, ok := delegator.SpecFor(p.acfg.Backend); ok && spec.Supports(delegator.CapUsageResets) {
		cmds.Register(command.UsageResetCommand(spec.RedeemReset, spec.UsageQuery, usageTargetOf, usageHistoryOf, app.AgentUsageChanged))
	}
	// /limit_break (alias /lb, #3128) forces one message past the usage
	// hold: registered for a backend that reports usage (Claude Code and
	// codex), the backends whose account a usage hold can hold.
	if spec, ok := delegator.SpecFor(p.acfg.Backend); ok && spec.Supports(delegator.CapUsageReports) {
		cmds.Register(command.LimitBreakCommand())
	}

	// Tmux command (only if tool is available)
	if p.tmuxTool != nil {
		cmds.Register(command.TmuxCommand())
	}

	// /pause and /resume toggle answer-capture for a pending foci_ask; /complete
	// ends it early with the answers given so far. Only meaningful when the ask
	// tool is wired (AskRouter set), which covers both API and delegated/CC agents.
	if p.ag.AskRouter != nil {
		cmds.Register(command.PauseCommand())
		cmds.Register(command.ResumeCommand())
		cmds.Register(command.CompleteCommand())
	}

	cmds.Register(command.MiscCommand())

	// Stop / done
	cmds.Register(command.StopCommand())
	cmds.Register(command.LoginCommand())
	cmds.Register(command.DoneCommand())

	// Stop aliases (e.g. "wait" → same as "stop"). Each alias is its own
	// hidden command — unlisted, its own /help line — and Immediate like
	// /stop: an alias that queued behind the live turn would run only after
	// that turn ended, with nothing left to stop. AliasOf links it to /stop
	// so the operator gate judges it as /stop (an alias names its command,
	// #2279). Registered last, so an alias still overrides any same-named
	// command registered above (Register is last-wins).
	bc := p.resolved.Behavior // static-cfg:ignore: decides which command names get REGISTERED — structural, like tool_table.go's SearchProvider/FetchProvider (bucket C)
	if bc.EnableStopAliases {
		stopCmd := cmds.Get("stop")
		for _, alias := range bc.StopAliases {
			if alias != "stop" {
				cmds.Register(&command.Command{Name: alias, Hidden: true, Immediate: stopCmd.Immediate, Execute: stopCmd.Execute, AliasOf: stopCmd})
			}
		}
	}

	// Facet and fork: both listed only where the agent can branch (#957).
	cmds.Register(command.FacetCommand())
	cmds.Register(command.ForkCommand())

	// Custom script commands from config
	for _, cc := range p.cfg.Commands {
		cmds.Register(command.ScriptCommand(cc.Name, cc.Description, cc.Script, cc.Timeout))
	}

	// Skill slash commands (command + script in frontmatter)
	if p.skillRegistry != nil {
		for _, s := range p.skillRegistry.All() {
			if s.Command != "" && s.Script != "" {
				name := strings.TrimPrefix(s.Command, "/")
				cmds.Register(command.ScriptCommand(name, s.Description, s.Script, 30))
			}
		}
	}

	// Operator gate (#2279): resolve after every command is registered (the
	// command list is matched against the registry) and before the context
	// is handed to any consumer, so every bot that receives it — primary,
	// facet, and any dispatcher rebuilt from it — carries the same gate, and
	// the wizards restored below re-inject their deps from a context that
	// already carries the policy.
	cc.Operators = command.NewOperatorPolicies(cmds, p.cfg, p.acfg)

	// In-flight wizards survive restarts (mirrors the ask tool's ask_pending):
	// checkpoint to the session index on every mutation, and restore whatever a
	// previous process left mid-flow now that the full CommandContext exists to
	// re-inject each wizard's deps.
	cmds.EnableWizardPersistence(p.sessionIndex, p.acfg.ID)
	cmds.RestoreWizards(cc)

	return cmds, cc
}

// agentIDs projects the /agents listing to the running agent ids — the one
// source of "which agents exist" the config per-agent forms validate their
// <agent> argument against, so the two listings cannot drift.
func agentIDs(listFn func() []command.AgentInfo) []string {
	var ids []string
	if listFn == nil {
		return ids
	}
	for _, a := range listFn() {
		ids = append(ids, a.ID)
	}
	return ids
}

// pprofControl implements command.CommandContext.PprofControl against the
// process-global pprofGate. action is "on"/"off"/"toggle"/"status";
// returns the resulting enabled state.
func pprofControl(action string) bool {
	switch action {
	case "on":
		pprofGate.Store(true)
	case "off":
		pprofGate.Store(false)
	case "toggle":
		pprofGate.Store(!pprofGate.Load())
	}
	return pprofGate.Load()
}
