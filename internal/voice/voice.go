package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"

	"foci/internal/config"
	"foci/internal/log"
	"foci/internal/procx"
	"foci/internal/ratelimit"
	"foci/internal/tempdir"
)

// HTTPOpts bounds outbound STT/TTS HTTP calls: a request timeout and a cap on
// the response body read. Zero values fall back to the package defaults so
// direct struct construction (e.g. in tests) stays safe.
type HTTPOpts struct {
	Timeout     time.Duration
	MaxResponse int64
}

func (o HTTPOpts) client() *http.Client {
	t := o.Timeout
	if t <= 0 {
		t = defaultHTTPTimeout
	}
	// Rate-limit aware: a 429 (e.g. Groq's per-day token cap) surfaces as a typed
	// *ratelimit.Error instead of a raw body dump. Degrade mode — never block a
	// per-message TTS/STT call waiting out a multi-minute window; the caller falls
	// back to text-only and logs quietly.
	return &http.Client{
		Timeout:   t,
		Transport: &ratelimit.Transport{Kind: ratelimit.KindRequest, Mode: ratelimit.ModeDegrade},
	}
}

func (o HTTPOpts) maxResponse() int64 {
	if o.MaxResponse <= 0 {
		return defaultMaxResponseBytes
	}
	return o.MaxResponse
}

const (
	defaultHTTPTimeout      = 60 * time.Second
	defaultMaxResponseBytes = 64 << 20 // 64 MiB
)

// STT transcribes audio to text.
type STT interface {
	Transcribe(ctx context.Context, audioData []byte, filename string) (string, error)
}

// TTS synthesizes text to audio bytes (MP3 or OGG).
type TTS interface {
	Synthesize(ctx context.Context, text string) ([]byte, error)
}

// Configured reports whether t can speak now. A nil t cannot. A t that
// resolves its provider per call (and so is never nil itself) answers through
// a Configured method; any other t can.
func Configured(t TTS) bool {
	if t == nil {
		return false
	}
	if c, ok := t.(interface{ Configured() bool }); ok {
		return c.Configured()
	}
	return true
}

// STTConfigured reports whether s can transcribe now, the STT twin of
// Configured. A nil s cannot. An s that resolves its provider per call (and so
// is never nil itself, #3042) answers through a Configured method; any other
// s can.
func STTConfigured(s STT) bool {
	if s == nil {
		return false
	}
	if c, ok := s.(interface{ Configured() bool }); ok {
		return c.Configured()
	}
	return true
}

// WithRate returns a copy of the TTS provider with the given speech rate.
// If the provider doesn't support rate overrides, it returns itself unchanged.
func WithRate(t TTS, rate float64) TTS {
	if rate == 0 {
		return t
	}
	switch p := t.(type) {
	case *EdgeTTS:
		cp := *p
		cp.Rate = rate
		return &cp
	case *OpenAITTS:
		cp := *p
		cp.Speed = rate
		return &cp
	case *GoogleTTS:
		cp := *p
		cp.Speed = rate
		return &cp
	case *maxCharsTTS:
		cp := *p
		cp.inner = WithRate(p.inner, rate)
		return &cp
	default:
		return t
	}
}

// NewTTS creates a TTS provider from a TTSConfig and resolved API key.
// Rate is NOT baked in — apply at resolution time via WithRate. MaxChars IS baked
// in, so every path to this provider has the limit: a chain, /app/speech, and an
// unknown agent override that gets the default provider. http bounds the
// outbound HTTP call for API-backed providers (ignored by the CLI edge-tts).
func NewTTS(cfg config.TTSConfig, apiKey string, http HTTPOpts) (TTS, error) {
	switch cfg.Format {
	case "edge-tts":
		return WithMaxChars(&EdgeTTS{Command: cfg.Command, Voice: cfg.Voice}, cfg.MaxChars), nil
	case "openai":
		if cfg.LocalSpeedControl && !FFmpegAvailable() {
			voiceLog.Warnf("tts %q: local_speed_control: %s not on PATH; the rate is applied with the built-in stretch (lower quality)", cfg.ID, ffmpegBinary)
		}
		return WithMaxChars(&OpenAITTS{
			Endpoint:       cfg.Endpoint,
			APIKey:         apiKey,
			Model:          cfg.Model,
			Voice:          cfg.Voice,
			ResponseFormat: cfg.ResponseFormat,
			LocalSpeed:     cfg.LocalSpeedControl,
			HTTP:           http,
		}, cfg.MaxChars), nil
	case "google":
		return WithMaxChars(&GoogleTTS{
			Endpoint:       cfg.Endpoint,
			APIKey:         apiKey,
			Voice:          cfg.Voice,
			ResponseFormat: cfg.ResponseFormat,
			HTTP:           http,
		}, cfg.MaxChars), nil
	default:
		return nil, fmt.Errorf("unknown TTS format %q (must be \"openai\", \"google\" or \"edge-tts\")", cfg.Format)
	}
}

