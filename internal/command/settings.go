package command

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/provider"
	"foci/internal/session"
	"foci/internal/tools"
)

// ModelCommand returns a /model command to show or switch the model.
func ModelCommand() *Command {
	return &Command{
		Name:        "model",
		Description: "Show or switch model (supports endpoint:alias syntax, e.g. gemini:flash)",
		Category:    "operations",
		Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
			sk := tools.SessionKeyFromContext(ctx)
			if req.Args == "" {
				current := cc.Agent.SessionModel(sk)
				return Response{Text: fmt.Sprintf("Current model: %s", current)}, nil
			}
			resolved, err := config.ResolveModel(req.Args, "", nil)
			var endpoint, model, format string
			if err != nil {
				endpoint = ""
				model = req.Args
				format = ""
			} else {
				endpoint = resolved.Endpoint
				model = resolved.Developer + "/" + resolved.ModelID
				format = resolved.Format
			}
			var provClient provider.Client
			if endpoint != "" && format != "" && cc.ClientProvider != nil {
				provClient = cc.ClientProvider.ResolveEndpointClient(endpoint, format)
			}
			// Use the orchestrator that notifies the backend and, once
			// confirmed, updates metadata. On failure neither happened.
			if err := cc.Agent.SetModel(ctx, sk, model, endpoint, format, provClient, req.Args); err != nil {
				return Response{Text: fmt.Sprintf("Model switch failed: %v", err)}, nil
			}
			display := model
			if cc.Agent.DelegatedManager != nil {
				display = cc.Agent.SessionModel(sk)
			}
			if endpoint != "" && resolved != nil && endpoint != resolved.Developer {
				display = endpoint + ":" + model
			}
			return Response{Text: fmt.Sprintf("Model switched to: %s", display)}, nil
		},
		KeyboardOptions: func(ctx context.Context, cc CommandContext) []KeyboardOption {
			if cc.Agent == nil {
				return nil
			}
			models := cc.Agent.BackendModels()
			if len(models) == 0 {
				// Cold catalogue — no buttons; the user types the model name.
				return nil
			}
			current := cc.Agent.SessionModel(tools.SessionKeyFromContext(ctx))
			opts := make([]KeyboardOption, 0, len(models))
			for i, m := range models {
				label := m
				if current == m || strings.HasSuffix(current, "/"+m) {
					label = "✓ " + m
				}
				opts = append(opts, KeyboardOption{Label: label, Data: m, Row: i})
			}
			return opts
		},
	}
}

// settingChoice defines one valid option for a session setting command.
type settingChoice struct {
	Label    string   // keyboard button label and canonical name
	Aliases  []string // additional accepted inputs (e.g. numeric shortcuts, synonyms)
	SetValue string   // value passed to setter
	Response string   // response text returned on success
	Hidden   bool     // if true, not shown in keyboard options (but still accepted as input)
}

// sessionSettingDef configures a session setting command built by newSessionSettingCommand.
type sessionSettingDef struct {
	Name         string
	Description  string
	OptionsHint  string                            // shown below current value (e.g. "Options: 1) low  2) medium  3) high")
	Capability   func(config.ModelCaps) bool       // model capability check for Visible (nil = always visible)
	ModelDefault func(config.ModelDefaults) string // extract this setting from ModelDefaults (nil = no model default fallback)
	GateExecute  bool                              // also reject in Execute when capability is false
	GateMsg      string                            // rejection message format (%s = model name)
	// BackendGate, when set, restricts the command to agents for which it
	// returns true: hidden in Visible and rejected in Execute elsewhere.
	// Distinct from Capability (model-keyed) — this asks the agent's
	// transport, normally through apiOrBackend (#2154).
	BackendGate func(a *agent.Agent) bool
	EmptyShow   string // display when effective value is "" (e.g. "not set")
	DefaultShow string // display when getter returns "" or matches this value (e.g. "off", "standard")
	InvalidName string // noun for error messages (e.g. "effort level", "thinking mode")
	Get         func(CommandContext, string) string
	Set         func(CommandContext, string, string)
	Choices     []settingChoice
	// DynamicChoices, when set and returning a non-empty slice, supplies the
	// choice set for this call instead of the static Choices — e.g. /effort
	// builds its levels from the live model catalogue (modelcaps) so the
	// keyboard and accepted inputs match exactly what the current model
	// supports. Returns nil on a cache miss; the static Choices are the fallback.
	DynamicChoices func(cc CommandContext, sessionKey string) []settingChoice
}

