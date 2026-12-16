package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"foci/internal/agent"
	"foci/internal/command"
	"foci/internal/compaction"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/modelcaps"
	"foci/internal/nudge"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/secrets"
	"foci/internal/session"
	"foci/internal/skills"
	"foci/internal/tools"
	"foci/internal/voice"
	"foci/internal/warnings"
	"foci/internal/workspace"
	"foci/shared/prompts"
)

// bootstrapResult holds the output of setupBootstrapAndSkills.
type bootstrapResult struct {
	bootstrap         *workspace.Bootstrap
	skillRegistry     *skills.Registry
	extraSystemBlocks []provider.SystemBlock
	skillsDirs        *skills.LiveDirs // live: extra_dirs edits swap it (liveApplySkillsAddrs)
}

// setupBootstrapAndSkills loads the workspace bootstrap and skill registry.
func setupBootstrapAndSkills(p setupParams, agentStore *secrets.Store) bootstrapResult {
	acfg := p.acfg

	bootstrap := workspace.NewBootstrap(acfg.Workspace, acfg.System.SystemFiles)
	bootstrap.SetSecretNames(agentStore.Names(), p.bwStore != nil)
	maxFileChars := acfg.Sessions.EffectiveMaxSystemPromptFile(p.cfg.Sessions.MaxSystemPromptFile)
	maxTotalChars := acfg.Sessions.EffectiveMaxSystemPromptTotal(p.cfg.Sessions.MaxSystemPromptTotal)
	checkSystemPromptSizes(bootstrap, maxFileChars, maxTotalChars, acfg.ID)

	home := filepath.Dir(acfg.Workspace)
	skillsDirs := skills.ResolveDirs(home, acfg.Workspace, p.cfg.Skills.Dir, acfg.SkillsDir, p.cfg.SkillExtraDirs(acfg))
	// Use the process-shared loader so the shared skills dir is scanned and
	// warned about once, not once per agent. Fall back to a plain LoadDirs if
	// no loader was injected (e.g. a direct test caller).
	var skillRegistry *skills.Registry
	if p.skillLoader != nil {
		skillRegistry = p.skillLoader.LoadForAgent(skillsDirs)
	} else {
		skillRegistry = skills.LoadDirs(skillsDirs)
	}
	var extraSystemBlocks []provider.SystemBlock
	if skillRegistry.Len() > 0 {
		extraSystemBlocks = []provider.SystemBlock{
			{Type: "text", Text: skillRegistry.SystemBlock(acfg.Workspace)},
		}
		mainLog.Infof("agent %q: loaded %d skills", acfg.ID, skillRegistry.Len())
	}
	maxRC := p.resolved.Summary.MaxResultChars // static-cfg:ignore: one-time startup diagnostic (warns if a skill file is oversized), not a hot path
	checkSkillSizes(skillRegistry, maxRC, acfg.ID)

	return bootstrapResult{
		bootstrap:         bootstrap,
		skillRegistry:     skillRegistry,
		extraSystemBlocks: extraSystemBlocks,
		skillsDirs:        skills.NewLiveDirs(skillsDirs),
	}
}

// buildCompactor creates a Compactor configured for this agent.
// Returns the compactor and the resolved compaction threshold.
func buildCompactor(p setupParams, fallbackFn provider.FallbackFunc) (*compaction.Compactor, float64) {
	cc := p.resolved.Compaction // static-cfg:ignore: initial construction value; live edits flow through the OnChange registered below (bucket D, 7cc4e649)
	compactionThreshold := cc.CompactionThreshold
	preserveMessages := cc.CompactionPreserveMessages
	compactor := compaction.NewCompactor(p.sessions, compactionThreshold)
	compactor.SetNonlinear(!cc.CompactionThresholdSet)
	compactor.WithConfig(
		p.cfg.Sessions.CompactionMaxTokens,
		p.cfg.Sessions.CompactionMinMessages,
		preserveMessages,
	)
	compactor.ModelDefaultsFn = modelDefaultsFn(p.modelsFn())
	compactor.ModelMetaFn = modelMetaFn(p.modelsFn())
	compactorBackend := modelcaps.BackendKey(p.acfg.Backend)
	compactor.ModelCapsFn = func(model string) (modelcaps.Caps, bool) {
		return modelcaps.LookupFor(compactorBackend, model)
	}
	compactor.Scratchpad = p.scratchpadStore
	compactor.TaskListStore = p.taskListStore
	compactor.AgentID = p.acfg.ID
	compactor.FallbackFunc = fallbackFn
	compactor.ClientProvider = p.clientProvider

	p.resolvedLive.OnChange(func(old, fresh *config.ResolvedAgentConfig) {
		if fresh.Compaction.CompactionThreshold != old.Compaction.CompactionThreshold {
			compactor.SetThreshold(fresh.Compaction.CompactionThreshold)
		}
		if fresh.Compaction.CompactionThresholdSet != old.Compaction.CompactionThresholdSet {
			compactor.SetNonlinear(!fresh.Compaction.CompactionThresholdSet)
		}
		if fresh.Compaction.CompactionPreserveMessages != old.Compaction.CompactionPreserveMessages {
			compactor.SetPreserveMessages(fresh.Compaction.CompactionPreserveMessages)
		}
	})

	return compactor, compactionThreshold
}