// NewSTT creates an STT provider from config values. http bounds the outbound
// transcription HTTP call.
func NewSTT(format, endpoint, apiKey, model string, http HTTPOpts) (STT, error) {
	switch format {
	case "openai":
		return &OpenAISTT{
			Endpoint: endpoint,
			APIKey:   apiKey,
			Model:    model,
			HTTP:     http,
		}, nil
	default:
		return nil, fmt.Errorf("unknown STT format %q (must be \"openai\")", format)
	}
}

// --- STT implementations ---

// OpenAISTT sends audio to an OpenAI-compatible audio transcription API.
// Works with Groq, OpenAI, or any compatible endpoint.
type OpenAISTT struct {
	Endpoint string // e.g. "https://api.groq.com/openai/v1/audio/transcriptions"
	APIKey   string // Bearer token
	Model    string // e.g. "whisper-large-v3"
	HTTP     HTTPOpts
}

// STTCredential declares the direct-call contract for this provider (#2315):
// the same endpoint, key and model Transcribe uses, plus the multipart shape it
// sends them in. OpenAI-multipart is the only shape NewSTT can build, so it is
// the only format a client will ever see here.
func (w *OpenAISTT) STTCredential() STTCredential {
	return STTCredential{
		Endpoint:   w.Endpoint,
		Model:      w.Model,
		APIKey:     w.APIKey,
		Format:     sttFormatOpenAIMultipart,
		FileField:  sttFileField,
		ModelField: sttModelField,
	}
}

