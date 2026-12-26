package tools

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/fap"
	"foci/internal/secrets"
)

const pngBytes = "\x89PNG\r\n\x1a\nPRIVATE-PIXELS"

// imageInvoker is a connection that can take an image. It records what it got.
type imageInvoker struct {
	routingInvoker
	result  *fap.ToolResult // nil = completed {"ok":true}
	sendErr error

	variable, sent, mime string
	sends                int
}

func (s *imageInvoker) SendKlwpImage(_ context.Context, variable string, r io.Reader, mimeType string) (fap.ToolResult, error) {
	s.sends++
	if s.sendErr != nil {
		return fap.ToolResult{}, s.sendErr
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return fap.ToolResult{}, err
	}
	s.variable, s.sent, s.mime = variable, string(b), mimeType
	if s.result != nil {
		return *s.result, nil
	}
	return fap.ToolResult{Status: fap.ToolStatusCompleted, Output: json.RawMessage(`{"ok":true}`)}, nil
}

func writeTestFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func klwpParams(variable, file string) string {
	return mustJSON(map[string]any{"action": "klwp_image", "args": []string{variable}, "file": file})
}

// TestKlwpImage_SendsTheWholeFile (#3547): the connection gets the image, its
// type and the variable, and the agent gets the phone's answer.
func TestKlwpImage_SendsTheWholeFile(t *testing.T) {
	inv := &imageInvoker{}
	// The name says nothing about the type: the content decides.
	got := execClient(t, inv, klwpParams("daypage", writeTestFile(t, t.TempDir(), "day.dat", pngBytes)))
	if got != `{"ok":true}` {
		t.Fatalf("result %q, want the phone's output", got)
	}
	if inv.variable != "daypage" || inv.sent != pngBytes || inv.mime != "image/png" {
		t.Errorf("sent %q as %q for %q, want the whole file as image/png for daypage", inv.sent, inv.mime, inv.variable)
	}
}

// TestKlwpImage_ErrorsNameTheirCause: every failure is an error and says why.
func TestKlwpImage_ErrorsNameTheirCause(t *testing.T) {
	file := writeTestFile(t, t.TempDir(), "day.png", pngBytes)
	phoneSays := func(e string) *imageInvoker {
		return &imageInvoker{result: &fap.ToolResult{Status: fap.ToolStatusError, Error: e}}
	}
	cases := []struct {
		name string
		inv  AppInvoker
		want string
	}{
		{"no phone", &imageInvoker{sendErr: ErrNoAppDevice}, "no Android device connected"},
		{"desktop only", &imageInvoker{sendErr: ErrNoCapableDevice}, "no connected device can run foci_client"},
		{"app before the client tool", &imageInvoker{sendErr: ErrNoCapableDevice, routingInvoker: routingInvoker{canRun: map[string]bool{"android": true}}}, "update the foci app"},
		{"app before this action", phoneSays("unknown action: klwp_image (expected one of set_alarm)"), "update the foci app"},
		{"switched off", phoneSays("klwp_image is switched off in the foci app on this phone"), "switched off"},
		{"push failed", &imageInvoker{sendErr: errors.New("the push to the phone failed")}, "klwp_image: the push to the phone failed"},
		{"replaced", &imageInvoker{sendErr: ErrKlwpImageReplaced}, "a newer image"},
		{"connection without images", &routingInvoker{}, "cannot carry a file"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := execClient(t, c.inv, klwpParams("daypage", file))
			if !strings.HasPrefix(got, "Error:") || !strings.Contains(got, c.want) {
				t.Errorf("got %q, want an Error with %q", got, c.want)
			}
		})
	}
}

// TestKlwpImage_WaitingIsNeitherSuccessNorError: an image the phone did not
// answer for in time is reported as waiting, with its limit.
func TestKlwpImage_WaitingIsNeitherSuccessNorError(t *testing.T) {
	until := time.Date(2026, 12, 27, 7, 0, 0, 0, time.UTC)
	inv := &imageInvoker{sendErr: &KlwpImageWaiting{Until: until}}
	got := execClient(t, inv, klwpParams("daypage", writeTestFile(t, t.TempDir(), "day.png", pngBytes)))
	var out struct {
		Fetched, Waiting *bool
		Until, Note      string
	}
	if err := json.Unmarshal([]byte(got), &out); err != nil {
		t.Fatalf("result %q: %v", got, err)
	}
	if out.Fetched == nil || *out.Fetched || out.Waiting == nil || !*out.Waiting || out.Until != "2026-12-27T07:00:00Z" {
		t.Errorf("result %s, want fetched false, waiting true and the limit", got)
	}
	if !strings.Contains(out.Note, "switched off") {
		t.Errorf("the note does not say the phone may still refuse it: %s", out.Note)
	}
}

