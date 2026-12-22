package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"

	"foci/internal/delegator"
	"foci/internal/procx"
	"foci/internal/timeutil"
)

// resets.go — the account's banked usage resets (#3519).
//
// account/rateLimits/read carries them as rateLimitResetCredits
// {availableCount, credits: null | [{id, resetType, status, grantedAt,
// expiresAt, title, description}]} (seen live on codex 0.164.0-0.179.0). A
// null credits means only the count is known. account/rateLimits/updated
// never carries them. account/rateLimitResetCredit/consume {idempotencyKey,
// creditId?} uses one and answers {outcome}; the shapes are from the 0.179.0
// generated app-server schema.

// rateLimitResetCredits is codex's RateLimitResetCreditsSummary.
type rateLimitResetCredits struct {
	AvailableCount int                    `json:"availableCount"`
	Credits        []rateLimitResetCredit `json:"credits"`
}

type rateLimitResetCredit struct {
	ID        string  `json:"id"`
	Status    string  `json:"status"` // available, redeeming, redeemed, unknown
	ExpiresAt *int64  `json:"expiresAt"`
	Title     *string `json:"title"`
}

// usageResets is c in foci's terms; nil when codex reported none of it.
func (c *rateLimitResetCredits) usageResets() *delegator.UsageResets {
	if c == nil {
		return nil
	}
	out := &delegator.UsageResets{Available: c.AvailableCount}
	for _, cr := range c.Credits {
		if cr.Status != "available" {
			continue
		}
		r := delegator.UsageReset{ID: cr.ID}
		if cr.Title != nil {
			r.Title = *cr.Title
		}
		if cr.ExpiresAt != nil && *cr.ExpiresAt != 0 {
			r.ExpiresAt = time.Unix(*cr.ExpiresAt, 0)
		}
		out.Credits = append(out.Credits, r)
	}
	return out
}

type consumeResetParams struct {
	IdempotencyKey string `json:"idempotencyKey"`
	CreditID       string `json:"creditId,omitempty"`
}

// resetKeySpace is the namespace of resetKey's name-based UUIDs.
var resetKeySpace = uuid.NewSHA1(uuid.NameSpaceURL, []byte("https://github.com/richardtkemp/foci#codex-usage-reset"))

// resetKey is the idempotency key of a redeem of creditID. It is derived from
// the credit, so a repeat (a second tap, a retry after a lost reply, a retry
// after a restart) is the same attempt to codex and cannot use another
// credit. With no credit named there is nothing to derive it from, and each
// call is an attempt of its own.
func resetKey(creditID string) string {
	if creditID == "" {
		return uuid.NewString()
	}
	return uuid.NewSHA1(resetKeySpace, []byte(creditID)).String()
}

// rpcCall sends one JSON-RPC request to an app-server and returns its result.
type rpcCall func(method string, params any) (json.RawMessage, error)

// resetOneshotTimeout bounds a redeem that has to launch its own app-server.
const resetOneshotTimeout = 90 * time.Second

// RedeemReset is the codex Spec's RedeemReset. It uses the agent's running
// app-server, else a throwaway one: a reset is wanted most when the limit has
// stopped the agent, which is when its own process may be gone.
func RedeemReset(ctx context.Context, t delegator.UsageTarget, creditID string) (delegator.ResetOutcome, *delegator.UsageInfo, error) {
	if owner := pooledOwner(t.AgentID); owner != nil {
		return redeemReset(owner.sendAndWait, t.AgentID, creditID)
	}
	var (
		outcome delegator.ResetOutcome
		info    *delegator.UsageInfo
	)
	err := withOneshotServer(ctx, t, func(call rpcCall) error {
		var err error
		outcome, info, err = redeemReset(call, t.AgentID, creditID)
		return err
	})
	return outcome, info, err
}

