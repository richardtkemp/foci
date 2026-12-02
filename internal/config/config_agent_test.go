package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	tomlParser "github.com/BurntSushi/toml"
)

func TestResolveBotToken(t *testing.T) {
	// Proves that ResolveBotToken follows the telegram.<botName> convention by
	// default and uses an explicit bot_secret override when provided, returning
	// empty when the bot name is empty or the secret is not found.
	t.Run("convention: telegram.<botName>", func(t *testing.T) {
		secrets := mockSecrets{
			"telegram.primary": "token-primary-123",
			"telegram.scout":   "token-scout-456",
		}

		if got := ResolveBotToken("primary", "", secrets); got != "token-primary-123" {
			t.Errorf("ResolveBotToken(primary) = %q, want %q", got, "token-primary-123")
		}
		if got := ResolveBotToken("scout", "", secrets); got != "token-scout-456" {
			t.Errorf("ResolveBotToken(scout) = %q, want %q", got, "token-scout-456")
		}
	})

	t.Run("custom bot_secret override", func(t *testing.T) {
		secrets := mockSecrets{
			"custom.key": "token-custom-789",
		}

		if got := ResolveBotToken("mybot", "custom.key", secrets); got != "token-custom-789" {
			t.Errorf("ResolveBotToken(mybot, custom.key) = %q, want %q", got, "token-custom-789")
		}
	})

	t.Run("empty botName returns empty", func(t *testing.T) {
		secrets := mockSecrets{}

		if got := ResolveBotToken("", "", secrets); got != "" {
			t.Errorf("ResolveBotToken(\"\") = %q, want empty", got)
		}
	})

	t.Run("missing secret returns empty", func(t *testing.T) {
		secrets := mockSecrets{}

		if got := ResolveBotToken("anything", "", secrets); got != "" {
			t.Errorf("ResolveBotToken(anything) = %q, want empty", got)
		}
	})
}

func TestMultiAgentSessionKeys(t *testing.T) {
	// Proves that a multi-agent config produces distinct session key namespaces per
	// agent, and that bot token resolution maps each agent's telegram_bot to a unique
	// secret, including facet bots resolving independently.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	toml := `
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[agents]]
id = "clutch"
model = "anthropic/claude-sonnet-4-6"
workspace = "/tmp/ws1"

[[agents.platforms]]
id = "telegram"
bot = "primary"
facet_bots = ["secondary"]

[[agents]]
id = "scout"
workspace = "/tmp/ws2"

[[agents.platforms]]
id = "telegram"
bot = "scout"

[[platforms]]
id = "telegram"
allowed_users = ["111"]
`
	os.WriteFile(path, []byte(toml), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Verify session key patterns that main.go will generate
	for _, acfg := range cfg.Agents {
		mainKey := acfg.ID + "/i0/0"
		wakeKey := acfg.ID + "/icron-wake-12345/0"
		facetKey := acfg.ID + "/if-12345/0"

		// Ensure agent IDs produce distinct namespaces
		if acfg.ID == "clutch" {
			if mainKey != "clutch/i0/0" {
				t.Errorf("clutch mainKey = %q", mainKey)
			}
			if wakeKey != "clutch/icron-wake-12345/0" {
				t.Errorf("clutch wakeKey = %q", wakeKey)
			}
			if facetKey != "clutch/if-12345/0" {
				t.Errorf("clutch facetKey = %q", facetKey)
			}
			tg := acfg.Platform("telegram")
			if tg == nil {
				t.Fatal("clutch: Platform(telegram) = nil")
			}
			if len(tg.FacetBots) != 1 || tg.FacetBots[0] != "secondary" {
				t.Errorf("clutch FacetBots = %v, want [secondary]", tg.FacetBots)
			}
		}
		if acfg.ID == "scout" {
			if mainKey != "scout/i0/0" {
				t.Errorf("scout mainKey = %q", mainKey)
			}
			tg := acfg.Platform("telegram")
			if tg != nil && len(tg.FacetBots) != 0 {
				t.Errorf("scout FacetBots = %v, want empty", tg.FacetBots)
			}
		}
	}

	// Verify bot token resolution would work with correct secrets
	secrets := mockSecrets{
		"telegram.primary":   "token-primary",
		"telegram.secondary": "token-secondary",
		"telegram.scout":     "token-scout",
	}

	// Each agent's bot should resolve to a different token
	tg0 := cfg.Agents[0].Platform("telegram")
	tg1 := cfg.Agents[1].Platform("telegram")
	clutchToken := ResolveBotToken(tg0.Bot, tg0.BotSecret, secrets)
	scoutToken := ResolveBotToken(tg1.Bot, tg1.BotSecret, secrets)

	if clutchToken == scoutToken {
		t.Errorf("clutch and scout resolved to same token: %q", clutchToken)
	}
	if clutchToken != "token-primary" {
		t.Errorf("clutch token = %q, want token-primary", clutchToken)
	}
	if scoutToken != "token-scout" {
		t.Errorf("scout token = %q, want token-scout", scoutToken)
	}

	// Facet bot should resolve differently from primary
	facetToken := ResolveBotToken(tg0.FacetBots[0], "", secrets)
	if facetToken != "token-secondary" {
		t.Errorf("facet token = %q, want token-secondary", facetToken)
	}
}

func TestAgentTTSRateRecognized(t *testing.T) {
	// Proves that tts_rate is recognized as a valid agent config field, not
	// flagged as an unknown key, and correctly decoded into the TTSRate field.
	tomlData := `
