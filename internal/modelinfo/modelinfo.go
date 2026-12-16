// Package modelinfo provides a single registry of model attributes (context
// window, capabilities, pricing). Other packages delegate to this leaf
// package instead of maintaining their own copies.
package modelinfo

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// syntheticModel is CC's sentinel model name for a zero-cost no-op /
// session-limit turn. It carries no real pricing, so it is priced at $0 and must
// never trip the unpriced-model warning. Kept as a local literal (rather than
// importing the ccstream constant) because modelinfo is a leaf package.
const syntheticModel = "<synthetic>"

// IsSynthetic reports whether model is CC's zero-cost synthetic sentinel.
func IsSynthetic(model string) bool { return model == syntheticModel }

// UnpricedModelHook, if set, is invoked once per distinct model that resolves
// to no rate group (no history row and no family match), so its calls are
// unpriced. There is no guessed fallback rate any more (#2111 R9): an unknown
// model's cost is unknown, and says so. Wired at startup to a log warning. A hook rather than a direct log call because
// modelinfo is a leaf package and internal/log imports it.
var UnpricedModelHook func(model string)

var (
	unpricedMu   sync.Mutex
	unpricedSeen = map[string]bool{}
)

func noteUnpriced(bare string) {
	if UnpricedModelHook == nil {
		return
	}
	unpricedMu.Lock()
	first := !unpricedSeen[bare]
	unpricedSeen[bare] = true
	unpricedMu.Unlock()
	if first {
		UnpricedModelHook(bare)
	}
}

// FamilyPricedModelHook, if set, is invoked once per distinct bare id that
// resolves to pricing via familyCanonicalLeaf — i.e. no exact
// registry row for this version, but it inherited its family canonical's
// rates. This is silent-by-design the rest of the time (a new version
// usually DOES match its family), but a version whose true rates diverge from
// the family's — a cheaper cache-read tier, a repriced tier — goes unnoticed
// until the #1674 divergence warning happens to fire on real backend-costed
// traffic, or (if the model is never exercised, or is API-mode with no
// backend-reported cost) not at all. Wired at startup to a log warning so the
// inheritance is visible on the FIRST priced call, not eventually.
var FamilyPricedModelHook func(model string)

var (
	familyPricedMu   sync.Mutex
	familyPricedSeen = map[string]bool{}
)

func noteFamilyPriced(bare string) {
	if FamilyPricedModelHook == nil {
		return
	}
	familyPricedMu.Lock()
	first := !familyPricedSeen[bare]
	familyPricedSeen[bare] = true
	familyPricedMu.Unlock()
	if first {
		FamilyPricedModelHook(bare)
	}
}

// AmbiguousModelHook, if set, is invoked once per distinct leaf id whose lookup
// had to fall back to a deterministic pick among a genuine collision (two
// entries under the same leaf that the input couldn't disambiguate by dev or
// provider). Wired at startup to a log warning so a real collision surfaces.
var AmbiguousModelHook func(bare string)

var (
	ambiguousMu   sync.Mutex
	ambiguousSeen = map[string]bool{}
)

func noteAmbiguous(bare string) {
	if AmbiguousModelHook == nil {
		return
	}
	ambiguousMu.Lock()
	first := !ambiguousSeen[bare]
	ambiguousSeen[bare] = true
	ambiguousMu.Unlock()
	if first {
		AmbiguousModelHook(bare)
	}
}

// Model holds the static attributes of a model.
type Model struct {
	Provider      string // provider qualifier / API host (e.g. "openrouter", "zai-coding-plan")
	Dev           string // model author/vendor slug (e.g. "moonshotai", "anthropic"); the segment OpenRouter puts before the model id. Distinct from Provider (the API host).
	ContextWindow int    // tokens
	Effort        bool   // supports output_config.effort
	Thinking      bool   // supports thinking (adaptive/enabled)
	Speed         bool   // supports fast mode (speed: "fast")
	Caching       bool   // supports explicit, TTL-bounded prompt caching that keepalive pings warm
	// Rates is the model's price per token class (#2111 R1): USD per million
	// for an mtok class, per request for an each class (see ClassUnit). A class
	// absent here has no published rate, so a call billed in it is unpriced —
	// never priced at a silent $0. Built by Prices.Rates, the one place the
	// sources' named figures are normalised into classes.
	Rates map[Class]float64
	// Tiers are prompt-size price schedules, ascending by MinPromptTokens (see
	// Tier). Empty for a model priced the same at every prompt size.
	Tiers []Tier
}

// Tier is a prompt-size price schedule (#2240): a call whose prompt — the sum
// of its in-context classes, PromptTokens — is OVER MinPromptTokens is priced
// wholly at Rates instead of the model's base Rates. "Over" is strict, as the
// pricing pages word it ("prompts over 100,000 tokens"). A call takes the
// highest tier it exceeds. The tier is chosen per CALL: a sum of calls (a
// remainder, a solver window) has no single prompt size and prices at base.
type Tier struct {
	MinPromptTokens int
	Rates           map[Class]float64
}

// tierFor returns the MinPromptTokens of the highest tier prompt is over, or 0
// (the base rates) when it is over none.
func (m Model) tierFor(prompt int) int {
	tier := 0
	for _, t := range m.Tiers {
		if prompt > t.MinPromptTokens {
			tier = t.MinPromptTokens
		}
	}
	return tier
}

// ratesForTier returns the rates m prices tier at: its base Rates for 0, else
// that tier's, or nil when m has no such tier (every class then unpriced).
func (m Model) ratesForTier(tier int) map[Class]float64 {
	if tier == 0 {
		return m.Rates
	}
	for _, t := range m.Tiers {
		if t.MinPromptTokens == tier {
			return t.Rates
		}
	}
	return nil
}

// equal reports whether two Models carry the same attributes and rates. Model
// holds a map, so == no longer compiles; the punctuation-fold duplicate check
// needs value equality.
func (m Model) equal(o Model) bool {
	return m.Provider == o.Provider && m.Dev == o.Dev &&
		m.ContextWindow == o.ContextWindow &&
		m.Effort == o.Effort && m.Thinking == o.Thinking &&
		m.Speed == o.Speed && m.Caching == o.Caching &&
		maps.Equal(m.Rates, o.Rates) &&
		slices.EqualFunc(m.Tiers, o.Tiers, func(a, b Tier) bool {
			return a.MinPromptTokens == b.MinPromptTokens && maps.Equal(a.Rates, b.Rates)
		})
}

// registry maps bare model IDs to provider→Model maps. The "" provider key is
// the providerless/default entry; all built-in entries use "openrouter" (the
// sole-provider fallback means any lookup matches regardless of provider).
// Populated from models.jsonl at init. Guarded by registryMu.
var registry = map[string]map[string]Model{}

// modelFieldsKnown records, per registry row, which of the optional
// capability/context fields the source JSONL row actually SET explicitly —
// as opposed to a Go zero value (false / 0) that really means "the JSON key
// was absent". This distinction matters only for the punctuation-fold retry
// (see punctuationPick / punctuationPickAsOf, #1966/#1969): OpenRouter-synced
// rows routinely omit effort/thinking/speed/caching (and sometimes
// context_window) entirely, while the hand-added rows that share the same
// version under a different spelling are exactly the ones that carry those
// fields. Folding punctuation to find a PRICE must not let a field-sparse
// row's absent-therefore-false values silently overwrite what the family
// fallback would otherwise have supplied for the CAPABILITY fields.
//
// A plain bool can't tell "explicitly false" from "absent" once parsed — see
// jsonlEntry, which uses *bool for these four fields specifically so
// parseModelsJSONL can tell nil (absent) from a real false apart. models.jsonl
// has never actually written an explicit "false" for any of these (checked:
// zero occurrences of "effort":false/"thinking":false/"speed":false/
// "caching":false in the file today) but the pointer distinction is kept
// so a future row that DOES write an explicit false is honoured rather than
// silently misread as "unknown, use the family default".
type modelFieldsKnown struct {
	ContextWindow bool
	Effort        bool
	Thinking      bool
	Speed         bool
	Caching       bool
}

// fullyKnown marks every field as explicitly set — used for Register()
// entries (config overrides / live-apply), which are always caller-supplied
// in full and must never be back-filled with a family fallback via the
// punctuation-fold merge.
var fullyKnown = modelFieldsKnown{ContextWindow: true, Effort: true, Thinking: true, Speed: true, Caching: true}

// knownFields is registry's parallel "which fields are real" map, keyed the
// same way (bare id → provKey). Guarded by registryMu, same as registry.
var knownFields = map[string]map[string]modelFieldsKnown{}

