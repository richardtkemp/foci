package main

import (
	"sync/atomic"

	"foci/internal/app"
	"foci/internal/bitwarden"
	"foci/internal/command"
	"foci/internal/config"
	"foci/internal/fap"
	"foci/internal/platform"
	"foci/internal/question"
)

// bitwarden.go wires the user's Bitwarden vault (#3570) into the gateway: the
// client of the helper process, and the set-up dialogs in the foci app.

// bitwardenServer is [bitwarden] server_url, live (liveapply.go).
var bitwardenServer atomic.Pointer[string]

// applyBitwardenConfig takes [bitwarden] from cfg.
func applyBitwardenConfig(cfg *config.Config) { bitwardenServer.Store(&cfg.Bitwarden.ServerURL) }

// gwVault is the process-wide client of the vault. Only gateway code may hold
// it: what it fetches must not reach an agent.
var gwVault = bitwarden.NewClient(bitwarden.SocketPath)

// gwBitwarden runs /bitwarden, through CommandContext.Bitwarden.
var gwBitwarden command.BitwardenManager = &bitwarden.Manager{
	Client: gwVault,
	Server: func() string {
		if s := bitwardenServer.Load(); s != nil {
			return *s
		}
		return ""
	},
	Present: presentBitwardenDialog,
	Dismiss: func(id string) { app.CloseAskgwPrompt(id) },
}

// bitwardenConfirm is the data of a dialog's confirming choice.
const bitwardenConfirm = "confirm"

// presentBitwardenDialog shows d in the app-wide dialog, like a secrets
// request (secrets_approve.go): in the app only, a typed value masked.
func presentBitwardenDialog(d bitwarden.Dialog) error {
	buttons, value := bitwardenChoices(d)
	return app.PresentAppPrompt(d.ID, d.Title, d.Text, "", true, buttons, value, func(data, v string) {
		d.OnAnswer(data == bitwardenConfirm, v)
	})
}

// bitwardenChoices is d's buttons and value step. The app asks for the owner's
// fingerprint before any choice but the cancel one, so a dialog that only
// tells something closes with that.
func bitwardenChoices(d bitwarden.Dialog) ([]platform.ButtonChoice, *fap.ValueInput) {
	if d.Confirm == "" {
		return []platform.ButtonChoice{{Label: "OK", Data: question.CancelData}}, nil
	}
	buttons := []platform.ButtonChoice{{Label: d.Confirm, Data: bitwardenConfirm}, {Label: "Cancel", Data: question.CancelData}}
	if d.Value == "" {
		return buttons, nil
	}
	return buttons, &fap.ValueInput{Choice: bitwardenConfirm, Label: d.Value, CancelData: question.CancelData}
}