// nudgeExtractMaxAttempts bounds how many times nudge rule extraction is re-run
// when it fails (e.g. the model returns malformed JSON). See #830.
const nudgeExtractMaxAttempts = 3

// nudgeSettings maps the resolved nudge config to the Scheduler's config-free
// live-tunable settings.
func nudgeSettings(nc config.ResolvedNudge) nudge.Settings {
	return nudge.Settings{
		Cooldown:           nc.NudgeCooldown,
		MaxPerBatch:        nc.NudgeMaxPerBatch,
		MaxPerTurn:         nc.NudgeMaxPerTurn,
		Enable:             nc.NudgeEnable,
		DefaultEnable:      nc.NudgeDefaultEnable,
		DefaultFreq:        nc.NudgeDefaultFrequency,
		ScratchpadFreq:     nc.NudgeDefaultScratchpadFrequency,
		BraindeadThreshold: nc.NudgeDefaultBraindeadThreshold,
		BraindeadPrompt:    nc.NudgeDefaultBraindeadPrompt,
		PreAnswerGate:      nc.NudgePreAnswerGate,
		PreAnswerMinTools:  nc.NudgePreAnswerMinTools,
	}
}

// setupNudgeSystem configures the nudge scheduler and reload logic on the agent.
func setupNudgeSystem(ag *agent.Agent, acfg config.AgentConfig, nc config.ResolvedNudge, sessions *session.Store, toolRegistry *tools.Registry, skillRegistry *skills.Registry, fileMode os.FileMode) {
	canPostTool, canPreAnswer := nudge.CapabilitiesFor(acfg)
	schedOpts := nudge.SchedulerOpts{
		Cooldown:     nc.NudgeCooldown,
		MaxPerBatch:  nc.NudgeMaxPerBatch,
		CanPostTool:  canPostTool,
		CanPreAnswer: canPreAnswer,
		AgentID:      acfg.ID,
	}
	rulesPath := nudge.RulesPath(acfg.Workspace)

	// Built-in rules are built unconditionally; the Scheduler gates each on live
	// [nudge] settings (build-all + live-gate, so an enable/interval edit
	// applies with no rebuild). Braindead first — highest effective priority.
	braindeadRules := nudge.BraindeadRule()

	var toolNames []string
	if toolRegistry != nil {
		for _, t := range toolRegistry.All() {
			toolNames = append(toolNames, t.Name)
		}
	}
	var skillSummaries []nudge.SkillSummary
	if skillRegistry != nil {
		for _, s := range skillRegistry.All() {
			skillSummaries = append(skillSummaries, nudge.SkillSummary{Name: s.Name, Description: s.Description})
		}
	}
	defaultRules := nudge.DefaultRules(toolNames, skillSummaries)

	var scratchpadRules []nudge.Rule
	if ag.ScratchpadStore != nil {
		agentID := ag.AgentID
		store := ag.ScratchpadStore
		scratchpadRules = nudge.ScratchpadRule(func() bool {
			entries, err := store.List(agentID)
			return err == nil && len(entries) > 0
		})
	}

	// liveNudge reads the current resolved nudge config, falling back to the
	// startup snapshot in agents without LiveConfigFn (tests).
	liveNudge := func() config.ResolvedNudge {
		if ag.LiveConfigFn != nil {
			return ag.LiveConfigFn().Nudge
		}
		return nc
	}

	// build assembles the latest character rules from disk with the built-ins into
	// a fresh Scheduler and applies the latest live settings. Called at setup and
	// on every NudgeReloadFunc (session reset / compaction) — the sanctioned
	// rebuild point where losing per-session counters is acceptable.
	build := func() {
		var charRules []nudge.Rule
		if rs, err := nudge.LoadRules(rulesPath); err != nil {
			nudgeLog.Warnf("agent %s: load nudge rules: %v", acfg.ID, err)
		} else if rs != nil {
			charRules = rs.Rules
		}
		for i := range charRules {
			charRules[i].Category = nudge.CategoryChar
		}
		merged := append(braindeadRules, append(charRules, append(defaultRules, scratchpadRules...)...)...)
		sched := nudge.NewSchedulerOpts(&nudge.RuleSet{Rules: merged}, schedOpts)
		sched.Configure(nudgeSettings(liveNudge()))
		ag.Nudger = sched
	}
	build()

	fileOrder := acfg.System.SystemFiles
	if len(fileOrder) == 0 {
		fileOrder = workspace.DefaultFileOrder
	}

	ag.NudgeReloadFunc = func() {
		if !liveNudge().NudgeAutoExtract {
			build()
			return
		}
		extractor := nudge.NewExtractor(acfg.ID, acfg.Workspace, fileOrder, fileMode, schedOpts.CanPostTool, schedOpts.CanPreAnswer)
		extractor.Model = liveNudge().NudgeExtractionModel
		_, needed := extractor.NeedsExtraction()
		if needed {
			// Don't extract while rate-limited — the LLM call would fail
			// or worsen the limit. Retry on the next NudgeReloadFunc trigger
			// (next compaction/reset/activity).
			parentKey := defaultSessionKeyFor(ag, acfg.ID)
			if limited, reason := ag.SessionRateLimited(parentKey); limited {
				nudgeLog.Infof("agent %s: skipping nudge extraction — %s", acfg.ID, reason)
				build()
				return
			}
			go func() {
				ctx := context.Background()

				// Select the extraction attempt. legacy is the path on the
				// agent's own backend; the API branch is created once, on
				// first use, outside the retry loop, so only the extraction
				// itself is re-run.
				var legacy func() error
				if ag.DelegatedManager != nil {
					// Delegated: a batch run — an ordinary turn on an ephemeral
					// child of the default session, no platform delivery (#1962).
					legacy = func() error {
						nudgeLog.Infof("agent %s: delegated extraction via batch run", acfg.ID)
						return extractor.ExtractViaBatch(ctx, ag.DelegatedManager, parentKey)
					}
				} else {
					// API: branch from the most recent session.
					var branchKey string
					legacy = func() error {
						if branchKey == "" {
							if parentKey == "" {
								return fmt.Errorf("no default session for extraction branch")
							}
							key, err := sessions.CreateBranchWithOptions(parentKey, session.BranchOptions{
								NoResetHook: true,
								BranchType:  "nudge-extraction",
							})
							if err != nil {
								return fmt.Errorf("create branch: %w", err)
							}
							ag.SetSessionNoCompact(key, true)
							branchKey = key
						}
						return extractor.Extract(ctx, ag, branchKey)
					}
				}
				attempt := nudgeExtractAttempt(ctx, extractor, nudgeFastCaller, parentKey, legacy)

				// Re-run the extractor up to nudgeExtractMaxAttempts times: the
				// model occasionally returns malformed JSON, and a fresh sample
				// usually parses. Early failures log at info; the final one at
				// error (#830).
				var err error
				for i := 1; i <= nudgeExtractMaxAttempts; i++ {
					if err = attempt(); err == nil {
						break
					}
					if i < nudgeExtractMaxAttempts {
						nudgeLog.Infof("agent %s: extraction attempt %d/%d failed: %v; retrying", acfg.ID, i, nudgeExtractMaxAttempts, err)
					} else {
						nudgeLog.Errorf("agent %s: extraction failed after %d attempts: %v", acfg.ID, nudgeExtractMaxAttempts, err)
					}
				}
				if err != nil {
					return
				}
				build()
				nudgeLog.Infof("agent %s: refreshed rules after extraction", acfg.ID)
			}()
		} else {
			build()
		}
	}
}