// builtInKnownFields mirrors builtIn for knownFields, so ResetToBuiltIn
// restores both together.
var builtInKnownFields = map[string]map[string]modelFieldsKnown{}

// builtInData is the raw embedded model pricing data, parsed at init.
//
//go:embed models.jsonl
var builtInData []byte

// jsonlEntry is the JSON representation of a model entry in models.jsonl.
// It maps directly to the Model struct; the Comment field is informational
// only and not stored in the registry.
type jsonlEntry struct {
	ID            string `json:"id"`
	Provider      string `json:"provider"`
	Dev           string `json:"dev,omitempty"`
	ContextWindow int    `json:"context_window,omitempty"`
	// Effort/Thinking/Speed/Caching are *bool (not bool) so parseModelsJSONL can
	// tell "the JSON key was absent" (nil) apart from "explicitly false" — see
	// modelFieldsKnown for why that distinction matters.
	Effort          *bool   `json:"effort,omitempty"`
	Thinking        *bool   `json:"thinking,omitempty"`
	Speed           *bool   `json:"speed,omitempty"`
	Caching         *bool   `json:"caching,omitempty"`
	InputPer1M      float64 `json:"input_per_1m,omitempty"`
	OutputPer1M     float64 `json:"output_per_1m,omitempty"`
	CacheReadPer1M  float64 `json:"cache_read_per_1m,omitempty"`
	CacheWritePer1M float64 `json:"cache_write_per_1m,omitempty"`
	// Extended pricing + quality captured by sync-modelinfo. Of these,
	// cache_write_1h_per_1m, internal_reasoning_per_1m and web_search_per_call
	// (#1913) are priced (see Prices.Rates); the rest are parsed so the parser
	// documents the full schema.
	CacheWrite1hPer1M      float64 `json:"cache_write_1h_per_1m,omitempty"`
	InternalReasoningPer1M float64 `json:"internal_reasoning_per_1m,omitempty"`
	WebSearchPerCall       float64 `json:"web_search_per_call,omitempty"`
	// SessionSecondPrice is USD per second a realtime voice session is open
	// (#3465, a hand-added row: Fish's realtime-1-mini at $1.20 per hour).
	SessionSecondPrice float64          `json:"session_second_price,omitempty"`
	ImagePrice         float64          `json:"image_price,omitempty"`
	AudioPrice         float64          `json:"audio_price,omitempty"`
	PriceTiers         []jsonlPriceTier `json:"price_tiers,omitempty"`
	IntelligenceIndex  float64          `json:"intelligence_index,omitempty"`
	// Fetched (UTC date the pricing was last confirmed against OpenRouter) and
	// Comment are informational provenance only — not stored in the registry.
	Fetched string `json:"fetched,omitempty"`
	Comment string `json:"comment,omitempty"`
}

// jsonlPriceTier mirrors a prompt-size price schedule in models.jsonl
// (OpenRouter's synced tiers, and hand-added rows such as claude-haiku-5-5).
// parseModelsJSONL turns each into a Tier.
type jsonlPriceTier struct {
	MinPromptTokens   int     `json:"min_prompt_tokens"`
	InputPer1M        float64 `json:"input_per_1m,omitempty"`
	OutputPer1M       float64 `json:"output_per_1m,omitempty"`
	CacheReadPer1M    float64 `json:"cache_read_per_1m,omitempty"`
	CacheWritePer1M   float64 `json:"cache_write_per_1m,omitempty"`
	CacheWrite1hPer1M float64 `json:"cache_write_1h_per_1m,omitempty"`
}

// registryMu guards registry. RLock for reads (accessors), Lock for writes
// (Register, ResetToBuiltIn via live-apply).
var registryMu sync.RWMutex

// builtIn is a deep snapshot of the registry taken at init from models.jsonl,
// so live-apply can ResetToBuiltIn and re-apply config overrides from scratch.
var builtIn = map[string]map[string]Model{}

// historyRow is one models.jsonl row for a given (id, provider) key, kept for
// as-of-time price lookups (see `history` below). fetched="" (a pre-history
// baseline row) sorts before every real date and is treated as "in effect
// since before any recorded history".
type historyRow struct {
	fetched string
	model   Model
	// known is model's modelFieldsKnown — see that type's doc. Carried per-row
	// (not just per latest-registry-row) so an as-of lookup that lands on an
	// older row still knows which of ITS fields were real vs absent.
	known modelFieldsKnown
}

// history maps bare model ID → provider → that (id,provider)'s rows in
// ASCENDING fetched order (ties broken by original file/append order — see
// parseModelsJSONL). Kept alongside `registry` (which only retains the LATEST
// row) so RatesAsOf/CostAsOf can reconstruct the price that was actually in
// effect at an arbitrary past timestamp — e.g. re-deriving the live-estimated
// cost of a session logged days ago after models.jsonl has since recorded a
// newer price for that model (foci_todo #1407, point 4: price the call using
// the rate effective AT THE REQUEST'S TIME, not today's latest rate).
//
// GRANULARITY CAVEAT (flagged deliberately, not hidden — see notes-1407.md):
// `fetched` is a DATE (YYYY-MM-DD), not a timestamp, and it records when
// sync-modelinfo OBSERVED a price, not when the price actually changed. Two
// price changes on the same calendar day cannot be told apart, and a request
// that landed inside the gap between two sync runs is priced at the nearest
// PRECEDING observation — the best available approximation from the data
// that exists today, not a guarantee of the exact historical price.
var history = map[string]map[string][]historyRow{}
var historyMu sync.RWMutex

// builtInHistory is a deep snapshot of `history` taken at init, mirroring
// `builtIn` for `registry` — so ResetToBuiltIn restores both together.
var builtInHistory = map[string]map[string][]historyRow{}

// builtInRejected holds the rows of the embedded models.jsonl that the loader
// skipped (#2583). foci-gw logs one warning per row at startup; modelinfo is a
// leaf package and cannot log itself, and init runs before any logger exists.
var builtInRejected []RejectedRow

// BuiltInRejected returns the embedded models.jsonl rows that were skipped at
// load, in file order. Empty for a clean file (the repository's file is kept
// clean by TestEmbeddedModelsJSONLHasNoRejectedRows).
func BuiltInRejected() []RejectedRow { return slices.Clone(builtInRejected) }

func init() {
	// A rejected row is SKIPPED, not fatal (Dick 2026-10-28, #2583): one bad
	// row used to panic every binary that imports this package.
	reg, hist, known, rejected := parseModelsJSONL(builtInData)
	builtInRejected = rejected
	registry = reg
	history = hist
	knownFields = known

	// Snapshot for ResetToBuiltIn.
	for k, v := range registry {
		builtIn[k] = map[string]Model{}
		for pk, pv := range v {
			builtIn[k][pk] = pv
		}
	}
	for k, v := range history {
		builtInHistory[k] = map[string][]historyRow{}
		for pk, pv := range v {
			rows := make([]historyRow, len(pv))
			copy(rows, pv)
			builtInHistory[k][pk] = rows
		}
	}
	for k, v := range knownFields {
		builtInKnownFields[k] = map[string]modelFieldsKnown{}
		for pk, pv := range v {
			builtInKnownFields[k][pk] = pv
		}
	}
}

