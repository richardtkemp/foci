package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"foci/internal/agent"
)

// TestHandleInFlight proves GET /in-flight (#3331) reports every agent when
// none is named, only the named one otherwise, answers [] (never null) when
// idle, and refuses an unknown agent and a non-GET.
func TestHandleInFlight(t *testing.T) {
	busy := &agent.Agent{AgentID: "a"}
	busy.SetTurnInFlightForTest("a/c1", true)
	idle := &agent.Agent{AgentID: "b"}
	d := httpHandlerDeps{agents: registryOf(t,
		&agentInstance{id: "a", ag: busy},
		&agentInstance{id: "b", ag: idle},
	)}
	h := handleInFlight(d)

	get := func(url string) (int, inFlightResponse, string) {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, url, nil))
		var resp inFlightResponse
		if rec.Code == http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("%s: decode %q: %v", url, rec.Body.String(), err)
			}
		}
		return rec.Code, resp, rec.Body.String()
	}

	code, resp, _ := get("/in-flight")
	if code != http.StatusOK || len(resp.Agents) != 2 || len(resp.InFlight) != 1 {
		t.Fatalf("all agents: code %d resp %+v, want 2 agents, 1 item", code, resp)
	}
	if it := resp.InFlight[0]; it.Agent != "a" || it.Session != "a/c1" || it.Kind != agent.InFlightTurn {
		t.Errorf("item = %+v, want a's turn on a/c1", it)
	}

	code, resp, body := get("/in-flight?agent=b")
	if code != http.StatusOK || len(resp.Agents) != 1 || resp.Agents[0] != "b" || len(resp.InFlight) != 0 {
		t.Errorf("agent b: code %d resp %+v, want b only, nothing in flight", code, resp)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &raw); err != nil || string(raw["in_flight"]) != "[]" {
		t.Errorf("idle body = %s, want in_flight: []", body)
	}

	if code, _, _ := get("/in-flight?agent=zz"); code != http.StatusBadRequest {
		t.Errorf("unknown agent: code %d, want 400", code)
	}
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest(http.MethodPost, "/in-flight", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST: code %d, want 405", rec.Code)
	}
}