// resolveChoices returns the active choice set for a call and whether it came
// from DynamicChoices (true) or the static fallback (false). The dynamic flag
// lets callers derive a matching options hint without disturbing static
// commands' hand-written hints (which may number differently, e.g. /thinking's
// "0) off").
func resolveChoices(def *sessionSettingDef, cc CommandContext, sessionKey string) ([]settingChoice, bool) {
	if def.DynamicChoices != nil {
		if dyn := def.DynamicChoices(cc, sessionKey); len(dyn) > 0 {
			return dyn, true
		}
	}
	return def.Choices, false
}

// effectiveHint renders the options hint. For static choice sets it returns the
// hand-written def.OptionsHint unchanged; for a dynamic set it builds the hint
// from the visible choices so it stays in sync with the live levels.
func effectiveHint(def *sessionSettingDef, choices []settingChoice, dynamic bool) string {
	if !dynamic {
		return def.OptionsHint
	}
	parts := make([]string, 0, len(choices))
	n := 0
	for _, c := range choices {
		if c.Hidden {
			continue
		}
		n++
		parts = append(parts, fmt.Sprintf("%d) %s", n, c.Label))
	}
	if len(parts) == 0 {
		return def.OptionsHint
	}
	return "Options: " + strings.Join(parts, "  ")
}

// choiceMapFrom builds the input→choice lookup (label + every alias) for a
// choice set.
func choiceMapFrom(choices []settingChoice) map[string]*settingChoice {
	m := make(map[string]*settingChoice, len(choices)*2)
	for i := range choices {
		c := &choices[i]
		m[c.Label] = c
		for _, alias := range c.Aliases {
			m[alias] = c
		}
	}
	return m
}

// effectiveDisplay computes the display string and source annotation for a
// session setting's current value. Used by both Execute (no-args) and KeyboardHeader.
func effectiveDisplay(def *sessionSettingDef, cc CommandContext, sessionKey string) (display, source string) {
	current := def.Get(cc, sessionKey)
	display = current
	if current == "" && def.ModelDefault != nil && cc.Agent != nil && cc.Agent.ModelDefaultsFn != nil {
		md := cc.Agent.ModelDefaultsFn(cc.Agent.SessionModel(sessionKey))
		if v := def.ModelDefault(md); v != "" {
			display = v
			source = " (model default)"
		}
	}
	if display == "" {
		if def.EmptyShow != "" {
			display = def.EmptyShow
		} else {
			display = def.DefaultShow
		}
	} else if display == def.DefaultShow {
		display = def.DefaultShow
	}
	return display, source
}

// newSessionSettingCommand builds a Command from a sessionSettingDef, eliminating
// the boilerplate shared by /effort, /thinking, /speed, and similar commands.
func newSessionSettingCommand(def sessionSettingDef) *Command {
	cmd := &Command{
		Name:        def.Name,
		Description: def.Description,
		Category:    "operations",
	}

	if def.Capability != nil || def.BackendGate != nil {
		cmd.Visible = func(ctx context.Context, req Request, cc CommandContext) bool {
			// Backend gate first: hide entirely on backends that don't support
			// this setting, regardless of model capability.
			if def.BackendGate != nil && cc.Agent != nil && !def.BackendGate(cc.Agent) {
				return false
			}
			if def.Capability == nil {
				return true
			}
			if cc.Agent == nil {
				return false
			}
			model := cc.Agent.SessionModel(tools.SessionKeyFromContext(ctx))
			if def.Capability(cc.Agent.ModelCapabilities(model)) {
				return true
			}
			// Also visible if model config explicitly configures this setting.
			if def.ModelDefault != nil && cc.Agent.ModelDefaultsFn != nil {
				return def.ModelDefault(cc.Agent.ModelDefaultsFn(model)) != ""
			}
			return false
		}
	}

	cmd.Execute = func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
		sk := tools.SessionKeyFromContext(ctx)
		// Backend gate: reject if this agent's backend doesn't support the setting.
		if def.BackendGate != nil && cc.Agent != nil && !def.BackendGate(cc.Agent) {
			return Response{Text: fmt.Sprintf("/%s is not supported on this backend", def.Name)}, nil
		}
		// Gate: reject if current model doesn't support this setting.
		if def.GateExecute && def.Capability != nil {
			m := cc.Agent.SessionModel(sk)
			if !def.Capability(cc.Agent.ModelCapabilities(m)) {
				return Response{Text: fmt.Sprintf(def.GateMsg, m)}, nil
			}
		}

		choices, dynamic := resolveChoices(&def, cc, sk)
		hint := effectiveHint(&def, choices, dynamic)

		// No args: show effective value (session override → model default → empty).
		if req.Args == "" {
			display, source := effectiveDisplay(&def, cc, sk)
			title := strings.ToUpper(def.Name[:1]) + def.Name[1:]
			return Response{Text: fmt.Sprintf("%s: %s%s\n%s", title, display, source, hint)}, nil
		}

		// Normalize and match input.
		arg := strings.ToLower(strings.TrimSpace(req.Args))
		if c, ok := choiceMapFrom(choices)[arg]; ok {
			def.Set(cc, sk, c.SetValue)
			return Response{Text: c.Response}, nil
		}

		return Response{Text: fmt.Sprintf("Invalid %s: %q\n%s", def.InvalidName, req.Args, hint)}, nil
	}

	cmd.KeyboardOptions = func(ctx context.Context, cc CommandContext) []KeyboardOption {
		choices, _ := resolveChoices(&def, cc, tools.SessionKeyFromContext(ctx))
		opts := make([]KeyboardOption, 0, len(choices))
		for _, c := range choices {
			if !c.Hidden {
				opts = append(opts, KeyboardOption{Label: c.Label, Data: c.Label})
			}
		}
		return opts
	}

	cmd.KeyboardHeader = func(ctx context.Context, req Request, cc CommandContext) string {
		display, source := effectiveDisplay(&def, cc, tools.SessionKeyFromContext(ctx))
		title := strings.ToUpper(def.Name[:1]) + def.Name[1:]
		return fmt.Sprintf("/%s — %s: %s%s", def.Name, title, display, source)
	}

	return cmd
}

