// conversation_model.go — which exact model a backend conversation runs on
// (#3508).
//
// An agent is configured with a model NAME ("opus"), and a Claude Code release
// decides which model that is. The prompt cache is per model, so a chat that
// resumed on the name after the release moved it would rewrite its whole
// history. So foci records, beside the backend's resume id, the exact model
// each conversation runs on, and launches it on that. A compaction shrinks the
// history to a summary, so it is where the conversation goes back to the name:
// its next turn runs on what the name means then.
//
// The record belongs to the backend conversation, not to the session's
// settings: it is no override (SessionOverrides never lists it), a /reset or a
// lost transcript drops it with the resume id, and a fork takes its parent's.
// Only a backend with delegator.CapConversationModel has records.

package agent

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"foci/internal/delegator"
	"foci/internal/modelinfo"
	"foci/internal/session"
)

// conversationModel is the record of one conversation.
type conversationModel struct {
	// Name is the model name the conversation was launched for: the /model
	// override, a spawn's own model, else the configured one. The record
	// holds only while the session still asks for that name, so a changed
	// setting wins on the next launch. "" = not known (backfilled from the
	// cost ledger): it holds for a name that can stand for Model.
	// anyModelName = a fork's: it holds whatever the session asks for.
	Name string `json:"name,omitempty"`
	// Model is the exact model. "" = none: launch on the name (compacted, or
	// given a new model, since the last turn).
	Model string `json:"model,omitempty"`

	// temporary is a model the backend moved the session to by itself (a
	// refusal fallback). Relaunches keep it while the gateway runs; it is
	// never stored, so a gateway restart returns to Model.
	temporary string
}

const anyModelName = "*"

// modelMoveTimeout bounds the switch of a live process to another model after
// a compaction; the wait for the backend's reply is setModelControlTimeout's.
const modelMoveTimeout = setModelControlTimeout

func sameModel(a, b string) bool {
	return a != "" && modelinfo.Normalize(a) == modelinfo.Normalize(b)
}

func sameModelName(a, b string) bool {
	return strings.EqualFold(modelinfo.StripPrefix(a), modelinfo.StripPrefix(b))
}

// keepsConversationModels reports whether this backend's conversations are
// held to the exact model they run on.
func (m *DelegatedManager) keepsConversationModels() bool {
	return m != nil && m.Spec.Supports(delegator.CapConversationModel)
}

// modelNameCovers asks the backend whether name can stand for model
// (delegator.ConversationModeler), on an instance kept for the question.
func (m *DelegatedManager) modelNameCovers(name, model string) bool {
	m.modelerOnce.Do(func() {
		if m.NewBackend == nil {
			return
		}
		be, err := m.NewBackend()
		if err != nil {
			m.logger().Warnf("model names cannot be compared: %v", err)
			return
		}
		m.modeler, _ = delegator.As[delegator.ConversationModeler](be)
	})
	return m.modeler != nil && m.modeler.ModelNameCovers(name, model)
}

// conversationModelOf returns sessionKey's own record.
func (m *DelegatedManager) conversationModelOf(sessionKey string) (conversationModel, bool) {
	m.convModelMu.Lock()
	defer m.convModelMu.Unlock()
	return m.conversationModelLocked(sessionKey)
}

func (m *DelegatedManager) conversationModelLocked(sessionKey string) (conversationModel, bool) {
	if rec, cached := m.convModels[sessionKey]; cached {
		if rec == nil {
			return conversationModel{}, false
		}
		return *rec, true
	}
	var rec *conversationModel
	if m.SessionIndex != nil {
		raw, err := m.SessionIndex.GetSessionMetadata(sessionKey, session.MetaKeyConversationModel)
		if err != nil {
			m.logger().Warnf("read the conversation model of %s: %v", sessionKey, err)
			return conversationModel{}, false // not cached: the next read may work
		}
		if raw != "" {
			rec = &conversationModel{}
			if err := json.Unmarshal([]byte(raw), rec); err != nil {
				m.logger().Warnf("conversation model of %s is not readable (%v): launching on its model name", sessionKey, err)
				rec = nil
			}
		}
	}
	m.cacheConversationModelLocked(sessionKey, rec)
	if rec == nil {
		return conversationModel{}, false
	}
	return *rec, true
}

func (m *DelegatedManager) cacheConversationModelLocked(sessionKey string, rec *conversationModel) {
	if m.convModels == nil {
		m.convModels = make(map[string]*conversationModel)
	}
	m.convModels[sessionKey] = rec
}

