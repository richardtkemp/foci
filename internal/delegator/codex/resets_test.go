package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/delegator"
)

// The reply of codex 0.179.0 on 2026-12-22, one reset held (id shortened).
const liveReadOneReset = `{"rateLimits":{"limitId":"codex","primary":{"usedPercent":0,"windowDurationMins":10080,"resetsAt":1798537740},"secondary":null,"planType":"self_serve_business_prolite","rateLimitReachedType":null},"rateLimitResetCredits":{"availableCount":1,"credits":[{"id":"RateLimitResetCredit_387c","resetType":"codexRateLimits","status":"available","grantedAt":1795673609,"expiresAt":1798265609,"title":"Full reset","description":"Thanks for using Codex!"}]}}`

const readNoResets = `{"rateLimits":{"limitId":"codex","primary":{"usedPercent":0,"windowDurationMins":10080,"resetsAt":1798537740}},"rateLimitResetCredits":{"availableCount":0,"credits":[]}}`

// TestQueryUsage_Resets: a read's banked resets reach UsageInfo and the usage
// history's report, and a read that carries none keeps the last ones.
func TestQueryUsage_Resets(t *testing.T) {
	reply := liveReadOneReset
	b := newStartableBackend(t, func(string, json.RawMessage, int64) (json.RawMessage, error) {
		return json.RawMessage(reply), nil
	})
	poolAs(t, t.Name(), b)
	isolateRateLimits(t, t.Name())
	var reported *delegator.UsageResets
	b.SetUsageSink(func(r delegator.UsageReport) { reported = r.Resets })

	if _, err := b.readRateLimits(delegator.UsageSourceCodexRead); err != nil {
		t.Fatal(err)
	}
	if reported == nil || reported.Available != 1 {
		t.Fatalf("reported resets = %+v, want one", reported)
	}
	reply = strings.Replace(liveReadOneReset, `"rateLimitResetCredits"`, `"other"`, 1)
	info, err := QueryUsage(context.Background(), t.Name())
	if err != nil {
		t.Fatal(err)
	}
	r := info.Resets
	if r == nil || r.Available != 1 || len(r.Credits) != 1 {
		t.Fatalf("resets = %+v, want the one last reported", r)
	}
	if c := r.Credits[0]; c.ID != "RateLimitResetCredit_387c" || !c.ExpiresAt.Equal(time.Unix(1798265609, 0)) || c.Title != "Full reset" {
		t.Errorf("credit = %+v", c)
	}
}

// TestRedeemReset_RunningServer: the redeem names the credit, repeats with
// the same idempotency key, maps each outcome, and returns the usage read
// after it, with the used reset gone.
func TestRedeemReset_RunningServer(t *testing.T) {
	var keys []string
	outcome := "reset"
	b := newStartableBackend(t, func(method string, params json.RawMessage, _ int64) (json.RawMessage, error) {
		if method == "account/rateLimits/read" {
			return json.RawMessage(readNoResets), nil
		}
		if method != "account/rateLimitResetCredit/consume" {
			t.Errorf("method = %q", method)
		}
		var p struct{ IdempotencyKey, CreditID string }
		if err := json.Unmarshal(params, &p); err != nil || p.CreditID != "c1" {
			t.Errorf("params = %s (%v), want creditId c1", params, err)
		}
		keys = append(keys, p.IdempotencyKey)
		return json.RawMessage(`{"outcome":"` + outcome + `"}`), nil
	})
	poolAs(t, t.Name(), b)
	isolateRateLimits(t, t.Name())
	tgt := delegator.UsageTarget{AgentID: t.Name()}
	for wire, want := range map[string]delegator.ResetOutcome{
		"reset": delegator.ResetDone, "nothingToReset": delegator.ResetNotNeeded,
		"noCredit": delegator.ResetNone, "alreadyRedeemed": delegator.ResetRepeated,
	} {
		outcome = wire
		got, info, err := RedeemReset(context.Background(), tgt, "c1")
		if err != nil || got != want {
			t.Errorf("%s: outcome %q, err %v; want %q", wire, got, err, want)
		}
		if info == nil || !info.FreshRead() || info.Resets == nil || info.Resets.Available != 0 {
			t.Errorf("%s: usage after = %+v, want a fresh read with no resets", wire, info)
		}
	}
	for _, k := range keys {
		if k == "" || k != keys[0] {
			t.Fatalf("idempotency keys = %v, want one non-empty key for one credit", keys)
		}
	}
	if resetKey("c2") == keys[0] {
		t.Error("two credits share an idempotency key")
	}
	if resetKey("") == resetKey("") {
		t.Error("two redeems of an unnamed credit share a key: the second would do nothing")
	}
	outcome = "somethingNew"
	if _, _, err := RedeemReset(context.Background(), tgt, "c1"); err == nil {
		t.Error("an unknown outcome was not an error")
	}
}

