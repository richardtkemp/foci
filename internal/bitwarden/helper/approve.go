package helper

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"foci/internal/bitwarden"
	"foci/internal/signed"
)

// approve.go decides what the user allowed (#3583). It trusts the signature of
// a registered device over a statement made here, and nothing the caller says.

const (
	// maxPending bounds the statements that wait. The oldest goes first.
	maxPending = 50
	// Bounds of Ask.Wait.
	defaultWait = 30 * time.Minute
	maxWait     = 24 * time.Hour
	// grantLife is how long the parts of an approved login can be fetched, and
	// how long an approved change can be undone.
	grantLife = 30 * time.Minute
	// enterLife is how long an entered account waits for its two-step code.
	enterLife = 10 * time.Minute
)

// pending is a statement nobody has signed yet.
type pending struct {
	st    bitwarden.Statement
	text  string // st as it was sent: this is what is signed
	until time.Time
	made  time.Time
	pake  *signed.Pake // register
}

// grant is an approval that is in use.
type grant struct {
	st      bitwarden.Statement
	until   time.Time
	given   []bitwarden.Part
	changed bool
	old     *string // the password before the change, until it is undone
}

// entered is an account whose server asked for a two-step code.
type entered struct {
	account bitwarden.Entered
	server  string
	until   time.Time
}

// approvals is what is under way. It is only in memory: after a restart the
// user is asked again.
type approvals struct {
	pending map[string]*pending
	grants  map[string]*grant
	entered *entered
}

func (a *approvals) clear() {
	*a = approvals{pending: map[string]*pending{}, grants: map[string]*grant{}}
}

func (a *approvals) expire() {
	now := time.Now()
	for id, p := range a.pending {
		if now.After(p.until) {
			delete(a.pending, id)
		}
	}
	for id, g := range a.grants {
		if now.After(g.until) {
			delete(a.grants, id)
		}
	}
	if a.entered != nil && now.After(a.entered.until) {
		a.entered = nil
	}
}

// ask makes the statement for q.
func (v *Vault) ask(ctx context.Context, q *bitwarden.Ask) (string, error) {
	if q == nil {
		return "", invalid("nothing is asked")
	}
	dev, err := v.store.devices()
	if err != nil {
		return "", err
	}
	host, _ := os.Hostname() // without it the dialog has one line less
	p := &pending{st: bitwarden.Statement{V: bitwarden.StatementVersion, ID: randomID(), Host: host,
		Helper: base64.StdEncoding.EncodeToString(v.key.PublicKey().Bytes()), Devices: dev.ids(), Action: q.Action}}
	st := &p.st
	// Without an account and without a device there is nothing to protect.
	first := v.acct == nil && len(dev.List) == 0
	if !first && len(dev.List) == 0 && q.Action != bitwarden.ActionRegister {
		return "", &bitwarden.Error{Kind: bitwarden.KindNoDevice, Message: "no device is registered to approve Bitwarden requests: the user has to send /bitwarden register in the foci app, on the device that will approve"}
	}
	if v.acct == nil && !slices.Contains([]bitwarden.Action{bitwarden.ActionSetup, bitwarden.ActionSetupCode}, q.Action) {
		return "", notSetUp()
	}
	if v.acct != nil {
		st.Server = v.acct.Server
	}
	switch q.Action {
	case bitwarden.ActionLogin, bitwarden.ActionChangePassword, bitwarden.ActionCard:
		st.Server = ""
		err = v.askForAgent(ctx, st, q)
	case bitwarden.ActionConfirm:
		st.Server = ""
		err = v.askConfirm(ctx, st, dev)
	case bitwarden.ActionSetup:
		st.Server = q.Server
		if err := bitwarden.CheckServerURL(q.Server); err != nil {
			return "", invalid("%v", err)
		}
	case bitwarden.ActionSetupCode:
		if v.approvals.entered == nil {
			return "", notApproved("no set-up waits for a code: start it again")
		}
		st.Server = v.approvals.entered.server
	case bitwarden.ActionRemove:
	case bitwarden.ActionRegister:
		st.Devices = nil
		if err := dev.tooManyWrong(); err != nil {
			return "", err
		}
		if p.pake, err = signed.NewPake(v.acct.Password); err == nil {
			st.Pake = base64.StdEncoding.EncodeToString(p.pake.Share())
		}
	case bitwarden.ActionRemoveDevice:
		st.Server = ""
		i := dev.byID(q.DeviceID)
		if i < 0 {
			return "", &bitwarden.Error{Kind: bitwarden.KindNotFound, Message: "no registered device has the id " + q.DeviceID}
		}
		st.Device = &bitwarden.StatedDevice{ID: q.DeviceID, Name: dev.List[i].Name}
	default:
		err = invalid("unknown action %q", q.Action)
	}
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(st)
	if err != nil {
		return "", err
	}
	wait := q.Wait
	if wait <= 0 {
		wait = defaultWait
	}
	p.text, p.made = string(b), time.Now()
	p.until = p.made.Add(min(wait, maxWait))
	if len(v.approvals.pending) >= maxPending {
		oldest := ""
		for id, x := range v.approvals.pending {
			if oldest == "" || x.made.Before(v.approvals.pending[oldest].made) {
				oldest = id
			}
		}
		delete(v.approvals.pending, oldest)
	}
	v.approvals.pending[st.ID] = p
	return p.text, nil
}

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// askForAgent fills in a request of an agent. What it says about the item
// comes from the vault.
func (v *Vault) askForAgent(ctx context.Context, st *bitwarden.Statement, q *bitwarden.Ask) error {
	if q.Agent == "" || q.Site == "" || !shows(q.Site, q.SiteKey) {
		return invalid("a request needs an agent and a site")
	}
	r, _, err := v.item(ctx, q.ItemID, askMaxAge)
	if err != nil {
		return err
	}
	st.Agent, st.Site, st.SiteKey = q.Agent, q.Site, q.SiteKey
	st.Item = &bitwarden.StatedItem{ID: r.ID, Name: r.Name}
	if q.Action != bitwarden.ActionCard {
		if r.Login == nil {
			return invalid("the item is not a login")
		}
		st.Item.Username = r.Login.Username
		if q.Action == bitwarden.ActionLogin {
			st.Code, st.AlwaysAsk = r.Login.TOTP != "", !v.remembers
		}
		return nil
	}
	switch {
	case r.Card == nil:
		return invalid("the item is not a card")
	case len(q.Fills) == 0 || strings.TrimSpace(q.Deliver) == "":
		return invalid("a card needs what is filled in, and the delivery address")
	case q.Picture == nil || !sha256Hex.MatchString(q.Picture.SHA256):
		return invalid("a card needs a picture of the page")
	}
	st.Fills, st.Deliver, st.Picture, st.Cut = q.Fills, q.Deliver, q.Picture, q.Cut
	return nil
}