// nudgeExtractAttempt is one nudge extraction attempt for extractor: with
// nudge_extraction_model unset, foci's fast model answers (#3440), and
// legacy (the agent's own backend and model) runs only when no fast model
// can be called; with it set, legacy runs, the model passed as written.
// ownerKey is the session the fast call is booked on.
func nudgeExtractAttempt(ctx context.Context, extractor *nudge.Extractor, fast delegator.FastCaller, ownerKey string, legacy func() error) func() error {
	if extractor.Model != "" {
		return legacy
	}
	return func() error {
		ok, err := extractor.ExtractViaFast(ctx, fast, ownerKey)
		if !ok {
			return legacy()
		}
		return err
	}
}

// nudgeFastCaller is the fast-model call an unset nudge_extraction_model
// uses (#3440); a variable so a test can stand in for the app provider.
var nudgeFastCaller delegator.FastCaller = fociFastCaller

// setupRedaction configures secret redaction on the agent.
func setupRedaction(ag *agent.Agent, p setupParams, agentStore *secrets.Store) {
	if p.store != nil && p.bwStore != nil {
		ag.Redact = func(text string) string {
			text = agentStore.Redact(text)
			return p.bwStore.Redact(text)
		}
	} else if p.store != nil {
		ag.Redact = agentStore.Redact
	} else if p.bwStore != nil {
		ag.Redact = p.bwStore.Redact
	}
}

