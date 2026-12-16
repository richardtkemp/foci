package config

import (
	"testing"
	"time"
)

// TestResolveVoiceCallTunables proves the #3473 [voice_call] keys resolve
// per agent over global: the foci-side ones take their defaults when unset,
// and the Fish session settings stay unset (not sent) unless configured.
func TestResolveVoiceCallTunables(t *testing.T) {
	def := resolveVoiceCall(VoiceCallConfig{})
	if def.TranscriptHold != DefaultVoiceCallTranscriptHold || !def.JIT {
		t.Errorf("defaults: hold %v jit %v", def.TranscriptHold, def.JIT)
	}
	if def.Eagerness != "" || def.Thinking != nil || def.Language != "" ||
		def.TranscriptionLanguage != "" || def.AudioLeadMs != nil || def.NoBackchannel != nil {
		t.Errorf("unset Fish settings resolved to values: %+v", def)
	}

	str := func(s string) *string { return &s }
	no, lead := false, 300
	global := VoiceCallConfig{Eagerness: str("high"), Language: str("en"), TranscriptHold: str("2s")}
	agent := VoiceCallConfig{Eagerness: str("low"), JIT: &no, Thinking: &no, AudioLeadMs: &lead,
		TranscriptionLanguage: str("el"), NoBackchannel: &no}
	r := resolveVoiceCall(Merge(agent, global))
	if r.Eagerness != "low" || r.Language != "en" || r.TranscriptHold != 2*time.Second || r.JIT ||
		r.Thinking == nil || *r.Thinking || r.AudioLeadMs == nil || *r.AudioLeadMs != 300 ||
		r.TranscriptionLanguage != "el" || r.NoBackchannel == nil || *r.NoBackchannel {
		t.Errorf("resolved = %+v", r)
	}
}
