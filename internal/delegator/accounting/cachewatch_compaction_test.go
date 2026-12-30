package accounting

import (
	"errors"
	"testing"
	"time"

	"foci/internal/modelinfo"
)

// watchReports collects every cache report of a fresh watch, end to end
// through the live ledger l. restart replaces the watch with an empty one, as
// a gateway restart does: only api.db survives.
func watchReports(t *testing.T, l *Ledger) (got *[]CacheReport, restart func()) {
	t.Helper()
	useLive(t, l)
	saved := watch
	restart = func() { watch = newCacheWatch() }
	restart()
	got = &[]CacheReport{}
	CacheReportHook = func(r CacheReport) { *got = append(*got, r) }
	t.Cleanup(func() { CacheReportHook, watch = nil, saved })
	return got, restart
}

// cacheCall books one call of session s on the user turn s+"@1".
func cacheCall(t *testing.T, backend, s, key, actor, kind string, when time.Time, tok modelinfo.Tokens) {
	t.Helper()
	cacheCallOn(t, Turn{TurnID: s + "@1", Session: s, AgentID: "a", Backend: backend, Source: SourceUser, StartedAt: at("0h")},
		key, actor, kind, when, tok)
}

// cacheCallOn books one call on turn tn.
func cacheCallOn(t *testing.T, tn Turn, key, actor, kind string, when time.Time, tok modelinfo.Tokens) {
	t.Helper()
	if err := Record(tn, Call{
		Key: key, Backend: tn.Backend, Provider: "p", Model: watchModel, Session: tn.Session, AgentID: "a",
		TurnID: tn.TurnID, Actor: actor, Kind: kind, Finality: FinalityCompleted, ClassMethod: ClassMethodUnknown,
		BilledAt: when, Tokens: tok,
	}); err != nil {
		t.Fatalf("Record %s: %v", key, err)
	}
}

// compactionTurn is a compaction's own turn, as every backend records one.
func compactionTurn(backend, s string, when time.Time) Turn {
	return Turn{TurnID: MintTurnID(s, KindCompaction, when), Session: s, AgentID: "a", Backend: backend,
		Source: SourceCompaction, StartedAt: when, EndedAt: when, ActivityClosedAt: when}
}

func rw(read, write int) modelinfo.Tokens {
	return modelinfo.Tokens{modelinfo.ClassInput: 2248, modelinfo.ClassCacheRead: read, modelinfo.ClassCacheWrite: write}
}

// TestCacheWatch_RecordedCompactionIsNoBust (#3528): however a backend
// records a compaction (a turn with no call, a call with no cache tokens on
// the open turn, a call on a compaction turn), the first call after it is no
// bust, in the same process and after a restart in between, on every backend;
// the next call whose read drops still is one.
func TestCacheWatch_RecordedCompactionIsNoBust(t *testing.T) {
	when := at("7h51m10s")
	records := map[string]func(t *testing.T, backend, s string){
		"a turn with no call": func(t *testing.T, backend, s string) {
			if err := RecordTurn(compactionTurn(backend, s, when)); err != nil {
				t.Fatal(err)
			}
		},
		"a call with no cache tokens": func(t *testing.T, backend, s string) {
			cacheCall(t, backend, s, "k", "", KindCompaction, when, modelinfo.Tokens{modelinfo.ClassInput: 449000})
		},
		"a call-kind call on a compaction turn": func(t *testing.T, backend, s string) {
			cacheCallOn(t, compactionTurn(backend, s, when), "k", "", KindCall, when.Add(time.Second), rw(448597, 0))
		},
	}
	for name, record := range records {
		for _, backend := range []string{BackendCCStream, BackendCodex, BackendOpencode, BackendAPI} {
			for _, restarted := range []bool{false, true} {
				l, _ := openLedger(t)
				got, restart := watchReports(t, l)
				const s = "a/c1"
				cacheCall(t, backend, s, "c1", "", KindCall, at("7h48m25s"), rw(446349, 0))
				record(t, backend, s)
				if restarted {
					restart()
				}
				cacheCall(t, backend, s, "c2", "", KindCall, at("7h51m13s"), rw(5632, 0))
				if len(*got) != 0 {
					t.Errorf("%s, %s, restarted %v: the first call after the compaction is reported: %v", name, backend, restarted, *got)
				}
				*got = nil
				cacheCall(t, backend, s, "c3", "", KindCall, at("7h51m20s"), rw(46000, 0))
				cacheCall(t, backend, s, "c4", "", KindCall, at("7h51m30s"), rw(5632, 0))
				if len(*got) != 1 || (*got)[0].Class != CacheClassBust || (*got)[0].Expected != 46000 {
					t.Errorf("%s, %s, restarted %v: a real bust later: got %v, want one", name, backend, restarted, *got)
				}
			}
		}
	}
}

