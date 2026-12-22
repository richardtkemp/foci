package ccstream

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"foci/internal/ccaccount"
	"foci/internal/delegator"
)

// usageOneshotTimeout bounds the whole one-shot query, including process
// spawn. CC's get_usage is a real network round trip to its own
// account-usage backend: observed 15-20 s, and 25-58 s on 2026-10-30 (#2662,
// 4 samples), so 45 s failed the slow ones (Dick: "raise it").
const usageOneshotTimeout = 90 * time.Second

// QueryUsage runs an independent, throwaway `claude` subprocess and asks it
// for the account's plan/rate-limit usage via the get_usage control request
// — the data behind /usage, as structured JSON instead of rendered text.
//
// Deliberately does NOT touch any live per-session backend (unlike
// GetContextWindow, which queries a session's already-running CC process): a
// usage check must never interfere with, wait behind, or depend on an active
// session's turn state, and must work even when no foci session is currently
// running at all. It spawns its own scratch CC process, asks its one
// question, and kills it.
//
// Zero API/model cost: CC serves get_usage from its own account-usage
// backend, not the model — verified live (a bare initialize + get_usage
// round trip reports total_cost_usd: 0, model_usage: {}, no assistant turn
// ever runs).
//
// The usage is that of t's agent's Claude Code account (#3104): the scratch
// process gets the agent's environment as its sessions do (buildEnv: the
// operator population, then the agent's backend_config.env, with OwnLogin),
// so an agent with its own CLAUDE_CONFIG_DIR reads its own login, and it runs
// the agent's configured binary (t.Binary, else "claude" on the operator
// PATH).
func QueryUsage(ctx context.Context, t delegator.UsageTarget) (*delegator.UsageInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, usageOneshotTimeout)
	defer cancel()

	bin := t.Binary
	if bin == "" {
		bin = "claude"
	}
	raw, err := oneshotQuery(ctx, "usage", bin, buildEnv(t.Env, nil), nil, "get_usage", &GetUsageRequest{Subtype: "get_usage"})
	if err != nil {
		return nil, err
	}
	return parseUsagePayload(raw)
}

// parseUsagePayload maps the wire usagePayload into the public delegator.UsageInfo.
func parseUsagePayload(raw json.RawMessage) (*delegator.UsageInfo, error) {
	var p usagePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("ccstream: usage oneshot: unmarshal get_usage payload: %w", err)
	}
	return &delegator.UsageInfo{
		Backend:             displayName,
		SubscriptionType:    p.SubscriptionType,
		RateLimitsAvailable: p.RateLimitsAvailable,
		FiveHour:            parseUsageWindow(p.RateLimits.FiveHour),
		SevenDay:            parseUsageWindow(p.RateLimits.SevenDay),
		SessionCostUSD:      p.Session.TotalCostUSD,
		Day:                 parseUsageBehaviorWindow(p.Behaviors.Day),
		Week:                parseUsageBehaviorWindow(p.Behaviors.Week),
		Raw:                 raw,
	}, nil
}

func parseUsageWindow(w *usageWindowRaw) delegator.UsageWindow {
	if w == nil {
		return delegator.UsageWindow{}
	}
	out := delegator.UsageWindow{Percent: w.Utilization, Reported: true}
	if w.ResetsAt != "" {
		if t, err := time.Parse(time.RFC3339, w.ResetsAt); err == nil {
			out.ResetsAt = t
		}
	}
	return out
}

func parseUsageBehaviorWindow(w usageBehaviorWindow) delegator.UsageBehaviorWindow {
	items := make([]delegator.UsageBehaviorItem, len(w.Behaviors))
	for i, b := range w.Behaviors {
		items[i] = delegator.UsageBehaviorItem{Key: b.Key, Pct: b.Pct, Count: b.Count}
	}
	return delegator.UsageBehaviorWindow{
		RequestCount: w.RequestCount,
		SessionCount: w.SessionCount,
		Top:          items,
	}
}

// Account is the Spec's Account (#3186): the Claude Code login whose config
// folder is folder ("" = the host's). A login is a login location
// (ccaccount.Account, Dick 2026-11-14 Q11), so sessions on one location
// share one usage hold and one cached usage read, and sessions on different
// locations never share them. Its key is the backend followed by the
// location's Key, and it is also the stored hold's key (usage_hold:<key>,
// Q21).
func Account(folder string) (delegator.AccountSpec, error) {
	host, err := ccaccount.Host()
	if err != nil {
		return delegator.AccountSpec{}, err
	}
	loc, err := ccaccount.ForFolder(folder)
	if err != nil {
		return delegator.AccountSpec{}, err
	}
	spec := delegator.AccountSpec{
		Key:  backendName + ":" + loc.Account.Key(),
		Host: loc == host,
		Name: loc.Account.String(),
		Dir:  loc.Dir,
	}
	if !spec.Host {
		spec.ID = loc.Account.ShortKey()
		spec.Env = ccaccount.FolderEnv(loc.Dir)
	}
	spec.LoginEnv = ccaccount.LoginEnv(spec.Env)
	return spec, nil
}
