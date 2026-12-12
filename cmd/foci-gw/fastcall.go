package main

import (
	"context"

	"foci/internal/app"
	"foci/internal/delegator"
)

// fociFastCaller answers one of foci's own background jobs with the fast
// model (app.AskFastModel, the path the JIT memory judge uses), for the
// jobs whose model key is unset (#3440): foci_summary and the /prompts diff
// summary on a delegated agent, and nudge extraction. When no fast model
// can be called it reports ok false and the job keeps its old default.
func fociFastCaller(ctx context.Context, c delegator.FastCall) (string, string, bool, error) {
	if ready, _ := app.FastModelReady(); !ready {
		return "", "", false, nil
	}
	answer, rep, err := app.AskFastModel(ctx, fociFastAsk(c))
	return answer, rep.Model, true, err
}

// fociFastAsk is the app.FastAsk for c.
func fociFastAsk(c delegator.FastCall) app.FastAsk {
	return app.FastAsk{What: c.What, System: c.System, User: c.User, MaxTokens: c.MaxTokens,
		MaxInput: c.MaxInput, Timeout: c.Timeout, Session: c.Session, AgentID: c.AgentID}
}
