package helper

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"foci/internal/bitwarden"
)

// kept.go keeps the sites of remembered logins signed in between browsers
// (#3574): one file per entry of rememberedFile, named by the entry's id.

const (
	keptPrefix = "kept-"
	// maxKeptTotal bounds one answer, under bitwarden.MaxMessage.
	maxKeptTotal = bitwarden.MaxMessage / 2
)

func keptFile(id string) string { return keptPrefix + id + ".json" }

// dropKept deletes what is kept for every login that is not in list.
func (s store) dropKept(list []bitwarden.Remembered) error {
	files, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	var errs []error
	for _, f := range files {
		if strings.HasPrefix(f.Name(), keptPrefix) && !slices.ContainsFunc(list, func(r bitwarden.Remembered) bool { return keptFile(r.ID) == f.Name() }) {
			errs = append(errs, os.Remove(filepath.Join(s.dir, f.Name())))
		}
	}
	return errors.Join(errs...)
}

func (v *Vault) keep(k *bitwarden.Kept) error {
	if k == nil || len(k.State) == 0 {
		return invalid("nothing to keep")
	}
	if len(k.State) > bitwarden.MaxKeptState {
		return invalid("the site stores too much to be kept (%d bytes)", len(k.State))
	}
	list, err := v.store.remembered()
	if err != nil {
		return err
	}
	i := slices.IndexFunc(list, func(r bitwarden.Remembered) bool {
		return r.Agent == k.Agent && r.ItemID == k.ItemID && r.Site == k.Site
	})
	if i < 0 {
		return &bitwarden.Error{Kind: bitwarden.KindNotFound, Message: "the login is not remembered"}
	}
	save := *k
	save.Saved = time.Now().UTC()
	b, err := json.Marshal(save)
	if err != nil {
		return err
	}
	return v.store.write(keptFile(list[i].ID), b)
}

// kept returns what is kept for agent, the last saved first.
func (v *Vault) kept(agent string) ([]bitwarden.Kept, error) {
	list, err := v.store.remembered()
	if err != nil {
		return nil, err
	}
	var out []bitwarden.Kept
	for _, r := range list {
		if r.Agent != agent {
			continue
		}
		b, err := os.ReadFile(filepath.Join(v.store.dir, keptFile(r.ID)))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var k bitwarden.Kept
		if err == nil && json.Unmarshal(b, &k) != nil {
			// Not the JSON error: it can quote the file.
			err = fmt.Errorf("%s is damaged", keptFile(r.ID))
		}
		if err != nil {
			logger.Warnf("the sign-in kept for %q on %s cannot be read: %v", r.ItemName, r.Site, err)
			continue
		}
		out = append(out, k)
	}
	slices.SortFunc(out, func(a, b bitwarden.Kept) int { return b.Saved.Compare(a.Saved) })
	total := 0
	for i, k := range out {
		if total += len(k.State); total > maxKeptTotal {
			logger.Warnf("agent %s: too much is kept, so its %d oldest sites are left out", agent, len(out)-i)
			return out[:i], nil
		}
	}
	return out, nil
}
