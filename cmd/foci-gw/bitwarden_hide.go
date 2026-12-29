package main

import (
	"context"

	"foci/internal/bitwarden"
	"foci/internal/secrets"
	"foci/internal/tools/browser"
)

// bitwarden_hide.go puts what foci takes from the user's Bitwarden on the
// gateway's redaction list (#3584), before the browser tool has it. So the
// value is hidden in the output of every tool of every agent.

// hiddenVault is a vault whose secret values go on store's redaction list. A
// new call that hands out or takes a secret needs a method here, and every call
// a line in TestVaultCallsThatCarrySecrets. The other calls carry none: the
// master password reaches Approve only sealed, and Undo does not return the
// password it puts back (#3583).
type hiddenVault struct {
	browser.Vault
	store *secrets.Store
}

// hidingVault returns v with its secrets hidden by store; nil hides none.
func hidingVault(v browser.Vault, store *secrets.Store) browser.Vault {
	if store == nil {
		return v
	}
	return hiddenVault{v, store}
}

func (h hiddenVault) Fetch(ctx context.Context, u bitwarden.Use, id, grant string, parts ...bitwarden.Part) (bitwarden.Secrets, error) {
	s, err := h.Vault.Fetch(ctx, u, id, grant, parts...)
	if s.Login != nil {
		h.store.HidePassword(s.Login.Password)
		h.store.HideCode(s.Login.TOTP)
	}
	if s.Card != nil {
		h.store.HideCard(s.Card.Number, s.Card.Code, s.Card.ExpMonth, s.Card.ExpYear)
	}
	return s, err
}

func (h hiddenVault) Create(ctx context.Context, u bitwarden.Use, l bitwarden.NewLogin) (bitwarden.Item, error) {
	h.store.HidePassword(l.Password)
	return h.Vault.Create(ctx, u, l)
}

func (h hiddenVault) Change(ctx context.Context, u bitwarden.Use, id, grant string, ch bitwarden.Change) (bitwarden.Item, error) {
	if ch.Password != nil {
		h.store.HidePassword(*ch.Password)
	}
	return h.Vault.Change(ctx, u, id, grant, ch)
}
