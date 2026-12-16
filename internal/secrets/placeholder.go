package secrets

import "strings"

// placeholderValues are values people put in secrets.toml to mean "no secret
// here" — a keyless local endpoint, a field not filled in yet. Redacting them
// would rewrite ordinary text: [local] api_key = "none" turned every "none" in
// a downloaded dictionary into "[REDACTED]" ("cannoneer" became
// "can[REDACTED]er", #3461). Redaction ignores a value on this list; the
// secret still resolves to it for {{secret:...}} use. Compared lowercased and
// trimmed. Dick's ruling (2026-12-15): "Ignore a short list of dummy secret
// values, like none n/a unset etc".
var placeholderValues = map[string]bool{
	"":            true,
	"none":        true,
	"null":        true,
	"nil":         true,
	"n/a":         true,
	"na":          true,
	"unset":       true,
	"undefined":   true,
	"empty":       true,
	"changeme":    true,
	"change-me":   true,
	"change_me":   true,
	"placeholder": true,
	"dummy":       true,
	"todo":        true,
	"tbd":         true,
	"xxx":         true,
	"xxxx":        true,
	"-":           true,
}

// IsPlaceholderValue reports whether v is a dummy value ("none", "n/a",
// "unset", ...) that no redactor should scrub (#3461).
func IsPlaceholderValue(v string) bool {
	return placeholderValues[strings.ToLower(strings.TrimSpace(v))]
}
