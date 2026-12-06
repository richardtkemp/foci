package codex

import (
	"encoding/json"
	"strings"
	"time"
)

// JSON-RPC 2.0 message types (without the "jsonrpc":"2.0" header, as per
// the Codex app-server wire format — one JSON object per line over stdio).

// rpcRequest is a client-to-server request.
type rpcRequest struct {
	Method string      `json:"method"`
	ID     int64       `json:"id"`
	Params interface{} `json:"params,omitempty"`
}

// rpcNotification is a message with no ID (either direction).
type rpcNotification struct {
	Method string      `json:"method"`
	Params interface{} `json:"params,omitempty"`
}

// rpcResponse is a server-to-client response to a prior request.
type rpcResponse struct {
	ID     int64           `json:"id"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// rpcReply is what sendAndWait receives on a pending-RPC channel: the result
// payload on success, or a non-nil err carrying the server's JSON-RPC error
// (previously discarded, so every server-side error masqueraded as "process
// exited").
type rpcReply struct {
	result json.RawMessage
	err    error
}

// --- Wire envelope (for parsing incoming lines) ---

// wireEnvelope is used to discriminate incoming messages: requests have
// method + id, notifications have method only, responses have id only.
type wireEnvelope struct {
	Method string `json:"method,omitempty"`
	ID     *int64 `json:"id,omitempty"`
}

// --- Initialize ---

type initializeParams struct {
	ClientInfo clientInfo `json:"clientInfo"`
}

type clientInfo struct {
	Name    string `json:"name"`
	Title   string `json:"title"`
	Version string `json:"version"`
}

// --- Thread ---

type threadStartParams struct {
	Config            map[string]any `json:"config"`
	ApprovalsReviewer string         `json:"approvalsReviewer"`
	Model             string         `json:"model,omitempty"`
	Cwd               string         `json:"cwd,omitempty"`
	Sandbox           string         `json:"sandbox,omitempty"`
	BaseInstructions  string         `json:"baseInstructions,omitempty"`
	Ephemeral         bool           `json:"ephemeral,omitempty"`
}

type threadForkParams struct {
	ExcludeTurns      bool           `json:"excludeTurns,omitempty"`
	ApprovalsReviewer string         `json:"approvalsReviewer,omitempty"`
	Config            map[string]any `json:"config"`
	Sandbox           string         `json:"sandbox,omitempty"`
	ThreadID          string         `json:"threadId"`
	Ephemeral         bool           `json:"ephemeral,omitempty"`
}

// threadInjectItemsParams appends raw Responses API items to a thread's
// model-visible history (thread/inject_items, codex app-server 0.145.0 schema).
type threadInjectItemsParams struct {
	ThreadID string `json:"threadId"`
	Items    []any  `json:"items"`
}

type threadResumeParams struct {
	Config            map[string]any `json:"config"`
	ApprovalsReviewer string         `json:"approvalsReviewer"`
	ThreadID          string         `json:"threadId"`
	Sandbox           string         `json:"sandbox,omitempty"`
	// BaseInstructions re-sends the freshly-generated system prompt on resume
	// (verified supported by codex 0.144.5's ThreadResumeParams schema, same
	// field as ThreadStartParams). Without it a thread surviving a gateway
	// restart runs forever on the prompt captured at thread-creation time —
	// MEMORY.md edits, today's date, and skill changes never reach it.
	BaseInstructions string `json:"baseInstructions,omitempty"`
}

type threadInfo struct {
	ID     string       `json:"id"`
	Path   string       `json:"path,omitempty"`
	Status threadStatus `json:"status"`
}

type threadStatus struct {
	Type        string   `json:"type"`
	ActiveFlags []string `json:"activeFlags,omitempty"`
}

func (s threadStatus) String() string {
	if s.Type == "" {
		return ""
	}
	if len(s.ActiveFlags) == 0 {
		return s.Type
	}
	return s.Type + " (" + strings.Join(s.ActiveFlags, ",") + ")"
}

type threadResult struct {
	Sandbox           *sandboxPolicy `json:"sandbox,omitempty"`
	ApprovalsReviewer string         `json:"approvalsReviewer"`
	Thread            threadInfo     `json:"thread"`
	Model             string         `json:"model,omitempty"`
}

type threadStartedParams struct {
	Thread threadInfo `json:"thread"`
}

type threadStatusChangedParams struct {
	ThreadID string       `json:"threadId"`
	Status   threadStatus `json:"status"`
}

// --- Models ---

type modelListParams struct {
	Cursor        string `json:"cursor,omitempty"`
	IncludeHidden bool   `json:"includeHidden"`
}

type modelListResponse struct {
	Data       []codexModel `json:"data"`
	NextCursor *string      `json:"nextCursor"`
}

type codexModel struct {
	ID                        string                  `json:"id"`
	Model                     string                  `json:"model"`
	SupportedReasoningEfforts []reasoningEffortOption `json:"supportedReasoningEfforts"`
}

type reasoningEffortOption struct {
	ReasoningEffort string `json:"reasoningEffort"`
}

// --- Turn ---

type turnStartParams struct {
	ApprovalsReviewer string         `json:"approvalsReviewer,omitempty"`
	ThreadID          string         `json:"threadId"`
	Input             []turnInput    `json:"input"`
	Cwd               string         `json:"cwd,omitempty"`
	Model             string         `json:"model,omitempty"`
	Effort            string         `json:"effort,omitempty"`
	ApprovalPolicy    string         `json:"approvalPolicy,omitempty"`
	SandboxPolicy     *sandboxPolicy `json:"sandboxPolicy,omitempty"`
}

type turnInput struct {
	Type string `json:"type"` // "text"
	Text string `json:"text"`
}

// turnInterruptParams is the turn/interrupt request payload. Both fields are
// required (codex 0.167.0 v2/TurnInterruptParams.json); codex answers {} and
// then sends turn/completed with status "interrupted". A turnId that is not
// the running turn is rejected: "expected active turn id X but found Y".
type turnInterruptParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
}

// turnSteerParams is the turn/steer request payload. expectedTurnId is a
// REQUIRED precondition (verified live against codex app-server 0.144.5 via
// --strict-config/generate-json-schema and a live app-server probe): the
// request is rejected with "no active turn to steer" if it doesn't match
// the thread's currently active turn (e.g. the turn already completed
// before the steer landed). Omitting the field entirely (the prior
// implementation) is rejected outright: "Invalid request: missing field
// `expectedTurnId`" — so unqualified turn/steer calls never succeeded.
type turnSteerParams struct {
	ThreadID       string      `json:"threadId"`
	ExpectedTurnID string      `json:"expectedTurnId"`
	Input          []turnInput `json:"input"`
}

type sandboxPolicy struct {
	// camelCase enum: "readOnly", "workspaceWrite", "dangerFullAccess",
	// "externalSandbox". Deliberately NOT the same spelling as
	// threadStartParams.Sandbox, which is kebab ("read-only",
	// "workspace-write", "danger-full-access") — codex uses different casing
	// for the two, and each rejects the other's spelling with -32600.
	Type          string   `json:"type"`
	WritableRoots []string `json:"writableRoots,omitempty"`
	NetworkAccess bool     `json:"networkAccess,omitempty"`
}

// --- Notifications (server → client) ---

// turnStartedParams carries the turn ID at turn start.
type turnStartedParams struct {
	Turn struct {
		ID     string `json:"id"`
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
	} `json:"turn"`
}

// turnCompletedParams carries the final turn status.
type turnCompletedParams struct {
	ThreadID string `json:"threadId"`
	Turn     struct {
		ID     string `json:"id"`
		Status string `json:"status"` // "completed", "interrupted", "failed"
		Error  *struct {
			Message string `json:"message"`
		} `json:"error,omitempty"`
	} `json:"turn"`
}

// itemStartedParams signals an item (command, message, etc.) began.
type itemStartedParams struct {
	ThreadID string          `json:"threadId"`
	TurnID   string          `json:"turnId,omitempty"`
	Item     json.RawMessage `json:"item"`
}

// itemCompletedParams signals an item finished.
type itemCompletedParams struct {
	ThreadID string          `json:"threadId"`
	TurnID   string          `json:"turnId,omitempty"`
	Item     json.RawMessage `json:"item"`
}

// agentMessageDeltaParams carries a streaming text delta.
type agentMessageDeltaParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId,omitempty"`
	Delta    string `json:"delta"`
}

