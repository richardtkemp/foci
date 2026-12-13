package agent

import (
	"context"
	"sync/atomic"

	"foci/internal/delegator"
)

// TurnOutcome records how a turn ended, for facts its error does not carry. A
// caller that needs them puts one on the turn's context (WithTurnOutcome)
// before it runs the turn, and reads it once the turn has returned.
type TurnOutcome struct {
	apiUnavailable atomic.Bool
}

// APIUnavailable reports whether the turn produced nothing because the API
// was unavailable (delegator.TurnResult.APIUnavailable): its input did not
// run (#3355).
func (o *TurnOutcome) APIUnavailable() bool {
	return o != nil && o.apiUnavailable.Load()
}

// MarkAPIUnavailable records that the turn produced nothing because the API
// was unavailable. The turn's backend result sets it (recordTurnOutcome); a
// test of a consumer sets it directly.
func (o *TurnOutcome) MarkAPIUnavailable() { o.apiUnavailable.Store(true) }

type turnOutcomeKey struct{}

// WithTurnOutcome attaches o to ctx, for the turn run with ctx to fill in.
func WithTurnOutcome(ctx context.Context, o *TurnOutcome) context.Context {
	return context.WithValue(ctx, turnOutcomeKey{}, o)
}

// recordTurnOutcome copies what result says about the turn's end into the
// TurnOutcome on ctx, if there is one.
func recordTurnOutcome(ctx context.Context, result *delegator.TurnResult) {
	if ctx == nil || result == nil {
		return
	}
	o, _ := ctx.Value(turnOutcomeKey{}).(*TurnOutcome)
	if o == nil {
		return
	}
	if result.APIUnavailable {
		o.MarkAPIUnavailable()
	}
}
