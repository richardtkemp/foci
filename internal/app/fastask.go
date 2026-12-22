package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"foci/internal/modelinfo"
	"foci/internal/provider"
)

// FastCallReport describes one successful fast-model call: the model that
// served it, the [endpoints] entry it went to, its token counts, duration and
// cost (CostUSD; 0 when the model has no price on the endpoint).
type FastCallReport struct {
	Model        string
	Endpoint     string
	InputTokens  int
	OutputTokens int
	Duration     time.Duration
	CostUSD      float64
	JSON         bool // the call was sent in its JSON form (FastAsk.JSON)
}

// FastAsk is one free-form call to the fast-summary model (pin_summary_model
// on pin_summary_endpoint) for a server feature that is not an app task: the
// JIT memory query writer and judge (#3175). Model, when set, replaces
// pin_summary_model for this call; the endpoint and provider order stay the
// pin_summary_* ones.
type FastAsk struct {
	What      string // names the call in the log and the load figures
	Model     string // "" = pin_summary_model
	System    string
	User      string
	MaxTokens int
	MaxInput  int           // runes of User sent at most (0 = 8000)
	Timeout   time.Duration // 0 = 15 s
	Session   string        // the session the call is booked on
	AgentID   string
	// Reasoning, when set, is the call's reasoning effort (#3304): one of
	// off, none, minimal, low, medium, high, xhigh, max. On OpenRouter it
	// is sent as reasoning.effort (off: reasoning.enabled false); on
	// another endpoint as reasoning_effort (off: none). "" = the
	// fast-summary default (reasoning_effort none).
	Reasoning string
	// Provider, when set, replaces pin_summary_provider for this call: a
	// comma-separated OpenRouter provider order, or any.
	Provider string
	// NoFallbacks pins the call to the provider order (allow_fallbacks
	// false). Only sent with a provider order, on OpenRouter.
	NoFallbacks bool
	// JSON, when set, is the call's structured-output form (#3459): on an
	// endpoint other than OpenRouter (a local model) it replaces System and
	// User, and its schema is sent as response_format. OpenRouter gets the
	// text form: schema support varies with the provider that serves a call.
	JSON FastAskJSON
}

// FastAskJSON is a FastAsk that asks for a JSON object: its own prompts,
// which state the JSON answer format, and the JSON schema of the answer. The
// zero value = the call has no JSON form.
type FastAskJSON struct {
	System string
	User   string
	Schema string
}

// fastAskDefaultMaxInput and fastAskDefaultTimeout are FastAsk's defaults.
const (
	fastAskDefaultMaxInput = 8000
	fastAskDefaultTimeout  = 15 * time.Second
)

// AskFastModel makes the call a describes and returns the model's answer as
// written (trimmed, line breaks kept). It fails when the app provider is not
// running (the fast-summary client lives in its hub), when the fast-summary
// model is off or cannot be called, or when the call fails. It never retries.
func AskFastModel(ctx context.Context, a FastAsk) (string, FastCallReport, error) {
	activeMu.RLock()
	h := activeHub
	activeMu.RUnlock()
	if h == nil || h.pinSum == nil {
		return "", FastCallReport{}, fmt.Errorf("the fast summary model is not available (the app provider is not running)")
	}
	var rep FastCallReport
	answer, err := h.pinSum.ask(ctx, a.summaryAsk(&rep), a.User, a.Session, a.AgentID)
	if err != nil {
		return "", FastCallReport{}, err
	}
	if answer == "" {
		return "", FastCallReport{}, fmt.Errorf("the fast summary model is off (pin_summary_model = off)")
	}
	usage := provider.Usage{InputTokens: rep.InputTokens, OutputTokens: rep.OutputTokens}
	rep.CostUSD, _ = modelinfo.CostOnEndpoint(rep.Endpoint, rep.Model, time.Now(), usage.Tokens())
	return answer, rep, nil
}

// FastModelReady reports whether AskFastModel can call a model now: the app
// provider is running and the fast-summary target (pin_summary_model, unset
// = the [groups] fast model, #3437) resolves and is not off. reason says why
// not when ready is false. foci's background jobs that default to the fast
// model (#3440) take their old default when it is not ready.
func FastModelReady() (ready bool, reason string) {
	activeMu.RLock()
	h := activeHub
	activeMu.RUnlock()
	if h == nil || h.pinSum == nil {
		return false, "the app provider is not running"
	}
	t := h.pinSum.target(useShared)
	switch {
	case t.problem != "":
		return false, t.problem
	case t.off():
		return false, "the fast summary model is off"
	}
	return true, ""
}

// summaryAsk is the fast-summary call a describes, its report written to rep.
func (a FastAsk) summaryAsk(rep *FastCallReport) summaryAsk {
	maxInput := a.MaxInput
	if maxInput <= 0 {
		maxInput = fastAskDefaultMaxInput
	}
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = fastAskDefaultTimeout
	}
	return summaryAsk{what: a.What, use: useShared, system: a.System, maxInputRunes: maxInput,
		maxTokens: a.MaxTokens, timeout: timeout, raw: true, model: a.Model, report: rep,
		reasoning: strings.ToLower(strings.TrimSpace(a.Reasoning)), provider: strings.TrimSpace(a.Provider), noFallbacks: a.NoFallbacks, json: a.JSON}
}
