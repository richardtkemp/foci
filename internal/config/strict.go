package config

import (
	"errors"
	"fmt"

	strictoml "github.com/pelletier/go-toml/v2"
)

// StrictTOMLError reports whether content breaks the TOML spec, with the
// file line in the message, or returns nil for a spec-valid document.
//
// foci decodes its config with github.com/BurntSushi/toml, which accepts
// some documents the spec forbids: a table defined by dotted keys and then
// declared again with a [header] (`voice.tts_rate = 1.3` in an [[agents]]
// block, then `[agents.voice]`), or a dotted key that adds to a table a
// header already defined. Upstream knows (its toml-test run skips the
// invalid/table/append-with-dotted-keys-* cases). Python's tomllib and
// most other readers refuse those files (#3363). This check runs the
// content through github.com/pelletier/go-toml/v2, which passes those
// toml-test cases, so foci refuses what a strict reader refuses. Only the
// syntax is checked: the decoded value is discarded, and BurntSushi still
// does the real decode.
func StrictTOMLError(content []byte) error {
	var discard map[string]any
	err := strictoml.Unmarshal(content, &discard)
	if err == nil {
		return nil
	}
	var de *strictoml.DecodeError
	if errors.As(err, &de) {
		row, col := de.Position()
		return fmt.Errorf("line %d, column %d: %s (the TOML spec forbids this; see #3363)", row, col, de.Error())
	}
	return err
}
