package main

import (
	"context"
	"errors"
	"fmt"
	"foci/internal/fap"
	"path/filepath"
	"time"

	"foci/internal/account"
	"foci/internal/agent"
	"foci/internal/app"
	"foci/internal/config"
	"foci/internal/delegator"
	mcpkg "foci/internal/mcp"
	"foci/internal/mermaid"
	"foci/internal/platform"
	"foci/internal/procx"
	"foci/internal/provider"
	"foci/internal/route"
	"foci/internal/secrets"
	"foci/internal/session"
	"foci/internal/skills"
	"foci/internal/timeutil"
	"foci/internal/tools"
	"foci/internal/tools/browser"
	"foci/internal/tools/shell"
	"foci/internal/tools/tmux"
	"foci/internal/voice"
	"foci/internal/workspace"
	"foci/shared/prompts"
)

// toolPath selects which registration path(s) a tool participates in: the API
// agent loop, the delegated/CC exec bridge, or both.
type toolPath uint8

const (
	pathAPI toolPath = 1 << iota
	pathExec
	pathBoth = pathAPI | pathExec
)

// toolDeps bundles everything any tool constructor needs (a superset across all
// tools and both paths). Fields only relevant to one path are left zero on the
// other — the tools that need them don't run there. Per-path "prep" (agentStore,
// notifier, summariser, etc.) is computed at each call site before registerTools.
type toolDeps struct {
	p            setupParams
	path         toolPath
	registry     *tools.Registry
	agentStore   *secrets.Store
	notifier     *tools.AsyncNotifier
	connMgr      platform.ConnectionManager
	agLazy       func() *agent.Agent
	summariser   tools.Summariser // APISummariser (API) or BatchSummariser (delegated)
	wakeFn       tools.ScheduleWakeFn
	wakeCancelFn tools.CancelWakeFn

	sessionNotify  tools.SessionNotifyFn // send_to_session → via=agent
	askDeliver     tools.AskDeliverFn    // ask system notices (expiry/restore) → via=ask-grader
	askUserDeliver tools.AskDeliverFn    // ask user-input deliveries (answers, cancel) → user path, via=ask-grader (#2233)
	agentTTS       func() voice.TTS
	blockedPaths   []config.BlockedPath // API-only (write/edit)
	// skillsDirs is the agent's live skill directories: an ask grader may run
	// from them (#3083). nil = none (tests).
	skillsDirs *skills.LiveDirs

	// API-only deps for spawn.
	client           provider.Client
	groupResolver    *config.GroupResolver
	fallbackFn       provider.FallbackFunc
	bootstrap        *workspace.Bootstrap
	promptSearchDirs []string
	resolvedModel    string
	defaultFormat    string

	out *toolOutputs

	// spawner is the state spawn, spawn_send and spawn_status share (one
	// semaphore, one agent getter), built on first use by d.getSpawner.
	spawner *tools.Spawner

	// depth is the depth-mode manager the depth_* tools share (#2588), built
	// on first use by d.getDepth.
	depth *tools.DepthManager
}

// toolOutputs captures the non-tool side-products of registration that the
// orchestrator consumes downstream.
type toolOutputs struct {
	tmuxTool       *tools.Tool
	tmuxClearAll   func()
	tmuxWatchCount func() int
	serverTools    []provider.ToolDef
	mcpMgr         *mcpkg.Manager
	askRouter      *tools.AskRouter
	spawner        *tools.Spawner      // nil when the agent has no spawn tool
	depth          *tools.DepthManager // nil when depth mode is off for the agent (#2588)
}

// toolEntry is one row of the registration table.
type toolEntry struct {
	name    string
	paths   toolPath
	enabled func(*toolDeps) bool        // nil = always enabled
	build   func(*toolDeps) *tools.Tool // returns the tool to register (nil = none); may write d.out
}

// registerTools is the single registration driver for both the API and exec
// (delegated) paths. It is the one source of truth for which tools exist, on
// which path, and under what condition — replacing the old hand-maintained
// registerCoreTools/registerWebTools/... functions AND buildExecRegistry's
// parallel list.
//
// The agent's tool access lists (allow_tools / deny_tools, #2278, resolved in
// config.ResolvedTool.ToolPermitted) are applied here, BEFORE enabled and
// build: a withheld row is never constructed, so it has no side effects
// (no server tool, browser pool or MCP manager) and is absent from everything
// derived from the registry — the API tools array, the shell tool's foci_*
// list, spawned sub-agents, the exec bridge's functions and dispatch,
// FociShellRules and the delegated environment block.
func registerTools(d *toolDeps) {
	for _, e := range toolTable {
		if e.paths&d.path == 0 {
			continue
		}
		if !d.p.resolved.Tools.ToolPermitted(e.name) { // static-cfg:ignore: tools are built once at startup; the access lists need a restart (#2278)
			continue
		}
		if e.enabled != nil && !e.enabled(d) {
			continue
		}
		if t := e.build(d); t != nil {
			d.registry.Register(t)
		}
	}
}

func tmuxAvailable(*toolDeps) bool {
	// Operator: matches the population internal/tools/tmux spawns under.
	_, err := procx.LookPath(procx.Operator, "tmux")
	return err == nil
}

// execExtraEnv builds the FOCI_ADDR / FOCI_GW_SOCK env injected into exec-tool
// subprocesses so agents can run foci CLI commands without sourcing vars.
func execExtraEnv(p setupParams) []string {
	var env []string
	if p.cfg.HTTP.Port > 0 {
		bind := p.cfg.HTTP.Bind
		if bind == "" || bind == "0.0.0.0" {
			bind = "127.0.0.1"
		}
		env = append(env, fmt.Sprintf("FOCI_ADDR=%s:%d", bind, p.cfg.HTTP.Port))
	}
	if p.gwSocketPath != "" {
		env = append(env, "FOCI_GW_SOCK="+p.gwSocketPath)
	}
	return env
}

// fileAreas is the file scope every non-isolated file-touching tool gets
// (#3076): the agent's workspace, and the live tools.file_allowed_paths, read
// on each call so a config edit applies without a restart. /tmp is built in.
func fileAreas(d *toolDeps) []tools.FileOpt {
	live := d.p.resolvedLive
	return []tools.FileOpt{
		tools.WithWorkspace(d.p.acfg.Workspace),
		tools.WithExtraRoots(func() []string { return live.Load().Tools.FileAllowedPaths }),
	}
}

