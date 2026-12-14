package voice

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

type rateFake struct {
	rate float64
	err  error
}

func (f *rateFake) Synthesize(ctx context.Context, _ string) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	if f.rate != 0 {
		ReportAppliedRate(ctx, f.rate)
	}
	return []byte("clip"), nil
}

func TestSynthesizeRated_DefaultsToOne(t *testing.T) {
	_, rate, err := SynthesizeRated(context.Background(), &rateFake{}, "x")
	if err != nil || rate != 1 {
		t.Fatalf("rate, err = %v, %v; want 1, nil", rate, err)
	}
}

// In a chain only the voice that spoke reports: a failed link's rate is not
// the clip's.
func TestSynthesizeRated_ChainReportsTheVoiceThatSpoke(t *testing.T) {
	chain := &FallbackTTS{Chain: []ChainEntry{
		{ID: "a", TTS: &rateFake{rate: 2, err: errors.New("down")}},
		{ID: "b", TTS: WrapTTS(WithMaxChars(&rateFake{rate: 1.3}, 100), map[string]string{"x": "y"})},
	}}
	_, rate, err := SynthesizeRated(context.Background(), chain, "x")
	if err != nil || rate != 1.3 {
		t.Fatalf("rate, err = %v, %v; want 1.3, nil", rate, err)
	}
}

func TestSynthesizeRated_ErrorHasNoRate(t *testing.T) {
	_, rate, err := SynthesizeRated(context.Background(), &rateFake{err: errors.New("x")}, "x")
	if err == nil || rate != 0 {
		t.Fatalf("rate, err = %v, %v; want 0, error", rate, err)
	}
}

func TestEdgeTTSAppliedRate(t *testing.T) {
	for _, tc := range []struct{ in, want float64 }{{0, 1}, {1, 1}, {1.5, 1.5}, {1.333, 1.33}, {0.8, 0.8}} {
		if got := edgeTTSAppliedRate(tc.in); got < tc.want-1e-9 || got > tc.want+1e-9 {
			t.Errorf("edgeTTSAppliedRate(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func audioServer(t *testing.T, body []byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestOpenAITTS_ReportsAppliedRate(t *testing.T) {
	srv := audioServer(t, []byte("mp3"))
	tts := WithRate(&OpenAITTS{Endpoint: srv.URL, ResponseFormat: "mp3"}, 1.4)
	_, rate, err := SynthesizeRated(context.Background(), tts, "hi")
	if err != nil || rate != 1.4 {
		t.Fatalf("rate, err = %v, %v; want 1.4, nil", rate, err)
	}
}

// A local stretch that cannot apply (the body is not PCM16 WAV) plays the clip
// at its own speed: the reported rate must say so.
func TestOpenAITTS_FailedLocalStretchReportsOne(t *testing.T) {
	srv := audioServer(t, []byte("not a wav"))
	tts := WithRate(&OpenAITTS{Endpoint: srv.URL, LocalSpeed: true}, 1.5)
	_, rate, err := SynthesizeRated(context.Background(), tts, "hi")
	if err != nil || rate != 1 {
		t.Fatalf("rate, err = %v, %v; want 1, nil", rate, err)
	}
}

// Google clamps a rate above its maximum; the reported rate is the clamped one.
func TestGoogleTTS_ReportsClampedRate(t *testing.T) {
	f := newFakeGoogleTTS(t)
	g := WithRate(&GoogleTTS{Endpoint: f.srv.URL, APIKey: "k", Voice: "en-US-Neural2-J", ResponseFormat: "mp3"}, 3)
	_, rate, err := SynthesizeRated(context.Background(), g, "hi")
	if err != nil || rate != googleTTSMaxRate {
		t.Fatalf("rate, err = %v, %v; want %v, nil", rate, err, googleTTSMaxRate)
	}
}