// parseModelsJSONL parses the append-only models.jsonl into BOTH the
// latest-only `registry` (used by Lookup/Cost) and the full `history` per
// (id, provider) (used by ResolveRateModel/RatesAsOf/CostAsOf) — one pass, one source of
// truth, rather than parsing the file twice. models.jsonl is a HISTORY: a
// model may have several rows over time, each stamped with the `fetched` date
// it was observed. Only the LATEST row per (id, provider) populates
// `registry` — max `fetched`, with later file position breaking ties (append
// order), and an empty `fetched` (pre-history baseline rows) treated as
// oldest. `history` retains every row (sorted ascending by `fetched`) for the
// as-of lookups. Factored out of init for testability.
//
// A row checkRow rejects is left out and reported in `rejected` (file order);
// every other row loads exactly as if the rejected lines were absent from the
// file — including the good rows of a model that also had a bad one (Dick
// 2026-10-28, #2583). rejected is nil for a clean file.
func parseModelsJSONL(data []byte) (registry map[string]map[string]Model, history map[string]map[string][]historyRow, known map[string]map[string]modelFieldsKnown, rejected []RejectedRow) {
	registry = map[string]map[string]Model{}
	history = map[string]map[string][]historyRow{}
	known = map[string]map[string]modelFieldsKnown{}
	// fetchedAt[id][provider] = the `fetched` of the row currently stored in
	// `registry`, so we only overwrite with a same-or-newer one.
	fetchedAt := map[string]map[string]string{}
	for i, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		e, reason := checkRow(line)
		if reason != "" {
			rejected = append(rejected, RejectedRow{Line: i + 1, ID: e.ID, Text: line, Reason: reason})
			continue
		}
		provider := strings.ToLower(e.Provider)
		id := strings.ToLower(e.ID)
		dev := strings.ToLower(e.Dev)
		key := provKey(provider, dev)
		m := Model{
			Provider:      provider,
			Dev:           dev,
			ContextWindow: e.ContextWindow,
			Effort:        e.Effort != nil && *e.Effort,
			Thinking:      e.Thinking != nil && *e.Thinking,
			Speed:         e.Speed != nil && *e.Speed,
			Caching:       e.Caching != nil && *e.Caching,
			Rates: Prices{
				Input:             e.InputPer1M,
				Output:            e.OutputPer1M,
				CacheRead:         e.CacheReadPer1M,
				CacheWrite5m:      e.CacheWritePer1M,
				CacheWrite1h:      e.CacheWrite1hPer1M,
				InternalReasoning: e.InternalReasoningPer1M,
				WebSearch:         e.WebSearchPerCall,
				SessionSecond:     e.SessionSecondPrice,
			}.Rates(),
		}
		for _, pt := range e.PriceTiers {
			m.Tiers = append(m.Tiers, Tier{
				MinPromptTokens: pt.MinPromptTokens,
				// A tier publishes token rates only; reasoning and web search
				// follow the row's, through the same normalisation as base.
				Rates: Prices{
					Input:             pt.InputPer1M,
					Output:            pt.OutputPer1M,
					CacheRead:         pt.CacheReadPer1M,
					CacheWrite5m:      pt.CacheWritePer1M,
					CacheWrite1h:      pt.CacheWrite1hPer1M,
					InternalReasoning: e.InternalReasoningPer1M,
					WebSearch:         e.WebSearchPerCall,
				}.Rates(),
			})
		}
		slices.SortFunc(m.Tiers, func(a, b Tier) int { return a.MinPromptTokens - b.MinPromptTokens })
		fieldsKnown := modelFieldsKnown{
			ContextWindow: e.ContextWindow != 0,
			Effort:        e.Effort != nil,
			Thinking:      e.Thinking != nil,
			Speed:         e.Speed != nil,
			Caching:       e.Caching != nil,
		}

		if history[id] == nil {
			history[id] = map[string][]historyRow{}
		}
		history[id][key] = append(history[id][key], historyRow{fetched: e.Fetched, model: m, known: fieldsKnown})

		if registry[id] == nil {
			registry[id] = map[string]Model{}
			known[id] = map[string]modelFieldsKnown{}
			fetchedAt[id] = map[string]string{}
		}
		// `fetched` is a YYYY-MM-DD date, so lexical compare is chronological;
		// "" (baseline) precedes any real date. >= lets a later line win ties.
		// Keyed by (provider, dev): two models can share a leaf id under the
		// same provider with different devs (a genuine collision), so the
		// latest-row dedup must not collapse them onto each other.
		if _, has := registry[id][key]; has && e.Fetched < fetchedAt[id][key] {
			continue // an older historical row — keep the newer one already stored
		}
		registry[id][key] = m
		known[id][key] = fieldsKnown
		fetchedAt[id][key] = e.Fetched
	}

	// history is appended in FILE order above, which is normally also
	// ascending-by-fetched (sync-modelinfo's writeJSONL sorts the file that
	// way) — but nothing enforces that invariant on a hand-edited or
	// hand-constructed models.jsonl, and rowAsOf's scan assumes
	// ascending order. Sort explicitly (stable, so same-date rows keep their
	// file-order tie-break) rather than trust the input's order.
	for _, byProvider := range history {
		for provider, rows := range byProvider {
			sort.SliceStable(rows, func(i, j int) bool { return rows[i].fetched < rows[j].fetched })
			byProvider[provider] = rows
		}
	}
	return registry, history, known, rejected
}

// RejectedRow is one models.jsonl line the loader refuses (#2583).
type RejectedRow struct {
	Line   int    // 1-based line number in the file
	ID     string // the row's id; "" when the line has none or is not valid JSON
	Text   string // the line itself
	Reason string
}

// String names the row by its id, or by its line when it has no id.
func (r RejectedRow) String() string {
	if r.ID != "" {
		return fmt.Sprintf("models.jsonl line %d (id %q): %s", r.Line, r.ID, r.Reason)
	}
	text := r.Text
	if len(text) > 120 {
		text = text[:120] + "…"
	}
	return fmt.Sprintf("models.jsonl line %d (%s): %s", r.Line, text, r.Reason)
}

// checkRow is THE definition of an acceptable models.jsonl row: the loader
// (parseModelsJSONL) and scripts/sync-modelinfo (via ValidateModelsJSONL) both
// judge rows here, so a rule added here binds the sync with no change to it
// (#2583). It returns the decoded entry and "" for an accepted row, or a
// non-empty reason for a rejected one (the entry is then best-effort: its ID
// is set when the JSON decoded).
func checkRow(line string) (jsonlEntry, string) {
	var e jsonlEntry
	if err := json.Unmarshal([]byte(line), &e); err != nil {
		return jsonlEntry{}, fmt.Sprintf("not valid JSON: %v", err)
	}
	if e.ID == "" {
		return e, "entry has no id"
	}
	for _, pt := range e.PriceTiers {
		if pt.MinPromptTokens <= 0 {
			return e, fmt.Sprintf("price tier min_prompt_tokens must be > 0, got %d", pt.MinPromptTokens)
		}
	}
	return e, ""
}

// ValidateModelsJSONL returns every row of a models.jsonl file that modelinfo
// would reject at load (and skip), in file order; nil when the file is clean.
// scripts/sync-modelinfo calls it before committing, so the sync and the
// loader share one definition of "rejected".
// It runs the loader itself, so "rejected" cannot drift from what loads.
func ValidateModelsJSONL(data []byte) []RejectedRow {
	_, _, _, rejected := parseModelsJSONL(data)
	return rejected
}

// Register adds or overrides a registry entry. Called at startup from
// config-loaded [[modelinfo]] sections, and at runtime from live-apply.
// provider may be "" for a providerless (default) entry.
func Register(provider, modelID string, m Model) {
	provider = strings.ToLower(provider)
	modelID = strings.ToLower(stripDateSuffix(modelID))
	m.Provider = provider
	m.Dev = strings.ToLower(m.Dev)
	key := provKey(provider, m.Dev)
	registryMu.Lock()
	if registry[modelID] == nil {
		registry[modelID] = map[string]Model{}
	}
	registry[modelID][key] = m
	// A Register call is always caller-supplied in full (config override /
	// live-apply) — mark every field known so a later punctuation-fold match
	// (#1966/#1969) never back-fills it with a family default it doesn't need.
	if knownFields[modelID] == nil {
		knownFields[modelID] = map[string]modelFieldsKnown{}
	}
	knownFields[modelID][key] = fullyKnown
	registryMu.Unlock()

	// Also append to `history` so an as-of lookup made after this call sees
	// the override — stamped with today's date ("in effect from now on").
	// Config overrides/live-apply have no natural historical `fetched` of
	// their own, so "the day it was registered" is the best available anchor.
	historyMu.Lock()
	if history[modelID] == nil {
		history[modelID] = map[string][]historyRow{}
	}
	today := time.Now().UTC().Format("2006-01-02")
	history[modelID][key] = append(history[modelID][key], historyRow{fetched: today, model: m, known: fullyKnown})
	historyMu.Unlock()
}

// Lookup returns the model attributes for the given provider and model ID and
// whether it exists. Tries a provider-specific entry first, then falls back to
// the providerless ("") entry.
func Lookup(provider, modelID string) (Model, bool) {
	segs, bare := splitSegs(modelID)
	if p := strings.ToLower(provider); p != "" {
		segs[p] = true
	}
	registryMu.RLock()
	defer registryMu.RUnlock()
	return registryLookupSegs(segs, bare)
}

// provKey composes the registry/history inner-map key from a provider (the API
// host, e.g. "openrouter") and a dev (the model author/vendor, e.g.
// "moonshotai"). BOTH dimensions matter: two models can share a leaf id under
// the same provider but different devs — a genuine collision the old
// provider-only key silently overwrote at load time.
func provKey(provider, dev string) string { return provider + "\x00" + dev }

// candidates returns the distinct Models registered under a leaf id (one per
// (provider, dev)). Caller must hold registryMu.
func candidates(bare string) []Model {
	byKey := registry[bare]
	if len(byKey) == 0 {
		return nil
	}
	out := make([]Model, 0, len(byKey))
	for _, m := range byKey {
		out = append(out, m)
	}
	return out
}