// shows reports whether site, which the user reads, names every site that key
// is for.
func shows(site, key string) bool {
	for k := range strings.SplitSeq(key, " + ") {
		if k = strings.TrimPrefix(k, "http://"); k == "" || !strings.Contains(site, k) {
			return false
		}
	}
	return true
}

// askConfirm lists the entries that sleep, as the vault has their items now.
func (v *Vault) askConfirm(ctx context.Context, st *bitwarden.Statement, dev devices) error {
	if !v.remembers {
		return errors.New("foci asks for every login on this host")
	}
	list, err := v.store.remembered()
	if err != nil {
		return err
	}
	if err := v.refresh(ctx); err != nil {
		return err
	}
	items, err := v.list(ctx)
	if err != nil {
		return err
	}
	for _, e := range list {
		i := slices.IndexFunc(items, func(r rawItem) bool { return r.ID == e.ItemID && r.Login != nil })
		if i >= 0 && !e.awake(dev) {
			st.Logins = append(st.Logins, bitwarden.StatedLogin{Agent: e.Agent, ItemID: e.ItemID, Name: items[i].Name, Username: items[i].Login.Username, SiteKey: e.Site})
		}
	}
	if len(st.Logins) == 0 {
		return &bitwarden.Error{Kind: bitwarden.KindNotFound, Message: "no remembered login waits to be confirmed"}
	}
	return nil
}

// approve takes the answer to the statement id and does what it allows.
func (v *Vault) approve(ctx context.Context, id string, a *signed.Answer) (*bitwarden.Approved, error) {
	p := v.approvals.pending[id]
	if p == nil || a == nil {
		return nil, notApproved("the request is over or was answered before")
	}
	if err := a.Verify(p.text); err != nil {
		return nil, notApproved("%v", err)
	}
	dev, err := v.store.devices()
	if err != nil {
		return nil, err
	}
	// The two cases where the key may be new. Each has its own proof.
	first := v.acct == nil && len(dev.List) == 0 && slices.Contains([]bitwarden.Action{bitwarden.ActionSetup, bitwarden.ActionSetupCode}, p.st.Action)
	if !dev.has(a.Key) && !first && p.st.Action != bitwarden.ActionRegister {
		return nil, notApproved("the device that answered is not registered: send /bitwarden register on it")
	}
	// From here the statement is used up, also when what follows fails.
	delete(v.approvals.pending, id)
	logger.Infof("approved: %s agent=%q site=%q key=%s", p.st.Action, p.st.Agent, p.st.SiteKey, signed.KeyID(a.Key))
	out := &bitwarden.Approved{}
	switch p.st.Action {
	case bitwarden.ActionLogin, bitwarden.ActionChangePassword, bitwarden.ActionCard:
		v.approvals.grants[id] = &grant{st: p.st, until: time.Now().Add(grantLife)}
		if remembers(p.st, a.Body) {
			if err := v.remember(p, a); err != nil {
				out.NotRemembered = err.Error()
			} else {
				out.Remembered = true
			}
		}
		return out, nil
	case bitwarden.ActionConfirm:
		return out, v.confirm(p, a, dev)
	case bitwarden.ActionSetup, bitwarden.ActionSetupCode:
		return out, v.enter(ctx, p, a, dev, first)
	case bitwarden.ActionRemove:
		return out, v.remove()
	case bitwarden.ActionRegister:
		out.Confirm, err = v.register(p, a, dev)
		return out, err
	case bitwarden.ActionRemoveDevice:
		if i := dev.byID(p.st.Device.ID); i >= 0 {
			dev.List = slices.Delete(dev.List, i, i+1)
		}
		return out, v.store.saveDevices(dev)
	}
	return nil, invalid("unknown action %q", p.st.Action)
}

