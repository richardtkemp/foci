package tools

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"foci/internal/delegator"
)

// BatchRunner is the minimal one-shot capability BatchSummariser needs from
// the agent's DelegatedManager (foci/internal/agent). It is declared here
// narrowly rather than depending on *agent.DelegatedManager directly because
// internal/agent already imports internal/tools (for the exec bridge);
// importing agent back from tools would cycle. DelegatedManager satisfies it
// structurally via RunBatch, which runs the request as an ordinary turn on an
// ephemeral child of the calling session (#1962).
type BatchRunner interface {
	RunBatch(ctx context.Context, req delegator.BatchRequest) (string, error)
}

// BackgroundJobRunner is what BatchSummariser needs from the agent's
// DelegatedManager (foci/internal/agent; declared here for the reason
// BatchRunner is): RunBackgroundJob picks the job's model (#3440): a set
// batch_model runs a batch on the agent's backend, unset goes to foci's fast
// model, and with no fast model a batch on the fallback model.
type BackgroundJobRunner interface {
	RunBackgroundJob(ctx context.Context, req delegator.BatchRequest, fast delegator.FastCall) (text, model string, err error)
}

// BatchSummariser implements Summariser for a delegated agent through its
// DelegatedManager.RunBackgroundJob: with batch_model set, a batch on
// whichever backend (claude-code, codex, opencode) the agent uses, the
// model passed verbatim (#2032); unset, foci's fast model answers directly
// (#3440).
type BatchSummariser struct {
	// runner is a lazy accessor rather than a captured value: the tool
	// registry (and this summariser) is built by buildExecRegistry BEFORE
	// ag.DelegatedManager is assigned (cmd/foci-gw/agents_delegated.go,
	// configureDelegated) — capturing the manager at construction time would
	// capture nil. By the time Summarise() actually executes at runtime,
	// agent setup has long finished and the manager is live.
	runner func() BackgroundJobRunner

	workDir       string
	agentID       string
	maxInputChars func() int // 0 disables cap; called fresh per Summarise
}

// Fast-model limits of a foci_summary call: the answer cap the API
// summariser uses, and room for a cold provider.
const (
	summaryFastMaxTokens = 4096
	summaryFastTimeout   = 120 * time.Second
)

// NewBatchSummariser builds the delegated-agent summariser. runner is called
// fresh on each Summarise to resolve the current runner (nil if the agent's
// delegation isn't wired up yet — reported as an error, not a panic).
// workDir/agentID populate the delegator.BatchRequest (empty values fall back
// to the manager's own StartOpts).
func NewBatchSummariser(runner func() BackgroundJobRunner, workDir, agentID string, maxInputChars func() int) *BatchSummariser {
	return &BatchSummariser{
		runner:        runner,
		workDir:       workDir,
		agentID:       agentID,
		maxInputChars: maxInputChars,
	}
}

// Summarise dispatches the content+prompt envelope through the resolved
// runner and returns its trimmed text response.
func (s *BatchSummariser) Summarise(ctx context.Context, content []byte, prompt, filePath string) (string, error) {
	content = CapInputChars(content, s.maxInputChars())

	if s.runner == nil {
		return "", fmt.Errorf("batch summariser: no runner configured")
	}
	br := s.runner()
	if br == nil {
		return "", fmt.Errorf("batch summariser: no BatchRunner available (delegated manager not yet configured)")
	}

	user := summaryUserMessage(content, prompt, filePath)
	result, model, err := br.RunBackgroundJob(ctx, delegator.BatchRequest{
		Prompt:          user,
		SystemPrompt:    summarySystemPrompt,
		WorkDir:         s.workDir,
		AgentID:         s.agentID,
		OwnerSessionKey: SessionKeyFromContext(ctx),
		Purpose:         delegator.BatchPurposeSummary,
	}, delegator.FastCall{
		What:      "foci_summary",
		MaxTokens: summaryFastMaxTokens,
		// The content is already capped above (max_summary_input_chars);
		// the fast call must not cut it again at its own default.
		MaxInput: utf8.RuneCountInString(user) + 1,
		Timeout:  summaryFastTimeout,
	})
	if err != nil {
		return "", err
	}
	text := strings.TrimSpace(result)

	sessionKey := SessionKeyFromContext(ctx)
	summaryLog.Infof("session=%s transport=batch model=%s input_bytes=%d output_bytes=%d",
		sessionKey, model, len(content), len(text))

	if text == "" {
		return "(empty response)", nil
	}
	return text, nil
}
