package agent

import (
	"context"

	"foci/internal/config"
	"foci/internal/delegator"
)

// batchModel is the agent's batch_model resolution now (#3440).
func (m *DelegatedManager) batchModel() config.ResolvedBatchModel {
	if m.BatchModelFn != nil {
		return m.BatchModelFn()
	}
	return config.ResolvedBatchModel{Model: m.BatchModel, Set: m.BatchModel != ""}
}

// RunBackgroundJob runs one of foci's own small background jobs
// (foci_summary, the /prompts diff summary) for the agent (#3440, Dick
// 2026-12-12: internal-use model keys default to the fast model when not
// set):
//
//   - a set batch_model: a batch on the agent's backend, req.Model = it;
//   - unset: foci's fast model answers directly (fast, with req's prompts,
//     owner session and the agent's id filled in);
//   - unset and no fast model can be called: a batch on the fallback model
//     (haiku on Claude Code, else the agent's own model), as before #3440.
//
// req.Model is ignored. model names what answered, for the caller's log
// ("" = the agent's own model).
func (m *DelegatedManager) RunBackgroundJob(ctx context.Context, req delegator.BatchRequest, fast delegator.FastCall) (text, model string, err error) {
	bm := m.batchModel()
	if !bm.Set && m.FastCall != nil {
		fast.System, fast.User = req.SystemPrompt, req.Prompt
		fast.Session = req.OwnerSessionKey
		if fast.AgentID = req.AgentID; fast.AgentID == "" {
			fast.AgentID = m.AgentID
		}
		text, model, ok, err := m.FastCall(ctx, fast)
		if ok {
			return text, model, err
		}
	}
	req.Model = bm.Fallback
	if bm.Set {
		req.Model = bm.Model
	}
	text, err = m.RunBatch(ctx, req)
	return text, req.Model, err
}
