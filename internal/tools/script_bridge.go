package tools

import (
	"context"
	"encoding/json"
	"slices"
)

// scriptToolNames are the tools a script started by `foci run` may call
// (#3558). To allow another tool, add its name here. A script has no session,
// so a tool that acts on the calling session or its chat (ask, send_to_chat,
// spawn, remind, close_session, ...) cannot be on the list.
var scriptToolNames = map[string]bool{
	"client": true,
}

// RegistryForScript returns the exported tools of reg that a script may call.
// The tools are the agent's own, so its file scope and the phone's switches
// apply as in the agent's shell. Nil when the agent has none of them.
func RegistryForScript(reg *Registry) *Registry {
	if reg == nil {
		return nil
	}
	sub := reg.Subset(func(name string) bool {
		return scriptToolNames[name] && reg.Get(name).ExecExport
	})
	if len(sub.tools) == 0 {
		return nil
	}
	return sub
}

// scriptAgentKey is the context key naming the agent a script bridge runs as.
type scriptAgentKey struct{}

// NewScriptExecBridge creates the exec bridge of one `foci run` script. Its
// calls carry no session key. Each call is logged with the agent, the tool and
// the action, never its arguments, result or error text.
func NewScriptExecBridge(registry *Registry, agentID string) (*ExecBridge, error) {
	return NewExecBridge(registry, context.WithValue(context.Background(), scriptAgentKey{}, agentID))
}

// scriptAgent returns the agent a script bridge runs as, "" on any other bridge.
func scriptAgent(ctx context.Context) string {
	id, _ := ctx.Value(scriptAgentKey{}).(string)
	return id
}

// loggableAction returns the call's action for the log: only a name the tool's
// schema lists, because a mistyped command line can put data in that field.
func loggableAction(t *Tool, params json.RawMessage) string {
	var schema struct {
		Properties struct {
			Action struct {
				Enum []string `json:"enum"`
			} `json:"action"`
		} `json:"properties"`
	}
	var call struct {
		Action string `json:"action"`
	}
	if json.Unmarshal(t.Parameters, &schema) != nil || json.Unmarshal(params, &call) != nil ||
		!slices.Contains(schema.Properties.Action.Enum, call.Action) {
		return "(unknown)"
	}
	return call.Action
}
