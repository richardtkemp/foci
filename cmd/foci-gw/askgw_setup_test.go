package main

import (
	"testing"

	"foci/internal/askgw"
	"foci/internal/platform"
	"foci/internal/question"
)

// askgwPresentFn (#2707 review): a question the app shows app-wide never also
// goes to the agent chat; one the app refuses (only old-build devices, or none)
// goes to the agent chat, so a sudo approval is never invisible.
func TestAskgwPresentFn_AppFirstThenAgentChat(t *testing.T) {
	choices := []question.Choice{{Label: "Approve", Data: "opt:0"}, {Label: "Cancel", Data: question.CancelData}}

	for _, tc := range []struct {
		name      string
		appShows  bool
		wantChat  bool
		wantMsgID string
	}{
		{name: "capable device: dialog only", appShows: true, wantChat: false, wantMsgID: ""},
		{name: "only old-build devices: agent chat", appShows: false, wantChat: true, wantMsgID: "m-1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var appCalls int
			var appButtons []platform.ButtonChoice
			var appHost, appSource string
			app := func(id, header, text, host, source string, noWait bool, buttons []platform.ButtonChoice, onChoice func(string)) bool {
				appCalls++
				if noWait {
					t.Error("a sudo approval lost the 3 s wait")
				}
				appButtons = buttons
				appHost = host
				appSource = source
				return tc.appShows
			}
			conn := &promptConn{}
			msgID, outcome := askgwPresentFn(app, oneConnMgr{conn: conn})("clutch", "sk", "askgw-a1-q0", "Run ls?", "Sudo", "richards-macbook-pro", "aisudo", choices, func(string) {})
			if outcome != askgw.Presented {
				t.Fatal("present failed")
			}
			if appCalls != 1 {
				t.Errorf("app tried %d times, want 1", appCalls)
			}
			if (len(conn.texts) == 1) != tc.wantChat || len(conn.texts) > 1 {
				t.Errorf("chat calls = %d, want chat=%v", len(conn.texts), tc.wantChat)
			}
			if msgID != tc.wantMsgID {
				t.Errorf("platform msgID = %q, want %q", msgID, tc.wantMsgID)
			}
			if appHost != "richards-macbook-pro" {
				t.Errorf("app host = %q, want the ask's origin (#2800)", appHost)
			}
			if appSource != "aisudo" {
				t.Errorf("app source = %q, want the ask frame's source (#3156)", appSource)
			}
			if len(appButtons) != 2 || appButtons[1].Data != question.CancelData {
				t.Errorf("app buttons = %+v", appButtons)
			}
		})
	}
}
