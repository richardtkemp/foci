package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #3363: foci decodes with BurntSushi/toml, which accepts a table defined by
// dotted keys and then declared again with a [header]. The TOML spec forbids
// that, and both live configs carried it (agent voice.tts_rate = 1.3, then
// [agents.voice]). foci must refuse such a file and its editors must never
// write one.

// dottedThenHeader is the work Mac's 4 Dec shape: a dotted key defines the
// agent's voice table, then a header declares it again (line 6).
const dottedThenHeader = `data_dir = "/tmp"

[[agents]]
id = "a"
voice.tts_rate = 1.3
[agents.voice]
tts = "neural2"
`

// emptyHeaderAfterDotted is the NUC's 4 Dec shape: the same, with an empty
// header left behind (line 6).
const emptyHeaderAfterDotted = `data_dir = "/tmp"

[[agents]]
id = "a"
voice.tts_rate = 1.3
[agents.voice]
`

func TestStrictTOMLError_Shapes(t *testing.T) {
	bad := map[string]string{
		"dotted then header":           dottedThenHeader,
		"dotted then empty header":     emptyHeaderAfterDotted,
		"top-level dotted then header": "voice.tts_rate = 1.3\n[voice]\ntts = \"x\"\n",
		"header then dotted under it":  "[a]\nb.c = 1\n[a.b]\nd = 2\n",
		"table twice":                  "[a]\nx = 1\n[a]\ny = 2\n",
		"key twice":                    "x = 1\nx = 2\n",
	}
	for name, src := range bad {
		if err := StrictTOMLError([]byte(src)); err == nil {
			t.Errorf("%s: StrictTOMLError = nil, want a spec error", name)
		}
	}
	good := map[string]string{
		"implicit super-table later":       "[a.b]\nc = 1\n[a]\nd = 2\n",
		"sub-table of a dotted-key table":  "[[agents]]\nid = \"a\"\nvoice.r = 1\n[agents.voice.sub]\nk = 1\n",
		"same sub-table in two agents":     "[[agents]]\nid = \"a\"\n[agents.voice]\nr = 1\n[[agents]]\nid = \"b\"\n[agents.voice]\nr = 2\n",
		"TOML 1.1 multi-line inline table": "a = {\n  x = 1,\n}\n",
	}
	for name, src := range good {
		if err := StrictTOMLError([]byte(src)); err != nil {
			t.Errorf("%s: StrictTOMLError = %v, want nil", name, err)
		}
	}
}

// Requirement 1: startup, config check, hot reload and the editor's
// whole-file check all run decodeConfig; it must refuse the file and name
// the line.
func TestLoad_RefusesSpecInvalidTOML(t *testing.T) {
	for name, src := range map[string]string{"mac": dottedThenHeader, "nuc": emptyHeaderAfterDotted} {
		path := filepath.Join(t.TempDir(), "foci.toml")
		if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := Load(path, nil)
		if err == nil {
			t.Errorf("%s: Load accepted a spec-invalid file", name)
			continue
		}
		if !strings.Contains(err.Error(), "line 6") {
			t.Errorf("%s: Load error %q does not name line 6", name, err)
		}
		if err := CheckFileContent(src, path, nil); err == nil {
			t.Errorf("%s: CheckFileContent accepted a spec-invalid file", name)
		}
	}
}

func TestExtractGroupNames_ReturnsDecodeError(t *testing.T) {
	if _, err := extractGroupNames([]byte("[groups\n")); err == nil {
		t.Error("extractGroupNames swallowed a decode error")
	}
	if _, err := extractAgentGroupNames([]byte("[[agents]\n")); err == nil {
		t.Error("extractAgentGroupNames swallowed a decode error")
	}
}

// inlineVoice is a valid file whose agent defines its voice table with a
// dotted key: the shape that the editors turned into dottedThenHeader.
const inlineVoice = `data_dir = "/tmp"

[groups]
powerful = "anthropic/claude-haiku-4-5-20251001"

[[agents]]
id = "a"
voice.tts_rate = 1.3
`

// Requirement 2 (the producer): setting a second voice key on that agent
// through SetInFile wrote a new [agents.voice] header.
func TestPlanSetInFile_DottedTableStaysInline(t *testing.T) {
	next, _, err := PlanSetInFile(inlineVoice, SetTarget{Section: "agents", AgentID: "a", Key: "voice.tts"}, `"neural2"`)
	if err != nil {
		t.Fatal(err)
	}
	if err := StrictTOMLError([]byte(next)); err != nil {
		t.Fatalf("PlanSetInFile wrote a spec-invalid file: %v\n%s", err, next)
	}
	cfg, err := LoadContent([]byte(next), "foci.toml", nil)
	if err != nil {
		t.Fatalf("LoadContent: %v\n%s", err, next)
	}
	v := cfg.Agents[0].Voice
	if v.TTS == nil || *v.TTS != "neural2" || v.TTSRate == nil || *v.TTSRate != 1.3 {
		t.Errorf("voice after edit = %+v, want tts neural2 and tts_rate 1.3\n%s", v, next)
	}
}

