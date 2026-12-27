package main

// Live voice calls (#3465): the gateway half. internal/livecall runs a call
// and internal/app serves its socket; this file gives a call what only the
// gateway has: the realtime service's key, the agent's character files and
// voice instructions, the agent's own foci tools, its shell rules, handoff
// turns in the call's chat, JIT memory, and the cost ledger.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/delegator/accounting"
	"foci/internal/jitmemory"
	"foci/internal/livecall"
	"foci/internal/log"
	"foci/internal/modelinfo"
	"foci/internal/tools"
	"foci/shared/prompts"
)

var liveCallLog = log.NewComponentLogger("livecall")

// liveCallProvider is the realtime ledger provider: Fish Audio.
const liveCallProvider = "fish"

// newLiveCallHost builds ag's live voice calls. Every call reads the live
// [voice_call] config and the key when it starts, so an edit or a key
// rotation applies from the next call.
func newLiveCallHost(ag *agent.Agent, p setupParams, promptSearchDirs []string) *livecall.Host {
	agentID := p.acfg.ID
	settings := func() config.ResolvedVoiceCall { return p.resolvedLive.Load().VoiceCall }
	key := func(vc config.ResolvedVoiceCall) string {
		return resolveVoiceAPIKey(p.store, vc.Secret, vc.Endpoint)
	}
	return &livecall.Host{
		Available: func() bool { return key(settings()) != "" },
		Prepare: func(req livecall.Request) (livecall.Setup, error) {
			vc := settings()
			apiKey := key(vc)
			if apiKey == "" {
				return livecall.Setup{}, errors.New("no realtime API key")
			}
			redact := func(s string) string {
				if ag.Redact != nil {
					return ag.Redact(s)
				}
				return s
			}
			dialer := livecall.Dialer{Endpoint: vc.Endpoint, Model: vc.Model, APIKey: apiKey}
			setup := livecall.Setup{
				Dial: func(ctx context.Context, sess livecall.SessionConfig) (livecall.Realtime, error) {
					rt, err := dialer.Dial(ctx, sess)
					if err != nil {
						return nil, err
					}
					return redactingRealtime{Realtime: rt, redact: redact}, nil
				},
				Instructions: redact(liveCallInstructions(ag, vc, promptSearchDirs)),
				Voice:        vc.Voice,
				Tuning: livecall.Tuning{
					Eagerness: vc.Eagerness, Thinking: vc.Thinking,
					Language: vc.Language, TranscriptionLanguage: vc.TranscriptionLanguage,
					AudioLeadMs: vc.AudioLeadMs, NoBackchannel: vc.NoBackchannel,
				},
				InputRate:      req.InputRate,
				OutputRate:     livecall.OutputRate,
				Tools:          liveCallTools(ag, req.SessionKey),
				Shell:          liveCallShell(ag, req.SessionKey, vc),
				ShellWait:      vc.ShellWait,
				Handoff:        liveCallHandoff(ag, p, agentID, req.SessionKey),
				JIT:            liveCallJIT(ag, req.SessionKey, vc),
				Transcript:     req.Transcript,
				ToolEvent:      req.ToolEvent,
				Redact:         redact,
				SilenceTimeout: vc.SilenceTimeout,
				MaxToolCalls:   vc.MaxToolCalls,
				MaxResultChars: vc.MaxResultChars,
				AnnounceRetry:  livecall.AnnounceRetry,
				TranscriptHold: vc.TranscriptHold,
				Finished: func(sum livecall.Summary) {
					bookLiveCall(agentID, req.SessionKey, req.CallID, vc.Model, sum)
					recordLiveCall(ag, p, agentID, req.SessionKey, sum)
				},
			}
			if vc.ContextMessages > 0 && req.Recent != nil {
				setup.Context = req.Recent(vc.ContextMessages)
			}
			return setup, nil
		},
	}
}

// liveCallInstructions is the voice model's system prompt: every character
// file of the agent (#3465 Q3), then the voice instructions.
func liveCallInstructions(ag *agent.Agent, vc config.ResolvedVoiceCall, promptSearchDirs []string) string {
	var parts []string
	if ag.Bootstrap != nil {
		if c := ag.Bootstrap.CharacterText(); c != "" {
			parts = append(parts, c)
		}
	}
	if v := prompts.ResolveVoiceCall(vc.Instructions, promptSearchDirs...); v != "" {
		parts = append(parts, v)
	}
	return strings.Join(parts, "\n\n")
}

// agentToolRegistry is the agent's foci tool registry: a delegated agent's
// exec registry (its foci_* shell functions), else the API agent's own.
func agentToolRegistry(ag *agent.Agent) *tools.Registry {
	if ag.DelegatedManager != nil {
		reg, _ := ag.DelegatedManager.StartOpts.ExecRegistry.(*tools.Registry)
		return reg
	}
	return ag.Tools
}

// liveCallTools maps the call's host tools onto the agent's foci tools, run
// as the call's chat session.
func liveCallTools(ag *agent.Agent, sessionKey string) map[string]livecall.ToolFunc {
	reg := agentToolRegistry(ag)
	if reg == nil {
		return nil
	}
	out := map[string]livecall.ToolFunc{}
	for _, name := range livecall.HostTools {
		t := reg.Get(name)
		if t == nil {
			continue
		}
		out[name] = func(ctx context.Context, args json.RawMessage) (string, error) {
			res, err := t.Call(tools.WithSessionKey(ctx, sessionKey), args)
			if err != nil {
				return "", err
			}
			return res.Text, nil
		}
	}
	return out
}