// setConversationModel records rec for sessionKey, writing the row only when
// what is stored changes.
func (m *DelegatedManager) setConversationModel(sessionKey string, rec conversationModel) {
	m.convModelMu.Lock()
	defer m.convModelMu.Unlock()
	prev, had := m.conversationModelLocked(sessionKey)
	m.cacheConversationModelLocked(sessionKey, &rec)
	if m.SessionIndex == nil || (had && prev.Name == rec.Name && prev.Model == rec.Model) {
		return
	}
	raw, err := json.Marshal(rec)
	if err == nil {
		err = m.SessionIndex.SetSessionMetadata(sessionKey, session.MetaKeyConversationModel, string(raw))
	}
	if err != nil {
		m.logger().Warnf("record the conversation model of %s: %v", sessionKey, err)
	}
}

// forgetConversationModel drops sessionKey's record: its conversation is gone.
func (m *DelegatedManager) forgetConversationModel(sessionKey string) {
	if !m.keepsConversationModels() {
		return
	}
	m.convModelMu.Lock()
	defer m.convModelMu.Unlock()
	m.cacheConversationModelLocked(sessionKey, nil)
	if m.SessionIndex == nil {
		return
	}
	if err := m.SessionIndex.DeleteSessionMetadata(sessionKey, session.MetaKeyConversationModel); err != nil {
		m.logger().Warnf("clear the conversation model of %s: %v", sessionKey, err)
	}
}

// modelFor returns the exact model rec holds a session asking for name to, or
// "" when it does not. explicit marks a name given for this very session (a
// spawn's --model), which a fork's record does not outrank.
func (m *DelegatedManager) modelFor(rec conversationModel, name string, explicit bool) string {
	switch {
	case rec.Name == anyModelName && !explicit:
	case rec.Name == "" || rec.Name == anyModelName:
		if !m.modelNameCovers(name, rec.Model) {
			return ""
		}
	case !sameModelName(rec.Name, name):
		return ""
	}
	if rec.temporary != "" {
		return rec.temporary
	}
	return rec.Model
}

// conversationModelFor returns the exact model sessionKey's conversation runs
// on when it asks for name: its own record's, else, for a child without one,
// its root's (a fresh child shares the root's cached system prompt). "" = none
// known, or the record is not for that name.
func (m *DelegatedManager) conversationModelFor(sessionKey, name string) string {
	if !m.keepsConversationModels() {
		return ""
	}
	if rec, ok := m.conversationModelOf(sessionKey); ok {
		return m.modelFor(rec, name, false)
	}
	return m.rootConversationModel(sessionKey, name)
}

func (m *DelegatedManager) rootConversationModel(sessionKey, name string) string {
	root, child := rootKeyIfChild(sessionKey)
	if !child {
		return ""
	}
	rec, ok := m.conversationModelOf(root)
	if !ok {
		return ""
	}
	return m.modelFor(rec, name, false)
}

// launchModel returns the exact model to launch sessionKey on instead of
// name, or "" to launch on name. resuming: the launch resumes the session's
// own conversation, the only one its own record speaks for. explicit: name
// was given for this very session (batchSpec.model).
func (m *DelegatedManager) launchModel(sessionKey, name string, resuming, explicit bool) string {
	if !m.keepsConversationModels() {
		return ""
	}
	model := ""
	rec, ok := m.conversationModelOf(sessionKey)
	switch {
	case ok && resuming:
		model = m.modelFor(rec, name, explicit)
	case !explicit:
		model = m.rootConversationModel(sessionKey, name)
	}
	if sameModel(model, name) {
		return ""
	}
	return model
}

// modelNameFor is the model name sessionKey asks for now: what a launch
// starts from before launchModel.
func (m *DelegatedManager) modelNameFor(sessionKey string) string {
	if spec, ok := m.batchSpecFor(sessionKey); ok && spec.model != "" {
		return spec.model
	}
	if m.StartOpts.ModelFunc != nil {
		if name := m.StartOpts.ModelFunc(sessionKey); name != "" {
			return name
		}
	}
	return m.StartOpts.Model
}

// launchedFor returns the model name mb's process was last put on.
func (m *DelegatedManager) launchedFor(mb *managedBackend) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return mb.modelName
}

