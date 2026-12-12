package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// loadBody writes body as a foci.toml and loads it.
func loadBody(t *testing.T, body string) error {
	t.Helper()
	path := filepath.Join(t.TempDir(), "foci.toml")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := Load(path, nil)
	return err
}

// TestValidate_GroupModelsResolve proves #3439 requirement 5: a model group
// may name a raw developer/model_id (no [models] entry needed, e.g. the
// NUC's "openrouter/~openai/gpt-luna-latest") or a [models.*] key; only a
// bare name with no slash that is not a [models.*] key is refused. A model
// group (not only powerful) that names such an undefined model, and a groups.calls
// entry that names an undefined group, are refused at load — which is the
// check config set runs on the candidate file — while a group naming a
// [models.*] entry defined in the same file, and a per-agent call naming
// the agent's own group, are accepted.
func TestValidate_GroupModelsResolve(t *testing.T) {
	const head = `
[groups]
powerful = "anthropic/claude-opus-4-6"
`
	const agents = `
[[agents]]
id = "a"
`
	for _, c := range []struct {
		name, body, wantErr string
	}{
		{"fast names a raw developer/model_id", head + "fast = \"openrouter/~openai/gpt-luna-latest\"\n" + agents, ""},
		{"custom group names a raw developer/model_id", head + "myteam = \"anthropic/claude-haiku-4-5\"\n" + agents, ""},
		{"fast names an undefined model", head + "fast = \"qwen4\"\n" + agents, `[groups] fast = "qwen4"`},
		{"custom group names an undefined model", head + "myteam = \"nope\"\n" + agents, `[groups] myteam = "nope"`},
		{"fast names a model defined in the same file", head + "fast = \"qwen4\"\n[models.qwen4]\nmodel = \"local/qwen4\"\nendpoint = \"local\"\n[endpoints.local]\nformat = \"openai\"\nurl = \"http://localhost:1/v1\"\n" + agents, ""},
		{"call names an undefined group", head + "[groups.calls]\nchat = \"nogroup\"\n" + agents, `[groups.calls] chat = "nogroup": no such model group`},
		{"call names a built-in group", head + "[groups.calls]\nchat = \"fast\"\n" + agents, ""},
		{"agent call names an undefined group", head + agents + "[agents.groups.calls]\nchat = \"nogroup\"\n", `agent "a" groups.calls] chat = "nogroup"`},
		{"agent call names the agent's own group", head + agents + "[agents.groups]\nmine = \"anthropic/claude-haiku-4-5\"\n[agents.groups.calls]\nchat = \"mine\"\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := loadBody(t, c.body)
			if c.wantErr == "" {
				if err != nil {
					t.Fatalf("Load: %v, want accepted", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("Load err = %v, want one containing %q", err, c.wantErr)
			}
		})
	}
}