// exploreReadTool is an API explore spawn's read (#3100): the main read with
// the #3076 area check on only while tools.explore_confine_reads is set (read
// live, off by default). Canonicalisation and the blocklist always apply.
func exploreReadTool(d *toolDeps) *tools.Tool {
	live := d.p.resolvedLive
	return tools.NewReadTool(d.agentStore, d.p.acfg.Workspace,
		func() int64 { return live.Load().Tools.MaxFileReadBytes },
		append(fileAreas(d), tools.WithAreaConfinement(func() bool { return live.Load().Tools.ExploreConfineReads }))...)
}

// toolTable's row order decides registration order only; it is otherwise
// cosmetic. The model's tool-list order — and so the prompt-cache prefix —
// comes from Registry.ToolDefs(), which sorts by name, and the exec bridge's
// shell-functions file likewise iterates Registry.All(), also name-sorted —
// so this order reaches neither the API tools array nor the exec bridge.
var toolTable = []toolEntry{
	{name: "shell", paths: pathAPI, build: func(d *toolDeps) *tools.Tool {
		live := d.p.resolvedLive
		return shell.NewExecTool(d.agentStore, d.p.bwStore, func() int { return live.Load().Tools.ExecAutoBackground }, d.notifier,
			d.p.acfg.Workspace, d.registry, func() int64 { return int64(live.Load().Summary.MaxResultChars) }, d.p.cfg.Tools.TempDir,
			execExtraEnv(d.p), d.p.cfg.Tools.ExecDefaultTimeout)
	}},

	// tmux settings stay baked (not Bucket-C-converted): autopilot/watchSec/ttl
	// drive an already-running watch loop and session timer, so a live swap
	// needs timer-reset logic, not just a value read — out of scope here.
	{name: "tmux", paths: pathAPI, enabled: tmuxAvailable, build: func(d *toolDeps) *tools.Tool {
		tc := d.p.resolved.Tools // static-cfg:ignore: see comment above
		watchSec := 30
		if dur, err := time.ParseDuration(tc.TmuxWatchThreshold); err == nil {
			watchSec = int(dur.Seconds())
		}
		var ttl time.Duration
		if tc.TmuxSessionTTL != "0" {
			if dur, err := time.ParseDuration(tc.TmuxSessionTTL); err == nil {
				ttl = dur
			}
		}
		wc, t, clear := tmux.NewTmuxTool(d.p.cfg.Tools.TmuxCols, d.p.cfg.Tools.TmuxRows,
			d.notifier, d.p.sessionIndex, d.p.acfg.ID, tc.TmuxAutopilot, watchSec, ttl, "")
		d.out.tmuxWatchCount, d.out.tmuxTool, d.out.tmuxClearAll = wc, t, clear
		return t
	}},

	// browser.enabled decides whether the tool gets registered at all, and
	// bc feeds a whole browser-automation manager (opens a real browser
	// process) — construction-time only, like tmux above.
	//
	// Both paths (#1600): delegated backends reach it as foci_browser. The
	// pool gives every session (main chat, forks, branches, other chats) its
	// own browser rather than one per agent.
	{name: "browser", paths: pathBoth, enabled: func(d *toolDeps) bool { return d.p.resolved.Browser.Enabled }, // static-cfg:ignore: see comment above
		build: func(d *toolDeps) *tools.Tool {
			bc := d.p.resolved.Browser // static-cfg:ignore: see comment above
			// Default the persistent profile to a per-agent dir under the
			// workspace's gitignored .data/ (alongside the agent's databases),
			// so non-incognito sessions retain state without colliding with
			// other agents. An explicitly-configured UserDataDir overrides this.
			if bc.UserDataDir == "" {
				bc.UserDataDir = filepath.Join(d.p.acfg.Workspace, ".data", "browser-profile")
			}
			fileMode, _ := config.ParseFileMode(d.p.cfg.FileMode)
			return browser.NewSessionBrowserTool(browser.NewSessionPool(&bc, fileMode))
		}},

	{name: "read", paths: pathAPI, build: func(d *toolDeps) *tools.Tool {
		live := d.p.resolvedLive
		return tools.NewReadTool(d.agentStore, d.p.acfg.Workspace, func() int64 { return live.Load().Tools.MaxFileReadBytes },
			fileAreas(d)...)
	}},
	{name: "write", paths: pathAPI, build: func(d *toolDeps) *tools.Tool {
		fileMode, _ := config.ParseFileMode(d.p.cfg.FileMode)
		return tools.NewWriteTool(d.agentStore, d.p.acfg.Workspace, d.blockedPaths, fileMode, fileAreas(d)...)
	}},
	{name: "edit", paths: pathAPI, build: func(d *toolDeps) *tools.Tool {
		fileMode, _ := config.ParseFileMode(d.p.cfg.FileMode)
		live := d.p.resolvedLive
		return tools.NewEditTool(d.agentStore, d.p.acfg.Workspace, d.blockedPaths, fileMode,
			func() int64 { return live.Load().Tools.MaxFileReadBytes }, fileAreas(d)...)
	}},

	{name: "summary", paths: pathBoth, build: func(d *toolDeps) *tools.Tool {
		return tools.NewSummaryTool(d.agentStore, d.summariser, d.p.acfg.Workspace, fileAreas(d)...)
	}},

	{name: "http_request", paths: pathBoth, build: func(d *toolDeps) *tools.Tool {
		fileMode, _ := config.ParseFileMode(d.p.cfg.FileMode)
		live := d.p.resolvedLive
		return tools.NewHTTPRequestTool(d.agentStore, d.p.bwStore, d.p.cfg.Tools.TempDir,
			func() int { return live.Load().Tools.ExecAutoBackground },
			func() int64 { return live.Load().Tools.MaxUploadFileSize },
			func() int64 { return live.Load().Tools.HTTPMaxSpillBytes },
			func() int64 { return int64(live.Load().Summary.MaxResultChars) },
			d.notifier, fileMode, fileAreas(d)...)
	}},

	// SearchProvider/FetchProvider stay baked: they pick WHICH tool object gets
	// registered (server-tool vs. brave/fetch), not a scalar within one — a
	// live swap means re-registering the tool, out of scope here.
	{name: "web_search", paths: pathBoth, build: func(d *toolDeps) *tools.Tool {
		if d.path == pathAPI && d.p.resolved.Tools.SearchProvider == "anthropic" { // static-cfg:ignore: see comment above
			d.out.serverTools = append(d.out.serverTools, buildServerTool("web_search_20250305", "web_search",
				d.p.cfg.Tools.WebSearchMaxUses, d.p.cfg.Tools.WebSearchAllowedDomains, d.p.cfg.Tools.WebSearchBlockedDomains))
			return nil
		}
		// brave (API only when provider=="brave"; exec path always uses brave)
		if (d.path == pathExec || d.p.resolved.Tools.SearchProvider == "brave") && d.p.braveKey != "" { // static-cfg:ignore: see comment above
			return tools.NewWebSearchTool(d.p.braveKey)
		}
		return nil
	}},

	{name: "web_fetch", paths: pathBoth, build: func(d *toolDeps) *tools.Tool {
		if d.path == pathAPI && d.p.resolved.Tools.FetchProvider == "anthropic" { // static-cfg:ignore: see comment above web_search entry
			d.out.serverTools = append(d.out.serverTools, buildServerTool("web_fetch_20250910", "web_fetch",
				d.p.cfg.Tools.WebFetchMaxUses, d.p.cfg.Tools.WebFetchAllowedDomains, d.p.cfg.Tools.WebFetchBlockedDomains))
			return nil
		}
		live := d.p.resolvedLive
		return tools.NewWebFetchTool(func() int64 { return live.Load().Tools.WebFetchMaxBytes })
	}},

	{name: "memory_search", paths: pathBoth, enabled: func(d *toolDeps) bool { return len(d.p.memBackends) > 0 },
		build: func(d *toolDeps) *tools.Tool {
			return tools.NewSharedMemorySearchTool(newMemSearcher(d.p))
		}},

	{name: "scratchpad", paths: pathAPI, enabled: func(d *toolDeps) bool { return d.p.scratchpadStore != nil },
		build: func(d *toolDeps) *tools.Tool { return tools.NewScratchpadTool(d.p.scratchpadStore, d.p.acfg.ID) }},

	{name: "todo", paths: pathBoth, enabled: func(d *toolDeps) bool { return d.p.todoStore != nil },
		build: todoTool},

	{name: "task_list", paths: pathAPI, enabled: func(d *toolDeps) bool { return d.p.taskListStore != nil },
		build: func(d *toolDeps) *tools.Tool {
			return tools.NewTaskListTool(d.p.taskListStore, d.p.acfg.ID, func(sk, msg string) {
				ag := d.agLazy()
				for _, fn := range ag.TaskListNotifyFunc {
					fn(sk, msg)
				}
			})
		}},

	{name: "bitwarden_search", paths: pathAPI, enabled: func(d *toolDeps) bool { return d.p.bwStore != nil },
		build: func(d *toolDeps) *tools.Tool { return tools.NewBitwardenSearchTool(d.p.bwStore) }},
	{name: "bitwarden_unlock", paths: pathAPI, enabled: func(d *toolDeps) bool { return d.p.bwStore != nil },
		build: func(d *toolDeps) *tools.Tool { return tools.NewBitwardenUnlockTool(d.p.bwStore) }},

	{name: "mcp", paths: pathAPI, build: func(d *toolDeps) *tools.Tool {
		// The manager is always created (and returned via out.mcpMgr); only the
		// tool is conditional on mcp.toml existing.
		mgr := mcpkg.NewManagerForAgent(filepath.Dir(d.p.configPath), d.p.acfg.ID)
		d.out.mcpMgr = mgr
		return mgr.Tool() // nil → not registered
	}},

	{name: "send_to_chat", paths: pathBoth, build: func(d *toolDeps) *tools.Tool {
		return tools.NewSendToChatTool(func(sessionKey string) platform.Sender {
			// The primary to fall back on is the session's own agent's: a
			// cross-agent spawn's send_to_chat resolves to its CALLER's
			// session, another agent's (#2662).
			agentID := d.p.acfg.ID
			if a := session.AgentIDFromKey(sessionKey); a != "" {
				agentID = a
			}
			conn := d.connMgr.ForSessionOrPrimary(sessionKey, agentID)
			if conn == nil {
				return nil
			}
			return conn
		}, d.agentTTS, func(sessionKey string) session.SessionType {
			entry, err := d.p.sessionIndex.Get(sessionKey)
			if err != nil {
				return session.SessionTypeUnknown
			}
			return entry.SessionType
		}, sendToChatMermaid(d.p.cfg), append(fileAreas(d), tools.WithBlocklist(d.agentStore))...)
	}},

	{name: "send_to_session", paths: pathBoth, build: func(d *toolDeps) *tools.Tool {
		// Loose targets resolve through the shared route ladder. Create is
		// disabled for named sessions (the tool addresses existing ones), but
		// CreateDefault is wired: a bare agent name whose only sessions are
		// archived mints a fresh visible conversation rather than failing to
		// deliver into a hidden one.
		idx := d.p.sessionIndex
		resolveKeyFn := func(target string) (string, string, error) {
			resolver := &route.Resolver{
				Index:             idx,
				PreferredPlatform: d.p.cfg.DefaultPlatformFor,
				CreateDefault:     app.CreateDefaultConversation,
			}
			// Literal-first: an alias containing '?' is matched whole before
			// the '?' is read as options (#2158).
			t, err := resolver.ParseTarget(target)
			if err != nil {
				return "", "", err
			}
			t.Create = false
			res, err := resolver.Resolve(t)
			if err != nil {
				return "", "", err
			}
			return res.SessionKey, string(res.Rung), nil
		}
		return tools.NewSendToSessionTool(d.p.sessions, d.notifier, d.sessionNotify, resolveKeyFn, func(callerSessionKey, targetAgent string) {
			// reply_to=caller waits for the target's reply — surface it on the
			// caller's app conversation as a "waiting on <agent>" indicator
			// (cleared when the caller's reply turn begins). No-op off the app.
			app.SetWaiting(callerSessionKey, targetAgent)
		}, func(sessionKey string) session.SessionType {
			entry, err := d.p.sessionIndex.Get(sessionKey)
			if err != nil {
				return session.SessionTypeUnknown
			}
			return entry.SessionType
		}, tools.WithChatFollowUp(chatFollowUpParent(d.p.sessions, d.p.sessionIndex)))
	}},

	// broadcast (#3486): one message to every other open session (the app's
	// shared open set, every agent's), skipping the injection holds. Gated on
	// the app platform, as close_session is: only the app has open chats.
	{name: "broadcast", paths: pathBoth,
		enabled: func(d *toolDeps) bool { return d.p.cfg.Platform("app") != nil },
		build: func(d *toolDeps) *tools.Tool {
			idx := d.p.sessionIndex
			if idx == nil {
				return nil
			}
			return tools.NewBroadcastTool(tools.BroadcastDeps{
				OpenSessions: idx.OpenChatSessionKeys,
				SessionType: func(sessionKey string) session.SessionType {
					entry, err := idx.Get(sessionKey)
					if err != nil {
						return session.SessionTypeUnknown
					}
					return entry.SessionType
				},
				AgentLive: func(agentID string) bool {
					return d.p.agentResolverFn != nil && d.p.agentResolverFn(agentID) != nil
				},
				Deliver:  d.sessionNotify,
				Notifier: d.notifier,
			})
		}},

	{name: "ask", paths: pathBoth, build: func(d *toolDeps) *tools.Tool {
		chats := d.askChats()
		t, router := tools.NewAskTool(
			newAskPresentFn(d.p.acfg.ID, d.connMgr, chats, spawnerChatClosed(d.p.acfg.ID)),
			newAskRestoreFn(d.p.acfg.ID, d.connMgr, chats),
			d.askDeliver,
			func(msgID, finalText string) { _ = platform.CancelInteractiveMessage(msgID, finalText) },
			d.p.sessionIndex, d.p.acfg.ID,
			// The user-input delivery route (#2233): answer batches, late
			// answers and the cancel notice dispatch like typed messages.
			tools.WithUserInputDeliver(d.askUserDeliver),
			tools.WithBatchPresent(newAskPresentBatchFn(d.p.acfg.ID, d.connMgr, chats, spawnerChatClosed(d.p.acfg.ID))),
			tools.WithBatchRestore(newAskRestoreBatchFn(d.p.acfg.ID, d.connMgr, chats)),
			tools.WithRemove(newAskRemoveFn(d.p.acfg.ID, d.connMgr, chats)),
			// #3083: a grader may run only from the agent's skill dirs and
			// the #3076 file areas (workspace, /tmp, file_allowed_paths).
			tools.WithGraderAreas(d.skillsDirs.List, fileAreas(d)...),
			// Quiz reveals (#1316): after a chat user answers a quiz question,
			// post its withheld answer+explanation to the asking session's chat.
			tools.WithReveal(newAskRevealFn(d.p.acfg.ID, d.connMgr, chats)),
			// Per-ask (#1711 ruling 5): release only what THIS ask was holding,
			// so a sibling ask's backlog stays deferred (#1712).
			tools.WithOnResolve(func(sk, reqID string) {
				if ag := d.agLazy(); ag != nil {
					ag.DrainDeferredInjects(sk, reqID)
				}
			}),
			// Gate the trivial "ask cancelled" injection away from cold-cache
			// turns: only deliver it when the session's prompt cache is still
			// live (expiry in the future), so a stale/expired cancel doesn't
			// rebuild the whole cached prefix for a notice the agent's
			// already-ended asking turn doesn't need. (#1302)
			tools.WithCacheWarm(func(sk string) bool {
				ag := d.agLazy()
				if ag == nil {
					return true // can't resolve the agent → don't suppress
				}
				now := time.Now()
				return ag.CacheExpiry(sk, now).After(now)
			}))
		d.out.askRouter = router
		return t
	}},

	// spawn on BOTH paths (#2523). API agents get every mode, through foci's
	// own one-shot loop. A delegated agent's one-shot modes run as batches on
	// its own backend, never through model groups (tools.DelegatedSpawn); it
	// gets the modes its backend declares (tools.DelegatedSpawnModes): clone
	// needs a fork, raw an isolated batch, explore a read-only one.
	// spawn_send and spawn_status steer and check on clone spawns, so they
	// need clone's fork.
	{name: "spawn", paths: pathBoth, enabled: spawnEnabled, build: func(d *toolDeps) *tools.Tool {
		return d.getSpawner().SpawnTool()
	}},
	{name: "spawn_send", paths: pathBoth, enabled: spawnEnabled, build: func(d *toolDeps) *tools.Tool {
		return d.getSpawner().SendTool()
	}},
	{name: "spawn_status", paths: pathBoth, enabled: spawnEnabled, build: func(d *toolDeps) *tools.Tool {
		return d.getSpawner().StatusTool()
	}},
	// spawn_stop stops a running spawn of any mode, by id (#2656).
	{name: "spawn_stop", paths: pathBoth, enabled: spawnEnabled, build: func(d *toolDeps) *tools.Tool {
		return d.getSpawner().StopTool()
	}},
	// spawn_kill ends a running spawn's backend process at once (#3372).
	{name: "spawn_kill", paths: pathBoth, enabled: spawnEnabled, build: func(d *toolDeps) *tools.Tool {
		return d.getSpawner().KillTool()
	}},
	// shell_job (#3286): a depth leaf or a background spawn (#3401) runs a
	// plain shell command in the background, in foci, with no model; tracked,
	// stopped and reported as a spawn. Delegated agents only (pathExec): their
	// backend refuses a leaf's background shells (#2625) and a stop ends a
	// spawn's (#3401), and their auto-approve rules are what the command is
	// judged by (Agent.ShellJobs). It refuses anywhere else
	// (Spawner.shellJobRefusal). Not gated on depth mode: spawns need it
	// without it.
	{name: "shell_job", paths: pathExec, enabled: spawnEnabled,
		build: func(d *toolDeps) *tools.Tool { return d.getSpawner().ShellJobTool() }},
	// send_to_spawner: a spawn, of any mode, messages the session that
	// spawned it while it runs (#2662). Outside a spawn it refuses.
	{name: "send_to_spawner", paths: pathBoth, enabled: spawnEnabled, build: func(d *toolDeps) *tools.Tool {
		return d.getSpawner().SendToSpawnerTool()
	}},

	// Depth mode (#2588), experimental: fan an app conversation out into leaf
	// branches answered one at a time. Off unless [depth] enabled (depthEnabled).
	{name: "depth_fanout", paths: pathBoth, enabled: depthEnabled, build: func(d *toolDeps) *tools.Tool {
		return d.getDepth().Tools()[0]
	}},
	{name: "depth_report", paths: pathBoth, enabled: depthEnabled, build: func(d *toolDeps) *tools.Tool {
		return d.getDepth().Tools()[1]
	}},
	{name: "depth_claims", paths: pathBoth, enabled: depthEnabled, build: func(d *toolDeps) *tools.Tool {
		return d.getDepth().Tools()[2]
	}},
	{name: "depth_status", paths: pathBoth, enabled: depthEnabled, build: func(d *toolDeps) *tools.Tool {
		return d.getDepth().Tools()[3]
	}},

	{name: "remind", paths: pathBoth,
		enabled: func(d *toolDeps) bool { return d.p.reminderStore != nil && d.wakeFn != nil },
		build: func(d *toolDeps) *tools.Tool {
			// The lazy agent getter keeps this nil-safe: the tool is built
			// before the agent exists on some paths, and the predicate is
			// consulted per call (#2233).
			live := d.p.resolvedLive
			return tools.NewRemindTool(d.p.reminderStore, d.p.acfg.ID, d.wakeFn, d.wakeCancelFn,
				tools.WithSessionHeld(func(sk string) bool {
					ag := d.agLazy()
					return ag != nil && ag.SystemInputHeld(sk)
				}),
				tools.WithChatName(func(sk string) string {
					if d.p.sessionIndex == nil {
						return ""
					}
					return d.p.sessionIndex.SessionChatName(sk)
				}),
				tools.WithRemindDefaultTime(func() timeutil.ClockTime { return live.Load().Tools.RemindDefaultTime }))
		}},

	// client (shell: foci_client): agents act on the user's phone — alarms,
	// timers, calls, contacts, clipboard, links, location, ring, a KLWP wallpaper
	// image, and the Tasker bridge that was app_android (#2802).
	{name: "client", paths: pathBoth,
		enabled: func(d *toolDeps) bool { return d.p.cfg.Platform("app") != nil },
		build: func(d *toolDeps) *tools.Tool {
			return tools.NewClientTool(func() (tools.AppInvoker, bool) {
				return appInvokerFor(d.connMgr, d.p.acfg.ID)
			}, append(fileAreas(d), tools.WithBlocklist(d.agentStore))...)
		}},

	// set_session_alias: lets the agent name its own conversation. Only
	// registered for backends that DON'T name their own sessions (their Spec
	// lacks thread_naming: CC, opencode, API). Codex generates names
	// server-side via TurnResult.ThreadName.
	{name: "set_session_alias", paths: pathBoth,
		enabled: func(d *toolDeps) bool {
			s, _ := delegator.SpecFor(d.p.acfg.Backend)
			return !s.Supports(delegator.CapThreadNaming)
		},
		build: func(d *toolDeps) *tools.Tool {
			return tools.NewSetSessionAliasTool(d.p.sessionIndex, app.NotifyAliasChanged)
		}},

	// secrets: the agent asks to change secrets.toml; the user approves each
	// write in a foci app dialog and types a set's value there (#3090). Gated
	// like close_session: the dialog exists only in the app.
	{name: "secrets", paths: pathBoth,
		enabled: func(d *toolDeps) bool { return d.p.cfg.Platform("app") != nil },
		build: func(d *toolDeps) *tools.Tool {
			return tools.NewSecretsTool(currentSecretsRequester, d.notifier)
		}},

	// close_session: the agent closes the app chat it is running in, the same
	// open-set removal as the user's Close chat (#2573), optionally marking it
	// read at the turn's end (mark_read, #2592). Gated like
	// client: there is no open/closed state without the app platform.
	{name: "close_session", paths: pathBoth,
		enabled: func(d *toolDeps) bool { return d.p.cfg.Platform("app") != nil },
		build: func(d *toolDeps) *tools.Tool {
			return tools.NewCloseSessionTool(app.CloseSessionConversations, app.MarkSessionRead)
		}},

	// compact_session: the agent asks foci to compact its own conversation
	// (#3040). The tool only records the request; the compaction runs in the
	// post-turn phase of the turn that made it, on every backend. The lazy
	// agent getter resolves per call: the tool is built before the agent.
	{name: "compact_session", paths: pathBoth, build: func(d *toolDeps) *tools.Tool {
		return tools.NewCompactSessionTool(func(sk, wake string) error {
			ag := d.agLazy()
			if ag == nil {
				return errors.New("agent not ready")
			}
			return ag.RequestCompaction(sk, wake)
		})
	}},

	// whoami: read-only identity of the calling session (agent, session key,
	// chat, platform, backend, transport, model) — the facts agents otherwise
	// guess, like the chat id send_to_session addressing needs (#1135).
	// The row's position here is cosmetic: ToolDefs() sorts by name, so whoami
	// reaches the API tools array between web_search and write wherever it
	// sits in this table. The nil guards cover minimalSetupParams-based tests
	// (nil sessionIndex, literal-nil agLazy); the lookups stay per-call so
	// a /model switch is reflected.
	{name: "whoami", paths: pathBoth, build: func(d *toolDeps) *tools.Tool {
		return tools.NewWhoamiTool(tools.WhoamiDeps{
			AgentID:   d.p.acfg.ID,
			Backend:   d.p.acfg.Backend,
			Delegated: d.p.acfg.IsDelegated(),
			PlatformForChat: func(agentID string, chatID int64) string {
				if d.p.sessionIndex == nil {
					return ""
				}
				return d.p.sessionIndex.PlatformForChat(agentID, chatID)
			},
			// A named session's chat is the app conversation bound to it,
			// e.g. the one `foci send -s` opened (#3420). Only the app
			// binding is consulted.
			ChatForSession: func(sessionKey string) (int64, string) {
				if chatID := app.ChatIDForSession(sessionKey); chatID != 0 {
					return chatID, "app"
				}
				return 0, ""
			},
			SessionModel: func(sessionKey string) string {
				if d.agLazy == nil {
					return ""
				}
				if ag := d.agLazy(); ag != nil {
					return ag.ReportedSessionModel(sessionKey)
				}
				return ""
			},
		})
	}},
}

