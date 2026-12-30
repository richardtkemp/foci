// ccbook.go — the Claude Code adapter of the cost ledger (#2111 §3.1, §4, §5),
// as a single-threaded state machine: this backend's only cost path. ccledger.go
// feeds it events from the stream, the main-transcript tail and the subagent
// tails, in the order they happened, and runs its settle clock.
//
// The rules, each pinned by a test in ccbook_test.go:
//
//   - A MAIN-thread call is booked from its main-transcript line, once. The
//     stream decides WHICH calls happened in this process: a transcript line
//     whose id the stream never named is a copy — CC re-appends the whole prior
//     history after every 2nd and later compaction (F1b) — and is dropped
//     without touching the ledger. A named id books on the turn open when the
//     stream named it.
//   - Finality (F1): a main line with a stop_reason is final. A named call seen
//     only without one was INTERRUPTED (P0-e): it is booked from its line at the
//     run's result, PRICED (Dick, 2026-09-29 12:08). Before CC 2.1.326 CC counts
//     it nowhere, so it is kept out of the remainder subtraction; from 2.1.326
//     CC's modelUsage counts it (input and cache as on the line, output as an
//     estimate), so it is subtracted like any call, and the output CC credited
//     beyond the line's placeholder lands in the remainder as output-only
//     overhead (ccCountsAbortedFrom, #3264).
//   - A SUBAGENT call is booked from its own transcript on the turn that
//     spawned the subagent, completed on its stop_reason line, or — never
//     completed — as `stopless` at its last-seen counts when a later id appears
//     in the same file or the tail closes. Stopless calls ARE counted by CC, so
//     they are in the remainder subtraction — except a call a subagent's stop
//     aborted mid-stream: a bare "[Request interrupted by user]" record after
//     its line, with no api-request record between (#2584; CC 2.1.300+ writes
//     one per request) — or, in an older transcript with none, no tool_result
//     between (#2399) — means CC never finished the request, so it books
//     `interrupted` like a main call, under the same version rule: counted
//     nowhere before CC 2.1.326, counted from it (#3264). A tool_result alone
//     proves nothing: CC runs the tool while the response still streams.
//     A Workflow run's agents are subagents of the turn that invoked the Workflow (#2130): the run is
//     opened as an agent on that turn, and each of its agents under it.
//   - The REMAINDER — what CC's cumulative modelUsage counts and no call record
//     holds (utility calls, stopless true output, compactions) — is booked only
//     at a QUIET point: a result at which no subagent is running and every call
//     the stream named up to it has been booked, with every tail at rest. There,
//     remainder = modelUsage − baseline − Σ counted calls, per model and class,
//     exact and never negative; a negative class alarms and books nothing. A
//     window holding a compact_boundary books it as a compaction (on the turn
//     open at the boundary, else a compaction turn of its own); any other
//     window's as overhead with no turn. modelUsage reports no cache-write
//     TTL, so the remainder's writes are split 5m/1h by solving CC's own cost
//     for the interval (solveRemainderTTL, #2130); one that will not solve
//     stays TTL-unknown, priced at 1h, and alarms.
//   - A MODEL REFUSAL FALLBACK (#2200): the refused attempt is in no
//     transcript, so its spend is in the remainder on the refused model. A
//     window holding one books that model's remainder as the refused call, on
//     the turn open at the refusal, priced by Anthropic's refusal billing
//     (refusalBilled): billed at its counts when it refused mid-stream or in a
//     billed category, else booked with no counts at $0 — and its CC figure is
//     kept off CC's side of the divergence check, as CC's own cost over-counts
//     it. Either way it is a known cause, logged at INFO and never an alarm.
//     A mid-stream refusal also RETRACTS the message CC had already streamed
//     (#2255): the book matches the retracted frame uuids against the named
//     calls' (ccBook.retract), and a retracted call is not waited for — not
//     by a result's settle, not by a turn's flush, not by its turn's
//     activity — and at its window's close it is dropped with no alarm and
//     no interrupted booking, because CC's modelUsage counts the refused
//     attempt and the refusal remainder already holds its spend. A FINAL
//     line that lands anyway still books it, completed, at its counts.
//   - A MALFORMED TOOL CALL RETRY (#2492, CC 2.1.307+): a reply with
//     stop_reason tool_use and no parsable tool call streams, is retried (up
//     to twice) and is tombstoned from the transcript. The record CC writes in
//     its place lists it in retractedMessageUuids; the main tail feeds those
//     to ccBook.retract, as above. CC's modelUsage counts the failed attempt,
//     so its spend lands in the window's remainder. If the tail read the
//     attempt's line before CC removed it, it books normally (CC counted it).
//   - A FORK subagent's transcript copies one parent line, the main-thread
//     call that spawned it, with the same message id (#2492). It is the main
//     tail's to book: a sub line whose id the main thread named or holds is
//     skipped, so the call is never booked with the fork as its actor.
//   - A FAILED CALL (#3002, #3211): a call that ended in an authentication
//     error (Dick, 2026-11-10: "settled at zero cost", no alarm), or a
//     <synthetic> frame with a failed local command outcome (a /compact that
//     failed, e.g. on a network outage), cost nothing. CC writes no assistant
//     line for a /compact that failed (only a system local_command record),
//     so the book does not wait for its line: if one comes (an ordinary
//     turn's does) it books as usual, else the call books at its window's
//     close with no counts, at $0, completed. An ordinary call that exhausted
//     its retries streams a <synthetic> frame with an API error and CC writes
//     its line: it stays awaited, so a missing line still alarms.
//   - At process exit the last remainder is flushed from the cost-state record
//     CC appends on a graceful close, else from the last result.
//   - CHECKS (#2111 §8), once the booked set is what CC counted — at each
//     quiet point's remainder and at exit: per model, CC's own cost since
//     launch against the ledger's price of the process's counted calls and
//     remainders (invCostDivergence, interrupted calls CC does not count on
//     neither side); and
//     an overhead remainder larger than both $0.50 and 2% of its window's
//     cost (invOverheadBounded): a WARN when every overhead model's spend has a
//     known cause (output only, CC bug #84223; Haiku input/output in a window
//     where WebFetch/WebSearch ran, their side calls, #2468), else an ERROR.
//     On every transcript line (§8.6, invUnseenField): a usage key not in
//     ccUsageKeys, or a speed or service_tier other than standard (foci has
//     standard rates only), alarms once per process per key; the call books
//     as usual. On a main line for a call already booked here (§8.7,
//     invMainTranscriptFinal): identical counts or an all-zero usage (CC's
//     re-appended copies) are a copy; other counts mean the booked line was
//     not final — an alarm, and the first booking stands. Subagent calls are
//     not checked.
//   - A turn's ACTIVITY (R8) closes once it has ended and nothing of it is
//     still spending — no subagent tail of it open, no named call of it
//     unbooked; a subagent resumed on it reopens it.
//   - A call books on its turn by the turn's id alone: the agent layer recorded
//     a foci turn's facts when it began, and records its end. A run no foci
//     turn opened (an autonomous CC run) books on a run turn of its own
//     (runTurnFor), which this book records: as autonomous, started when
//     minted, the moment it is minted (so its activity close always has a row
//     to land on), and ended at its first end — its result, with the result's
//     stop_reason, or the process exit for a run whose result never came. A
//     later end (the exit after a result) does not move it.
//
// Scope is this CC process: lines billed before it launched are a previous
// process's and are skipped, and the remainder baseline starts at what CC
// restored on --resume (#2012).

package ccstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
	"foci/internal/log"
	"foci/internal/modelinfo"
)

// ccLine is one assistant line of a CC transcript, as the ledger reads it.
type ccLine struct {
	id, model  string
	at         time.Time
	stopReason string
	complete   bool
	tokens     modelinfo.Tokens
	method     string // how its cache-write TTLs were decided
	// webTool: the line holds a WebFetch or WebSearch tool_use. CC runs each
	// on a side call to Haiku that no transcript records (#2468).
	webTool bool
	// unseen: what its usage carries that the ledger does not price — a key
	// not in ccUsageKeys, or a non-standard rate tier (invUnseenField).
	unseen []accounting.UnseenKey
	// cache is the call's cache evidence (#3221): the response's
	// diagnostics.cache_miss_reason, and — set by the main tail, which reads
	// the api-request records — what CC's request digests show changed.
	cache accounting.CacheEvidence
	// requestRef is the id of the api-request record CC wrote for the call.
	requestRef string
}