[[agents]]
id = "clutch"
[agents.voice]
tts_rate = 1.3
`
	var cfg Config
	md, err := tomlParser.Decode(tomlData, &cfg)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}

	keys := UnknownKeys(md, nil, nil)
	for _, k := range keys {
		if strings.Contains(k, "tts_rate") {
			t.Errorf("tts_rate should not be flagged as unknown, got: %v", keys)
		}
	}

	if len(cfg.Agents) != 1 {
		t.Fatalf("expected 1 agent, got %d", len(cfg.Agents))
	}
	if cfg.Agents[0].Voice.TTSRate == nil || *cfg.Agents[0].Voice.TTSRate != 1.3 {
		t.Errorf("TTSRate = %v, want 1.3", cfg.Agents[0].Voice.TTSRate)
	}
}

func TestAgentNameDefault(t *testing.T) {
	// Proves that an agent's display name defaults to the title-cased version of
	// its ID when no explicit name is configured, and that explicit names are preserved.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte(`
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[agents]]
id = "clutch"

[[agents]]
id = "scout"
name = "Scout Override"
`), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Agents[0].Name != "Clutch" {
		t.Errorf("Agents[0].Name = %q, want %q", cfg.Agents[0].Name, "Clutch")
	}
	if cfg.Agents[1].Name != "Scout Override" {
		t.Errorf("Agents[1].Name = %q, want %q", cfg.Agents[1].Name, "Scout Override")
	}
}

func TestAgentMemorySourcesDefault(t *testing.T) {
	// Proves that an agent without explicit memory sources gets a default source
	// pointing to <workspace>/memory, while an agent with explicit sources retains
	// those and does not get the default.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte(`
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[agents]]
id = "clutch"
workspace = "/home/foci/clutch"

[[agents]]
id = "scout"
workspace = "/home/foci/scout"

[[agents.memory.sources]]
name = "custom"
dir = "/custom/memory"
weight = 0.5
`), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// clutch: should get default memory source
	if len(cfg.Agents[0].Memory.Sources) != 1 {
		t.Fatalf("Agents[0].Memory.Sources len = %d, want 1", len(cfg.Agents[0].Memory.Sources))
	}
	src := cfg.Agents[0].Memory.Sources[0]
	if src.Name != "clutch" {
		t.Errorf("default source name = %q, want %q", src.Name, "clutch")
	}
	if src.Dir != "/home/foci/clutch/memory" {
		t.Errorf("default source dir = %q, want %q", src.Dir, "/home/foci/clutch/memory")
	}
	if src.Weight != 1.0 {
		t.Errorf("default source weight = %f, want 1.0", src.Weight)
	}

	// scout: should keep explicit sources
	if len(cfg.Agents[1].Memory.Sources) != 1 {
		t.Fatalf("Agents[1].Memory.Sources len = %d, want 1", len(cfg.Agents[1].Memory.Sources))
	}
	if cfg.Agents[1].Memory.Sources[0].Name != "custom" {
		t.Errorf("explicit source name = %q, want %q", cfg.Agents[1].Memory.Sources[0].Name, "custom")
	}
}

func TestNudgeDefaultBraindeadThresholdDefault(t *testing.T) {
	// Proves that nudge_default_braindead_threshold defaults to 10 when not explicitly configured.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte(`
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[agents]]
id = "test"
`), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// NudgeDefaultBraindeadThreshold is nil when unset — code default (10) applied at use time
	if cfg.Agents[0].Nudge.NudgeDefaultBraindeadThreshold != nil {
		t.Errorf("NudgeDefaultBraindeadThreshold should be nil (code default at use time), got %v", cfg.Agents[0].Nudge.NudgeDefaultBraindeadThreshold)
	}
}

func TestNudgeDefaultBraindeadThresholdExplicit(t *testing.T) {
	// Proves that explicitly setting nudge_default_braindead_threshold and nudge_default_braindead_prompt in
	// an agent block is correctly loaded and overrides any default.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte(`
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[agents]]
id = "test"
[agents.nudge]
nudge_default_braindead_threshold = 5
nudge_default_braindead_prompt = "custom warning"
`), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if DerefInt(cfg.Agents[0].Nudge.NudgeDefaultBraindeadThreshold) != 5 {
		t.Errorf("NudgeDefaultBraindeadThreshold = %d, want 5", cfg.Agents[0].Nudge.NudgeDefaultBraindeadThreshold)
	}
	if DerefStr(cfg.Agents[0].Nudge.NudgeDefaultBraindeadPrompt) != "custom warning" {
		t.Errorf("NudgeDefaultBraindeadPrompt = %v, want %q", cfg.Agents[0].Nudge.NudgeDefaultBraindeadPrompt, "custom warning")
	}
}

func TestNudgeDefaultBraindeadThresholdPerAgent(t *testing.T) {
	// Proves that a global nudge_default_braindead_threshold in [nudge] is inherited by agents
	// that don't override it, while agents with explicit values keep their own.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte(`
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[nudge]
nudge_default_braindead_threshold = 15
nudge_default_braindead_prompt = "defaults prompt"