// sendToChatMermaid is the renderer send_to_chat uses for a mermaid file
// (#2195): the same process-wide instance the app's /app/render/mermaid uses,
// configured by [platforms.app] mermaid_cmd / mermaid_browser (mmdc on PATH
// when there is no app platform).
func sendToChatMermaid(cfg *config.Config) *mermaid.Renderer {
	if cfg == nil {
		return mermaid.Shared("", "", "")
	}
	var cmd, browser string
	if p := cfg.Platform("app"); p != nil && p.App != nil {
		cmd, browser = p.App.MermaidCmd, p.App.MermaidBrowser
	}
	return mermaid.Shared(cfg.DataDir, cmd, browser)
}

// spawnEnabled gates the spawn, spawn_send and spawn_status rows: always on
// the API path; on the exec path for any registered delegated backend, which
// can run at least character mode, directly or in the background (#2643: a
// background character spawn needs no fork, so spawn_send/spawn_status no
// longer need CapBranch). Decided from the backend's static Spec: the
// agent's DelegatedManager does not exist yet when the exec registry is built.
func spawnEnabled(d *toolDeps) bool {
	if d.path == pathAPI {
		return true
	}
	_, ok := delegator.SpecFor(d.p.acfg.Backend)
	return ok
}

// setAPICharacterModel puts an API agent's background character branch on
// the model a direct character spawn would run on: the named group, else the
// spawn_character call site's group, else (neither resolves) the agent's own
// model, which needs no override. A persisted session override, so a resumed
// run after a restart keeps it.
func (d *toolDeps) setAPICharacterModel(ag *agent.Agent, branchKey, group string) {
	gr := d.groupResolver
	if gr == nil {
		return
	}
	var r *config.ResolvedModel
	if group != "" {
		r = gr.ResolveGroup(group)
	}
	if r == nil {
		r = gr.ResolveCall(config.CallSpawnCharacter)
	}
	if r == nil {
		return
	}
	var client provider.Client
	if d.p.clientProvider != nil {
		client = d.p.clientProvider.GetClient(r.Endpoint, r.Format)
	}
	ag.SetSessionModel(branchKey, r.Developer+"/"+r.ModelID, r.Endpoint, r.Format, client)
}

