package config

import (
	"strings"
	"time"
)

// Live voice call defaults (#3465), the values the VoiceCallConfig default
// tags document.
const (
	DefaultVoiceCallEndpoint        = "wss://api.fish.audio/v1/realtime"
	DefaultVoiceCallModel           = "realtime-1-mini"
	DefaultVoiceCallSilenceTimeout  = 5 * time.Minute // Dick 2026-12-16 Q8: "5 mins silence"
	DefaultVoiceCallShellWait       = 5 * time.Second
	DefaultVoiceCallShellTimeout    = 10 * time.Minute
	DefaultVoiceCallMaxToolCalls    = 3
	DefaultVoiceCallContextMessages = 20
	DefaultVoiceCallMaxResultChars  = 6000
	DefaultVoiceCallTranscriptHold  = 4 * time.Second
)

// ResolvedVoiceCall is the resolved [voice_call] section (#3465). Durations
// that are unset, unparsable or not positive take their defaults.
type ResolvedVoiceCall struct {
	Endpoint        string
	Model           string
	Secret          string // "" = the endpoint host's key name
	Voice           string // "" = the service's default voice
	Instructions    string // a prompt path, "" (default search) or "none"
	SilenceTimeout  time.Duration
	ShellWait       time.Duration
	ShellTimeout    time.Duration
	MaxToolCalls    int
	ContextMessages int
	MaxResultChars  int
	TranscriptHold  time.Duration
	JIT             bool // JIT memory in calls (still needs [jit_memory] on)

	// Fish Realtime session settings: "" or nil = not sent.
	Eagerness             string
	Thinking              *bool
	Language              string
	TranscriptionLanguage string
	AudioLeadMs           *int
	NoBackchannel         *bool
}

func resolveVoiceCall(m VoiceCallConfig) ResolvedVoiceCall {
	str := func(p *string, def string) string {
		if v := strings.TrimSpace(DerefStr(p)); v != "" {
			return v
		}
		return def
	}
	dur := func(p *string, def time.Duration) time.Duration {
		if d, err := time.ParseDuration(strings.TrimSpace(DerefStr(p))); err == nil && d > 0 {
			return d
		}
		return def
	}
	return ResolvedVoiceCall{
		Endpoint:        str(m.Endpoint, DefaultVoiceCallEndpoint),
		Model:           str(m.Model, DefaultVoiceCallModel),
		Secret:          str(m.Secret, ""),
		Voice:           str(m.Voice, ""),
		Instructions:    str(m.Instructions, ""),
		SilenceTimeout:  dur(m.SilenceTimeout, DefaultVoiceCallSilenceTimeout),
		ShellWait:       dur(m.ShellWait, DefaultVoiceCallShellWait),
		ShellTimeout:    dur(m.ShellTimeout, DefaultVoiceCallShellTimeout),
		MaxToolCalls:    positiveOr(m.MaxToolCalls, DefaultVoiceCallMaxToolCalls),
		ContextMessages: intOr(m.ContextMessages, DefaultVoiceCallContextMessages),
		MaxResultChars:  positiveOr(m.MaxResultChars, DefaultVoiceCallMaxResultChars),
		TranscriptHold:  dur(m.TranscriptHold, DefaultVoiceCallTranscriptHold),
		JIT:             DerefBoolDefault(m.JIT, true),

		Eagerness:             str(m.Eagerness, ""),
		Thinking:              m.Thinking,
		Language:              str(m.Language, ""),
		TranscriptionLanguage: str(m.TranscriptionLanguage, ""),
		AudioLeadMs:           m.AudioLeadMs,
		NoBackchannel:         m.NoBackchannel,
	}
}