// TestKlwpImage_RefusesBeforeAnythingIsSent: a bad variable, or a file that is
// missing, not an image, or outside the agent's file areas, never reaches
// the connection.
func TestKlwpImage_RefusesBeforeAnythingIsSent(t *testing.T) {
	f := newScopeFixture(t)
	image := writeTestFile(t, f.ws, "day.png", pngBytes)
	outside := writeTestFile(t, f.outside, "day.png", pngBytes)
	link := filepath.Join(f.ws, "link.png")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ name, variable, file, want string }{
		{"no variable", "", image, "variable: empty"},
		{"variable with a formula in it", "x)$$br(a, b", image, "not a Kustom variable name"},
		{"variable with a space", "day page", image, "not a Kustom variable name"},
		{"no file", "daypage", "", "file: empty"},
		{"missing file", "daypage", filepath.Join(f.ws, "gone.png"), "no such file"},
		{"directory", "daypage", f.ws, "not a regular file"},
		{"not an image, whatever its name", "daypage", writeTestFile(t, f.ws, "fake.png", "<svg/>"), "not an image"},
		{"empty file", "daypage", writeTestFile(t, f.ws, "empty.png", ""), "not an image"},
		{"outside the areas", "daypage", outside, FileAllowedPathsKey},
		{"symlink to outside", "daypage", link, FileAllowedPathsKey},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inv := &imageInvoker{}
			tool := NewClientTool(func() (AppInvoker, bool) { return inv, true }, f.opts...)
			_, err := tool.Execute(context.Background(), json.RawMessage(klwpParams(c.variable, c.file)))
			if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "Nothing was sent") {
				t.Errorf("err = %v, want %q and that nothing was sent", err, c.want)
			}
			if inv.sends != 0 || len(inv.calls) != 0 {
				t.Errorf("sent %d, invoked %v for a refused call", inv.sends, inv.calls)
			}
		})
	}
	// The other arm: the same scope accepts the workspace image.
	inv := &imageInvoker{}
	tool := NewClientTool(func() (AppInvoker, bool) { return inv, true }, f.opts...)
	if _, err := tool.Execute(context.Background(), json.RawMessage(klwpParams("daypage", image))); err != nil {
		t.Fatalf("workspace image refused: %v", err)
	}
}

// TestKlwpImage_IsolatedSpawnConfinedToItsDir: a raw spawn's client tool reads
// only its own directory, as its read tool does.
func TestKlwpImage_IsolatedSpawnConfinedToItsDir(t *testing.T) {
	inv := &imageInvoker{}
	reg := NewRegistry()
	reg.Register(NewClientTool(func() (AppInvoker, bool) { return inv, true }))
	store, _ := secrets.Load("/nonexistent")
	base := t.TempDir()
	_, isolated := spawnIsolatedToolSet(reg, spawnRawBlacklist, store, base, 0o640)
	run := func(file string) error {
		_, err := isolated["client"].Execute(context.Background(), json.RawMessage(klwpParams("daypage", file)))
		return err
	}
	if err := run(writeTestFile(t, t.TempDir(), "day.png", pngBytes)); err == nil || inv.sends != 0 {
		t.Errorf("file outside the spawn's directory: err %v, sent %d", err, inv.sends)
	}
	writeTestFile(t, base, "day.png", pngBytes)
	if err := run("day.png"); err != nil {
		t.Errorf("file in the spawn's directory: %v", err)
	}
}

// TestKlwpImage_ShellForm drives the documented command through the generated
// shell function: a relative --file is the caller's, not the gateway's.
func TestKlwpImage_ShellForm(t *testing.T) {
	t.Parallel()
	for _, tool := range []string{"bash", "jq"} {
		if _, err := osexec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	dir := t.TempDir()
	writeTestFile(t, dir, "day.png", pngBytes)
	inv := &imageInvoker{}
	tool := NewClientTool(func() (AppInvoker, bool) { return inv, true })
	stdout, stderr, err := runToolShell(t, buildFociCall(t), tool, "cd "+dir+" && foci_client klwp_image daypage --file day.png")
	if err != nil || stdout != `{"ok":true}` {
		t.Fatalf("err %v, stdout %q, stderr %q", err, stdout, stderr)
	}
	if inv.sent != pngBytes {
		t.Errorf("sent %q", inv.sent)
	}
}
