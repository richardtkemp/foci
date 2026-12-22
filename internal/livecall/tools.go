package livecall

import (
	"encoding/json"
	"strings"
)

// The voice model's tools (#3465 R4, R5). Their names and schemas are the
// ones phase 0 measured (17 of 20 spoken requests routed right, clutch
// 2026-12-16): short schemas that a speech model fills reliably. A host tool
// (ToolMemorySearch ... ToolSendToChat) is passed to the agent's own foci tool
// of the same name with the arguments as given, so each schema here is a
// subset of that tool's parameters. ToolHandoff, ToolShell and ToolHangUp are
// run by the call itself.
const (
	ToolHandoff      = "handoff"
	ToolShell        = "shell"
	ToolMemorySearch = "memory_search"
	ToolTodo         = "todo"
	ToolRemind       = "remind"
	ToolWebSearch    = "web_search"
	ToolSendToChat   = "send_to_chat"
	ToolHangUp       = "hang_up"
)

// HostTools are the tools the voice model may call that map one to one onto
// the agent's foci tools, in the order they are declared to the model.
var HostTools = []string{ToolMemorySearch, ToolTodo, ToolRemind, ToolWebSearch, ToolSendToChat}

// TodoActions are the todo actions a call may run (#3465 R4: read and add).
var TodoActions = []string{"list", "search", "add"}

// toolDefs are every tool's declaration, by name.
var toolDefs = map[string]Tool{
	ToolHandoff: {
		Name:        ToolHandoff,
		Description: "Hand a moderately complex or slow task to the full agent. Returns at once; the result arrives later as a system message.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"task":{"type":"string","description":"The whole task, with context from the call."}},"required":["task"]}`),
	},
	ToolShell: {
		Name:        ToolShell,
		Description: "Run a quick read-only shell command on the server (date, gcalcli agenda, status checks). Moves to the background after a few seconds; its result then arrives as a system message.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}`),
	},
	ToolMemorySearch: {
		Name:        ToolMemorySearch,
		Description: "Search the agent's memory notes and the household wiki.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`),
	},
	ToolTodo: {
		Name:        ToolTodo,
		Description: "List, search or add todos.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"action":{"type":"string","enum":["list","search","add"]},"text":{"type":"string"}},"required":["action"]}`),
	},
	ToolRemind: {
		Name:        ToolRemind,
		Description: "Set a reminder: at that time the agent gets the text in this chat and tells the user.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"when":{"type":"string","description":"A duration such as 2h or 30m, tomorrow, a date (YYYY-MM-DD), a local date and time (YYYY-MM-DD HH:MM) or an ISO timestamp. With no time of day, tomorrow or a date means the configured default time (08:00 unless changed)."},"text":{"type":"string"}},"required":["when","text"]}`),
	},
	ToolWebSearch: {
		Name:        ToolWebSearch,
		Description: "Search the web; returns short results.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`),
	},
	ToolSendToChat: {
		Name:        ToolSendToChat,
		Description: "Put a link or a note into the chat for the user to read later.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
	},
	// hang_up (#3476 H1): the call ends once the response that calls it is
	// complete, so a goodbye spoken in that response is heard whole.
	ToolHangUp: {
		Name:        ToolHangUp,
		Description: "End the call. Only when the user clearly tells you in English to end it (\"bye\", \"goodbye\", \"hang up\", or a clear yes to \"Shall I hang up?\"). Never for a pause, a name, or words in another language. Say goodbye in the same reply, then call this. The call ends after your goodbye has played.",
		Parameters:  json.RawMessage(`{"type":"object","properties":{}}`),
	},
}

// declareOrder is the order the tools are declared in.
var declareOrder = []string{ToolHandoff, ToolShell, ToolMemorySearch, ToolTodo, ToolRemind, ToolWebSearch, ToolSendToChat, ToolHangUp}

// declaredTools returns the declarations of the tools have reports present.
func declaredTools(have func(name string) bool) []Tool {
	var out []Tool
	for _, name := range declareOrder {
		if !have(name) {
			continue
		}
		t := toolDefs[name]
		t.Type = "function"
		out = append(out, t)
	}
	return out
}

// HostArgs turns a voice tool call's arguments into the foci tool's
// parameters: they pass through, except that a todo action outside
// TodoActions is refused and a reminder is a wake of the call's chat, so it
// comes back at the time asked rather than with the next message. ok is false
// with the refusal text.
func HostArgs(name string, args json.RawMessage) (json.RawMessage, string, bool) {
	var m map[string]any
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if err := json.Unmarshal(args, &m); err != nil || m == nil {
		return nil, "the arguments are not a JSON object", false
	}
	switch name {
	case ToolTodo:
		action, _ := m["action"].(string)
		action = strings.ToLower(strings.TrimSpace(action))
		allowed := false
		for _, a := range TodoActions {
			if a == action {
				allowed = true
			}
		}
		if !allowed {
			return nil, "only list, search and add are available in a call; hand anything else off", false
		}
		m["action"] = action
	case ToolRemind:
		m["wake"] = true
	}
	out, err := json.Marshal(m)
	if err != nil {
		return nil, "the arguments could not be encoded", false
	}
	return out, "", true
}
