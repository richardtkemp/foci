package main

import (
	"strings"
	"testing"

	"foci/internal/app"
	"foci/internal/config"
	"foci/internal/jitmemory"
	"foci/internal/memory"
)

// TestJITFastAsk_PassesJudgeCallSettings (#3304): the JIT engine's model
// call reaches app.FastAsk whole, the judge's reasoning, token cap and
// provider routing (and its JSON form, #3459) included.
func TestJITFastAsk_PassesJudgeCallSettings(t *testing.T) {
	c := jitmemory.ModelCall{What: "jit memory judge", Model: "~openai/gpt-luna-latest", System: "sys", User: "user",
		MaxTokens: 2000, Reasoning: "low", Provider: "groq", NoFallbacks: true,
		WholeInput: true, JSON: jitmemory.JSONForm{System: "json sys", User: "json user", Schema: "{}"}}
	got := jitFastAsk("clutch", c)
	want := app.FastAsk{What: "jit memory judge", Memory: true, Model: "~openai/gpt-luna-latest", System: "sys", User: "user",
		MaxTokens: 2000, AgentID: "clutch", Reasoning: "low", Provider: "groq", NoFallbacks: true,
		WholeInput: true, JSON: app.FastAskJSON{System: "json sys", User: "json user", Schema: "{}"}}
	if got != want {
		t.Fatalf("FastAsk = %+v, want %+v", got, want)
	}
}

// #3335: a wiki source keeps its kind in the index's source map (no recency
// boost) and JIT names it as the index does: a global one bare and, as the
// agent's copy, prefixed; an agent one prefixed.
func TestJITWikiSourcesAndKind(t *testing.T) {
	cfg := &config.Config{}
	cfg.Memory.Sources = []config.MemorySource{{Name: "shared-wiki", Dir: "/w2", Weight: 1, Kind: config.MemorySourceKindWiki}}
	acfg := config.AgentConfig{ID: "clutch"}
	acfg.Memory.Sources = []config.MemorySource{
		{Name: "clutch", Dir: "/m", Weight: 1},
		{Name: "wiki", Dir: "/w", Weight: 1, Kind: config.MemorySourceKindWiki},
	}
	got := strings.Join(jitWikiSources(cfg, acfg), ",")
	if got != "shared-wiki,agent/wiki" {
		t.Fatalf("jitWikiSources = %s", got)
	}
	combined := buildAgentMemorySources(map[string]memory.SourceConfig{"shared-wiki": {Dir: "/w2", Kind: config.MemorySourceKindWiki}}, acfg.Memory.Sources)
	if combined["agent/wiki"].Kind != memory.SourceKindWiki || combined["shared-wiki"].Kind != memory.SourceKindWiki || combined["agent/clutch"].Kind != "" {
		t.Fatalf("source kinds = %+v", combined)
	}
}
