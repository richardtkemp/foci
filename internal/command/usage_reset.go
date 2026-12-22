package command

import (
	"context"
	"fmt"
	"strings"
	"time"

	"foci/internal/delegator"
)

// UsageResetCommand returns /usage_reset (#3519): the account's banked usage
// resets, and "/usage_reset use [id]" to use one. A used reset empties the
// plan's windows at the provider, so foci's own gate and hold are lifted with
// it (Agent.ResetLimits), as /limit_reset does.
//
// Bare, it only lists: a reset is used by a button or a typed "use", never by
// asking. The app has its own dialog for the same (AgentInfo.Usage.Resets),
// which sends "use <id>".
//
// query, target and history are ManaCommand's: they belong to the account of
// the session the command came from. Registered only for a backend declaring
// CapUsageResets (codex). changed is called after new figures are stored, so
// the app shows them at once.
func UsageResetCommand(redeem delegator.ResetRedeemer, query delegator.UsageQuery, target ManaTarget, history ManaHistory, changed func()) *Command {
	record := func(req Request, cc CommandContext, info *delegator.UsageInfo) {
		history(cc, req.SessionKey).RecordRead(info, delegator.UsageSourceMana)
		changed()
	}
	// held is the resets the account holds now: from a fresh read, which is
	// stored, else the last stored ones.
	held := func(ctx context.Context, req Request, cc CommandContext) (delegator.UsageResets, time.Time, error) {
		info, err := query(ctx, target(cc, req.SessionKey))
		if err == nil {
			record(req, cc, info)
			if info.FreshRead() && info.Resets != nil {
				now := time.Now()
				return info.Resets.At(now), now, nil
			}
		}
		cur, now, err := history(cc, req.SessionKey).Current()
		return cur.Resets, now, err
	}
	return &Command{
		Name:        "usage_reset",
		Description: "Show the plan's banked usage resets, and use one to refill the limits",
		Category:    "operations",
		Requires:    RequiresBackend,
		Subcommands: []Subcommand{{
			Name:        "use",
			Description: "Use one reset now: the soonest to expire, or the one whose id (or the end of it) follows.",
			Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
				resets, _, err := held(ctx, req, cc)
				if err != nil {
					return Response{}, fmt.Errorf("read the banked resets: %w", err)
				}
				id, refusal := pickReset(resets, strings.TrimSpace(req.Args))
				if refusal != "" {
					return Response{Text: refusal}, nil
				}
				return useReset(ctx, req, cc, redeem, target, record, id), nil
			},
		}},
		DefaultExecute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
			if arg := strings.TrimSpace(req.Args); arg != "" {
				return Response{Text: "Unknown: " + arg + ". Send /usage_reset to see the resets, /usage_reset use to use one."}, nil
			}
			resets, now, err := held(ctx, req, cc)
			if err != nil {
				return Response{}, fmt.Errorf("read the banked resets: %w", err)
			}
			if resets.Available == 0 {
				return Response{Text: "No banked usage resets."}, nil
			}
			use := "use"
			if len(resets.Credits) > 0 {
				use += " " + idEnding(resets.Credits[0].ID)
			}
			return Response{
				Text:     formatResets(resets, now) + "\n\nA reset refills the plan's limits at once and cannot be undone. To use one: /usage_reset use",
				Keyboard: []KeyboardOption{{Label: "Use one reset now", Data: use}},
			}, nil
		},
		// Bare /usage_reset lists; it opens no subcommand keyboard.
		KeyboardOptions: func(context.Context, CommandContext) []KeyboardOption { return nil },
	}
}

// resetIDEnding is how much of a reset's id a button carries: Telegram allows
// 64 bytes of callback data, and codex's ids are 53 bytes long.
const resetIDEnding = 12

func idEnding(id string) string {
	if len(id) <= resetIDEnding {
		return id
	}
	return id[len(id)-resetIDEnding:]
}

// pickReset is the id of the reset arg names (its id or the end of it), or of
// the soonest to expire when arg is empty; "" when the account holds resets
// the backend does not name. refusal, when set, says why there is none.
func pickReset(r delegator.UsageResets, arg string) (id, refusal string) {
	if r.Available == 0 {
		return "", "No banked usage resets. Nothing was used."
	}
	if arg == "" {
		if len(r.Credits) > 0 {
			return r.Credits[0].ID, ""
		}
		return "", ""
	}
	var match []string
	for _, c := range r.Credits {
		if c.ID == arg {
			return c.ID, ""
		}
		if len(arg) >= resetIDEnding && strings.HasSuffix(c.ID, arg) {
			match = append(match, c.ID)
		}
	}
	if len(match) != 1 {
		return "", "That reset is no longer available: it was used, or it expired. Nothing was used now."
	}
	return match[0], ""
}

func useReset(ctx context.Context, req Request, cc CommandContext, redeem delegator.ResetRedeemer, target ManaTarget, record func(Request, CommandContext, *delegator.UsageInfo), id string) Response {
	outcome, info, err := redeem(ctx, target(cc, req.SessionKey), id)
	if err != nil {
		text := "⚠️ Could not confirm the reset: " + err.Error() + ".\nCheck /usage."
		if id != "" {
			text += " You can safely try again: the same reset is never used twice."
		}
		return Response{Text: text}
	}
	if info != nil {
		record(req, cc, info)
	}
	switch outcome {
	case delegator.ResetNotNeeded:
		return Response{Text: "Nothing to reset: no limit can be refilled now. The reset was not used."}
	case delegator.ResetNone:
		return Response{Text: "The account has no reset to use. Nothing was used."}
	}
	text := "▶️ Usage reset used. The plan's limits are refilled."
	if outcome == delegator.ResetRepeated {
		text = "This reset was already used. No other reset was used."
	}
	if cc.Agent != nil && outcome == delegator.ResetDone {
		if res := cc.Agent.ResetLimits(req.SessionKey, "/usage_reset"); res.Cleared() {
			text += " " + res.Summary()
		}
	}
	if info != nil {
		text += "\n\n" + formatUsage(info)
	}
	return Response{Text: text}
}

// formatResets is the resets an account holds, for a reply, e.g.
//
//	🎟️ 2 banked usage resets
//	· expires Sat 26 Dec 06:13 GMT (in 3d 20h)
//	· expires Mon 4 Jan 10:00 GMT (in 12d 23h)
//
// "" when it holds none.
func formatResets(r delegator.UsageResets, now time.Time) string {
	if r.Available == 0 {
		return ""
	}
	var b strings.Builder
	plural := "s"
	if r.Available == 1 {
		plural = ""
	}
	fmt.Fprintf(&b, "🎟️ %d banked usage reset%s", r.Available, plural)
	for _, c := range r.Credits {
		if c.ExpiresAt.IsZero() {
			b.WriteString("\n· no expiry given")
			continue
		}
		fmt.Fprintf(&b, "\n· expires %s (in %s)", formatInstant(c.ExpiresAt), UntilPhrase(c.ExpiresAt.Sub(now)))
	}
	return b.String()
}

// UntilPhrase renders a positive duration compactly: "2d 5h", "3h 12m",
// "42m", "<1m".
func UntilPhrase(d time.Duration) string {
	days, hrs, mins := int(d.Hours())/24, int(d.Hours())%24, int(d.Minutes())%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hrs)
	case hrs > 0:
		return fmt.Sprintf("%dh %dm", hrs, mins)
	case mins > 0:
		return fmt.Sprintf("%dm", mins)
	default:
		return "<1m"
	}
}
