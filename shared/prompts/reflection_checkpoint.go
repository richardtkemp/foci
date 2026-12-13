package prompts

import (
	"fmt"
	"time"

	"foci/internal/timeutil"
)

// WithReflectionCheckpoint returns the reflection prompt with a checkpoint
// block in front of it (#3361): the time of the session's last reflection
// pass, and the rule that everything before the first inbound message whose
// `[meta] time=` is after that time was already reflected. Nothing is written
// into the main session: the fork finds the boundary from the `[meta]` header
// every inbound message carries.
//
// last is SessionIndex.LastReflection's time; the zero time (no reflection
// yet) returns prompt unchanged, so the first pass reflects the whole
// session. The block is added in code, not in reflection.md, so it reaches
// every agent, a deployed or per-agent prompt override included. The time is
// formatted as the [meta] header formats it (timeutil.Format), so the fork
// compares like with like.
func WithReflectionCheckpoint(prompt string, last time.Time) string {
	if prompt == "" || last.IsZero() {
		return prompt
	}
	t := timeutil.Format(last)
	return fmt.Sprintf(`## Checkpoint

This session's last reflection pass ran at %s. Everything before the first inbound message whose `+"`[meta] time=`"+` is after %s was already reflected: do not capture it again. Reflect only on the conversation from that message on.

%s`, t, t, prompt)
}
