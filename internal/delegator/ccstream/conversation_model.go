// conversation_model.go — delegator.ConversationModeler for ccstream, and the
// move off a remembered model that no longer exists (#3508).
//
// Claude Code's model names are aliases its release resolves: "opus" was
// claude-opus-5-5 up to CC 2.1.353 and claude-opus-5-6 from 2.1.354. foci
// therefore launches a resumed conversation on the exact model it last ran on
// and asks here what a name means now when it moves one.

package ccstream

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"foci/internal/modelinfo"
)

// modelResolveTimeout bounds ResolveModelName, process spawn included.
// Measured on CC 2.1.354 (2026-12-22): 0.9-1.2 s.
const modelResolveTimeout = 20 * time.Second

// modelFallbackTimeout bounds the set_model of leaveGoneModel. CC can hold its
// reply for up to 15 s (see setModelControlTimeout in internal/agent).
const modelFallbackTimeout = 30 * time.Second

// errModelNotFound is the assistant frame's error on a call refused because
// the model does not exist or the account has no access to it (HTTP 404
// not_found_error; read from a live CC 2.1.354). CC launches on such a model
// without complaint: the first call is what fails.
const errModelNotFound = "model_not_found"

// longContextSuffix selects a model's 1M window in a CC model name
// ("opus[1m]"). CC leaves it out of the model ids its messages carry.
const longContextSuffix = "[1m]"

// modelGoneRetryText starts the ask that answers a message the gone model
// could not. The message itself is already in CC's transcript.
const modelGoneRetryText = "[system: the last request failed because the model this conversation ran on is no longer available. The conversation now runs on another model. Go on with that request now, from where it stopped, and do not mention this message.]"

// learnModelLocked records the model CC's process just named. Caller holds
// b.mu.
func (b *Backend) learnModelLocked(model string) {
	b.lastModel = model
	if b.ownModel == "" {
		b.ownModel = model
	}
}

// OwnModel implements delegator.ConversationModeler.
func (b *Backend) OwnModel() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ownModel == syntheticModel {
		return ""
	}
	return prefixedModel(b.ownModel)
}

// setModelReply is the resolved model a set_model success names ("" from a CC
// that does not say; seen on 2.1.354).
func setModelReply(raw json.RawMessage) string {
	var p struct {
		Model string `json:"model"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &p) != nil {
		return ""
	}
	return p.Model
}

// bareModelName reduces a model name or id to what CC compares: no provider
// prefix, no long-context suffix, lower case.
func bareModelName(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(modelinfo.StripPrefix(name))), longContextSuffix)
}

// launchModelArg is the --model value for model. CC's --model expects a bare
// name ("claude-sonnet-5"), not the provider-qualified form
// ("claude/claude-sonnet-5") foci tracks: with that, CC does not recognise the
// model and exits non-zero. A remembered exact model (name is the name it was
// remembered for) keeps the long-context suffix its name asks for.
func launchModelArg(model, name string) string {
	model = modelinfo.StripPrefix(model)
	if strings.HasSuffix(strings.ToLower(name), longContextSuffix) && !strings.HasSuffix(strings.ToLower(model), longContextSuffix) {
		model += longContextSuffix
	}
	return model
}

// ModelNameCovers implements delegator.ConversationModeler: an exact id covers
// itself (with or without its release date), a family alias ("opus") every
// model of the family, and "default" and "best" any model.
func (b *Backend) ModelNameCovers(name, model string) bool {
	n, m := bareModelName(name), bareModelName(model)
	switch {
	case n == "" || m == "" || m == syntheticModel:
		return false
	case n == "default" || n == "best":
		return true
	case strings.Contains(n, "-"):
		return modelinfo.Normalize(n) == modelinfo.Normalize(m)
	default:
		return slices.Contains(strings.Split(m, "-"), n)
	}
}

// ResolveModelName implements delegator.ConversationModeler. Only the
// installed binary knows what its aliases mean, and a running process may be
// an older release, so it asks a throwaway process launched on name
// (oneshotQuery): get_context_usage names the resolved model, with no model
// call.
func (b *Backend) ResolveModelName(ctx context.Context, name string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, modelResolveTimeout)
	defer cancel()
	raw, err := oneshotQuery(ctx, "model", b.resolveBinary(), buildEnv(b.launchEnv(), nil),
		[]string{"--model", launchModelArg(name, "")}, "get_context_usage", &GetContextUsageRequest{Subtype: "get_context_usage", Detail: contextUsageSummary})
	if err != nil {
		return "", err
	}
	var p contextUsagePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return "", fmt.Errorf("ccstream: resolve model %q: unmarshal get_context_usage: %w", name, err)
	}
	if p.Model == "" || p.Model == syntheticModel {
		return "", fmt.Errorf("ccstream: resolve model %q: CC named no model", name)
	}
	return prefixedModel(p.Model), nil
}

// noteModelGone marks the running ask as failed because the remembered model
// the process was launched on is gone. leaveGoneModel acts on it at idle.
func (b *Backend) noteModelGone(msg *AssistantMessage) {
	if msg.Error == nil || *msg.Error != errModelNotFound {
		return
	}
	b.mu.Lock()
	remembered := b.modelFallback != ""
	b.mu.Unlock()
	if !remembered {
		return // the model the user or the config names: their error to see
	}
	b.turnMu.Lock()
	b.modelGone = true
	b.turnMu.Unlock()
}

// leaveGoneModel runs at idle. When the model the process was launched on
// turned out to be gone, it moves the process to the name that model was
// remembered for and, inside an open foci turn, has CC answer the message
// that failed: the turn stays open for that answer, as for a pre-answer
// re-dispatch, and true is returned. The process and its history stay.
func (b *Backend) leaveGoneModel() bool {
	b.turnMu.Lock()
	gone, open := b.modelGone, b.turnActive
	b.modelGone = false
	if gone && open {
		b.redispatchInFlight = true
	}
	b.turnMu.Unlock()
	if !gone {
		return false
	}
	// Off the reader goroutine, which has to read CC's set_model reply.
	go b.moveOffGoneModel(open)
	return open
}

func (b *Backend) moveOffGoneModel(turnOpen bool) {
	b.mu.Lock()
	name := b.modelFallback
	was := b.ownModel
	b.mu.Unlock()
	// fail ends the open turn with CC's own error, the stashed result, as its
	// notice.
	fail := func(what string, err error) {
		b.logger().Errorf("model %s is gone and %s failed: %v", was, what, err)
		if turnOpen {
			b.turnMu.Lock()
			b.redispatchInFlight = false
			b.turnMu.Unlock()
			b.completeTurn("model-gone")
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), modelFallbackTimeout)
	defer cancel()
	if err := b.sendSetModel(ctx, launchModelArg(name, "")); err != nil {
		fail("the move to "+name, err)
		return
	}
	b.logger().Warnf("model %s is no longer available: this session moved to %s, with its history", was, name)
	if b.onModelFallback != nil {
		b.onModelFallback(b.startOpts.SessionKey, fmt.Sprintf("Model change: %s is no longer available, so this session now runs on %s.", was, name))
	}
	if !turnOpen {
		return
	}
	// The failed ask's error is superseded by the answer to come.
	b.turnMu.Lock()
	b.turnText.Reset()
	b.turnNotice.Reset()
	b.turnMu.Unlock()
	if err := b.sendFold(trackedInput{text: modelGoneRetryText, source: "model-gone"}, ""); err != nil {
		fail("the retry of its last request", err)
	}
}