// pickIndex chooses which candidate a lookup resolves to, given the caller's
// known segments — the provider/dev tokens parsed from the model string (plus
// any explicit provider hint). It is the single disambiguation authority shared
// by the registry and history lookups (which pass parallel candidate slices).
//
// Rules (confirmed design):
//   - 0 candidates → miss.
//   - 1 candidate  → that one (fast path): a sole entry matches regardless of a
//     mismatched dev/provider — dev DISAMBIGUATES a collision, it never rejects
//     an otherwise-unique model.
//   - >1 → prefer an entry matching BOTH provider and dev in segs; else a
//     unique dev match; else a unique provider match; else a providerless ("")
//     default; else a deterministic sorted pick, reported via AmbiguousModelHook
//     so a real collision surfaces instead of silently mis-resolving.
func pickIndex(cands []Model, segs map[string]bool, bare string) (int, bool) {
	switch len(cands) {
	case 0:
		return 0, false
	case 1:
		return 0, true
	}
	filter := func(pool []int, keep func(Model) bool) []int {
		var out []int
		for _, i := range pool {
			if keep(cands[i]) {
				out = append(out, i)
			}
		}
		return out
	}
	all := make([]int, len(cands))
	for i := range cands {
		all[i] = i
	}

	// Exact provider+dev match.
	if ex := filter(all, func(m Model) bool { return segs[m.Provider] && segs[m.Dev] }); len(ex) == 1 {
		return ex[0], true
	} else if len(ex) > 1 {
		all = ex
	}
	// Unique dev match.
	if dm := filter(all, func(m Model) bool { return m.Dev != "" && segs[m.Dev] }); len(dm) == 1 {
		return dm[0], true
	} else if len(dm) > 1 {
		all = dm
	}
	// Unique provider match.
	if pm := filter(all, func(m Model) bool { return m.Provider != "" && segs[m.Provider] }); len(pm) == 1 {
		return pm[0], true
	} else if len(pm) > 1 {
		all = pm
	}
	// Providerless ("") default entry.
	if pl := filter(all, func(m Model) bool { return m.Provider == "" }); len(pl) >= 1 {
		return pl[0], true
	}
	// Genuinely ambiguous: deterministic sorted pick, and log it.
	noteAmbiguous(bare)
	best := all[0]
	for _, i := range all[1:] {
		if cands[i].Provider < cands[best].Provider ||
			(cands[i].Provider == cands[best].Provider && cands[i].Dev < cands[best].Dev) {
			best = i
		}
	}
	return best, true
}

// registryLookupSegs resolves a leaf id against the registry using the caller's
// segment set. A routing-variant leaf (":x") is tried EXACT first, then falls
// back to its base — so a distinct variant entry keeps its own attributes while
// an unlisted variant inherits the base's. If neither the exact leaf nor its
// variant-stripped base has a registry row, retry both treating '.' and '-' as
// interchangeable (see punctuationPick) before giving up — this is still an
// EXACT hit by another spelling, so it is tried before the caller falls
// through to family pricing, not after. Caller must hold registryMu.
func registryLookupSegs(segs map[string]bool, bare string) (Model, bool) {
	if m, ok := registryPick(segs, bare); ok {
		return m, true
	}
	base := stripVariantSuffix(bare)
	if base != bare {
		if m, ok := registryPick(segs, base); ok {
			return m, true
		}
	}
	if m, ok := punctuationPick(segs, bare); ok {
		return m, true
	}
	if base != bare {
		return punctuationPick(segs, base)
	}
	return Model{}, false
}

// punctFold canonicalizes '.' to '-' so a dotted and a hyphenated spelling of
// the same id compare equal. It folds ONLY the punctuation characters — every
// other rune, and its position, is preserved — so it is a precise
// punctuation-only equivalence, never a fuzzy or substring match:
// "claude-opus-4-8" and "claude-opus-4.8" fold to the same string;
// "claude-opus-48" does not (different length/position).
func punctFold(s string) string {
	return strings.ReplaceAll(s, ".", "-")
}

// punctuationPick retries a registry leaf lookup with '.' and '-' folded
// together — OpenRouter's models.jsonl catalogue spells versions with dots
// (claude-opus-4.8) while Claude Code reports the same model with hyphens
// (claude-opus-4-8); an exact lookup misses on that one character even though
// the price is already in the registry under the other spelling. Only called
// after the exact leaf has already missed (registryLookupSegs tries that
// first), and `bare` itself is excluded from the scan since it's already been
// tried and failed.
//
// AMBIGUITY RULE: more than one OTHER registry key can fold to the same form.
// If every Model reachable under those keys is identical, that's the expected
// dot/hyphen duplicate of a single model and resolves to it (also running the
// usual provider/dev disambiguation within that one key, via registryPick).
// If they genuinely differ, that is a real collision, not a match — refuse
// (return false) rather than guess, so a punctuation-folded lookup can never
// produce a silently wrong price. A refusal here is not a dead end: the
// caller (registryLookupSegs) returns ok=false and its own caller (Cost, …)
// falls through to the family exactly as it would for any other miss.
//
// FIELD-LEVEL MERGE (#1969): before returning, the matched row's
// capability/context fields are passed through fillUnknownFields, which
// back-fills anything the SOURCE row left unset with the ordinary family
// default. This is necessary because the two spellings are not always full
// duplicates of each other in practice: OpenRouter-synced dot-form rows
// routinely omit effort/thinking/speed/caching, while a hand-added
// hyphen-form row of the same version is exactly where those fields live
// (e.g. claude-opus-4.6 has none of them set; claude-opus-4-6 has all three
// true). Pricing fields are exempt — a punctuation match IS authoritative for
// price (that's this ticket's whole purpose), and a zero rate can be a real
// free-tier price, so there is no "unknown, use a default" case for them the
// way there is for a bool/int capability field.
func punctuationPick(segs map[string]bool, bare string) (Model, bool) {
	folded := punctFold(bare)
	var matchKeys []string
	for key := range registry {
		if key != bare && punctFold(key) == folded {
			matchKeys = append(matchKeys, key)
		}
	}
	switch len(matchKeys) {
	case 0:
		return Model{}, false
	case 1:
		m, ok := registryPick(segs, matchKeys[0])
		if !ok {
			return Model{}, false
		}
		return fillUnknownFields(m, knownFields[matchKeys[0]][provKey(m.Provider, m.Dev)], bare), true
	}
	var all []Model
	var allKnown []modelFieldsKnown
	for _, key := range matchKeys {
		for _, m := range candidates(key) {
			all = append(all, m)
			allKnown = append(allKnown, knownFields[key][provKey(m.Provider, m.Dev)])
		}
	}
	if len(all) == 0 {
		return Model{}, false
	}
	for _, m := range all[1:] {
		if !m.equal(all[0]) {
			return Model{}, false // genuine collision, not a duplicate — refuse
		}
	}
	return fillUnknownFields(all[0], allKnown[0], bare), true
}

// fillUnknownFields back-fills any capability/context field a punctuation-fold
// match left UNKNOWN (its source row never set it — see modelFieldsKnown) with
// the same family default the caller would have used on a total miss. See
// punctuationPick's FIELD-LEVEL MERGE section for why this exists. Pricing
// fields are untouched — see the same section for why they're exempt.
func fillUnknownFields(m Model, known modelFieldsKnown, bare string) Model {
	if !known.ContextWindow {
		m.ContextWindow = contextWindowFallback(bare)
	}
	if !known.Effort || !known.Thinking || !known.Speed {
		effort, thinking, speed := capabilitiesFallback(bare)
		if !known.Effort {
			m.Effort = effort
		}
		if !known.Thinking {
			m.Thinking = thinking
		}
		if !known.Speed {
			m.Speed = speed
		}
	}
	if !known.Caching {
		m.Caching = cachingFallback(bare)
	}
	return m
}

// registryPick resolves exactly the given leaf (no variant fallback).
// Caller must hold registryMu.
func registryPick(segs map[string]bool, bare string) (Model, bool) {
	cands := candidates(bare)
	i, ok := pickIndex(cands, segs, bare)
	if !ok {
		return Model{}, false
	}
	return cands[i], true
}

// registryLookup resolves a leaf id with no provider/dev hint — the family and
// claude-haiku fallbacks target single-candidate leaves, so this is the
// segment-less entry point. Caller must hold registryMu.
func registryLookup(bare string) (Model, bool) {
	return registryLookupSegs(map[string]bool{}, bare)
}