// TestRedeemReset_ReadFailureKeepsOutcome: a failed read after the redeem
// does not hide that the reset was used; a failed redeem is an error.
func TestRedeemReset_ReadFailureKeepsOutcome(t *testing.T) {
	failConsume := false
	b := newStartableBackend(t, func(method string, _ json.RawMessage, _ int64) (json.RawMessage, error) {
		if method == "account/rateLimits/read" || failConsume {
			return nil, rpcErrorReply{code: -32600, message: "nope"}
		}
		return json.RawMessage(`{"outcome":"reset"}`), nil
	})
	poolAs(t, t.Name(), b)
	isolateRateLimits(t, t.Name())
	tgt := delegator.UsageTarget{AgentID: t.Name()}
	if got, info, err := RedeemReset(context.Background(), tgt, "c1"); err != nil || got != delegator.ResetDone || info != nil {
		t.Errorf("got %q, %+v, %v; want the reset done and no usage", got, info, err)
	}
	failConsume = true
	if _, _, err := RedeemReset(context.Background(), tgt, "c1"); err == nil {
		t.Error("a refused redeem was not an error")
	}
}

// TestRedeemReset_NoRunningServer: with no app-server of the agent's running
// (a limit stopped it), the redeem launches one of its own, with the agent's
// binary and environment.
func TestRedeemReset_NoRunningServer(t *testing.T) {
	isolateRateLimits(t, t.Name())
	dir := t.TempDir()
	log := filepath.Join(dir, "requests")
	bin := filepath.Join(dir, "codex")
	script := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >> "$RESET_TEST_LOG"
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"initialize"'*) printf '{"id":%s,"result":{}}\n{"method":"noise","params":{}}\n' "$id" ;;
    *resetCredit*|*rateLimitResetCredit/consume*) printf '{"id":%s,"result":{"outcome":"reset"}}\n' "$id" ;;
    *rateLimits/read*) printf '{"id":%s,"result":%s}\n' "$id" '` + readNoResets + `' ;;
  esac
done
`
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // G306: a test executable
		t.Fatal(err)
	}
	got, info, err := RedeemReset(context.Background(), delegator.UsageTarget{
		AgentID: t.Name(), Binary: bin, Env: map[string]string{"RESET_TEST_LOG": log},
	}, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got != delegator.ResetDone || info == nil || !info.FreshRead() {
		t.Errorf("got %q, %+v; want the reset done and a fresh read", got, info)
	}
	sent, err := os.ReadFile(log) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(sent), "rateLimitResetCredit/consume"); n != 1 || !strings.Contains(string(sent), resetKey("c1")) {
		t.Errorf("redeem sent %d times, want once with the credit's key:\n%s", n, sent)
	}
	if _, _, err := RedeemReset(context.Background(), delegator.UsageTarget{AgentID: t.Name(), Binary: filepath.Join(dir, "missing")}, "c1"); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("missing binary: err = %v, want the launch failure", err)
	}
}
