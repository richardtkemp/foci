package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"foci/internal/question"
)

// #3464: an agent can withdraw an ask it posted, by the request id foci_ask
// returned. The ask leaves the user's screen, the agent learns of it from the
// tool result only, with no separate notice (Dick 2026-12-16: "Tool reply only"), answers already given to a part-answered ask are
// NOT delivered ("no"), and a later answer is never delivered as a live one.
// Cancelling an ask that already ended reports how it ended, and an agent
// cannot cancel another session's ask.

// agentCancelAck is the decoded result of a cancel call.
type agentCancelAck struct {
	Status    string `json:"status"`
	RequestID string `json:"request_id"`
	Ended     string `json:"ended"`
	Answered  int    `json:"answered"`
	Total     int    `json:"questions"`
	Note      string `json:"note"`
}

func cancelAskIn(t *testing.T, tool *Tool, sessionKey, reqID string) (agentCancelAck, error) {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"cancel": reqID})
	res, err := tool.Execute(WithSessionKey(context.Background(), sessionKey), raw)
	if err != nil {
		return agentCancelAck{}, err
	}
	var ack agentCancelAck
	if err := json.Unmarshal([]byte(res.Text), &ack); err != nil {
		t.Fatalf("unmarshal cancel result %q: %v", res.Text, err)
	}
	return ack, nil
}

func cancelAsk(t *testing.T, tool *Tool, reqID string) agentCancelAck {
	t.Helper()
	ack, err := cancelAskIn(t, tool, askSession, reqID)
	if err != nil {
		t.Fatalf("cancel %s: %v", reqID, err)
	}
	return ack
}

const twoQuestionInput = `{"questions":[{"question":"First?","header":"A","options":[{"label":"x"},{"label":"y"}]},{"question":"Second?","header":"B","options":[{"label":"x"},{"label":"y"}]}]}`

func TestAskAgentCancel_LiveAskRemovedClosedAndNoticeDelivered(t *testing.T) {
	t.Parallel()
	p := &fakePresenter{}
	d := &fakeDeliver{}
	c := &fakeCloser{}
	fr := &fakeRemove{}
	tool, router := NewAskTool(p.present, nil, d.deliver, c.close, nil, "test", WithRemove(fr.remove))
	req := askReqID(t, tool, twoQuestionInput)
	p.answer("qa:0") // first of two answered; the second is on screen

	ack := cancelAsk(t, tool, req)
	if ack.Status != "cancelled" || ack.RequestID != req || ack.Answered != 1 || ack.Total != 2 {
		t.Fatalf("cancel ack = %+v, want cancelled %s with 1 of 2 answered", ack, req)
	}
	if got := router.PendingForSession(askSession); got != "" {
		t.Errorf("PendingForSession = %q after cancel, want none", got)
	}
	onScreen := questionMsgID(req, 1)
	if len(fr.calls) != 1 || fr.calls[0] != askSession+"|"+onScreen {
		t.Errorf("removals = %v, want [%s|%s] (the question on screen)", fr.calls, askSession, onScreen)
	}
	c.mu.Lock()
	closed := append([]string(nil), c.msgIDs...)
	c.mu.Unlock()
	if len(closed) == 0 || closed[len(closed)-1] != onScreen {
		t.Errorf("closed messages = %v, want the on-screen question %s closed (chat buttons disabled)", closed, onScreen)
	}

	// No delivery at all: the tool result is the agent's only notice, and the
	// partial answer is NOT delivered.
	d.mu.Lock()
	msgs := append([]string(nil), d.messages...)
	d.mu.Unlock()
	if len(msgs) != 0 {
		t.Fatalf("delivered %d messages %q, want none (tool reply only; partial answers discarded)", len(msgs), msgs)
	}

	// A click on the dead buttons afterwards is not delivered as an answer.
	p.answer("qa:1")
	d.mu.Lock()
	n := len(d.messages)
	d.mu.Unlock()
	if n != 0 {
		t.Errorf("a click after cancel delivered something (%d messages)", n)
	}
}