// apiOrBackend gates a session setting on the agent's transport: the API loop
// applies every setting itself; a delegated backend only what its Spec
// declares.
func apiOrBackend(c delegator.Capability) func(*agent.Agent) bool {
	return func(a *agent.Agent) bool { return !a.IsDelegated() || a.BackendSupports(c) }
}

// EffortCommand returns a /effort command to show or set the effort level.
// The available levels are sourced live from the model catalogue (modelcaps),
// so a model that supports xhigh/max (e.g. opus-4-8) offers them, while the
// static low/medium/high set is the fallback on a catalogue miss. (#840)
func EffortCommand() *Command {
	return newSessionSettingCommand(sessionSettingDef{
		Name:           "effort",
		Description:    "Show or set effort level",
		OptionsHint:    "Options: 1) low  2) medium  3) high",
		Capability:     func(c config.ModelCaps) bool { return c.Effort },
		BackendGate:    apiOrBackend(delegator.CapControlEffort),
		ModelDefault:   func(md config.ModelDefaults) string { return md.Effort },
		EmptyShow:      "not set",
		InvalidName:    "effort level",
		Get:            func(cc CommandContext, sk string) string { return cc.Agent.SessionEffort(sk) },
		Set:            func(cc CommandContext, sk, v string) { cc.Agent.SetSessionEffort(sk, v) },
		DynamicChoices: dynamicEffortChoices,
		Choices: []settingChoice{
			{Label: "low", Aliases: []string{"1"}, SetValue: "low", Response: "Effort set to: low"},
			{Label: "medium", Aliases: []string{"2"}, SetValue: "medium", Response: "Effort set to: medium"},
			{Label: "high", Aliases: []string{"3"}, SetValue: "high", Response: "Effort set to: high"},
			{Label: "off", Aliases: []string{"0"}, SetValue: "off", Response: "Effort: off (overrides model default)", Hidden: true},
			{Label: "none", Aliases: []string{"clear", "reset", ""}, SetValue: "", Response: "Effort cleared (using model default)", Hidden: true},
		},
	})
}

