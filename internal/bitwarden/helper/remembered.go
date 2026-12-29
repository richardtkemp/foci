package helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"foci/internal/bitwarden"
)

// rememberedFile, in the state directory, lists the logins the user allowed an
// agent to use without asking (#3571).
const rememberedFile = "remembered.json"

func (s store) remembered() ([]bitwarden.Remembered, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, rememberedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []bitwarden.Remembered
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", rememberedFile, err)
	}
	return list, nil
}

// saveRemembered makes list what is remembered. What was kept for any other
// login goes first: it must never outlast the user's permission.
func (s store) saveRemembered(list []bitwarden.Remembered) error {
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	if err := s.dropKept(list); err != nil {
		return err
	}
	return s.write(rememberedFile, b)
}

// remember adds r, once per agent, item and site.
func (v *Vault) remember(r *bitwarden.Remembered) ([]bitwarden.Remembered, error) {
	if r == nil || r.Agent == "" || r.Site == "" || !itemID.MatchString(r.ItemID) {
		return nil, invalid("a remembered login needs an agent, an item and a site")
	}
	list, err := v.store.remembered()
	if err != nil {
		return nil, err
	}
	for _, have := range list {
		if have.Agent == r.Agent && have.ItemID == r.ItemID && have.Site == r.Site {
			return []bitwarden.Remembered{have}, nil
		}
	}
	add := *r
	add.ID, add.Since = randomHex()[:6], time.Now().UTC()
	for slices.ContainsFunc(list, func(have bitwarden.Remembered) bool { return have.ID == add.ID }) {
		add.ID = randomHex()[:6]
	}
	return []bitwarden.Remembered{add}, v.store.saveRemembered(append(list, add))
}

func (v *Vault) forget(id string) ([]bitwarden.Remembered, error) {
	list, err := v.store.remembered()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(list, func(r bitwarden.Remembered) bool { return r.ID == id })
	if i < 0 {
		return nil, &bitwarden.Error{Kind: bitwarden.KindNotFound, Message: fmt.Sprintf("nothing is remembered as %q", id)}
	}
	gone := list[i]
	return []bitwarden.Remembered{gone}, v.store.saveRemembered(slices.Delete(list, i, i+1))
}

// forgetItem drops every entry of an item.
func (v *Vault) forgetItem(id string) error {
	list, err := v.store.remembered()
	if err != nil {
		return err
	}
	left := slices.DeleteFunc(slices.Clone(list), func(r bitwarden.Remembered) bool { return r.ItemID == id })
	if len(left) == len(list) {
		return nil
	}
	return v.store.saveRemembered(left)
}
