package config

import (
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	tomlParser "github.com/BurntSushi/toml"
)

func TestLoadNewConfigFields(t *testing.T) {
	// Proves that non-default values for all newly-added config fields across
	// multiple sections are correctly loaded from TOML into their struct fields.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")

	toml := `
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[agents]]
id = "test"
[agents.loop]
max_tool_loops = 50
max_output_tokens = 16384

[anthropic]
usage_api_timeout = "15s"

[[platforms]]
id = "telegram"
[platforms.telegram]
long_poll_timeout = "70s"

[[platforms]]
id = "discord"
facet_session_ttl = "30m"

[[platforms]]
id = "app"
[platforms.app]
checkbox_store_path = "cb.db"
checkbox_replay_ttl = "48h"
checkbox_replay_docs = 25
checkbox_retention = "600h"
checkbox_max_docs = 500

[http]
graceful_shutdown_timeout = "10s"

[memory]
search_limit = 50

[database]

[tools]
exec_default_timeout = 60
max_summary_chars = 500000
web_fetch_max_bytes = 2097152
`
	os.WriteFile(path, []byte(toml), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if DerefInt(cfg.Agents[0].Loop.MaxToolLoops) != 50 {
		t.Errorf("Agent.Defaults.Loop.MaxToolLoops = %d, want 50", cfg.Agents[0].Loop.MaxToolLoops)
	}
	if DerefInt(cfg.Agents[0].Loop.MaxOutputTokens) != 16384 {
		t.Errorf("Agent.Defaults.Loop.MaxOutputTokens = %d, want 16384", cfg.Agents[0].Loop.MaxOutputTokens)
	}
	tgPlat := cfg.Platform("telegram")
	if tgPlat == nil {
		t.Fatal("Platform(telegram) = nil")
	}
	if tgPlat.Telegram == nil || tgPlat.Telegram.LongPollTimeout != "70s" {
		t.Errorf("Platform(telegram).LongPollTimeout = %v, want 70s", tgPlat.Telegram)
	}
	dcPlat := cfg.Platform("discord")
	if dcPlat == nil {
		t.Fatal("Platform(discord) = nil")
	}
	if dcPlat.FacetSessionTTL != "30m" {
		t.Errorf("Platform(discord).FacetSessionTTL = %q, want 30m", dcPlat.FacetSessionTTL)
	}
	appPlat := cfg.Platform("app")
	if appPlat == nil || appPlat.App == nil {
		t.Fatal("Platform(app).App = nil")
	}
	if appPlat.App.CheckboxStorePath != "cb.db" {
		t.Errorf("App.CheckboxStorePath = %q, want cb.db", appPlat.App.CheckboxStorePath)
	}
	if appPlat.App.CheckboxReplayTTL != "48h" {
		t.Errorf("App.CheckboxReplayTTL = %q, want 48h", appPlat.App.CheckboxReplayTTL)
	}
	if DerefInt(appPlat.App.CheckboxReplayDocs) != 25 {
		t.Errorf("App.CheckboxReplayDocs = %v, want 25", appPlat.App.CheckboxReplayDocs)
	}
	if appPlat.App.CheckboxRetention != "600h" {
		t.Errorf("App.CheckboxRetention = %q, want 600h", appPlat.App.CheckboxRetention)
	}
	if DerefInt(appPlat.App.CheckboxMaxDocs) != 500 {
		t.Errorf("App.CheckboxMaxDocs = %v, want 500", appPlat.App.CheckboxMaxDocs)
	}
	if cfg.HTTP.GracefulShutdownTimeout != "10s" {
		t.Errorf("HTTP.GracefulShutdownTimeout = %q, want 10s", cfg.HTTP.GracefulShutdownTimeout)
	}
	if DerefInt(cfg.Memory.SearchLimit) != 50 {
		t.Errorf("Memory.SearchLimit = %d, want 50", DerefInt(cfg.Memory.SearchLimit))
	}
	if cfg.Tools.ExecDefaultTimeout != 60 {
		t.Errorf("Tools.ExecDefaultTimeout = %d, want 60", cfg.Tools.ExecDefaultTimeout)
	}
	if DerefInt(cfg.Tools.MaxSummaryChars) != 500000 {
		t.Errorf("Tools.MaxSummaryChars = %d, want 500000", cfg.Tools.MaxSummaryChars)
	}
	if got := DerefInt64(cfg.Tools.WebFetchMaxBytes); got != 2097152 {
		t.Errorf("Tools.WebFetchMaxBytes = %d, want 2097152", got)
	}
}

func TestNewConfigDefaults(t *testing.T) {
	// Proves that all newly-added config fields have the expected default values
	// when not explicitly set in the TOML file.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")

	toml := `
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[agents]]
id = "test"
`
	os.WriteFile(path, []byte(toml), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// MaxToolLoops and MaxOutputTokens are nil on agent when unset — defaults resolve at use time
	if cfg.Agents[0].Loop.MaxToolLoops != nil {
		t.Errorf("default Agent.Defaults.Loop.MaxToolLoops should be nil (use-time resolution), got %v", cfg.Agents[0].Loop.MaxToolLoops)
	}
	if cfg.Agents[0].Loop.MaxOutputTokens != nil {
		t.Errorf("default Agent.Defaults.Loop.MaxOutputTokens should be nil (use-time resolution), got %v", cfg.Agents[0].Loop.MaxOutputTokens)
	}
	// Platform defaults (message_queue_size, long_poll_timeout, etc.) are now
	// provider-driven via ApplyProviderDefaults, not hardcoded in Load().
	// They are tested in the provider packages.
	if cfg.HTTP.GracefulShutdownTimeout != "30s" {
		t.Errorf("default HTTP.GracefulShutdownTimeout = %q, want 30s", cfg.HTTP.GracefulShutdownTimeout)
	}
	if DerefInt(cfg.Memory.SearchLimit) != 20 {
		t.Errorf("default Memory.SearchLimit = %d, want 20", DerefInt(cfg.Memory.SearchLimit))
	}
	if cfg.Tools.ExecDefaultTimeout != 30 {
		t.Errorf("default Tools.ExecDefaultTimeout = %d, want 30", cfg.Tools.ExecDefaultTimeout)
	}
	if cfg.Tools.MaxSummaryChars != nil {
		t.Errorf("default Tools.MaxSummaryChars should be nil (code default at use time), got %v", cfg.Tools.MaxSummaryChars)
	}
	// The tag must match the fallback const (1 MiB, the limit hardcoded before #2770).
	if got := DerefInt64(cfg.Tools.WebFetchMaxBytes); got != DefaultWebFetchMaxBytes {
		t.Errorf("default Tools.WebFetchMaxBytes = %d, want %d", got, DefaultWebFetchMaxBytes)
	}
}

func TestBehaviorTurnLimitDefaultsZero(t *testing.T) {
	// Proves the #2281 turn-limit keys default to 0 (= unlimited) at both
	// levels: [behavior] via the default tag, [[agents]].behavior by staying
	// nil (unset = inherit = no limit). This is the default that keeps
	// today's unlimited behaviour.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte("[groups]\npowerful = \"anthropic/claude-haiku-4-5-20251001\"\n\n[[agents]]\nid = \"test\"\n"), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := DerefInt(cfg.Behavior.MaxConcurrentTurns); got != 0 {
		t.Errorf("default Behavior.MaxConcurrentTurns = %d, want 0", got)
	}
	if got := DerefInt(cfg.Behavior.MaxConcurrentTurnsAllAgents); got != 0 {
		t.Errorf("default Behavior.MaxConcurrentTurnsAllAgents = %d, want 0", got)
	}
	if cfg.Agents[0].Behavior.MaxConcurrentTurns != nil {
		t.Errorf("default Agents[0].Behavior.MaxConcurrentTurns should be nil (inherit), got %v", *cfg.Agents[0].Behavior.MaxConcurrentTurns)
	}
}

func TestApplyDefaultsReflect(t *testing.T) {
	// Verify that the reflect-based waterfall copies all config section fields.
	// Note: effort and thinking are now per-model in [models.<name>], not global sections.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte(`
[groups]
powerful = "anthropic/claude-opus-4-6"

[agent_loop]
max_output_tokens = 16384
max_tool_loops = 50
duplicate_messages = true

[nudge]
nudge_default_braindead_threshold = 20
nudge_default_braindead_prompt = "watch it"

[notify]
inject_agent_warnings = "all"

[system]
system_files = ["A.md", "B.md"]

[debug]
inject_agent_warnings = "all"

[sessions]

[[agents]]
id = "bare"

[[agents]]
id = "override"
`), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// Bare agent has nil fields — values resolve via Merge with defaults at use time.
	bare := cfg.Agents[0]
	if bare.Loop.MaxToolLoops != nil {
		t.Errorf("bare Defaults.Loop.MaxToolLoops should be nil, got %v", bare.Loop.MaxToolLoops)
	}

	// Verify top-level config was parsed correctly
	if DerefInt(cfg.AgentLoop.MaxToolLoops) != 50 {
		t.Errorf("AgentLoop.MaxToolLoops = %v, want 50", cfg.AgentLoop.MaxToolLoops)
	}
	if DerefInt(cfg.AgentLoop.MaxOutputTokens) != 16384 {
		t.Errorf("AgentLoop.MaxOutputTokens = %v, want 16384", cfg.AgentLoop.MaxOutputTokens)
	}
	if DerefInt(cfg.Nudge.NudgeDefaultBraindeadThreshold) != 20 {
		t.Errorf("Nudge.NudgeDefaultBraindeadThreshold = %v, want 20", cfg.Nudge.NudgeDefaultBraindeadThreshold)
	}
	if DerefStr(cfg.Nudge.NudgeDefaultBraindeadPrompt) != "watch it" {
		t.Errorf("Nudge.NudgeDefaultBraindeadPrompt = %v", cfg.Nudge.NudgeDefaultBraindeadPrompt)
	}
	if !DerefBool(cfg.AgentLoop.DuplicateMessages) {
		t.Error("AgentLoop.DuplicateMessages should be true")
	}
	if cfg.Notify.InjectAgentWarnings == nil || *cfg.Notify.InjectAgentWarnings != InjectionAll {
		t.Errorf("Notify.InjectAgentWarnings = %v, want %q", cfg.Notify.InjectAgentWarnings, InjectionAll)
	}
	if len(cfg.System.SystemFiles) != 2 || cfg.System.SystemFiles[0] != "A.md" {
		t.Errorf("System.SystemFiles = %v", cfg.System.SystemFiles)
	}

	// Merge resolves bare agent fields from defaults
	al := Merge(bare.Loop, cfg.AgentLoop)
	if DerefInt(al.MaxToolLoops) != 50 {
		t.Errorf("Merge resolved MaxToolLoops = %v, want 50", al.MaxToolLoops)
	}
}

func TestApplyDefaultsAppCheckboxFields(t *testing.T) {
	// Proves the [platforms.app] checkbox_* fields inherit down the platform
	// cascade (agent platform ← global platform ← provider defaults) exactly
	// like every sibling app setting (#1360). Both arms of every field: a
	// platform that sets a value keeps it, and one that sets nothing inherits
	// the default — including the string fields' empty-means-inherit branch.
	defReplayDocs, defMaxDocs := 5, 6
	defaults := PlatformConfig{App: &AppSpecific{
		CheckboxStorePath:  "default-checkboxes.db",
		CheckboxReplayTTL:  "90h",
		CheckboxReplayDocs: &defReplayDocs,
		CheckboxRetention:  "365h",
		CheckboxMaxDocs:    &defMaxDocs,
	}}
	setReplayDocs, setMaxDocs := 25, 500
	set := PlatformConfig{App: &AppSpecific{
		CheckboxStorePath:  "custom-checkboxes.db",
		CheckboxReplayTTL:  "48h",
		CheckboxReplayDocs: &setReplayDocs,
		CheckboxRetention:  "600h",
		CheckboxMaxDocs:    &setMaxDocs,
	}}
	set.ApplyDefaults(defaults)
	s := set.App
	if s.CheckboxStorePath != "custom-checkboxes.db" {
		t.Errorf("CheckboxStorePath = %q, want the set value custom-checkboxes.db", s.CheckboxStorePath)
	}
	if s.CheckboxReplayTTL != "48h" {
		t.Errorf("CheckboxReplayTTL = %q, want the set value 48h", s.CheckboxReplayTTL)
	}
	if DerefInt(s.CheckboxReplayDocs) != 25 {
		t.Errorf("CheckboxReplayDocs = %v, want the set value 25", s.CheckboxReplayDocs)
	}
	if s.CheckboxRetention != "600h" {
		t.Errorf("CheckboxRetention = %q, want the set value 600h", s.CheckboxRetention)
	}
	if DerefInt(s.CheckboxMaxDocs) != 500 {
		t.Errorf("CheckboxMaxDocs = %v, want the set value 500", s.CheckboxMaxDocs)
	}
	bare := PlatformConfig{App: &AppSpecific{}}
	bare.ApplyDefaults(defaults)
	b := bare.App
	if b.CheckboxStorePath != "default-checkboxes.db" {
		t.Errorf("CheckboxStorePath = %q, want inherited default-checkboxes.db", b.CheckboxStorePath)
	}
	if b.CheckboxReplayTTL != "90h" {
		t.Errorf("CheckboxReplayTTL = %q, want inherited 90h", b.CheckboxReplayTTL)
	}
	if DerefInt(b.CheckboxReplayDocs) != 5 {
		t.Errorf("CheckboxReplayDocs = %v, want inherited 5", b.CheckboxReplayDocs)
	}
	if b.CheckboxRetention != "365h" {
		t.Errorf("CheckboxRetention = %q, want inherited 365h", b.CheckboxRetention)
	}
	if DerefInt(b.CheckboxMaxDocs) != 6 {
		t.Errorf("CheckboxMaxDocs = %v, want inherited 6", b.CheckboxMaxDocs)
	}
}

func TestExampleConfigKeysValid(t *testing.T) {
	// Validates that foci.toml.example contains exactly the right config keys.
	// If you add a new config field, this test will fail until you either:
	//   - Add it to foci.toml.example (if users should know about it)
	//   - Add it to exampleSkipPrefixes below (if it's internal or a duplicate section)

	// Repo root, relative to internal/config. A missing file is a failure, not a
	// skip: a wrong path here once silently disabled this test for months (#2100).
	examplePath := filepath.Join("..", "..", "foci.toml.example")
	raw, err := os.ReadFile(examplePath)
	if err != nil {
		t.Fatalf("reading foci.toml.example: %v", err)
	}

	// Uncomment config lines to get the full key set.
	// Only uncomment lines that look like TOML key=value or section headers.
	tomlKeyValue := regexp.MustCompile(`^[a-z][a-z0-9_-]*\s*=`)
	tomlSection := regexp.MustCompile(`^\[+[a-z][a-z0-9_.-]*\]+\s*(#.*)?$`)
	var uncommented strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		stripped := ""
		if strings.HasPrefix(trimmed, "# ") {
			stripped = strings.TrimSpace(trimmed[2:])
		} else if strings.HasPrefix(trimmed, "#") && len(trimmed) > 1 {
			stripped = strings.TrimSpace(trimmed[1:])
		}
		if stripped != "" {
			if tomlKeyValue.MatchString(stripped) || tomlSection.MatchString(stripped) {
				uncommented.WriteString(stripped)
			} else {
				uncommented.WriteString(line)
			}
		} else {
			uncommented.WriteString(line)
		}
		uncommented.WriteString("\n")
	}

	// Parse the uncommented example — every key must decode into Config.
	var cfg Config
	meta, err := tomlParser.Decode(uncommented.String(), &cfg)
	if err != nil {
		t.Fatalf("foci.toml.example has invalid TOML after uncommenting: %v", err)
	}

	// Check 1: no unknown keys in the example. Same filter Load uses, so
	// [groups] string keys (group definitions) aren't reported as unknown.
	uncommentedBytes := []byte(uncommented.String())
	// Load refuses a spec-invalid file (#3363), so the example must pass too.
	if err := StrictTOMLError(uncommentedBytes); err != nil {
		t.Fatalf("foci.toml.example breaks the TOML spec after uncommenting: %v", err)
	}
	globalGroups, err := extractGroupNames(uncommentedBytes)
	if err != nil {
		t.Fatalf("extractGroupNames: %v", err)
	}
	agentGroups, err := extractAgentGroupNames(uncommentedBytes)
	if err != nil {
		t.Fatalf("extractAgentGroupNames: %v", err)
	}
	keys := UnknownKeys(meta, globalGroups, agentGroups)
	if len(keys) > 0 {
		t.Errorf("foci.toml.example contains keys that don't match any Config field:\n  %s\n"+
			"Fix the key names in the example or add the fields to config structs.",
			strings.Join(keys, "\n  "))
	}

	// Check 2: every Config struct field is defined, at its full dotted path,
	// in the decoded (uncommented) example. Matching the leaf name against the
	// raw text let any common word (enabled, model, timeout) in any section or
	// comment count as documentation (#2128). Array-of-tables paths carry no
	// index in the decoded keys, so [[agents]] id reads as agents.id.
	structKeys := collectTOMLKeys(reflect.TypeOf(Config{}), "")

	// Prefixes exempt from the check, each with its reason.
	exampleSkipPrefixes := map[string]string{
		// Legacy [[agent]] (singular) has the same fields as [[agents]];
		// the example documents only [[agents]].
		"agent.": "legacy alias of [[agents]]",
		// Accepted so an old config still loads, but no longer read: the
		// example must not teach it (#2974, priority replaced it).
		"tts.fallback": "retired [[tts]] key, warned about at load",
	}

	defined := map[string]bool{}
	for _, k := range meta.Keys() {
		defined[k.String()] = true
	}
	// A map or custom-unmarshaler key is a leaf in structKeys but may be
	// written as a table with sub-keys, so a defined descendant counts too.
	isDefined := func(key string) bool {
		if defined[key] {
			return true
		}
		for k := range defined {
			if strings.HasPrefix(k, key+".") {
				return true
			}
		}
		return false
	}

	// Some sections are mounted at several paths with the same fields: a
	// global section and its per-agent / per-platform overrides. A field
	// documented at any mount point of its section counts for all of them;
	// the full path under the mount must still match. Each group lists
	// prefixes that are interchangeable; rewrites chain
	// (agents.platforms.debug.x -> platforms.debug.x -> debug.x).
	mounts := [][]string{
		{"agent_loop.", "agents.loop."},
		{"platforms.", "agents.platforms."},
		{"notify.", "platforms.notify."},
		{"debug.", "platforms.debug."},
		{"display.", "platforms.display."},
		// Per-agent backend_config overrides the [cc_backend] and
		// [opencode_backend] defaults key by key.
		{"cc_backend.", "agents.backend_config."},
		{"opencode_backend.", "agents.backend_config."},
	}
	for _, sec := range []string{"notify", "display", "nudge", "voice", "behavior",
		"system", "sessions", "tools", "debug", "environment", "browser", "keepalive",
		"background", "reflection", "scheduler", "maintenance", "groups",
		"permissions", "memory", "jit_memory", "voice_call"} {
		mounts = append(mounts, []string{sec + ".", "agents." + sec + "."})
	}
	documented := func(key string) bool {
		seen := map[string]bool{key: true}
		queue := []string{key}
		for len(queue) > 0 {
			k := queue[0]
			queue = queue[1:]
			if isDefined(k) {
				return true
			}
			for _, group := range mounts {
				for _, from := range group {
					if !strings.HasPrefix(k, from) {
						continue
					}
					for _, to := range group {
						alt := to + strings.TrimPrefix(k, from)
						if !seen[alt] {
							seen[alt] = true
							queue = append(queue, alt)
						}
					}
				}
			}
		}
		return false
	}

	var missing []string
	for _, key := range structKeys {
		skip := false
		for prefix := range exampleSkipPrefixes {
			if strings.HasPrefix(key, prefix) {
				skip = true
				break
			}
		}
		if skip {
			continue
		}
		if !documented(key) {
			missing = append(missing, key)
		}
	}

	if len(missing) > 0 {
		sort.Strings(missing)
		t.Errorf("Config fields missing from foci.toml.example:\n  %s\n"+
			"Add them to the example file (commented out is fine), or add to exampleSkipPrefixes with a reason.",
			strings.Join(missing, "\n  "))
	}
}

func TestMemorySourcesInheritance(t *testing.T) {
	// Proves that global memory sources are prepended to each agent's source list,
	// with the agent's own source appended last, and that explicit per-agent sources
	// replace the default agent source while still including global ones.
	t.Run("global sources prepended to agent default", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "foci.toml")
		toml := `
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[memory.sources]]
name = "shared"
dir = "/shared/memory"
weight = 0.5

[[agents]]
id = "clutch"
workspace = "/ws/clutch"
`
		os.WriteFile(path, []byte(toml), 0644)

		cfg, err := Load(path, nil)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}

		sources := cfg.Agents[0].Memory.Sources
		if len(sources) != 2 {
			t.Fatalf("sources len = %d, want 2", len(sources))
		}
		if sources[0].Name != "shared" || sources[0].Dir != "/shared/memory" || sources[0].Weight != 0.5 {
			t.Errorf("sources[0] = %+v, want shared source", sources[0])
		}
		if sources[1].Name != "clutch" || sources[1].Weight != 1.0 {
			t.Errorf("sources[1] = %+v, want agent default source", sources[1])
		}
	})

	t.Run("global sources prepended to agent explicit", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "foci.toml")
		toml := `
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[memory.sources]]
name = "shared"
dir = "/shared/memory"
weight = 0.5

[[agents]]
id = "clutch"

[[agents.memory.sources]]
name = "custom"
dir = "/custom/memory"
weight = 0.8
`
		os.WriteFile(path, []byte(toml), 0644)

		cfg, err := Load(path, nil)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}

		sources := cfg.Agents[0].Memory.Sources
		if len(sources) != 2 {
			t.Fatalf("sources len = %d, want 2", len(sources))
		}
		if sources[0].Name != "shared" {
			t.Errorf("sources[0].Name = %q, want shared", sources[0].Name)
		}
		if sources[1].Name != "custom" || sources[1].Weight != 0.8 {
			t.Errorf("sources[1] = %+v, want custom source", sources[1])
		}
	})

	t.Run("no global sources only agent default", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "foci.toml")
		toml := `
[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[agents]]
id = "clutch"
workspace = "/ws/clutch"
`
		os.WriteFile(path, []byte(toml), 0644)

		cfg, err := Load(path, nil)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}

		sources := cfg.Agents[0].Memory.Sources
		if len(sources) != 1 {
			t.Fatalf("sources len = %d, want 1", len(sources))
		}
		if sources[0].Name != "clutch" {
			t.Errorf("sources[0].Name = %q, want clutch", sources[0].Name)
		}
	})
}

func TestDataDirDefault(t *testing.T) {
	// Proves that when data_dir is not set, it defaults to ~/data (relative to the
	// user's home directory).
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

	home, _ := os.UserHomeDir()
	want := filepath.Join(home, "data")
	if cfg.DataDir != want {
		t.Errorf("DataDir = %q, want %q", cfg.DataDir, want)
	}
}

func TestDataDirExplicitNotOverridden(t *testing.T) {
	// Proves that an explicitly-configured data_dir is preserved and not replaced
	// by the default home-relative path during Load.
	dir := t.TempDir()
	path := filepath.Join(dir, "foci.toml")
	os.WriteFile(path, []byte(`
data_dir = "/opt/foci/data"

[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[agents]]
id = "test"
`), 0644)

	cfg, err := Load(path, nil)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.DataDir != "/opt/foci/data" {
		t.Errorf("DataDir = %q, want /opt/foci/data", cfg.DataDir)
	}
}
