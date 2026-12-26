// Package ccstream implements a client for Claude Code's stream-json NDJSON
// protocol (--input-format stream-json --output-format stream-json).
//
// This file defines the typed Go structs for every message that flows over
// stdin (foci → CC) and stdout (CC → foci). Each line on the wire is a
// single JSON object; the "type" field (and optionally "subtype") discriminates
// the message kind.
package ccstream

import "encoding/json"

// ---------------------------------------------------------------------------
// Shared / reusable types
// ---------------------------------------------------------------------------

// ContentBlock represents a block inside an assistant message's content array.
// The same struct covers text, thinking, tool_use, tool_result, image, and
// document blocks; unused fields are omitted from JSON.
type ContentBlock struct {
	Type     string              `json:"type"`                  // "text"|"thinking"|"tool_use"|"tool_result"|"image"|"document"
	Text     string              `json:"text,omitempty"`        // text block content
	Thinking string              `json:"thinking,omitempty"`    // thinking block content
	ID       string              `json:"id,omitempty"`          // tool_use id
	Name     string              `json:"name,omitempty"`        // tool_use name
	Input    json.RawMessage     `json:"input,omitempty"`       // tool_use input (arbitrary JSON)
	Content  json.RawMessage     `json:"content,omitempty"`     // tool_result content
	IsError  *bool               `json:"is_error,omitempty"`    // tool_result error flag
	ToolID   string              `json:"tool_use_id,omitempty"` // tool_result back-reference
	Source   *ContentBlockSource `json:"source,omitempty"`      // image/document: base64-encoded source
}

// ContentBlockSource holds base64-encoded data for image and document content blocks.
type ContentBlockSource struct {
	Type     string `json:"type"`       // "base64"
	MimeType string `json:"media_type"` // "image/jpeg", "image/png", "application/pdf", etc.
	Data     string `json:"data"`       // base64-encoded data
}

