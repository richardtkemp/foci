package ccstream

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"foci/internal/delegator/accounting"
	"foci/internal/modelinfo"
	"foci/internal/sqlite"
)

// #3264: from CC 2.1.326 modelUsage counts an aborted request (input and cache
// as reported, output as an estimate from the partial blocks). Probed with a
// fake API on the work Mac (clutch notes/3264): an interrupted main call with
// input 1111 / cache_read 2222 / placeholder output 1 on its line came back in
// modelUsage as 1111 / 2222 / 30 on 2.1.326 and 2.1.335, and was absent on
// 2.1.325. A subagent call aborted mid-stream (interrupt or stop_task) was
// counted the same way.

// overheadOf returns the one overhead remainder booked, or nil.
func overheadOf(calls []bookedCall) *bookedCall {
	var over *bookedCall
	for i := range calls {
		if calls[i].kind == accounting.KindOverhead {
			over = &calls[i]
		}
	}
	return over
}

// detailOf reads the detail JSON of the call booked under key.
func detailOf(t *testing.T, tb *testBook, key string) map[string]any {
	t.Helper()
	db, err := sqlite.OpenReadOnly(tb.path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var raw string
	if err := db.QueryRow(`SELECT COALESCE(detail, '{}') FROM api_calls WHERE call_key = ?`, key).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	d := map[string]any{}
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		t.Fatal(err)
	}
	return d
}

// TestInterruptedMainCallCountedFromCC2_1_326: on a CC that counts aborted
// requests, an interrupted main-thread call is still booked interrupted and
// priced, but it is subtracted from the remainder, so the remainder holds only
// the output CC estimated beyond the line's placeholder (29), and the ledger's
// side of the divergence check holds the call. Before the fix it was kept out
// of the subtraction: its input and cache were booked a second time as
// overhead, and the divergence check (interrupted on neither side) stayed
// silent.
func TestInterruptedMainCallCountedFromCC2_1_326(t *testing.T) {
	for _, v := range []string{"2.1.326", "2.1.335"} {
		t.Run(v, func(t *testing.T) {
			tb := newTestBook(t, nil)
			tb.setVersion(v)
			tb.streamNamed("m1", "", "T1", tb.clock)
			m1 := line("m1", opus, tb.clock, "", 11110, 1, 222200, 0, 0)
			tb.mainLine(m1)
			credited := modelinfo.Tokens{modelinfo.ClassInput: 11110, modelinfo.ClassOutput: 30, modelinfo.ClassCacheRead: 222200}
			ccCost := mustCost(t, opus, credited)
			tb.result(map[string]ModelUsage{opus: {InputTokens: 11110, OutputTokens: 30, CacheReadInputTokens: 222200, CostUSD: ccCost}}, 0, "", tb.clock)
			tb.advance(time.Second)

			calls := tb.calls(t)
			got := find(calls, "m1")
			if got == nil || got.finality != accounting.FinalityInterrupted || !got.cost.Valid || got.cost.Float64 <= 0 {
				t.Fatalf("m1 = %+v, want an interrupted, priced call", got)
			}
			if d := detailOf(t, tb, "m1"); d["cc_counted"] != true {
				t.Errorf("m1 detail = %v, want cc_counted true", d)
			}
			over := overheadOf(calls)
			if over == nil || over.tokens[modelinfo.ClassOutput] != 29 || over.tokens[modelinfo.ClassInput] != 0 ||
				over.tokens[modelinfo.ClassCacheRead] != 0 {
				t.Errorf("overhead = %+v, want output 29 only (CC's estimate less the placeholder); calls %+v", over, calls)
			}
			if n := tb.alarmsOf(accounting.InvNegativeRemainder) + tb.alarmsOf(accounting.InvCostDivergence); n != 0 {
				t.Errorf("alarms = %+v, want none", tb.alarms)
			}
			p := tb.procBooked[opus]
			if p == nil || p.tokens[modelinfo.ClassInput] != 11110 || math.Abs(p.cost-ccCost) > 1e-9 {
				t.Errorf("ledger side of the divergence check = %+v, want the interrupted call in it at CC's cost %.6f", p, ccCost)
			}
			if tb.interrupted[opus] != 0 {
				t.Errorf("interrupted (uncounted) = %.6f, want 0 on %s", tb.interrupted[opus], v)
			}
		})
	}
}

