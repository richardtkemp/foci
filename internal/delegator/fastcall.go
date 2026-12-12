package delegator

import (
	"context"
	"time"
)

// FastCall is one of foci's own background jobs (foci_summary, the /prompts
// diff summary, nudge extraction) answered directly by foci's fast model, not
// by a batch on the agent's backend (#3440, Dick 2026-12-12: "all
// internal-use model overrides like pin summariser, judge etc to default to
// the fast model when not set"). The fast model is the fast-summary target:
// [platforms.app] pin_summary_model, which unset is the [groups] fast model.
// A Claude Code backend cannot run that model itself, so the job leaves the
// backend.
type FastCall struct {
	What      string        // names the call in the log and the load figures
	System    string        // the system prompt
	User      string        // the user message
	MaxTokens int           // the answer's token cap
	MaxInput  int           // runes of User sent at most (0 = the fast-model default)
	Timeout   time.Duration // bounds the call (0 = the fast-model default)
	Session   string        // the session the call is booked on
	AgentID   string
}

// FastCaller answers c with foci's fast model. ok is false when no fast
// model can be called (none resolves, it is off, or the app provider is not
// running): the caller then takes its old default, so a host with no fast
// model keeps working. When ok is true, model names the model that answered
// (on success) and err is the call's own failure.
type FastCaller func(ctx context.Context, c FastCall) (text, model string, ok bool, err error)
