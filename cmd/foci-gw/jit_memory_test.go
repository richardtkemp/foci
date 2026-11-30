package main

import (
	"testing"

	"foci/internal/app"
	"foci/internal/jitmemory"
)

// TestJITFastAsk_PassesJudgeCallSettings (#3304): the JIT engine's model
// call reaches app.FastAsk whole, the judge's reasoning, token cap and
// provider routing included.
func TestJITFastAsk_PassesJudgeCallSettings(t *testing.T) {
	c := jitmemory.ModelCall{What: "jit memory judge", Model: "~openai/gpt-luna-latest", System: "sys", User: "user",
		MaxTokens: 2000, Reasoning: "low", Provider: "groq", NoFallbacks: true}
	got := jitFastAsk("clutch", c)
	want := app.FastAsk{What: "jit memory judge", Model: "~openai/gpt-luna-latest", System: "sys", User: "user",
		MaxTokens: 2000, AgentID: "clutch", Reasoning: "low", Provider: "groq", NoFallbacks: true}
	if got != want {
		t.Fatalf("FastAsk = %+v, want %+v", got, want)
	}
}
