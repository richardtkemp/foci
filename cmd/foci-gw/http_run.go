package main

import (
	"encoding/json"
	"fmt"
	"net/http"

	"foci/internal/tools"
)

// runRequest is POST /run's body.
type runRequest struct {
	Agent string `json:"agent"` // required: the script acts as this agent
}

// runLease is the one JSON line POST /run answers: the environment that gives
// a bash script the agent's foci_* functions.
type runLease struct {
	Sock    string `json:"foci_sock"` // FOCI_SOCK
	BashEnv string `json:"bash_env"`  // BASH_ENV
}

// handleRun returns the handler for POST /run (#3558): it opens an exec bridge
// for a script that runs outside any agent session, on the named agent's own
// tools, and keeps it open until the caller disconnects. The open request is
// the lease, so a script that is killed leaves no bridge behind.
//
// Only the gateway's Unix socket serves it: the bridge accepts the gateway's
// own user alone, so an API key holder must not be able to open one.
func handleRun(resolveAgent agentResolver) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if _, ok := r.Context().Value(peerUIDKey{}).(uint32); !ok {
			http.Error(w, "/run is served on the gateway's Unix socket only", http.StatusForbidden)
			return
		}
		var req runRequest
		if !decodeCappedJSON(w, r, &req) {
			return
		}
		if req.Agent == "" {
			http.Error(w, "agent is required: the script acts as that agent, name one", http.StatusBadRequest)
			return
		}
		inst, ok := resolveAgent(req.Agent)
		if !ok {
			httpLog.Warnf("POST /run: unknown agent %q", req.Agent)
			http.Error(w, fmt.Sprintf("unknown agent: %q", req.Agent), http.StatusBadRequest)
			return
		}
		reg := tools.RegistryForScript(agentToolRegistry(inst.ag))
		if reg == nil {
			http.Error(w, fmt.Sprintf("agent %q has no tool a script may call (foci_client needs the app platform)", req.Agent), http.StatusServiceUnavailable)
			return
		}

		bridge, err := tools.NewScriptExecBridge(reg, inst.id)
		if err != nil {
			httpLog.Errorf("POST /run: agent=%s: %v", inst.id, err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		defer bridge.Close()

		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(runLease{Sock: bridge.SockPath(), BashEnv: bridge.FuncsPath()}); err != nil {
			return // the caller has gone
		}
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		// The server's 30s limits do not end this wait: net/http lifts the read
		// limit while it watches for the disconnect, and nothing more is written.
		<-r.Context().Done()
	}
}
