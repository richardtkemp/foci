package main

import (
	"testing"

	"foci/internal/bitwarden"
	"foci/internal/question"
)

// Each kind of set-up dialog gets its buttons: a step with a value has the
// masked field behind its confirming choice, a question has none, and a message
// has one button that the app does not guard with a fingerprint.
func TestBitwardenChoices(t *testing.T) {
	buttons, value := bitwardenChoices(bitwarden.Dialog{Confirm: "Continue", Value: "Master password"})
	if len(buttons) != 2 || value == nil || value.Choice != buttons[0].Data || value.Label != "Master password" || value.CancelData != buttons[1].Data {
		t.Errorf("value step: %+v, %+v", buttons, value)
	}
	buttons, value = bitwardenChoices(bitwarden.Dialog{Confirm: "Remove"})
	if len(buttons) != 2 || value != nil || buttons[0].Data != bitwardenConfirm {
		t.Errorf("question: %+v, %+v", buttons, value)
	}
	buttons, value = bitwardenChoices(bitwarden.Dialog{})
	if len(buttons) != 1 || value != nil || buttons[0].Data != question.CancelData {
		t.Errorf("message: %+v, %+v", buttons, value)
	}
}
