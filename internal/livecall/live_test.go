package livecall

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/shared/prompts"
)

// TestLiveFishRealtime is an opt-in live check against the real Fish
// Realtime service (it is billed: about a minute). It runs one call through
// Dialer and Call with the shipped voice instructions and a recorded spoken
// request that should be handed off ("Find out why my phone battery drained
// overnight"), returns a handoff result a few seconds later, and requires
// that the agent speaks, calls handoff, and then speaks the result: the
// result-as-system-message plus response.create rule phase 0 found.
//
// Set FOCI_FISH_LIVE_TOKEN_FILE to a JSON file holding {"token":"ek-fish-..."}
// (an ephemeral token minted with realtime:write) and FOCI_FISH_LIVE_PCM to a
// mono PCM16 24 kHz recording of the request.
func TestLiveFishRealtime(t *testing.T) {
	tokFile, pcmFile := os.Getenv("FOCI_FISH_LIVE_TOKEN_FILE"), os.Getenv("FOCI_FISH_LIVE_PCM")
	if tokFile == "" || pcmFile == "" {
		t.Skip("live Fish check: set FOCI_FISH_LIVE_TOKEN_FILE and FOCI_FISH_LIVE_PCM")
	}
	raw, err := os.ReadFile(tokFile)
	if err != nil {
		t.Fatal(err)
	}
	var tok struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil || tok.Token == "" {
		t.Fatalf("token file: %v", err)
	}
	pcm, err := os.ReadFile(pcmFile)
	if err != nil {
		t.Fatal(err)
	}
	caller := newFakeCaller()
	var mu sync.Mutex
	var lines []Line
	var calls []string
	handed := make(chan func(string, error), 1)
	setup := Setup{
		Dial: func(ctx context.Context, sess SessionConfig) (Realtime, error) {
			// An ephemeral token goes in the query instead of the header.
			return Dialer{Endpoint: "wss://api.fish.audio/v1/realtime?token=" + url.QueryEscape(tok.Token), Model: "realtime-1-mini"}.Dial(ctx, sess)
		},
		Instructions: "You are Clutch, the user's assistant agent. The user is Dick.\n\n" + prompts.VoiceCall(),
		InputRate:    24000,
		OutputRate:   OutputRate,
		Tools: map[string]ToolFunc{
			ToolMemorySearch: func(context.Context, json.RawMessage) (string, error) { return "no matching notes", nil },
			ToolWebSearch:    func(context.Context, json.RawMessage) (string, error) { return "no results", nil },
		},
		Handoff: func(prompt string, done func(string, error)) error {
			mu.Lock()
			calls = append(calls, prompt)
			mu.Unlock()
			handed <- done
			return nil
		},
		Transcript:     func(l Line) { mu.Lock(); lines = append(lines, l); mu.Unlock() },
		SilenceTimeout: time.Minute,
		MaxToolCalls:   3,
		MaxResultChars: 6000,
		AnnounceRetry:  AnnounceRetry,
		TranscriptHold: 4 * time.Second,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var sum Summary
	setup.Finished = func(s Summary) { sum = s }
	call := New(setup, caller)
	ended := make(chan string, 1)
	go func() { ended <- call.Run(ctx, "live-1") }()
	caller.expect(t, CtlReady)

	// Stream the request at real time, then keep sending silence.
	go func() {
		chunk := 24000 * 2 * 40 / 1000
		for i := 0; ctx.Err() == nil; i += chunk {
			buf := make([]byte, chunk)
			if i < len(pcm) {
				copy(buf, pcm[i:min(i+chunk, len(pcm))])
			}
			call.AppendAudio(buf)
			time.Sleep(40 * time.Millisecond)
		}
	}()

	var done func(string, error)
	select {
	case done = <-handed:
	case <-time.After(45 * time.Second):
		mu.Lock()
		t.Fatalf("no handoff within 45 s; transcript %+v", lines)
	}
	time.Sleep(3 * time.Second)
	done("The drain was Google Photos uploading backups all night over mobile data. Clutch switched Photos backup to Wi-Fi only.", nil)

	deadline := time.After(40 * time.Second)
	for spoke := false; !spoke; {
		select {
		case <-deadline:
			mu.Lock()
			t.Fatalf("the result was never spoken; transcript %+v", lines)
		case <-time.After(500 * time.Millisecond):
			mu.Lock()
			for _, l := range lines {
				if l.Role == RoleAssistant && strings.Contains(strings.ToLower(l.Text), "photos") {
					spoke = true
				}
			}
			mu.Unlock()
		}
	}
	call.Hangup()
	<-ended
	caller.mu.Lock()
	frames := len(caller.audio)
	caller.mu.Unlock()
	mu.Lock()
	defer mu.Unlock()
	t.Logf("transcript: %+v", lines)
	t.Logf("handoff prompt: %q", calls[0])
	t.Logf("audio frames %d, connected %s, usage %+v", frames, sum.Ended.Sub(sum.Connected).Round(time.Second), sum.Usage)
	if frames == 0 {
		t.Error("no agent audio reached the app")
	}
	if !strings.Contains(strings.ToLower(calls[0]), "battery") {
		t.Errorf("handoff prompt does not carry the task: %q", calls[0])
	}
	if sum.Connected.IsZero() {
		t.Error("no connect time: the call cannot be booked")
	}
}