func (w *OpenAISTT) Transcribe(ctx context.Context, audioData []byte, filename string) (string, error) {
	voiceLog.Debugf("stt audio=%d bytes model=%s key=%s", len(audioData), w.Model, log.FormatKeySuffix(w.APIKey))
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)

	fw, err := mw.CreateFormFile(sttFileField, filename)
	if err != nil {
		return "", fmt.Errorf("create form file: %w", err)
	}
	if _, err := fw.Write(audioData); err != nil {
		return "", fmt.Errorf("write audio data: %w", err)
	}

	if w.Model != "" {
		if err := mw.WriteField(sttModelField, w.Model); err != nil {
			return "", fmt.Errorf("write model field: %w", err)
		}
	}
	if err := mw.WriteField("response_format", "text"); err != nil {
		return "", fmt.Errorf("write response_format field: %w", err)
	}
	if err := mw.Close(); err != nil {
		return "", fmt.Errorf("close multipart writer: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", w.Endpoint, &buf)
	if err != nil {
		return "", fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if w.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+w.APIKey)
	}

	resp, err := w.HTTP.client().Do(req)
	if err != nil {
		return "", fmt.Errorf("whisper request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	body, err := io.ReadAll(io.LimitReader(resp.Body, w.HTTP.maxResponse()))
	if err != nil {
		return "", fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("whisper API error %d: %s", resp.StatusCode, string(body))
	}

	return strings.TrimSpace(string(body)), nil
}

// --- TTS implementations ---

// EdgeTTS uses the edge-tts CLI (free, no API key).
type EdgeTTS struct {
	Command string  // binary name, default "edge-tts"
	Voice   string  // e.g. "en-US-AndrewNeural"
	Rate    float64 // speed multiplier: 1.3 = +30%, 0.8 = -20% (0 means omit --rate)
}

func (e *EdgeTTS) Synthesize(ctx context.Context, text string) ([]byte, error) {
	voiceLog.Debugf("tts edge-tts text=%d chars voice=%s", len(text), e.Voice)
	cmd := e.Command
	if cmd == "" {
		cmd = "edge-tts"
	}

	tmpFile, err := tempdir.Create("foci-tts-*.mp3")
	if err != nil {
		return nil, fmt.Errorf("create temp file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return nil, fmt.Errorf("close temp file: %w", err)
	}
	mp3Path := tmpFile.Name()
	defer func() { _ = os.Remove(mp3Path) }()

	args := []string{"--text", text, "--write-media", mp3Path}
	if e.Voice != "" {
		args = append([]string{"--voice", e.Voice}, args...)
	}
	if e.Rate != 0 {
		args = append(args, "--rate", rateToEdgeTTS(e.Rate))
	}

	// Trusted: foci's own TTS pipeline.
	ttsCmd := procx.Spawn(ctx, procx.Trusted, cmd, args...)
	if output, err := ttsCmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("edge-tts: %w: %s", err, string(output))
	}

	data, err := os.ReadFile(mp3Path)
	if err != nil {
		return nil, fmt.Errorf("read tts output: %w", err)
	}

	ReportAppliedRate(ctx, edgeTTSAppliedRate(e.Rate))
	return data, nil
}

// rateToEdgeTTS converts a speed multiplier (e.g. 1.3) to edge-tts --rate format (e.g. "+30%").
func rateToEdgeTTS(rate float64) string {
	pct := math.Round((rate - 1.0) * 100)
	if pct >= 0 {
		return fmt.Sprintf("+%d%%", int(pct))
	}
	return fmt.Sprintf("%d%%", int(pct))
}

// OpenAITTS uses an OpenAI-compatible TTS API (OpenRouter, Groq, OpenAI).
type OpenAITTS struct {
	Endpoint       string  // e.g. "https://openrouter.ai/api/v1/audio/speech"
	APIKey         string  // Bearer token
	Model          string  // e.g. "openai/tts-1-mini"
	Voice          string  // e.g. "alloy"
	Speed          float64 // 0.25–4.0 (default 1.0, 0 means omit)
	ResponseFormat string  // e.g. "mp3", "wav" (default: "wav")
	// LocalSpeed applies Speed here, by time-stretching the WAV response, and
	// leaves it out of the request ([[tts]] local_speed_control, #2940). For an
	// endpoint that ignores speed (Groq Orpheus, #2937). The stretch is ffmpeg
	// atempo when ffmpeg is on PATH, else the built-in WSOLA (#2943).
	LocalSpeed bool
	HTTP       HTTPOpts
}

// ttsRequest is the JSON payload for an OpenAI-compatible TTS API call.
type ttsRequest struct {
	Model          string  `json:"model"`
	Input          string  `json:"input"`
	Voice          string  `json:"voice"`
	Speed          float64 `json:"speed,omitempty"`
	ResponseFormat string  `json:"response_format"`
}

func (o *OpenAITTS) Synthesize(ctx context.Context, text string) ([]byte, error) {
	voiceLog.Debugf("tts openai text=%d chars model=%s key=%s", len(text), o.Model, log.FormatKeySuffix(o.APIKey))
	voice := o.Voice
	if voice == "" {
		voice = "alloy"
	}
	responseFormat := o.ResponseFormat
	if responseFormat == "" {
		responseFormat = "wav"
	}

	// The endpoint gets the speed, unless the voice is marked LocalSpeed: then
	// foci stretches the clip itself (Groq's Orpheus accepts "speed" and
	// ignores it, #2937) and leaves speed out, so the rate is not applied twice.
	// Config validation keeps LocalSpeed to WAV responses.
	localRate := o.LocalSpeed && o.Speed != 0 && o.Speed != 1
	apiSpeed := o.Speed
	if localRate {
		apiSpeed = 0
	}

	payload, err := json.Marshal(&ttsRequest{
		Model:          o.Model,
		Input:          text,
		Voice:          voice,
		Speed:          apiSpeed,
		ResponseFormat: responseFormat,
	})
	if err != nil {
		return nil, fmt.Errorf("marshal tts request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", o.Endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("create tts request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if o.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+o.APIKey)
	}

	resp, err := o.HTTP.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("tts request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	audioData, err := io.ReadAll(io.LimitReader(resp.Body, o.HTTP.maxResponse()))
	if err != nil {
		return nil, fmt.Errorf("read tts response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("tts API error %d: %s", resp.StatusCode, string(audioData))
	}

	if localRate {
		stretched, err := stretchLocal(ctx, audioData, o.Speed)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			// Unexpected body (not PCM16 WAV): play it at its own rate rather
			// than lose the reply.
			voiceLog.Warnf("tts openai model=%s: rate %.2f not applied: %v", o.Model, o.Speed, err)
			ReportAppliedRate(ctx, 1)
			return audioData, nil
		}
		ReportAppliedRate(ctx, o.Speed)
		return stretched, nil
	}
	ReportAppliedRate(ctx, apiSpeed)
	return audioData, nil
}
