package main

import (
	"context"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	"foci/internal/agent"
	"foci/internal/app"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/jitmemory"
	"foci/internal/memory"
	"foci/internal/memsearch"
	"foci/internal/workspace"
)

// jitStore is the one JIT memory database (<data>/jit_memory.db) every agent
// shares (#3175). It is opened at the first run, so an install that never
// turns the feature on never creates it.
var jitStore struct {
	once  sync.Once
	store *jitmemory.Store
}

// jitStoreFor returns the shared store, opening it at the first call; nil
// (logged once) when it cannot be opened: runs are then not recorded.
func jitStoreFor(cfg *config.Config) func() *jitmemory.Store {
	return func() *jitmemory.Store {
		jitStore.once.Do(func() {
			s, err := jitmemory.OpenStore(cfg.DataPath("jit_memory.db"))
			if err != nil {
				mainLog.Warnf("jit memory: %v; runs are not recorded", err)
				return
			}
			jitStore.store = s
		})
		return jitStore.store
	}
}

// jitSourceDirs maps each memory source name the agent's index uses to its
// directory, by the rule buildAgentMemorySources names them.
func jitSourceDirs(cfg *config.Config, acfg config.AgentConfig) map[string]string {
	dirs := map[string]string{}
	for _, src := range cfg.Memory.Sources {
		dirs[src.Name] = src.Dir
	}
	for _, src := range acfg.Memory.Sources {
		dirs[config.AgentMemorySourcePrefix+src.Name] = src.Dir
	}
	return dirs
}

// jitWikiSources names the agent's wiki sources (kind "wiki", #3335) as its
// index names them, by the rule buildAgentMemorySources names them.
func jitWikiSources(cfg *config.Config, acfg config.AgentConfig) []string {
	var out []string
	for _, src := range cfg.Memory.Sources {
		if src.Kind == config.MemorySourceKindWiki {
			out = append(out, src.Name)
		}
	}
	for _, src := range acfg.Memory.Sources {
		if src.Kind == config.MemorySourceKindWiki {
			out = append(out, config.AgentMemorySourcePrefix+src.Name)
		}
	}
	return out
}

// memSourceViews returns the agent's source directories and wiki sources,
// read at each call from its index's current sources (p.memSources), so a
// live [[memory.sources]] edit (#3337) reaches memory_search and JIT memory.
// Without p.memSources (tests) they are fixed from p.cfg and p.acfg.
func memSourceViews(p setupParams) (dirs func() map[string]string, wiki func() map[string]bool) {
	if p.memSources == nil {
		d := jitSourceDirs(p.cfg, p.acfg)
		w := map[string]bool{}
		for _, n := range jitWikiSources(p.cfg, p.acfg) {
			w[n] = true
		}
		return func() map[string]string { return d }, func() map[string]bool { return w }
	}
	dirs = func() map[string]string {
		srcs := p.memSources()
		out := make(map[string]string, len(srcs))
		for name, src := range srcs {
			out[name] = src.Dir
		}
		return out
	}
	wiki = func() map[string]bool {
		out := map[string]bool{}
		for name, src := range p.memSources() {
			if src.Kind == memory.SourceKindWiki {
				out[name] = true
			}
		}
		return out
	}
	return dirs, wiki
}

// newMemSearcher is the agent's shared memory search (#3185): the one
// memory_search and JIT memory both call, with the own-material rules. Its
// window is [jit_memory] dedupe_compactions, read live.
func newMemSearcher(p setupParams) *memsearch.Searcher {
	rc := p.resolvedLive
	dirs, wiki := memSourceViews(p)
	return &memsearch.Searcher{
		Backends:       p.memBackends,
		DefaultBackend: func() string { return rc.Load().MemorySearch.SearchBackend },
		Conv:           p.convReader,
		Own:            p.ownIndex,
		SourceDirs:     dirs,
		WikiSources:    wiki,
		Window:         func() int { return rc.Load().JITMemory.DedupeCompactions },
	}
}

