package askgw

import (
	"bufio"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	flog "foci/internal/log"
	"foci/internal/question"
)

type capturedCallback struct {
	mu sync.Mutex
	cb func(data string)
}

func (c *capturedCallback) set(cb func(data string)) { c.mu.Lock(); c.cb = cb; c.mu.Unlock() }
func (c *capturedCallback) fire(data string) {
	c.mu.Lock()
	cb := c.cb
	c.mu.Unlock()
	if cb != nil {
		cb(data)
	}
}

// testLocalHost is the test server's own host name: the origin of a socket ask.
const testLocalHost = "nuc-test"

func startTestServer(t *testing.T, present PresentFn, resolve ResolveSessionFn) (*Server, string) {
	t.Helper()
	sockPath := shortSockPath(t)
	uid := strconv.Itoa(os.Getuid())

	srv, err := NewServer(ServerDeps{
		SocketPath:     sockPath,
		AllowedUIDs:    []string{uid},
		MaxFrameBytes:  1 << 20,
		DefaultTimeout: 0,
		LocalHost:      testLocalHost,
		Present:        present,
		CancelPrompt:   func(string, string) {},
		ResolveSession: resolve,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	if err := srv.Start(); err != nil {
		t.Fatalf("start server: %v", err)
	}
	t.Cleanup(srv.Close)
	return srv, sockPath
}

func dialServer(t *testing.T, sockPath string) net.Conn {
	t.Helper()
	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn
}

func sendFrame(t *testing.T, conn net.Conn, frame any) {
	t.Helper()
	b, err := Encode(frame)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Write(b); err != nil {
		t.Fatal(err)
	}
}

func readFrame(t *testing.T, r *bufio.Reader) map[string]any {
	t.Helper()
	line, err := r.ReadString('\n')
	if err != nil {
		t.Fatalf("read frame: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(line), &m); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	return m
}

// expectNoFrame fails if any frame arrives within the window. Ask
// resolution owes the client an exact frame sequence — a refusal answers
// with the dismissal frame and never acks, a presented ask acks exactly
// once — so a stray or duplicate frame is a protocol bug, not noise.
func expectNoFrame(t *testing.T, conn net.Conn, r *bufio.Reader) {
	t.Helper()
	if err := conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond)); err != nil {
		t.Fatalf("set read deadline: %v", err)
	}
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	if line, err := r.ReadString('\n'); err == nil {
		t.Errorf("unexpected extra frame: %s", strings.TrimSpace(line))
	}
}

func TestE2E_AnsweredRoundTrip(t *testing.T) {
	cb := &capturedCallback{}
	present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
		cb.set(onResponse)
		return "", Presented
	}
	resolve := func(frameAgent string) (string, string) {
		return "agent1", "agent1/chat1"
	}

	srv, sockPath := startTestServer(t, present, resolve)
	_ = srv

	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-1",
		Source:    "test",
		Questions: makeQuestions(),
	})

	ack := readFrame(t, r)
	if ack["type"] != TypeAck {
		t.Fatalf("expected ack, got %v", ack["type"])
	}

	time.Sleep(50 * time.Millisecond)
	cb.fire(question.OptionData(0))

	ans := readFrame(t, r)
	if ans["type"] != TypeAnswer {
		t.Fatalf("expected answer, got %v", ans["type"])
	}
	if ans["status"] != StatusAnswered {
		t.Errorf("status = %v, want %v", ans["status"], StatusAnswered)
	}
	answers, ok := ans["answers"].(map[string]any)
	if !ok {
		t.Fatal("missing answers map")
	}
	if answers["sudo"] != "Approve" {
		t.Errorf("answer = %v, want Approve", answers["sudo"])
	}
}

func TestE2E_UnavailableNoSession(t *testing.T) {
	present := func(string, string, string, string, string, string, string, []question.Choice, func(string)) (string, PresentOutcome) {
		t.Fatal("present should not be called")
		return "", PresentFailed
	}
	resolve := func(frameAgent string) (string, string) { return "", "" }

	_, sockPath := startTestServer(t, present, resolve)
	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-2",
		Questions: makeQuestions(),
	})

	ans := readFrame(t, r)
	if ans["type"] != TypeAnswer {
		t.Fatalf("expected answer, got %v", ans["type"])
	}
	if ans["status"] != StatusUnavailable {
		t.Errorf("status = %v, want %v", ans["status"], StatusUnavailable)
	}

	// The unavailable answer is terminal: no ack may follow it (an ack
	// would tell the client the ask is live and pending).
	expectNoFrame(t, conn, r)
}