// TokenUsage holds token counts for a single API call or accumulated turn.
type TokenUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`

	// CacheCreation splits CacheCreationInputTokens by cache TTL. Anthropic
	// bills a 1-hour cache write at ~1.6x a 5-minute one, so the split is a
	// price difference, not a detail.
	//
	// It exists ONLY on per-message usage. The result message's ModelUsage
	// reports a single merged cacheCreationInputTokens, so once a turn is
	// summarised there the split is gone — which is why #1866 accumulates it
	// per assistant message rather than reading it off the result.
	//
	// nil when CC does not report a breakdown; treat that as "TTL unknown",
	// never as "all one TTL".
	CacheCreation *CacheCreationSplit `json:"cache_creation,omitempty"`
}

// CacheCreationSplit is the per-TTL breakdown of one call's cache-write tokens.
//
// Probe-verified 2026-09-09 (CC 2.1.261, verify-cc-stream-hooks/ttl_probe.sh):
// the MAIN thread caches at 1h exclusively and SUBAGENT (Task) calls cache at
// 5m exclusively, on two models and in both foreground and background mode.
// Do not hardcode that mapping — read these fields. It is CC's choice to make
// and it has already changed once.
type CacheCreationSplit struct {
	Ephemeral5m int `json:"ephemeral_5m_input_tokens"`
	Ephemeral1h int `json:"ephemeral_1h_input_tokens"`
}

// ModelUsage holds per-model token and cost accounting in a ResultMessage.
//
// WebSearchRequests counts CC's WebSearch tool calls, each billed per call and
// included in CostUSD (#1913). Like every counter here it is CUMULATIVE over the
// CC process. Probe-verified 2026-09-23 (one process, three turns: search,
// none, search): 1, 1, 2 — and it lands on the model that RAN the search
// (claude-haiku-4-5, CC's search sub-call), not the turn's model. It is the
// ONLY place the count appears: the result's usage.server_tool_use and every
// per-message usage report zero on the same turns.
type ModelUsage struct {
	InputTokens              int     `json:"inputTokens"`
	OutputTokens             int     `json:"outputTokens"`
	CacheReadInputTokens     int     `json:"cacheReadInputTokens"`
	CacheCreationInputTokens int     `json:"cacheCreationInputTokens"`
	WebSearchRequests        int     `json:"webSearchRequests"`
	CostUSD                  float64 `json:"costUSD"`
	ContextWindow            int     `json:"contextWindow"`
	MaxOutputTokens          int     `json:"maxOutputTokens"`
}

// PermSuggestion is a permission rule suggestion attached to a permission
// request or included in a permission allow response.
type PermSuggestion struct {
	Prefix string `json:"prefix"`
	Scope  string `json:"scope"`
}

// ---------------------------------------------------------------------------
// Stdin messages (foci → CC)
// ---------------------------------------------------------------------------

// UserMessage sends a conversational turn to Claude Code.
//
// Priority controls CC's queue dequeue order: "now" > "next" > "later".
// When omitted, CC's enqueue defaults to "next" (per claude-code's
// messageQueueManager.ts). The classes differ in more than order: "now"
// makes CC abort the in-flight ask (abort('interrupt')) and answer
// immediately in a fresh ask cycle of the same run; "next" folds at the
// next mid-turn drain (query.ts:1570-1589); "later" is excluded from the
// mid-turn drain entirely (CC's own background task notifications use it)
// and is processed between runs. foci currently sends everything at
// "next" — "now" for steers is reserved for NYI per-message tagging or an
// NYI aggressive-steer config mode.
type UserMessage struct {
	Type            string      `json:"type"` // always "user"
	Message         UserPayload `json:"message"`
	ParentToolUseID *string     `json:"parent_tool_use_id,omitempty"` // nil for top-level turns
	Priority        string      `json:"priority,omitempty"`           // "now" | "next" | "later" (omit for CC default of "next")
	SessionID       string      `json:"session_id,omitempty"`
	UUID            string      `json:"uuid,omitempty"`
	IsSynthetic     *bool       `json:"isSynthetic,omitempty"`
	Timestamp       string      `json:"timestamp,omitempty"`
}

// UserPayload is the inner message object of a UserMessage.
// Content can be a plain string or an array of ContentBlocks; use
// ContentString for the simple case and ContentBlocks for multi-part.
type UserPayload struct {
	Role          string         `json:"role"` // always "user"
	ContentString string         `json:"-"`    // set for simple string content
	ContentBlocks []ContentBlock `json:"-"`    // set for structured content
}

// MarshalJSON encodes UserPayload, emitting content as either a string or
// an array depending on which field is populated.
func (p UserPayload) MarshalJSON() ([]byte, error) {
	type alias struct {
		Role    string `json:"role"`
		Content any    `json:"content"`
	}
	a := alias{Role: p.Role}
	if len(p.ContentBlocks) > 0 {
		a.Content = p.ContentBlocks
	} else {
		a.Content = p.ContentString
	}
	return json.Marshal(a)
}

// UnmarshalJSON decodes UserPayload, accepting content as either a string
// or an array of ContentBlocks.
func (p *UserPayload) UnmarshalJSON(data []byte) error {
	var raw struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.Role = raw.Role
	if len(raw.Content) > 0 && raw.Content[0] == '"' {
		return json.Unmarshal(raw.Content, &p.ContentString)
	}
	return json.Unmarshal(raw.Content, &p.ContentBlocks)
}

// ControlRequest sends a control command to Claude Code (foci-initiated).
type ControlRequest struct {
	Type      string          `json:"type"`       // always "control_request"
	RequestID string          `json:"request_id"` // UUID
	Request   json.RawMessage `json:"request"`    // subtype-specific payload
}

// ControlResponse answers a control request that originated from CC
// (e.g. responding to a permission prompt).
type ControlResponse struct {
	Type     string                 `json:"type"` // always "control_response"
	Response ControlResponsePayload `json:"response"`
}

// ControlResponsePayload is the inner object of a ControlResponse.
type ControlResponsePayload struct {
	Subtype   string `json:"subtype"` // always "success"
	RequestID string `json:"request_id"`
	Response  any    `json:"response"`
}

// ControlErrorResponse refuses a control request that originated from CC. CC
// rejects the pending request with `error` as the message (shape verified in the
// 2.1.289 binary: on response.subtype=="error" it calls reject(Error(response.error))),
// so the caller fails fast instead of waiting on an answer that never comes.
type ControlErrorResponse struct {
	Type     string                    `json:"type"` // always "control_response"
	Response ControlErrorResponseInner `json:"response"`
}

// ControlErrorResponseInner is the inner object of a ControlErrorResponse.
type ControlErrorResponseInner struct {
	Subtype   string `json:"subtype"` // always "error"
	RequestID string `json:"request_id"`
	Error     string `json:"error"`
}

// controlResponseInbound is the envelope for control_response messages
// received FROM CC (responses to our get_context_usage, initialize, etc.).
//
// Verified live (2026-07-15, CC via ccstream harness): on subtype=="error" CC
// puts a human-readable message directly on `error` (a sibling of subtype/
// request_id) — e.g. set_model with an unrecognized model id responds with
// {"subtype":"error","request_id":"...","error":"Model \"x\" is not a
// recognized model id. Run /model to see available models."}. There is no
// nested `response` payload in that case (unlike the success shape used by
// get_context_usage, which nests its payload under `response`).
type controlResponseInbound struct {
	Type     string `json:"type"` // "control_response"
	Response struct {
		Subtype   string          `json:"subtype"` // "success" or "error"
		RequestID string          `json:"request_id"`
		Error     string          `json:"error,omitempty"` // human-readable message when subtype=="error"
		Response  json.RawMessage `json:"response"`        // subtype-specific payload (success only)
	} `json:"response"`
}

// contextUsagePayload is the inner response from a get_context_usage
// control request. We parse the fields foci cares about — CC also
// returns gridRows and other TUI data that we ignore.
type contextUsagePayload struct {
	TotalTokens          int `json:"totalTokens"`
	MaxTokens            int `json:"maxTokens"`
	Percentage           int `json:"percentage"`
	AutoCompactThreshold int `json:"autoCompactThreshold"`
	// AutocompactSource names where maxTokens came from (#3350, CC 2.1.325
	// and 2.1.335): "model-default" or "auto" is the model's own window;
	// "settings" (a /autocompact or settings-file modelSettings value),
	// "experiment" (the 2.1.334 near-400K rollout) and "env"
	// (CLAUDE_CODE_AUTO_COMPACT_WINDOW) can be lower. rawMaxTokens follows
	// maxTokens, so no field carries the model's window once lowered.
	AutocompactSource string                    `json:"autocompactSource"`
	Model             string                    `json:"model"`
	Categories        []contextUsageCategoryRaw `json:"categories"`
}

type contextUsageCategoryRaw struct {
	Name   string `json:"name"`
	Tokens int    `json:"tokens"`
}

// usagePayload is the inner response from a get_usage control request — the
// data behind /usage. CC returns substantially more than this (internal
// limit-kind codenames for unreleased features, credit/spend details) — we
// parse only the fields /mana surfaces; unknown fields are silently dropped
// by encoding/json. See usage_oneshot.go's QueryUsage and delegator.UsageInfo
// (the public result type this maps into).
type usagePayload struct {
	SubscriptionType    string          `json:"subscription_type"`
	RateLimitsAvailable bool            `json:"rate_limits_available"`
	RateLimits          usageRateLimits `json:"rate_limits"`
	Session             usageSession    `json:"session"`
	Behaviors           usageBehaviors  `json:"behaviors"`
}

type usageRateLimits struct {
	FiveHour *usageWindowRaw `json:"five_hour"` // nil: CC sent null
	SevenDay *usageWindowRaw `json:"seven_day"`
}

// usageWindowRaw is one rate-limit window (five_hour == "session", seven_day
// == "week" in /usage's own text rendering). Utilization is CC's own 0-100
// integer percent scale for this endpoint — NOT the 0-1 fraction the passive
// rate_limit_event stream uses (verified against a live get_usage response:
// utilization:94 == "94% used").
type usageWindowRaw struct {
	Utilization int    `json:"utilization"`
	ResetsAt    string `json:"resets_at"` // RFC3339
}

type usageSession struct {
	TotalCostUSD float64 `json:"total_cost_usd"`
}

type usageBehaviors struct {
	Day  usageBehaviorWindow `json:"day"`
	Week usageBehaviorWindow `json:"week"`
}

// usageBehaviorWindow is one window ("day" or "week") of /usage's "what's
// contributing to your limits usage" breakdown.
type usageBehaviorWindow struct {
	RequestCount int                 `json:"request_count"`
	SessionCount int                 `json:"session_count"`
	Behaviors    []usageBehaviorItem `json:"behaviors"`
}

type usageBehaviorItem struct {
	Key   string `json:"key"`
	Pct   int    `json:"pct"`
	Count int    `json:"count"`
}

// ControlCancelRequest cancels a pending CC-originated control request.
type ControlCancelRequest struct {
	Type      string `json:"type"` // always "control_cancel_request"
	RequestID string `json:"request_id"`
}

// KeepAlive prevents idle timeout on the stream.
type KeepAlive struct {
	Type string `json:"type"` // always "keep_alive"
}

// ---------------------------------------------------------------------------
// Control request subtypes (payloads for ControlRequest.Request)
// ---------------------------------------------------------------------------

// InitializeRequest asks CC to (re-)initialize with a system prompt.
type InitializeRequest struct {
	Subtype            string `json:"subtype"` // always "initialize"
	SystemPrompt       string `json:"systemPrompt,omitempty"`
	AppendSystemPrompt string `json:"appendSystemPrompt,omitempty"`
}

// contextUsageSummary is GetContextUsageRequest.Detail for an answer CC gives
// from what it already holds, with estimated token figures. maxTokens, model
// and autocompactSource are the same as in a full answer (#3546, probed on CC
// 2.1.355).
const contextUsageSummary = "summary"

// GetContextUsageRequest asks CC for current context window usage. With no
// Detail, CC counts each category's tokens with about 27
// /v1/messages/count_tokens API calls, which can take many seconds (#3540).
type GetContextUsageRequest struct {
	Subtype string `json:"subtype"`          // always "get_context_usage"
	Detail  string `json:"detail,omitempty"` // contextUsageSummary, or "" for exact categories
}

// GetUsageRequest asks CC for the account's plan/rate-limit usage (the data
// behind /usage). Zero API cost — CC fetches it from its own account-usage
// backend, not the model. See usage_oneshot.go: unlike GetContextUsageRequest
// (sent to a session's live backend), this is only ever sent over a throwaway
// one-shot CC process.
type GetUsageRequest struct {
	Subtype string `json:"subtype"` // always "get_usage"
}

// InterruptRequest asks CC to interrupt the current turn.
type InterruptRequest struct {
	Subtype string `json:"subtype"` // always "interrupt"
}

// StopTaskRequest asks CC to stop one background task (a subagent or a
// run_in_background command) by its task_id, leaving the main turn running.
// CC answers with a task_notification of status "stopped" (#2138).
type StopTaskRequest struct {
	Subtype string `json:"subtype"` // always "stop_task"
	TaskID  string `json:"task_id"`
}

// SetModelRequest asks CC to switch the active model.
type SetModelRequest struct {
	Subtype string `json:"subtype"` // always "set_model"
	Model   string `json:"model"`
}

// SetPermissionModeRequest asks CC to switch the permission mode mid-session.
// Mode is the CC-native value ("default" | "acceptEdits" | "plan" | "auto" |
// "bypassPermissions" | "dontAsk"). Fire-and-forget — CC sends a
// control_response which the reader logs but no one waits on.
type SetPermissionModeRequest struct {
	Subtype string `json:"subtype"` // always "set_permission_mode"
	Mode    string `json:"mode"`
}

// ApplyFlagSettingsRequest merges settings into CC's runtime flag-settings
// layer (e.g. {"effortLevel":"max"}). Fire-and-forget — CC replies with a
// control_response that the reader logs but no one waits on.
type ApplyFlagSettingsRequest struct {
	Subtype  string         `json:"subtype"` // always "apply_flag_settings"
	Settings map[string]any `json:"settings"`
}

// ---------------------------------------------------------------------------
// Permission response payloads (used inside ControlResponse.Response)
// ---------------------------------------------------------------------------

// PermissionAllow is the response payload that grants a tool permission.
type PermissionAllow struct {
	Behavior               string           `json:"behavior"`     // always "allow"
	UpdatedInput           json.RawMessage  `json:"updatedInput"` // {} for no change
	UpdatedPermissions     []PermSuggestion `json:"updatedPermissions,omitempty"`
	ToolUseID              string           `json:"toolUseID,omitempty"`
	DecisionClassification string           `json:"decisionClassification"` // "user_temporary"|"user_permanent"|"user_reject"
}

// PermissionDeny is the response payload that denies a tool permission.
type PermissionDeny struct {
	Behavior               string `json:"behavior"` // always "deny"
	Message                string `json:"message"`
	Interrupt              bool   `json:"interrupt"`
	ToolUseID              string `json:"toolUseID,omitempty"`
	DecisionClassification string `json:"decisionClassification"` // "user_temporary"|"user_permanent"|"user_reject"
}

// ---------------------------------------------------------------------------
// Elicitation (MCP elicitation control request/response)
// ---------------------------------------------------------------------------

// ElicitationRequest is a control_request from CC asking foci to collect
// structured input from the user on behalf of an MCP server. Triggered when
// an MCP tool call declares an elicitation requirement. See Claude Code's
// SDKControlElicitationRequestSchema for the authoritative shape.
type ElicitationRequest struct {
	Type      string                    `json:"type"` // "control_request"
	RequestID string                    `json:"request_id"`
	Request   ElicitationRequestPayload `json:"request"`
}

// ElicitationRequestPayload is the inner request object of an ElicitationRequest.
// Mode distinguishes "form" (collect structured fields from requested_schema)
// from "url" (direct user to an external URL). Empty mode is treated as "form".
type ElicitationRequestPayload struct {
	Subtype         string          `json:"subtype"` // "elicitation"
	McpServerName   string          `json:"mcp_server_name"`
	Message         string          `json:"message"`
	Mode            string          `json:"mode,omitempty"` // "form"|"url"
	URL             string          `json:"url,omitempty"`
	ElicitationID   string          `json:"elicitation_id,omitempty"`
	RequestedSchema json.RawMessage `json:"requested_schema,omitempty"`
}

// ElicitationResponsePayload is the inner payload foci sends inside a
// control_response when the user has answered an elicitation prompt.
// Content is populated only when Action == "accept".
type ElicitationResponsePayload struct {
	Action  string          `json:"action"`            // "accept"|"decline"|"cancel"
	Content json.RawMessage `json:"content,omitempty"` // JSON object, only on accept
}

// ElicitationCompleteMessage is CC's "system / elicitation_complete"
// streamlined message, emitted when an MCP server notifies that a URL-mode
// elicitation was completed externally. Matches an in-flight elicitation by
// elicitation_id and resolves it as accept without user interaction.
type ElicitationCompleteMessage struct {
	Type          string `json:"type"`    // "system"
	Subtype       string `json:"subtype"` // "elicitation_complete"
	McpServerName string `json:"mcp_server_name"`
	ElicitationID string `json:"elicitation_id"`
}

// ---------------------------------------------------------------------------
// Stdout messages (CC → foci)
// ---------------------------------------------------------------------------

// StdoutEnvelope carries just the discriminator fields, used for initial
// deserialization before dispatching to the concrete type.
type StdoutEnvelope struct {
	Type    string `json:"type"`
	Subtype string `json:"subtype,omitempty"`
}

// AssistantMessage is a model response from Claude Code.
type AssistantMessage struct {
	Type            string      `json:"type"` // always "assistant"
	Message         BetaMessage `json:"message"`
	ParentToolUseID *string     `json:"parent_tool_use_id,omitempty"`
	Error           *string     `json:"error,omitempty"` // "rate_limit", assistantErrAuthFailed, etc.
	UUID            string      `json:"uuid,omitempty"`
	SessionID       string      `json:"session_id,omitempty"`
	// LocalCommandOutcome is set on the frame CC streams for a local command's
	// reply (a /compact): kind "failed" when the command failed (#3002, #3211).
	LocalCommandOutcome *LocalCommandOutcome `json:"local_command_outcome,omitempty"`
}

// LocalCommandOutcome is how a local command (a /compact) ended.
type LocalCommandOutcome struct {
	Kind string `json:"kind"` // "failed" on failure
}

// BetaMessage is the Anthropic API message object embedded in an
// AssistantMessage.
type BetaMessage struct {
	ID         string         `json:"id"`
	Role       string         `json:"role"` // "assistant"
	Content    []ContentBlock `json:"content"`
	Model      string         `json:"model"`
	StopReason *string        `json:"stop_reason,omitempty"`
	Usage      TokenUsage     `json:"usage"`
}

// ResultMessage signals turn completion and carries accumulated metrics.
type ResultMessage struct {
	Type              string                `json:"type"`    // always "result"
	Subtype           string                `json:"subtype"` // "success"|"error_during_execution"|"error_max_turns"|"error_max_budget_usd"|"error_max_structured_output_retries"
	IsError           bool                  `json:"is_error"`
	DurationMS        int                   `json:"duration_ms"`
	DurationAPIMS     int                   `json:"duration_api_ms"`
	NumTurns          int                   `json:"num_turns"`
	Result            string                `json:"result"` // final text output
	StopReason        *string               `json:"stop_reason,omitempty"`
	TotalCostUSD      float64               `json:"total_cost_usd"`
	Usage             TokenUsage            `json:"usage"`
	ModelUsage        map[string]ModelUsage `json:"modelUsage,omitempty"`
	Errors            []string              `json:"errors,omitempty"`
	PermissionDenials []json.RawMessage     `json:"permission_denials,omitempty"`
	UUID              string                `json:"uuid,omitempty"`
	SessionID         string                `json:"session_id,omitempty"`
	// CredentialExpiresAt is when a claude.ai sign-in ends (CC 2.1.318+; absent
	// before that, and for other kinds of credential).
	CredentialExpiresAt credentialExpiry `json:"credential_expires_at"`
	// TerminalReason is why CC's run ended: "api_error" when its last model
	// call failed after CC's own retries. APIError then names the failure
	// kind ("connection_failed", "stream_idle_timeout", "computer_slept", ...)
	// and APIErrorStatus the HTTP status, null when no response came (CC
	// 2.1.325, probed live with the API unreachable, #3355).
	TerminalReason string `json:"terminal_reason,omitempty"`
	APIError       string `json:"api_error,omitempty"`
	APIErrorStatus *int   `json:"api_error_status,omitempty"`
}

// InitMessage is the first message CC emits after startup (system/init).
type InitMessage struct {
	Type              string   `json:"type"`    // "system"
	Subtype           string   `json:"subtype"` // "init"
	ClaudeCodeVersion string   `json:"claude_code_version"`
	CWD               string   `json:"cwd"`
	Model             string   `json:"model"`
	PermissionMode    string   `json:"permissionMode"`
	Tools             []string `json:"tools"`
	SessionID         string   `json:"session_id,omitempty"`
	UUID              string   `json:"uuid,omitempty"`
}

// StatusMessage is a system/status heartbeat (e.g. compaction in progress).
type StatusMessage struct {
	Type    string  `json:"type"`             // "system"
	Subtype string  `json:"subtype"`          // "status"
	Status  *string `json:"status,omitempty"` // "compacting" or null
	// CompactResult and CompactError close a compaction CC attempted: the
	// status frame that ends it ("status":null) carries "success" or
	// "failed", and on "failed" CC's reason, e.g. "Error during compaction:
	// API Error: Connection refused ..." (CC 2.1.325, probed live #3281).
	// CC leaves CompactError out when its history is suppressed. A /compact
	// CC refuses before it starts ("No messages to compact") sends neither.
	CompactResult *string `json:"compact_result,omitempty"`
	CompactError  *string `json:"compact_error,omitempty"`
}

// CompactBoundaryMessage marks the boundary of a compaction event.
type CompactBoundaryMessage struct {
	Type            string          `json:"type"`    // "system"
	Subtype         string          `json:"subtype"` // "compact_boundary"
	CompactMetadata CompactMetadata `json:"compact_metadata"`
}

// CompactMetadata carries details about a compaction event.
type CompactMetadata struct {
	Trigger          string            `json:"trigger"`
	PreTokens        int               `json:"pre_tokens"`
	PreservedSegment *PreservedSegment `json:"preserved_segment,omitempty"`
}

// PreservedSegment identifies the message range preserved through compaction.
type PreservedSegment struct {
	HeadUUID   string `json:"head_uuid"`
	AnchorUUID string `json:"anchor_uuid"`
	TailUUID   string `json:"tail_uuid"`
}

// SessionStateMessage signals a change in the agent's operational state.
type SessionStateMessage struct {
	Type    string `json:"type"`    // "system"
	Subtype string `json:"subtype"` // "session_state_changed"
	State   string `json:"state"`   // "idle"|"running"|"requires_action"
}

// APIRetryMessage indicates an API call of the MAIN thread is being retried
// after a failure (a subagent's retries come as ToolProgressMessage.
// SubagentRetry instead, #2260). Attempt is not monotonic: under the retry
// watchdog CC counts 529/429 and other errors separately (live: 1,2,1,2), and
// it can pass MaxRetries.
type APIRetryMessage struct {
	Type         string `json:"type"`    // "system"
	Subtype      string `json:"subtype"` // "api_retry"
	Attempt      int    `json:"attempt"`
	MaxRetries   int    `json:"max_retries"`
	RetryDelayMS int    `json:"retry_delay_ms"`
	ErrorStatus  *int   `json:"error_status"` // nil: no response status (e.g. a dropped connection)
	Error        string `json:"error"`        // overloaded|rate_limit|server_error|authentication_failed|cloud_credential_error|unknown
	// NoResponse is set only on a first-byte timeout; its MaxRetries is then
	// that cause's own cap, not the session budget.
	NoResponse *struct {
		WaitedMS    int `json:"waited_ms"`
		RetryWaitMS int `json:"retry_wait_ms"`
	} `json:"no_response,omitempty"`
}

// ModelRefusalFallbackMessage is CC's "system / model_refusal_fallback"
// event: the primary model ended a turn with stop_reason "refusal" (a
// safeguard flag) and CC retried once on a fallback model, silently. Field
// names here are SNAKE_CASE and deliberately differ from the CAMELCASE shape
// CC writes into its own on-disk transcript (~/.claude/projects/.../*.jsonl)
// for the same event — the two are related but NOT the same struct. Confirmed
// 2026-09-23 by decompiling the shipped CLI binary (strings on
// ~/.local/share/claude/versions/<ver>, minified source): the stream-json
// emitter does `original_model: oe.originalModel, fallback_model:
// oe.fallbackModel, ...` — an explicit rename on the way to stdout, not a
// pass-through. Do not copy the transcript's field names here without
// re-checking against a live/decompiled wire capture (#1968).
type ModelRefusalFallbackMessage struct {
	Type      string `json:"type"`            // "system"
	Subtype   string `json:"subtype"`         // "model_refusal_fallback"
	Trigger   string `json:"trigger"`         // "refusal"
	Direction string `json:"direction"`       // "retry" is the only value CC still emits ("revert"/"sticky" are retained in its enum for SDK-consumer compat only)
	Scope     string `json:"scope,omitempty"` // "session" (main thread fell back, sticky for the session) | "local" (a subagent/side-question/background fork fell back; session model unchanged). Absent on older CLIs — treat as "session".
	// OriginalModel/FallbackModel name the model that refused and the model
	// CC switched to — the two facts this WARN exists to surface (#1968).
	OriginalModel          string   `json:"original_model"`
	FallbackModel          string   `json:"fallback_model"`
	RequestID              *string  `json:"request_id"`
	APIRefusalCategory     *string  `json:"api_refusal_category,omitempty"`    // e.g. "cyber", "bio"; open string, new categories can ship ahead of any schema update
	APIRefusalExplanation  *string  `json:"api_refusal_explanation,omitempty"` // unstable human prose from the API — display only, never parse
	RetractedMessageUUIDs  []string `json:"retracted_message_uuids,omitempty"`
	RefusedUserMessageUUID *string  `json:"refused_user_message_uuid,omitempty"`
	// Content is the human-readable notice CC itself generated — it is the
	// ONLY place that states which model refused and which it switched to in
	// prose, per Dick's 2026-09-23 ruling on #1968. Logged verbatim.
	Content   string `json:"content"`
	UUID      string `json:"uuid"`
	SessionID string `json:"session_id"`
}

