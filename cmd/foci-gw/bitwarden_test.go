package main

import (
	"testing"

	"foci/internal/app"
	"foci/internal/bitwarden"
	"foci/internal/fap"
	"foci/internal/question"
	"foci/internal/signed"
	"foci/internal/tools/browser"
)

// A dialog that asks carries its statement and hands the device's answer on as
// it is; one that only tells something has one button, which the app does not
// guard with a fingerprint.
func TestBitwardenPrompt(t *testing.T) {
	var got []*signed.Answer
	p := bitwardenPrompt(bitwarden.Dialog{ID: "x", Title: "Set up", Statement: `{"id":"1"}`, OnAnswer: func(a *signed.Answer) { got = append(got, a) }})
	if p.Statement != `{"id":"1"}` || len(p.Buttons) != 2 || p.Buttons[0].Data != bitwardenConfirm || p.Buttons[1].Data != question.CancelData || p.Value != nil {
		t.Errorf("question: %+v", p)
	}
	a := &signed.Answer{Body: "b"}
	p.OnAnswer(app.AppAnswer{Data: bitwardenConfirm, Signed: a})
	p.OnAnswer(app.AppAnswer{Data: question.CancelData})
	if len(got) != 2 || got[0] != a || got[1] != nil {
		t.Errorf("answers = %v", got)
	}
	p = bitwardenPrompt(bitwarden.Dialog{ID: "x", Title: "Done", Registered: &bitwarden.Registered{StatementID: "1", Confirm: "c"}})
	if len(p.Buttons) != 1 || p.Buttons[0].Data != question.CancelData || p.Registered == nil || *p.Registered != (fap.AskgwRegistered{StatementID: "1", Confirm: "c"}) {
		t.Errorf("message: %+v", p)
	}
}

// An agent's request carries the statement and, for a card, the picture.
func TestLoginPrompt(t *testing.T) {
	var got []*signed.Answer
	p := loginPrompt(browser.Approval{ID: "x", Title: "Log in", Statement: "s", OnAnswer: func(a *signed.Answer) { got = append(got, a) }})
	if p.Statement != "s" || len(p.Buttons) != 2 || p.Buttons[1].Data != question.CancelData || p.Picture != nil {
		t.Fatalf("prompt = %+v", p)
	}
	a := &signed.Answer{Body: "b"}
	p.OnAnswer(app.AppAnswer{Data: p.Buttons[0].Data, Signed: a})
	p.OnAnswer(app.AppAnswer{Data: p.Buttons[1].Data})
	if len(got) != 2 || got[0] != a || got[1] != nil {
		t.Errorf("answers = %v", got)
	}
	card := loginPrompt(browser.Approval{ID: "y", Picture: &browser.Picture{JPEG: []byte("j"), Width: 3, Height: 4}})
	if card.Picture == nil || string(card.Picture.JPEG) != "j" || card.Picture.Width != 3 || card.Picture.Height != 4 {
		t.Errorf("picture = %+v", card.Picture)
	}
}
