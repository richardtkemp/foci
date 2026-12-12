package config

import (
	"os"
	"path/filepath"
	"testing"
)

// loadBatchModelConfig loads body (with one agent of backend, whose
// backend_config is agentBC) from a temp file.
func loadBatchModelConfig(t *testing.T, body, backend, agentBC string) (*Config, AgentConfig) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "foci.toml")
	full := body + "\n[[agents]]\nid = \"test\"\nbackend = \"" + backend + "\"\n"
	if agentBC != "" {
		full += "[agents.backend_config]\n" + agentBC + "\n"
	}
	if err := os.WriteFile(path, []byte(full), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path, []string{"claude-code", "opencode", "codex"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg, cfg.Agents[0]
}

// TestResolveBatchModels proves the batch_model keys of #3440 are read as
// the file has them: an absent key is unset (foci's fast model then
// answers), an explicit value, "" included, is set as written, and the
// snapshot carries them. Fail-arm: before #3440 an absent [cc_backend]
// batch_model loaded as "haiku", which reads as set.
func TestResolveBatchModels(t *testing.T) {
	cases := []struct {
		name, body, agentBC string
		want                ResolvedBatchModels
	}{
		{"all absent", "", "", ResolvedBatchModels{}},
		{"cc explicit", "[cc_backend]\nbatch_model = \"sonnet\"\n", "", ResolvedBatchModels{CCBackend: BatchModelKey{Model: "sonnet", Set: true}}},
		{"cc explicit empty", "[cc_backend]\nbatch_model = \"\"\n", "", ResolvedBatchModels{CCBackend: BatchModelKey{Set: true}}},
		{"opencode explicit", "[opencode_backend]\nbatch_model = \"zai/glm-4.6\"\n", "", ResolvedBatchModels{OpencodeBackend: BatchModelKey{Model: "zai/glm-4.6", Set: true}}},
		{"opencode explicit empty", "[opencode_backend]\nbatch_model = \"\"\n", "", ResolvedBatchModels{OpencodeBackend: BatchModelKey{Set: true}}},
		{"per-agent", "", "batch_model = \"opus\"", ResolvedBatchModels{Agent: BatchModelKey{Model: "opus", Set: true}}},
		{"per-agent empty", "", "batch_model = \"\"", ResolvedBatchModels{Agent: BatchModelKey{Set: true}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, acfg := loadBatchModelConfig(t, c.body, "claude-code", c.agentBC)
			if got := Resolve(cfg, acfg).BatchModel; got != c.want {
				t.Errorf("Resolve().BatchModel = %+v, want %+v", got, c.want)
			}
		})
	}
}

// TestLoad_CCBatchModelNoLoadDefault proves Load no longer writes haiku
// into an absent [cc_backend] batch_model (#3440), and keeps an explicit
// value as written.
func TestLoad_CCBatchModelNoLoadDefault(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"absent", "", ""},
		{"explicit model", "[cc_backend]\nbatch_model = \"sonnet\"\n", "sonnet"},
		{"explicit empty", "[cc_backend]\nbatch_model = \"\"\n", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, _ := loadBatchModelConfig(t, c.body, "claude-code", "")
			if cfg.CCBackend.BatchModel != c.want {
				t.Errorf("cc_backend batch_model = %q, want %q", cfg.CCBackend.BatchModel, c.want)
			}
		})
	}
}