func TestE2E_PresentFails(t *testing.T) {
	present := func(string, string, string, string, string, string, string, []question.Choice, func(string)) (string, PresentOutcome) {
		return "", PresentFailed
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	_, sockPath := startTestServer(t, present, resolve)
	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-3",
		Questions: makeQuestions(),
	})

	ans := readFrame(t, r)
	if ans["status"] != StatusUnavailable {
		t.Errorf("status = %v, want %v", ans["status"], StatusUnavailable)
	}

	// Terminal here too: the failure resolved the ask, so nothing — not
	// even an ack — may follow the answer.
	expectNoFrame(t, conn, r)
}

// TestE2E_PresentRefusedDenied proves a REFUSED present (the session's
// platform cannot show approval prompts — Slack until #2459 C) is DENIED,
// not reported unavailable: the requester receives the dismissal frame
// (status dismissed — no answer, nothing approved), no ack is ever sent,
// and nothing is left pending (the same id is accepted again). A wrong
// "unavailable" would tell the client the session was missing when in fact
// foci refused.
func TestE2E_PresentRefusedDenied(t *testing.T) {
	calls := 0
	present := func(string, string, string, string, string, string, string, []question.Choice, func(string)) (string, PresentOutcome) {
		calls++
		if calls == 1 {
			return "", PresentRefused
		}
		return "", Presented
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }
	_, sockPath := startTestServer(t, present, resolve)

	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-refused",
		Questions: makeQuestions(),
	})

	ans := readFrame(t, r)
	if ans["type"] != TypeAnswer {
		t.Fatalf("expected answer, got %v (an ack must never follow a refusal)", ans["type"])
	}
	if ans["status"] != StatusDismissed {
		t.Errorf("status = %v, want %v (the denial frame)", ans["status"], StatusDismissed)
	}
	if ans["id"] != "e2e-refused" {
		t.Errorf("id = %v, want e2e-refused", ans["id"])
	}
	if answers, ok := ans["answers"].(map[string]any); ok && len(answers) > 0 {
		t.Errorf("answers = %v, want none (nothing was approved)", answers)
	}

	// The denial frame is the LAST frame of the ask: no ack may follow a
	// refusal (an ack tells the client the ask is live and pending).
	expectNoFrame(t, conn, r)

	// Nothing pending: the same id over the same connection is accepted
	// again (a leftover entry would be rejected as a duplicate).
	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-refused",
		Questions: makeQuestions(),
	})
	if got := readFrame(t, r); got["type"] != TypeAck {
		t.Errorf("resubmit after refusal: got %v, want an ack (no entry left pending): %v", got["type"], got)
	}

	// A presented ask acks exactly once — no duplicate trailing it.
	expectNoFrame(t, conn, r)
}