// The same edit through the path editor (foci config set agents[a].voice.tts).
func TestPlanSetPath_DottedTableStaysInline(t *testing.T) {
	p, err := ParseKeyPath("agents[a].voice.tts")
	if err != nil {
		t.Fatal(err)
	}
	next, err := PlanSetPath(inlineVoice, p, `"neural2"`)
	if err != nil {
		t.Fatal(err)
	}
	if err := StrictTOMLError([]byte(next)); err != nil {
		t.Fatalf("PlanSetPath wrote a spec-invalid file: %v\n%s", err, next)
	}
}

// A sub-table below a dotted-key table may still take a header.
func TestPlanSetInFile_SubTableOfDottedTableGetsHeader(t *testing.T) {
	next, _, err := PlanSetInFile(inlineVoice, SetTarget{Section: "agents", AgentID: "a", Key: "voice.sub.k"}, "1")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(next, "[agents.voice.sub]") {
		t.Errorf("want a [agents.voice.sub] header:\n%s", next)
	}
	if err := StrictTOMLError([]byte(next)); err != nil {
		t.Errorf("spec-invalid: %v\n%s", err, next)
	}
}

// Requirement 2 (the backstop): the one write primitive refuses to turn a
// valid file into a spec-invalid one, but leaves a broken file writable so
// it can be repaired.
func TestWriteConfigFile_StrictGuard(t *testing.T) {
	dir := t.TempDir()

	valid := filepath.Join(dir, "valid.toml")
	if err := os.WriteFile(valid, []byte(inlineVoice), 0o600); err != nil {
		t.Fatal(err)
	}
	err := WriteConfigFile(valid, dottedThenHeader, 0o600)
	if err == nil || !strings.Contains(err.Error(), "TOML spec") {
		t.Errorf("WriteConfigFile over a valid file = %v, want a TOML spec refusal", err)
	}
	if got, _ := os.ReadFile(valid); string(got) != inlineVoice {
		t.Errorf("refused write still changed the file:\n%s", got)
	}

	broken := filepath.Join(dir, "broken.toml")
	if err := os.WriteFile(broken, []byte(emptyHeaderAfterDotted), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := WriteConfigFile(broken, dottedThenHeader, 0o600); err != nil {
		t.Errorf("a broken file must stay writable: %v", err)
	}
	if err := WriteConfigFile(broken, inlineVoice, 0o600); err != nil {
		t.Errorf("repair write refused: %v", err)
	}

	fresh := filepath.Join(dir, "fresh.toml")
	if err := WriteConfigFile(fresh, dottedThenHeader, 0o600); err == nil {
		t.Error("WriteConfigFile created a new spec-invalid file")
	}
}

// Requirement 2 (round trip): a spread of editor writes on spec-valid files
// with mixed layouts all stay spec-valid.
func TestEditorWrites_StaySpecValid(t *testing.T) {
	base := `data_dir = "/tmp"

[voice]
tts_rate = 1.3

[[agents]]
id = "a"
voice.tts_rate = 1.2
groups.calls.x = "y"

[agents.loop]
max_tool_loops = 10

[[agents]]
id = "b"
`
	type edit struct {
		name string
		run  func(string) (string, error)
	}
	set := func(agent, key, value string) func(string) (string, error) {
		return func(c string) (string, error) {
			sec := "agents"
			if agent == "" {
				sec, key, _ = strings.Cut(key, ".")
			}
			next, _, err := PlanSetInFile(c, SetTarget{Section: sec, AgentID: agent, Key: key}, value)
			return next, err
		}
	}
	unset := func(agent, key string) func(string) (string, error) {
		return func(c string) (string, error) {
			next, _, err := PlanUnsetInFile(c, SetTarget{Section: "agents", AgentID: agent, Key: key})
			return next, err
		}
	}
	path := func(ps, value string) func(string) (string, error) {
		return func(c string) (string, error) {
			p, err := ParseKeyPath(ps)
			if err != nil {
				return "", err
			}
			if value == "" {
				return PlanUnsetPath(c, p)
			}
			return PlanSetPath(c, p, value)
		}
	}
	edits := []edit{
		{"set new voice leaf beside dotted", set("a", "voice.tts", `"neural2"`)},
		{"set existing dotted leaf", set("a", "voice.tts_rate", "1.4")},
		{"set new groups.calls leaf beside dotted", set("a", "groups.calls.z", `"w"`)},
		{"set new leaf in existing sub-table", set("a", "loop.max_turns", "3")},
		{"set new sub-table on other agent", set("b", "voice.tts", `"x"`)},
		{"set second leaf on other agent's new sub-table", set("b", "voice.tts_rate", "1.1")},
		{"set global section key", set("", "voice.tts", `"x"`)},
		{"set new global section", set("", "notify.enabled", "true")},
		{"unset dotted leaf", unset("a", "voice.tts_rate")},
		{"path set voice leaf beside dotted", path("agents[a].voice.tts", `"neural2"`)},
		{"path set new global key", path("voice.tts", `"x"`)},
		{"path unset sub-table leaf", path("agents[a].loop.max_tool_loops", "")},
	}
	content := base
	for _, e := range edits {
		next, err := e.run(content)
		if err != nil {
			t.Errorf("%s: %v", e.name, err)
			continue
		}
		if err := StrictTOMLError([]byte(next)); err != nil {
			t.Errorf("%s: wrote a spec-invalid file: %v\n%s", e.name, err, next)
			continue
		}
		content = next
	}
}