// PermissionRequest is a control_request from CC asking foci to approve a
// tool invocation.
type PermissionRequest struct {
	Type      string                   `json:"type"` // "control_request"
	RequestID string                   `json:"request_id"`
	Request   PermissionRequestPayload `json:"request"`
}

// PermissionRequestPayload is the inner request object of a PermissionRequest.
type PermissionRequestPayload struct {
	Subtype               string           `json:"subtype"` // "can_use_tool"
	ToolName              string           `json:"tool_name"`
	Input                 json.RawMessage  `json:"input"`
	ToolUseID             string           `json:"tool_use_id"`
	PermissionSuggestions []PermSuggestion `json:"permission_suggestions,omitempty"`
	DecisionReason        string           `json:"decision_reason,omitempty"`
	AgentID               *string          `json:"agent_id,omitempty"`
	Title                 string           `json:"title,omitempty"`
	DisplayName           string           `json:"display_name,omitempty"`
	Description           string           `json:"description,omitempty"`
}

// ToolProgressMessage is a heartbeat emitted during long-running tool
// execution. For an Agent tool it also carries a subagent's API retries
// (#2260, CC 2.1.306): SubagentRetry set while the subagent waits to retry,
// then one frame without it once the subagent's next good message arrives.
// ParentToolUseID is then the Agent tool_use id, foci's subagent group key.
type ToolProgressMessage struct {
	Type               string         `json:"type"` // "tool_progress"
	ToolUseID          string         `json:"tool_use_id"`
	ToolName           string         `json:"tool_name"`
	ParentToolUseID    *string        `json:"parent_tool_use_id,omitempty"`
	ElapsedTimeSeconds int            `json:"elapsed_time_seconds"`
	SubagentType       string         `json:"subagent_type,omitempty"`
	SubagentRetry      *SubagentRetry `json:"subagent_retry,omitempty"`
}