// noteModelSwitched records that sessionKey's live process was put on the
// model name the session asks for now (/model).
func (m *DelegatedManager) noteModelSwitched(sessionKey string) {
	if mb, ok := m.getManaged(sessionKey); ok {
		m.setLaunchedFor(mb, m.modelNameFor(sessionKey))
		mb.leaveModel.Store(false)
	}
}

func (m *DelegatedManager) setLaunchedFor(mb *managedBackend, name string) {
	m.mu.Lock()
	mb.modelName = name
	m.mu.Unlock()
}

// noteModelInUse records the model sessionKey's process runs on. Called when
// a model call of a turn has answered: that call wrote the conversation's
// prompt cache for the model.
func (m *DelegatedManager) noteModelInUse(sessionKey string, be delegator.Delegator) {
	if !m.keepsConversationModels() {
		return
	}
	mb, ok := m.getManaged(sessionKey)
	if !ok || mb.be != be || mb.leaveModel.Load() {
		return // leaveModel: a compaction moved the session off this model
	}
	rec, ok := m.runningModel(sessionKey, mb)
	if !ok {
		return
	}
	name := m.launchedFor(mb)
	if prev, had := m.conversationModelOf(sessionKey); had && prev.Name == anyModelName {
		name = anyModelName
	} else if !m.modelNameCovers(name, rec.Model) {
		// A name that is not one model's: never held to one.
		rec = conversationModel{}
	}
	rec.Name = name
	m.setConversationModel(sessionKey, rec)
}

// runningModel reads what mb's process runs on as a record without a name;
// false while the process has named no model.
func (m *DelegatedManager) runningModel(sessionKey string, mb *managedBackend) (conversationModel, bool) {
	cm, ok := delegator.As[delegator.ConversationModeler](mb.be)
	if !ok {
		return conversationModel{}, false
	}
	own := cm.OwnModel()
	if own == "" {
		return conversationModel{}, false
	}
	live := own
	if lr, ok := delegator.As[delegator.LiveModelReporter](mb.be); ok {
		if l := lr.LiveModel(); l != "" {
			live = l
		}
	}
	rec := conversationModel{Model: own}
	if !sameModel(live, own) {
		rec.temporary = live
	}
	// A process relaunched on the backend's own fallback model names it as its
	// own; it is still temporary.
	if prev, had := m.conversationModelOf(sessionKey); had && sameModel(prev.temporary, own) {
		rec = conversationModel{Model: prev.Model, temporary: live}
	}
	return rec, true
}

// followModelName makes sessionKey's next launch use the name it asks for.
func (m *DelegatedManager) followModelName(sessionKey string) {
	if m.keepsConversationModels() {
		m.setConversationModel(sessionKey, conversationModel{Name: m.modelNameFor(sessionKey)})
	}
}

// inheritConversationModel holds branchKey, a fork of parentKey's
// conversation, to the model parentKey runs on: its live process's, else the
// one its next launch would use. The fork's history is that model's cached
// prefix.
func (m *DelegatedManager) inheritConversationModel(parentKey, branchKey string) {
	if !m.keepsConversationModels() {
		return
	}
	if mb, ok := m.getManaged(parentKey); ok && mb.be.IsRunning() {
		if rec, ok := m.runningModel(parentKey, mb); ok {
			rec.Name = anyModelName
			m.setConversationModel(branchKey, rec)
			return
		}
	}
	rec, ok := m.conversationModelOf(parentKey)
	if !ok || m.modelFor(rec, m.modelNameFor(parentKey), false) == "" {
		return // the parent would launch on its name: so does the fork
	}
	rec.Name = anyModelName
	m.setConversationModel(branchKey, rec)
}

// moveConversationModel hands oldKey's record to newKey, which takes over its
// conversation (RemapSession).
func (m *DelegatedManager) moveConversationModel(oldKey, newKey string) {
	if !m.keepsConversationModels() {
		return
	}
	m.inheritConversationModel(oldKey, newKey)
	m.forgetConversationModel(oldKey)
}