// tokenUsageBreakdown is one TokenUsageBreakdown from codex's app-server
// protocol schema (v2/ThreadTokenUsageUpdatedNotification.json).
type tokenUsageBreakdown struct {
	InputTokens           int `json:"inputTokens"`
	OutputTokens          int `json:"outputTokens"`
	CachedInputTokens     int `json:"cachedInputTokens"`
	CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
	ReasoningOutputTokens int `json:"reasoningOutputTokens"`
	TotalTokens           int `json:"totalTokens"`
}

// tokenUsageParams carries token usage updates for the active thread.
// Emitted as thread/tokenUsage/updated ONCE PER API CYCLE, not once per turn:
// a turn making three tool calls emits four (probe-verified against codex
// 0.145.0 — three tool cycles plus the final answer), each carrying that
// cycle's own figures in Last. Total is a running sum of every Last for the
// THREAD's whole lifetime (it does not reset between turns), so a per-turn
// figure comes from accumulating Last, not from reading Total. See #1855.
type tokenUsageParams struct {
	ThreadID   string `json:"threadId"`
	TurnID     string `json:"turnId,omitempty"`
	TokenUsage struct {
		Last               tokenUsageBreakdown `json:"last"`
		Total              tokenUsageBreakdown `json:"total"`
		ModelContextWindow int                 `json:"modelContextWindow,omitempty"`
	} `json:"tokenUsage"`

	// rawUsage is the tokenUsage object as codex sent it, for the
	// unseen-key check (ledger.go, invUnseenField).
	rawUsage json.RawMessage
}

