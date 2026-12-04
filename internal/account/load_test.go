package account

import (
	"fmt"
	"math"
	"testing"
	"time"

	"foci/internal/delegator"
)

// withActivity gives the fixture's accounts an activity source (the
// ledger's sessions per hour) that returns rows[key], filtered to (from, to].
func (f *pickFixture) withActivity(rows map[string][]SessionHour) {
	for key, a := range f.accts {
		key := key
		a.activity = func(from, to time.Time) ([]SessionHour, error) {
			var out []SessionHour
			for _, r := range rows[key] {
				if r.Last.After(from) && !r.Last.After(to) {
					out = append(out, r)
				}
			}
			return out, nil
		}
	}
}

func hourStart(t time.Time) time.Time { return time.Unix(hourOf(t)*3600, 0) }

// TestPick_BurstSpreads (#3362 requirement 1, the ticket's test): two
// accounts with equal figures and no new figure between the picks; six new
// sessions in a row split across both, not 6/0 (today's code put all six on
// the first).
func TestPick_BurstSpreads(t *testing.T) {
	f, accts := newPickFixture(t, "a", "b")
	f.report("a", map[string]float64{"five_hour": 30, "seven_day": 40})
	f.report("b", map[string]float64{"five_hour": 30, "seven_day": 40})
	p := NewPool(memStore{}, accts...)
	n := map[string]int{}
	for i := range 6 {
		n[p.For(fmt.Sprintf("agent/c%d", i)).Key()]++
	}
	if n["a"] != 3 || n["b"] != 3 {
		t.Errorf("six new sessions split %v, want 3/3", n)
	}
}

// TestPick_CountsActiveSessionsFromTheLedger (#3362 requirement 2 and Q1): a
// session with a call on an account in the last 5h counts as load on it, so
// a new session goes to the other account of equal figures; a session whose
// last call is older than 5h does not count.
func TestPick_CountsActiveSessionsFromTheLedger(t *testing.T) {
	now := time.Now()
	f, accts := newPickFixture(t, "a", "b")
	f.report("a", map[string]float64{"five_hour": 30, "seven_day": 40})
	f.report("b", map[string]float64{"five_hour": 30, "seven_day": 40})
	recent := now.Add(-time.Hour)
	f.withActivity(map[string][]SessionHour{
		"a": {{Session: "other/c1", Hour: hourStart(recent), Last: recent}},
	})
	p := NewPool(memStore{}, accts...)
	if got := p.For("agent/c1"); got != f.accts["b"] {
		t.Fatalf("new session on %s, want b: a has a session active on it", got.Key())
	}

	old := now.Add(-6 * time.Hour)
	f2, accts2 := newPickFixture(t, "a", "b")
	f2.report("a", map[string]float64{"five_hour": 30, "seven_day": 40})
	f2.report("b", map[string]float64{"five_hour": 30, "seven_day": 40})
	f2.withActivity(map[string][]SessionHour{
		"a": {{Session: "other/c1", Hour: hourStart(old), Last: old}},
	})
	if got := NewPool(memStore{}, accts2...).For("agent/c1"); got != f2.accts["a"] {
		t.Errorf("new session on %s, want a: a session idle 6h is no load (tie to the first)", got.Key())
	}
}

// TestPick_PlacedSessionStopsCounting (#3362 requirement 5): a session the
// pool bound counts for 5h after the bind, then no longer (it made no call).
func TestPick_PlacedSessionStopsCounting(t *testing.T) {
	f, accts := newPickFixture(t, "a", "b")
	f.report("a", map[string]float64{"five_hour": 30, "seven_day": 40})
	f.report("b", map[string]float64{"five_hour": 30, "seven_day": 40})
	p := NewPool(memStore{}, accts...)
	if got := p.For("agent/c1"); got != f.accts["a"] {
		t.Fatalf("first session on %s, want a", got.Key())
	}
	now := time.Now()
	if got := p.pick(now.Add(time.Hour)); got != f.accts["b"] {
		t.Errorf("1h after the bind the pick is %s, want b (c1 is load on a)", got.Key())
	}
	if got := p.pick(now.Add(5*time.Hour + time.Minute)); got != f.accts["a"] {
		t.Errorf("5h after the bind the pick is %s, want a (c1 no longer counts: tie to the first)", got.Key())
	}
}

// TestPick_LoadDoesNotOverrideTheOrder (#3362 requirement 4): load lowers an
// open account's score, but a held account is still passed over and a
// reached window still loses to a loaded open account.
func TestPick_LoadDoesNotOverrideTheOrder(t *testing.T) {
	now := time.Now()
	f, accts := newPickFixture(t, "a", "b")
	var rows []SessionHour
	for i := range 200 {
		rows = append(rows, SessionHour{Session: fmt.Sprintf("other/c%d", i), Hour: hourStart(now), Last: now.Add(-time.Minute)})
	}
	f.withActivity(map[string][]SessionHour{"a": rows})
	f.hold("b", false, now.Add(time.Hour))
	p := NewPool(memStore{}, accts...)
	if got := p.For("agent/c1"); got != f.accts["a"] {
		t.Errorf("new session on %s, want a: b is held, however loaded a is", got.Key())
	}

	f2, accts2 := newPickFixture(t, "a", "b")
	f2.withActivity(map[string][]SessionHour{"a": rows})
	if err := f2.hist.Save(delegator.UsageReport{Source: "t", ReceivedAt: now, Backend: "claude-code", Account: "b", AgentID: "x",
		Windows: []delegator.UsageReportWindow{{Window: "five_hour", Status: "rejected", LimitReached: true, ResetsAt: now.Add(time.Hour)}}}); err != nil {
		t.Fatal(err)
	}
	if got := NewPool(memStore{}, accts2...).For("agent/c1"); got != f2.accts["a"] {
		t.Errorf("new session on %s, want a: a reached window scores below any load", got.Key())
	}
}