// SubagentRetry is a subagent's API retry, as tool_progress carries it. Note
// the category field is "error_category" here, "error" on api_retry.
type SubagentRetry struct {
	AgentID       string `json:"agent_id"` // = task_started's task_id
	Attempt       int    `json:"attempt"`
	MaxRetries    int    `json:"max_retries"`
	RetryDelayMS  int    `json:"retry_delay_ms"`
	ErrorStatus   *int   `json:"error_status"`
	ErrorCategory string `json:"error_category"`
}

// TaskEvent tracks agent/background task lifecycle (system/task_*).
type TaskEvent struct {
	Type        string `json:"type"`    // "system"
	Subtype     string `json:"subtype"` // "task_started"|"task_progress"|"task_notification"
	TaskID      string `json:"task_id,omitempty"`
	ToolUseID   string `json:"tool_use_id,omitempty"` // Agent tool_use id (the run's group key); paired with TaskID on task_started
	Description string `json:"description,omitempty"`
	Status      string `json:"status,omitempty"`
	Summary     string `json:"summary,omitempty"`
	// TaskType names what KIND of task this is: "local_agent" for an Agent
	// subagent, "local_bash" for a run_in_background Bash command, and others
	// (workflows, teammates, remote agents). task_started fires for all of them,
	// so this is the only field that says whether a subagent transcript exists
	// (#1935). Captured live from CC 2.1.280; empty on CCs that predate it.
	TaskType string `json:"task_type,omitempty"`
}