// UnmarshalJSON decodes the notification and keeps its raw tokenUsage beside
// it.
func (p *tokenUsageParams) UnmarshalJSON(data []byte) error {
	type plain tokenUsageParams
	if err := json.Unmarshal(data, (*plain)(p)); err != nil {
		return err
	}
	var raw struct {
		TokenUsage json.RawMessage `json:"tokenUsage"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.rawUsage = raw.TokenUsage
	return nil
}

// serverRequestResolvedParams confirms a pending approval was answered.
// Emitted as serverRequest/resolved.
type serverRequestResolvedParams struct {
	ThreadID  string `json:"threadId"`
	RequestID any    `json:"requestId"`
}

// reasoningDeltaParams carries a streaming reasoning text delta.
// Emitted as item/reasoning/textDelta.
type reasoningDeltaParams struct {
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId,omitempty"`
	ItemID   string `json:"itemId,omitempty"`
	Delta    string `json:"delta"`
}

// reasoningSummaryDeltaParams carries a streaming reasoning summary delta.
// Emitted as item/reasoning/summaryTextDelta.
type reasoningSummaryDeltaParams struct {
	ThreadID     string `json:"threadId"`
	TurnID       string `json:"turnId,omitempty"`
	ItemID       string `json:"itemId,omitempty"`
	Delta        string `json:"delta"`
	SummaryIndex int    `json:"summaryIndex,omitempty"`
}

// threadNameUpdatedParams carries an auto-generated thread name.
// Emitted as thread/name/updated after Codex generates a summary title.
type threadNameUpdatedParams struct {
	ThreadID   string  `json:"threadId"`
	ThreadName *string `json:"threadName"`
}

// compactStartParams is the params for thread/compact/start.
type compactStartParams struct {
	ThreadID string `json:"threadId"`
}

// threadUnsubscribeParams / threadUnsubscribeResult are thread/unsubscribe
// (codex app-server 0.166.0 schema). Status is "unsubscribed", "notSubscribed"
// or "notLoaded". See release.go for what the call does and does not do.
type threadUnsubscribeParams struct {
	ThreadID string `json:"threadId"`
}

type threadUnsubscribeResult struct {
	Status string `json:"status"`
}

// configWarningParams carries a recoverable configuration or initialization
// problem. Emitted as the configWarning notification.
type configWarningParams struct {
	Summary string `json:"summary"`
	Details string `json:"details,omitempty"`
	Path    string `json:"path,omitempty"`
}

// runtimeWarningParams carries a non-fatal runtime warning.
// Emitted as the warning notification.
type runtimeWarningParams struct {
	ThreadID string `json:"threadId,omitempty"`
	Message  string `json:"message"`
}

// wsFallbackWarning marks the runtime warning codex sends when its WebSocket
// upgrade is refused (403/401) and it retries over HTTPS. foci drops it
// (#3378).
const wsFallbackWarning = "Falling back from WebSockets to HTTPS transport"

// --- Approval requests (server-initiated) ---

// commandApprovalParams is the payload of item/commandExecution/requestApproval.
type commandApprovalParams struct {
	ItemID   string `json:"itemId"`
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Reason   string `json:"reason,omitempty"`
	Command  string `json:"command,omitempty"`
	Cwd      string `json:"cwd,omitempty"`
}

// fileChangeApprovalParams is the payload of item/fileChange/requestApproval.
type fileChangeApprovalParams struct {
	ItemID   string `json:"itemId"`
	ThreadID string `json:"threadId"`
	TurnID   string `json:"turnId"`
	Reason   string `json:"reason,omitempty"`
}

// --- Approval response (client → server) ---

type approvalResponse struct {
	Decision string `json:"decision"` // "accept", "decline", "acceptForSession", "cancel"
}

// --- Item type discrimination ---

type itemEnvelope struct {
	Type   string `json:"type"`
	ID     string `json:"id"`
	Status string `json:"status,omitempty"`
	Text   string `json:"text,omitempty"`
	// commandExecution fields. AggregatedOutput is "the command's output,
	// aggregated from stdout and stderr" (string|null in the codex-cli
	// 0.145.0 generated schema, CommandExecutionThreadItem); set on
	// item/completed.
	Command          string  `json:"command,omitempty"`
	AggregatedOutput *string `json:"aggregatedOutput,omitempty"`
	// fileChange fields
	Changes []fileChangeEntry `json:"changes,omitempty"`
	// mcpToolCall / dynamicToolCall fields
	Tool      string          `json:"tool,omitempty"`
	Namespace string          `json:"namespace,omitempty"`
	Server    string          `json:"server,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
	// webSearch fields
	Query string `json:"query,omitempty"`
	// sleep fields (SleepThreadItem, emitted by the clock.sleep tool)
	DurationMs int64 `json:"durationMs,omitempty"`
	// agentMessage fields. Phase distinguishes mid-turn narration from the
	// terminal answer (live-verified against codex app-server 0.144.5's
	// generate-json-schema output AND a live turn: "commentary" precedes a
	// tool call, "final_answer" is the turn's actual response). The server's
	// own schema doc notes it isn't emitted by every model/provider, so a
	// missing/empty phase must be treated as "unknown" and accumulated as
	// before (backward compat), never dropped.
	Phase string `json:"phase,omitempty"`
}

// fileChangeEntry is one file change in a fileChange item's changes array
// (codex FileUpdateChange). Diff is required in the schema: codex fills it
// (app-server-protocol item_builders.rs format_file_change_diff) with the new
// file's content for "add", the removed file's content for "delete", and the
// unified diff for "update".
type fileChangeEntry struct {
	Path string          `json:"path,omitempty"`
	Kind patchChangeKind `json:"kind"`
	Diff string          `json:"diff,omitempty"`
}

// patchChangeKind is codex's PatchChangeKind: an object, not a string
// (verified against the codex 0.164.0 generated app-server schema). Type is
// "add", "delete" or "update"; an update that renames carries MovePath.
type patchChangeKind struct {
	Type     string `json:"type"`
	MovePath string `json:"move_path,omitempty"`
}

// rateLimitSnapshot is codex's RateLimitSnapshot (account/rateLimits/read and
// account/rateLimits/updated), the fields foci uses. See ratelimits.go for
// the live-verified shape.
type rateLimitSnapshot struct {
	LimitID              string           `json:"limitId,omitempty"`
	LimitName            *string          `json:"limitName,omitempty"`
	Primary              *rateLimitWindow `json:"primary,omitempty"`
	Secondary            *rateLimitWindow `json:"secondary,omitempty"`
	Credits              *creditsSnapshot `json:"credits,omitempty"`
	PlanType             *string          `json:"planType,omitempty"`
	RateLimitReachedType *string          `json:"rateLimitReachedType,omitempty"`
}

// rateLimitWindow is one usage window. The schema types usedPercent as an
// integer; it is decoded as a number so a fractional value never fails.
type rateLimitWindow struct {
	UsedPercent        float64 `json:"usedPercent"`
	WindowDurationMins *int64  `json:"windowDurationMins,omitempty"`
	ResetsAt           *int64  `json:"resetsAt,omitempty"`
}

func (w rateLimitWindow) usedPercent() int { return int(w.UsedPercent) }

// resetTime is when the window resets; zero when not reported.
func (w rateLimitWindow) resetTime() time.Time {
	if w.ResetsAt == nil || *w.ResetsAt == 0 {
		return time.Time{}
	}
	return time.Unix(*w.ResetsAt, 0)
}

// length is how long the window lasts; zero when not reported.
func (w rateLimitWindow) length() time.Duration {
	if w.WindowDurationMins == nil || *w.WindowDurationMins <= 0 {
		return 0
	}
	return time.Duration(*w.WindowDurationMins) * time.Minute
}

type creditsSnapshot struct {
	HasCredits bool    `json:"hasCredits"`
	Unlimited  bool    `json:"unlimited"`
	Balance    *string `json:"balance,omitempty"`
}
