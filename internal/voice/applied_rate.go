package voice

import (
	"context"
	"math"
)

// appliedRateKey is the context key of an applied-rate recorder.
type appliedRateKey struct{}

// WithAppliedRateRecorder returns ctx carrying fn, which the voice that
// produces the audio calls with the speech rate it applied to that clip
// (#3366: the app plays a clip at the user's chosen speed DIVIDED by this
// rate, so its speed control shows the effective speed). Only a voice that
// actually applies a rate reports one; a clip with no report was made at the
// voice's own speed, which the caller treats as 1.0.
func WithAppliedRateRecorder(ctx context.Context, fn func(rate float64)) context.Context {
	return context.WithValue(ctx, appliedRateKey{}, fn)
}

// ReportAppliedRate tells ctx's recorder, if any, the rate a voice applied to
// the clip it is about to return. A rate of 0 means none: the call reports 1.
func ReportAppliedRate(ctx context.Context, rate float64) {
	if rate == 0 {
		rate = 1
	}
	if fn, ok := ctx.Value(appliedRateKey{}).(func(float64)); ok && fn != nil {
		fn(rate)
	}
}

// SynthesizeRated runs t and returns the audio with the speech rate the voice
// that spoke applied to it (#3366). The rate is 1 when the voice applies none.
// In a fallback chain, only the voice that succeeded reports: a voice reports
// only on success, just before it returns.
func SynthesizeRated(ctx context.Context, t TTS, text string) ([]byte, float64, error) {
	rate := 1.0
	audio, err := t.Synthesize(WithAppliedRateRecorder(ctx, func(r float64) { rate = r }), text)
	if err != nil {
		return nil, 0, err
	}
	return audio, rate, nil
}

// edgeTTSAppliedRate is the rate edge-tts applies for a requested rate: the
// --rate argument is a whole percentage (rateToEdgeTTS), so 1.333 becomes 1.33.
func edgeTTSAppliedRate(rate float64) float64 {
	if rate == 0 {
		return 1
	}
	return 1 + math.Round((rate-1)*100)/100
}
