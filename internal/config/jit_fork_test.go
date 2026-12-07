package config

import (
	"os"
	"path/filepath"
	"testing"
)

// TestLoad_FastSummaryModelSet (#3402): cheap_judge_first = auto keys on
// whether the file itself sets the global [platforms.app]
// pin_summary_model; a per-agent app block's value, or none, is not it.
func TestLoad_FastSummaryModelSet(t *testing.T) {
	cases := []struct {
		name, body string
		want       bool
	}{
		{"unset", "[[platforms]]\nid = \"app\"\n", false},
		{"global app", "[[platforms]]\nid = \"app\"\n[platforms.app]\npin_summary_model = \"meta-llama/llama-3.1-8b-instruct\"\n", true},
		{"agent app only", "[[agents.platforms]]\nid = \"app\"\n[agents.platforms.app]\npin_summary_model = \"x\"\n", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "foci.toml")
			body := "[[agents]]\nid = \"test\"\nbackend = \"claude-code\"\n"
			if c.name == "agent app only" {
				body += c.body
			} else {
				body = c.body + "\n" + body
			}
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path, []string{"claude-code"})
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got := cfg.FastSummaryModelSet(); got != c.want {
				t.Errorf("FastSummaryModelSet = %v, want %v (keys %v)", got, c.want, cfg.DefinedKeys)
			}
			if got := Resolve(cfg, cfg.Agents[0]).JITMemory.SummaryModelSet; got != c.want {
				t.Errorf("resolved SummaryModelSet = %v, want %v", got, c.want)
			}
		})
	}
}

// TestResolveJITMemory_ForkKeys (#3402): judge_mode unset is "" (by
// backend), cheap_judge_first defaults to auto, fork_scope to all; bad
// values fall back to those.
func TestResolveJITMemory_ForkKeys(t *testing.T) {
	r := resolveJITMemory(JITMemoryConfig{})
	if r.JudgeMode != "" || r.CheapJudgeFirst != JITCheapFirstAuto || r.ForkScope != JITForkScopeAll {
		t.Fatalf("defaults: %+v", r)
	}
	r = resolveJITMemory(JITMemoryConfig{JudgeMode: Ptr(" Fork "), CheapJudgeFirst: Ptr("false"), ForkScope: Ptr("new_turn")})
	if r.JudgeMode != JITJudgeFork || r.CheapJudgeFirst != JITCheapFirstFalse || r.ForkScope != JITForkScopeNewTurn {
		t.Fatalf("set: %+v", r)
	}
	r = resolveJITMemory(JITMemoryConfig{JudgeMode: Ptr("x"), CheapJudgeFirst: Ptr("maybe"), ForkScope: Ptr("y")})
	if r.JudgeMode != "" || r.CheapJudgeFirst != JITCheapFirstAuto || r.ForkScope != JITForkScopeAll {
		t.Fatalf("bad values: %+v", r)
	}
}
