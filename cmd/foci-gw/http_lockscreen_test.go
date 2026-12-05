package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"foci/internal/app"
)

type lockScreenCalls struct {
	msg    string
	d      time.Duration
	source string
	starts int
	events int
	cancel string
}

func lockScreenRig(t *testing.T, startErr error) (*http.ServeMux, *lockScreenCalls) {
	t.Helper()
	calls := &lockScreenCalls{}
	api := lockScreenAPI{
		start: func(m string, d time.Duration, s string) (app.LockScreenStartResult, error) {
			calls.starts++
			calls.msg, calls.d, calls.source = m, d, s
			if startErr != nil {
				return app.LockScreenStartResult{}, startErr
			}
			return app.LockScreenStartResult{Lock: app.LockScreenView{ID: "L1", Message: m}, Devices: []string{"phone"}}, nil
		},
		cancel: func(s string) (string, error) {
			calls.cancel = s
			if s == "none" {
				return "", nil
			}
			return "L1", nil
		},
		status: func(n int) (app.LockScreenStatusResult, error) {
			calls.events = n
			return app.LockScreenStatusResult{Devices: []string{}, Events: []app.LockScreenEventRecord{}}, nil
		},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/lockscreen", handleLockScreen(api))
	mux.HandleFunc("/lockscreen/cancel", handleLockScreenCancel(api))
	return mux, calls
}

func TestLockScreenHTTP_Start(t *testing.T) {
	mux, calls := lockScreenRig(t, nil)
	w := postJSON(mux, "/lockscreen", `{"message":"Take a break!","duration":"20m","source":"polaris"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d %s", w.Code, w.Body.String())
	}
	if calls.msg != "Take a break!" || calls.d != 20*time.Minute || calls.source != "polaris" {
		t.Errorf("start got %+v", calls)
	}
	var res app.LockScreenStartResult
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.Lock.ID != "L1" || len(res.Devices) != 1 {
		t.Errorf("body = %s (%v)", w.Body.String(), err)
	}
}

func TestLockScreenHTTP_StartRefusesBadInput(t *testing.T) {
	mux, calls := lockScreenRig(t, nil)
	for _, body := range []string{
		`{"message":"x"}`,
		`{"message":"x","duration":"soon"}`,
		`{"message":"x","duration":"0s"}`,
		`{"message":"x","duration":"25h"}`,
		`{"message":"","duration":"5m"}`,
		`not json`,
	} {
		if w := postJSON(mux, "/lockscreen", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: code = %d, want 400", body, w.Code)
		}
	}
	if calls.starts != 0 {
		t.Errorf("a refused body reached start %d time(s)", calls.starts)
	}
}

func TestLockScreenHTTP_AppNotRunningIs503(t *testing.T) {
	mux, _ := lockScreenRig(t, app.ErrAppNotRunning)
	if w := postJSON(mux, "/lockscreen", `{"message":"x","duration":"5m"}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("code = %d, want 503", w.Code)
	}
}

func TestLockScreenHTTP_StatusAndCancel(t *testing.T) {
	mux, calls := lockScreenRig(t, nil)
	req := httptest.NewRequest(http.MethodGet, "/lockscreen?events=5", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK || calls.events != 5 || !strings.Contains(w.Body.String(), `"lock":null`) {
		t.Errorf("status: %d %s events=%d", w.Code, w.Body.String(), calls.events)
	}
	req = httptest.NewRequest(http.MethodGet, "/lockscreen?events=-1", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("events=-1: code = %d, want 400", w.Code)
	}

	w = postJSON(mux, "/lockscreen/cancel", `{"source":"polaris"}`)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"cancelled":"L1"`) || calls.cancel != "polaris" {
		t.Errorf("cancel: %d %s", w.Code, w.Body.String())
	}
	w = postJSON(mux, "/lockscreen/cancel", `{"source":"none"}`)
	if !strings.Contains(w.Body.String(), `"cancelled":null`) {
		t.Errorf("cancel with none: %s", w.Body.String())
	}
	w = postJSON(mux, "/lockscreen/cancel", ``)
	if w.Code != http.StatusOK {
		t.Errorf("cancel with no body: %d %s", w.Code, w.Body.String())
	}
}