// TestE2E_MidAskPresentFailureResolves proves a later question that cannot
// be shown resolves the whole ask at once (refused ⇒ denied, failed ⇒
// unavailable) instead of hanging until the timeout: the human answered the
// earlier questions, but the ask can never complete, and the client must
// hear that now, not hours later.
func TestE2E_MidAskPresentFailureResolves(t *testing.T) {
	for _, tc := range []struct {
		name     string
		outcome  PresentOutcome
		wantStat string
	}{
		{"refused denies", PresentRefused, StatusDismissed},
		{"failed is unavailable", PresentFailed, StatusUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cb := &capturedCallback{}
			calls := 0
			resolved := false
			present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
				calls++
				if calls == 1 {
					cb.set(onResponse)
					return "", Presented
				}
				if !resolved {
					resolved = true // only the second question fails/refuses
					return "", tc.outcome
				}
				return "", Presented
			}
			resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }
			_, sockPath := startTestServer(t, present, resolve)

			conn := dialServer(t, sockPath)
			r := bufio.NewReader(conn)

			sendFrame(t, conn, &AskFrame{
				Protocol: ProtocolVersion,
				Type:     TypeAsk,
				ID:       "e2e-mid",
				Questions: []AskQuestion{
					{Key: "q1", Header: "First", Question: "Pick one:", Options: []AskOption{{Label: "A"}, {Label: "B"}}},
					{Key: "q2", Header: "Second", Question: "Pick again:", Options: []AskOption{{Label: "C"}, {Label: "D"}}},
				},
			})
			if got := readFrame(t, r); got["type"] != TypeAck {
				t.Fatalf("first question: expected ack, got %v", got["type"])
			}

			time.Sleep(50 * time.Millisecond)
			cb.fire(question.OptionData(0)) // answer q1; q2's present then fails/refuses

			ans := readFrame(t, r)
			if ans["type"] != TypeAnswer {
				t.Fatalf("expected answer, got %v", ans["type"])
			}
			if ans["status"] != tc.wantStat {
				t.Errorf("status = %v, want %v", ans["status"], tc.wantStat)
			}

			// The mid-ask resolution is terminal: nothing may follow it
			// before the resubmit below (a stray frame here would be read
			// as the resubmit's ack).
			expectNoFrame(t, conn, r)

			// Nothing pending: the same id over the same connection is
			// accepted again (a leftover entry would be rejected as a
			// duplicate).
			sendFrame(t, conn, &AskFrame{
				Protocol:  ProtocolVersion,
				Type:      TypeAsk,
				ID:        "e2e-mid",
				Questions: makeQuestions(),
			})
			if got := readFrame(t, r); got["type"] != TypeAck {
				t.Errorf("resubmit after mid-ask failure: got %v, want an ack (no entry left pending): %v", got["type"], got)
			}
		})
	}
}

func TestE2E_Cancel(t *testing.T) {
	cancelCalled := false
	var cancelMu sync.Mutex
	cb := &capturedCallback{}

	present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
		cb.set(onResponse)
		return "", Presented
	}
	cancelPrompt := func(msgID, finalText string) {
		cancelMu.Lock()
		cancelCalled = true
		cancelMu.Unlock()
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	sockPath := shortSockPath(t)
	uid := strconv.Itoa(os.Getuid())
	srv, err := NewServer(ServerDeps{
		SocketPath:     sockPath,
		AllowedUIDs:    []string{uid},
		Present:        present,
		CancelPrompt:   cancelPrompt,
		ResolveSession: resolve,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-cancel",
		Questions: makeQuestions(),
	})
	_ = readFrame(t, r) // ack

	time.Sleep(50 * time.Millisecond)

	sendFrame(t, conn, &CancelFrame{
		Protocol: ProtocolVersion,
		Type:     TypeCancel,
		ID:       "e2e-cancel",
		Reason:   "timeout",
	})

	// handleCancel sends no reply frame (fire-and-forget over the socket —
	// see server.go), so there's no protocol event to synchronize on; poll
	// for cancelCalled with a generous deadline instead of a fixed
	// sleep-and-sample, which flaked if the server's read goroutine hadn't
	// processed the cancel frame yet under host load (#2000).
	deadline := time.Now().Add(2 * time.Second)
	for {
		cancelMu.Lock()
		cc := cancelCalled
		cancelMu.Unlock()
		if cc {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancelPrompt should have been called")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if cb != nil {
		_ = cb
	}
}

func TestE2E_DismissedViaCancelButton(t *testing.T) {
	cb := &capturedCallback{}
	present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
		cb.set(onResponse)
		return "", Presented
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	_, sockPath := startTestServer(t, present, resolve)
	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-dismiss",
		Questions: makeQuestions(),
	})
	_ = readFrame(t, r) // ack

	time.Sleep(50 * time.Millisecond)
	cb.fire(question.CancelData)

	ans := readFrame(t, r)
	if ans["status"] != StatusDismissed {
		t.Errorf("status = %v, want %v", ans["status"], StatusDismissed)
	}
}