// ccUsageJSON is a per-message usage object with the fields the ledger prices.
type ccUsageJSON struct {
	InputTokens              int                 `json:"input_tokens"`
	OutputTokens             int                 `json:"output_tokens"`
	CacheReadInputTokens     int                 `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int                 `json:"cache_creation_input_tokens"`
	CacheCreation            *CacheCreationSplit `json:"cache_creation"`
	ServerToolUse            *struct {
		WebSearchRequests int `json:"web_search_requests"`
		WebFetchRequests  int `json:"web_fetch_requests"`
	} `json:"server_tool_use"`
}

// ccUsageKeys is every key of a CC transcript usage object foci knows
// (invUnseenField, #2111 §8.6), as real CC 2.1.3xx transcripts carry them.
// iterations repeats the call's counts per server-side iteration; the ledger
// prices the top-level counts, so its content is not checked.
var ccUsageKeys = accounting.UsageKeys{
	"input_tokens":                nil,
	"output_tokens":               nil,
	"cache_read_input_tokens":     nil,
	"cache_creation_input_tokens": nil,
	"cache_creation": {
		"ephemeral_5m_input_tokens": nil,
		"ephemeral_1h_input_tokens": nil,
	},
	"server_tool_use": {
		"web_search_requests": nil,
		"web_fetch_requests":  nil,
	},
	"output_tokens_details": {"thinking_tokens": nil},
	"service_tier":          nil,
	"inference_geo":         nil,
	"iterations":            accounting.AnyUsage,
	"speed":                 nil,
	"fallback_credit":       nil,
}

// ccRecord is one transcript record: an assistant message, or the cost-state
// record CC appends at shutdown.
type ccRecord struct {
	Type        string `json:"type"`
	IsSidechain bool   `json:"isSidechain"`
	Timestamp   string `json:"timestamp"`
	SessionID   string `json:"sessionId"`
	RequestRef  string `json:"requestRef"`
	Message     struct {
		ID          string          `json:"id"`
		Model       string          `json:"model"`
		StopReason  *string         `json:"stop_reason"`
		Usage       json.RawMessage `json:"usage"`
		Content     json.RawMessage `json:"content"`
		Diagnostics *struct {
			CacheMissReason *struct {
				Type         string `json:"type"`
				MissedTokens int    `json:"cache_missed_input_tokens"`
			} `json:"cache_miss_reason"`
		} `json:"diagnostics"`
	} `json:"message"`
	ModelUsage map[string]ModelUsage `json:"modelUsage"`
}

// parseCCRecord decodes one transcript line: an assistant call (line non-nil),
// or a cost-state record (costState non-nil), or neither.
func parseCCRecord(raw []byte) (line *ccLine, costState *ccRecord) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, nil
	}
	var r ccRecord
	if json.Unmarshal(raw, &r) != nil {
		return nil, nil
	}
	switch {
	case r.Type == "cost-state":
		return nil, &r
	case r.Type != "assistant" || r.Message.ID == "":
		return nil, nil
	}
	var u ccUsageJSON
	if len(r.Message.Usage) > 0 && json.Unmarshal(r.Message.Usage, &u) != nil {
		return nil, nil // an undecodable usage drops the line, as an undecodable record does
	}
	at, _ := time.Parse(time.RFC3339Nano, r.Timestamp)
	l := &ccLine{id: r.Message.ID, model: r.Message.Model, at: at.UTC(), complete: r.Message.StopReason != nil}
	if r.Message.StopReason != nil {
		l.stopReason = *r.Message.StopReason
	}
	l.tokens, l.method = ccTokens(u)
	l.unseen = append(accounting.UnseenUsageKeys(r.Message.Usage, ccUsageKeys), accounting.StandardTierOnly(r.Message.Usage)...)
	l.webTool = hasWebTool(r.Message.Content)
	l.requestRef = r.RequestRef
	// Anthropic's cache diagnostics, which CC requests on every call. A null
	// reason means the comparison was still running: no evidence.
	if d := r.Message.Diagnostics; d != nil && d.CacheMissReason != nil {
		l.cache.MissReason, l.cache.MissedTokens = d.CacheMissReason.Type, d.CacheMissReason.MissedTokens
	}
	return l, nil
}

// parseCCRetraction returns the frame uuids a main-transcript record says CC
// retracted (#2492). CC tombstones a message it streamed and then took back:
// on CC 2.1.307+ a model reply with stop_reason tool_use but no parsable tool
// call is retried up to twice, and each failed attempt is dropped from the
// transcript. The record written in its place — the retry prompt, or the final
// "could not be parsed" message — lists the dropped messages' uuids, which are
// the uuids of the stream frames that named them. A cheap substring check
// skips the unmarshal on every other line.
func parseCCRetraction(raw []byte) []string {
	if !bytes.Contains(raw, []byte(`"retractedMessageUuids"`)) {
		return nil
	}
	var r struct {
		Retracted []string `json:"retractedMessageUuids"`
	}
	if json.Unmarshal(bytes.TrimSpace(raw), &r) != nil || len(r.Retracted) == 0 {
		return nil
	}
	return r.Retracted
}

// hasWebTool reports whether an assistant message's content holds a WebFetch
// or WebSearch tool_use. CC writes one line per content block, so a message's
// web tool can sit on any of its lines, not only the one with the stop reason.
func hasWebTool(content json.RawMessage) bool {
	if !bytes.Contains(content, []byte(`"tool_use"`)) {
		return false
	}
	var blocks []struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return false
	}
	for _, b := range blocks {
		if b.Type == "tool_use" && (b.Name == "WebFetch" || b.Name == "WebSearch") {
			return true
		}
	}
	return false
}

// ccSignal is what a non-assistant transcript record tells the ledger about the
// call before it (#2399).
type ccSignal int

const (
	ccSignalNone ccSignal = iota
	// ccSignalToolResult: a tool_result user record. The tool ran on the
	// assistant message before it. That message had streamed its tool_use
	// block, but NOT necessarily to its end: CC runs a tool as soon as its
	// block closes, while the response still streams (#2584).
	ccSignalToolResult
	// ccSignalInterrupt: CC's "[Request interrupted by user]" record, written
	// when a subagent is stopped. The bare form (not "... for tool use") is the
	// abort of a request in flight.
	ccSignalInterrupt
	// ccSignalRequest: an api-request record (CC 2.1.300+), written as CC
	// sends a request (#2584).
	ccSignalRequest
)

// ccInterruptText is the text of the user record CC writes when it aborts a
// request in flight.
const ccInterruptText = "[Request interrupted by user]"

// parseCCSignal classifies a user or api-request record of a subagent
// transcript.
func parseCCSignal(raw []byte) ccSignal {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return ccSignalNone
	}
	var r struct {
		Type    string `json:"type"`
		Message struct {
			Content json.RawMessage `json:"content"`
		} `json:"message"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return ccSignalNone
	}
	if r.Type == "api-request" {
		return ccSignalRequest
	}
	if r.Type != "user" {
		return ccSignalNone
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(r.Message.Content, &blocks) != nil {
		var s string
		if json.Unmarshal(r.Message.Content, &s) == nil && s == ccInterruptText {
			return ccSignalInterrupt
		}
		return ccSignalNone
	}
	for _, b := range blocks {
		switch {
		case b.Type == "tool_result":
			return ccSignalToolResult
		case b.Type == "text" && b.Text == ccInterruptText:
			return ccSignalInterrupt
		}
	}
	return ccSignalNone
}

// ccTokens normalises a per-message usage into disjoint ledger classes: the
// cache-write split CC reports is observed; writes the split does not cover
// are TTL-unknown (and would be for a message that reports no split).
func ccTokens(u ccUsageJSON) (modelinfo.Tokens, string) {
	t := modelinfo.Tokens{
		modelinfo.ClassInput:     u.InputTokens,
		modelinfo.ClassOutput:    u.OutputTokens,
		modelinfo.ClassCacheRead: u.CacheReadInputTokens,
	}
	method := accounting.ClassMethodObserved
	if s := u.CacheCreation; s != nil {
		t[modelinfo.ClassCacheWrite5m] = s.Ephemeral5m
		t[modelinfo.ClassCacheWrite1h] = s.Ephemeral1h
		if rest := u.CacheCreationInputTokens - s.Ephemeral5m - s.Ephemeral1h; rest > 0 {
			t[modelinfo.ClassCacheWrite] = rest
			method = accounting.ClassMethodUnknown
		}
	} else if u.CacheCreationInputTokens > 0 {
		t[modelinfo.ClassCacheWrite] = u.CacheCreationInputTokens
		method = accounting.ClassMethodUnknown
	}
	if s := u.ServerToolUse; s != nil {
		t[modelinfo.ClassWebSearch] = s.WebSearchRequests
		t[modelinfo.ClassWebFetch] = s.WebFetchRequests
	}
	return t, method
}

// modelUsageTokens is a cumulative modelUsage in ledger classes. Its cache
// writes carry no TTL.
func modelUsageTokens(m ModelUsage) modelinfo.Tokens {
	return modelinfo.Tokens{
		modelinfo.ClassInput:      m.InputTokens,
		modelinfo.ClassOutput:     m.OutputTokens,
		modelinfo.ClassCacheRead:  m.CacheReadInputTokens,
		modelinfo.ClassCacheWrite: m.CacheCreationInputTokens,
		modelinfo.ClassWebSearch:  m.WebSearchRequests,
	}
}

// ReportClasses folds a counted call's classes onto modelUsage's — the
// classes of this adapter's backend reports: every cache-write TTL is one
// cache write, and web fetches are not in modelUsage.
func ReportClasses(t modelinfo.Tokens) modelinfo.Tokens {
	return modelinfo.Tokens{
		modelinfo.ClassInput:      t[modelinfo.ClassInput],
		modelinfo.ClassOutput:     t[modelinfo.ClassOutput],
		modelinfo.ClassCacheRead:  t[modelinfo.ClassCacheRead],
		modelinfo.ClassCacheWrite: t[modelinfo.ClassCacheWrite5m] + t[modelinfo.ClassCacheWrite1h] + t[modelinfo.ClassCacheWrite],
		modelinfo.ClassWebSearch:  t[modelinfo.ClassWebSearch],
	}
}

