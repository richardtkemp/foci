package agent

import (
	"context"
	"testing"
	"time"

	"foci/internal/account"
	"foci/internal/compaction"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/modelinfo"
	"foci/internal/session"
)

// windowMock is a live backend that reports a context window, as ccstream
// (get_context_usage), codex (config/read) and opencode (providers) do.
type windowMock struct {
	*mockBackendDM
	wnd delegator.ContextWindow
	// asked, when set, gets each query's context deadline.
	asked func(time.Time)
}

func (m *windowMock) GetContextWindow(ctx context.Context) (*delegator.ContextWindow, error) {
	if m.asked != nil {
		d, _ := ctx.Deadline()
		m.asked(d)
	}
	w := m.wnd
	return &w, nil
}

const (
	rcwCatalogue = 1_050_000 // the model catalogue's window (a stand-in for model_caps)
	rcwModel     = "model-m" // the model the sessions ask for
	rcwReported  = "prov/model-m"
)

// newWindowAgent is one foci process's Agent over idx: accounts acct-a and
// acct-b, sessions on rcwModel, whose live backends report wnd. A new call
// over the same idx is a restart.
func newWindowAgent(t *testing.T, idx *session.SessionIndex, wnd delegator.ContextWindow) *Agent {
	t.Helper()
	mgr, _ := newTestManager(t, idx)
	mgr.NewBackend = func() (delegator.Delegator, error) {
		return &windowMock{mockBackendDM: &mockBackendDM{running: true}, wnd: wnd}, nil
	}
	mk := func(key string) *account.Account {
		return account.New(account.Options{Backend: "codex", Spec: delegator.AccountSpec{Key: key}})
	}
	mgr.Accounts = account.NewPool(idx, mk("acct-a"), mk("acct-b"))
	return &Agent{
		AgentID:          "test-agent",
		Model:            rcwModel,
		SessionIndex:     idx,
		DelegatedManager: mgr,
		ModelMetaFn: func(string) modelinfo.ModelMeta {
			return modelinfo.ModelMeta{ContextWindow: rcwCatalogue}
		},
	}
}

// report has sk's live backend report its window (the path a turn's end and
// the usage hold take: LearnContextLimit -> refreshContextFromBackend).
func report(t *testing.T, a *Agent, sk string) {
	t.Helper()
	if _, err := a.DelegatedManager.Get(context.Background(), sk); err != nil {
		t.Fatalf("Get %s: %v", sk, err)
	}
	a.LearnContextLimit(context.Background(), sk)
}

