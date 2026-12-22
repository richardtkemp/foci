package command

import (
	"encoding/json"
	"fmt"
	"strings"

	"foci/internal/config"
	"foci/internal/question"
)

// ConfigSetDeps holds dependencies for the /config set wizard and direct
// mode, and the per-agent forms that share them (/config get and
// "set <agent> <key>=<value>"; see config_agent.go).
type ConfigSetDeps struct {
	Registry         *Registry // for activating wizard via SetWizard
	ConfigPath       string
	AgentID          string // current agent's ID, for targeting [[agents]] block
	AgentIDsFn       func() []string
	SectionsFn       func() []string
	FieldsInSection  func(section string) []config.ConfigField
	LookupFn         func(sectionKey string) (config.ConfigField, bool)
	SetInFileFn      func(path string, target config.SetTarget, value string) (string, error)
	EffectiveValueFn func(section, key string) string // returns the running value (includes defaults)
	// AgentRunningValueFn returns the running (startup-frozen config) value
	// of one registry key (registry spelling, e.g. maintenance.reset_time)
	// for ANY agent id — unlike EffectiveValueFn, which is bound to the one
	// agent the registry's commands belong to. The gateway wires it to
	// config.AgentRunningValue over the asked agent's row, the same running
	// rung the app config editor feeds the shared resolver, so the two
	// surfaces agree. /config get's fallback rung uses it when the key is in
	// neither the agent block nor the global section. nil (tests, or an
	// unwired command set) skips that rung.
	AgentRunningValueFn func(agentID, key string) string

	// UnsetInFileFn removes an explicitly-written key (/config unset,
	// config_unset.go) and returns its removed value; a key with no value in
	// the file wraps config.ErrKeyNotSet. The gateway wires it like
	// SetInFileFn: config.UnsetInFile, then the live applier. nil → unset
	// is unavailable.
	UnsetInFileFn func(path string, target config.SetTarget) (string, error)

	// LiveApplyFn pushes one key that SetInFileFn or UnsetInFileFn has just
	// written into the running gateway (#3243). It reports live=false when
	// the key has no live applier, and an error when the applier failed;
	// either way the edit takes effect only at the next restart, and the
	// reply says so (liveOutcome). The command code calls it after every
	// successful write, so the reply states what happened, not what the
	// schema's hot tag predicts. The gateway wires it to the live-apply
	// registry. nil (tests) → the reply follows the field's NeedsRestart.
	LiveApplyFn func(target config.SetTarget) (live bool, err error)

	// RequestApprovalFn submits a config change for the user's approval
	// (#479). A /config set or unset arriving over HTTP calls it instead of
	// the writers above (config_http.go). nil → such a request is refused.
	RequestApprovalFn ConfigApprovalFn
}

// configSetWizard implements WizardHandler for interactive config editing.
// Steps: 0 = pick section, 1 = pick key, 2 = enter value.
type configSetWizard struct {
	step int
	deps ConfigSetDeps

	section string
	key     string
	field   config.ConfigField
	target  config.SetTarget
}

func newConfigSetWizard(deps ConfigSetDeps) *configSetWizard {
	return &configSetWizard{deps: deps}
}

// wizardKindConfigSet is the persisted-snapshot kind tag for configSetWizard.
const wizardKindConfigSet = "config-set"

// configSetWizardSnapshot persists only the step + section/key; field and
// target carry validator funcs, so they are RE-DERIVED from the deps' LookupFn
// at restore (exactly as handleKey derived them).
type configSetWizardSnapshot struct {
	Step    int    `json:"step"`
	Section string `json:"section,omitempty"`
	Key     string `json:"key,omitempty"`
}

func (w *configSetWizard) WizardKind() string { return wizardKindConfigSet }

func (w *configSetWizard) SnapshotWizard() ([]byte, error) {
	return json.Marshal(configSetWizardSnapshot{Step: w.step, Section: w.section, Key: w.key})
}

func (w *configSetWizard) RestoreWizard(data []byte) error {
	var s configSetWizardSnapshot
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	w.step, w.section, w.key = s.Step, s.Section, s.Key
	if w.key != "" {
		field, ok := w.deps.LookupFn(w.section + "." + w.key)
		if !ok {
			return fmt.Errorf("config field %s.%s no longer exists", w.section, w.key)
		}
		w.field = field
		if w.section == "agent" {
			w.target = config.SetTarget{Section: "agents", AgentID: w.deps.AgentID, Key: w.key}
		} else {
			w.target = config.SetTarget{Section: w.section, Key: w.key}
		}
	}
	return nil
}

