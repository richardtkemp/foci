package app

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"foci/internal/fap"
	flog "foci/internal/log"
)

// captureConfigEditLog collects the log lines written while the test runs.
func captureConfigEditLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	flog.SetOutput(&buf)
	flog.SetLevel(flog.INFO)
	t.Cleanup(func() { flog.SetOutput(os.Stderr); flog.SetLevel(flog.INFO) })
	return &buf
}

// refusalLine returns the one "refused" line in buf and empties it.
func refusalLine(t *testing.T, buf *bytes.Buffer) string {
	t.Helper()
	defer buf.Reset()
	var found []string
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.Contains(line, " refused") {
			found = append(found, line)
		}
	}
	if len(found) != 1 {
		t.Fatalf("got %d refusal lines, want 1:\n%s", len(found), buf.String())
	}
	return found[0]
}

// TestConfigEdit_RefusalIsLogged proves a refused put and a refused unset each
// leave one log line with section, key, scope and reason (#3477). Only a
// success used to be logged, so a failed edit left no server trace.
func TestConfigEdit_RefusalIsLogged(t *testing.T) {
	h, _ := newConfigEditHub(t)
	c := fakeClient()
	buf := captureConfigEditLog(t)

	h.handleConfigPut(c, fap.ConfigPut{Scope: "ghost", Section: "agent", Key: "loop.max_tool_loops", Value: "7"})
	line := refusalLine(t, buf)
	for _, want := range []string{"config set", "agent.loop.max_tool_loops", `scope "ghost"`, `unknown agent "ghost"`} {
		if !strings.Contains(line, want) {
			t.Errorf("put refusal line lacks %q: %s", want, line)
		}
	}

	h.handleConfigUnset(c, fap.ConfigUnset{Section: "notify", Key: "nope"})
	line = refusalLine(t, buf)
	for _, want := range []string{"config unset", "notify.nope", `scope ""`, "unknown config field notify.nope"} {
		if !strings.Contains(line, want) {
			t.Errorf("unset refusal line lacks %q: %s", want, line)
		}
	}
}

// TestConfigEdit_RefusalLogOmitsValue proves the log line never holds the
// submitted value, for each way a refusal text quotes it: a type error, the
// whole-file load check, a sub-field of an entry, and one item of a list. The
// client still gets the full text: it is the one that sent the value.
func TestConfigEdit_RefusalLogOmitsValue(t *testing.T) {
	const secret = "sk-TOP\"secret\\0451"
	for name, put := range map[string]fap.ConfigPut{
		"type error":       {Section: "notify", Key: "startup_notify", Value: secret},
		"whole-file check": {Section: "logging", Key: "level", Value: secret},
		"entry sub-field":  {Section: "endpoints", Key: "x", Value: `{"url":"http://h","format":"sk-TOP\"secret\\0451"}`},
		"object list":      {Section: "tts", Value: `[{"id":"a","format":"google","response_format":"sk-TOP\"secret\\0451"}]`},
		"broken JSON":      {Section: "models", Key: "x", Value: secret},
	} {
		t.Run(name, func(t *testing.T) {
			h, c, _ := newMapObjectHub(t, loadableConfigTOML)
			buf := captureConfigEditLog(t)
			h.handleConfigPut(c, put)
			t.Logf("client got: %v", lastConfigSchema(t, c)["error"])
			line := refusalLine(t, buf)
			t.Logf("logged: %s", line)
			for _, part := range []string{"sk-TOP", "secret", "0451"} {
				if strings.Contains(line, part) {
					t.Errorf("log line holds %q of the value: %s", part, line)
				}
			}
		})
	}
}

// TestLogSafeReason covers the shapes a value takes inside a refusal text.
func TestLogSafeReason(t *testing.T) {
	for _, tc := range []struct{ name, reason, value, want string }{
		{"own names stay", `unknown agent "ghost"`, "7", `unknown agent "ghost"`},
		{"quoted value", `invalid integer: "hunter2"`, "hunter2", `invalid integer: "…"`},
		{"changed form of the value", `level = "HUNTER2": bad`, "hunter2", `level = "…": bad`},
		{"escaped quote inside", `bad: "a\"b" end`, `a"b`, `bad: "…" end`},
		{"bare number", `threshold = 900: must be 1 to 100`, "900", `threshold = …: must be 1 to 100`},
		{"bare value in JSON", `port 4242 is taken`, `{"a":{"port":4242}}`, `port … is taken`},
		{"bare value in a list", `[x s3cret] is bad`, `["s3cret"]`, `[x …] is bad`},
		{"part of a longer word stays", `must be one of: off, preview`, "of", `must be one …: off, preview`},
		{"empty value", `is required`, "", `is required`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := logSafeReason(tc.reason, tc.value, "ghost", "agent", "k"); got != tc.want {
				t.Errorf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}