// namedCall is a main-thread call the stream named in this process.
type namedCall struct {
	window int
	turn   string
	uuids  []string // the stream frames' uuids (one per content block), for retract matching
	// retracted: a refusal fallback retracted this call (#2255) — not waited
	// for from here on, and dropped at its window's close.
	retracted bool
	// failed: the call failed and cost nothing (#3002 auth error, #3211
	// failed local command) — not waited for, and booked from
	// this zero-count line at its window's close if its transcript line never
	// came.
	failed  *ccLine
	pending *ccLine // latest line seen without a stop_reason
}

// awaited reports whether the book waits for the call's transcript line: a
// retracted call's spend books elsewhere, and a failed call costs nothing.
func (n *namedCall) awaited() bool { return !n.retracted && n.failed == nil }

// ccAgent is one subagent seen in this process.
type ccAgent struct {
	turn    string
	window  int
	open    bool    // its tail is running
	pending *ccLine // latest line of an id not yet completed
	// ran: a tool_result came after pending's line (the tool ran on it).
	// sent: an api-request came after pending's line, so pending's request
	// had finished and CC had counted it before sending the next.
	// Which one decides whether an interrupt aborted pending: see subSignal.
	ran  bool
	sent bool
}

// ccBoundary is one compact_boundary.
type ccBoundary struct {
	at   time.Time
	turn string // the foci turn open at the boundary, or ""
}

// ccRefusal is one model_refusal_fallback: CC's primary model refused and CC
// retried on a fallback model (#2200). The refused attempt has no transcript
// record, so this is all the book learns of it. A mid-stream refusal also
// retracts the message CC had already streamed: retracted holds its frame
// uuids, which ccBook.retract matches against the named calls (#2255).
type ccRefusal struct {
	at        time.Time
	turn      string   // the foci turn open at the refusal, or ""
	model     string   // the model that refused
	fallback  string   // the model CC retried on
	category  string   // the API's refusal category, "" when it gave none
	requestID string   // the refused request's id, "" when CC gave none
	retracted []string // frame uuids CC retracted: output had already streamed
}

// refusalBilledCategories are the refusal categories Anthropic bills when the
// refusal arrives before any output (platform.claude.com/docs/en/build-with-
// claude/refusals-and-fallback, "How refusals are billed", as of 2026-09). A
// pre-output refusal in any other category, or none, is not billed. The list
// may change as Anthropic refines its safeguards.
var refusalBilledCategories = map[string]bool{"bio": true, "frontier_llm": true, "reasoning_extraction": true}

// refusalBilled reports whether a refused attempt is billed: it refused
// mid-stream (output had streamed — CC retracted a message, or the attempt
// counts output tokens) or its category is billed before any output.
func refusalBilled(r ccRefusal, t modelinfo.Tokens) bool {
	return len(r.retracted) > 0 || t[modelinfo.ClassOutput] > 0 || refusalBilledCategories[r.category]
}

// ccResult is a result awaiting its settle.
type ccResult struct {
	window int
	at     time.Time
	mu     map[string]ModelUsage
	quiet  bool // no subagent was running when it arrived
}

// ccBook is the adapter's state for one CC process.
type ccBook struct {
	l   *accounting.Ledger
	lg  *log.ComponentLogger
	now func() time.Time

	session, agentID, sessionFile string
	scope                         string // this process: "<session>@<launch nanos>"
	launch                        time.Time

	window  int
	named   map[string]*namedCall
	held    map[string]*ccLine
	done    map[string]bool // ids booked, or dropped, in this process
	agents  map[string]*ccAgent
	runTurn map[int]string
	// runStart is when each run turn was minted: its started_at, and the
	// set of this adapter's own turns, whose end it records (a foci turn's
	// end is the agent layer's to record).
	runStart map[string]time.Time
	// mainBooked is each main-thread call this process booked, at the counts
	// it was booked with: a later main line for its id is checked against
	// them (invMainTranscriptFinal).
	mainBooked map[string]modelinfo.Tokens
	// requests: the subagents whose transcript records each request it sends
	// (an api-request record, CC 2.1.300+, #2584). Kept apart from agents,
	// as the first record comes before the line that creates an agent.
	requests map[string]bool

	counted    map[int]map[string]*countedSum // counted bookings per window and model
	boundaries map[int][]ccBoundary
	refusals   map[int][]ccRefusal // model refusal fallbacks per window
	// webTools marks the windows in which a WebFetch or WebSearch ran, on any
	// thread (#2468), and mainWin is the window of each main-thread call booked
	// in a window not yet settled: CC writes a call's blocks as several lines,
	// and its web tool can come on one after the call is booked.
	webTools  map[int]bool
	mainWin   map[string]int
	results   []ccResult
	baseline  map[string]ModelUsage
	lastMU    map[string]ModelUsage
	costState map[string]ModelUsage
	copies    int // transcript lines dropped as copies

	// The main-transcript tail, when one runs: a call's line is only known
	// missing once a read that began after its result's bound has finished,
	// so a result is never abandoned on the clock alone (#2134).
	tailing  bool
	readFrom time.Time // when the latest finished read began

	// The divergence check's two sides for this process (#2111 §8.1): the
	// totals CC started from, and the ledger's price of everything CC counts
	// that this process booked — counted calls and remainders — per model,
	// over the windows settled at quiet points so far. interrupted is the
	// price of the calls CC counts nowhere, shown beside.
	launchBase  map[string]ModelUsage
	procBooked  map[string]*countedSum
	interrupted map[string]float64
	// unbilled is CC's figure for the refused attempts not billed (#2200),
	// per model: CC's own cost counts them, the ledger books them at $0, so
	// the divergence check takes them off CC's side.
	unbilled map[string]float64

	// Turn activity (R8): the turns that have ended (a foci turn's idle, a
	// run turn's result), and those whose activity this book has closed —
	// ended, with no subagent tail of theirs open and no named call of theirs
	// unbooked.
	ended  map[string]bool
	closed map[string]bool

	// version is the CC version this process reported at init, carried on
	// every alarm the book raises (#2149). Atomic rather than read from the
	// Backend: turnEnded can run the book outside the adapter goroutine.
	version atomic.Pointer[string]
}

// setVersion records the CC version this process reported at init.
func (c *ccBook) setVersion(v string) {
	if v != "" {
		c.version.Store(&v)
	}
}

// ccCountsAbortedFrom is the first CC version whose modelUsage counts an
// aborted request (#3264). From 2.1.326 the stream attempt's `finally` credits
// any request whose message_start arrived and that did not end in an API
// error: input and cache as reported, output at the greatest of the reported
// count, message_start's and an estimate from the partial blocks. Probed with
// a fake API (notes/3264): an interrupted main-thread call and a subagent call
// aborted mid-stream (interrupt or stop_task) are in modelUsage on 2.1.326 and
// 2.1.335, and in neither on 2.1.325.
var ccCountsAbortedFrom = [3]int{2, 1, 326}

// countsAborted reports whether this process's CC counts an aborted request in
// modelUsage. A version not reported or not parsed counts as a current one:
// if it is in fact older, the subtraction goes negative and alarms, where the
// other guess would double-book silently.
func (c *ccBook) countsAborted() bool {
	v := c.version.Load()
	if v == nil {
		return true
	}
	got, ok := parseCCVersion(*v)
	if !ok {
		return true
	}
	return slices.Compare(got[:], ccCountsAbortedFrom[:]) >= 0
}

