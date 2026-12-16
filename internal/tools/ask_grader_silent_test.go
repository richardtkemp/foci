package tools

import (
	"strings"
	"testing"
	"time"
)

// TestGradedMessage_SilentTokenOnly pins Dick's 2026-12-16 ruling (#3387): only
// stdout that is exactly [[NO_RESPONSE]] after trimming whitespace is silent.
// Empty output and the token with other text keep today's wrapped delivery.
func TestGradedMessage_SilentTokenOnly(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		stdout string
		silent bool
	}{
		{"exact token", "[[NO_RESPONSE]]", true},
		{"token with trailing newline", "[[NO_RESPONSE]]\n", true},
		{"token with surrounding whitespace", "  \n\t[[NO_RESPONSE]] \r\n\n", true},
		{"empty output", "", false},
		{"whitespace only", " \n\n", false},
		{"token then text", "[[NO_RESPONSE]]\nlogged", false},
		{"text then token", "logged. [[NO_RESPONSE]]", false},
		{"backticked token", "`[[NO_RESPONSE]]`", false},
		{"lowercase token", "[[no_response]]", false},
		{"ordinary score", "score 7/10", false},
	}
	for _, c := range cases {
		msg := gradedMessage("ask-1", c.stdout)
		if c.silent {
			if msg != "" {
				t.Errorf("%s: want silent (\"\"), got %q", c.name, msg)
			}
			continue
		}
		if !strings.HasPrefix(msg, "[SYSTEM: graded result for your `ask` request (req ask-1)") {
			t.Errorf("%s: want the graded-result wrapper, got %q", c.name, msg)
		}
	}
}

// graderDoneSeam records each onGraderDone call so a test can prove a
// non-delivery happened (the grader ran and was handled) without a sleep.
func graderDoneSeam(ch chan bool) AskOption {
	return func(s *askState) { s.onGraderDone = func(delivered bool) { ch <- delivered } }
}

func waitGraderDone(t *testing.T, ch chan bool) bool {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(asyncDeliveryWait):
		t.Fatalf("grader result not handled within %s", asyncDeliveryWait)
		return false
	}
}

// TestAsk_GraderSilentTokenDeliversNothing: a grader that prints only the
// token gets no delivery, so no agent turn starts (#3387).
func TestAsk_GraderSilentTokenDeliversNothing(t *testing.T) {
	t.Parallel()
	done := make(chan bool, 1)
	p := &fakePresenter{}
	d := &fakeDeliver{}
	tool, _ := NewAskTool(p.present, nil, d.deliver, nil, nil, "test", graderDoneSeam(done))
	grader := writeGrader(t, "#!/bin/sh\ncat >/dev/null\nprintf '\\n[[NO_RESPONSE]]\\n'\n")
	execAsk(t, tool, `{"questions":[{"question":"mood?","options":[{"label":"ok"}]}],"grader":"`+grader+`"}`)
	p.answer("qa:0")

	if waitGraderDone(t, done) {
		t.Fatal("silent token: grader result reported as delivered")
	}
	if msg, ok := d.last(); ok {
		t.Fatalf("silent token must deliver nothing, got %q", msg)
	}
}

// TestAsk_GraderEmptyOutputStillDelivers: the fail-arm of the silent rule. A
// grader that prints nothing (e.g. by mistake) still wakes the agent.
func TestAsk_GraderEmptyOutputStillDelivers(t *testing.T) {
	t.Parallel()
	done := make(chan bool, 1)
	p := &fakePresenter{}
	d := &fakeDeliver{}
	tool, _ := NewAskTool(p.present, nil, d.deliver, nil, nil, "test", graderDoneSeam(done))
	grader := writeGrader(t, "#!/bin/sh\ncat >/dev/null\n")
	execAsk(t, tool, `{"questions":[{"question":"mood?","options":[{"label":"ok"}]}],"grader":"`+grader+`"}`)
	p.answer("qa:0")

	if !waitGraderDone(t, done) {
		t.Fatal("empty output: grader result reported as not delivered")
	}
	msg, ok := d.last()
	if !ok || !strings.Contains(msg, "graded result") {
		t.Fatalf("empty output must deliver the graded wrapper, got %q (delivered=%v)", msg, ok)
	}
}

// TestAsk_GraderSilentTokenOnPartial: the /complete partial path honours the
// token too (deliverPartial shares deliverGraded).
func TestAsk_GraderSilentTokenOnPartial(t *testing.T) {
	t.Parallel()
	done := make(chan bool, 1)
	p := &fakePresenter{}
	d := &fakeDeliver{}
	tool, router := NewAskTool(p.present, nil, d.deliver, nil, nil, "test", graderDoneSeam(done))
	grader := writeGrader(t, "#!/bin/sh\ncat >/dev/null\necho '[[NO_RESPONSE]]'\n")
	execAsk(t, tool, `{"questions":[
		{"question":"Q1?","options":[{"label":"A1"}]},
		{"question":"Q2?","options":[{"label":"A2"}]}
	],"grader":"`+grader+`"}`)
	p.answer("qa:0")
	if _, _, ok := router.CompleteSession(askSession); !ok {
		t.Fatal("CompleteSession failed")
	}
	if waitGraderDone(t, done) {
		t.Fatal("silent token on partial: reported as delivered")
	}
	if msg, ok := d.last(); ok {
		t.Fatalf("silent token on partial must deliver nothing, got %q", msg)
	}
}