// isTerminalTaskStatus reports whether a task_notification status ends the
// task. CC sends "completed", "failed" (a background Bash exiting non-zero) and
// "stopped" (TaskStop, or killed) — all verified live on CC 2.1.280 (#2022).
// Handling only "completed" left a failed or stopped task in the tracker and its
// chit running. Anything other than an explicitly live status counts as the end,
// so a status CC adds later cannot strand a task the same way; an empty status
// names nothing and is not treated as an end.
func isTerminalTaskStatus(status string) bool {
	switch status {
	case "", "running", "pending":
		return false
	}
	return true
}

// taskTypeBash is TaskEvent.TaskType for a run_in_background Bash command,
// which has no subagent transcript, so the subagent tail skips it (#1935).
const taskTypeBash = "local_bash"

// taskTypeWorkflow is a Workflow run: its agents' transcripts are under
// subagents/workflows/<run id>/, and workflow_tail.go reads them (#2130).
const taskTypeWorkflow = "local_workflow"

// PromptSuggestionMessage is CC's prediction of the user's next prompt, sent
// after a result when CC was launched with --prompt-suggestions (#2916).
type PromptSuggestionMessage struct {
	Type       string `json:"type"` // "prompt_suggestion"
	Suggestion string `json:"suggestion"`
}