// parseCCVersion reads "major.minor.patch" from the front of a CC version
// string ("2.1.335", "2.1.335 (Claude Code)").
func parseCCVersion(s string) ([3]int, bool) {
	var v [3]int
	s = strings.TrimSpace(s)
	if i := strings.IndexAny(s, " -+"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

// alarm raises an invariant violation on this process, tagged with its CC
// version.
func (c *ccBook) alarm(inv, detail string) {
	c.raise(accounting.Alarm{Invariant: inv, Detail: detail})
}

// raise raises a, stamped with this process's backend and CC version.
func (c *ccBook) raise(a accounting.Alarm) {
	a.Backend = accounting.BackendCCStream
	if v := c.version.Load(); v != nil {
		a.Version = *v
	}
	c.l.Alarm(a)
}

// countedSum is what the counted calls of one window on one model add up to:
// their tokens in report classes, and their cost as the ledger priced them
// (unpriced when any of them has no price).
type countedSum struct {
	tokens   modelinfo.Tokens
	cost     float64
	unpriced bool
}

func (s *countedSum) add(o *countedSum) {
	for class, n := range o.tokens {
		s.tokens[class] += n
	}
	s.cost += o.cost
	s.unpriced = s.unpriced || o.unpriced
}

// ccLineBound is the settle bound: how long a result waits for the main-transcript lines of the
// calls the stream named (P0-b measured them landing at most ~2ms after the
// result; 250ms is over 100x that), and for the subagent tails of a quiet
// point to come to rest (subagentTailSettle). Both bound when a line can land
// on disk; with a main tail running, settle also waits for it to read past
// the bound (#2134).
const ccLineBound = 250 * time.Millisecond

func newCCBook(l *accounting.Ledger, lg *log.ComponentLogger, session, agentID string, launch time.Time, baseline map[string]ModelUsage) *ccBook {
	if session == "" {
		session = accounting.NoSession
	}
	c := &ccBook{
		l: l, lg: lg, now: time.Now,
		session: session, agentID: agentID, launch: launch.UTC(),
		scope: fmt.Sprintf("%s@%d", session, launch.UnixNano()), // ScopeLaunch parses it
		named: map[string]*namedCall{}, held: map[string]*ccLine{}, done: map[string]bool{},
		agents: map[string]*ccAgent{}, runTurn: map[int]string{}, requests: map[string]bool{},
		runStart: map[string]time.Time{}, mainBooked: map[string]modelinfo.Tokens{},
		counted: map[int]map[string]*countedSum{}, boundaries: map[int][]ccBoundary{}, refusals: map[int][]ccRefusal{},
		webTools: map[int]bool{}, mainWin: map[string]int{},
		baseline:   maps.Clone(baseline),
		procBooked: map[string]*countedSum{}, interrupted: map[string]float64{}, unbilled: map[string]float64{},
		ended: map[string]bool{}, closed: map[string]bool{},
	}
	if c.baseline == nil {
		c.baseline = map[string]ModelUsage{}
	}
	c.launchBase = maps.Clone(c.baseline)
	// The scope's first report is the totals CC starts this process from, so
	// the process's own cost is always a difference of two reports.
	for _, m := range slices.Sorted(maps.Keys(c.baseline)) {
		c.report(m, c.baseline[m], c.launch)
	}
	return c
}

// ScopeLaunch is the launch time a process scope ("<session>@<launch nanos>")
// names: the time of its baseline reports, when CC restored any.
func ScopeLaunch(scope string) (time.Time, bool) {
	i := strings.LastIndexByte(scope, '@')
	if i < 0 {
		return time.Time{}, false
	}
	n, err := strconv.ParseInt(scope[i+1:], 10, 64)
	if err != nil {
		return time.Time{}, false
	}
	return time.Unix(0, n).UTC(), true
}

// streamNamed records a main-thread call the stream delivered, on the turn
// open now, collecting the frame's uuid: CC streams one assistant event per
// content block, each with its own uuid, all sharing the message id, and a
// refusal fallback's retraction names those uuids (ccBook.retract, #2255). A
// line already read for it is booked at once.
func (c *ccBook) streamNamed(id, uuid, turn string, at time.Time) {
	if id == "" || c.done[id] {
		return
	}
	if n := c.named[id]; n != nil {
		if uuid != "" && !slices.Contains(n.uuids, uuid) {
			n.uuids = append(n.uuids, uuid)
		}
		return
	}
	if turn == "" {
		turn = c.runTurnFor(c.window, at)
	}
	var uuids []string
	if uuid != "" {
		uuids = []string{uuid}
	}
	c.named[id] = &namedCall{window: c.window, turn: turn, uuids: uuids}
	if l := c.held[id]; l != nil {
		delete(c.held, id)
		c.mainLine(l)
	}
}

// retract marks every named call whose frame uuids share a member with uuids
// as retracted: by a refusal fallback (#2255), whose spend books with the
// refused attempt, or by a transcript record's retractedMessageUuids (#2492, a
// malformed tool call CC retried), whose spend CC's modelUsage counts and the
// window's remainder therefore holds. From here on the book does not wait for
// the call. Unknown uuids
// (a tool result's, a subagent frame's) match nothing; a second call changes
// nothing; a call already booked is no longer named and is not touched. A
// turn whose last named call this retracts can close its activity now.
func (c *ccBook) retract(uuids []string) {
	if len(uuids) == 0 {
		return
	}
	var turns []string
	for _, n := range c.named {
		if n.retracted || !slices.ContainsFunc(n.uuids, func(u string) bool { return slices.Contains(uuids, u) }) {
			continue
		}
		n.retracted = true
		turns = append(turns, n.turn)
	}
	for _, t := range turns {
		c.closeIfIdle(t, c.now())
	}
}

// callFailed marks the named call id as one that failed and cost nothing
// (#3002, #3211): l is its zero-count line, built from the stream frame. From
// here on the book does not wait for its transcript line. A call not named
// (already booked) is not touched. A turn whose last awaited call this was can
// close its activity now.
func (c *ccBook) callFailed(id string, l *ccLine) {
	n := c.named[id]
	if n == nil || n.failed != nil || l == nil {
		return
	}
	n.failed = l
	c.closeIfIdle(n.turn, c.now())
}

// failedCallLine is the zero-count line a failed call books from when CC
// writes none for it: the frame's model and stop_reason, no tokens.
func failedCallLine(msg *AssistantMessage, at time.Time) *ccLine {
	l := &ccLine{id: msg.Message.ID, model: msg.Message.Model, at: at, complete: true}
	if msg.Message.StopReason != nil {
		l.stopReason = *msg.Message.StopReason
	}
	l.tokens, l.method = ccTokens(ccUsageJSON{})
	return l
}

// runTurnFor is the turn a run no foci turn opened (an autonomous CC run) is
// booked on: one per window. Its row is recorded as it is minted, so it exists
// before any call books on it and before its activity can close: an activity
// close is an update of the row, which would be lost on a row not yet there.
func (c *ccBook) runTurnFor(window int, at time.Time) string {
	if t, ok := c.runTurn[window]; ok {
		return t
	}
	if at.IsZero() {
		at = c.now()
	}
	at = at.UTC()
	t := accounting.MintTurnID(c.session, "run", at)
	c.runTurn[window] = t
	c.runStart[t] = at
	c.recordRunTurn(accounting.Turn{TurnID: t})
	return t
}

// recordRunTurn upserts run turn t.TurnID with its facts — this process's
// session and agent, autonomous, started when it was minted — plus any end
// t carries.
func (c *ccBook) recordRunTurn(t accounting.Turn) {
	if c.l == nil {
		return
	}
	t.Session, t.AgentID, t.Backend = c.session, c.agentID, accounting.BackendCCStream
	t.Source, t.StartedAt = accounting.SourceAutonomous, c.runStart[t.TurnID]
	if err := c.l.Update(func(tx *accounting.Tx) error { return tx.RecordTurn(t) }); err != nil {
		c.lg.Warnf("ledger: record run turn %s: %v", t.TurnID, err)
	}
}

// runEnded ends run turn turn at at, with the result's stop reason when it has
// one ("" for a run whose result never came). Only the first end is recorded:
// exit ends every run turn again, and must not move an end its result set.
func (c *ccBook) runEnded(turn string, at time.Time, stopReason string) {
	if !c.ended[turn] {
		c.recordRunTurn(accounting.Turn{TurnID: turn, EndedAt: at.UTC(), StopReason: stopReason})
	}
	c.turnEnded(turn, at)
}

// turnSource is the source a call's turn is recorded with if the ledger does
// not hold it yet: a run turn of this adapter's is autonomous; any other was
// opened by foci, whose agent layer recorded it (with its real source) first,
// so this value only stands when that record is missing.
func (c *ccBook) turnSource(turn string) string {
	if _, ok := c.runStart[turn]; ok {
		return accounting.SourceAutonomous
	}
	return accounting.SourceUser
}

// checkUsage raises invUnseenField for what l's usage carries that the ledger
// does not price (#2111 §8.6). The ledger alarms on each key once per process,
// so a history copy of the line is silent.
func (c *ccBook) checkUsage(l *ccLine) {
	if len(l.unseen) == 0 {
		return
	}
	version := ""
	if v := c.version.Load(); v != nil {
		version = *v
	}
	c.l.AlarmUnseen(accounting.BackendCCStream, version, "claude-code transcript",
		fmt.Sprintf("session %s call %s (%s)", c.session, l.id, l.model), l.unseen)
}

// checkFinal compares a main line for an already-booked call with the counts
// it was booked at (invMainTranscriptFinal, #2111 §8.7). Identical counts are a
// copy; so is a line whose usage is all zero, which CC re-appends with the
// original's uuid and timestamp. Anything else means the line the call was
// booked from was not final (F1). The first booking stands.
func (c *ccBook) checkFinal(l *ccLine) {
	booked, ok := c.mainBooked[l.id]
	if !ok || !billed(l.tokens) || maps.Equal(booked.NonZero(), l.tokens.NonZero()) {
		return
	}
	c.alarm(accounting.InvMainTranscriptFinal, fmt.Sprintf(
		"session %s: call %s (%s) was booked with %s, and a later main-transcript line has %s — the first booking stands",
		c.session, l.id, l.model, formatTokens(booked), formatTokens(l.tokens)))
}

// mainLine handles one assistant line of the main transcript.
func (c *ccBook) mainLine(l *ccLine) {
	c.checkUsage(l)
	if c.done[l.id] {
		c.checkFinal(l)
		// A re-appended copy of a call this process already booked, or a
		// later block of it (counted as a copy too: the two look alike). While
		// the call's window is open its web tool still marks that window.
		if w, ok := c.mainWin[l.id]; ok && l.webTool {
			c.webTools[w] = true
		}
		c.copies++
		// A call still named here was booked by another path before its main
		// line was read. The line has now come: no invStreamIdBooked for it.
		if n := c.named[l.id]; n != nil {
			delete(c.named, l.id)
			c.closeIfIdle(n.turn, c.now())
		}
		return
	}
	n := c.named[l.id]
	if n == nil {
		// Not named (yet): a history copy unless the stream names it. Only
		// the latest line is kept, so it carries an earlier one's web tool.
		if h := c.held[l.id]; h != nil && h.webTool {
			l.webTool = true
		}
		c.held[l.id] = l
		return
	}
	if l.webTool {
		c.webTools[n.window] = true
	}
	if !l.complete {
		n.pending = l
		return
	}
	c.bookCall(l, n.turn, "", n.window, accounting.FinalityCompleted)
	c.mainWin[l.id] = n.window
	delete(c.named, l.id)
	c.closeIfIdle(n.turn, c.now())
}

// subLine handles one assistant line of a subagent's transcript.
func (c *ccBook) subLine(agent, turn string, l *ccLine) {
	if !l.at.IsZero() && l.at.Before(c.launch) {
		return // billed by an earlier process: not this scope
	}
	c.checkUsage(l)
	a := c.agent(agent, turn, l.at)
	if l.webTool {
		// Before the done check: a call's web tool can come on a line after
		// the one that booked it. Marked in the window its calls count in.
		c.webTools[a.window] = true
	}
	if c.done[l.id] {
		return
	}
	// A main-thread call is the main tail's to book. A fork subagent's
	// transcript copies one parent line, the call that spawned it, with the
	// parent's message id and the same timestamp (#2492, live on CC 2.1.314);
	// booked here it would carry the fork as its actor.
	if c.named[l.id] != nil || c.held[l.id] != nil {
		return
	}
	// An agent's calls are sequential: a new id finalises the one before it.
	if p := a.pending; p != nil && p.id != l.id {
		c.bookCall(p, a.turn, agent, a.window, accounting.FinalityStopless)
		a.pending = nil
	}
	if l.complete {
		c.bookCall(l, a.turn, agent, a.window, accounting.FinalityCompleted)
		a.pending = nil
		return
	}
	a.pending = l
	a.ran, a.sent = false, false
}

// subSignal handles a tool_result, api-request or interrupt record of a
// subagent's transcript. A bare interrupt aborts the request in flight. When
// that is the pending call's own request, CC never finished it: it books
// `interrupted` like an interrupted main-thread call, priced, and (before CC
// 2.1.326, which counts it nowhere) kept out of the remainder subtraction
// (#2399, #3264).
//
// Whose request was in flight: in a transcript that records each request
// (CC 2.1.300+), pending's own unless an api-request came after its line
// (#2584). CC runs a tool while the response still streams, so a tool_result
// does not settle it: a stop 0–0.2 s after one cut the request off uncounted,
// and every stop after the next api-request left it counted (probe, CC
// 2.1.314; incident q39 2026-10-27 on 2.1.306). An older transcript has only
// the tool_result to go on, the #2399 rule: a call whose tool ran counts.
func (c *ccBook) subSignal(agent string, sig ccSignal) {
	if sig == ccSignalRequest {
		c.requests[agent] = true
	}
	a := c.agents[agent]
	if a == nil || a.pending == nil {
		return
	}
	switch sig {
	case ccSignalToolResult:
		a.ran = true
	case ccSignalRequest:
		a.sent = true
	case ccSignalInterrupt:
		finished := a.ran
		if c.requests[agent] {
			finished = a.sent
		}
		if finished {
			return
		}
		c.bookCall(a.pending, a.turn, agent, a.window, accounting.FinalityInterrupted)
		a.pending = nil
	}
}

// agent is agent's state, created at first sight on the turn open then (the
// turn that spawned it, #1924) and in the current window.
func (c *ccBook) agent(agent, turn string, at time.Time) *ccAgent {
	a := c.agents[agent]
	if a == nil {
		if turn == "" {
			turn = c.runTurnFor(c.window, at)
		}
		a = &ccAgent{turn: turn, window: c.window}
		c.agents[agent] = a
	}
	return a
}

// tailOpened and tailClosed bracket a subagent's transcript tail. A closed
// tail's last uncompleted call is final at its last-seen counts.
func (c *ccBook) tailOpened(agent, turn string) {
	a := c.agent(agent, turn, c.now())
	a.open = true
	c.reopenTurn(a.turn)
}

// tailOpenedUnder opens agent's tail as a child of parent, an agent already
// seen: a Workflow run's agents book on the run's turn, and a run a subagent
// invoked on that subagent's (#2130). A child found after a result is still
// counted in its parent's window: the parent was open from that window on,
// so no quiet point since has booked a remainder its calls are in. With no
// known parent it is tailOpened.
func (c *ccBook) tailOpenedUnder(agent, parent, turn string) {
	p := c.agents[parent]
	if parent == "" || p == nil {
		c.tailOpened(agent, turn)
		return
	}
	a := c.agents[agent]
	if a == nil {
		a = &ccAgent{turn: p.turn, window: p.window}
		c.agents[agent] = a
	}
	a.open = true
	c.reopenTurn(a.turn)
}

func (c *ccBook) tailClosed(agent string) {
	a := c.agents[agent]
	if a == nil {
		return
	}
	a.open = false
	if p := a.pending; p != nil {
		c.bookCall(p, a.turn, agent, a.window, accounting.FinalityStopless)
		a.pending = nil
	}
	c.closeIfIdle(a.turn, c.now())
}

// turnEnded records that turn has ended: a foci turn at its idle, a run turn
// at the result that ends its run. Its activity closes now, or once the last
// of its subagents' tails closes and its named calls are booked.
func (c *ccBook) turnEnded(turn string, at time.Time) {
	if turn == "" {
		return
	}
	c.ended[turn] = true
	c.closeIfIdle(turn, at)
}

// closeIfIdle closes turn's activity at at if it has ended and nothing of it
// is still spending: no subagent tail of it open, no call the stream named on
// it unbooked — a retracted one's spend books with the refused attempt
// (#2255), so it does not hold the turn. A background subagent that outlives
// its turn keeps the turn running until its tail closes (R8).
func (c *ccBook) closeIfIdle(turn string, at time.Time) {
	if turn == "" || !c.ended[turn] || c.closed[turn] {
		return
	}
	for _, a := range c.agents {
		if a.open && a.turn == turn {
			return
		}
	}
	for _, n := range c.named {
		if n.turn == turn && n.awaited() {
			return
		}
	}
	c.setActivity(turn, at)
}

// reopenTurn marks turn running again when spend resumes on it after its
// activity closed: a subagent resumed (SendMessage) books on the turn that
// spawned it.
func (c *ccBook) reopenTurn(turn string) {
	if !c.closed[turn] {
		return
	}
	if err := c.l.SetTurnActivity(turn, time.Time{}); err != nil {
		c.lg.Warnf("ledger: reopen turn %s: %v", turn, err)
		return
	}
	c.closed[turn] = false
}

// setActivity stores turn's activity close at at, and remembers it is closed.
func (c *ccBook) setActivity(turn string, at time.Time) {
	if err := c.l.SetTurnActivity(turn, at.UTC()); err != nil {
		c.lg.Warnf("ledger: close turn %s activity: %v", turn, err)
		return
	}
	c.closed[turn] = true
}

// mainTailRunning records whether a main-transcript tail is feeding the
// book: while one is, settle waits for its reads.
func (c *ccBook) mainTailRunning(on bool) { c.tailing = on }

// mainRead records a finished main-transcript read that began at start; every
// line it found was handed to the book before it.
func (c *ccBook) mainRead(start time.Time) {
	if start.After(c.readFrom) {
		c.readFrom = start
	}
}

// compactBoundary records a compaction in the current window. Its spend books
// with the window's remainder, after any calls the run makes on the compacted
// conversation, so the cache watch is told of it now (#3528).
func (c *ccBook) compactBoundary(turn string, at time.Time) {
	c.l.NoteCompaction(c.session, at.UTC())
	c.boundaries[c.window] = append(c.boundaries[c.window], ccBoundary{at: at.UTC(), turn: turn})
}

// refusalFallback records a model refusal fallback in the current window: the
// refused attempt's spend is in this window's remainder on r.model.
func (c *ccBook) refusalFallback(r ccRefusal) {
	r.at = r.at.UTC()
	c.refusals[c.window] = append(c.refusals[c.window], r)
}

// result records one result: CC's cumulative modelUsage as reports, and the
// window it closes, which settles once its calls are in.
func (c *ccBook) result(mu map[string]ModelUsage, running int, stopReason string, at time.Time) {
	at = at.UTC()
	for _, m := range slices.Sorted(maps.Keys(mu)) {
		c.report(m, mu[m], at)
	}
	c.lastMU = maps.Clone(mu)
	c.results = append(c.results, ccResult{window: c.window, at: at, mu: maps.Clone(mu), quiet: running == 0})
	// A run no foci turn opened ends with its result.
	if t, ok := c.runTurn[c.window]; ok {
		c.runEnded(t, at, stopReason)
	}
	c.window++
}

// costStateSeen records the cost-state record this process appended at a
// graceful close (it arrives past the launch offset, so it is this process's).
func (c *ccBook) costStateSeen(mu map[string]ModelUsage, at time.Time) {
	c.costState = maps.Clone(mu)
	for _, m := range slices.Sorted(maps.Keys(mu)) {
		c.report(m, mu[m], at.UTC())
	}
}

func (c *ccBook) report(model string, m ModelUsage, at time.Time) {
	if c.l == nil {
		return
	}
	cost := m.CostUSD
	err := c.l.Update(func(tx *accounting.Tx) error {
		return tx.Report(accounting.Report{
			Backend: accounting.BackendCCStream, Session: c.session, ScopeKey: c.scope, Model: model,
			Grain: accounting.GrainCumulative, At: at, CostUSD: &cost, Tokens: modelUsageTokens(m),
		})
	})
	if err != nil {
		c.lg.Warnf("ledger: report %s: %v", model, err)
	}
}

// settle settles every result whose calls are in, oldest first, or whose bound
// has passed; force settles them all (process exit). A quiet result whose
// calls and tails all came in books the remainder; one that hit its bound is
// abandoned, and its remainder carries to the next quiet point.
func (c *ccBook) settle(force bool) {
	now := c.now()
	for len(c.results) > 0 {
		r := c.results[0]
		named, tails := c.outstanding(r.window)
		bound := ccLineBound
		if r.quiet && tails > 0 {
			bound = subagentTailSettle
		}
		ready := named == 0 && (!r.quiet || tails == 0)
		// Unready past its bound is only final once the main tail has read
		// the transcript as it stood after the bound: the tail polls on its
		// own clock, so the bound alone can pass before a landed line is read.
		due := r.at.Add(bound)
		if !ready && !force && (now.Before(due) || c.tailing && c.readFrom.Before(due)) {
			return
		}
		c.results = c.results[1:]
		c.closeWindows(r.window)
		switch {
		case r.quiet && ready:
			c.remainder(r.window, r.mu, fmt.Sprintf("q%d", r.window), r.at)
		case r.quiet:
			c.lg.Infof("ledger: result %d not settled within its bound (named=%d tails=%d); its remainder carries forward",
				r.window, named, tails)
		}
	}
}

// outstanding counts, for windows up to w, the named calls not yet booked (an
// interrupted one waiting at its stopless line counts as in) and the subagent
// tails still open. A call a refusal fallback retracted is not waited for
// (#2255): its spend books with the refused attempt. Nor is one that ended in
// an auth error (#3002): it cost nothing.
func (c *ccBook) outstanding(w int) (named, tails int) {
	for _, n := range c.named {
		if n.window <= w && n.pending == nil && n.awaited() {
			named++
		}
	}
	for _, a := range c.agents {
		if a.window <= w && a.open {
			tails++
		}
	}
	return named, tails
}

// unseenNamed counts the main-thread calls the stream named whose transcript
// line has not been read yet — what a turn's flush waits for. A retracted
// call's line may never come (#2255), nor an auth error's (#3002), so neither
// is waited for.
func (c *ccBook) unseenNamed() int {
	n := 0
	for _, nc := range c.named {
		if nc.pending == nil && nc.awaited() {
			n++
		}
	}
	return n
}

// closeWindows finalises the main-thread calls of windows up to w: a call seen
// only at a stopless line was interrupted, and is booked — priced — from it; a
// call whose line never came alarms, unless it ended in an auth error, which
// books at $0 (#3002). A retracted call's line may never come
// (#2255): it is dropped with neither, because CC's modelUsage counts the
// refused attempt and the refusal remainder already holds its spend. Held
// lines no stream named are copies.
func (c *ccBook) closeWindows(w int) {
	var turns []string
	for _, id := range slices.Sorted(maps.Keys(c.named)) {
		n := c.named[id]
		if n.window > w {
			continue
		}
		delete(c.named, id)
		turns = append(turns, n.turn)
		if n.retracted {
			// No alarm, and no interrupted booking either — even with a
			// stopless pending line, whose spend the refusal remainder holds.
			// The interrupted rule is for calls CC counts nowhere. A later
			// line for the id is a copy.
			c.done[id] = true
			c.lg.Infof("ledger: session %s: call %s was retracted by CC (a refusal fallback or a malformed tool call retry); its spend books with the refused attempt or the window's remainder",
				c.session, id)
			continue
		}
		if n.pending != nil {
			c.bookCall(n.pending, n.turn, "", n.window, accounting.FinalityInterrupted)
			continue
		}
		if n.failed != nil {
			c.bookCall(n.failed, n.turn, "", n.window, accounting.FinalityCompleted)
			c.mainWin[id] = n.window
			c.lg.Infof("ledger: session %s: call %s failed (an auth error or a failed local command) and no transcript line came; booked at $0 (#3002, #3211)",
				c.session, id)
			continue
		}
		c.done[id] = true
		c.alarm(accounting.InvStreamIdBooked, fmt.Sprintf("session %s: the stream named call %s but its main-transcript line never came", c.session, id))
	}
	for _, t := range turns {
		c.closeIfIdle(t, c.now())
	}
	for id := range c.held {
		c.done[id] = true
		c.copies++
	}
	clear(c.held)
}

// bookCall books one call and, unless CC counts it nowhere (interrupted, on a
// CC before ccCountsAbortedFrom), adds it to its window's counted sums. From
// that version an interrupted call is counted like any other: its counts are
// subtracted from the remainder and it is on the ledger's side of the
// divergence check. Its line holds placeholder output and CC credits an
// estimate, so the difference lands in the window's remainder as output-only
// overhead. Its detail says "cc_counted" so a reader of the ledger can tell.
func (c *ccBook) bookCall(l *ccLine, turn, actor string, window int, finality string) {
	c.done[l.id] = true
	uncounted := finality == accounting.FinalityInterrupted && !c.countsAborted()
	detail := map[string]any{"scope": c.scope, "window": window}
	if finality == accounting.FinalityInterrupted && !uncounted {
		detail["cc_counted"] = true
	}
	b, err := c.l.RecordCall(accounting.Turn{
		TurnID: turn, Session: c.session, AgentID: c.agentID, Backend: accounting.BackendCCStream,
		Source: c.turnSource(turn), StartedAt: c.billedAt(l.at),
	}, accounting.Call{
		Key: l.id, Backend: accounting.BackendCCStream, Provider: "anthropic", Model: l.model,
		Session: c.session, AgentID: c.agentID, TurnID: turn, Actor: actor,
		Kind: accounting.KindCall, Finality: finality, ClassMethod: l.method,
		BilledAt: c.billedAt(l.at), Tokens: l.tokens, StopReason: l.stopReason, SessionFile: c.sessionFile,
		Detail: l.cache.Detail(detail), Cache: l.cache,
	}, nil)
	if err != nil {
		c.lg.Warnf("ledger: book %s: %v", l.id, err)
		return
	}
	if b.Duplicate {
		return
	}
	if actor == "" {
		c.mainBooked[l.id] = l.tokens
	}
	// Priced as the call_costs view prices it: its counts at its billing time.
	usd, priced := modelinfo.CostAsOf(l.model, c.billedAt(l.at), l.tokens)
	if uncounted {
		c.interrupted[l.model] += usd
		return
	}
	if c.counted[window] == nil {
		c.counted[window] = map[string]*countedSum{}
	}
	sum := c.counted[window][l.model]
	if sum == nil {
		sum = &countedSum{tokens: modelinfo.Tokens{}}
		c.counted[window][l.model] = sum
	}
	sum.add(&countedSum{tokens: ReportClasses(l.tokens), cost: usd, unpriced: !priced})
}

// addProcBooked adds one booking CC counts to the process's running total.
func (c *ccBook) addProcBooked(model string, s *countedSum) {
	p := c.procBooked[model]
	if p == nil {
		p = &countedSum{tokens: modelinfo.Tokens{}}
		c.procBooked[model] = p
	}
	p.add(s)
}

func (c *ccBook) billedAt(at time.Time) time.Time {
	if at.IsZero() {
		return c.now().UTC()
	}
	return at
}

// remainder books what mu counts beyond the baseline and every counted call of
// windows up to w: per model, exact, never negative. A negative class means
// the booked set is wrong: it alarms, books nothing, and leaves the windows to
// the next quiet point.
func (c *ccBook) remainder(w int, mu map[string]ModelUsage, label string, at time.Time) {
	counted := map[string]*countedSum{}
	for win, byModel := range c.counted {
		if win > w {
			continue
		}
		for m, t := range byModel {
			if counted[m] == nil {
				counted[m] = &countedSum{tokens: modelinfo.Tokens{}}
			}
			counted[m].add(t)
		}
	}
	models := map[string]bool{}
	for m := range mu {
		models[m] = true
	}
	for m := range counted {
		models[m] = true
	}
	rem := map[string]modelinfo.Tokens{}
	var negative []string
	for _, m := range slices.Sorted(maps.Keys(models)) {
		cur, base := modelUsageTokens(mu[m]), modelUsageTokens(c.baseline[m])
		booked := modelinfo.Tokens{}
		if counted[m] != nil {
			booked = counted[m].tokens
		}
		r := modelinfo.Tokens{}
		for _, class := range slices.Sorted(maps.Keys(cur)) {
			v := cur[class] - base[class] - booked[class]
			if v < 0 {
				negative = append(negative, fmt.Sprintf("%s %s %d (modelUsage %d, baseline %d, booked %d)",
					m, class, v, cur[class], base[class], booked[class]))
			}
			r[class] = v
		}
		rem[m] = r
	}
	if len(negative) > 0 {
		c.alarm(accounting.InvNegativeRemainder, fmt.Sprintf("session %s %s: %s — nothing booked", c.session, label, strings.Join(negative, "; ")))
		return
	}
	// The windows' calls are now settled against CC's count: they join the
	// process total the divergence check compares (a later window's calls,
	// already booked, wait for their own quiet point).
	for m, s := range counted {
		c.addProcBooked(m, s)
	}
	var bounds []ccBoundary
	for win := range c.boundaries {
		if win <= w {
			bounds = append(bounds, c.boundaries[win]...)
		}
	}
	slices.SortFunc(bounds, func(a, b ccBoundary) int { return a.at.Compare(b.at) })
	refused := map[string][]ccRefusal{}
	for win, rs := range c.refusals {
		if win <= w {
			for _, r := range rs {
				refused[r.model] = append(refused[r.model], r)
			}
		}
	}
	webRan := false
	for win := range c.webTools {
		webRan = webRan || win <= w
	}
	var overhead float64
	var overheadModels []string
	var webSide []string // overhead models whose spend is web tools' side calls
	outputOnly, known, anyOut := true, true, false
	for _, m := range slices.Sorted(maps.Keys(rem)) {
		r := rem[m]
		if !billed(r) {
			continue
		}
		call := accounting.Call{
			Backend: accounting.BackendCCStream, Provider: "anthropic", Model: m, Session: c.session,
			AgentID: c.agentID, Finality: accounting.FinalityDerived, ClassMethod: accounting.ClassMethodUnknown,
			BilledAt: at, Tokens: r, Detail: map[string]any{"scope": c.scope, "through_window": w},
		}
		if rs := refused[m]; len(rs) > 0 {
			c.bookRefusal(rs, call, mu[m].CostUSD-c.baseline[m].CostUSD, counted[m], w, label)
			continue
		}
		if r[modelinfo.ClassCacheWrite] > 0 {
			c.splitRemainderTTL(&call, mu[m].CostUSD-c.baseline[m].CostUSD, counted[m], label)
		}
		var turn accounting.Turn
		if len(bounds) > 0 {
			first := bounds[0]
			call.Kind = accounting.KindCompaction
			call.Key = fmt.Sprintf("compact:%s:%d:%s", c.session, first.at.UnixNano(), m)
			call.Detail["compactions"] = len(bounds)
			turn = accounting.Turn{TurnID: first.turn, Session: c.session, AgentID: c.agentID,
				Backend: accounting.BackendCCStream, Source: c.turnSource(first.turn), StartedAt: first.at}
			if turn.TurnID == "" {
				// An idle /compact, between turns: a compaction turn of its own.
				turn.TurnID = accounting.MintTurnID(c.session, accounting.KindCompaction, first.at)
				turn.Source = accounting.SourceCompaction
				turn.EndedAt, turn.ActivityClosedAt = at, at
			}
			call.TurnID = turn.TurnID
		} else {
			call.Kind = accounting.KindOverhead
			call.Key = fmt.Sprintf("%s:%s:%s", c.scope, label, m)
		}
		b, err := c.l.RecordCall(turn, call, nil)
		if err != nil {
			c.lg.Warnf("ledger: book remainder %s: %v", call.Key, err)
			continue
		}
		if b.Duplicate {
			continue
		}
		usd, priced := modelinfo.CostAsOfPrompt(m, at, call.Tokens, call.PricingPrompt())
		c.addProcBooked(m, &countedSum{tokens: ReportClasses(call.Tokens), cost: usd, unpriced: !priced})
		if call.Kind == accounting.KindOverhead {
			overhead += usd
			overheadModels = append(overheadModels, fmt.Sprintf("%s $%.4f (%s)", m, usd, formatTokens(call.Tokens)))
			out := onlyOutput(call.Tokens)
			web := webRan && webSideCall(m, call.Tokens)
			outputOnly = outputOnly && out
			anyOut = anyOut || out
			known = known && (out || web)
			if web && !out {
				webSide = append(webSide, m)
			}
		} else if c.closed[turn.TurnID] {
			// Spend booked on a turn whose activity had closed moves its
			// close to this booking.
			c.setActivity(turn.TurnID, at)
		}
	}
	if len(overheadModels) > 0 {
		c.checkOverhead(overhead, windowCost(mu, c.baseline), overheadModels, overheadCause(outputOnly, known, anyOut, webSide), label)
	}
	for m, u := range mu {
		c.baseline[m] = u
	}
	for win := range c.counted {
		if win <= w {
			delete(c.counted, win)
		}
	}
	for win := range c.boundaries {
		if win <= w {
			delete(c.boundaries, win)
		}
	}
	for win := range c.refusals {
		if win <= w {
			delete(c.refusals, win)
		}
	}
	for win := range c.webTools {
		if win <= w {
			delete(c.webTools, win)
		}
	}
	for id, win := range c.mainWin {
		if win <= w {
			delete(c.mainWin, id)
		}
	}
	c.checkDivergence(mu, label)
}

// bookRefusal books a remainder on a model that refused in its windows as the
// refused call (#2200), on the turn open at the first refusal. call is the
// remainder as remainder built it; ccCost is CC's cost of the interval on the
// model and counted its counted calls there. Any other uncounted spend on the
// refused model in the same windows rides with it: the session's model moved
// to the fallback at the refusal, so there is rarely any.
func (c *ccBook) bookRefusal(rs []ccRefusal, call accounting.Call, ccCost float64, counted *countedSum, w int, label string) {
	r := rs[0]
	refusedTokens := maps.Clone(call.Tokens)
	billed := refusalBilled(r, refusedTokens)
	for _, o := range rs[1:] {
		billed = billed || refusalBilled(o, refusedTokens)
	}
	ccFigure := ccCost
	if counted != nil {
		ccFigure -= counted.cost
	}
	call.Kind = accounting.KindCall
	call.StopReason = "refusal"
	call.Key = "refusal:" + r.requestID
	if r.requestID == "" {
		call.Key = fmt.Sprintf("refusal:%s:%d:%s", c.scope, r.at.UnixNano(), call.Model)
	}
	turn := r.turn
	if turn == "" {
		turn = c.runTurnFor(w, r.at)
	}
	call.TurnID = turn
	call.Detail["refusal_category"] = r.category
	call.Detail["fallback_model"] = r.fallback
	call.Detail["refusal_billed"] = billed
	call.Detail["cc_cost_usd"] = ccFigure
	if len(rs) > 1 {
		call.Detail["refusals"] = len(rs)
	}
	if billed {
		if call.Tokens[modelinfo.ClassCacheWrite] > 0 {
			c.splitRemainderTTL(&call, ccCost, counted, label)
		}
	} else {
		// Not billed: booked with no counts, so it prices at $0; the counts
		// CC reported are kept for forensics.
		call.Detail["refused_tokens"] = formatTokens(refusedTokens)
		call.Tokens = modelinfo.Tokens{}
	}
	b, err := c.l.RecordCall(accounting.Turn{TurnID: turn, Session: c.session, AgentID: c.agentID,
		Backend: accounting.BackendCCStream, Source: c.turnSource(turn), StartedAt: r.at}, call, nil)
	if err != nil {
		c.lg.Warnf("ledger: book refusal %s: %v", call.Key, err)
		return
	}
	if b.Duplicate {
		return
	}
	if billed {
		usd, priced := modelinfo.CostAsOfPrompt(call.Model, call.BilledAt, call.Tokens, call.PricingPrompt())
		c.addProcBooked(call.Model, &countedSum{tokens: ReportClasses(call.Tokens), cost: usd, unpriced: !priced})
		c.lg.Infof("ledger: session %s %s: %s refused (category %q, mid-stream or a billed category) and CC fell back to %s; the refused attempt is booked on turn %s at $%.4f (%s)",
			c.session, label, call.Model, r.category, r.fallback, turn, usd, formatTokens(call.Tokens))
	} else {
		c.unbilled[call.Model] += ccFigure
		c.lg.Infof("ledger: session %s %s: %s refused before any output (category %q, not billed) and CC fell back to %s; the refused attempt is booked on turn %s at $0 — CC's figure $%.4f (%s) is not billed",
			c.session, label, call.Model, r.category, r.fallback, turn, ccFigure, formatTokens(refusedTokens))
	}
	if c.closed[turn] {
		c.setActivity(turn, call.BilledAt)
	}
}

// The overhead bound (#2111 §8.2, invOverheadBounded): a remainder booked as
// overhead may be up to ccOverheadBoundUSD, or ccOverheadBoundShare of CC's
// cost for its window, whichever is larger. Overhead is CC's utility calls and
// stopless calls' true output — measured at ~0.5% of spend (#2110) — so more
// than both means spend the ledger has no source for.
const (
	ccOverheadBoundUSD   = 0.50
	ccOverheadBoundShare = 0.02
)

// ccDivergenceFloorUSD: below this on both sides a process is too cheap for
// its divergence to carry signal (as delegator's per-turn check).
const ccDivergenceFloorUSD = 0.01

// windowCost is CC's own cost from base to mu, over every model.
func windowCost(mu, base map[string]ModelUsage) float64 {
	cost := 0.0
	for m, u := range mu {
		cost += u.CostUSD - base[m].CostUSD
	}
	return cost
}

// ccBugMissingFinalRecord is the CC bug behind output-only overhead: a
// subagent transcript missing its final record, whose output CC still counts
// (#2160, #2175).
const ccBugMissingFinalRecord = "https://github.com/anthropics/claude-code/issues/84223"

// overheadReason is why an over-bound overhead is there, and whether that
// cause is known (a WARN) or not (an ERROR). Output tokens only is CC bug
// #84223 (Dick, 2026-10-05 on #2160). A Haiku remainder of input and output
// alone in a window where a web tool ran is CC's WebFetch/WebSearch side calls,
// which no transcript records (#2468, Dick 2026-10-23). Every overhead model
// must have one of those causes for the alarm to be a WARN.
type overheadReason struct {
	known bool
	cause string
}

func overheadCause(outputOnly, known, anyOut bool, webSide []string) overheadReason {
	const bug = "output-only overhead: subagent transcripts missing their final record, CC bug " + ccBugMissingFinalRecord
	switch {
	case outputOnly:
		return overheadReason{true, bug}
	case known:
		cause := strings.Join(webSide, ", ") + ": web tools' side calls to Haiku (WebFetch/WebSearch), which CC records in no transcript"
		if anyOut {
			cause += "; the rest is " + bug
		}
		return overheadReason{true, cause}
	}
	return overheadReason{false, "spend no transcript holds (a subagent tail that never opened, a lost resume baseline?)"}
}

// webSideCall reports whether a remainder on model m has the shape of CC's
// web tools' Haiku side calls: a Haiku model, and no class but input, output
// and web search requests (they are sent uncached, so no cache classes).
func webSideCall(m string, t modelinfo.Tokens) bool {
	if !strings.Contains(strings.ToLower(m), "haiku") {
		return false
	}
	for class, n := range t {
		switch class {
		case modelinfo.ClassInput, modelinfo.ClassOutput, modelinfo.ClassWebSearch:
		default:
			if n != 0 {
				return false
			}
		}
	}
	return true
}

// checkOverhead alarms when one remainder's overhead is beyond the bound: at
// WARN, naming the cause, when the cause is known; else an ERROR, spend with
// no known source.
func (c *ccBook) checkOverhead(overhead, window float64, models []string, why overheadReason, label string) {
	bound := max(ccOverheadBoundUSD, ccOverheadBoundShare*window)
	if overhead <= bound {
		return
	}
	c.raise(accounting.Alarm{Invariant: accounting.InvOverheadBounded, Warn: why.known,
		Detail: fmt.Sprintf("session %s %s: overhead $%.4f is over the bound $%.2f (CC's cost for the window $%.4f): %s — %s",
			c.session, label, overhead, bound, window, strings.Join(models, "; "), why.cause)})
}

// onlyOutput reports whether output is the only class t bills.
func onlyOutput(t modelinfo.Tokens) bool {
	for class, n := range t {
		if n != 0 && class != modelinfo.ClassOutput {
			return false
		}
	}
	return true
}

// checkDivergence compares, per model, CC's own cost since this process
// launched with the ledger's price of everything booked in the process that CC
// counts (#2111 §8.1). Run once the booked set is exactly what CC counted: at
// a quiet point's remainder and at exit. Interrupted calls a CC before
// 2.1.326 counts nowhere are in neither side and are shown beside (from
// 2.1.326 CC counts them, and they are booked on the ledger's side, #3264);
// an unbilled refused
// attempt (#2200) is taken off CC's side, which counts it though it was not
// billed, and shown beside too. A model with an
// unpriced booking is skipped: invClassNoRate / invModelNotInTable already
// alarmed on it.
func (c *ccBook) checkDivergence(mu map[string]ModelUsage, label string) {
	var off []string
	models := map[string]bool{}
	for m := range mu {
		models[m] = true
	}
	for m := range c.procBooked {
		models[m] = true
	}
	for _, m := range slices.Sorted(maps.Keys(models)) {
		cc := mu[m].CostUSD - c.launchBase[m].CostUSD - c.unbilled[m]
		booked := c.procBooked[m]
		if booked == nil {
			booked = &countedSum{tokens: modelinfo.Tokens{}}
		}
		// Tiered models are checked too: the #2382 skip for CC bug #84223 was
		// removed 2026-10-31 (Dick), after 0 of 606 subagent calls on CC 2.1.314
		// were booked without their final record (94% on 2.1.306).
		if booked.unpriced || (cc < ccDivergenceFloorUSD && booked.cost < ccDivergenceFloorUSD) {
			continue
		}
		diff := math.Abs(booked.cost - cc)
		if cc > 0 && diff/cc <= delegator.CostDivergenceTolerance {
			continue
		}
		pct := "n/a"
		if cc > 0 {
			pct = fmt.Sprintf("%.1f%%", 100*diff/cc)
		}
		off = append(off, fmt.Sprintf("%s: ledger $%.4f vs CC $%.4f (%s off; interrupted $%.4f and unbilled refusals $%.4f excluded; booked %s)",
			m, booked.cost, cc, pct, c.interrupted[m], c.unbilled[m], formatTokens(booked.tokens)))
	}
	if len(off) == 0 {
		return
	}
	c.alarm(accounting.InvCostDivergence, fmt.Sprintf("session %s %s: the ledger's price of this process differs from CC's own cost beyond %.0f%%: %s",
		c.session, label, 100*delegator.CostDivergenceTolerance, strings.Join(off, "; ")))
}

// formatTokens renders counts as "class=n, ..." in class order, zeros left out.
func formatTokens(t modelinfo.Tokens) string {
	var parts []string
	for _, class := range slices.Sorted(maps.Keys(t)) {
		if t[class] != 0 {
			parts = append(parts, fmt.Sprintf("%s=%d", class, t[class]))
		}
	}
	return strings.Join(parts, ", ")
}

// splitRemainderTTL gives a remainder's TTL-unknown cache writes their 5m/1h
// split, solved from CC's own cost of the interval on the call's model
// (ccCost: modelUsage costUSD less the baseline's) less the counted calls'
// cost. It books the solved split, or on failure leaves the writes unknown —
// priced at the 1h rate — and alarms, never silently.
func (c *ccBook) splitRemainderTTL(call *accounting.Call, ccCost float64, counted *countedSum, label string) {
	w := call.Tokens[modelinfo.ClassCacheWrite]
	x5m, err := solveRemainderTTL(call.Model, call.BilledAt, call.Tokens, ccCost, counted)
	if err != nil {
		call.Detail["ttl"] = "unsolved"
		c.alarm(accounting.InvRemainderTTLUnsolved, fmt.Sprintf("session %s %s %s: %d remainder cache writes priced at the 1h rate: %v",
			c.session, label, call.Model, w, err))
		return
	}
	delete(call.Tokens, modelinfo.ClassCacheWrite)
	call.Tokens[modelinfo.ClassCacheWrite5m] += x5m
	call.Tokens[modelinfo.ClassCacheWrite1h] += w - x5m
	call.ClassMethod = accounting.ClassMethodSolved
	call.Detail["ttl"] = "solved"
}

// solveRemainderTTL returns how many of r's TTL-unknown cache writes were 5m.
// Every other class of r is priced from its counts, so with the remainder's
// cost known the 5m count x is the one unknown:
//
//	x = (r priced with every unknown write at 1h − its cost) / (rate_1h − rate_5m)
//
// where its cost is ccCost less the counted calls' (the migration's solve,
// migrate.go solveWindow, on a live interval). As there, x is accepted only
// as an integer, to accounting.SolveTolerance, in [0, writes]: modelinfo's
// rates and CC's agree exactly (#2131), so a split that does not reproduce
// CC's cost exactly means the interval's inputs are wrong, not the rates.
func solveRemainderTTL(model string, at time.Time, r modelinfo.Tokens, ccCost float64, counted *countedSum) (int, error) {
	w := r[modelinfo.ClassCacheWrite]
	countedCost := 0.0
	if counted != nil {
		if counted.unpriced {
			return 0, fmt.Errorf("a counted call on %s is unpriced, so the remainder's cost is unknown", model)
		}
		countedCost = counted.cost
	}
	// The remainder is a sum of calls: base rates, never a prompt-size tier.
	rm, ok := modelinfo.ResolveRateModel(model, at, 0)
	if !ok {
		return 0, fmt.Errorf("%s is not in the price table", model)
	}
	rates, _ := modelinfo.RatesAsOf(rm, at)
	r5m, has5m := rates[modelinfo.ClassCacheWrite5m]
	r1h, has1h := rates[modelinfo.ClassCacheWrite1h]
	if !has5m || !has1h || r1h <= r5m {
		return 0, fmt.Errorf("%s has no distinct 5m and 1h write rates", model)
	}
	all1h, priced := modelinfo.CostAsOfPrompt(model, at, r, 0)
	if !priced {
		return 0, fmt.Errorf("the remainder on %s is unpriced", model)
	}
	perToken := (r1h - r5m) / 1_000_000
	x := (all1h - (ccCost - countedCost)) / perToken
	n := math.Round(x)
	if math.Abs(x-n) > accounting.SolveTolerance || n < 0 || n > float64(w) {
		return 0, fmt.Errorf("CC's cost $%.9f (counted calls $%.9f) implies %.6f 5m writes of %d, not an exact split",
			ccCost, countedCost, x, w)
	}
	return int(n), nil
}

// billed reports whether any class of t is non-zero.
func billed(t modelinfo.Tokens) bool {
	for _, n := range t {
		if n != 0 {
			return true
		}
	}
	return false
}

// exit flushes the process: every open tail's last call, every result, and the
// last remainder — from the cost-state record CC appended at a graceful close,
// else from the last result, which can only understate.
func (c *ccBook) exit() {
	for _, agent := range slices.Sorted(maps.Keys(c.agents)) {
		c.tailClosed(agent)
	}
	c.settle(true)
	c.closeWindows(c.window)
	// A run whose result never came ends with its process. A foci turn still
	// open ends when the agent layer completes it (ccLedger.turnEnded).
	for _, w := range slices.Sorted(maps.Keys(c.runTurn)) {
		c.runEnded(c.runTurn[w], c.now(), "")
	}
	final, label := c.costState, "exit"
	if final == nil {
		final, label = c.lastMU, "exit-last-result"
	}
	if final != nil {
		c.remainder(c.window, final, label, c.now().UTC())
	}
	if c.copies > 0 {
		c.lg.Infof("ledger: %d transcript line(s) dropped as copies of calls not made by this process (F1b)", c.copies)
	}
}
