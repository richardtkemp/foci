package app

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"foci/internal/agent"
	"foci/internal/fap"
	"foci/internal/turnevent"
)

// #3366: the rate the voice applied to a voice-mode clip reaches attachVoice,
// so the clip's Media frame can carry it.
func TestAppSink_VoiceClipCarriesAppliedRate(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	s.tts = &mockVoiceTTS{data: []byte("clip"), rate: 1.5}
	var rates []float64
	s.attachVoice = func(_ []byte, rate float64, _ string) error {
		rates = append(rates, rate)
		return nil
	}
	s.Emit(agent.WithTrigger(context.Background(), "voice"), turnevent.TurnComplete{FinalText: "Hello there"})
	if len(rates) != 1 || rates[0] != 1.5 {
		t.Fatalf("attachVoice rates = %v, want [1.5]", rates)
	}
}

// A voice that applies no rate reports 1, which the wire leaves out.
func TestAppSink_VoiceClipWithoutRateReportsOne(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	s.tts = &mockVoiceTTS{data: []byte("clip")}
	var rates []float64
	s.attachVoice = func(_ []byte, rate float64, _ string) error {
		rates = append(rates, rate)
		return nil
	}
	s.Emit(agent.WithTrigger(context.Background(), "voice"), turnevent.TurnComplete{FinalText: "Hello there"})
	if len(rates) != 1 || rates[0] != 1 {
		t.Fatalf("attachVoice rates = %v, want [1]", rates)
	}
}

func TestWireTTSRate(t *testing.T) {
	for _, tc := range []struct{ in, want float64 }{{0, 0}, {1, 0}, {-1, 0}, {1.5, 1.5}, {0.8, 0.8}} {
		if got := wireTTSRate(tc.in); got != tc.want {
			t.Errorf("wireTTSRate(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

// The Media frame's ttsRate is on the wire when set and absent at rate 1.
func TestMedia_TTSRateWire(t *testing.T) {
	raw, err := json.Marshal(fap.Media{ConversationID: "c", MessageID: "m", BlobID: "b", MIME: "audio/mpeg", TTSRate: wireTTSRate(1.3)})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m["ttsRate"] != 1.3 {
		t.Errorf("ttsRate = %v, want 1.3 in %s", m["ttsRate"], raw)
	}
	raw, _ = json.Marshal(fap.Media{ConversationID: "c", MessageID: "m", BlobID: "b", MIME: "audio/mpeg", TTSRate: wireTTSRate(1)})
	m = nil
	_ = json.Unmarshal(raw, &m)
	if _, ok := m["ttsRate"]; ok {
		t.Errorf("ttsRate present at rate 1: %s", raw)
	}
}

// /app/speech sends the applied rate in a header, and none at rate 1.
func TestServeSpeech_AppliedRateHeader(t *testing.T) {
	tts := &mockVoiceTTS{data: []byte("RIFF\x00\x00\x00\x00WAVEfmt "), rate: 1.25}
	h, tok := speechHub(t, tts)
	w := postSpeech(h, tok, `{"agentId":"a","source":"groq","text":"hello"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, body %q", w.Code, w.Body.String())
	}
	if got := w.Header().Get(SpeechRateHeader); got != "1.25" {
		t.Errorf("%s = %q, want 1.25", SpeechRateHeader, got)
	}

	tts.rate = 0
	w = postSpeech(h, tok, `{"agentId":"a","source":"groq","text":"hello"}`)
	if got := w.Header().Get(SpeechRateHeader); got != "" {
		t.Errorf("%s = %q at rate 1, want absent", SpeechRateHeader, got)
	}
}