// ResetToBuiltIn restores the registry to its built-in defaults (from
// models.jsonl), discarding all config overrides. Called by live-apply.
func ResetToBuiltIn() {
	registryMu.Lock()
	registry = make(map[string]map[string]Model, len(builtIn))
	for k, v := range builtIn {
		inner := make(map[string]Model, len(v))
		for pk, pv := range v {
			inner[pk] = pv
		}
		registry[k] = inner
	}
	knownFields = make(map[string]map[string]modelFieldsKnown, len(builtInKnownFields))
	for k, v := range builtInKnownFields {
		inner := make(map[string]modelFieldsKnown, len(v))
		for pk, pv := range v {
			inner[pk] = pv
		}
		knownFields[k] = inner
	}
	registryMu.Unlock()

	historyMu.Lock()
	history = make(map[string]map[string][]historyRow, len(builtInHistory))
	for k, v := range builtInHistory {
		inner := make(map[string][]historyRow, len(v))
		for pk, pv := range v {
			rows := make([]historyRow, len(pv))
			copy(rows, pv)
			inner[pk] = rows
		}
		history[k] = inner
	}
	historyMu.Unlock()
}

// StripPrefix removes a "developer/" prefix from a model string.
// Exported so the CC backend (ccstream) can strip the provider
// prefix before passing the model to Claude's --model flag, which
// expects a bare model name (e.g. "claude-sonnet-5"), not a
// provider-qualified one (e.g. "claude/claude-sonnet-5").
func StripPrefix(model string) string {
	if i := strings.IndexByte(model, '/'); i > 0 {
		return model[i+1:]
	}
	return model
}

// stripDateSuffix removes a trailing "-YYYYMMDD" date suffix from a model
// name. CC sometimes reports dated model variants (e.g.
// "claude-haiku-4-5-20251001") that don't match our registry keys.
func stripDateSuffix(model string) string {
	// Need at least "-" + 8 digits.
	if len(model) < 9 {
		return model
	}
	tail := model[len(model)-9:]
	if tail[0] != '-' {
		return model
	}
	for i := 1; i < 9; i++ {
		if tail[i] < '0' || tail[i] > '9' {
			return model
		}
	}
	return model[:len(model)-9]
}

// stripVariantSuffix removes a trailing OpenRouter routing-variant suffix
// (":floor", ":nitro", ":free", ":thinking", …) from a model leaf. These are
// provider-ROUTING modifiers, not distinct models — they carry the base
// model's pricing and caps — so a variant leaf that is NOT its own registry
// entry resolves to the base. e.g. "deepseek-v4-pro:floor" → "deepseek-v4-pro".
// A model id never contains a ':' except as this separator, so splitting on the
// first ':' is safe. Applied as a lookup FALLBACK (exact leaf first), so a
// variant that IS a distinct registry entry keeps its own attributes.
func stripVariantSuffix(model string) string {
	if i := strings.IndexByte(model, ':'); i >= 0 {
		return model[:i]
	}
	return model
}

// normalize reduces a model string to its bare leaf id — the segment after the
// LAST '/' (OpenRouter ids are host/dev/model or dev/model, so the leaf is the
// registry key), with the date suffix stripped. The routing-variant (":x")
// suffix is NOT stripped here: the lookup tries the exact variant leaf first
// and only falls back to the base, so a distinct variant entry keeps its own
// attributes. Casing is preserved (modelcaps relies on it for cache keys).
func normalize(model string) string {
	if i := strings.LastIndexByte(model, '/'); i >= 0 {
		model = model[i+1:]
	}
	return stripDateSuffix(model)
}

// splitSegs splits a possibly-prefixed model string into its lowercased prefix
// segments (a set, for dev/provider disambiguation) and its bare leaf id (the
// last '/'-segment, lowercased, date-stripped). A leading '~' (OpenRouter's
// shadow/variant listing marker) is stripped from each segment.
// e.g. "openrouter/moonshotai/kimi-k3-20260101" → ({openrouter, moonshotai}, "kimi-k3").
func splitSegs(model string) (segs map[string]bool, bare string) {
	segs = map[string]bool{}
	parts := strings.Split(model, "/")
	for _, p := range parts[:len(parts)-1] {
		if p = strings.ToLower(strings.TrimPrefix(p, "~")); p != "" {
			segs[p] = true
		}
	}
	return segs, strings.ToLower(stripDateSuffix(parts[len(parts)-1]))
}

// Normalize reduces a model string to its bare leaf registry key
// (e.g. "openrouter/moonshotai/kimi-k3-20260101" → "kimi-k3"). Exported so
// other packages (e.g. modelcaps) key their caches the same way the registry does.
func Normalize(model string) string {
	return normalize(model)
}

// ContextWindow returns the context window for a model.
//
// An unregistered anthropic family member (opus/sonnet/fable/haiku) is priced
// off the newest plain member of that family, same as familyCanonicalLeaf — unlike
// Capabilities below, models.jsonl's OpenRouter-synced rows DO carry
// context_window on every row inspected (foci_todo #1967), so following
// "newest" doesn't land on a field-sparse row here. Falls back to a literal
// only where the registry has no anthropic family match at all: gemini-1.5-*
// → 2M, gemini-* → 1M, everything else → 200k.
func ContextWindow(model string) int {
	segs, bare := splitSegs(model)
	registryMu.RLock()
	defer registryMu.RUnlock()
	if m, ok := registryLookupSegs(segs, bare); ok {
		return m.ContextWindow
	}
	var anthropicFamily string
	switch {
	case strings.Contains(bare, "fable"), strings.Contains(bare, "mythos"):
		anthropicFamily = "fable"
	case strings.Contains(bare, "opus"):
		anthropicFamily = "opus"
	case strings.Contains(bare, "sonnet"):
		anthropicFamily = "sonnet"
	case strings.Contains(bare, "haiku"):
		anthropicFamily = "haiku"
	}
	if anthropicFamily != "" {
		if fam, ok := familyCanonicalPrice(anthropicFamily); ok && fam.ContextWindow > 0 {
			return fam.ContextWindow
		}
	}
	return contextWindowFallback(bare)
}

// contextWindowFallback is ContextWindow's LITERAL family-default table,
// factored out so punctuationPick's field-level merge (#1969) can apply the
// same defaults to just the fields a folded row left unset, not only to a
// total miss.
//
// Deliberately does NOT do the newest-in-family resolution ContextWindow does
// above it (#1967), and this must not be "simplified" into it: the as-of path
// reaches here via punctuationPickAsOf -> fillUnknownFields holding only
// historyMu, while newestInFamilyLocked reads `registry` and requires
// registryMu. Folding the family lookup in here would make that an unlocked
// registry read — a data race the tests would not reliably catch.
func contextWindowFallback(bare string) int {
	switch {
	case strings.Contains(bare, "gemini-1.5"):
		return 2_000_000
	case strings.Contains(bare, "gemini-"):
		return 1_000_000
	case strings.Contains(bare, "opus"), strings.Contains(bare, "fable"), strings.Contains(bare, "mythos"):
		return 1_000_000
	default:
		return 200_000
	}
}

// Capabilities returns whether a model supports effort, thinking, and speed.
// Falls back to family defaults: claude-sonnet → effort+thinking,
// claude-opus → effort+thinking+speed, everything else → none.
//
// DELIBERATELY NOT routed through familyCanonicalPrice/newest-in-family, unlike
// familyCanonicalLeaf and ContextWindow (foci_todo #1967) — this is the opposite
// choice, on purpose. The newest rows in models.jsonl are OpenRouter-synced
// and leave effort/thinking/speed UNSET (nil), so "follow newest" would land
// on a field-sparse row and answer false/false/false for a model that plainly
// has these capabilities — precisely the regression 201ab1a3 (foci_todo #1966)
// just fixed. Nothing else in the catalogue carries capability data at all, so
// this hand-written family table is the ONLY authority for it and must stay a
// literal. A later reader may be tempted to "tidy" this into consistency with
// familyCanonicalLeaf/ContextWindow below — don't; that reintroduces the bug.
func Capabilities(model string) (effort, thinking, speed bool) {
	segs, bare := splitSegs(model)
	registryMu.RLock()
	m, ok := registryLookupSegs(segs, bare)
	registryMu.RUnlock()
	if ok {
		return m.Effort, m.Thinking, m.Speed
	}
	return capabilitiesFallback(bare)
}

// capabilitiesFallback is Capabilities' family-default table, factored out for
// the same reason as contextWindowFallback — see its doc comment.
func capabilitiesFallback(bare string) (effort, thinking, speed bool) {
	if strings.Contains(bare, "claude") {
		if strings.Contains(bare, "haiku") {
			return false, false, false
		}
		if strings.Contains(bare, "opus") {
			return true, true, true
		}
		// sonnet or unknown claude
		return true, true, false
	}
	return false, false, false
}

