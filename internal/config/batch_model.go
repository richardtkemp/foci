package config

// DefinedKeys paths of the global batch_model keys.
const (
	ccBatchModelKey       = "cc_backend.batch_model"
	opencodeBatchModelKey = "opencode_backend.batch_model"
)

// BatchModelKey is one batch_model key as the config file has it.
type BatchModelKey struct {
	// Model is the value as written, passed to the backend ("" = the
	// agent's own model). Meaningful only when Set.
	Model string
	// Set is true when the file sets the key, an explicit "" included. A
	// non-empty global value counts as set without DefinedKeys (a Config
	// built in code, not loaded).
	Set bool
}

// ResolvedBatchModels holds every batch_model key that can apply to an
// agent (#3440): its own backend_config one and the global one of each
// backend family. Which global applies depends on the agent's backend
// (delegator.Spec.ConfigFamily), which this package does not know: the
// gateway picks it (batchModelFor). Kept on the resolved snapshot so a live
// edit reaches the next job.
type ResolvedBatchModels struct {
	Agent           BatchModelKey // [agents.backend_config] batch_model
	CCBackend       BatchModelKey // [cc_backend] batch_model
	OpencodeBackend BatchModelKey // [opencode_backend] batch_model
}

// ResolvedBatchModel is the model foci's own small background jobs
// (foci_summary, the /prompts diff summary) on a delegated agent run on
// (#3440). When no key sets it, the job is answered by foci's fast model
// (the fast-summary target: pin_summary_model, unset = the [groups] fast
// model), and only when no fast model can be called does it run as a batch
// on Fallback.
type ResolvedBatchModel struct {
	// Model is the batch_model as written, passed to the backend ("" = the
	// agent's own model). Meaningful only when Set.
	Model string
	// Set is true when a key sets it: the per-agent backend_config
	// batch_model, else the global one of the agent's backend family.
	Set bool
	// Fallback is the model the job runs on as a batch when no key sets it
	// and no fast model can be called: the backend's
	// delegator.Spec.FallbackBatchModel (haiku on Claude Code, the old
	// default), "" (the agent's own model) on any other backend.
	Fallback string
}

// resolveBatchModels reads acfg's and cfg's batch_model keys.
func resolveBatchModels(cfg *Config, acfg AgentConfig) ResolvedBatchModels {
	var r ResolvedBatchModels
	if m := acfg.BackendConfig.BatchModel; m != nil {
		r.Agent = BatchModelKey{Model: *m, Set: true}
	}
	if cfg == nil {
		return r
	}
	if cfg.DefinedKeys[ccBatchModelKey] || cfg.CCBackend.BatchModel != "" {
		r.CCBackend = BatchModelKey{Model: cfg.CCBackend.BatchModel, Set: true}
	}
	if cfg.DefinedKeys[opencodeBatchModelKey] || cfg.OpencodeBackend.BatchModel != "" {
		r.OpencodeBackend = BatchModelKey{Model: cfg.OpencodeBackend.BatchModel, Set: true}
	}
	return r
}