// liveCallShell runs the voice model's shell commands through the agent's
// shell-job rules (#3286): allowed only by an auto-approve rule, never put to
// the user (#3465 R4: voice cannot answer an approval). nil for an agent with
// no shell-job runner (an API agent).
func liveCallShell(ag *agent.Agent, sessionKey string, vc config.ResolvedVoiceCall) *livecall.ShellRunner {
	jobs := ag.ShellJobs
	if jobs == nil || jobs.Check == nil || jobs.Run == nil {
		return nil
	}
	return &livecall.ShellRunner{
		Check: func(command string) (bool, string) {
			c := jobs.Check(sessionKey, command)
			if c.Verdict == tools.ShellJobAllow {
				return true, ""
			}
			return false, c.Reason
		},
		Run: func(ctx context.Context, command string) string {
			res := jobs.Run(ctx, command, vc.ShellTimeout)
			out := res.ForAgent
			if out == "" {
				out = res.Output
			}
			return strings.TrimSpace(res.Status() + "\n" + out)
		},
	}
}

// liveCallHandoff runs a handoff as an injected turn in the call's chat
// (#3465 Q1): rendered there like any turn, queued behind the chat's other
// turns, its reply handed back to the call.
func liveCallHandoff(ag *agent.Agent, p setupParams, agentID, sessionKey string) livecall.HandoffFunc {
	return func(prompt string, done func(string, error)) error {
		deliverToSessionChatCapture(ag, p.ctx, agent.TriggerVoiceCall, p.connMgr, agentID, sessionKey, prompt, done)
		return nil
	}
}

// liveCallJIT runs JIT memory on the call's lines in its chat session (nil
// when the agent has no JIT engine or [voice_call] jit is false; CallJIT
// itself checks the live [jit_memory] switch).
func liveCallJIT(ag *agent.Agent, sessionKey string, vc config.ResolvedVoiceCall) livecall.JITFunc {
	if ag.JIT == nil || !vc.JIT {
		return nil
	}
	return func(_ context.Context, l livecall.Line) string {
		role := jitmemory.RoleUser
		if l.Role == livecall.RoleAssistant {
			role = jitmemory.RoleAgent
		}
		return ag.CallJIT(sessionKey, role, l.Text)
	}
}

// bookLiveCall books a call in the cost ledger (#3465 R10): the seconds its
// realtime session was open, rounded up once as the service bills them, on
// a turn of its own in the call's chat session. Token counts are kept in the
// detail only: the service bills per second.
func bookLiveCall(agentID, sessionKey, callID, model string, sum livecall.Summary) {
	if sum.Connected.IsZero() {
		return // never connected: not billed
	}
	dur := sum.Ended.Sub(sum.Connected)
	seconds := int(math.Ceil(dur.Seconds()))
	turn := accounting.OwnTurn(accounting.MintTurnID(sessionKey, accounting.KindCall, sum.Connected),
		sessionKey, agentID, accounting.SourceUser, sum.Connected, sum.Ended)
	call := accounting.APIResponse{
		ID: "livecall-" + callID, Kind: accounting.KindCall, Provider: liveCallProvider, Model: model,
		Session: sessionKey, AgentID: agentID, TurnID: turn.TurnID,
		Start: sum.Connected, Duration: dur, StopReason: sum.Reason,
		Tokens: modelinfo.Tokens{modelinfo.ClassSessionSecond: seconds},
	}.Call()
	call.Detail["call_id"] = callID
	call.Detail["input_tokens"] = sum.Usage.InputTokens
	call.Detail["output_tokens"] = sum.Usage.OutputTokens
	if err := accounting.Record(turn, call); err != nil {
		liveCallLog.Warnf("call %s: book cost: %v", callID, err)
	}
}

// recordLiveCall gives the chat's agent the part of an ended call no handoff
// carried, so a text follow-up in the chat knows what was said (#3465: the
// user reads the transcript and follows up in text). Nothing needs an answer
// unless something was left undone for the agent.
func recordLiveCall(ag *agent.Agent, p setupParams, agentID, sessionKey string, sum livecall.Summary) {
	if len(sum.Unsent) == 0 {
		return
	}
	msg := fmt.Sprintf("[Live voice call ended: %s] The record of the call since your last turn, for your context. "+
		"Nothing needs an answer unless the user left something for you to do; otherwise reply %s.\n\n%s",
		sum.Reason, agent.NoResponseSentinel, livecall.FormatLines(sum.Unsent))
	deliverToSessionChat(ag, p.ctx, agent.TriggerVoiceCall, p.connMgr, agentID, sessionKey, msg, nil, "")
}

// redactingRealtime redacts the agent's secrets from every text foci adds to
// the realtime conversation: tool results, handoff replies and notes go to a
// third-party service.
type redactingRealtime struct {
	livecall.Realtime
	redact func(string) string
}

func (r redactingRealtime) AddMessage(role, text string) error {
	return r.Realtime.AddMessage(role, r.redact(text))
}

func (r redactingRealtime) AddToolOutput(callID, output string) error {
	return r.Realtime.AddToolOutput(callID, r.redact(output))
}
