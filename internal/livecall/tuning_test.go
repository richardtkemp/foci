package livecall

import (
	"encoding/json"
	"testing"
)

// TestSessionTuningOnTheWire proves each [voice_call] Fish setting (#3473)
// lands where Fish's session configuration reads it, and an unset one is
// not sent at all, so the service keeps its default.
func TestSessionTuningOnTheWire(t *testing.T) {
	decode := func(c SessionConfig) map[string]any {
		t.Helper()
		b, err := json.Marshal(c.wire())
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m["session"].(map[string]any)
	}
	input := func(s map[string]any) map[string]any {
		return s["audio"].(map[string]any)["input"].(map[string]any)
	}

	plain := decode(SessionConfig{InputRate: 16000, OutputRate: 24000, TranscribeCaller: true})
	for _, k := range []string{"fish", "reasoning"} {
		if _, ok := plain[k]; ok {
			t.Errorf("unset tuning sent %q: %v", k, plain[k])
		}
	}
	if _, ok := input(plain)["turn_detection"]; ok {
		t.Error("unset eagerness sent turn_detection")
	}
	if tr := input(plain)["transcription"].(map[string]any); len(tr) != 0 {
		t.Errorf("unset transcription language sent %v", tr)
	}

	off, lead, noBC := false, 250, true
	full := decode(SessionConfig{InputRate: 16000, OutputRate: 24000, TranscribeCaller: true, Tuning: Tuning{
		Eagerness: "low", Thinking: &off, Language: "en-GB",
		TranscriptionLanguage: "en", AudioLeadMs: &lead, NoBackchannel: &noBC,
	}})
	td, _ := input(full)["turn_detection"].(map[string]any)
	if td["eagerness"] != "low" || td["type"] != "semantic_vad" {
		t.Errorf("turn_detection = %v", td)
	}
	if _, ok := td["interrupt_response"]; ok {
		t.Error("turn_detection must leave interrupt_response at its default (barge-in)")
	}
	if tr := input(full)["transcription"].(map[string]any); tr["language"] != "en" {
		t.Errorf("transcription = %v", tr)
	}
	if _, ok := full["reasoning"]; ok {
		t.Errorf("reasoning sent: %v (Fish applies no session-level effort)", full["reasoning"])
	}
	fish, _ := full["fish"].(map[string]any)
	if fish["thinking"] != false || fish["language"] != "en-GB" || fish["audio_lead_ms"] != float64(250) || fish["no_backchannel"] != true {
		t.Errorf("fish = %v", fish)
	}
}
