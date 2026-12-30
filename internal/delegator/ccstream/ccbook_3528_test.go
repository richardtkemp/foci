package ccstream

import (
	"path/filepath"
	"testing"
	"time"

	"foci/internal/delegator/accounting"
	"foci/internal/log"
	"foci/internal/modelinfo"
)

// TestMidRunCompactionIsNoCacheBust (#3528): Claude Code compacting inside a
// run books the compaction only at the run's result, after the calls that
// follow it. The boundary itself already starts a new cache lineage, so the
// first of those calls is no bust; without a boundary the same drop is one.
func TestMidRunCompactionIsNoCacheBust(t *testing.T) {
	for _, compacted := range []bool{true, false} {
		l, _, err := accounting.Open(filepath.Join(t.TempDir(), "api.db"), accounting.Options{NoBackup: true})
		if err != nil {
			t.Fatal(err)
		}
		accounting.SetLive(l)
		var got []accounting.CacheReport
		accounting.CacheReportHook = func(r accounting.CacheReport) { got = append(got, r) }
		t.Cleanup(func() { accounting.CacheReportHook = nil; accounting.SetLive(nil); _ = l.Close() })

		session := map[bool]string{true: "cap/c3528", false: "cap/c3528x"}[compacted] // the watch is process-wide
		clock := bookStart
		c := newCCBook(l, log.NewComponentLogger("ccstream-test"), session, "cap", time.Time{}, nil)
		c.now = func() time.Time { return clock }
		call := func(id string, read int) {
			clock = clock.Add(time.Second)
			c.streamNamed(id, "", session+"@1", clock)
			c.mainLine(&ccLine{id: id, model: opus, stopReason: "end_turn", complete: true, at: clock,
				tokens: modelinfo.Tokens{modelinfo.ClassCacheRead: read, modelinfo.ClassCacheWrite1h: 1000}, method: accounting.ClassMethodObserved})
		}
		call("m1", 400000)
		if compacted {
			clock = clock.Add(time.Second)
			c.compactBoundary(session+"@1", clock)
		}
		call("m2", 12000)

		if want := map[bool]int{true: 0, false: 1}[compacted]; len(got) != want {
			t.Errorf("compacted %v: reports = %v, want %d", compacted, got, want)
		}
	}
}