// Caching reports whether a model supports the explicit, TTL-bounded prompt
// cache that foci's keepalive pings warm. Only Anthropic (claude) models do:
// Gemini caching is implicit/automatic (no ping warms it) and OpenAI's is
// automatic too. Falls back to the claude family so unregistered/dated claude
// variants still resolve true.
//
// Unlike ContextWindow/familyCanonicalLeaf, this fallback carries no per-version
// literal to go stale (foci_todo #1967) — it is already family-agnostic
// ("any claude id" → true), so there was nothing here for newest-in-family to
// fix. Checked, not assumed: models.jsonl's `caching` field IS populated on
// the newest row of every family inspected, so this would be safe to route
// through familyCanonicalPrice too if a per-family literal ever gets added
// here — it just isn't needed today.
//
// This answers a STATIC capability question for API agents (resolved.ModelID).
// Delegated/claude-code agents have no resolved model and are handled at the
// call site (they keep keepalive — their backend has its own prompt cache).
func Caching(model string) bool {
	segs, bare := splitSegs(model)
	registryMu.RLock()
	m, ok := registryLookupSegs(segs, bare)
	registryMu.RUnlock()
	if ok {
		return m.Caching
	}
	return cachingFallback(bare)
}

// cachingFallback is Caching's family-default rule, factored out for the same
// reason as contextWindowFallback — see its doc comment.
func cachingFallback(bare string) bool {
	return strings.Contains(bare, "claude")
}

// familyCanonicalPrice resolves the newest plain member of the given
// anthropic model family in the registry and returns its price row. Every
// caller passes "anthropic" — the only dev in the registry whose ids carry a
// trailing numeric version (see familyCanonicalLeaf's gemini comment) — so that
// argument to newestInFamilyLocked is fixed here rather than threaded through
// as a parameter unparam would flag as always-constant. Caller must hold
// registryMu.
func familyCanonicalPrice(family string) (Model, bool) {
	id, ok := newestInFamilyLocked("anthropic", family)
	if !ok {
		return Model{}, false
	}
	return registryLookup(id)
}

// familyCanonicalLeaf maps a bare model name to the leaf id its FAMILY is
// priced from, so pricing tracks the family ("opus costs this much") rather
// than an exact version string. The canonical member is the NEWEST plain
// (non-variant) member of the family currently in the registry — resolved via
// NewestInFamily, not a hand-picked literal, so it stops going stale every
// time a new version ships (foci_todo #1967: a claude-opus-4-6 literal fetched
// 2026-02-04 was still pricing claude-opus-4-8 seven months later). The as-of
// path used to keep those literals; it is now the only pricing path, so it
// resolves the family the same way.
//
// gemini is the one exception, kept as a literal: its ids carry a VARIANT name
// ("flash"/"pro"), not a trailing version number, so familyVersion's
// all-numeric-after-the-family-token rule never matches any gemini id.
//
// Takes registryMu itself (via NewestInFamily), so callers must NOT hold it.
func familyCanonicalLeaf(bare string) (string, bool) {
	switch {
	case strings.Contains(bare, "fable"), strings.Contains(bare, "mythos"):
		return NewestInFamily("anthropic", "fable")
	case strings.Contains(bare, "opus"):
		return NewestInFamily("anthropic", "opus")
	case strings.Contains(bare, "sonnet"):
		return NewestInFamily("anthropic", "sonnet")
	case strings.Contains(bare, "haiku"):
		return NewestInFamily("anthropic", "haiku")
	case strings.Contains(bare, "gemini"):
		return "gemini-2.5-flash", true
	}
	return "", false
}

// rateGroup names one row set in `history`: a leaf id plus its (provider, dev)
// key. It is what a booked call's rate_model points at (#2111): resolving a
// reported model string to a group is done ONCE, at booking, and the rate as
// of any date is then a lookup within the group — in Go (RatesAsOf) and in SQL
// (the token_rates table RateTable renders) alike.
// rateGroup names one row set's prices. tier is 0 for the base rates, else
// the MinPromptTokens of a prompt-size Tier: each tier is its own group, so
// the SQL views price a tiered call from token_rates like any other (#2240).
type rateGroup struct {
	leaf, key string
	tier      int
}

// String is the rate_model spelling: "<leaf>|<provider>|<dev>", plus
// "|><min>" for a tier group.
func (g rateGroup) String() string {
	provider, dev, _ := strings.Cut(g.key, "\x00")
	s := g.leaf + "|" + provider + "|" + dev
	if g.tier > 0 {
		s += "|>" + strconv.Itoa(g.tier)
	}
	return s
}

// parseRateGroup inverts rateGroup.String.
func parseRateGroup(s string) (rateGroup, bool) {
	parts := strings.Split(s, "|")
	if len(parts) < 3 || len(parts) > 4 || parts[0] == "" {
		return rateGroup{}, false
	}
	g := rateGroup{leaf: parts[0], key: provKey(parts[1], parts[2])}
	if len(parts) == 4 {
		if !strings.HasPrefix(parts[3], ">") {
			return rateGroup{}, false
		}
		n, err := strconv.Atoi(parts[3][1:])
		if err != nil || n <= 0 {
			return rateGroup{}, false
		}
		g.tier = n
	}
	return g, true
}

// resolvedRow is one history row together with the group it came from.
type resolvedRow struct {
	row   historyRow
	group rateGroup
}

// historyLookupAsOfSegs tries the exact variant leaf first, then falls back to
// the base leaf, then the punctuation-folded retry on each (mirrors
// registryLookupSegs — see punctuationPick/punctuationPickAsOf for the
// dot/hyphen equivalence and its ambiguity rule). Provider resolution mirrors
// registryLookup: provider-specific row set first, then providerless, then a
// sole remaining provider. Caller must hold historyMu.
func historyLookupAsOfSegs(segs map[string]bool, bare string, at time.Time) (resolvedRow, bool) {
	if r, ok := historyRowAsOf(segs, bare, at); ok {
		return r, true
	}
	base := stripVariantSuffix(bare)
	if base != bare {
		if r, ok := historyRowAsOf(segs, base, at); ok {
			return r, true
		}
	}
	if r, ok := punctuationPickAsOf(segs, bare, at); ok {
		return r, true
	}
	if base != bare {
		return punctuationPickAsOf(segs, base, at)
	}
	return resolvedRow{}, false
}

// punctuationPickAsOf mirrors punctuationPick for the as-of/history path: it
// retries with '.' and '-' folded together, resolving each candidate key's
// price AS OF `at` (via historyRowAsOf, which applies the usual provider/dev
// disambiguation). Same ambiguity rule as punctuationPick — a single other
// folded-matching key resolves directly; several that resolve (as of `at`) to
// identical Models resolve to that shared value (the lexically first key names
// the group, which prices identically); several that diverge refuse, so the
// caller falls through to the family. Also mirrors punctuationPick's
// FIELD-LEVEL MERGE: the resolved row's capability/context fields are
// back-filled via fillUnknownFields using THAT ROW's own known bits (not the
// latest row's — an as-of match can land on an older row with a different
// known-set). Caller must hold historyMu.
func punctuationPickAsOf(segs map[string]bool, bare string, at time.Time) (resolvedRow, bool) {
	folded := punctFold(bare)
	var matchKeys []string
	for key := range history {
		if key != bare && punctFold(key) == folded {
			matchKeys = append(matchKeys, key)
		}
	}
	sort.Strings(matchKeys)
	var all []resolvedRow
	for _, key := range matchKeys {
		if r, ok := historyRowAsOf(segs, key, at); ok {
			all = append(all, r)
		}
	}
	if len(all) == 0 {
		return resolvedRow{}, false
	}
	for _, r := range all[1:] {
		if !r.row.model.equal(all[0].row.model) {
			return resolvedRow{}, false // genuine collision, not a duplicate — refuse
		}
	}
	r := all[0]
	r.row.model = fillUnknownFields(r.row.model, r.row.known, bare)
	return r, true
}

// historyRowAsOf resolves exactly the given leaf as-of `at` (no variant
// fallback), returning the full historyRow (punctuationPickAsOf reads the
// row's own modelFieldsKnown for the field-level merge, #1969) and the group
// it came from. Caller must hold historyMu.
func historyRowAsOf(segs map[string]bool, bare string, at time.Time) (resolvedRow, bool) {
	byKey := history[bare]
	if len(byKey) == 0 {
		return resolvedRow{}, false
	}
	// Parallel candidate slices: a representative (latest) model per
	// (provider, dev) group carries the fields pickIndex matches on; keys[i]
	// names that group.
	var reps []Model
	var keys []string
	for key, rows := range byKey {
		if len(rows) == 0 {
			continue
		}
		reps = append(reps, rows[len(rows)-1].model)
		keys = append(keys, key)
	}
	i, ok := pickIndex(reps, segs, bare)
	if !ok {
		return resolvedRow{}, false
	}
	g := rateGroup{leaf: bare, key: keys[i]}
	return resolvedRow{row: rowAsOf(byKey[keys[i]], at), group: g}, true
}

