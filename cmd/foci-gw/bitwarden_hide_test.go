package main

import (
	"context"
	"testing"

	"foci/internal/bitwarden"
	"foci/internal/secrets"
	"foci/internal/tools/browser"
)

// oneItemVault has one item that is a login and a card.
type oneItemVault struct{ browser.Vault }

func (oneItemVault) Fetch(context.Context, bitwarden.Use, string) (bitwarden.Secrets, error) {
	return bitwarden.Secrets{Login: &bitwarden.Login{Username: "dick", Password: "fetched-pass", TOTP: "135790"},
		Card: &bitwarden.Card{Number: "4242424242424242", Code: "123", ExpMonth: "3", ExpYear: "2029"}}, nil
}

func (oneItemVault) Create(context.Context, bitwarden.Use, bitwarden.NewLogin) (bitwarden.Item, error) {
	return bitwarden.Item{}, nil
}

func (oneItemVault) Change(context.Context, bitwarden.Use, string, bitwarden.Change) (bitwarden.Item, error) {
	return bitwarden.Item{}, nil
}

// Each secret that comes out of the vault, or goes in, is on the gateway's
// redaction list, also when the vault refuses what goes in.
func TestVaultSecretsGoOnTheRedactionList(t *testing.T) {
	store, err := secrets.Load("/nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	v, ctx, use := hidingVault(oneItemVault{}, store), context.Background(), bitwarden.Use{}
	changed := "changed-pass"
	for _, c := range []struct {
		call func()
		text string
	}{
		{func() { _, _ = v.Fetch(ctx, use, "x") }, "fetched-pass 135790 4242 4242 4242 4242 cvc 123 exp 03/29"},
		{func() { _, _ = v.Create(ctx, use, bitwarden.NewLogin{Password: "created-pass"}) }, "created-pass"},
		{func() { _, _ = v.Change(ctx, use, "x", bitwarden.Change{Password: &changed}) }, changed},
	} {
		if got := store.Redact(c.text); got != c.text {
			t.Fatalf("premise: %q is hidden already", c.text)
		}
		c.call()
		want := "[REDACTED]"
		if len(c.text) > 20 {
			want = "[REDACTED] [REDACTED] [REDACTED] cvc [REDACTED] exp [REDACTED]"
		}
		if got := store.Redact(c.text); got != want {
			t.Errorf("after the call: %q, want %q", got, want)
		}
	}
	if got := store.Redact("dick"); got != "dick" {
		t.Errorf("the username is hidden: %q", got)
	}
}
