package command

import (
	"context"
	"strings"
)

// BitwardenManager is the vault's set-up (internal/bitwarden.Manager).
type BitwardenManager interface {
	Setup(ctx context.Context) error
	Remove(ctx context.Context) error
	StatusText(ctx context.Context) string
	// Register and Unregister say which devices can approve (#3583).
	Register(ctx context.Context) error
	Unregister(ctx context.Context, id string) error
	DevicesText(ctx context.Context) string
	// LoginsText lists the logins agents may use without asking (#3571).
	LoginsText(ctx context.Context) string
	// ForgetText removes one of them, by the id LoginsText shows.
	ForgetText(ctx context.Context, id string) string
	// Confirm takes over those that no registered device has signed.
	Confirm(ctx context.Context) error
}

// BitwardenCommand creates /bitwarden. What changes anything but a "forget" runs
// in dialogs of the foci app, whatever chat the command came from: what the user
// types there never enters a chat, and an agent that sends the command decides
// nothing.
func BitwardenCommand() *Command {
	type manager = BitwardenManager
	sub := func(name, description string, reply func(m manager, ctx context.Context, args string) string) Subcommand {
		return Subcommand{Name: name, Description: description,
			Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
				if cc.Bitwarden == nil {
					return Response{Text: "Bitwarden is not available on this gateway."}, nil
				}
				return Response{Text: reply(cc.Bitwarden, ctx, strings.TrimSpace(req.Args))}, nil
			}}
	}
	text := func(get func(manager, context.Context) string) func(manager, context.Context, string) string {
		return func(m manager, ctx context.Context, _ string) string { return get(m, ctx) }
	}
	dialogs := func(start func(manager, context.Context) error) func(manager, context.Context, string) string {
		return func(m manager, ctx context.Context, _ string) string { return dialogText(start(m, ctx)) }
	}
	cmd := &Command{
		Name:        "bitwarden",
		Description: "Your Bitwarden vault (setup/register/status/logins/devices/remove)",
		Category:    "operations",
		Subcommands: []Subcommand{
			sub("status", "Check that foci can use the vault", text(manager.StatusText)),
			sub("logins", "The logins agents may use without asking you", text(manager.LoginsText)),
			sub("forget", "Ask me again for one of those logins: /bitwarden forget <id>", manager.ForgetText),
			sub("confirm", "Keep the remembered logins that no registered device has signed", dialogs(manager.Confirm)),
			sub("devices", "The devices that can approve", text(manager.DevicesText)),
			sub("register", "Let the device you use now approve Bitwarden requests", dialogs(manager.Register)),
			sub("unregister", "Remove one of those devices: /bitwarden unregister <id>",
				func(m manager, ctx context.Context, id string) string { return dialogText(m.Unregister(ctx, id)) }),
			sub("setup", "Enter your Bitwarden login, in the foci app", dialogs(manager.Setup)),
			sub("remove", "Forget your Bitwarden login and delete the vault copy", dialogs(manager.Remove)),
		},
	}
	cmd.buildSubcommandDispatch()
	return cmd
}

// dialogText is the reply to a command whose dialogs started, or did not.
func dialogText(err error) string {
	if err != nil {
		return "❌ " + err.Error()
	}
	return "🔐 Continue in the dialog in the foci app."
}
