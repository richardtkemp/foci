package shell

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foci/internal/secrets"
	"foci/internal/tools"
)

// An agent reads the file that a long output overflows to, so it is redacted
// as the inline output is (#3584), whichever stream it came from and however
// the command ran.
func TestSpillFilesAreRedacted(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "secrets.toml")
	if err := os.WriteFile(path, []byte("[a]\nkey = \"file-Secret-1\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := secrets.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	store.HidePassword("vault-Secret-2")
	const line = "file-Secret-1 and vault-Secret-2"
	for name, c := range map[string]struct {
		background int
		mode       string
		command    string
	}{
		"combined":          {0, "", "yes '" + line + "' | head -n 200"},
		"stdout":            {0, "separated", "yes '" + line + "' | head -n 200"},
		"stderr":            {0, "separated", "yes '" + line + "' | head -n 200 >&2"},
		"can go background": {60, "", "yes '" + line + "' | head -n 200"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			notifier := tools.NewAsyncNotifier(func(_, _, _, _ string, _ *tools.AgentOrigin) {})
			tool := NewExecTool(store, func() int { return c.background }, notifier, "", nil, func() int64 { return 100 }, dir, nil, 0)
			params, _ := json.Marshal(map[string]any{"command": c.command, "output_mode": c.mode})
			res, err := tool.Execute(context.Background(), params)
			if err != nil {
				t.Fatal(err)
			}
			b, err := os.ReadFile(res.ResultFile)
			if err != nil {
				t.Fatal(err)
			}
			if want := strings.Repeat("[REDACTED] and [REDACTED]\n", 200); string(b) != want {
				t.Errorf("the file is %.80q…, %d bytes, want %d", b, len(b), len(want))
			}
			// Not even the start of a value that the preview cuts in two.
			if !strings.Contains(res.Text, "[REDACTED]") || strings.Contains(res.Text, "Secret") {
				t.Errorf("text = %q", res.Text)
			}
		})
	}
}