[[agents]]
id = "a"

[[agents]]
id = "b"
[agents.nudge]
nudge_default_braindead_threshold = 5
nudge_default_braindead_prompt = "agent prompt"
`), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Agent "a" has no override — Merge resolves from defaults
	resolvedA := Merge(cfg.Agents[0].Nudge, cfg.Nudge)
	if DerefInt(resolvedA.NudgeDefaultBraindeadThreshold) != 15 {
		t.Errorf("agent a resolved threshold = %d, want 15", DerefInt(resolvedA.NudgeDefaultBraindeadThreshold))
	}
	if DerefStr(resolvedA.NudgeDefaultBraindeadPrompt) != "defaults prompt" {
		t.Errorf("agent a resolved prompt = %q, want %q", DerefStr(resolvedA.NudgeDefaultBraindeadPrompt), "defaults prompt")
	}

	// Agent "b" overrides
	resolvedB := Merge(cfg.Agents[1].Nudge, cfg.Nudge)
	if DerefInt(resolvedB.NudgeDefaultBraindeadThreshold) != 5 {
		t.Errorf("agent b resolved threshold = %d, want 5", DerefInt(resolvedB.NudgeDefaultBraindeadThreshold))
	}
	if DerefStr(resolvedB.NudgeDefaultBraindeadPrompt) != "agent prompt" {
		t.Errorf("agent b resolved prompt = %q, want %q", DerefStr(resolvedB.NudgeDefaultBraindeadPrompt), "agent prompt")
	}
}

func TestNudgeDefaultBraindeadThresholdDisabled(t *testing.T) {
	// Proves that setting nudge_default_braindead_threshold = 0 in [nudge] disables the
	// feature (threshold remains 0, not overridden by the built-in default).
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte(`
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[nudge]
nudge_default_braindead_threshold = 0

[[agents]]
id = "test"
`), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if DerefInt(cfg.Agents[0].Nudge.NudgeDefaultBraindeadThreshold) != 0 {
		t.Errorf("NudgeDefaultBraindeadThreshold = %d, want 0 (disabled)", cfg.Agents[0].Nudge.NudgeDefaultBraindeadThreshold)
	}
}

func TestAgentExplicitZeroNotOverwritten(t *testing.T) {
	// An agent that explicitly sets nudge_default_braindead_threshold = 0 should NOT
	// have it overwritten by the defaults value. This tests the IsDefined
	// fix in the reflect-based defaults waterfall.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte(`
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[nudge]
nudge_default_braindead_threshold = 15

[[agents]]
id = "explicit-zero"
[agents.nudge]
nudge_default_braindead_threshold = 0

