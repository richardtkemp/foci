package main

import (
	"testing"

	"foci/internal/app"
	"foci/internal/bitwarden"
	"foci/internal/question"
	"foci/internal/tools/browser"
)

// Each kind of set-up dialog gets its buttons: a step with a value has the
// masked field behind its confirming choice, a question has none, and a message
// has one button that the app does not guard with a fingerprint.
func TestBitwardenChoices(t *testing.T) {
	buttons, value := bitwardenChoices(bitwarden.Dialog{Confirm: "Continue", Value: "Master password", Note: "note"})
	if len(buttons) != 2 || value == nil || value.Choice != buttons[0].Data || value.Label != "Master password" || value.CancelData != buttons[1].Data || value.Note != "note" || value.Plain {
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

// Only Approve allows a login, and the tick goes along. The app needs the
// owner's fingerprint for every choice but the cancel one.
func TestLoginPrompt(t *testing.T) {
	type answer struct{ approved, ticked bool }
	var got []answer
	p := loginPrompt(browser.Approval{ID: "x", Title: "Log in", Checkbox: "Do not ask again", OnAnswer: func(approved, ticked bool) { got = append(got, answer{approved, ticked}) }})
	if p.Checkbox != "Do not ask again" || len(p.Buttons) != 2 || p.Buttons[1].Data != question.CancelData {
		t.Fatalf("prompt = %+v", p)
	}
	p.OnAnswer(app.AppAnswer{Data: p.Buttons[0].Data, Checked: true})
	p.OnAnswer(app.AppAnswer{Data: p.Buttons[1].Data})
	if len(got) != 2 || got[0] != (answer{true, true}) || got[1] != (answer{}) {
		t.Errorf("answers = %+v", got)
	}
	if p.Picture != nil {
		t.Errorf("a login has a picture: %+v", p.Picture)
	}
	card := loginPrompt(browser.Approval{ID: "y", Picture: &browser.Picture{JPEG: []byte("j"), Width: 3, Height: 4}})
	if card.Picture == nil || string(card.Picture.JPEG) != "j" || card.Picture.Width != 3 || card.Picture.Height != 4 {
		t.Errorf("picture = %+v", card.Picture)
	}
}
