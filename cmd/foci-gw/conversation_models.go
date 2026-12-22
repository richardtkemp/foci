package main

import (
	"foci/internal/agent"
	"foci/internal/delegator/accounting"
	"foci/internal/log"
)

// backfillConversationModels gives every resumable conversation made before
// foci recorded its model (#3508) one from the cost ledger, which has the
// model of every call. Without it the first start of a release that keeps them
// would still move each open chat to its model name's newest model. It runs at
// every start and normally finds nothing: a conversation has a record from its
// first model call on.
func backfillConversationModels(m *agent.DelegatedManager) {
	l := accounting.Live()
	if l == nil {
		return // no ledger to read: those chats launch on their model name
	}
	lg := log.NewComponentLogger("agent:" + m.AgentID)
	n, err := m.BackfillConversationModels(func(sessionKey string) (string, error) {
		return l.LastModel(m.Spec.LedgerKey, sessionKey)
	})
	switch {
	case err != nil:
		lg.Warnf("record the model of the conversations made before foci kept it: %v (they launch on their model name)", err)
	case n > 0:
		lg.Infof("recorded the model of %d conversation(s) made before foci kept it", n)
	}
}