// TestCacheWatch_CompactionExcusesOnlyWhatItCompacted (#3528): a compaction
// must not hide a real bust. It excuses neither its own call, nor another
// thread of the session, nor a call after one that already followed it; and a
// compaction that was rolled back never happened.
func TestCacheWatch_CompactionExcusesOnlyWhatItCompacted(t *testing.T) {
	const s = "a/c1"
	first := func(t *testing.T) {
		cacheCall(t, BackendOpencode, s, "c1", "", KindCall, at("1h"), rw(200000, 0))
	}
	drop := func(t *testing.T) {
		cacheCall(t, BackendOpencode, s, "drop", "", KindCall, at("1h3m"), rw(5000, 0))
	}
	cases := map[string]func(t *testing.T, l *Ledger){
		"the compaction's own call": func(t *testing.T, _ *Ledger) {
			first(t)
			cacheCallOn(t, compactionTurn(BackendOpencode, s, at("1h1m")), "k", "", KindCompaction, at("1h1m5s"), rw(5000, 0))
		},
		"a subagent's compaction": func(t *testing.T, _ *Ledger) {
			first(t)
			cacheCallOn(t, compactionTurn(BackendOpencode, s, at("1h1m")), "k", "sub", KindCompaction, at("1h1m5s"), rw(50000, 0))
			drop(t)
		},
		"a compaction recorded late": func(t *testing.T, _ *Ledger) {
			first(t)
			if err := RecordTurn(compactionTurn(BackendOpencode, s, at("59m"))); err != nil {
				t.Fatal(err)
			}
			drop(t)
		},
		"a rolled-back compaction": func(t *testing.T, l *Ledger) {
			first(t)
			if err := l.Update(func(tx *Tx) error {
				if err := tx.RecordTurn(compactionTurn(BackendOpencode, s, at("1h1m"))); err != nil {
					return err
				}
				return errors.New("roll back")
			}); err == nil {
				t.Fatal("the transaction committed")
			}
			drop(t)
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			l, _ := openLedger(t)
			got, _ := watchReports(t, l)
			run(t, l)
			if len(*got) != 1 || (*got)[0].Class != CacheClassBust {
				t.Errorf("reports = %v, want one bust", *got)
			}
		})
	}

	// The same after a restart, where api.db is all there is to go by.
	t.Run("a subagent's compaction, restarted", func(t *testing.T) {
		l, _ := openLedger(t)
		got, restart := watchReports(t, l)
		first(t)
		cacheCallOn(t, compactionTurn(BackendOpencode, s, at("1h1m")), "k", "sub", KindCompaction, at("1h1m5s"), rw(50000, 0))
		restart()
		drop(t)
		if len(*got) != 1 {
			t.Errorf("reports = %v, want one bust", *got)
		}
	})
}

// TestCacheWatch_ForkAroundACompactionTurn (#3528): a fork of a session whose
// last event is a compaction turn has nothing to be checked against, before
// and after a restart; and a fork that compacts before its first call is not
// held to its source's prefix.
func TestCacheWatch_ForkAroundACompactionTurn(t *testing.T) {
	now := time.Now()
	for _, restarted := range []bool{false, true} {
		l, _ := openLedger(t)
		got, restart := watchReports(t, l)
		cacheCall(t, BackendCodex, "f/c1", "c1", "", KindCall, now.Add(-4*time.Minute), rw(100000, 0))
		cacheCall(t, BackendCodex, "f/c2", "c2", "", KindCall, now.Add(-4*time.Minute), rw(100000, 0))
		if err := RecordTurn(compactionTurn(BackendCodex, "f/c1", now.Add(-3*time.Minute))); err != nil {
			t.Fatal(err)
		}
		if restarted {
			restart()
		}
		if expected, known := NoteCacheFork("f/c1/b1", "f/c1"); expected != 0 || !known {
			t.Errorf("restarted %v: fork of a compacted source expects %d (known %v), want 0, known", restarted, expected, known)
		}
		NoteCacheFork("f/c2/b1", "f/c2")
		if err := RecordTurn(compactionTurn(BackendCodex, "f/c2/b1", now.Add(-2*time.Minute))); err != nil {
			t.Fatal(err)
		}
		cacheCall(t, BackendCodex, "f/c1/b1", "b1", "", KindCall, now.Add(-time.Minute), rw(5000, 0))
		cacheCall(t, BackendCodex, "f/c2/b1", "b2", "", KindCall, now.Add(-time.Minute), rw(5000, 0))
		if len(*got) != 0 {
			t.Errorf("restarted %v: unexpected reports: %v", restarted, *got)
		}
	}
}

// TestCacheWatch_CompactionTurnWithoutALedger (#3528): with no api.db
// configured the watch still hears of a compaction turn, as it does of calls.
func TestCacheWatch_CompactionTurnWithoutALedger(t *testing.T) {
	got, _ := watchReports(t, nil)
	cacheCall(t, BackendCodex, "n/c1", "c1", "", KindCall, at("1h"), rw(100000, 0))
	if err := RecordTurn(compactionTurn(BackendCodex, "n/c1", at("1h1m"))); err != nil {
		t.Fatal(err)
	}
	cacheCall(t, BackendCodex, "n/c1", "c2", "", KindCall, at("1h2m"), rw(5000, 0))
	if len(*got) != 0 {
		t.Errorf("unexpected reports: %v", *got)
	}
}