func TestAskAgentCancel_PromotesTheQueuedAsk(t *testing.T) {
	t.Parallel()
	p := &fakePresenter{}
	d := &fakeDeliver{}
	tool, router := NewAskTool(p.present, nil, d.deliver, nil, nil, "test")
	older := askReqID(t, tool, askOlderInput)
	newer, status := askAck(t, tool, askNewerInput)
	if status != "queued" {
		t.Fatalf("second ask status = %q, want queued", status)
	}
	cancelAsk(t, tool, older)
	if got := router.PendingForSession(askSession); got != newer {
		t.Errorf("primary after cancelling the older ask = %q, want the queued one %q", got, newer)
	}
	if !strings.Contains(p.lastText, "NEWER-Q") {
		t.Errorf("last presented %q, want the queued ask shown", p.lastText)
	}
}

func TestAskAgentCancel_QueuedAskLeavesWithoutTouchingTheScreen(t *testing.T) {
	t.Parallel()
	p := &fakePresenter{}
	d := &fakeDeliver{}
	fr := &fakeRemove{}
	tool, router := NewAskTool(p.present, nil, d.deliver, nil, nil, "test", WithRemove(fr.remove))
	older := askReqID(t, tool, askOlderInput)
	newer := askReqID(t, tool, askNewerInput)
	ack := cancelAsk(t, tool, newer)
	if ack.Status != "cancelled" {
		t.Fatalf("cancel of a queued ask = %+v, want cancelled", ack)
	}
	if len(fr.calls) != 0 {
		t.Errorf("removals = %v, want none: a queued ask was never shown", fr.calls)
	}
	if got := router.PendingForSession(askSession); got != older {
		t.Errorf("primary = %q, want the older ask %q untouched", got, older)
	}
	// Cancelling the older one now presents nothing: the queue is empty.
	before := p.presents
	cancelAsk(t, tool, older)
	if p.presents != before {
		t.Errorf("cancelled queued ask was presented after all")
	}
}

func TestAskAgentCancel_EndedAskReportsHowItEnded(t *testing.T) {
	t.Parallel()
	tool, _, p, _ := newAskFixture()

	answered := askReqID(t, tool, askOlderInput)
	p.answer("hello") // typed answer resolves the single question
	if ack := cancelAsk(t, tool, answered); ack.Status != "already_ended" || ack.Ended != "answered" {
		t.Errorf("cancel of an answered ask = %+v, want already_ended/answered", ack)
	}

	userCancelled := askReqID(t, tool, askOlderInput)
	p.answer(question.CancelData)
	if ack := cancelAsk(t, tool, userCancelled); ack.Status != "already_ended" || ack.Ended != "cancelled_by_user" {
		t.Errorf("cancel of a user-cancelled ask = %+v, want already_ended/cancelled_by_user", ack)
	}

	expired := askReqID(t, tool, askOlderInput)
	p.answer(question.ExpiredData)
	if ack := cancelAsk(t, tool, expired); ack.Status != "already_ended" || ack.Ended != "expired" {
		t.Errorf("cancel of an expired ask = %+v, want already_ended/expired", ack)
	}

	twice := askReqID(t, tool, askOlderInput)
	cancelAsk(t, tool, twice)
	if ack := cancelAsk(t, tool, twice); ack.Status != "already_ended" || ack.Ended != "cancelled_by_agent" {
		t.Errorf("second cancel = %+v, want already_ended/cancelled_by_agent", ack)
	}
}

func TestAskAgentCancel_AnotherSessionsAskIsRefused(t *testing.T) {
	t.Parallel()
	tool, router, _, _ := newAskFixture()
	req := askReqID(t, tool, askOlderInput)
	if _, err := cancelAskIn(t, tool, "clutch/c999", req); err == nil || !strings.Contains(err.Error(), "another session") {
		t.Fatalf("cancel from another session err = %v, want a refusal naming another session", err)
	}
	if got := router.PendingForSession(askSession); got != req {
		t.Errorf("ask %s no longer pending after a refused cancel (primary %q)", req, got)
	}
	// Ended asks are not disclosed to another session either.
	cancelAsk(t, tool, req)
	if _, err := cancelAskIn(t, tool, "clutch/c999", req); err == nil || !strings.Contains(err.Error(), "another session") {
		t.Errorf("cancel of an ended ask from another session err = %v, want a refusal", err)
	}
}