// dynamicEffortChoices builds the /effort choice set from the live model
// catalogue (modelcaps) for the session's current model, so the keyboard and
// accepted inputs reflect exactly the effort levels that model supports — e.g.
// opus-4-8 adds xhigh and max beyond low/medium/high. Numeric aliases follow
// catalogue order (1=first level). Returns nil on a cache miss or when the
// model advertises no effort levels, so the caller falls back to the static
// low/medium/high set. (#840)
func dynamicEffortChoices(cc CommandContext, sessionKey string) []settingChoice {
	if cc.Agent == nil {
		return nil
	}
	caps, ok := cc.Agent.ModelCaps(cc.Agent.SessionModel(sessionKey))
	if !ok || len(caps.Effort) == 0 {
		return nil
	}
	choices := make([]settingChoice, 0, len(caps.Effort)+2)
	for i, level := range caps.Effort {
		choices = append(choices, settingChoice{
			Label:    level,
			Aliases:  []string{strconv.Itoa(i + 1)},
			SetValue: level,
			Response: "Effort set to: " + level,
		})
	}
	// Hidden clear options, always accepted (mirror the static set).
	choices = append(choices,
		settingChoice{Label: "off", Aliases: []string{"0"}, SetValue: "off", Response: "Effort: off (overrides model default)", Hidden: true},
		settingChoice{Label: "none", Aliases: []string{"clear", "reset", ""}, SetValue: "", Response: "Effort cleared (using model default)", Hidden: true},
	)
	return choices
}

// ThinkingCommand returns a /thinking command to show or set the thinking mode.
func ThinkingCommand() *Command {
	return newSessionSettingCommand(sessionSettingDef{
		Name:         "thinking",
		Description:  "Show or set thinking mode (off/adaptive)",
		OptionsHint:  "Options: 0) off  1) adaptive",
		Capability:   func(c config.ModelCaps) bool { return c.Thinking },
		ModelDefault: func(md config.ModelDefaults) string { return md.Thinking },
		// The session thinking setting is read only by the API loop; a
		// delegated backend gets /thinking only if its Spec declares
		// thinking_control (none does today: CC exposes no thinking control,
		// effort subsumes it).
		BackendGate: apiOrBackend(delegator.CapThinkingControl),
		DefaultShow: "off",
		InvalidName: "thinking mode",
		Get:         func(cc CommandContext, sk string) string { return cc.Agent.SessionThinking(sk) },
		Set:         func(cc CommandContext, sk, v string) { cc.Agent.SetSessionThinking(sk, v) },
		Choices: []settingChoice{
			{Label: "off", Aliases: []string{"0", "none"}, SetValue: "off", Response: "Thinking: off"},
			{Label: "adaptive", Aliases: []string{"1"}, SetValue: "adaptive", Response: "Thinking: adaptive"},
		},
	})
}

// SpeedCommand returns a /speed command to show or set Anthropic fast mode.
func SpeedCommand() *Command {
	return newSessionSettingCommand(sessionSettingDef{
		Name:         "speed",
		Description:  "Show or set speed mode (standard/fast)",
		OptionsHint:  "Options: 0) standard  1) fast",
		Capability:   func(c config.ModelCaps) bool { return c.Speed },
		ModelDefault: func(md config.ModelDefaults) string { return md.Speed },
		GateExecute:  true,
		GateMsg:      "Speed is not supported by %s (Opus only)",
		DefaultShow:  "standard",
		InvalidName:  "speed mode",
		Get:          func(cc CommandContext, sk string) string { return cc.Agent.SessionSpeed(sk) },
		Set:          func(cc CommandContext, sk, v string) { cc.Agent.SetSessionSpeed(sk, v) },
		Choices: []settingChoice{
			{Label: "standard", Aliases: []string{"0", "off"}, SetValue: "standard", Response: "Speed: standard (overrides model default)"},
			{Label: "fast", Aliases: []string{"1"}, SetValue: "fast", Response: "Speed: fast (6x pricing, separate prompt cache)"},
			{Label: "none", Aliases: []string{"clear", "reset", "none"}, SetValue: "", Response: "Speed cleared (using model default)", Hidden: true},
		},
	})
}