// TestScore_LoadUnits (#3362 requirement 3): each active session takes the
// session load from both windows' allowance left (the 5h one pro rata when
// it resets within 5h), and the score is still the min of the two.
func TestScore_LoadUnits(t *testing.T) {
	f, _ := newPickFixture(t, "a")
	a := f.accts["a"]
	now := time.Now()
	f.report("a", map[string]float64{"five_hour": 50, "seven_day": 90}) // both reset in 3 h
	d := buildDemand([]*Account{a}, now)
	d.sessionLoad = 1
	// No history: the demand is 1 per hour. 5h left 50 x 0.1 = 5, 7d left 10.
	e := d.expect(now, now.Add(3*time.Hour))
	if got, want := d.score(a, now, 0), 5/e; math.Abs(got-want) > 1e-3 {
		t.Errorf("unloaded score = %v, want %v", got, want)
	}
	// Two sessions over 3 of 5 h: 2 x 1 x 0.6 = 1.2 off each window.
	if got, want := d.score(a, now, 2), (5-1.2)/e; math.Abs(got-want) > 1e-3 {
		t.Errorf("loaded score = %v, want %v", got, want)
	}
	// Twenty: the 5h window goes below 0, and stays the min.
	if got, want := d.score(a, now, 20), (5-12)/e; math.Abs(got-want) > 1e-3 {
		t.Errorf("overloaded score = %v, want %v", got, want)
	}
}

// TestLearnSessionLoad (#3362 Q2): the weight is the pool's 7d demand per
// active-session hour times 5h; with too little history it is not learned.
func TestLearnSessionLoad(t *testing.T) {
	// 100 hours, 2 sessions each with a call every hour: 200 active-session
	// hours (the first hours count the 5h before from too), 10% demand.
	hourly := map[int64]float64{}
	active := map[int64]map[string]bool{}
	for h := int64(-4); h < 100; h++ {
		active[h] = map[string]bool{"s1": true, "s2": true}
		if h >= 0 {
			hourly[h] = 0.1
		}
	}
	w, ok := learnSessionLoad(hourly, active, 0, 100)
	if !ok || math.Abs(w-10.0/200*5) > 1e-9 {
		t.Errorf("load = %v, %v; want %v", w, ok, 10.0/200*5)
	}
	// One call at hour 0 makes s3 active for hours 0-4 (5 session-hours).
	active2 := map[int64]map[string]bool{0: {"s3": true}}
	if w, ok := learnSessionLoad(map[int64]float64{0: 1}, active2, 0, 10); ok {
		t.Errorf("learned %v from 5 active-session hours, want not learned", w)
	}
	if w, ok := learnSessionLoad(map[int64]float64{}, active, 0, 100); ok {
		t.Errorf("learned %v with no demand, want not learned", w)
	}
}

// TestBuildDemand_LearnsSessionLoad (#3362 Q2): buildDemand learns the weight
// from the accounts' readings and activity, and keeps the default without
// history.
func TestBuildDemand_LearnsSessionLoad(t *testing.T) {
	now := time.Now()
	f, accts := newPickFixture(t, "a")
	if d := buildDemand(accts, now); d.sessionLoad != defaultSessionLoad {
		t.Fatalf("no history: load = %v, want the default %v", d.sessionLoad, defaultSessionLoad)
	}
	// 7d readings 72 h ago at 10% and 24 h ago at 30%: 20% demand; one
	// session with a call in every hour from 80 h ago.
	reset := now.Add(5 * 24 * time.Hour)
	for _, r := range []struct {
		at  time.Time
		pct float64
	}{{now.Add(-72 * time.Hour), 10}, {now.Add(-24 * time.Hour), 30}} {
		v := r.pct
		if err := f.hist.Save(delegator.UsageReport{Source: "t", ReceivedAt: r.at, Backend: "claude-code", Account: "a", AgentID: "x",
			Windows: []delegator.UsageReportWindow{{Window: "seven_day", Used: &v, UsedUnit: delegator.UsageUnitPercent, ResetsAt: reset}}}); err != nil {
			t.Fatal(err)
		}
	}
	var rows []SessionHour
	for h := hourOf(now.Add(-80 * time.Hour)); h < hourOf(now); h++ {
		at := time.Unix(h*3600, 0)
		rows = append(rows, SessionHour{Session: "agent/c1", Hour: at, Last: at.Add(time.Minute)})
	}
	f.withActivity(map[string][]SessionHour{"a": rows})
	d := buildDemand(accts, now)
	// Span: from the first reading's hour to now's hour; one session active
	// in every hour of it; the demand is the 20% rise.
	span := float64(d.hour - hourOf(now.Add(-72*time.Hour)))
	want := 20 / span * 5
	if math.Abs(d.sessionLoad-want) > 1e-6 {
		t.Errorf("load = %v, want %v (20%% over %v session-hours x 5)", d.sessionLoad, want, span)
	}
}