// setupWarningQueue configures warning injection queues on the agent.
// Creates separate queues for agent session injection and chat notifications,
// each with independent severity filtering based on their InjectionLevel.
// The queues and their dispatchers are always constructed (a disabled queue
// drops pushes and its dispatcher no-ops), so an off→on injection-level change
// can be applied live via applyWarningQueueLevels without spinning up new
// goroutines (#1225).
func setupWarningQueue(ag *agent.Agent, rc *config.ResolvedAgentConfig, cfg *config.Config) {
	ag.WarningQueue = warnings.NewQueue(rc.Notify.WarningMaxPerWindow, 0)
	ag.ChatWarningQueue = warnings.NewQueue(rc.Notify.WarningMaxPerWindow, 0)
	applyWarningQueueLevels(ag, rc, cfg)
}

// applyWarningQueueLevels (re)applies the injection levels and rate-limit window
// to the agent's warning queues from resolved config. Called at setup and from
// the live-config applier.
func applyWarningQueueLevels(ag *agent.Agent, rc *config.ResolvedAgentConfig, cfg *config.Config) {
	warningWindow, err := time.ParseDuration(cfg.Logging.WarningWindowDuration)
	if err != nil {
		warningWindow = 5 * time.Minute
	}

	agentLevel := maxInjectionLevel(rc, cfg, func(n config.ResolvedNotify) config.InjectionLevel { return n.InjectAgentWarnings })
	ag.WarningQueue.Configure(agentLevel.Enabled(), !agentLevel.IncludeWarnings(), rc.Notify.WarningMaxPerWindow, warningWindow)

	chatLevel := maxInjectionLevel(rc, cfg, func(n config.ResolvedNotify) config.InjectionLevel { return n.InjectChatWarnings })
	ag.ChatWarningQueue.Configure(chatLevel.Enabled(), !chatLevel.IncludeWarnings(), rc.Notify.WarningMaxPerWindow, warningWindow)
}

// platformConnectionResult holds the callbacks wired by platform connection setup.
type platformConnectionResult struct {
	configureFacetFn  func(platform.Connection)
	displayDefaultsFn func() platform.DisplaySettings
	platforms         []string // platforms the agent has a connection on, connected or still connecting (#2043)
}

