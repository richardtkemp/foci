package main

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"foci/internal/app"
)

// lockScreenRequest is POST /lockscreen's body (#3365).
type lockScreenRequest struct {
	// Message is shown on the lock screen; required, at most
	// app.LockScreenMaxMessageRunes characters.
	Message string `json:"message"`
	// Duration is a Go duration ("20m", "1h30m"); required, at most
	// app.LockScreenMaxDuration.
	Duration string `json:"duration"`
	// Source names the caller in the event log (e.g. an agent id); optional.
	Source string `json:"source"`
}

// lockScreenCancelRequest is POST /lockscreen/cancel's optional body.
type lockScreenCancelRequest struct {
	Source string `json:"source"`
}

// lockScreenMaxBodyBytes caps a lock screen request body: a 500-character
// message is at most 2 KB of UTF-8, so 16 KiB is generous and bounded.
const lockScreenMaxBodyBytes = 16 << 10

// lockScreenAPI is what the handlers call; the app package's functions in
// production, fakes in tests.
type lockScreenAPI struct {
	start  func(message string, d time.Duration, source string) (app.LockScreenStartResult, error)
	cancel func(source string) (string, error)
	status func(events int) (app.LockScreenStatusResult, error)
}

var defaultLockScreenAPI = lockScreenAPI{
	start:  app.StartLockScreen,
	cancel: app.CancelLockScreen,
	status: app.LockScreenStatus,
}

// handleLockScreen serves /lockscreen:
//
//	POST {"message","duration","source"} starts a lock screen on every app
//	     device, replacing any running one; answers app.LockScreenStartResult.
//	GET  [?events=N] answers app.LockScreenStatusResult: the running lock
//	     (null when none), the devices that can show it now, and the newest
//	     N events (default 20), newest first.
func handleLockScreen(api lockScreenAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			var req lockScreenRequest
			if !decodeCappedJSONAt(w, r, &req, lockScreenMaxBodyBytes) {
				return
			}
			if req.Duration == "" {
				http.Error(w, `duration is required (a Go duration such as "20m" or "1h30m")`, http.StatusBadRequest)
				return
			}
			d, err := time.ParseDuration(req.Duration)
			if err != nil {
				http.Error(w, `duration must be a Go duration such as "20m" or "1h30m": `+err.Error(), http.StatusBadRequest)
				return
			}
			if err := app.ValidateLockScreenStart(req.Message, d); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			res, err := api.start(req.Message, d, req.Source)
			if err != nil {
				writeLockScreenError(w, "POST /lockscreen", err)
				return
			}
			httpLog.Infof("POST /lockscreen: started %s for %s (source %q, %d device(s) connected)", res.Lock.ID, d, req.Source, len(res.Devices))
			writeJSON(w, http.StatusOK, res)
		case http.MethodGet:
			n := 0
			if v := r.URL.Query().Get("events"); v != "" {
				var err error
				if n, err = strconv.Atoi(v); err != nil || n < 0 {
					http.Error(w, "events must be a non-negative integer", http.StatusBadRequest)
					return
				}
			}
			res, err := api.status(n)
			if err != nil {
				writeLockScreenError(w, "GET /lockscreen", err)
				return
			}
			writeJSON(w, http.StatusOK, res)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// handleLockScreenCancel serves POST /lockscreen/cancel: ends the running
// lock screen on every device. Answers {"cancelled": "<id>"}, or
// {"cancelled": null} when none was running.
func handleLockScreenCancel(api lockScreenAPI) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req lockScreenCancelRequest
		if r.ContentLength != 0 {
			if !decodeCappedJSONAt(w, r, &req, lockScreenMaxBodyBytes) {
				return
			}
		}
		id, err := api.cancel(req.Source)
		if err != nil {
			writeLockScreenError(w, "POST /lockscreen/cancel", err)
			return
		}
		var out struct {
			Cancelled *string `json:"cancelled"`
		}
		if id != "" {
			out.Cancelled = &id
			httpLog.Infof("POST /lockscreen/cancel: cancelled %s (source %q)", id, req.Source)
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func writeLockScreenError(w http.ResponseWriter, route string, err error) {
	if errors.Is(err, app.ErrAppNotRunning) {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	httpLog.Errorf("%s: %v", route, err)
	http.Error(w, err.Error(), http.StatusBadRequest)
}
