package main

import (
	"fmt"
	"net/http"

	"foci/internal/agent"
)

// inFlightResponse is GET /in-flight's body (#3331): every piece of work in
// flight on the agents asked about, which a gateway restart would kill.
type inFlightResponse struct {
	Agents   []string             `json:"agents"`    // the agents reported on
	InFlight []agent.InFlightItem `json:"in_flight"` // never null: [] when idle
}

// handleInFlight serves GET /in-flight[?agent=<id>] (#3331): the read-only
// "is anything running?" answer a deploy gate needs. With no agent it covers
// every agent on the gateway (a deploy kills them all); with one, only that
// agent. It reads trackers only: it starts, resumes or creates nothing.
func handleInFlight(d httpHandlerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var insts []*agentInstance
		if id := r.URL.Query().Get("agent"); id != "" {
			inst, ok := d.agents.Get(id)
			if !ok {
				httpLog.Warnf("GET /in-flight: unknown agent %q", id)
				http.Error(w, fmt.Sprintf("unknown agent: %q", id), http.StatusBadRequest)
				return
			}
			insts = []*agentInstance{inst}
		} else {
			insts = d.agents.All()
		}
		resp := inFlightResponse{Agents: []string{}, InFlight: []agent.InFlightItem{}}
		for _, inst := range insts {
			resp.Agents = append(resp.Agents, inst.id)
			resp.InFlight = append(resp.InFlight, inst.ag.InFlightWork()...)
		}
		writeJSON(w, http.StatusOK, resp)
	}
}