// ModeCommand uses the backend's declared choices for availability, parsing,
// help, status and buttons. No CC mode list is imposed on other backends.
func ModeCommand() *Command {
	modesFor := func(cc CommandContext) []delegator.PermissionMode {
		if cc.Agent == nil {
			return nil
		}
		return cc.Agent.BackendPermissionModes()
	}
	displayMode := func(cc CommandContext, sk string) string {
		if cc.Agent == nil {
			return "not supported"
		}
		cur := cc.Agent.SessionPermissionMode(sk)
		if cur == "" {
			return "backend default (not overridden)"
		}
		for _, mode := range modesFor(cc) {
			if mode.Value == cur {
				return mode.Name
			}
		}
		return cur
	}
	optionsHint := func(modes []delegator.PermissionMode) string {
		var options []string
		for i, mode := range modes {
			options = append(options, fmt.Sprintf("%d) %s", i+1, mode.Name))
		}
		return "Options: " + strings.Join(options, "  ")
	}
	return &Command{
		Name: "mode", Description: "Show or set the backend's permission mode", Category: "operations",
		Visible: func(_ context.Context, _ Request, cc CommandContext) bool { return len(modesFor(cc)) > 0 },
		Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
			modes := modesFor(cc)
			if len(modes) == 0 {
				return Response{Text: "/mode is not supported on this backend"}, nil
			}
			sk := tools.SessionKeyFromContext(ctx)
			if strings.TrimSpace(req.Args) == "" {
				return Response{Text: fmt.Sprintf("Permission mode: %s\n%s", displayMode(cc, sk), optionsHint(modes))}, nil
			}
			mode, ok := delegator.ResolvePermissionMode(modes, req.Args)
			if !ok {
				return Response{Text: fmt.Sprintf("Invalid permission mode: %q\n%s", req.Args, optionsHint(modes))}, nil
			}
			if err := cc.Agent.SetPermissionMode(ctx, sk, mode.Value); err != nil {
				return Response{Text: fmt.Sprintf("Mode switch failed: %v", err)}, nil
			}
			return Response{Text: fmt.Sprintf("Permission mode: %s (%s)", mode.Name, mode.Description)}, nil
		},
		KeyboardOptions: func(_ context.Context, cc CommandContext) []KeyboardOption {
			var options []KeyboardOption
			for _, mode := range modesFor(cc) {
				options = append(options, KeyboardOption{Label: mode.Name, Data: mode.Name})
			}
			return options
		},
		KeyboardHeader: func(ctx context.Context, _ Request, cc CommandContext) string {
			return "/mode — Permission mode: " + displayMode(cc, tools.SessionKeyFromContext(ctx))
		},
	}
}

// DisplayField represents one display setting with its effective value and override status.
type DisplayField struct {
	Key      string // config key name (e.g. "show_tool_calls")
	Value    string // effective value
	Override string // per-session override value (empty = using default)
}

// DisplayCommand returns a /display command to show or set per-session display overrides.
func DisplayCommand() *Command {
	return &Command{
		Name:        "display",
		Description: "Show or set display options (show_tool_calls, show_thinking, stream_output, display_width)",
		Category:    "operations",
		// Declared for /help and the operator gate only (non_operator_commands
		// can name "display reset"); Execute below parses the option names
		// itself, so Register does not auto-wire dispatch from this list.
		// Keep in step with applyDisplaySetting (#2279).
		Subcommands: []Subcommand{
			{Name: "show_tool_calls", Description: "Show or set how tool calls are shown"},
			{Name: "show_thinking", Description: "Show or set how thinking is shown"},
			{Name: "stream_output", Aliases: []string{"stream"}, Description: "Show or set output streaming"}, // alias: displayKeyAliases
			{Name: "display_width", Aliases: []string{"width"}, Description: "Show or set the display width"}, // alias: displayKeyAliases
			{Name: "reset", Description: "Clear this session's display overrides"},
		},
		Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
			sk := tools.SessionKeyFromContext(ctx)
			args := strings.TrimSpace(req.Args)

			if args == "reset" {
				cc.Agent.ClearSessionDisplayOverrides(sk)
				return Response{Text: "Display overrides cleared — using config defaults."}, nil
			}

			platform := chatPlatform(req, cc, sk)
			if args == "" {
				return Response{Text: formatDisplayStatus(sk, cc, platform)}, nil
			}

			parts := strings.SplitN(args, " ", 2)
			key := strings.ToLower(parts[0])
			if len(parts) == 1 {
				return formatSingleDisplay(sk, cc, key, platform)
			}
			value := strings.TrimSpace(parts[1])
			return applyDisplaySetting(sk, cc, key, value)
		},
		KeyboardOptions: func(_ context.Context, _ CommandContext) []KeyboardOption {
			return []KeyboardOption{
				{Label: "show_tool_calls", Data: "show_tool_calls"},
				{Label: "show_thinking", Data: "show_thinking"},
				{Label: "stream_output", Data: "stream_output"},
				{Label: "display_width", Data: "display_width"},
				{Label: "reset", Data: "reset"},
			}
		},
		ChainKeyboard: func(_ context.Context, subcommand string, _ CommandContext) []KeyboardOption {
			switch subcommand {
			case "show_tool_calls":
				return []KeyboardOption{
					{Label: "off", Data: "show_tool_calls off"},
					{Label: "preview", Data: "show_tool_calls preview"},
					{Label: "full", Data: "show_tool_calls full"},
				}
			case "show_thinking":
				return []KeyboardOption{
					{Label: "off", Data: "show_thinking off"},
					{Label: "compact", Data: "show_thinking compact"},
					{Label: "true", Data: "show_thinking true"},
				}
			case "stream_output":
				return []KeyboardOption{
					{Label: "off", Data: "stream_output off"},
					{Label: "on", Data: "stream_output on"},
				}
			default:
				return nil
			}
		},
	}
}