// PendingStep implements WizardStepProvider: the section and key steps offer
// one option per candidate (section names, then the section's field keys with
// their descriptions), and the value step offers true/false when the chosen
// field is a bool. Every other value type is free text and returns nil. Every
// option label is a valid Handle input at that step — a section name passes
// handleSection, a key passes handleKey (including the agent section's dotted
// keys, which LookupFn matches as one "section.key" string), and true/false
// pass formatAndValidateValue for a FieldBool.
func (w *configSetWizard) PendingStep() *question.Question {
	switch w.step {
	case 0:
		sections := w.deps.SectionsFn()
		if len(sections) == 0 {
			return nil
		}
		opts := make([]question.Option, len(sections))
		for i, s := range sections {
			opts[i] = question.Option{Label: s}
		}
		return &question.Question{
			Header:   "Section",
			Question: "Which section?",
			Options:  opts,
		}
	case 1:
		fields := w.deps.FieldsInSection(w.section)
		if len(fields) == 0 {
			return nil
		}
		opts := make([]question.Option, len(fields))
		for i, f := range fields {
			opts[i] = question.Option{Label: f.Key, Description: f.Description}
		}
		return &question.Question{
			Header:   "Key",
			Question: fmt.Sprintf("Which key in [%s]?", w.section),
			Options:  opts,
		}
	case 2:
		if w.field.Type != config.FieldBool {
			return nil // free-text value for every non-bool type
		}
		return &question.Question{
			Header:   "Value",
			Question: fmt.Sprintf("New value for [%s] %s?", w.section, w.key),
			Options: []question.Option{
				{Label: "true"},
				{Label: "false"},
			},
		}
	default:
		return nil
	}
}

// Handle processes a wizard step and returns the response.
func (w *configSetWizard) Handle(text string) (string, bool) {
	text = strings.TrimSpace(text)

	switch w.step {
	case 0:
		return w.handleSection(text)
	case 1:
		return w.handleKey(text)
	case 2:
		return w.handleValue(text)
	default:
		return "Unexpected state.", true
	}
}

func (w *configSetWizard) handleSection(text string) (string, bool) {
	if text == "" {
		return "Section cannot be empty. Try again:", false
	}

	fields := w.deps.FieldsInSection(text)
	if len(fields) == 0 {
		sections := w.deps.SectionsFn()
		return fmt.Sprintf("Unknown section %q. Available: %s", text, strings.Join(sections, ", ")), false
	}

	w.section = strings.ToLower(text)

	// Build the key listing.
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Keys in [%s]:\n", w.section))
	for _, f := range fields {
		sb.WriteString(fmt.Sprintf("  %s — %s\n", f.Key, f.Description))
	}
	sb.WriteString("\nWhich key?")
	w.step = 1
	return sb.String(), false
}

func (w *configSetWizard) handleKey(text string) (string, bool) {
	if text == "" {
		return "Key cannot be empty. Try again:", false
	}

	// Look up as section.key.
	lookup := w.section + "." + text
	field, ok := w.deps.LookupFn(lookup)
	if !ok {
		fields := w.deps.FieldsInSection(w.section)
		var keys []string
		for _, f := range fields {
			keys = append(keys, f.Key)
		}
		return fmt.Sprintf("Unknown key %q in [%s]. Available: %s", text, w.section, strings.Join(keys, ", ")), false
	}

	w.key = field.Key
	w.field = field

	// Build the target.
	if w.section == "agent" {
		w.target = config.SetTarget{Section: "agents", AgentID: w.deps.AgentID, Key: w.key}
	} else {
		w.target = config.SetTarget{Section: w.section, Key: w.key}
	}

	typeHint := fieldTypeHint(field.Type)
	if hint := field.ConstraintHint(); hint != "" {
		typeHint += ", " + hint
	}

	// Look up the effective (running) value, which includes defaults.
	currentHint := "not set"
	if w.deps.EffectiveValueFn != nil {
		if v := w.deps.EffectiveValueFn(w.section, w.key); v != "" {
			currentHint = v
		}
	}

	w.step = 2
	return fmt.Sprintf("[%s] %s (%s)\n%s\nCurrent: %s\nNew value (enter /stop to cancel):", w.section, w.key, typeHint, field.Description, currentHint), false
}

func (w *configSetWizard) handleValue(text string) (string, bool) {
	if text == "" {
		return "Value cannot be empty. Try again:", false
	}

	formatted, err := formatAndValidateValue(w.field, text)
	if err != nil {
		return fmt.Sprintf("Invalid value: %s. Try again:", err), false
	}

	oldValue, err := w.deps.SetInFileFn(w.deps.ConfigPath, w.target, formatted)
	if err != nil {
		return fmt.Sprintf("Failed to set: %s", err), true
	}

	return formatSetResult(w.section, w.key, formatted, oldValue, w.deps.liveOutcome(w.field, w.target)), true
}