// TestReportedContextWindow_SurvivesRestartPerAccount (#3333 Q10): the window
// a backend reported for a session on account A running model M is stored,
// and after a restart (a fresh Agent, no live backend) a session on A + M
// gets it, not the catalogue. A session on account B with the same model
// does not. A newer report overwrites the stored one.
func TestReportedContextWindow_SurvivesRestartPerAccount(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	const skA, skA2, skB = "test-agent/a1", "test-agent/a2", "test-agent/b1"
	for sk, acct := range map[string]string{skA: "acct-a", skA2: "acct-a", skB: "acct-b"} {
		if err := idx.SetSessionMetadata(sk, session.MetaKeyAccount, acct); err != nil {
			t.Fatal(err)
		}
	}

	before := newWindowAgent(t, idx, delegator.ContextWindow{MaxTokens: 475_000, Model: rcwReported})
	if got := before.SessionContextLimit(skA); got != rcwCatalogue {
		t.Fatalf("before any report: limit %d, want the catalogue %d", got, rcwCatalogue)
	}
	report(t, before, skA)
	if got := before.SessionContextLimit(skA); got != 475_000 {
		t.Fatalf("live: limit %d, want the reported 475000", got)
	}

	// Restart: a fresh Agent; no backend has reported in this process.
	after := newWindowAgent(t, idx, delegator.ContextWindow{MaxTokens: 500_000, Model: rcwReported})
	if got := after.SessionContextLimit(skA); got != 475_000 {
		t.Errorf("after restart, A+M session: limit %d, want the stored 475000 (catalogue is %d)", got, rcwCatalogue)
	}
	if got := after.SessionContextLimit(skA2); got != 475_000 {
		t.Errorf("after restart, another A+M session: limit %d, want the stored 475000", got)
	}
	if got := after.SessionContextLimit(skB); got != rcwCatalogue {
		t.Errorf("after restart, B+M session: limit %d, want the catalogue %d (A's window must not apply to B)", got, rcwCatalogue)
	}

	// Once the stored value is older than the TTL the backend is asked again,
	// and the newer report overwrites it.
	for _, m := range []string{rcwModel, rcwReported} {
		if err := idx.SaveReportedContextWindow("acct-a", m, 475_000, time.Now().Add(-25*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	report(t, after, skA2)
	again := newWindowAgent(t, idx, delegator.ContextWindow{})
	if got := again.SessionContextLimit(skA); got != 500_000 {
		t.Errorf("after a newer report and a restart: limit %d, want 500000", got)
	}
	if got := again.SessionContextLimit(skB); got != rcwCatalogue {
		t.Errorf("B+M after A's newer report: limit %d, want the catalogue %d", got, rcwCatalogue)
	}
}

// TestReportedContextWindow_KeyedByRequestedAndReportedModel: the backend
// reports a resolved model name ("prov/model-m") that foci does not persist
// as the session's model, so after a restart SessionModel is the requested
// name again. The window is stored under both.
func TestReportedContextWindow_KeyedByRequestedAndReportedModel(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	const sk = "test-agent/a1"
	if err := idx.SetSessionMetadata(sk, session.MetaKeyAccount, "acct-a"); err != nil {
		t.Fatal(err)
	}
	report(t, newWindowAgent(t, idx, delegator.ContextWindow{MaxTokens: 475_000, Model: rcwReported}), sk)
	for _, m := range []string{rcwModel, rcwReported} {
		n, err := idx.ReportedContextWindow("acct-a", m)
		if err != nil || n != 475_000 {
			t.Errorf("stored window for acct-a/%s = %d, %v; want 475000", m, n, err)
		}
	}
	if n, _ := idx.ReportedContextWindow("acct-b", rcwModel); n != 0 {
		t.Errorf("stored window for acct-b/%s = %d, want none", rcwModel, n)
	}
}

// TestReducedContextWindow_SingleCutFromModelWindow (#3350): Claude Code
// reports its own lowered auto-compact window (600K from a /autocompact
// value on the work Mac, 400K from the 2.1.334 rollout) for opus-5-5. foci's
// threshold is the single cut from the model's 1M window, not a cut of the
// lowered one; the lowered window is neither held nor stored, so a restart
// does not bring it back.
func TestReducedContextWindow_SingleCutFromModelWindow(t *testing.T) {
	t.Parallel()
	const model = "claude-opus-5-5"
	full := modelinfo.ContextWindow(model)
	if full != 1_000_000 {
		t.Fatalf("catalogue window for %s = %d, want 1000000 (test premise)", model, full)
	}
	for _, lowered := range []int{600_000, 400_000} {
		idx := newTestSessionIndex(t)
		const sk = "test-agent/a1"
		if err := idx.SetSessionMetadata(sk, session.MetaKeyAccount, "acct-a"); err != nil {
			t.Fatal(err)
		}
		wnd := delegator.ContextWindow{MaxTokens: lowered, Reduced: true, Model: "claude/" + model}
		a := newWindowAgent(t, idx, wnd)
		a.Model = model
		a.ModelMetaFn = nil
		a.Compactor = compaction.NewCompactor(nil, 0.8)
		report(t, a, sk)

		if got := a.SessionContextLimit(sk); got != full {
			t.Errorf("reported %d (reduced): limit %d, want the model's %d", lowered, got, full)
		}
		want := int64(a.Compactor.EffectiveThreshold(full))
		if got := a.CompactionLimitTokens(sk); got != want {
			t.Errorf("reported %d (reduced): compaction at %d, want the single cut %d from %d (a cut of the reduced window is %d)",
				lowered, got, want, full, a.Compactor.EffectiveThreshold(lowered))
		}
		for _, m := range []string{model, "claude/" + model} {
			if n, _ := idx.ReportedContextWindow("acct-a", m); n != 0 {
				t.Errorf("reported %d (reduced): stored %d for %s, want nothing stored", lowered, n, m)
			}
		}
	}
}

// TestUnreducedContextWindow_BackendWindowKept (#3350): a window the backend
// reports as the model's own keeps precedence over the catalogue: Claude Code
// runs claude-sonnet-4-6 at 200K ("model-default") where the catalogue says
// 1M, and cutting from 1M would put foci's threshold past the real window.
func TestUnreducedContextWindow_BackendWindowKept(t *testing.T) {
	t.Parallel()
	idx := newTestSessionIndex(t)
	const sk = "test-agent/a1"
	if err := idx.SetSessionMetadata(sk, session.MetaKeyAccount, "acct-a"); err != nil {
		t.Fatal(err)
	}
	a := newWindowAgent(t, idx, delegator.ContextWindow{MaxTokens: 200_000, Model: rcwReported})
	report(t, a, sk)
	if got := a.SessionContextLimit(sk); got != 200_000 {
		t.Errorf("unreduced report: limit %d, want the reported 200000 (catalogue %d)", got, rcwCatalogue)
	}
}

// TestStoredContextWindow_ReusedWithinTTL (#3540): a new session whose account
// and model have a window stored within context_window_ttl does not ask its
// backend; a missing, older or other-account one does, and TTL 0 always asks.
// The query's deadline is context_window_timeout.
func TestStoredContextWindow_ReusedWithinTTL(t *testing.T) {
	t.Parallel()
	const sk = "test-agent/a1"
	live := func(ttl, timeout time.Duration) *config.ResolvedCompaction {
		return &config.ResolvedCompaction{ContextWindowTTL: ttl, ContextWindowTimeout: timeout}
	}
	for _, tc := range []struct {
		name    string
		acct    string        // account the stored row is for; "" = no row
		age     time.Duration // the row's age
		live    *config.ResolvedCompaction
		asks    bool
		timeout time.Duration
	}{
		{"nothing stored", "", 0, nil, true, 30 * time.Second},
		{"fresh", "acct-a", 23 * time.Hour, nil, false, 0},
		{"older than 24h", "acct-a", 25 * time.Hour, nil, true, 30 * time.Second},
		{"other account", "acct-b", time.Hour, nil, true, 30 * time.Second},
		{"ttl 0", "acct-a", time.Minute, live(0, 7*time.Minute), true, 7 * time.Minute},
		{"ttl 1h, row 2h old", "acct-a", 2 * time.Hour, live(time.Hour, 7*time.Minute), true, 7 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			idx := newTestSessionIndex(t)
			if err := idx.SetSessionMetadata(sk, session.MetaKeyAccount, "acct-a"); err != nil {
				t.Fatal(err)
			}
			if err := idx.SaveReportedContextWindow(tc.acct, rcwModel, 475_000, time.Now().Add(-tc.age)); err != nil {
				t.Fatal(err)
			}
			a := newWindowAgent(t, idx, delegator.ContextWindow{})
			if tc.live != nil {
				a.LiveConfigFn = func() *config.ResolvedAgentConfig {
					return &config.ResolvedAgentConfig{Compaction: *tc.live}
				}
			}
			var asks int
			var deadline time.Time
			a.DelegatedManager.NewBackend = func() (delegator.Delegator, error) {
				return &windowMock{
					mockBackendDM: &mockBackendDM{running: true},
					wnd:           delegator.ContextWindow{MaxTokens: 500_000, Model: rcwReported},
					asked:         func(d time.Time) { asks++; deadline = d },
				}, nil
			}
			start := time.Now()
			report(t, a, sk)
			want, wantAsks := 475_000, 0
			if tc.asks {
				want, wantAsks = 500_000, 1
			}
			if asks != wantAsks {
				t.Fatalf("backend asked %d times, want %d", asks, wantAsks)
			}
			if got := a.SessionContextLimit(sk); got != want {
				t.Errorf("limit %d, want %d", got, want)
			}
			if tc.asks && (deadline.Before(start.Add(tc.timeout)) || deadline.After(time.Now().Add(tc.timeout))) {
				t.Errorf("query deadline is %v after the start, want %v", deadline.Sub(start), tc.timeout)
			}
		})
	}
}