// perDeviceValue is the effective show_tool_calls / show_thinking reported in
// an app chat with no per-chat override (#3478 R7): the app ignores the
// config keys, and each device chooses in the app's settings.
const perDeviceValue = "chosen per device in the app's settings"

// chatPlatform is the platform of the chat a request is about: the chat
// transport it arrived on, else (HTTP, unidentified) the platform that owns the
// session's chat, "" when none does.
func chatPlatform(req Request, cc CommandContext, sessionKey string) string {
	switch req.Source {
	case SourceTelegram, SourceDiscord, SourceApp:
		return req.Source
	}
	return cc.SessionIndex.PlatformForSession(cc.AgentConfig.ID, sessionKey)
}

// displayFieldValue returns (override, effective) for a display field.
// platform is the chat's (chatPlatform): in an app chat, show_tool_calls and
// show_thinking come from each device, not from config (#3478), unless the
// chat has its own override.
func displayFieldValue(sessionKey string, cc CommandContext, key, platform string) (override, effective string) {
	app := platform == SourceApp
	switch key {
	case "show_tool_calls":
		override = cc.Agent.SessionShowToolCalls(sessionKey)
		if override != "" {
			return override, override
		}
		if app {
			return "", perDeviceValue
		}
		// The live value the platform's bot applies (#3485).
		if cc.ResolvedLive != nil {
			effective = cc.ResolvedLive.Load().DisplayFor(platform).ShowToolCalls
		}
		if effective == "" {
			effective = string(config.ToolCallOff)
		}
		return "", effective
	case "show_thinking":
		override = cc.Agent.SessionDisplayShowThinking(sessionKey)
		if override != "" {
			return override, override
		}
		if app {
			return "", perDeviceValue
		}
		effective = "off"
		if cc.AgentConfig.Display.ShowThinking != nil {
			effective = string(*cc.AgentConfig.Display.ShowThinking)
		} else {
			for _, p := range cc.Config.Platforms {
				if p.Display.ShowThinking != nil {
					effective = string(*p.Display.ShowThinking)
					break
				}
			}
		}
		return "", effective
	case "stream_output":
		override = cc.Agent.SessionStreamOutput(sessionKey)
		if override != "" {
			eff := "off"
			if override == "true" {
				eff = "on"
			}
			return override, eff
		}
		effective = "off"
		// Check agent platform config for stream_output
		for _, p := range cc.AgentConfig.Platforms {
			if p.Display.StreamOutput != nil && *p.Display.StreamOutput {
				effective = "on"
				break
			}
		}
		return "", effective
	case "display_width":
		override = cc.Agent.SessionDisplayWidth(sessionKey)
		if override != "" {
			return override, override
		}
		effective = "44"
		if tg := cc.AgentConfig.Platform("telegram"); tg != nil && tg.Display.DisplayWidth != nil {
			effective = fmt.Sprintf("%d", *tg.Display.DisplayWidth)
		} else if gp := cc.Config.Platform("telegram"); gp != nil && gp.Display.DisplayWidth != nil {
			effective = fmt.Sprintf("%d", *gp.Display.DisplayWidth)
		}
		return "", effective
	}
	return "", ""
}

// allDisplayFields returns all display fields with their current status.
func allDisplayFields(sessionKey string, cc CommandContext, platform string) []DisplayField {
	keys := []string{"show_tool_calls", "show_thinking", "stream_output", "display_width"}
	fields := make([]DisplayField, len(keys))
	for i, key := range keys {
		override, effective := displayFieldValue(sessionKey, cc, key, platform)
		fields[i] = DisplayField{Key: key, Value: effective, Override: override}
	}
	return fields
}

// formatDisplayStatus builds the full status string for all display settings.
func formatDisplayStatus(sessionKey string, cc CommandContext, platform string) string {
	var b strings.Builder
	b.WriteString("Display settings:\n")
	for _, field := range allDisplayFields(sessionKey, cc, platform) {
		if field.Override != "" {
			fmt.Fprintf(&b, "  %s: %s (override)\n", field.Key, field.Value)
		} else {
			fmt.Fprintf(&b, "  %s: %s\n", field.Key, field.Value)
		}
	}
	b.WriteString("\nUse /display <key> <value> to set, /display reset to clear all overrides.")
	return b.String()
}