// rowAsOf picks, from one group's rows (ascending by fetched), the latest row
// whose fetched date is on or before at's UTC date, falling back to the
// earliest row if `at` predates all of them. RateTable renders exactly this
// rule into token_rates, so the SQL views and Go price a call alike (T11).
// rows must be non-empty.
func rowAsOf(rows []historyRow, at time.Time) historyRow {
	atDate := at.UTC().Format("2006-01-02")
	best := rows[0]
	for _, r := range rows {
		if r.fetched > atDate {
			break
		}
		best = r
	}
	return best
}

// syntheticGroup is the rate group CC's synthetic sentinel resolves to: every
// class at $0, because a synthetic turn made no API call. A real group rather
// than a special case in each pricer, so Go and the SQL views agree on it.
var syntheticGroup = rateGroup{leaf: syntheticModel, key: provKey("", "")}

// zeroRates prices every class in the vocabulary at zero (the synthetic and
// zero-cost groups).
func zeroRates() map[Class]float64 {
	r := make(map[Class]float64, len(vocabulary))
	for c := range vocabulary {
		r[c] = 0
	}
	return r
}

// ResolveRateModel names the rate group a call on model is priced from as of
// `at` — the call's rate_model (#2111). Resolution order: the model's own
// history (exact leaf, variant-stripped leaf, punctuation-folded spelling),
// then its family's canonical member. ok is false when none matches: the
// model is not in the table, and a call on it is unpriced — never priced at a
// guessed fallback rate. CC's synthetic sentinel resolves to a zero-rate
// group.
func ResolveRateModel(model string, at time.Time, prompt int) (string, bool) {
	g, ok := resolveGroup(model, at, prompt)
	if !ok {
		return "", false
	}
	return g.String(), true
}

// resolveGroup is ResolveRateModel's body. It notifies FamilyPricedModelHook
// and UnpricedModelHook exactly as pricing always has.
// prompt picks the price tier (Tier); 0 always gives the base rates.
func resolveGroup(model string, at time.Time, prompt int) (rateGroup, bool) {
	segs, bare := splitSegs(model)
	g, family, ok := lookupGroup(segs, bare, at, prompt)
	// Both hooks take their own mutexes, not historyMu.
	switch {
	case family:
		noteFamilyPriced(bare)
	case !ok:
		noteUnpriced(bare)
	}
	return g, ok
}

// HasRates reports whether a call on model would be priced now: it resolves to
// a rate group, as ResolveRateModel does, a family's or an all-zero one
// included. It is for asking about a model no call has been made on, so it
// fires neither UnpricedModelHook nor FamilyPricedModelHook, which report a
// model's first priced call.
func HasRates(model string) bool {
	segs, bare := splitSegs(model)
	_, _, ok := lookupGroup(segs, bare, time.Now(), 0)
	return ok
}

// lookupGroup is resolveGroup without the two hooks, for a model split by
// splitSegs. family reports that the group is the family canonical's, not the
// model's own.
func lookupGroup(segs map[string]bool, bare string, at time.Time, prompt int) (g rateGroup, family, ok bool) {
	if IsSynthetic(bare) {
		return syntheticGroup, false, true
	}
	// Resolved before historyMu is taken: NewestInFamily takes registryMu, and
	// the two locks are never held together.
	canon, hasFamily := familyCanonicalLeaf(bare)

	historyMu.RLock()
	r, ok := historyLookupAsOfSegs(segs, bare, at)
	if !ok && hasFamily {
		r, ok = historyLookupAsOfSegs(map[string]bool{}, canon, at)
		family = ok
	}
	historyMu.RUnlock()

	g = r.group
	if ok {
		g.tier = r.row.model.tierFor(prompt)
	}
	return g, family, ok
}

// zeroCostModel is the leaf of the rate group a call on a zero-cost endpoint
// is booked on (#3035). Angle brackets keep it from colliding with any real
// model id, as with the synthetic sentinel.
const zeroCostModel = "<zero-cost>"

// zeroCostGroup prices every class at $0, like syntheticGroup: a real group in
// token_rates, so the SQL views price these calls at $0 and not NULL.
var zeroCostGroup = rateGroup{leaf: zeroCostModel, key: provKey("", "")}

// ZeroCostRateModel is the rate_model of a call on a zero-cost endpoint.
var ZeroCostRateModel = zeroCostGroup.String()

var (
	zeroCostMu        sync.RWMutex
	zeroCostEndpoints = map[string]bool{}
)

// SetZeroCostEndpoints replaces the set of endpoint names whose calls cost
// nothing ([endpoints.*] zero_cost, #3035). The client registry sets it at
// startup and on every live [endpoints] edit.
func SetZeroCostEndpoints(names []string) {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	zeroCostMu.Lock()
	zeroCostEndpoints = m
	zeroCostMu.Unlock()
}

// ZeroCostEndpoint reports whether endpoint is configured zero_cost. The
// empty name (an unknown endpoint) is never zero-cost.
func ZeroCostEndpoint(endpoint string) bool {
	if endpoint == "" {
		return false
	}
	zeroCostMu.RLock()
	defer zeroCostMu.RUnlock()
	return zeroCostEndpoints[endpoint]
}

// CostOnEndpoint is CostAsOf for a call sent to the named endpoint: $0, and
// priced, on a zero-cost endpoint — without asking the rate table, so the
// unpriced-model warning does not fire for a local model — else CostAsOf.
func CostOnEndpoint(endpoint, model string, at time.Time, t Tokens) (usd float64, priced bool) {
	if ZeroCostEndpoint(endpoint) {
		return 0, true
	}
	return CostAsOf(model, at, t)
}

// RatesAsOf returns the class rates in effect for rateModel (a
// ResolveRateModel result) at `at`. ok is false for a rate_model that names no
// group — one resolved under a different models.jsonl.
func RatesAsOf(rateModel string, at time.Time) (map[Class]float64, bool) {
	g, ok := parseRateGroup(rateModel)
	if !ok {
		return nil, false
	}
	if g == syntheticGroup || g == zeroCostGroup {
		return zeroRates(), true
	}
	historyMu.RLock()
	defer historyMu.RUnlock()
	rows := history[g.leaf][g.key]
	if len(rows) == 0 {
		return nil, false
	}
	// A tier the row in effect does not carry has no rates: every class reads
	// unpriced, as RateTable renders it (NULL), never the base rates.
	rates := rowAsOf(rows, at).model.ratesForTier(g.tier)
	return rates, true
}

// CostAsOf prices one call's tokens for model at the rates in effect at `at`
// (the call's billing time) — the ONLY pricing function (#2111 §2.1). Every
// class is priced at its own rate; a 5m cache write and a 1h one are different
// classes, so no TTL split, surcharge or residue exists here.
//
// priced is false when a class with a non-zero count has no rate, or the model
// resolves to no rate group at all; usd then covers only the classes that
// could be priced, and the caller must say so rather than present the figure
// as the whole cost. The ledger's call_costs view shows the same call's cost
// as NULL, and TestRepriceIdentity holds the two to each other. CC's synthetic
// sentinel prices at $0 (syntheticGroup).
//
// The prompt-size tier (Tier) is chosen from t itself, so t must be ONE call's
// counts. To price a sum of calls, or one class of a call, use CostAsOfPrompt.
func CostAsOf(model string, at time.Time, t Tokens) (usd float64, priced bool) {
	return CostAsOfPrompt(model, at, t, PromptTokens(t))
}

// CostAsOfPrompt is CostAsOf with the tier chosen from prompt rather than t:
// the call's PromptTokens when t is one class of it, or 0 (base rates) when t
// is a sum of calls, which has no single prompt size.
func CostAsOfPrompt(model string, at time.Time, t Tokens, prompt int) (usd float64, priced bool) {
	if !t.billed() {
		return 0, true
	}
	g, ok := resolveGroup(model, at, prompt)
	if !ok {
		return 0, false
	}
	rates, _ := RatesAsOf(g.String(), at)
	return priceTokens(rates, t)
}

// priceTokens prices t at rates. Each class's term is count / units-per-rate *
// rate, in that order, which is the order the call_class_costs view uses.
func priceTokens(rates map[Class]float64, t Tokens) (usd float64, priced bool) {
	priced = true
	for _, c := range slices.Sorted(maps.Keys(t)) {
		n := t[c]
		if n == 0 {
			continue
		}
		unit, known := ClassUnit(c)
		rate, has := rates[c]
		if !known || !has {
			priced = false
			continue
		}
		usd += float64(n) / unit.PerUnits() * rate
	}
	return usd, priced
}

