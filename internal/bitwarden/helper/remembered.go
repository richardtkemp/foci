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
	"foci/internal/signed"
)

// rememberedFile, in the state directory, lists the logins an agent may use
// without asking (#3571).
const rememberedFile = "remembered.json"

// madeWindow is how long an agent may still change, or throw away, a login it
// made: a sign-up can need another try. After that the login is the user's.
const madeWindow = time.Hour

// entry is one standing permission and why it holds (#3583): the user signed
// it, or the agent made the login itself. One with neither is from before
// devices signed.
type entry struct {
	bitwarden.Remembered
	Made  bool   `json:"made,omitempty"`
	Proof *proof `json:"proof,omitempty"`
}

// proof is the statement the user signed, and the answer.
type proof struct {
	Statement string        `json:"statement"`
	Answer    signed.Answer `json:"answer"`
}

// holds reports whether e lets its agent use the login now. Where nothing is
// remembered, what the user signed before that sleeps: any program could use it.
func (v *Vault) holds(e entry, dev devices) bool {
	return (v.remembers || e.Made) && e.awake(dev)
}

// awake reports whether e's own reason counts now. It checks the signature anew each time,
// against the devices that are registered now.
func (e entry) awake(dev devices) bool {
	if e.Made {
		return true
	}
	if e.Proof == nil || !dev.has(e.Proof.Answer.Key) || e.Proof.Answer.Verify(e.Proof.Statement) != nil {
		return false
	}
	var st bitwarden.Statement
	if json.Unmarshal([]byte(e.Proof.Statement), &st) != nil {
		return false
	}
	if remembers(st, e.Proof.Answer.Body) {
		return st.Agent == e.Agent && st.Item.ID == e.ItemID && st.SiteKey == e.Site
	}
	return st.Action == bitwarden.ActionConfirm && slices.ContainsFunc(st.Logins, func(l bitwarden.StatedLogin) bool {
		return l.Agent == e.Agent && l.ItemID == e.ItemID && l.SiteKey == e.Site
	})
}

// remembers reports whether body answers st with "do not ask again".
func remembers(st bitwarden.Statement, body string) bool {
	var b bitwarden.LoginBody
	return st.Action == bitwarden.ActionLogin && st.Item != nil && json.Unmarshal([]byte(body), &b) == nil && b.Remember
}

func (s store) remembered() ([]entry, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, rememberedFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var list []entry
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", rememberedFile, err)
	}
	return list, nil
}

// saveRemembered makes list what is remembered. What was kept for any other
// login goes first: it must never outlast the user's permission.
func (s store) saveRemembered(list []entry) error {
	b, err := json.Marshal(list)
	if err != nil {
		return err
	}
	if err := s.dropKept(list); err != nil {
		return err
	}
	return s.write(rememberedFile, b)
}

// listRemembered is the answer to OpRemembered.
func (v *Vault) listRemembered() ([]bitwarden.Remembered, error) {
	list, err := v.store.remembered()
	if err != nil {
		return nil, err
	}
	dev, err := v.store.devices()
	if err != nil {
		return nil, err
	}
	var out []bitwarden.Remembered
	for _, e := range list {
		r := e.Remembered
		r.Asleep = !v.holds(e, dev)
		out = append(out, r)
	}
	return out, nil
}

// allowed returns the entry that lets agent use the item on site, or nil.
func (v *Vault) allowed(agent, itemID, site string) (*entry, error) {
	list, err := v.store.remembered()
	if err != nil {
		return nil, err
	}
	dev, err := v.store.devices()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(list, func(e entry) bool { return e.is(agent, itemID, site) && v.holds(e, dev) })
	if i < 0 {
		return nil, nil
	}
	return &list[i], nil
}

func (e entry) is(agent, itemID, site string) bool {
	return e.Agent == agent && e.ItemID == itemID && e.Site == site
}

// justMade is an error unless agent made the login a short time ago.
func (v *Vault) justMade(agent, itemID string) error {
	list, err := v.store.remembered()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(list, func(e entry) bool {
		return e.Made && e.Agent == agent && e.ItemID == itemID && time.Since(e.Since) < madeWindow
	}) {
		return notApproved("that needs the user's approval: only a login the agent made in the last hour can be changed without it")
	}
	return nil
}

// putEntry adds e, or gives the entry there is e's proof.
func (s store) putEntry(e entry) error {
	list, err := s.remembered()
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(list, func(have entry) bool { return have.is(e.Agent, e.ItemID, e.Site) }); i >= 0 {
		list[i].Proof, list[i].ItemName = e.Proof, e.ItemName
		return s.saveRemembered(list)
	}
	e.ID, e.Since = randomHex()[:6], time.Now().UTC()
	for slices.ContainsFunc(list, func(have entry) bool { return have.ID == e.ID }) {
		e.ID = randomHex()[:6]
	}
	return s.saveRemembered(append(list, e))
}

// remember keeps the permission the user signed with "do not ask again".
func (v *Vault) remember(p *pending, a *signed.Answer) error {
	if !v.remembers {
		return errors.New("foci asks for every login on this host")
	}
	return v.store.putEntry(entry{
		Remembered: bitwarden.Remembered{Agent: p.st.Agent, ItemID: p.st.Item.ID, ItemName: p.st.Item.Name, Site: p.st.SiteKey},
		Proof:      &proof{Statement: p.text, Answer: *a},
	})
}

// confirm wakes the entries the statement lists.
func (v *Vault) confirm(p *pending, a *signed.Answer, dev devices) error {
	list, err := v.store.remembered()
	if err != nil {
		return err
	}
	for i := range list {
		with := list[i]
		with.Proof = &proof{Statement: p.text, Answer: *a}
		if !list[i].awake(dev) && with.awake(dev) {
			list[i] = with
		}
	}
	return v.store.saveRemembered(list)
}

func (v *Vault) forget(id string) ([]bitwarden.Remembered, error) {
	list, err := v.store.remembered()
	if err != nil {
		return nil, err
	}
	i := slices.IndexFunc(list, func(r entry) bool { return r.ID == id })
	if i < 0 {
		return nil, &bitwarden.Error{Kind: bitwarden.KindNotFound, Message: fmt.Sprintf("nothing is remembered as %q", id)}
	}
	gone := list[i].Remembered
	return []bitwarden.Remembered{gone}, v.store.saveRemembered(slices.Delete(list, i, i+1))
}

// forgetItem drops every entry of an item.
func (v *Vault) forgetItem(id string) error {
	list, err := v.store.remembered()
	if err != nil {
		return err
	}
	left := slices.DeleteFunc(slices.Clone(list), func(r entry) bool { return r.ItemID == id })
	if len(left) == len(list) {
		return nil
	}
	return v.store.saveRemembered(left)
}