// displayKeyAliases maps short alias names to canonical display key names.
var displayKeyAliases = map[string]string{
	"stream": "stream_output",
	"width":  "display_width",
}

// formatSingleDisplay returns the status of a single display key.
func formatSingleDisplay(sessionKey string, cc CommandContext, key, platform string) (Response, error) {
	if canonical, ok := displayKeyAliases[key]; ok {
		key = canonical
	}
	fields := allDisplayFields(sessionKey, cc, platform)
	for _, f := range fields {
		if f.Key == key {
			if f.Override != "" {
				return Response{Text: fmt.Sprintf("%s: %s (override)", f.Key, f.Value)}, nil
			}
			return Response{Text: fmt.Sprintf("%s: %s", f.Key, f.Value)}, nil
		}
	}
	return Response{}, fmt.Errorf("unknown display key: %q\nValid keys: show_tool_calls, show_thinking, stream_output (stream), display_width (width)", key)
}

// OverridesCommand returns a /overrides command to list and manage per-session overrides.
func OverridesCommand() *Command {
	return &Command{
		Name:        "overrides",
		Description: "Show or manage per-session setting overrides",
		Category:    "operations",
		DefaultExecute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
			return formatOverridesStatus(tools.SessionKeyFromContext(ctx), cc), nil
		},
		Subcommands: []Subcommand{
			{
				Name:        "reset",
				Description: "Clear all overrides for this session",
				Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
					cc.Agent.ClearAllSessionOverrides(tools.SessionKeyFromContext(ctx))
					return Response{Text: "All session overrides cleared."}, nil
				},
			},
			{
				Name:        "delete",
				Description: "Clear a single override by key",
				Hidden:      true,
				Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
					key := strings.ToLower(strings.TrimSpace(req.Args))
					if key == "" {
						return Response{Text: "Usage: /overrides delete <key>"}, nil
					}
					return deleteOverride(tools.SessionKeyFromContext(ctx), cc, key)
				},
			},
		},
	}
}

// overrideKeyMap maps user-facing key names to their clear function. The
// model_endpoint/model_format clears keep the session's OWN model row (the
// `model` entry of SessionOverrides — empty when the session has none, e.g.
// an orphan endpoint/format row left by the state.json migration), never the
// EFFECTIVE model: writing the effective one onto a model-less session would
// pin the root's (or the agent default's) model with empty legs — the mixed
// tuple #1170 removed. SetSessionModel's delete-on-empty persistence then
// drops the endpoint/format rows (or, with no own model, all three), leaving
// the session inheriting.
var overrideKeyMap = map[string]struct {
	clearFn func(CommandContext, string)
}{
	"effort":   {func(cc CommandContext, sk string) { cc.Agent.SetSessionEffort(sk, "") }},
	"thinking": {func(cc CommandContext, sk string) { cc.Agent.SetSessionThinking(sk, "") }},
	"speed":    {func(cc CommandContext, sk string) { cc.Agent.SetSessionSpeed(sk, "") }},
	"model":    {func(cc CommandContext, sk string) { cc.Agent.SetSessionModel(sk, "", "", "", nil) }},
	"model_endpoint": {func(cc CommandContext, sk string) {
		cc.Agent.SetSessionModel(sk, cc.Agent.SessionOverrides(sk)[session.MetaKeyModel], "", "", nil)
	}},
	"model_format": {func(cc CommandContext, sk string) {
		cc.Agent.SetSessionModel(sk, cc.Agent.SessionOverrides(sk)[session.MetaKeyModel], "", "", nil)
	}},
	"show_tool_calls":       {func(cc CommandContext, sk string) { cc.Agent.SetSessionShowToolCalls(sk, "") }},
	"display_show_thinking": {func(cc CommandContext, sk string) { cc.Agent.SetSessionDisplayShowThinking(sk, "") }},
	"stream_output":         {func(cc CommandContext, sk string) { cc.Agent.SetSessionStreamOutput(sk, "") }},
	"display_width":         {func(cc CommandContext, sk string) { cc.Agent.SetSessionDisplayWidth(sk, "") }},
	"no_compact":            {func(cc CommandContext, sk string) { cc.Agent.SetSessionNoCompact(sk, false) }},
}

