package agent

// The agent-wide default model (#3439). Model/Endpoint/Format/Client and
// CacheStrategy are set once at construction from the chat call site's
// group, and an API agent's [groups] or [models.*] edit replaces them live
// through SetDefaultModel. Every read after construction goes through
// defaultModelTuple / defaultCacheStrategy / DefaultModel, under defaultMu, so
// a live swap never races a turn. A turn reads the tuple once
// (SessionModelTuple), so a turn already running finishes on the old model
// and the next turn uses the new one.

// defaultModelTuple returns the agent-wide default model tuple.
func (a *Agent) defaultModelTuple() ModelTuple {
	a.defaultMu.RLock()
	defer a.defaultMu.RUnlock()
	return ModelTuple{Model: a.Model, Endpoint: a.Endpoint, Format: a.Format, Client: a.Client}
}

// defaultEndpoint returns the agent-wide default endpoint.
func (a *Agent) defaultEndpoint() string {
	a.defaultMu.RLock()
	defer a.defaultMu.RUnlock()
	return a.Endpoint
}

// defaultCacheStrategy returns the default model's cache strategy.
func (a *Agent) defaultCacheStrategy() string {
	a.defaultMu.RLock()
	defer a.defaultMu.RUnlock()
	return a.CacheStrategy
}

// DefaultModel returns the agent-wide default model ("developer/model_id"
// for an API agent, the backend model for a delegated one): the model a
// session with no model override runs.
func (a *Agent) DefaultModel() string {
	return a.defaultModelTuple().Model
}

// SetDefaultModel replaces the agent-wide default model tuple and its cache
// strategy, for a live [groups]/[models.*] edit. Sessions with their own
// model override keep it. The caller passes the client for t's endpoint and
// format: the four legs are swapped together, never one without the others.
func (a *Agent) SetDefaultModel(t ModelTuple, cacheStrategy string) {
	a.defaultMu.Lock()
	defer a.defaultMu.Unlock()
	a.Model, a.Endpoint, a.Format, a.Client = t.Model, t.Endpoint, t.Format, t.Client
	a.CacheStrategy = cacheStrategy
}
