package codex

import (
	"fmt"
	"testing"

	"foci/internal/delegator/accounting"
)

// cycleLine is one thread/tokenUsage/updated: a cycle that read cached tokens
// and sent uncached new ones, with the thread's running total after it.
func cycleLine(cached, uncached, total int) []byte {
	return []byte(fmt.Sprintf(`{"method":"thread/tokenUsage/updated","params":{"threadId":"th_1","turnId":"tu_1","tokenUsage":{`+
		`"last":{"inputTokens":%[1]d,"cachedInputTokens":%[2]d,"cacheWriteInputTokens":0,"outputTokens":10,"reasoningOutputTokens":0,"totalTokens":%[3]d},`+
		`"total":{"inputTokens":%[4]d,"cachedInputTokens":%[2]d,"cacheWriteInputTokens":0,"outputTokens":10,"reasoningOutputTokens":0,"totalTokens":%[5]d},"modelContextWindow":500000}}}`,
		cached+uncached, cached, cached+uncached+10, total-10, total))
}

// TestCodexAutoCompactionIsNoCacheBust (#3528): codex compacts by itself
// inside an open turn and the next cycle re-sends only the summary (the counts
// of the work Mac's b1798073235, 24 Dec 07:48-07:51). The cache watch reports
// nothing; the same drop with no compaction before it is a bust.
func TestCodexAutoCompactionIsNoCacheBust(t *testing.T) {
	for _, compacted := range []bool{true, false} {
		t.Run(fmt.Sprintf("compacted=%v", compacted), func(t *testing.T) {
			b, _, _, _ := ledgerFacade(t)
			b.startOpts.SessionKey = fmt.Sprintf("test/session3528-%v", compacted) // the watch is process-wide
			openLedgerTurn(t, b, b.startOpts.SessionKey+"@1")
			var got []accounting.CacheReport
			accounting.CacheReportHook = func(r accounting.CacheReport) { got = append(got, r) }
			t.Cleanup(func() { accounting.CacheReportHook = nil })

			b.dispatch(cycleLine(446349, 2248, 1_000_000))
			if compacted {
				b.dispatch([]byte(compactedItem))
				b.dispatch([]byte(zeroedAfterCompaction))
			}
			b.dispatch(cycleLine(5632, 41116, 1_046_758))

			if compacted && len(got) != 0 {
				t.Errorf("the first cycle after a compaction is reported: %v", got)
			}
			if !compacted && (len(got) != 1 || got[0].Class != accounting.CacheClassBust) {
				t.Errorf("reports = %v, want one bust", got)
			}
		})
	}
}