// RateLimitEvent carries rate limit utilization from the Anthropic API,
// emitted by CC on status transitions (allowed → allowed_warning → rejected).
type RateLimitEvent struct {
	Type          string        `json:"type"` // "rate_limit_event"
	RateLimitInfo RateLimitInfo `json:"rate_limit_info"`
	// Raw is the event's line as received, for the usage store (#3103).
	Raw json.RawMessage `json:"-"`
}

// RateLimitInfo holds the fields from CC's rate_limit_event.rate_limit_info.
// Utilization (0–1) is only populated on allowed_warning/rejected; nil on allowed.
type RateLimitInfo struct {
	Status             string   `json:"status"`                  // "allowed"|"allowed_warning"|"rejected"
	ResetsAt           *float64 `json:"resetsAt,omitempty"`      // unix epoch seconds
	RateLimitType      string   `json:"rateLimitType,omitempty"` // "five_hour"|"seven_day"|...
	Utilization        *float64 `json:"utilization,omitempty"`   // 0–1 fraction; nil on "allowed"
	OverageStatus      string   `json:"overageStatus,omitempty"`
	OverageResetsAt    *float64 `json:"overageResetsAt,omitempty"`
	IsUsingOverage     *bool    `json:"isUsingOverage,omitempty"`
	SurpassedThreshold *float64 `json:"surpassedThreshold,omitempty"`
}