func TestE2E_BadProtocolRejected(t *testing.T) {
	present := func(string, string, string, string, string, string, string, []question.Choice, func(string)) (string, PresentOutcome) {
		return "", Presented
	}
	resolve := func(frameAgent string) (string, string) { return "a", "a/c" }

	_, sockPath := startTestServer(t, present, resolve)
	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:  "askgw/99",
		Type:      TypeAsk,
		ID:        "bad",
		Questions: makeQuestions(),
	})

	err := readFrame(t, r)
	if err["type"] != TypeError {
		t.Fatalf("expected error, got %v", err["type"])
	}
	if err["code"] != "bad_protocol" {
		t.Errorf("code = %v, want bad_protocol", err["code"])
	}
}

func TestE2E_MultiQuestion(t *testing.T) {
	var callbacks []func(string)
	var cbMu sync.Mutex

	present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
		cbMu.Lock()
		callbacks = append(callbacks, onResponse)
		cbMu.Unlock()
		return "", Presented
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	_, sockPath := startTestServer(t, present, resolve)
	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	qs := []AskQuestion{
		{Key: "q1", Header: "First", Question: "Pick one:", Options: []AskOption{{Label: "A"}, {Label: "B"}}},
		{Key: "q2", Header: "Second", Question: "Pick again:", Options: []AskOption{{Label: "C"}, {Label: "D"}}},
	}

	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-multi",
		Questions: qs,
	})
	_ = readFrame(t, r) // ack

	time.Sleep(50 * time.Millisecond)
	cbMu.Lock()
	firstCB := callbacks[0]
	cbMu.Unlock()
	firstCB(question.OptionData(0)) // answer "A"

	time.Sleep(50 * time.Millisecond)
	cbMu.Lock()
	if len(callbacks) < 2 {
		t.Fatalf("expected 2 callbacks, got %d", len(callbacks))
	}
	secondCB := callbacks[1]
	cbMu.Unlock()
	secondCB(question.OptionData(1)) // answer "D"

	ans := readFrame(t, r)
	if ans["status"] != StatusAnswered {
		t.Fatalf("status = %v, want answered", ans["status"])
	}
	answers := ans["answers"].(map[string]any)
	if answers["q1"] != "A" {
		t.Errorf("q1 = %v, want A", answers["q1"])
	}
	if answers["q2"] != "D" {
		t.Errorf("q2 = %v, want D", answers["q2"])
	}
}

