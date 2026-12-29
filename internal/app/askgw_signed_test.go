package app

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"foci/internal/fap"
	"foci/internal/platform"
	"foci/internal/question"
	"foci/internal/signed"
)

func signedClient(h *Hub, device string) *wsClient {
	c := deviceClient(h, device)
	c.features = featureSet([]string{featureAskgwPrompts, featureSignedApproval})
	return c
}

const testStatement = `{"v":1,"id":"1","site":"a<b>&c"}`

func signedPrompt(onAnswer func(AppAnswer)) AppPrompt {
	return AppPrompt{ID: "l1", Header: "Log in", Text: "x", Statement: testStatement, OnAnswer: onAnswer,
		Buttons: []platform.ButtonChoice{{Label: "Approve", Data: "ok"}, {Label: "Deny", Data: question.CancelData}}}
}

// A statement reaches only the apps that sign, unchanged, and its answer comes
// back as the device sent it. A yes without a signature, or a no with one, is
// not an answer and leaves the prompt open (#3583).
func TestPresentAppPrompt_Statement(t *testing.T) {
	h := newTestHub()
	newer, older := signedClient(h, "phone"), pictureClient(h, "mac")
	var got []AppAnswer
	if err := h.presentAppPrompt(signedPrompt(func(a AppAnswer) { got = append(got, a) })); err != nil {
		t.Fatal(err)
	}
	if got := askgwSnapshots(t, older); !reflect.DeepEqual(got, [][]string{{}}) {
		t.Errorf("a client that cannot sign got %v, want the prompt left out", got)
	}
	if st := drain(t, newer)[0].d["prompts"].([]any)[0].(map[string]any)["statement"]; st != testStatement {
		t.Errorf("statement = %v", st)
	}
	a := &signed.Answer{Key: "k", Body: "b", Signature: "s"}
	h.handleAskgwResponse(newer, fap.AskgwResponse{PromptID: "l1", Data: "ok"})
	h.handleAskgwResponse(newer, fap.AskgwResponse{PromptID: "l1", Data: question.CancelData, Signed: a})
	if len(got) != 0 {
		t.Fatalf("answers = %+v", got)
	}
	h.handleAskgwResponse(newer, fap.AskgwResponse{PromptID: "l1", Data: "ok", Signed: a})
	if len(got) != 1 || got[0].Signed != a {
		t.Errorf("answers = %+v", got)
	}
	if err := h.presentAppPrompt(signedPrompt(func(a AppAnswer) { got = append(got, a) })); err != nil {
		t.Fatal(err)
	}
	h.handleAskgwResponse(newer, fap.AskgwResponse{PromptID: "l1", Data: question.CancelData})
	if len(got) != 2 || got[1].Signed != nil {
		t.Errorf("answers = %+v", got)
	}
}

// A signature cannot be put on a prompt that asks for none.
func TestAskgwResponse_SignedWithoutStatement(t *testing.T) {
	h := newTestHub()
	c := signedClient(h, "phone")
	h.presentAskgw("a1", "Sudo", "y", "", "", false, askgwButtons, func(string) { t.Error("answered") })
	h.handleAskgwResponse(c, fap.AskgwResponse{PromptID: "a1", Data: "opt:0", Signed: &signed.Answer{}})
}

// With only older apps the request is refused, and the reason says what to do.
func TestPresentAppPrompt_StatementNeedsANewApp(t *testing.T) {
	h := newTestHub()
	pictureClient(h, "phone")
	for _, p := range []AppPrompt{signedPrompt(nil), {ID: "r1", Registered: &fap.AskgwRegistered{StatementID: "1"}}} {
		if err := h.presentAppPrompt(p); err == nil || !strings.Contains(err.Error(), "update the foci app") {
			t.Errorf("err = %v", err)
		}
	}
	if got := h.askgw.snapshot(anyClient).Prompts; len(got) != 0 {
		t.Errorf("a refused prompt is pending: %v", got)
	}
}

// Only a phone whose last hello said it signs is woken, also after a restart.
func TestPushTokens_AskgwSigned(t *testing.T) {
	path := filepath.Join(t.TempDir(), defaultPushTokensFile)
	needs := askgwNeeds(fap.AskgwPrompt{Statement: testStatement})
	p := loadPushTokens(path, nil)
	p.hello("new", "tok-new", []string{featureAskgwPrompts, featureSignedApproval}, time.Now())
	p.hello("old", "tok-old", []string{featureAskgwPrompts, featureAskgwPicture}, time.Now())
	if got := loadPushTokens(path, nil).askgwTargetsExcluding(needs, nil); !reflect.DeepEqual(got, map[string]string{"new": "tok-new"}) {
		t.Errorf("targets = %v, want only new", got)
	}
}