func redeemReset(call rpcCall, agentID, creditID string) (delegator.ResetOutcome, *delegator.UsageInfo, error) {
	raw, err := call("account/rateLimitResetCredit/consume", consumeResetParams{IdempotencyKey: resetKey(creditID), CreditID: creditID})
	if err != nil {
		return "", nil, fmt.Errorf("account/rateLimitResetCredit/consume failed: %w", err)
	}
	var r struct {
		Outcome string `json:"outcome"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", nil, fmt.Errorf("malformed account/rateLimitResetCredit/consume response: %w", err)
	}
	var outcome delegator.ResetOutcome
	switch r.Outcome {
	case "reset":
		outcome = delegator.ResetDone
	case "nothingToReset":
		outcome = delegator.ResetNotNeeded
	case "noCredit":
		outcome = delegator.ResetNone
	case "alreadyRedeemed":
		outcome = delegator.ResetRepeated
	default:
		return "", nil, fmt.Errorf("codex answered the reset with an unknown outcome %q", r.Outcome)
	}
	// The redeem stands whatever happens to this read.
	raw, err = call("account/rateLimits/read", nil)
	if err != nil {
		return outcome, nil, nil
	}
	resp, err := parseRateLimitsRead(raw)
	if err != nil {
		return outcome, nil, nil
	}
	st := rateLimitsFor(agentID)
	now := timeutil.Now()
	for _, sn := range resp.snapshots() {
		// The user is told of the redeem itself, so the notices of the
		// windows it emptied are dropped.
		st.apply(sn, nil, now)
	}
	st.setResets(resp.ResetCredits.usageResets())
	a := st.allowance()
	a.Fresh = true
	return outcome, &delegator.UsageInfo{Backend: usageDisplayName, Allowance: a, Resets: st.usageResets(), Raw: raw}, nil
}

// withOneshotServer runs fn against an app-server launched for it, with t's
// binary and environment, and stops the server after.
func withOneshotServer(ctx context.Context, t delegator.UsageTarget, fn func(rpcCall) error) error {
	ctx, cancel := context.WithTimeout(ctx, resetOneshotTimeout)
	defer cancel()
	bin := t.Binary
	if bin == "" {
		bin = "codex"
	}
	// Operator: a disposable codex app-server, same binary as the agent's.
	cmd := procx.Spawn(ctx, procx.Operator, bin, appServerArgs("", "", "", "")...)
	cmd.Env = environ()
	for k, v := range t.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("codex one-shot: stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("codex one-shot: stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("codex one-shot: start: %w", err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()
	w := NewWriter(stdin)
	id := int64(0)
	call := func(method string, params any) (json.RawMessage, error) {
		id++
		if err := w.sendRequest(method, params, id); err != nil {
			return nil, err
		}
		// One request at a time, each sent after the last reply: a scanner
		// per call can only drop notifications.
		return readRPCResult(ctx, stdout, id)
	}
	if _, err := call("initialize", initializeParams{ClientInfo: clientInfo{Name: "foci", Title: "Foci", Version: "usage-reset"}}); err != nil {
		return fmt.Errorf("codex one-shot: initialize: %w", err)
	}
	if err := w.sendNotification("initialized", struct{}{}); err != nil {
		return fmt.Errorf("codex one-shot: initialized: %w", err)
	}
	return fn(call)
}

// rateLimitsReadResponse is the reply to account/rateLimits/read.
type rateLimitsReadResponse struct {
	RateLimits          *rateLimitSnapshot           `json:"rateLimits"`
	RateLimitsByLimitID map[string]rateLimitSnapshot `json:"rateLimitsByLimitId"`
	ResetCredits        *rateLimitResetCredits       `json:"rateLimitResetCredits"`
}

func parseRateLimitsRead(raw json.RawMessage) (rateLimitsReadResponse, error) {
	var r rateLimitsReadResponse
	if err := json.Unmarshal(raw, &r); err != nil {
		return r, fmt.Errorf("malformed account/rateLimits/read response: %w", err)
	}
	return r, nil
}

// snapshots lists the reported buckets, each with its id.
func (r rateLimitsReadResponse) snapshots() []rateLimitSnapshot {
	if len(r.RateLimitsByLimitID) == 0 {
		if r.RateLimits == nil {
			return nil
		}
		return []rateLimitSnapshot{*r.RateLimits}
	}
	out := make([]rateLimitSnapshot, 0, len(r.RateLimitsByLimitID))
	for id, sn := range r.RateLimitsByLimitID {
		if sn.LimitID == "" {
			sn.LimitID = id
		}
		out = append(out, sn)
	}
	return out
}

// setResets keeps the resets of a read. A read that carries none (nil) says
// nothing about them, so it keeps the last ones.
func (s *rateLimitState) setResets(r *delegator.UsageResets) {
	if r == nil {
		return
	}
	s.mu.Lock()
	s.resets = r
	s.mu.Unlock()
}

// usageResets is the last reported resets; nil when none were reported.
func (s *rateLimitState) usageResets() *delegator.UsageResets {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resets
}
