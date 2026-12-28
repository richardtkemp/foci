package app

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"foci/internal/fap"
	"foci/internal/platform"
	"foci/internal/question"
)

// anyClient is a client that can show every prompt.
func anyClient([]string) bool { return true }

func pictureClient(h *Hub, device string) *wsClient {
	c := deviceClient(h, device)
	c.features = featureSet([]string{featureAskgwPrompts, featureAskgwPicture})
	return c
}

func picturePrompt(onAnswer func(AppAnswer)) AppPrompt {
	return AppPrompt{ID: "c1", Header: "Fill in a card", Text: "x", OnAnswer: onAnswer,
		Buttons: []platform.ButtonChoice{{Label: "Approve", Data: "ok"}, {Label: "Deny", Data: question.CancelData}},
		Picture: &Picture{JPEG: []byte("jpeg bytes"), Width: 1280, Height: 3000}}
}

// A prompt with a picture goes only to devices that show pictures, and the
// picture can be fetched until the prompt is over (#3572).
func TestPresentAppPrompt_Picture(t *testing.T) {
	for name, end := range map[string]func(*Hub, *wsClient){
		"answered": func(h *Hub, c *wsClient) {
			h.handleAskgwResponse(c, fap.AskgwResponse{PromptID: "c1", Data: "ok"})
		},
		"closed": func(h *Hub, _ *wsClient) { h.closeAskgw("c1") },
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHub()
			newer, older := pictureClient(h, "phone"), valueClient(h, "mac")
			if err := h.presentAppPrompt(picturePrompt(func(AppAnswer) {})); err != nil {
				t.Fatal(err)
			}
			if got := askgwSnapshots(t, older); !reflect.DeepEqual(got, [][]string{{}}) {
				t.Errorf("a client without pictures got %v, want the prompt left out", got)
			}
			pic, _ := drain(t, newer)[0].d["prompts"].([]any)[0].(map[string]any)["picture"].(map[string]any)
			id, _ := pic["blobId"].(string)
			if pic["width"] != 1280.0 || pic["height"] != 3000.0 {
				t.Errorf("picture = %v", pic)
			}
			blob, ok := h.blobs.get(id)
			if !ok {
				t.Fatalf("no blob %q", id)
			}
			if data, err := os.ReadFile(blob.path); err != nil || string(data) != "jpeg bytes" || blob.mime != "image/jpeg" {
				t.Errorf("blob = %q, %s, %v", data, blob.mime, err)
			}
			end(h, newer)
			if _, ok := h.blobs.get(id); ok {
				t.Error("the picture is still there after the prompt ended")
			}
		})
	}
}

func TestPresentAppPrompt_PictureNeedsACapableDevice(t *testing.T) {
	h := newTestHub()
	valueClient(h, "mac")
	err := h.presentAppPrompt(picturePrompt(nil))
	if err == nil || !strings.Contains(err.Error(), featureAskgwPicture) {
		t.Fatalf("err = %v, want a refusal that names %s", err, featureAskgwPicture)
	}
	if got := h.askgw.snapshot(anyClient).Prompts; len(got) != 0 {
		t.Errorf("a refused prompt is pending: %v", got)
	}
}

// Only a phone whose last hello advertised pictures is woken for one, also
// after a restart, and not once it was downgraded.
func TestPushTokens_AskgwPicture(t *testing.T) {
	path := filepath.Join(t.TempDir(), defaultPushTokensFile)
	needs := askgwNeeds(fap.AskgwPrompt{Picture: &fap.AskgwPicture{}})
	p := loadPushTokens(path, nil)
	p.hello("new", "tok-new", []string{featureAskgwPrompts, featureAskgwPicture}, time.Now())
	p.hello("old", "tok-old", []string{featureAskgwPrompts, featureAskgwValueInput}, time.Now())
	if got := loadPushTokens(path, nil).askgwTargetsExcluding(needs, nil); !reflect.DeepEqual(got, map[string]string{"new": "tok-new"}) {
		t.Errorf("targets = %v, want only new", got)
	}
	p.hello("new", "", []string{featureAskgwPrompts}, time.Now())
	if got := loadPushTokens(path, nil).askgwTargetsExcluding(needs, nil); len(got) != 0 {
		t.Errorf("targets after a downgrade = %v, want none", got)
	}
}