// NonZero is t without its zero counts: the stored form, where only non-zero
// classes exist, and the form two counts are compared in.
func (t Tokens) NonZero() Tokens {
	out := Tokens{}
	for c, n := range t {
		if n != 0 {
			out[c] = n
		}
	}
	return out
}

// billed reports whether any class has a non-zero count.
func (t Tokens) billed() bool {
	for _, n := range t {
		if n != 0 {
			return true
		}
	}
	return false
}

// RateRow is one row of the dated rate table the ledger's SQL views price
// from. USDPerUnit is nil where the group's row in effect from EffectiveFrom
// publishes no rate for the class, so a later row that DROPS a class hides
// the earlier rate rather than letting it show through.
type RateRow struct {
	RateModel     string
	Class         Class
	EffectiveFrom string // YYYY-MM-DD; "" for a group's first row (in effect since forever)
	USDPerUnit    *float64
}

// RateTable renders every history group into dated per-class rate rows — the
// token_rates table (#2111 §2.2). modelinfo stays the single source of truth;
// the table is a copy SQL can join, rebuilt whole whenever it is rendered.
//
// It encodes rowAsOf's rule exactly: a row is in effect from its fetched date,
// same-date rows resolve to the LAST in file order, and a group's first row
// is rendered as in effect from "" because rowAsOf falls back to it for any
// date before the history starts.
func RateTable() []RateRow {
	historyMu.RLock()
	defer historyMu.RUnlock()
	classes := Classes()
	type slot struct {
		rm   string
		c    Class
		from string
	}
	idx := map[slot]int{}
	var out []RateRow
	for _, leaf := range slices.Sorted(maps.Keys(history)) {
		byKey := history[leaf]
		for _, key := range slices.Sorted(maps.Keys(byKey)) {
			// The base group, then one group per tier any of its rows carries.
			// A row without that tier renders it NULL, as RatesAsOf reads it.
			tiers := map[int]bool{0: true}
			for _, row := range byKey[key] {
				for _, t := range row.model.Tiers {
					tiers[t.MinPromptTokens] = true
				}
			}
			for _, tier := range slices.Sorted(maps.Keys(tiers)) {
				rm := rateGroup{leaf: leaf, key: key, tier: tier}.String()
				for i, row := range byKey[key] {
					from := row.fetched
					if i == 0 {
						from = ""
					}
					rowRates := row.model.ratesForTier(tier)
					for _, c := range classes {
						var rate *float64
						if v, ok := rowRates[c]; ok {
							rate = &v
						}
						s := slot{rm, c, from}
						if j, seen := idx[s]; seen {
							out[j].USDPerUnit = rate
							continue
						}
						idx[s] = len(out)
						out = append(out, RateRow{RateModel: rm, Class: c, EffectiveFrom: from, USDPerUnit: rate})
					}
				}
			}
		}
	}
	zero := 0.0
	for _, g := range []rateGroup{syntheticGroup, zeroCostGroup} {
		for _, c := range classes {
			out = append(out, RateRow{RateModel: g.String(), Class: c, USDPerUnit: &zero})
		}
	}
	return out
}

// ModelMeta holds structural metadata about a model from [models.*] config.
// Used at runtime to override registry defaults (e.g. when config defines
// a custom context window for a third-party model).
type ModelMeta struct {
	ContextWindow int // 0 = unknown, fall back to registry
}

// IsOpenAI returns true if the model name looks like an OpenAI model.
func IsOpenAI(model string) bool {
	bare := StripPrefix(model)
	for _, p := range []string{"gpt-", "o1", "o3", "o4", "chatgpt-"} {
		if strings.HasPrefix(bare, p) {
			return true
		}
	}
	return false
}

// NewestInFamily returns the newest registered model id for one developer's
// model family — NewestInFamily("anthropic", "opus") → "claude-opus-5".
//
// It exists so callers that mean "the current opus" stop hand-maintaining a
// literal that goes stale on every release. provision.ResolveModelAlias was a
// fixed map and had drifted three of its four rows behind the models actually
// in use (opus→4-6 while every real turn ran opus-5) — a map keyed by a name
// whose whole meaning is "the newest one" cannot help drifting.
//
// Newest is decided by the VERSION SEGMENTS THAT FOLLOW the family token in the
// id, compared as a numeric tuple: claude-fable-5-1 [5 1] beats claude-fable-5
// [5]; claude-opus-5 [5] beats claude-opus-4-6 [4 6]. Both spellings the
// registry carries are accepted ("4-6" and "4.6" both parse to [4 6]); on a tie
// the dash spelling wins, because that is the form Anthropic's own API uses.
//
// A candidate must be ALL-NUMERIC after the family token, which is what keeps
// the aliases pointing at plain, current models: it rejects claude-opus-latest
// (a moving pointer), claude-opus-5-fast and claude-opus-5[1m] (priced variants
// of a model, not newer models), and claude-3-haiku (whose version precedes the
// family token, so it offers no version at all and cannot outrank haiku-4-5).
//
// Returns ok=false when nothing in the registry matches, so callers keep a
// literal fallback rather than propagating an empty model id.
//
// Deliberately NOT codex's compareModelVersions (delegator/codex/model_resolver.go),
// which ranks by every numeric run anywhere in an id and ignores non-numeric
// text. That is right for its input — a curated app-server catalogue where each
// entry is a selectable model — and wrong for this one: on the registry it reads
// claude-opus-5[1m] as [5 1] and ranks it ABOVE claude-opus-5. The registry
// mixes real models with price/context variants and moving pointers, so the
// non-numeric text is exactly what has to be honoured here.
func NewestInFamily(dev, family string) (string, bool) {
	registryMu.RLock()
	defer registryMu.RUnlock()
	return newestInFamilyLocked(dev, family)
}

// newestInFamilyLocked is NewestInFamily's body, factored out so familyCanonicalPrice
// (and other registryMu-holding callers, mirroring registryLookup) can reuse
// the exact same ranking without a recursive RLock — sync.RWMutex's RLock is
// NOT safe to call twice on the same goroutine, because a Lock() request
// queued in between the two RLocks blocks the second one, deadlocking against
// itself (foci_todo #1967). Caller must hold registryMu.
func newestInFamilyLocked(dev, family string) (string, bool) {
	dev, family = strings.ToLower(dev), strings.ToLower(family)
	var bestID string
	var bestVer []int
	for id, byKey := range registry {
		matchesDev := false
		for _, m := range byKey {
			if m.Dev == dev {
				matchesDev = true
				break
			}
		}
		if !matchesDev {
			continue
		}
		ver, ok := familyVersion(id, family)
		if !ok {
			continue
		}
		if bestID == "" || versionLess(bestVer, ver) ||
			(!versionLess(ver, bestVer) && preferredSpelling(id, bestID)) {
			bestID, bestVer = id, ver
		}
	}
	return bestID, bestID != ""
}

// familyVersion extracts the numeric version following the family token in a
// model id — ("claude-fable-5-1", "fable") → [5 1]. It reports false unless
// `family` appears as a whole dash-separated segment AND every segment after it
// is purely numeric (dots allowed, so the registry's "4.6" spelling parses like
// its "4-6" one). See NewestInFamily for why that strictness is the point.
func familyVersion(id, family string) ([]int, bool) {
	segs := strings.Split(id, "-")
	at := -1
	for i, s := range segs {
		if s == family {
			at = i
			break
		}
	}
	if at < 0 || at == len(segs)-1 {
		return nil, false
	}
	var ver []int
	for _, s := range segs[at+1:] {
		for _, part := range strings.Split(s, ".") {
			if part == "" {
				return nil, false
			}
			n := 0
			for _, r := range part {
				if r < '0' || r > '9' {
					return nil, false
				}
				n = n*10 + int(r-'0')
			}
			ver = append(ver, n)
		}
	}
	return ver, true
}

// versionLess orders version tuples element-wise, treating a missing element as
// lower, so [5] < [5 1] and [4 6] < [5].
func versionLess(a, b []int) bool {
	for i := 0; i < len(a) || i < len(b); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			return x < y
		}
	}
	return false
}

// preferredSpelling breaks a version tie between two ids for the same model
// (the registry carries both "claude-haiku-4-5" and "claude-haiku-4.5"). Prefer
// the dash form — Anthropic's own API ids use dashes, and the alias result is
// sent to that API. Falls back to lexical order so the pick is deterministic
// whatever the map iteration order.
func preferredSpelling(candidate, current string) bool {
	cDot, curDot := strings.Contains(candidate, "."), strings.Contains(current, ".")
	if cDot != curDot {
		return !cDot
	}
	return candidate < current
}