// formatOverridesStatus builds a display of all current session overrides.
func formatOverridesStatus(sessionKey string, cc CommandContext) Response {
	overrides := cc.Agent.SessionOverrides(sessionKey)
	if len(overrides) == 0 {
		return Response{Text: "No session overrides set."}
	}

	var b strings.Builder
	b.WriteString("Session overrides:\n")

	// Show in a deterministic order matching allSessionStringSettings + no_compact.
	type entry struct{ key, val string }
	var entries []entry
	for _, key := range []string{
		"effort", "thinking", "speed",
		"model", "model_endpoint", "model_format",
		"show_tool_calls", "display_show_thinking",
		"stream_output", "display_width",
		"no_compact",
	} {
		if v, ok := overrides[key]; ok {
			entries = append(entries, entry{key, v})
		}
	}

	for _, e := range entries {
		fmt.Fprintf(&b, "  %s = %s\n", e.key, e.val)
	}
	b.WriteString("\nUse /overrides reset to clear all, /overrides delete <key> to clear one.")
	return Response{Text: b.String()}
}

// deleteOverride clears a single session override by key name. Deleting a
// key that is not set changes nothing: the guard consults the same
// SessionOverrides map /overrides lists (for no_compact, presence means it is
// true — it is only listed then), so an inheriting branch or an unoverridden
// root is never handed to a clear function that could pin state it never
// owned (see overrideKeyMap).
func deleteOverride(sessionKey string, cc CommandContext, key string) (Response, error) {
	entry, ok := overrideKeyMap[key]
	if !ok {
		var valid []string
		for k := range overrideKeyMap {
			valid = append(valid, k)
		}
		sort.Strings(valid)
		return Response{Text: fmt.Sprintf("Unknown override key %q.\nValid keys: %s", key, strings.Join(valid, ", "))}, nil
	}
	if _, set := cc.Agent.SessionOverrides(sessionKey)[key]; !set {
		return Response{Text: fmt.Sprintf("Override %q is not set.", key)}, nil
	}
	entry.clearFn(cc, sessionKey)
	return Response{Text: fmt.Sprintf("Override %q cleared.", key)}, nil
}

// applyDisplaySetting validates and applies a display setting override.
func applyDisplaySetting(sessionKey string, cc CommandContext, key, value string) (Response, error) {
	if canonical, ok := displayKeyAliases[key]; ok {
		key = canonical
	}
	value = strings.ToLower(value)

	switch key {
	case "show_tool_calls":
		switch value {
		case "false", "none", "no":
			value = "off"
		case "medium":
			value = "preview"
		case "true":
			value = "full"
		}
		switch value {
		case "off", "preview", "full":
			cc.Agent.SetSessionShowToolCalls(sessionKey, value)
			return Response{Text: fmt.Sprintf("show_tool_calls set to: %s", value)}, nil
		default:
			return Response{}, fmt.Errorf("invalid show_tool_calls value: %q\nOptions: off/false/none/no, preview/medium, full/true", value)
		}

	case "show_thinking":
		switch value {
		case "false", "none", "no":
			value = "off"
		case "medium":
			value = "compact"
		case "full":
			value = "true"
		}
		switch value {
		case "off", "compact", "true":
			cc.Agent.SetSessionDisplayShowThinking(sessionKey, value)
			return Response{Text: fmt.Sprintf("show_thinking set to: %s", value)}, nil
		default:
			return Response{}, fmt.Errorf("invalid show_thinking value: %q\nOptions: off/false/none/no, compact/medium, true/full", value)
		}

	case "stream_output":
		switch value {
		case "on", "true":
			cc.Agent.SetSessionStreamOutput(sessionKey, "true")
			return Response{Text: "stream_output set to: on"}, nil
		case "off", "false":
			cc.Agent.SetSessionStreamOutput(sessionKey, "false")
			return Response{Text: "stream_output set to: off"}, nil
		default:
			return Response{}, fmt.Errorf("invalid stream_output value: %q\nOptions: on, off", value)
		}

	case "display_width":
		w, err := strconv.Atoi(value)
		if err != nil || w < 20 || w > 200 {
			return Response{}, fmt.Errorf("invalid display_width: %q (must be 20–200)", value)
		}
		cc.Agent.SetSessionDisplayWidth(sessionKey, strconv.Itoa(w))
		return Response{Text: fmt.Sprintf("display_width set to: %d", w)}, nil

	default:
		return Response{}, fmt.Errorf("unknown display key: %q\nValid keys: show_tool_calls, show_thinking, stream_output, display_width", key)
	}
}
