package agent

import (
	"strings"
	"time"

	"foci/internal/delegator"
)

// apiRetrySeen is one API retry a backend reported, with when foci saw it.
type apiRetrySeen struct {
	retry delegator.APIRetry
	at    time.Time
}

// lastAPIRetryMaxAge bounds how long a retry record is kept with no output
// after it. Records are dropped by output (noteBackendProgress), not by the
// turn's end: a timed-out keepalive and the turn-end bookkeeping read the
// record after the turn has ended (#3353). This age drops the records of
// sessions that never produce output again (a closed fork), so the map
// does not grow without bound. Claude Code repeats a long wait's api_retry
// about every 30 s, so a live retry loop keeps its record fresh.
const lastAPIRetryMaxAge = 6 * time.Hour

// noteLastAPIRetryLocked records r as sk's last API retry, seen at now, and
// drops records older than lastAPIRetryMaxAge. Caller holds inFlightMu.
func (a *Agent) noteLastAPIRetryLocked(sk string, r delegator.APIRetry, now time.Time) {
	if sk == "" {
		return
	}
	if a.lastAPIRetry == nil {
		a.lastAPIRetry = map[string]apiRetrySeen{}
	}
	for k, seen := range a.lastAPIRetry {
		if now.Sub(seen.at) > lastAPIRetryMaxAge {
			delete(a.lastAPIRetry, k)
		}
	}
	a.lastAPIRetry[sk] = apiRetrySeen{retry: r, at: now}
}

// LastAPIRetry returns the latest API retry the backend of sessionKey, or of a
// branch of it, reported at or after since with no output after it (#3353).
// A keepalive runs on a fork of its session (sessionKey/bN), so the timed-out
// keepalive's caller finds its turn's retry through the branch. ok is false
// when there is none: the turn was not retrying when it ended.
func (a *Agent) LastAPIRetry(sessionKey string, since time.Time) (r delegator.APIRetry, at time.Time, ok bool) {
	if sessionKey == "" {
		return r, at, false
	}
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	prefix := sessionKey + "/"
	for k, seen := range a.lastAPIRetry {
		if k != sessionKey && !strings.HasPrefix(k, prefix) {
			continue
		}
		if seen.at.Before(since) || (ok && !seen.at.After(at)) {
			continue
		}
		r, at, ok = seen.retry, seen.at, true
	}
	return r, at, ok
}

// turnEndQueryExcuse says why a query to the backend just after ts ended may
// go unanswered, or "" when nothing explains it (#3353). A backend still in
// an API retry loop (a network outage: Claude Code retrying with
// status=none) does not answer its control requests, and a turn foci
// cancelled is usually one stuck that way. Its failure is then a
// consequence of the cause the cancelling caller logged at WARN.
func (a *Agent) turnEndQueryExcuse(ts *TurnState) string {
	if r, _, ok := a.LastAPIRetry(ts.SessionKey, ts.StartedAt); ok {
		return "the backend was retrying an API call: " + r.LogFields()
	}
	if ts.Ctx != nil && ts.Ctx.Err() != nil {
		return "the turn was cancelled"
	}
	return ""
}
