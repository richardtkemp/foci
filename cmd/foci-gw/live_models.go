package main

import (
	"sync/atomic"

	"foci/internal/agent"
	"foci/internal/config"
)

// live_models.go makes [models.*] and the model groups apply without a
// restart (#3439).
//
// [models.*] is read by many consumers built at startup (the per-model
// defaults lookups, the session model override, the fallback resolver, the
// group resolvers). They all read the table through one liveModels holder,
// which main builds from the startup config and hands to every agent build
// (setupParams.models); the live applier replaces its table from each
// freshly loaded config. A test that builds an agent without a holder reads
// its own config's table, as before.

// liveModels holds the current [models.*] table.
type liveModels struct {
	p atomic.Pointer[map[string]config.ModelConfig]
}

// newLiveModels returns a holder seeded with m.
func newLiveModels(m map[string]config.ModelConfig) *liveModels {
	l := &liveModels{}
	l.Set(m)
	return l
}

// Set replaces the table.
func (l *liveModels) Set(m map[string]config.ModelConfig) { l.p.Store(&m) }

// Get returns the current table.
func (l *liveModels) Get() map[string]config.ModelConfig { return *l.p.Load() }

// modelsTable returns h's current table, or cfg's own when there is no
// holder (an agent built by a test).
func modelsTable(h *liveModels, cfg *config.Config) map[string]config.ModelConfig {
	if h != nil {
		return h.Get()
	}
	if cfg != nil {
		return cfg.Models
	}
	return nil
}

// modelsGetter returns a getter over modelsTable(h, cfg), for consumers that
// hold a lookup function built at startup.
func modelsGetter(h *liveModels, cfg *config.Config) func() map[string]config.ModelConfig {
	return func() map[string]config.ModelConfig { return modelsTable(h, cfg) }
}

// modelsOf is the agent build's live [models.*] table.
func (p setupParams) modelsOf() map[string]config.ModelConfig { return modelsTable(p.models, p.cfg) }

// modelsFn is the agent build's live [models.*] getter.
func (p setupParams) modelsFn() func() map[string]config.ModelConfig {
	return modelsGetter(p.models, p.cfg)
}

// modelsOf is the agent's live [models.*] table; cfg is the fallback for
// an instance built without a holder.
func (inst *agentInstance) modelsOf(cfg *config.Config) map[string]config.ModelConfig {
	return modelsTable(inst.models, cfg)
}

// liveFallback holds an agent's model fallback resolver, replaced on a live
// [groups.fallbacks] or [models.*] edit. Its Func is the provider.FallbackFunc
// every consumer (the agent, the compactor, the summariser, spawns) holds, so
// one swap reaches them all. A nil resolver (no fallbacks configured) makes
// Func report no fallback, exactly as a nil FallbackFunc did.
type liveFallback struct {
	r atomic.Pointer[config.FallbackResolver]
}

// newLiveFallback returns a holder seeded with r (nil = no fallbacks).
func newLiveFallback(r *config.FallbackResolver) *liveFallback {
	lf := &liveFallback{}
	lf.Set(r)
	return lf
}

// Set replaces the resolver.
func (lf *liveFallback) Set(r *config.FallbackResolver) { lf.r.Store(r) }

// Func is the provider.FallbackFunc shape: the next model in model's chain.
func (lf *liveFallback) Func(model string) (string, string, string, bool) {
	r := lf.r.Load()
	if r == nil {
		return "", "", "", false
	}
	rm := r.Resolve(model)
	if rm == nil {
		return "", "", "", false
	}
	return rm.Developer + "/" + rm.ModelID, rm.Endpoint, rm.Format, true
}

// applyAgentModels pushes a freshly loaded config's model groups,
// fallbacks and [models.*] table into one running API agent: its group
// resolver, its fallback resolver and its default (chat) model. A delegated
// agent has none of these (its model comes from backend_config) and is left
// alone. It returns the agent's new default model, or "" when nothing
// changed it. A chat group that no longer resolves, or whose endpoint has no
// client, keeps the current default and is logged: config set refuses such
// a file (config.Validate), so this is only a hand edit.
func applyAgentModels(inst *agentInstance, resolved *config.ResolvedAgentConfig, fresh *config.Config) string {
	ag := inst.ag
	if ag == nil || ag.GroupResolver == nil {
		return ""
	}
	ag.GroupResolver.Update(resolved.Groups, fresh.Models, fresh.HasAPIAgent())
	if inst.fallback != nil {
		inst.fallback.Set(config.NewFallbackResolver(resolved.Groups.Fallbacks, nil, fresh.Models))
	}
	rm := ag.GroupResolver.ResolveCall(config.CallChat)
	if rm == nil {
		configLog.Warnf("agent %q: the chat model group no longer resolves; keeping %s", inst.id, ag.DefaultModel())
		return ""
	}
	if ag.ClientProvider == nil {
		return ""
	}
	client := ag.ClientProvider.GetClient(rm.Endpoint, rm.Format)
	if client == nil {
		configLog.Warnf("agent %q: endpoint %q unavailable for model %q; keeping %s", inst.id, rm.Endpoint, rm.ModelID, ag.DefaultModel())
		return ""
	}
	strategy := rm.CacheStrategy
	if strategy == "" {
		strategy = "auto"
	}
	model := rm.Developer + "/" + rm.ModelID
	ag.SetDefaultModel(agent.ModelTuple{Model: model, Endpoint: rm.Endpoint, Format: rm.Format, Client: client}, strategy)
	return model
}
