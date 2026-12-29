package tools

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"sync/atomic"

	"foci/internal/tools/spill"
)

// redactor is the gateway's redaction list (secrets.Store.Redact); nil = none.
var redactor atomic.Pointer[func(string) string]

// SetRedactor makes f take the secret values out of what every tool returns
// from now on (#3584): the result and the error of each Tool.Call, on every
// backend, and each result AsyncNotifier delivers later. There is one for the
// process, as there is one list, so that no registry, bridge or wrapped tool
// can be built without it. nil removes it.
func SetRedactor(f func(string) string) {
	if f == nil {
		redactor.Store(nil)
		return
	}
	redactor.Store(&f)
}

// redactText is text without the values of the redaction list.
func redactText(text string) string {
	if f := redactor.Load(); f != nil {
		return (*f)(text)
	}
	return text
}

// redactOutcome is the outcome of a call without the values of the list.
func redactOutcome(name string, r ToolResult, err error) (ToolResult, error) {
	f := redactor.Load()
	if f == nil {
		return r, err
	}
	if err != nil {
		// Only then, so that errors.Is still works on any other.
		if s := (*f)(err.Error()); s != err.Error() {
			err = errors.New(s)
		}
	}
	if !r.Image {
		r.Text = (*f)(r.Text)
	}
	for i, b := range r.ExtraBlocks {
		if s := (*f)(b.Text); s != b.Text {
			r.ExtraBlocks = slices.Clone(r.ExtraBlocks)
			r.ExtraBlocks[i].Text = s
		}
	}
	if r.ResultFile != "" && !r.FileRedacted {
		if serr := spill.ScrubFile(r.ResultFile, *f); serr != nil {
			// The file is still raw, so nobody may get it.
			toolLog.Errorf("tool %s: redact the result file %s: %v", name, r.ResultFile, serr)
			_ = os.Remove(r.ResultFile)
			return ToolResult{}, errors.Join(err, fmt.Errorf("the full output could not be redacted, so it was removed: %w", serr))
		}
		r.FileRedacted = true
	}
	return r, err
}
