package main

import (
	"sync/atomic"
	"time"

	"foci/internal/app"
	"foci/internal/bitwarden"
	"foci/internal/command"
	"foci/internal/config"
	"foci/internal/fap"
	"foci/internal/platform"
	"foci/internal/question"
	"foci/internal/secrets"
	"foci/internal/tools"
	"foci/internal/tools/browser"
)

// bitwarden.go wires the user's Bitwarden vault (#3570) into the gateway: the
// client of the helper process, and the set-up dialogs in the foci app.

// bitwardenServer is [bitwarden] server_url, live (liveapply.go).
var bitwardenServer atomic.Pointer[string]

// applyBitwardenConfig takes [bitwarden] from cfg.
func applyBitwardenConfig(cfg *config.Config) { bitwardenServer.Store(&cfg.Bitwarden.ServerURL) }

// gwVault is the process-wide client of the vault. Only gateway code may hold
// it: what it fetches must not reach an agent.
var gwVault = bitwarden.NewClient(bitwarden.SocketPath())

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

// presentBitwardenDialog shows d in the app-wide dialog, in the app only.
func presentBitwardenDialog(d bitwarden.Dialog) error {
	return app.PresentAppPrompt(bitwardenPrompt(d))
}

// bitwardenPrompt is d as an app-wide dialog. The app asks for the owner's
// fingerprint before any choice but the cancel one, so a dialog that only
// tells something closes with that.
func bitwardenPrompt(d bitwarden.Dialog) app.AppPrompt {
	p := app.AppPrompt{ID: d.ID, Header: d.Title, Text: d.Text, NoWait: true, Statement: d.Statement,
		Buttons:  []platform.ButtonChoice{{Label: "OK", Data: question.CancelData}},
		OnAnswer: func(a app.AppAnswer) { d.OnAnswer(a.Signed) }}
	if d.Statement != "" {
		p.Buttons = signedButtons
	}
	if d.Registered != nil {
		p.Registered = &fap.AskgwRegistered{StatementID: d.Registered.StatementID, Confirm: d.Registered.Confirm}
	}
	return p
}

// signedButtons are the choices of a prompt with a statement. The app names
// them itself.
var signedButtons = []platform.ButtonChoice{{Label: "Approve", Data: bitwardenConfirm}, {Label: "Deny", Data: question.CancelData}}

// browserLogins connects one agent's browser tool to the vault (#3571).
// Approvals go to the foci app only, like a secrets request: the app is the
// user's own.
func browserLogins(live *config.LiveValue[*config.ResolvedAgentConfig], notifier *tools.AsyncNotifier, store *secrets.Store) *browser.Logins {
	return &browser.Logins{
		Vault:   hidingVault(gwVault, store),
		Enabled: func() bool { return live.Load().Browser.Logins },
		Timeout: func() time.Duration { return live.Load().Browser.LoginApprovalTimeout },
		Present: func(a browser.Approval) error { return app.PresentAppPrompt(loginPrompt(a)) },
		Dismiss: func(id string) { app.CloseAskgwPrompt(id) },
		Deliver: func(sessionKey, text string) { notifier.InjectToAgent(sessionKey, text, "", "async_notify") },
	}
}

// loginPrompt is a as an app-wide dialog.
func loginPrompt(a browser.Approval) app.AppPrompt {
	p := app.AppPrompt{ID: a.ID, Header: a.Title, Text: a.Text, NoWait: true, Statement: a.Statement, Buttons: signedButtons,
		OnAnswer: func(ans app.AppAnswer) { a.OnAnswer(ans.Signed) }}
	if a.Picture != nil {
		p.Picture = &app.Picture{JPEG: a.Picture.JPEG, Width: a.Picture.Width, Height: a.Picture.Height}
	}
	return p
}
