package main

import (
	"errors"
	"fmt"
	"net/http"

	"foci/internal/account"
)

// Naming the account a session runs on (#3492). /send and /branch take an
// "account" field (foci send / foci branch --account): the session the
// request runs on is pinned to that account of the agent's pool
// (Agent.PinAccount) instead of taking the pick, so a routine that needs one
// login's claude.ai connectors always runs on it. A name that matches no
// account is a 400 that lists the agent's accounts; a session already
// running on another account is a 409, and nothing runs. When the named
// account cannot run the session now (a usage hold, a login owed), the
// request still goes on it and waits there, and the response carries
// accountNoticeHeader saying why and until when (the foci CLI prints it on
// stderr).

// accountNoticeHeader carries Agent.PinAccount's notice on a response.
const accountNoticeHeader = "X-Foci-Account-Notice"

// errBranchAccount wraps a branch refused because it cannot run on the
// account its caller named (account.PinConflictError). The HTTP handler
// answers 409.
var errBranchAccount = errors.New("branch cannot run on the named account")

// accountErrorStatus is the HTTP status for a PinAccount / CheckBranchAccount
// error: 409 when the session (or the branch's source) runs on another
// account, else 400 (no such account, or an agent with none).
func accountErrorStatus(err error) int {
	var conflict *account.PinConflictError
	if errors.As(err, &conflict) {
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

// checkRequestAccount answers 400 and returns false when name (non-empty)
// names no account of inst's pool; the request then runs nothing.
func checkRequestAccount(w http.ResponseWriter, inst *agentInstance, name, endpoint string) bool {
	if name == "" {
		return true
	}
	if _, err := inst.ag.Accounts().Find(name); err != nil {
		httpLog.Warnf("POST %s: agent=%s account %q: %v", endpoint, inst.id, name, err)
		http.Error(w, fmt.Sprintf("bad account: %v", err), http.StatusBadRequest)
		return false
	}
	return true
}

// pinRequestAccount pins sessionKey to the account name names (a no-op for
// an empty name) and sets accountNoticeHeader when that account cannot run
// it now. On an error it answers (accountErrorStatus) and returns false;
// nothing has run.
func pinRequestAccount(w http.ResponseWriter, inst *agentInstance, sessionKey, name, endpoint string) bool {
	if name == "" {
		return true
	}
	_, notice, err := inst.ag.PinAccount(sessionKey, name)
	if err != nil {
		httpLog.Warnf("POST %s: agent=%s session=%s account %q: %v", endpoint, inst.id, sessionKey, name, err)
		http.Error(w, fmt.Sprintf("bad account: %v", err), accountErrorStatus(err))
		return false
	}
	if notice != "" {
		w.Header().Set(accountNoticeHeader, notice)
	}
	return true
}