// moveToNamedModel puts sessionKey's live process on the model its name means
// now, after a compaction. The process stays, so its background work does
// too. moved: the process now runs on another model. An error means it could
// not be moved and must be restarted (leaveModel is set).
func (m *DelegatedManager) moveToNamedModel(ctx context.Context, sessionKey string) (moved bool, err error) {
	if !m.keepsConversationModels() {
		return false, nil
	}
	mb, ok := m.getManaged(sessionKey)
	if !ok || !mb.be.IsRunning() {
		return false, nil // the next launch uses the name
	}
	name, live := m.modelNameFor(sessionKey), m.BackendLiveModel(sessionKey)
	if name == "" || sameModel(name, live) {
		return false, nil
	}
	target := name
	if resolved, err := m.resolveModelName(ctx, sessionKey, name); err != nil {
		// The process knows the name too, as its own release resolves it.
		m.logger().Warnf("cannot tell which model %q means now, so %s asks its own process for it: %v", name, sessionKey, err)
	} else {
		if m.modelNameCovers(resolved, live) {
			m.setLaunchedFor(mb, name)
			m.logger().Debugf("compacted session %s stays on %s: %q means it now", sessionKey, live, name)
			return false, nil
		}
		target = resolved
	}
	cs, ok := delegator.As[delegator.ControlSender](mb.be)
	if !ok {
		return false, nil
	}
	cctx, cancel := context.WithTimeout(ctx, modelMoveTimeout)
	defer cancel()
	if err := cs.SendControl(cctx, &delegator.SetModelRequest{Model: target}); err != nil {
		mb.leaveModel.Store(true)
		return false, err
	}
	m.setLaunchedFor(mb, name)
	m.logger().Infof("compacted session %s moved from %s to %s (model name %q)", sessionKey, live, target, name)
	return true, nil
}

func (m *DelegatedManager) resolveModelName(ctx context.Context, sessionKey, name string) (string, error) {
	be, err := m.newSessionBackend(sessionKey)
	if err != nil {
		return "", err
	}
	cm, ok := delegator.As[delegator.ConversationModeler](be)
	if !ok {
		return name, nil
	}
	return cm.ResolveModelName(ctx, name)
}

// BackfillConversationModels records the model of every resumable conversation
// that has no record: those made before foci kept one. lastModel is the model
// a session last ran on, "" for none (accounting.Ledger.LastModel). It returns
// how many it recorded; run again, it finds none.
func (m *DelegatedManager) BackfillConversationModels(lastModel func(sessionKey string) (string, error)) (int, error) {
	if !m.keepsConversationModels() || m.SessionIndex == nil {
		return 0, nil
	}
	return m.SessionIndex.BackfillSessionMetadataFunc(m.AgentID, session.MetaKeyCCResumeID, session.MetaKeyConversationModel,
		func(sessionKey string) (string, error) {
			model, err := lastModel(sessionKey)
			if err != nil {
				return "", err
			}
			raw, err := json.Marshal(conversationModel{Model: model})
			return string(raw), err
		})
}

// LaunchModelName is StartOptions.ModelFunc: the model a launch of sessionKey
// asks for. For a backend that keeps conversation models it is the name (the
// session's /model override, else its root's, else the agent's), from which
// the manager finds the exact model; for the others it is the model the
// session last ran on.
func (a *Agent) LaunchModelName(sessionKey string) string {
	if !a.DelegatedManager.keepsConversationModels() {
		return a.SessionModel(sessionKey)
	}
	t, _, _ := a.namedModelTuple(sessionKey)
	return t.Model
}

// followNamedModelAfterCompaction makes sessionKey's next turn run on what its
// model name means now (#3508). bounced: the compaction already restarted the
// backend, so the next launch does it. It reports whether it restarted the
// backend itself, which it does only when the live process refuses the move.
func (a *Agent) followNamedModelAfterCompaction(ctx context.Context, sessionKey string, bounced bool) bool {
	if !a.DelegatedManager.keepsConversationModels() {
		return false
	}
	if bounced {
		a.forgetReportedModel(sessionKey)
		return false
	}
	// The move must happen even when the command that compacted is cancelled.
	mctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	moved, err := a.DelegatedManager.moveToNamedModel(mctx, sessionKey)
	if err != nil {
		a.logger().Warnf("session=%s cannot change model after its compaction, so its backend restarts: %v", sessionKey, err)
		if !a.DelegatedManager.BounceAfterCompaction(sessionKey, false) {
			return false // deferred until its background work ends
		}
		a.forgetReportedModel(sessionKey)
		return true
	}
	if moved {
		a.forgetReportedModel(sessionKey)
		a.refreshContextFromBackend(mctx, sessionKey)
	}
	return false
}

// forgetReportedModel drops what the backend reported about a model the
// session has left: the model and its context window.
func (a *Agent) forgetReportedModel(sessionKey string) {
	a.setMetaLocked(sessionKey, func(sm *sessionMeta) {
		sm.reportedModel = ""
		sm.contextLimit = 0
	})
}