// register adds the device that answered, if its user knows the master
// password.
func (v *Vault) register(p *pending, a *signed.Answer, dev devices) (string, error) {
	if err := dev.tooManyWrong(); err != nil { // others were tried since the ask
		return "", err
	}
	var body bitwarden.RegisterBody
	if err := json.Unmarshal([]byte(a.Body), &body); err != nil {
		return "", invalid("the registration cannot be read")
	}
	share, err1 := base64.StdEncoding.DecodeString(body.Pake)
	confirm, err2 := base64.StdEncoding.DecodeString(a.Confirm)
	if err := errors.Join(err1, err2); err != nil {
		return "", invalid("the registration cannot be read")
	}
	own, err := p.pake.Finish(share, confirm, signed.Bound(p.text, *a))
	if errors.Is(err, signed.ErrPassword) {
		dev.Wrong = append(dev.Wrong, time.Now().UTC())
		logger.Warnf("a device was not registered: the master password was wrong (%d in the last hour)", len(dev.Wrong))
		if err := v.store.saveDevices(dev); err != nil {
			return "", err
		}
		return "", &bitwarden.Error{Kind: bitwarden.KindBadLogin, Message: "that is not the master password foci has"}
	}
	if err != nil {
		return "", err
	}
	if i := dev.byID(body.Replaces); i >= 0 {
		dev.List = slices.Delete(dev.List, i, i+1)
	}
	dev.add(a.Key, body.Name)
	dev.Wrong = nil
	if err := v.store.saveDevices(dev); err != nil {
		return "", err
	}
	logger.Infof("the device %q is registered: key %s", deviceName(body.Name), signed.KeyID(a.Key))
	return base64.StdEncoding.EncodeToString(own), nil
}

// enter sets the account up with what the user typed on the device. first: the
// device is registered with it.
func (v *Vault) enter(ctx context.Context, p *pending, a *signed.Answer, dev devices, first bool) error {
	var body bitwarden.SealedBody
	if err := json.Unmarshal([]byte(a.Body), &body); err != nil {
		return invalid("the entered values cannot be read")
	}
	plain, err := signed.Open(v.key, p.text, body.Sealed)
	if err != nil {
		return invalid("%v", err)
	}
	var e bitwarden.Entered
	if json.Unmarshal(plain, &e) != nil || e.Key != a.Key {
		return invalid("the entered values cannot be read")
	}
	if p.st.Action == bitwarden.ActionSetupCode {
		have := v.approvals.entered
		if have == nil || have.account.Key != a.Key || have.server != p.st.Server {
			return notApproved("the set-up was started on another device, or is over: start it again")
		}
		code := e.Code
		e = have.account
		e.Code = code
	}
	v.approvals.entered = nil
	var add *devices
	if first {
		dev.add(e.Key, e.Name)
		add = &dev
	}
	err = v.setup(ctx, newAccount{server: p.st.Server, email: e.Email, password: e.Password, code: e.Code, devices: add})
	if k := bitwarden.KindOf(err); k == bitwarden.KindNeedsCode || k == bitwarden.KindBadCode {
		v.approvals.entered = &entered{account: e, server: p.st.Server, until: time.Now().Add(enterLife)}
	}
	return err
}

// useGrant returns the approval id if it is for this action, agent, item and
// site. An empty site is not compared.
func (v *Vault) useGrant(id string, action bitwarden.Action, agent, itemID, site string) (*grant, error) {
	g := v.approvals.grants[id]
	if g == nil {
		return nil, notApproved("the approval is over: ask the user again")
	}
	if g.st.Action != action || g.st.Agent != agent || g.st.Item.ID != itemID || (site != "" && g.st.SiteKey != site) {
		return nil, notApproved("the user approved something else")
	}
	return g, nil
}

// same is an error when the item is not any more what the user was shown.
func (g *grant) same(r rawItem) error {
	if r.Name != g.st.Item.Name || (r.Login != nil && r.Login.Username != g.st.Item.Username) {
		return notApproved("the item changed after the user approved: ask again")
	}
	return nil
}

func randomID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return hex.EncodeToString(b[:])
}