// TestInterruptedMainCallUncountedBeforeCC2_1_326 is the control: on 2.1.325
// CC counts the interrupted call nowhere (the probe's modelUsage was empty),
// so it stays out of the subtraction and the remainder is exact.
func TestInterruptedMainCallUncountedBeforeCC2_1_326(t *testing.T) {
	tb := newTestBook(t, nil)
	tb.setVersion("2.1.325")
	tb.streamNamed("m1", "", "T1", tb.clock)
	tb.mainLine(line("m1", opus, tb.clock, "", 11110, 1, 222200, 0, 0))
	tb.streamNamed("m2", "", "T2", tb.clock)
	tb.mainLine(line("m2", opus, tb.clock, "end_turn", 10, 5, 20, 0, 0))
	tb.result(map[string]ModelUsage{opus: {InputTokens: 10, OutputTokens: 5, CacheReadInputTokens: 20}}, 0, "", tb.clock)
	tb.advance(time.Second)

	calls := tb.calls(t)
	if got := find(calls, "m1"); got == nil || got.finality != accounting.FinalityInterrupted {
		t.Fatalf("m1 = %+v, want interrupted", got)
	}
	if d := detailOf(t, tb, "m1"); d["cc_counted"] != nil {
		t.Errorf("m1 detail = %v, want no cc_counted", d)
	}
	if n := tb.alarmsOf(accounting.InvNegativeRemainder); n != 0 {
		t.Errorf("negative remainder alarmed: %+v", tb.alarms)
	}
	if over := overheadOf(calls); over != nil && len(over.tokens.NonZero()) != 0 {
		t.Errorf("overhead = %+v, want none", over)
	}
	if tb.interrupted[opus] <= 0 {
		t.Errorf("interrupted (uncounted) = %.6f, want m1's price", tb.interrupted[opus])
	}
}

// TestSubagentAbortedCountedFromCC2_1_326: a subagent call cut off mid-stream
// (no api-request after its line, then the bare interrupt) books interrupted;
// on 2.1.326+ CC counts it, so it is subtracted and nothing is booked twice.
func TestSubagentAbortedCountedFromCC2_1_326(t *testing.T) {
	tb := newTestBook(t, nil)
	tb.setVersion("2.1.335")
	tb.tailOpened("agent-a", "T1")
	tb.subSignal("agent-a", ccSignalRequest)
	tb.subLine("agent-a", "T1", line("cut", opus, tb.clock, "", 3333, 1, 4444, 0, 0))
	tb.subSignal("agent-a", ccSignalInterrupt)
	tb.tailClosed("agent-a")
	tb.result(map[string]ModelUsage{opus: {InputTokens: 3333, OutputTokens: 31, CacheReadInputTokens: 4444}}, 0, "", tb.clock)
	tb.advance(time.Second)

	calls := tb.calls(t)
	if cut := find(calls, "cut"); cut == nil || cut.finality != accounting.FinalityInterrupted {
		t.Fatalf("cut = %+v, want interrupted", cut)
	}
	over := overheadOf(calls)
	if over == nil || over.tokens[modelinfo.ClassOutput] != 30 || over.tokens[modelinfo.ClassInput] != 0 ||
		over.tokens[modelinfo.ClassCacheRead] != 0 {
		t.Errorf("overhead = %+v, want output 30 only", over)
	}
	if n := tb.alarmsOf(accounting.InvNegativeRemainder); n != 0 {
		t.Errorf("negative remainder alarmed: %+v", tb.alarms)
	}
}

func TestCountsAborted(t *testing.T) {
	for _, tc := range []struct {
		v    string
		set  bool
		want bool
	}{
		{"", false, true}, // not reported: a current CC
		{"2.1.325", true, false},
		{"2.1.326", true, true},
		{"2.1.335", true, true},
		{"2.1.335 (Claude Code)", true, true},
		{"2.0.999", true, false},
		{"2.2.0", true, true},
		{"1.9.400", true, false},
		{"garbage", true, true}, // unparsed: a current CC
	} {
		tb := newTestBook(t, nil)
		if tc.set {
			tb.version.Store(&tc.v)
		}
		if got := tb.countsAborted(); got != tc.want {
			t.Errorf("countsAborted(%q) = %v, want %v", tc.v, got, tc.want)
		}
	}
}
