// Package stoprule is the rule engine behind foci's Claude Code Stop hook
// (#2089). A stop rule catches a turn that ends with a reply it should not
// end with: when the turn's final assistant text matches the rule, the hook
// blocks the stop and hands the rule's reason to the agent, which then
// continues the turn.
//
// A rule is data: a name, one or more regexes matched against the final
// assistant text, an optional when-check (a bash script that decides whether
// the match really counts, see Evaluate) and a reason. The engine adds no
// condition of its own (#3454): a rule about work announced but not started
// has to look for the work in its when-check. There are no preinstalled
// rules. Rules come
// from two config layers, merged by name like pretool rules (#3124): the
// global [[cc_backend.stop_rules]] for every CC-backed agent, then the
// agent's [[agents.backend_config.stop_rules]], whose entry for a name gives
// only the fields it changes (e.g. enabled = false to switch a global rule
// off for one agent).
//
// The check can block at most once per turn: CC sets stop_hook_active on
// the Stop that follows a block, and the hook always allows that one.
//
// Like pretool, the package stays light because it is linked into the
// foci-cc-hook helper: it imports only the stdlib and pretool, whose Patterns
// type and when-check runner it shares.
package stoprule

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"foci/internal/delegator/pretool"
)

// DefaultReason is used when a rule gives no reason. It knows nothing of what
// the rule is for, so it names the rule and the text it matched.
const DefaultReason = `Your reply says "{match}", which the stop rule {name} does not allow at the end of a turn. ` +
	"Put that right, then finish."

// Placeholders in a reason: the matched text, and the rule's name.
const (
	MatchPlaceholder = "{match}"
	NamePlaceholder  = "{name}"
)

// Rule is one Stop rule. The same struct is the TOML config shape
// ([[cc_backend.stop_rules]] and [[agents.backend_config.stop_rules]]) and
// the JSON wire shape handed to the hook binary. A new field needs a line in
// overlay, or a later layer cannot change it.
//
// New keys here follow the hot-reload rule at the top of
// internal/config/types.go (#2603): hot:"<when>" tag + live read + applier.
type Rule struct {
	Name string `toml:"name" json:"name"`
	// Text holds regexes matched against the turn's final assistant text;
	// any one may match. Write (?i) for a case-insensitive pattern.
	Text pretool.Patterns `toml:"text"    json:"text"`
	// When is a bash script run once the text matches; the rule applies iff
	// it exits 0. See Evaluate for what it gets.
	When    string `toml:"when"    json:"when,omitempty"`
	Reason  string `toml:"reason"  json:"reason,omitempty"`
	Enabled *bool  `toml:"enabled" json:"-"`
}

// ValidateLayer checks one config layer's rules: every rule needs a unique
// name, every pattern it gives must be non-empty and compile, and a
// when-check must parse as bash. A layer may
// leave text out (an override of a rule an earlier layer defines); whether
// the merged rule has text is checked by Resolve.
func ValidateLayer(rules []Rule) error {
	seen := map[string]bool{}
	for i, r := range rules {
		if r.Name == "" {
			return fmt.Errorf("stop_rules[%d]: name is required", i)
		}
		if seen[r.Name] {
			return fmt.Errorf("stop_rules %q: duplicate name", r.Name)
		}
		seen[r.Name] = true
		for _, pat := range r.Text {
			if pat == "" {
				return fmt.Errorf("stop_rules %q: text: empty pattern matches every reply", r.Name)
			}
			if _, err := regexp.Compile(pat); err != nil {
				return fmt.Errorf("stop_rules %q: text: %w", r.Name, err)
			}
		}
		if r.When != "" {
			if err := pretool.ValidateWhen(r.When); err != nil {
				return fmt.Errorf("stop_rules %q: %w", r.Name, err)
			}
		}
	}
	return nil
}

// Resolve merges layers by name (a later layer overrides an earlier one
// field by field: text, when, reason and enabled each only when set), drops
// disabled rules, and returns the enabled rules in first-seen order. A rule
// the merge leaves unusable (no text, or a pattern that fails validation) is
// returned in skipped with the reason instead of failing the whole set,
// matching pretool.Resolve.
func Resolve(layers ...[]Rule) (rules []Rule, skipped []string) {
	var order []string
	byName := map[string]Rule{}
	for _, layer := range layers {
		for _, r := range layer {
			prev, ok := byName[r.Name]
			if !ok {
				order = append(order, r.Name)
				byName[r.Name] = r
				continue
			}
			byName[r.Name] = overlay(prev, r)
		}
	}
	for _, name := range order {
		r := byName[name]
		if r.Enabled != nil && !*r.Enabled {
			continue
		}
		if err := ValidateLayer([]Rule{r}); err != nil {
			skipped = append(skipped, err.Error())
			continue
		}
		if len(r.Text) == 0 {
			skipped = append(skipped, fmt.Sprintf("stop_rules %q: text is required", name))
			continue
		}
		rules = append(rules, r)
	}
	return rules, skipped
}

// overlay applies the fields over sets onto base.
func overlay(base, over Rule) Rule {
	if over.Text != nil {
		base.Text = over.Text
	}
	if over.When != "" {
		base.When = over.When
	}
	if over.Reason != "" {
		base.Reason = over.Reason
	}
	if over.Enabled != nil {
		base.Enabled = over.Enabled
	}
	return base
}

// matches returns the distinct texts r's patterns match in text, pattern by
// pattern. A pattern that fails to compile never matches (Resolve already
// rejected it; this guards a hand-edited environment).
func (r *Rule) matches(text string) []string {
	var out []string
	for _, pat := range r.Text {
		re, err := regexp.Compile(pat)
		if err != nil {
			continue
		}
		for _, m := range re.FindAllString(text, -1) {
			if !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
	}
	return out
}

// reasonFor renders r's block reason for the text it matched.
func (r *Rule) reasonFor(match string) string {
	reason := r.Reason
	if reason == "" {
		reason = DefaultReason
	}
	return strings.NewReplacer(
		MatchPlaceholder, Excerpt(match, maxMatchInReason),
		NamePlaceholder, r.Name,
	).Replace(reason)
}

// maxMatchInReason caps the matched text quoted back in a reason.
const maxMatchInReason = 120

// Excerpt collapses whitespace in s and caps it at about max bytes (never
// splitting a UTF-8 sequence), marking a cut.
func Excerpt(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= max {
		return s
	}
	for max > 0 && !utf8.RuneStart(s[max]) {
		max--
	}
	return s[:max] + "…"
}

// Encode serialises rules for the hook command line (base64url JSON, free of
// shell metacharacters).
func Encode(rules []Rule) (string, error) {
	body, err := json.Marshal(rules)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(body), nil
}

// Decode is Encode's inverse.
func Decode(s string) ([]Rule, error) {
	body, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	var rules []Rule
	if err := json.Unmarshal(body, &rules); err != nil {
		return nil, err
	}
	return rules, nil
}