// setupPlatformConnections creates and registers platform connections for the agent.
func setupPlatformConnections(
	ag *agent.Agent,
	p setupParams,
	cmds *command.Registry,
	cc command.CommandContext,
	lastMsgStore *command.LastMessageStore,
	ttsRepls map[string]string,
	promptSearchDirs []string,
) platformConnectionResult {
	acfg := p.acfg
	var result platformConnectionResult

	reclaimOrientPath := config.DerefStr(config.First(acfg.Sessions.BranchOrientationHeadlessPrompt, p.cfg.Sessions.BranchOrientationHeadlessPrompt))
	reclaimOrientTemplate := prompts.ResolveOrientationTemplate(reclaimOrientPath, false, promptSearchDirs...)

	// STT/TTS re-resolve from p.resolvedLive on every call (lazySTT/lazyTTS),
	// so voice.stt/voice.tts/voice.tts_rate changes reach this bot-connection
	// path live instead of being baked in once here (#1224). Replacements maps
	// (tts_replacements/stt_replacements) stay static — map-field addressability
	// for them is a separate follow-up.
	//
	// The [[tts]] voices (#2942) and the [[stt]] providers (#3042) are live:
	// an edit can add the first one or remove the last one. So both lazy
	// adapters are always installed, and their consumers ask voice.Configured
	// / voice.STTConfigured instead of comparing with nil.
	var sttParam voice.STT
	if p.stt != nil {
		sttParam = p.stt.Live(func() string { return p.resolvedLive.Load().Voice.STT },
			voice.MergeReplacements(p.cfg.Voice.STTReplacements, acfg.Voice.STTReplacements))
	}
	var ttsParam voice.TTS
	if p.tts != nil {
		ttsParam = &lazyTTS{resolve: func() voice.TTS {
			vc := p.resolvedLive.Load().Voice
			return p.tts.Resolve(vc.TTSPreference(), vc.TTSRate, ttsRepls)
		}}
	}
	// Hands-free voice input (#3018): resolved per stream, so the provider
	// ([[stt]], #3042), the stream_* end-of-turn settings and
	// voice.stt_replacements apply live. A build with no streaming provider
	// resolves to an empty setup (hands-free off).
	var sttStreamParam func() voice.StreamSetup
	if p.stt != nil {
		sttStreamParam = func() voice.StreamSetup {
			return p.stt.Stream().setup(p.resolvedLive.Load().Voice, voice.MergeReplacements(p.cfg.Voice.STTReplacements, acfg.Voice.STTReplacements))
		}
	}
	results := p.plat.SetupAgentConnection(platform.AgentConnectionParams{
		AgentID:        acfg.ID,
		Handler:        ag,
		Commands:       cmds,
		CommandContext: cc,
		LastMsgStore:   lastMsgStore,
		AgentConfig:    acfg,
		STT:            sttParam,
		STTStream:      sttStreamParam,
		LiveCall:       newLiveCallHost(ag, p, promptSearchDirs),
		TTS:            ttsParam,
		ReclaimHook: func(sessionKey string) {
			ag.FireSessionEndMemory(p.ctx, sessionKey, reclaimOrientTemplate, false)
			if ag.DelegatedManager != nil {
				ag.DelegatedManager.ResetSession(sessionKey)
			}
		},
		DisplayOverrideFn: func(sessionKey string) platform.DisplaySettings {
			return sessionDisplaySettings(ag, sessionKey)
		},
		Resolved:     p.resolved, // static-cfg:ignore: plumbing — still consumed by the deliberately-baked display/voice setup above, see ResolvedLive for the live counterpart
		ResolvedLive: p.resolvedLive,
	})
	for _, r := range results {
		result.platforms = append(result.platforms, r.Platform)
		if r.ConfigureFacetConn != nil {
			result.configureFacetFn = r.ConfigureFacetConn
		}
		if r.DisplayDefaultsFn != nil {
			result.displayDefaultsFn = r.DisplayDefaultsFn
		}
	}

	wireAgentPlatformCallbacks(ag, acfg, p.resolvedLive, p.connMgr, p.sessionIndex)
	wireJITMemory(ag, p)

	return result
}

// logRegisteredTools logs the names of all registered client and server tools.
func logRegisteredTools(registry *tools.Registry, serverTools []provider.ToolDef, agentID string) {
	allTools := registry.All()
	toolNames := make([]string, len(allTools))
	for i, t := range allTools {
		toolNames[i] = t.Name
	}
	mainLog.Infof("agent %q: registered %d tools: [%s]", agentID, len(toolNames), strings.Join(toolNames, ", "))
	if len(serverTools) > 0 {
		stNames := make([]string, len(serverTools))
		for i, st := range serverTools {
			stNames[i] = st.Name()
		}
		mainLog.Infof("agent %q: server tools: [%s]", agentID, strings.Join(stNames, ", "))
	}
}

// sessionDisplaySettings is a session's display overrides, as every platform
// reads them (platform.AgentConnectionParams.DisplayOverrideFn).
func sessionDisplaySettings(ag *agent.Agent, sessionKey string) platform.DisplaySettings {
	return platform.DisplaySettings{
		ShowToolCalls:         ag.SessionShowToolCalls(sessionKey),
		ShowToolCallsOverride: ag.SessionShowToolCallsOverride(sessionKey),
		ShowThinking:          ag.SessionDisplayShowThinking(sessionKey),
		StreamOutput:          ag.SessionStreamOutput(sessionKey),
		DisplayWidth:          ag.SessionDisplayWidth(sessionKey),
	}
}