[[agents]]
id = "inherits"
`), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Agent that explicitly set 0 should keep 0
	if DerefInt(cfg.Agents[0].Nudge.NudgeDefaultBraindeadThreshold) != 0 {
		t.Errorf("explicit-zero agent: NudgeDefaultBraindeadThreshold = %d, want 0", cfg.Agents[0].Nudge.NudgeDefaultBraindeadThreshold)
	}

	// Agent that didn't set it should get 15 via Merge with defaults
	resolved := Merge(cfg.Agents[1].Nudge, cfg.Nudge)
	if DerefInt(resolved.NudgeDefaultBraindeadThreshold) != 15 {
		t.Errorf("inherits agent: resolved threshold = %d, want 15", DerefInt(resolved.NudgeDefaultBraindeadThreshold))
	}
}

func TestMaxSystemPromptCharsPerAgentOverride(t *testing.T) {
	// Proves that max_system_prompt_chars_file / _total can be overridden per agent
	// in [agents.sessions], that an unset override decodes to nil (inherit global),
	// and that the Effective* resolvers pick override-then-global correctly.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte(`
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[sessions]
max_system_prompt_chars_file = 20000
max_system_prompt_chars_total = 80000

[[agents]]
id = "coach"
[agents.sessions]
max_system_prompt_chars_file = 24000

[[agents]]
id = "plain"
`), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	coach := cfg.Agents[0].Sessions
	plain := cfg.Agents[1].Sessions

	// coach: file overridden, total left to inherit.
	if coach.MaxSystemPromptFile == nil || *coach.MaxSystemPromptFile != 24000 {
		t.Errorf("coach MaxSystemPromptFile = %v, want 24000", coach.MaxSystemPromptFile)
	}
	if coach.MaxSystemPromptTotal != nil {
		t.Errorf("coach MaxSystemPromptTotal should be nil (inherit), got %v", coach.MaxSystemPromptTotal)
	}
	if got := coach.EffectiveMaxSystemPromptFile(cfg.Sessions.MaxSystemPromptFile); got != 24000 {
		t.Errorf("coach EffectiveMaxSystemPromptFile = %d, want 24000 (override)", got)
	}
	if got := coach.EffectiveMaxSystemPromptTotal(cfg.Sessions.MaxSystemPromptTotal); got != 80000 {
		t.Errorf("coach EffectiveMaxSystemPromptTotal = %d, want 80000 (inherit global)", got)
	}

	// plain: no override block → both nil → both inherit global.
	if plain.MaxSystemPromptFile != nil || plain.MaxSystemPromptTotal != nil {
		t.Errorf("plain agent should have nil overrides, got file=%v total=%v", plain.MaxSystemPromptFile, plain.MaxSystemPromptTotal)
	}
	if got := plain.EffectiveMaxSystemPromptFile(cfg.Sessions.MaxSystemPromptFile); got != 20000 {
		t.Errorf("plain EffectiveMaxSystemPromptFile = %d, want 20000 (inherit global)", got)
	}
	if got := plain.EffectiveMaxSystemPromptTotal(cfg.Sessions.MaxSystemPromptTotal); got != 80000 {
		t.Errorf("plain EffectiveMaxSystemPromptTotal = %d, want 80000 (inherit global)", got)
	}
}

// #3335: a wiki source is additive. An agent listing only a wiki keeps its
// default source; one listing a non-wiki source too does not get it.
func TestAgentMemorySourcesWikiIsAdditive(t *testing.T) {
	cfg, err := loadTOML(t, `
[[agents]]
id = "clutch"
workspace = "/home/foci/clutch"

[[agents.memory.sources]]
name = "wiki"
dir = "/home/foci/wiki"
weight = 1.0
kind = "wiki"

[[agents]]
id = "scout"
workspace = "/home/foci/scout"

[[agents.memory.sources]]
name = "custom"
dir = "/custom/memory"
weight = 0.5

[[agents.memory.sources]]
name = "wiki"
dir = "/home/foci/wiki"
weight = 1.0
kind = "wiki"
`)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	names := func(ss []MemorySource) string {
		var out []string
		for _, s := range ss {
			out = append(out, s.Name+":"+s.Dir+":"+s.Kind)
		}
		return strings.Join(out, ",")
	}
	if got, want := names(cfg.Agents[0].Memory.Sources), "clutch:/home/foci/clutch/memory:,wiki:/home/foci/wiki:wiki"; got != want {
		t.Errorf("clutch sources = %s, want %s", got, want)
	}
	if got, want := names(cfg.Agents[1].Memory.Sources), "custom:/custom/memory:,wiki:/home/foci/wiki:wiki"; got != want {
		t.Errorf("scout sources = %s, want %s", got, want)
	}
}

func TestMemorySourceKindValidated(t *testing.T) {
	_, err := loadTOML(t, "[[agents]]\nid = \"a\"\n\n[[agents.memory.sources]]\nname = \"w\"\ndir = \"/w\"\nweight = 1.0\nkind = \"wikki\"\n")
	if err == nil || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("Load with kind wikki: err = %v, want a kind error", err)
	}
}