// jitFastModel calls JIT memory's fast model directly (app.AskFastModel),
// never through a backend batch: Dick's ruling Q115, the foci_summary path
// runs a Claude Code batch (~4 s).
func jitFastModel(agentID string) jitmemory.ModelFunc {
	return func(ctx context.Context, c jitmemory.ModelCall) (string, jitmemory.CallReport, error) {
		answer, rep, err := app.AskFastModel(ctx, jitFastAsk(agentID, c))
		return answer, jitmemory.CallReport{Model: rep.Model, InputTokens: rep.InputTokens, OutputTokens: rep.OutputTokens,
			Duration: rep.Duration, CostUSD: rep.CostUSD, JSON: rep.JSON}, err
	}
}

// jitFastAsk is the fast-model call c of agentID's JIT engine: the judge's
// reasoning, token cap and provider routing (#3304) and its JSON form (#3459)
// pass through as set.
func jitFastAsk(agentID string, c jitmemory.ModelCall) app.FastAsk {
	return app.FastAsk{What: c.What, Memory: true, Model: c.Model, System: c.System, User: c.User, MaxTokens: c.MaxTokens,
		AgentID: agentID, Reasoning: c.Reasoning, Provider: c.Provider, NoFallbacks: c.NoFallbacks,
		WholeInput: c.WholeInput, JSON: app.FastAskJSON(c.JSON)}
}

// ownToolIOGap reads a delegated backend's tool_io declaration (#3187
// Q127): gap is true unless it declares Yes, with level "partial" or "no"
// and the declaration's reason. An API agent's tool loop sees every tool,
// so it has no Spec to ask.
func ownToolIOGap(spec delegator.Spec) (level, reason string, gap bool) {
	sup := spec.Support(delegator.CapToolIO)
	switch sup.State() {
	case delegator.Supported:
		return "", "", false
	case delegator.PartialState:
		return "partial", sup.Reason, true
	case delegator.Undeclared:
		return "no", "not declared", true
	default:
		return "no", sup.Reason, true
	}
}

// wireJITMemory gives ag its JIT memory engine and the delivery of its
// results (#3175), and the own-material index its tool events feed (#3185). Wired for every agent with a memory index; the feature
// itself is gated per message by [jit_memory] enabled, so turning it on is a
// live config edit.
func wireJITMemory(ag *agent.Agent, p setupParams) {
	if len(p.memBackends) == 0 {
		return
	}
	acfg, cfg := p.acfg, p.cfg
	ag.OwnMemory = p.ownIndex
	if ag.DelegatedManager != nil {
		if level, reason, gap := ownToolIOGap(ag.DelegatedManager.Spec); gap {
			p.ownIndex.NoteToolIO(acfg.ID, ag.DelegatedManager.Spec.Name, level, reason)
		}
	}
	_, wikiSet := memSourceViews(p) // live (#3337)
	ag.JIT = jitmemory.New(jitmemory.Deps{
		AgentID: acfg.ID,
		Search:  newMemSearcher(p).Search,
		SystemPromptFiles: func() []string {
			if ag.Bootstrap != nil {
				return ag.Bootstrap.FilePaths()
			}
			out := make([]string, 0, len(workspace.DefaultFileOrder))
			for _, name := range workspace.DefaultFileOrder {
				out = append(out, filepath.Join(acfg.Workspace, name))
			}
			return out
		},
		Model:       jitFastModel(acfg.ID),
		Store:       jitStoreFor(cfg),
		WikiSources: func() []string { return slices.Sorted(maps.Keys(wikiSet())) },
	})
	ag.JITJudgeReady = app.MemoryModelReady
	// A result goes to the agent as a message within the agent (#3114): it
	// steers into a running turn, else runs as a work turn that delivers to
	// the session's chat.
	ag.JITDeliverFn = func(sessionKey, text string) {
		deliverToSessionChat(ag, agent.WithSkipHolds(p.ctx), agent.TriggerJITMemory, p.connMgr, acfg.ID, sessionKey, text, nil, "")
	}
}