// StreamEvent wraps a raw Anthropic streaming event, emitted when CC is
// started with --include-partial-messages.
type StreamEvent struct {
	Type            string          `json:"type"` // "stream_event"
	Event           json.RawMessage `json:"event"`
	ParentToolUseID *string         `json:"parent_tool_use_id,omitempty"`
}

// ---------------------------------------------------------------------------
// Helper constructors
// ---------------------------------------------------------------------------

// NewUserMessage creates a simple text UserMessage (top-level, no parent).
func NewUserMessage(content string) *UserMessage {
	return &UserMessage{
		Type: "user",
		Message: UserPayload{
			Role:          "user",
			ContentString: content,
		},
	}
}

// NewUserMessagePriority creates a simple text UserMessage with an explicit
// queue priority ("now" / "next" / "later" — see the Priority field docs on
// UserMessage). Used by SourceSteer dispatch. Empty priority produces an
// unset field — CC defaults to "next" when the field is omitted.
func NewUserMessagePriority(content, priority string) *UserMessage {
	m := NewUserMessage(content)
	m.Priority = priority
	return m
}

// NewUserMessageBlocks creates a UserMessage with structured content blocks.
func NewUserMessageBlocks(blocks []ContentBlock) *UserMessage {
	return &UserMessage{
		Type: "user",
		Message: UserPayload{
			Role:          "user",
			ContentBlocks: blocks,
		},
	}
}

// NewControlErrorResponse builds an error ControlErrorResponse for reqID.
func NewControlErrorResponse(reqID, msg string) *ControlErrorResponse {
	return &ControlErrorResponse{
		Type: "control_response",
		Response: ControlErrorResponseInner{
			Subtype:   "error",
			RequestID: reqID,
			Error:     msg,
		},
	}
}

// NewControlResponse creates a ControlResponse for the given request ID.
func NewControlResponse(reqID string, response any) *ControlResponse {
	return &ControlResponse{
		Type: "control_response",
		Response: ControlResponsePayload{
			Subtype:   "success",
			RequestID: reqID,
			Response:  response,
		},
	}
}