// getSpawner builds the path's Spawner once. MaxConcurrentSpawns seeds its slot
// limit and a config edit resizes it live (#2722, the OnChange below).
// MaxToolLoops/ExploreMaxDepth are read fresh per spawn call.
func (d *toolDeps) getSpawner() *tools.Spawner {
	if d.spawner != nil {
		return d.spawner
	}
	acfg := d.p.acfg
	fileMode, _ := config.ParseFileMode(d.p.cfg.FileMode)
	tc := d.p.resolved.Tools // static-cfg:ignore: the initial slot limit; live edits flow through the OnChange below (#2722)
	live := d.p.resolvedLive
	orientPath := config.DerefStr(config.First(acfg.Sessions.BranchOrientationHeadlessPrompt, d.p.cfg.Sessions.BranchOrientationHeadlessPrompt))
	sessionAdapter := &sessionBranchAdapter{store: d.p.sessions, ag: d.agLazy}
	spawnDeps := tools.SpawnDeps{
		Registry:            d.registry,
		Sessions:            sessionAdapter,
		Conversations:       sessionAdapter,
		AgentID:             acfg.ID,
		MaxInherit:          tc.MaxConcurrentSpawns,
		Notifier:            d.notifier,
		OrientationTemplate: prompts.ResolveOrientationTemplate(orientPath, false, d.promptSearchDirs...),
		FileMode:            fileMode,
		Store:               d.p.store,
		Tracker:             tools.Spawns,
		Observer:            app.SpawnObserver{},
		ModelFor: func(sk string) string {
			if d.agLazy == nil {
				return ""
			}
			if ag := d.agLazy(); ag != nil {
				return ag.SessionModel(sk)
			}
			return ""
		},
		// #2992: a spawn is recorded against its caller's running turn.
		LiveTurn: func(sk string) string {
			if d.agLazy == nil {
				return ""
			}
			if ag := d.agLazy(); ag != nil {
				return ag.LiveTurnID(sk)
			}
			return ""
		},
		CanResume: func(bk string) bool {
			if d.agLazy == nil {
				return false
			}
			ag := d.agLazy()
			return ag != nil && ag.HasResumableSession(bk)
		},
		TakeUndelivered: func(bk string) []string {
			if d.agLazy == nil {
				return nil
			}
			if ag := d.agLazy(); ag != nil && ag.DelegatedManager != nil {
				return ag.DelegatedManager.TakeUndelivered(bk)
			}
			return nil
		},
		Notice: func(sk, text string) {
			if d.connMgr == nil {
				return
			}
			if conn, _ := route.ConnFor(d.connMgr, acfg.ID, sk, route.PolicyFallback); conn != nil {
				conn.SendNotification(text)
			}
		},
		// #2643: a background character spawn's fresh branch.
		CharacterBranch: func(_ context.Context, parent, model, effort string) (string, error) {
			if d.agLazy == nil {
				return "", fmt.Errorf("agent not available")
			}
			ag := d.agLazy()
			if ag == nil {
				return "", fmt.Errorf("agent not available")
			}
			bk, err := ag.NewCharacterSpawnBranch(parent, model, effort)
			if err != nil {
				return "", err
			}
			if d.path == pathAPI {
				d.setAPICharacterModel(ag, bk, model)
			}
			return bk, nil
		},
		PrepareCharacterBranch: func(bk, model, effort string) {
			if d.agLazy == nil {
				return
			}
			if ag := d.agLazy(); ag != nil {
				ag.PrepareCharacterSpawnBranch(bk, model, effort)
			}
		},
		// #3317: a spawn's effort level is checked against its model.
		EffortLevels: func(model string) tools.SpawnEffortLevels {
			if d.agLazy == nil {
				return tools.SpawnEffortLevels{}
			}
			ag := d.agLazy()
			if ag == nil {
				return tools.SpawnEffortLevels{}
			}
			if why := ag.EffortUnsupported(); why != "" {
				return tools.SpawnEffortLevels{Unsupported: why}
			}
			out := tools.SpawnEffortLevels{Any: ag.BackendEffortLevels()}
			if model != "" {
				if caps, ok := ag.ModelCaps(model); ok {
					out.Known, out.Levels = true, caps.Effort
				}
			}
			return out
		},
		// #2662: every spawn checks the allowance it would spend.
		ReservePercent: func() int { return live.Load().Tools.SpawnReservePercent },
		// #2684: a spawn's asks go up to its spawner unless the turn that
		// started it was unattended; a run that ends takes its unanswered
		// prompts down.
		TurnUnattended: func(sk string) bool {
			if d.agLazy == nil {
				return false
			}
			ag := d.agLazy()
			return ag != nil && ag.TurnUnattended(sk)
		},
		ClearPrompts: func(sk string) {
			if d.agLazy == nil {
				return
			}
			if ag := d.agLazy(); ag != nil {
				ag.ClearSessionPrompts(sk)
			}
		},
		CloseBranch: func(bk string) {
			if d.agLazy == nil {
				return
			}
			if ag := d.agLazy(); ag != nil {
				ag.CloseFinishedSpawnBranch(bk)
			}
		},
		CloseBranchNow: func(bk string) {
			if d.agLazy == nil {
				return
			}
			if ag := d.agLazy(); ag != nil {
				ag.CloseSpawnBranchNow(bk)
			}
		},
		KillBranch: func(bk string) []string {
			if d.agLazy == nil {
				return nil
			}
			if ag := d.agLazy(); ag != nil {
				return ag.KillSpawnBranch(bk)
			}
			return nil
		},
		EndBranch: func(bk string) []string {
			if d.agLazy == nil {
				return nil
			}
			if ag := d.agLazy(); ag != nil {
				return ag.EndStoppedSpawnBranch(bk)
			}
			return nil
		},
		BranchProcesses: func(bk string) []string {
			if d.agLazy == nil {
				return nil
			}
			if ag := d.agLazy(); ag != nil {
				return ag.SpawnBranchProcesses(bk)
			}
			return nil
		},
		QuietBranch: func(bk string) {
			if d.agLazy == nil {
				return
			}
			if ag := d.agLazy(); ag != nil {
				ag.QuietSpawnBranch(bk)
			}
		},
		// #3286: a depth leaf's shell jobs; set on the agent once its
		// rules are built (configureDelegated), so read per call.
		ShellJobs: func() *tools.ShellJobEnv {
			if d.agLazy == nil {
				return nil
			}
			if ag := d.agLazy(); ag != nil {
				return ag.ShellJobs
			}
			return nil
		},
		// #2728: a spawn whose turn ends with background work running
		// stays running until that work ends.
		BackgroundWork: func(bk string) string {
			if d.agLazy == nil {
				return ""
			}
			if ag := d.agLazy(); ag != nil {
				return ag.BackgroundWork(bk)
			}
			return ""
		},
	}
	if d.path == pathExec {
		// A delegated agent: one-shots run as batches on its own backend.
		// The API one-shot fields (clients, model groups, fallbacks,
		// routing, the API tool-loop budgets) stay unset (#spawn-oneshot).
		spec, _ := delegator.SpecFor(acfg.Backend)
		if q, ok := delegator.UsageQueryFor(acfg.Backend); ok {
			// #2662: cached per account and read on a 4-14 min schedule (one
			// Claude Code read is a throwaway CC process and ~25-60 s); the
			// agents on one login share one account (#3104), and agents on
			// other logins have their own. The schedule skips while the
			// reserve is 0 (the check is off). Each successful read is
			// stored in the account's usage history (#3103). The agent
			// registers for every account of its pool (#3186).
			accounts := agentAccounts(d.p.cfg, spec, acfg.ID, acfg.BackendConfig.Accounts)
			readers := make(map[*account.Account]tools.UsageReader, len(accounts))
			for _, acct := range accounts {
				hist := acct.Readings(acfg.ID)
				// #3151: after each stored read the app's roster carries
				// the new figures (re-sent only when they changed). One
				// record hook runs per account read, so one check per read.
				//
				// #3351: a read that gets the login's rate limits from the
				// server ends a pending login (ConfirmLoginOnUsageRead), so
				// an account signed in outside foci can take new sessions
				// again; the schedule also reads while the login is owed,
				// with the reserve check off.
				readers[acct] = tools.SpawnUsageReader(acct.Key(), usageTarget(d.p.cfg, acfg, acct), acct.ConfirmLoginOnUsageRead(q),
					func() bool { return live.Load().Tools.SpawnReservePercent > 0 || acct.Login().Pending() },
					func(info *delegator.UsageInfo, source string) {
						hist.RecordRead(info, source)
						app.AgentUsageChanged()
					})
				// #3144: a Claude Code agent is told of each usage warning
				// level ([notify] usage_warning_levels, #3145) its account's
				// reads reach, as the stream's notices are.
				if spec.UsageReadNotices != nil {
					tools.OnSpawnUsageRead(acct.Key(), acfg.ID,
						usageReadAlerter(d.connMgr, acfg.ID, acct, func() *account.Pool {
							if d.agLazy != nil {
								if ag := d.agLazy(); ag != nil {
									return ag.Accounts()
								}
							}
							return nil
						}, spec.UsageReadNotices,
							func() string { return live.Load().Notify.RateLimitNotifyTo },
							func() []int { return live.Load().Notify.UsageWarningLevels },
							app.OpenSessionsForAgent, hist))
				}
				// #3519: a banked reset about to expire is announced, and
				// #3530: used, once for the account.
				if spec.Supports(delegator.CapUsageResets) && hist != nil {
					notify := accountNotifier(d.connMgr, acfg.ID, acct, func() *account.Pool {
						if d.agLazy != nil {
							if ag := d.agLazy(); ag != nil {
								return ag.Accounts()
							}
						}
						return nil
					}, func() string { return live.Load().Notify.RateLimitNotifyTo }, app.OpenSessionsForAgent)
					tools.OnSpawnUsageRead(acct.Key(), acfg.ID+"/resets",
						usageResetWarner(notify, acct, func() time.Duration { return live.Load().Notify.UsageResetWarn }, usageResets.autoBefore, hist))
					target := usageTarget(d.p.cfg, acfg, acct)
					usageResets.register(&resetAccount{
						name: resetPlanName(hist, acct),
						hist: hist,
						use: func(ctx context.Context, id string) (delegator.ResetOutcome, *delegator.UsageInfo, error) {
							return spec.RedeemReset(ctx, target, id)
						},
						lift:    func() { acct.ClearHold() },
						changed: app.AgentUsageChanged,
						notify:  notify,
					})
				}
			}
			// The check reads the account the spawn runs on (#3292, #3296):
			// see tools.AccountUsageReader.
			spawnDeps.Usage = tools.AccountUsageReader(func(sessionKey string) *account.Account {
				if d.agLazy != nil {
					if ag := d.agLazy(); ag != nil {
						return ag.AccountFor(sessionKey)
					}
				}
				return nil
			}, readers)
			// #3151: the app's new-conversation picker shows the agent's
			// allowance from its stored figures. A conversation that does
			// not exist yet has no session to ask: its main figures are the
			// account a new session would start on now (the pool's pick,
			// #3186), and an agent on two or more logins also sends every
			// login's figures, the pick marked (#3253).
			app.SetChatAccountSource(acfg.ID, func(sessionKey string) string {
				if d.agLazy == nil {
					return ""
				}
				return d.agLazy().Accounts().Peek(sessionKey).Key()
			})
			app.SetAgentUsageSource(acfg.ID, func() *fap.AgentUsage {
				pick, overPace := accounts[0], false
				if d.agLazy != nil {
					if ag := d.agLazy(); ag != nil {
						pool := ag.Accounts()
						if next := pool.Next(); next != nil {
							pick = next
						}
						overPace = pool.OverPace(time.Now()) // #3267
					}
				}
				logins := make([]usageLogin, len(accounts))
				for i, acct := range accounts {
					logins[i] = usageLogin{
						id:     acct.Key(),
						name:   acct.Name(),
						picked: acct.Key() == pick.Key(),
						read:   appUsageFromBinding(acct.Readings(acfg.ID)),
					}
				}
				u := appUsageOfLogins(logins, overPace)
				if u != nil {
					u.ManageURL = spec.UsageManageURL // #3519
				}
				return u
			})
		}
		spawnDeps.Delegated = &tools.DelegatedSpawn{
			Spec: spec,
			Runner: func() tools.BatchRunner {
				if d.agLazy == nil {
					return nil
				}
				if ag := d.agLazy(); ag != nil && ag.DelegatedManager != nil {
					return ag.DelegatedManager
				}
				return nil
			},
		}
	} else {
		spawnDeps.Client = d.client
		spawnDeps.ClientProvider = d.p.clientProvider
		// #2981: a character spawn runs on the agent's main-session prompt
		// (environment, character files, skills), composed for its own
		// session, with a spawn's reply-routing line (#2986). The bare
		// character files only before the agent exists.
		spawnDeps.SystemPrompt = func(sessionKey string) []provider.SystemBlock {
			if d.agLazy != nil {
				if ag := d.agLazy(); ag != nil {
					return ag.SpawnSystemBlocksFor(sessionKey)
				}
			}
			if d.bootstrap != nil {
				return d.bootstrap.SystemBlocks()
			}
			return nil
		}
		spawnDeps.GroupResolver = d.groupResolver
		spawnDeps.FallbackFunc = d.fallbackFn
		spawnDeps.FallbackModel = d.resolvedModel
		spawnDeps.FallbackFormat = d.defaultFormat
		spawnDeps.ProviderRoutingFor = config.RoutingFor(modelDefaultsFn(d.p.modelsFn()))
		spawnDeps.MaxToolLoops = func() int { return live.Load().Loop.MaxToolLoops }
		spawnDeps.ExploreMaxDepth = func() int { return live.Load().Tools.ExploreMaxDepth }
		// #3100: the explore spawn's read is the main read with the #3076
		// area check made conditional on tools.explore_confine_reads (off by
		// default, read live). Blocklist and canonicalisation always apply.
		spawnDeps.ExploreRead = exploreReadTool(d)
	}
	if depthEnabled(d) {
		// #2624: a reported depth leaf's spawns pass up its tree at each
		// fan-in, held until then.
		spawnDeps.Route = d.getDepth().SpawnRoute
	}
	d.spawner = tools.NewSpawner(spawnDeps, func() tools.SpawnAgent {
		// A nil *agent.Agent must stay a nil interface, or the callers'
		// "agent not available" check could never fire.
		if d.agLazy == nil {
			return nil
		}
		if ag := d.agLazy(); ag != nil {
			return ag
		}
		return nil
	})
	if live != nil {
		// #2722: a max_concurrent_spawns edit applies to the next slot
		// acquisitions; a raise starts queued spawns, a lower stops none.
		sp := d.spawner
		live.OnChange(func(old, fresh *config.ResolvedAgentConfig) {
			if old.Tools.MaxConcurrentSpawns != fresh.Tools.MaxConcurrentSpawns {
				sp.SetMaxConcurrent(fresh.Tools.MaxConcurrentSpawns)
			}
		})
	}
	tools.RegisterSpawner(acfg.ID, d.spawner) // #2632: backend prompts route a spawn's to its owner
	if d.out != nil {
		d.out.spawner = d.spawner
	}
	return d.spawner
}

// appInvokerFor finds the agent's connection that can run device tools. It
// searches every connection, not Primary: default_platform or the most recently
// active session can make Primary a non-app connection, which would report "no
// device" with a device attached (#2769).
func appInvokerFor(connMgr platform.ConnectionManager, agentID string) (tools.AppInvoker, bool) {
	for _, conn := range connMgr.AllForAgent(agentID) {
		if inv, ok := conn.(tools.AppInvoker); ok {
			return inv, true
		}
	}
	return nil, false
}