func TestAskAgentCancel_UnknownAndMalformedIDs(t *testing.T) {
	t.Parallel()
	tool, _, _, _ := newAskFixture()
	if _, err := cancelAskIn(t, tool, askSession, "ask-other-01ABC"); err == nil {
		t.Error("cancel of another agent's ask id succeeded, want an error")
	}
	// A well-formed id of this agent with no record (ended before the record
	// window, or never issued) is not an error: there is nothing to cancel.
	ack, err := cancelAskIn(t, tool, askSession, "ask-test-01UNKNOWN")
	if err != nil {
		t.Fatalf("cancel of an unrecorded id: %v", err)
	}
	if ack.Status != "not_pending" {
		t.Errorf("unrecorded id ack = %+v, want not_pending", ack)
	}
	if _, err := tool.Execute(askCtx(), json.RawMessage(`{"cancel":"ask-test-x","questions":[{"question":"Q?"}]}`)); err == nil {
		t.Error("cancel together with questions was accepted, want an error")
	}
}

// A late answer from a device that missed the removal is delivered marked late
// and says the agent itself cancelled the ask, never as a live answer.
func TestAskAgentCancel_LateAnswerSaysTheAgentCancelled(t *testing.T) {
	t.Parallel()
	tool, router, _, _, d := newAskBatchFixture(true)
	req := askReqID(t, tool, askOlderInput)
	cancelAsk(t, tool, req)
	if router.HandleBatchByPrompt(questionMsgID(req, 0), []string{"late text"}) {
		t.Fatal("a batched answer matched a cancelled ask as live")
	}
	if !router.DeliverLateAnswer(LateAnswer{PromptID: questionMsgID(req, 0), SessionKey: askSession, Answers: []string{"late text"}}) {
		t.Fatal("late answer to an agent-cancelled ask was not delivered")
	}
	msg, _ := d.last()
	if !strings.Contains(msg, "LATE ANSWER") || !strings.Contains(msg, "You cancelled") {
		t.Errorf("late answer = %q, want it marked late and saying you cancelled it", msg)
	}
}

// The ended record survives a restart, so a cancel after one still reports how
// the ask ended (and still refuses another session).
func TestAskAgentCancel_EndedRecordSurvivesRestart(t *testing.T) {
	t.Parallel()
	idx := newStateDB(t)
	p := &fakePresenter{}
	tool, _ := NewAskTool(p.present, nil, (&fakeDeliver{}).deliver, nil, idx, "test")
	req := askReqID(t, tool, askOlderInput)
	p.answer("hi")

	tool2, _ := NewAskTool((&fakePresenter{}).present, nil, (&fakeDeliver{}).deliver, nil, idx, "test")
	if ack := cancelAsk(t, tool2, req); ack.Status != "already_ended" || ack.Ended != "answered" {
		t.Errorf("cancel after restart = %+v, want already_ended/answered", ack)
	}
	if _, err := cancelAskIn(t, tool2, "clutch/c999", req); err == nil {
		t.Error("another session's cancel after restart succeeded, want a refusal")
	}
}

// The shell wrapper's --cancel sends {"cancel": id} once, never reads stdin,
// and refuses to combine with questions or grader flags.
func TestAskShellCancelFlag(t *testing.T) {
	t.Parallel()
	requireBashJq(t)
	ask := &Tool{
		Name:       "ask",
		ExecExport: true,
		Positional: []string{"questions"},
		Parameters: json.RawMessage(`{"type":"object","properties":{"questions":{"type":"array"},"cancel":{"type":"string"}}}`),
	}
	body := generateShellFunc(ask)

	calls, rc, out := runCountingShellFunc(t, body, `foci_ask --cancel ask-test-01ABC`, 0)
	if calls != 1 || rc != 0 || !strings.Contains(out, `"params":{"cancel":"ask-test-01ABC"}`) {
		t.Errorf("--cancel: want 1 call with the cancel params, got calls=%d rc=%d\nout=%s", calls, rc, out)
	}
	for _, cmd := range []string{
		`foci_ask --cancel ask-test-01ABC '{"questions":[]}'`,
		`foci_ask --cancel ask-test-01ABC --grader /x`,
		`foci_ask --cancel`,
	} {
		calls, rc, out := runCountingShellFunc(t, body, cmd, 0)
		if calls != 0 || rc != 1 || !strings.Contains(out, "--cancel") {
			t.Errorf("%s: want rc 1, 0 calls and an error naming --cancel, got calls=%d rc=%d\nout=%s", cmd, calls, rc, out)
		}
	}
}
