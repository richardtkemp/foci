package config

import "testing"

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