func TestE2E_ConnectionDropCancelsPending(t *testing.T) {
	cancelCalled := false
	var cancelMu sync.Mutex
	cb := &capturedCallback{}

	present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
		cb.set(onResponse)
		return "", Presented
	}
	cancelPrompt := func(msgID, finalText string) {
		cancelMu.Lock()
		cancelCalled = true
		cancelMu.Unlock()
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	sockPath := shortSockPath(t)
	uid := strconv.Itoa(os.Getuid())
	srv, err := NewServer(ServerDeps{
		SocketPath:     sockPath,
		AllowedUIDs:    []string{uid},
		Present:        present,
		CancelPrompt:   cancelPrompt,
		ResolveSession: resolve,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-drop",
		Questions: makeQuestions(),
	})
	_ = readFrame(t, r) // ack

	time.Sleep(50 * time.Millisecond)

	conn.Close()

	// The server detects the drop asynchronously in its read loop; poll for
	// cancelCalled with a generous deadline instead of a fixed
	// sleep-and-sample, which flaked if the close hadn't been observed yet
	// under host load (#2000).
	deadline := time.Now().Add(2 * time.Second)
	for {
		cancelMu.Lock()
		cc := cancelCalled
		cancelMu.Unlock()
		if cc {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("cancelPrompt should fire when connection drops")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestE2E_RejectBadUID(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("test requires non-root user")
	}
	sockPath := shortSockPath(t)
	srv, err := NewServer(ServerDeps{
		SocketPath:  sockPath,
		AllowedUIDs: []string{"99999"},
		Present: func(string, string, string, string, string, string, string, []question.Choice, func(string)) (string, PresentOutcome) {
			return "", Presented
		},
		CancelPrompt:   func(string, string) {},
		ResolveSession: func(string) (string, string) { return "a", "a/c" },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// Server rejects the peer UID and closes the connection. The write may
	// succeed (buffered) or fail (broken pipe) — either way, the read should
	// get nothing back.
	b, _ := Encode(&AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "should-fail",
		Questions: makeQuestions(),
	})
	_, _ = conn.Write(b)

	conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	buf := make([]byte, 1024)
	n, err := conn.Read(buf)
	if err == nil && n > 0 {
		t.Fatalf("expected connection rejection, got data: %s", buf[:n])
	}
}

func TestE2E_AckSentOnSuccess(t *testing.T) {
	present := func(string, string, string, string, string, string, string, []question.Choice, func(string)) (string, PresentOutcome) {
		return "", Presented
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	_, sockPath := startTestServer(t, present, resolve)
	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-ack",
		Questions: makeQuestions(),
	})

	frame := readFrame(t, r)
	if frame["type"] != TypeAck {
		t.Errorf("expected ack, got %v", frame["type"])
	}
	if frame["id"] != "e2e-ack" {
		t.Errorf("id = %v, want e2e-ack", frame["id"])
	}
}

func TestE2E_DuplicateAskID(t *testing.T) {
	present := func(string, string, string, string, string, string, string, []question.Choice, func(string)) (string, PresentOutcome) {
		return "", Presented
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	_, sockPath := startTestServer(t, present, resolve)
	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	ask := &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "dup",
		Questions: makeQuestions(),
	}
	sendFrame(t, conn, ask)
	_ = readFrame(t, r) // ack

	sendFrame(t, conn, ask)
	err := readFrame(t, r)
	if err["type"] != TypeError {
		t.Fatalf("expected error for duplicate, got %v", err["type"])
	}
}

func TestE2E_GatewayTimeout(t *testing.T) {
	cb := &capturedCallback{}
	present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
		cb.set(onResponse)
		return "", Presented
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	sockPath := shortSockPath(t)
	uid := strconv.Itoa(os.Getuid())
	srv, err := NewServer(ServerDeps{
		SocketPath:     sockPath,
		AllowedUIDs:    []string{uid},
		DefaultTimeout: 100 * time.Millisecond,
		Present:        present,
		CancelPrompt:   func(string, string) {},
		ResolveSession: resolve,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "e2e-timeout",
		Questions: makeQuestions(),
	})
	_ = readFrame(t, r) // ack

	ans := readFrame(t, r)
	if ans["status"] != StatusTimeout {
		t.Errorf("status = %v, want %v", ans["status"], StatusTimeout)
	}
}

func TestE2E_FrameTimeoutOverride(t *testing.T) {
	present := func(string, string, string, string, string, string, string, []question.Choice, func(string)) (string, PresentOutcome) {
		return "", Presented
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	sockPath := shortSockPath(t)
	uid := strconv.Itoa(os.Getuid())
	srv, err := NewServer(ServerDeps{
		SocketPath:     sockPath,
		AllowedUIDs:    []string{uid},
		DefaultTimeout: 10 * time.Second,
		Present:        present,
		CancelPrompt:   func(string, string) {},
		ResolveSession: resolve,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)

	sendFrame(t, conn, &AskFrame{
		Protocol:       ProtocolVersion,
		Type:           TypeAsk,
		ID:             "e2e-fto",
		TimeoutSeconds: 0.1,
		Questions:      makeQuestions(),
	})
	_ = readFrame(t, r) // ack

	start := time.Now()
	ans := readFrame(t, r)
	elapsed := time.Since(start)

	if ans["status"] != StatusTimeout {
		t.Errorf("status = %v, want %v", ans["status"], StatusTimeout)
	}
	if elapsed > 2*time.Second {
		t.Errorf("frame timeout should fire ~100ms, took %v", elapsed)
	}
}

// editCall/notifyCall record invocations of a test's EditMessage/
// NotifyFallback fakes, guarded by a mutex since the socket conn's frame
// loop runs on its own goroutine.
type notifyRecorder struct {
	mu         sync.Mutex
	editCalls  []editCall
	notifyText string
	notifyGot  bool
}

type editCall struct {
	agentID, sessionKey, msgID, text string
}

func (nr *notifyRecorder) edit(agentID, sessionKey, msgID, text string) bool {
	nr.mu.Lock()
	defer nr.mu.Unlock()
	nr.editCalls = append(nr.editCalls, editCall{agentID, sessionKey, msgID, text})
	return true
}

func (nr *notifyRecorder) editFails(agentID, sessionKey, msgID, text string) bool {
	nr.mu.Lock()
	defer nr.mu.Unlock()
	nr.editCalls = append(nr.editCalls, editCall{agentID, sessionKey, msgID, text})
	return false
}

func (nr *notifyRecorder) fallback(agentID, sessionKey, text string) {
	nr.mu.Lock()
	defer nr.mu.Unlock()
	nr.notifyGot = true
	nr.notifyText = text
}

func (nr *notifyRecorder) snapshot() ([]editCall, string, bool) {
	nr.mu.Lock()
	defer nr.mu.Unlock()
	return append([]editCall(nil), nr.editCalls...), nr.notifyText, nr.notifyGot
}

// answerFirstQuestion drives an ask through to a StatusAnswered outcome,
// returning once the answer frame has been read — the point at which
// Registry.recordAnswered has run and a subsequent notify frame has
// somewhere to render.
func answerFirstQuestion(t *testing.T, conn net.Conn, r *bufio.Reader, cb *capturedCallback, askID string) {
	t.Helper()
	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        askID,
		Questions: makeQuestions(),
	})
	_ = readFrame(t, r) // ack
	time.Sleep(50 * time.Millisecond)
	cb.fire(question.OptionData(0))
	ans := readFrame(t, r)
	if ans["status"] != StatusAnswered {
		t.Fatalf("status = %v, want %v", ans["status"], StatusAnswered)
	}
}

func TestE2E_NotifyEditsAnsweredMessage(t *testing.T) {
	cb := &capturedCallback{}
	nr := &notifyRecorder{}
	present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
		cb.set(onResponse)
		return "platform-msg-1", Presented
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	sockPath := shortSockPath(t)
	uid := strconv.Itoa(os.Getuid())
	srv, err := NewServer(ServerDeps{
		SocketPath:     sockPath,
		AllowedUIDs:    []string{uid},
		Present:        present,
		CancelPrompt:   func(string, string) {},
		ResolveSession: resolve,
		EditMessage:    nr.edit,
		NotifyFallback: nr.fallback,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)
	answerFirstQuestion(t, conn, r, cb, "notify-edit-1")

	exitCode := 0
	sendFrame(t, conn, &NotifyFrame{
		Protocol: ProtocolVersion,
		Type:     TypeNotify,
		ID:       "notify-edit-1",
		ExitCode: &exitCode,
	})

	// handleNotify sends no reply frame (fire-and-forget — see server.go), so
	// there's no protocol event to synchronize on; poll for the edit call
	// with a generous deadline instead of a fixed sleep-and-sample, which
	// flaked if the server's read goroutine hadn't processed the notify
	// frame yet under host load (#2000).
	deadline := time.Now().Add(2 * time.Second)
	var calls []editCall
	var fellBack bool
	for {
		calls, _, fellBack = nr.snapshot()
		if len(calls) > 0 || fellBack {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if fellBack {
		t.Fatal("expected the edit path to be used, not the standalone fallback")
	}
	if len(calls) != 1 {
		t.Fatalf("edit calls = %d, want 1", len(calls))
	}
	got := calls[0]
	if got.agentID != "agent1" || got.sessionKey != "agent1/chat1" || got.msgID != "platform-msg-1" {
		t.Errorf("edit call = %+v, want agent1/agent1-chat1/platform-msg-1", got)
	}
	if !strings.Contains(got.text, "✅") || !strings.Contains(got.text, "exit 0") {
		t.Errorf("edit text = %q, want a checkmark and \"exit 0\"", got.text)
	}
}

// shortSockPath returns a short unix-socket path. t.TempDir() embeds the (long)
// test name, which under a long TMPDIR — e.g. the land gate's /tmp/fgw/test-<pid>/
// — overflows sun_path's 108-byte limit and fails Start() with "bind: invalid
// argument". os.MkdirTemp with a short prefix keeps the path well under the cap.
func shortSockPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "agw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

func TestE2E_NotifyFallsBackWhenNoPlatformMsgID(t *testing.T) {
	cb := &capturedCallback{}
	nr := &notifyRecorder{}
	present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
		cb.set(onResponse)
		return "", Presented // e.g. the plain-text fallback send — no platform msgID to edit
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	sockPath := shortSockPath(t)
	uid := strconv.Itoa(os.Getuid())
	srv, err := NewServer(ServerDeps{
		SocketPath:     sockPath,
		AllowedUIDs:    []string{uid},
		Present:        present,
		CancelPrompt:   func(string, string) {},
		ResolveSession: resolve,
		EditMessage:    nr.edit,
		NotifyFallback: nr.fallback,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)
	answerFirstQuestion(t, conn, r, cb, "notify-fallback-1")

	exitCode := 1
	sendFrame(t, conn, &NotifyFrame{
		Protocol: ProtocolVersion,
		Type:     TypeNotify,
		ID:       "notify-fallback-1",
		ExitCode: &exitCode,
		Message:  "custom failure detail",
	})

	// Same fire-and-forget reasoning as TestE2E_NotifyEditsAnsweredMessage:
	// poll instead of sleep-and-sample (#2000).
	deadline := time.Now().Add(2 * time.Second)
	var calls []editCall
	var text string
	var fellBack bool
	for {
		calls, text, fellBack = nr.snapshot()
		if len(calls) > 0 || fellBack {
			break
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(calls) != 0 {
		t.Fatalf("edit calls = %d, want 0 (no platform msgID to edit)", len(calls))
	}
	if !fellBack {
		t.Fatal("expected the standalone-message fallback to fire")
	}
	if !strings.Contains(text, "❌") || !strings.Contains(text, "exit 1") || !strings.Contains(text, "custom failure detail") {
		t.Errorf("fallback text = %q, want a cross, \"exit 1\", and the message", text)
	}
}

func TestE2E_NotifyForUnknownIDIsDropped(t *testing.T) {
	nr := &notifyRecorder{}
	present := func(string, string, string, string, string, string, string, []question.Choice, func(string)) (string, PresentOutcome) {
		return "", Presented
	}
	resolve := func(frameAgent string) (string, string) { return "agent1", "agent1/chat1" }

	sockPath := shortSockPath(t)
	uid := strconv.Itoa(os.Getuid())
	srv, err := NewServer(ServerDeps{
		SocketPath:     sockPath,
		AllowedUIDs:    []string{uid},
		Present:        present,
		CancelPrompt:   func(string, string) {},
		ResolveSession: resolve,
		EditMessage:    nr.edit,
		NotifyFallback: nr.fallback,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)

	conn := dialServer(t, sockPath)
	sendFrame(t, conn, &NotifyFrame{
		Protocol: ProtocolVersion,
		Type:     TypeNotify,
		ID:       "never-asked",
	})
	time.Sleep(50 * time.Millisecond)

	_, _, fellBack := nr.snapshot()
	if fellBack {
		t.Fatal("notify for an unknown id should be dropped, not delivered")
	}
}

// TestCancel_NoCancelledEditWhenAnswerWins covers #2073: handleCancel used to
// Get the entry, release the lock, then Cancel it and edit the prompt to
// "Cancelled by App" whatever Cancel returned. An answer that resolved the ask
// in between left the client showing Cancelled over an answered ask. There is
// no seam inside that window, so each round races a cancel against an answer
// and checks that the answered rounds got no "Cancelled by App" edit.
func TestCancel_NoCancelledEditWhenAnswerWins(t *testing.T) {
	// Each round logs an INFO answered/cancelled line; 10000 rounds wrote ~1 MB
	// into every `make test -v` log (#2350). Keep WARN/ERROR so a real problem
	// still shows. Not parallel, so the process-global level touches no other test.
	flog.SetLevel(flog.WARN)
	t.Cleanup(func() { flog.SetLevel(flog.INFO) })
	const rounds = 10000
	var mu sync.Mutex
	appEdits := map[string]int{}
	srv, err := NewServer(ServerDeps{
		SocketPath: filepath.Join(t.TempDir(), "unused.sock"),
		CancelPrompt: func(msgID, finalText string) {
			if strings.Contains(finalText, "Cancelled by App") {
				mu.Lock()
				appEdits[msgID]++
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	reg := srv.registry
	connID := reg.RegisterConn()

	answeredRounds, bad := 0, 0
	for i := 0; i < rounds; i++ {
		askID := "race-" + strconv.Itoa(i)
		w := &mockWriter{}
		if _, err := reg.Add(connID, askID, "agent", "agent/chat", w, makeQuestions(), askgwMsgID(askID, 0), "", 0, func() {
			srv.cancelPrompt(askgwMsgID(askID, 0), "⌛ Cancelled by askgw")
		}); err != nil {
			t.Fatal(err)
		}
		line, err := Encode(&CancelFrame{Protocol: ProtocolVersion, Type: TypeCancel, ID: askID})
		if err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_ = srv.handleCancel(connID, askID, line)
		}()
		go func() {
			defer wg.Done()
			<-start
			// handleCancel decodes its frame before its Get, so the answer
			// would nearly always finish first. Match that cost, then sweep
			// a small offset across rounds to land inside the window.
			_, _ = DecodeCancel(line)
			spin(i % 128)
			if reg.recordAnswer(connID, askID, "sudo", singleAnswer("Approve")) {
				reg.sendAnswer(connID, askID)
			}
		}()
		close(start)
		wg.Wait()

		if w.frameCount() == 0 {
			continue // the cancel won: a Cancelled edit is correct
		}
		answeredRounds++
		mu.Lock()
		n := appEdits[askgwMsgID(askID, 0)]
		mu.Unlock()
		if n > 0 {
			bad++
		}
	}
	if bad > 0 {
		t.Fatalf("%d of %d answered asks were also edited to 'Cancelled by App'", bad, answeredRounds)
	}
	if answeredRounds == 0 {
		t.Fatal("the answer never won a round, so the test checked nothing")
	}
}

var spinSink int

// spin burns a few hundred nanoseconds per unit without yielding.
func spin(n int) {
	for j := 0; j < n*100; j++ {
		spinSink += j
	}
}

// #2800: an ask over the Unix socket comes from this host, so its origin is
// the server's own host name, whatever the frame says about itself.
func TestE2E_SocketAskOriginIsLocalHost(t *testing.T) {
	got := make(chan string, 1)
	present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
		got <- origin
		return "", Presented
	}
	resolve := func(string) (string, string) { return "agent1", "agent1/chat1" }
	_, sockPath := startTestServer(t, present, resolve)
	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)
	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "origin-sock",
		Source:    "richards-macbook-pro",
		Questions: makeQuestions(),
	})
	if ack := readFrame(t, r); ack["type"] != TypeAck {
		t.Fatalf("expected ack, got %v", ack)
	}
	if o := <-got; o != testLocalHost {
		t.Errorf("origin = %q, want %q", o, testLocalHost)
	}
}

// #3156 (Q100): the ask frame's Source reaches PresentFn with every question,
// so the app dialog can tell an aisudo ask from another App's.
func TestE2E_AskSourceReachesPresent(t *testing.T) {
	got := make(chan string, 2)
	present := func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, PresentOutcome) {
		got <- source
		go onResponse(choices[0].Data)
		return "", Presented
	}
	resolve := func(string) (string, string) { return "agent1", "agent1/chat1" }
	_, sockPath := startTestServer(t, present, resolve)
	conn := dialServer(t, sockPath)
	r := bufio.NewReader(conn)
	qs := append(makeQuestions(), AskQuestion{Key: "second", Question: "And?", Options: []AskOption{{Label: "Yes"}}})
	sendFrame(t, conn, &AskFrame{
		Protocol:  ProtocolVersion,
		Type:      TypeAsk,
		ID:        "source-sock",
		Source:    "aisudo",
		Questions: qs,
	})
	// The fake present answers on its own goroutine before it returns, and the
	// server writes the ack only after present returns, so the final answer
	// can reach the wire before the ack (#3288). The protocol promises no
	// order between them; the got channel below is what proves presentation.
	if first := readFrame(t, r); first["type"] != TypeAck && first["type"] != TypeAnswer {
		t.Fatalf("expected ack or answer, got %v", first)
	}
	for i := 0; i < 2; i++ {
		select {
		case s := <-got:
			if s != "aisudo" {
				t.Errorf("question %d: source = %q, want %q", i+1, s, "aisudo")
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("question %d was never presented", i+1)
		}
	}
}
