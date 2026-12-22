package app

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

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
// on pin_summary_endpoint) for a server feature that is not an app task:
// foci's background jobs (#3440). With Memory set it is a JIT memory call,
// the query writer's or the judge's (#3175), which goes to the [groups] fast
// model whatever the pin_summary_* keys say (#3452).
type FastAsk struct {
	What string // names the call in the log and the load figures
	// Memory: a JIT memory call. Model is its own model (query_model,
	// judge_model), "" = the fast group's; without Memory, Model is unused.
	// Where each goes: resolveMemoryTarget.
	Memory    bool
	Model     string
	System    string
	User      string
	MaxTokens int
	MaxInput  int // runes of User sent at most (0 = 8000)
	// WholeInput sends User (or JSON.User) uncut, whatever its length:
	// MaxInput is not applied (#3512).
	WholeInput bool
	Timeout    time.Duration // 0 = 15 s
	Session    string        // the session the call is booked on
	AgentID    string
	// Reasoning, when set, is the call's reasoning effort (#3304): one of
	// off, none, minimal, low, medium, high, xhigh, max. On OpenRouter it
	// is sent as reasoning.effort (off: reasoning.enabled false); on
	// another endpoint as reasoning_effort (off: none). "" = the
	// fast-summary default (reasoning_effort none).
	Reasoning string
	// Provider, when set, replaces the target's provider order: a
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
		if a.Memory {
			return "", FastCallReport{}, fmt.Errorf("the model is off")
		}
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

// MemoryModelReady reports whether a JIT memory call for model (judge_model;
// "" = the fast group's model) can be made now: the app provider is running,
// the model resolves, its endpoint is known and speaks the OpenAI format, and
// its key is set. [jit_memory] cheap_judge_first = auto is exactly this
// (#3452).
func MemoryModelReady(model string) bool {
	activeMu.RLock()
	h := activeHub
	activeMu.RUnlock()
	if h == nil || h.pinSum == nil {
		return false
	}
	return h.pinSum.unusable(h.pinSum.memoryTarget(model)) == ""
}

// summaryAsk is the fast-summary call a describes, its report written to rep.
func (a FastAsk) summaryAsk(rep *FastCallReport) summaryAsk {
	maxInput := a.MaxInput
	if maxInput <= 0 {
		maxInput = fastAskDefaultMaxInput
	}
	if a.WholeInput {
		maxInput = max(utf8.RuneCountInString(a.User), utf8.RuneCountInString(a.JSON.User))
	}
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = fastAskDefaultTimeout
	}
	use := useShared
	if a.Memory {
		use = useMemory
	}
	return summaryAsk{what: a.What, use: use, system: a.System, maxInputRunes: maxInput,
		maxTokens: a.MaxTokens, timeout: timeout, raw: true, model: a.Model, report: rep,
		reasoning: strings.ToLower(strings.TrimSpace(a.Reasoning)), provider: strings.TrimSpace(a.Provider), noFallbacks: a.NoFallbacks, json: a.JSON}
}