// ConfigSetDirect handles the direct /config set section.key=value form.
func ConfigSetDirect(deps ConfigSetDeps, args string) (string, error) {
	// Parse section.key=value
	eqIdx := strings.Index(args, "=")
	if eqIdx < 0 {
		return "", fmt.Errorf("expected section.key=value format")
	}

	path := strings.TrimSpace(args[:eqIdx])
	rawValue := strings.TrimSpace(args[eqIdx+1:])

	if path == "" || rawValue == "" {
		return "", fmt.Errorf("expected section.key=value format")
	}

	if !strings.Contains(path, ".") {
		return "", fmt.Errorf("expected section.key format (e.g. defaults.model)")
	}

	// Look up the WHOLE path first — LookupFn matches Section+"."+Key as one
	// string, where Key itself may embed further dots (nested structs, or a
	// map-typed section's arbitrary user-defined key, e.g. "groups.calls.foo").
	// So section/key must be derived FROM the successful match, not by
	// blindly splitting path at its first dot — a map-typed section like
	// "groups.calls" or "system.webhooks" IS itself dotted, and a naive
	// first-dot split would misfile the write (see MapFieldSpec doc in
	// internal/config/fields.go for the concrete corruption risk this avoids).
	field, ok := deps.LookupFn(path)
	if !ok {
		return "", fmt.Errorf("unknown config field %q. Use /config set (bare) for interactive mode", path)
	}
	section, key := field.Section, field.Key

	formatted, err := formatAndValidateValue(field, rawValue)
	if err != nil {
		return "", err
	}

	var target config.SetTarget
	if section == "agent" {
		target = config.SetTarget{Section: "agents", AgentID: deps.AgentID, Key: key}
	} else {
		target = config.SetTarget{Section: section, Key: key}
	}

	oldValue, err := deps.SetInFileFn(deps.ConfigPath, target, formatted)
	if err != nil {
		return "", err
	}

	return formatSetResult(section, key, formatted, oldValue, deps.liveOutcome(field, target)), nil
}

// formatSetResult is the reply to a successful set: the change line, then
// the live-apply outcome line from liveOutcome.
func formatSetResult(section, key, formatted, oldValue, outcome string) string {
	return formatSetLine(section+"."+key, formatted, oldValue) + "\n" + outcome
}

// Reply lines for the live-apply outcome of a /config write. Every
// "takes effect at restart" reply starts with restartLinePrefix.
const (
	appliedLiveLine   = "Applied live."
	restartLinePrefix = "Restart to take effect"
)

// liveOutcome runs the live applier for a key the caller has JUST written
// (only call it after a successful write) and returns the reply's last line,
// stating what actually happened (#3243):
//   - a restart-only field: "Restart to take effect." whatever the applier
//     says (its call still leaves the gateway's log line);
//   - the applier failed: the restart line with the error — the file holds
//     the value, the running process does not;
//   - no live applier for a hot-tagged key: the restart line, saying so;
//   - applied: "Applied live.".
//
// With no LiveApplyFn wired, the field's NeedsRestart decides alone.
func (d ConfigSetDeps) liveOutcome(field config.ConfigField, target config.SetTarget) string {
	if d.LiveApplyFn == nil {
		if field.NeedsRestart {
			return restartLinePrefix + "."
		}
		return appliedLiveLine
	}
	live, err := d.LiveApplyFn(target)
	switch {
	case field.NeedsRestart:
		return restartLinePrefix + "."
	case err != nil:
		return fmt.Sprintf("%s: written to foci.toml, but the live apply failed: %v", restartLinePrefix, err)
	case !live:
		return restartLinePrefix + ": written to foci.toml, but this key does not apply live."
	}
	return appliedLiveLine
}

// formatAndValidateValue is the one source of truth for every set form's
// value contract (wizard, direct, per-agent): format the raw text for the
// field's TOML type first, then run the field's constraints on the raw
// text. Callers render the error their own way; the checks and their
// order never diverge.
func formatAndValidateValue(field config.ConfigField, rawValue string) (string, error) {
	formatted, err := config.FormatTOMLValue(rawValue, field.Type)
	if err != nil {
		return "", err
	}
	if err := field.ValidateValue(rawValue); err != nil {
		return "", err
	}
	return formatted, nil
}

// formatSetLine renders the confirmation line both set forms share: the
// field's name (as the user addresses it), the new value, and the old value
// when there was one.
func formatSetLine(name, formatted, oldValue string) string {
	if oldValue != "" {
		return fmt.Sprintf("Set %s = %s (was %s)", name, formatted, oldValue)
	}
	return fmt.Sprintf("Set %s = %s", name, formatted)
}

func fieldTypeHint(ft config.FieldType) string {
	switch ft {
	case config.FieldString:
		return "string"
	case config.FieldInt:
		return "integer"
	case config.FieldFloat:
		return "float"
	case config.FieldBool:
		return "bool"
	case config.FieldDuration:
		return "duration, e.g. 5m, 30s, 1h"
	case config.FieldSchedule:
		return "clock time or duration, e.g. 04:00, 20h"
	case config.FieldClock:
		return "clock time, e.g. 08:00"
	}
	return "value"
}
