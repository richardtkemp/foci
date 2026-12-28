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
	// LoginsText lists the logins agents may use without asking (#3571).
	LoginsText(ctx context.Context) string
	// ForgetText removes one of them, by the id LoginsText shows.
	ForgetText(ctx context.Context, id string) string
}

// BitwardenCommand creates /bitwarden. Its set-up and removal run in dialogs of
// the foci app, whatever chat the command came from: what the user types there
// never enters a chat, and an agent that sends the command decides nothing.
func BitwardenCommand() *Command {
	dialogs := func(start func(BitwardenManager, context.Context) error) func(context.Context, Request, CommandContext) (Response, error) {
		return func(ctx context.Context, _ Request, cc CommandContext) (Response, error) {
			if cc.Bitwarden == nil {
				return Response{Text: bitwardenUnavailable}, nil
			}
			if err := start(cc.Bitwarden, ctx); err != nil {
				return Response{Text: "❌ " + err.Error()}, nil
			}
			return Response{Text: "🔐 Continue in the dialog in the foci app."}, nil
		}
	}
	cmd := &Command{
		Name:        "bitwarden",
		Description: "Your Bitwarden vault (setup/remove/status/logins/forget)",
		Category:    "operations",
		Subcommands: []Subcommand{
			{
				Name:        "status",
				Description: "Check that foci can use the vault",
				Execute: func(ctx context.Context, _ Request, cc CommandContext) (Response, error) {
					if cc.Bitwarden == nil {
						return Response{Text: bitwardenUnavailable}, nil
					}
					return Response{Text: cc.Bitwarden.StatusText(ctx)}, nil
				},
			},
			{
				Name:        "logins",
				Description: "The logins agents may use without asking you",
				Execute: func(ctx context.Context, _ Request, cc CommandContext) (Response, error) {
					if cc.Bitwarden == nil {
						return Response{Text: bitwardenUnavailable}, nil
					}
					return Response{Text: cc.Bitwarden.LoginsText(ctx)}, nil
				},
			},
			{
				Name:        "forget",
				Description: "Ask me again for one of those logins: /bitwarden forget <id>",
				Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
					if cc.Bitwarden == nil {
						return Response{Text: bitwardenUnavailable}, nil
					}
					return Response{Text: cc.Bitwarden.ForgetText(ctx, strings.TrimSpace(req.Args))}, nil
				},
			},
			{
				Name:        "setup",
				Description: "Enter your Bitwarden login, in the foci app",
				Execute:     dialogs(BitwardenManager.Setup),
			},
			{
				Name:        "remove",
				Description: "Forget your Bitwarden login and delete the vault copy",
				Execute:     dialogs(BitwardenManager.Remove),
			},
		},
	}
	cmd.buildSubcommandDispatch()
	return cmd
}

const bitwardenUnavailable = "Bitwarden is not available on this gateway."
