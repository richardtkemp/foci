// Package bitwarden is the gateway's side of the user's Bitwarden vault (#3570).
//
// The gateway holds neither the master password nor the vault key: it runs as
// the same system user as every agent. A separate helper (cmd/foci-bitwarden,
// internal/bitwarden/helper) runs as its own system user, holds both, and
// alone runs the `bw` tool. It answers on a Unix socket.
//
// On Linux only the foci-secrets group can open the socket; the gateway is in
// that group and drops it from every process it starts (internal/procx), so an
// agent's shell cannot connect. On macOS (#3585) any process of the user can:
// there the user's signature (approval.go) is all that guards a login.
//
// This file is the protocol both sides speak: one JSON request and one JSON
// response per connection. approval.go is the part of it that the user's device
// signs, client.go the gateway's API, setup.go the dialogs that are not an
// agent's.
package bitwarden

import (
	"encoding/json"
	"errors"
	"runtime"
	"time"

	"foci/internal/signed"
)

// Where the helper listens: a place no agent can write to, so that none can
// answer in its stead.
const (
	linuxSocket = "/run/foci-bitwarden.sock"                // deploy/foci-bitwarden.socket.tmpl
	macSocket   = "/Library/foci-bitwarden/run/helper.sock" // scripts/macos-bitwarden.sh
)

// SocketPath is the helper's socket on this host.
func SocketPath() string {
	if runtime.GOOS == "darwin" {
		return macSocket
	}
	return linuxSocket
}

// MaxMessage bounds one request or response on the socket, in bytes.
const MaxMessage = 8 << 20

// Op names a request.
type Op string

// Ops. The comment says what each demands (#3583).
const (
	OpStatus  Op = "status"  // nothing: gives no secret
	OpFind    Op = "find"    // nothing: gives no secret
	OpAddress Op = "address" // nothing: the user's name and address, no numbers of documents
	OpAsk     Op = "ask"     // nothing: makes the statement for the user to sign
	OpApprove Op = "approve" // the signature for one statement, once
	OpFetch   Op = "fetch"   // an approval, or for a login a standing permission
	OpCreate  Op = "create"  // nothing: the secret is the caller's own
	OpChange  Op = "change"  // an approval, or that the agent just made the login
	OpUndo    Op = "undo"    // the approval of the change it takes back
	OpTrash   Op = "trash"   // that the agent just made the login
	// The logins agents may use without asking (#3571). There is no call that
	// adds one: that takes a signature, or a create.
	OpRemembered Op = "remembered" // nothing: gives no secret
	OpForget     Op = "forget"     // nothing: it only takes a permission away
	// What keeps a remembered login signed in (#3574).
	OpKeep Op = "keep" // a standing permission
	OpKept Op = "kept" // a standing permission, for each site
	// OpRegister records the connecting process as the genuine gateway on macOS
	// (#3597). It gives no secret and takes nothing: the helper reads the pid and
	// pid-version from the kernel and persists them. The helper handles it before
	// the vault, so the vault never sees it.
	OpRegister Op = "register"
)

// Request is one call to the helper. Only the fields of its Op are set.
type Request struct {
	Op     Op             `json:"op"`
	Ask    *Ask           `json:"ask,omitempty"`
	ID     string         `json:"id,omitempty"` // approve: the statement; address, change, trash: the item; forget: the entry
	Answer *signed.Answer `json:"answer,omitempty"`
	Query  *Query         `json:"query,omitempty"`
	Fetch  *Fetch         `json:"fetch,omitempty"`
	Login  *NewLogin      `json:"login,omitempty"`
	Change *Change        `json:"change,omitempty"`
	Grant  string         `json:"grant,omitempty"` // change, undo
	Keep   *Kept          `json:"keep,omitempty"`
	Agent  string         `json:"agent,omitempty"` // change, trash, kept
}

// Response is the helper's answer: Error, or the fields of the Op.
type Response struct {
	Error     *Error    `json:"error,omitempty"`
	Status    *Status   `json:"status,omitempty"`
	Items     []Item    `json:"items,omitempty"`     // find
	Identity  *Identity `json:"identity,omitempty"`  // address
	Statement string    `json:"statement,omitempty"` // ask
	Approved  *Approved `json:"approved,omitempty"`  // approve
	Item      *Item     `json:"item,omitempty"`      // create, change, undo, trash
	Secrets   *Secrets  `json:"secrets,omitempty"`   // fetch

	Remembered []Remembered `json:"remembered,omitempty"` // remembered, forget
	Kept       []Kept       `json:"kept,omitempty"`       // kept
}

// Remembered is one login an agent may use on one site without asking. The
// helper keeps the list with the user's signature for each entry, and checks it
// at each use.
type Remembered struct {
	ID       string    `json:"id"` // given by the helper; names the entry for OpForget
	Agent    string    `json:"agent"`
	ItemID   string    `json:"itemId"`
	ItemName string    `json:"itemName"` // as it was when remembered
	Site     string    `json:"site"`
	Since    time.Time `json:"since"`
	// Asleep: no registered device has signed it, so it is not used. It is from
	// before devices signed, or its device was removed. ActionConfirm wakes it.
	Asleep bool `json:"asleep,omitempty"`
}

// Kept is what a browser holds of one remembered login's site: its cookies and
// stored data, which are the site's sign-in. The browser tool writes and reads
// State. The helper keeps it with the remembered login, so that it goes when
// that goes, and because an agent could read a file of the gateway's user.
type Kept struct {
	Agent  string          `json:"agent"`
	ItemID string          `json:"itemId"`
	Site   string          `json:"site"`
	Saved  time.Time       `json:"saved"` // set by the helper
	State  json.RawMessage `json:"state"`
}

// MaxKeptState bounds one Kept.State, in bytes.
const MaxKeptState = 1 << 20

// Status is the helper's state. Problem is set when the vault is set up but
// cannot be used now.
type Status struct {
	SetUp   bool     `json:"setUp"`
	Server  string   `json:"server,omitempty"`
	Problem *Error   `json:"problem,omitempty"`
	Devices []Device `json:"devices,omitempty"` // those that can approve
}

// ItemType is a Bitwarden item type.
type ItemType int

// The item types foci uses, with Bitwarden's own numbers.
const (
	TypeLogin    ItemType = 1
	TypeCard     ItemType = 3
	TypeIdentity ItemType = 4
)

// Query selects items of one type. Site is a web address: items whose saved
// address matches it by Bitwarden's own rules (sub-domains included). Name is
// a case-insensitive part of the item's name, username or site. Set filters
// combine. A login query needs Site or Name: logins are never listed whole.
type Query struct {
	Type ItemType `json:"type"`
	Site string   `json:"site,omitempty"`
	Name string   `json:"name,omitempty"`
}

// Item is what may be shown of an item: no secret field.
type Item struct {
	ID       string   `json:"id"`
	Type     ItemType `json:"type"`
	Name     string   `json:"name"`
	Username string   `json:"username,omitempty"` // logins
	Sites    []string `json:"sites,omitempty"`    // logins: host names
	HasCode  bool     `json:"hasCode,omitempty"`  // logins: the item makes two-step codes
	Favorite bool     `json:"favorite,omitempty"` // starred in Bitwarden
}

// Part is a secret of an item. One approval gives each out once.
type Part string

// The parts of a login, and the card as a whole.
const (
	PartPassword Part = "password"
	PartCode     Part = "code"
	PartCard     Part = "card"
)

// Fetch asks for secrets of one item. The agent, the item and the site must be
// those of the approval named by Grant, or with no Grant those of a standing
// permission. Site is Ask.SiteKey.
type Fetch struct {
	Agent  string `json:"agent"`
	ItemID string `json:"itemId"`
	Site   string `json:"site"`
	Grant  string `json:"grant,omitempty"`
	Parts  []Part `json:"parts,omitempty"`
}

// Secrets is one fetched item: Login or Card, by its type.
type Secrets struct {
	Item  Item   `json:"item"`
	Login *Login `json:"login,omitempty"`
	Card  *Card  `json:"card,omitempty"`
}

// Login holds a login's username and the parts that were asked for. TOTP is the
// current code, made at the fetch.
type Login struct {
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
	TOTP     string `json:"totp,omitempty"`
}

// Card holds a payment card. The JSON names are Bitwarden's.
type Card struct {
	Holder   string `json:"cardholderName"`
	Brand    string `json:"brand"`
	Number   string `json:"number"`
	ExpMonth string `json:"expMonth"`
	ExpYear  string `json:"expYear"`
	Code     string `json:"code"`
}

// Identity holds a person's name and address. The JSON names are Bitwarden's.
// The passport, licence and insurance numbers are left out: the helper gives an
// identity without asking the user, so it must not read them.
type Identity struct {
	Title      string `json:"title"`
	FirstName  string `json:"firstName"`
	MiddleName string `json:"middleName"`
	LastName   string `json:"lastName"`
	Company    string `json:"company"`
	Address1   string `json:"address1"`
	Address2   string `json:"address2"`
	Address3   string `json:"address3"`
	City       string `json:"city"`
	State      string `json:"state"`
	PostalCode string `json:"postalCode"`
	Country    string `json:"country"`
	Email      string `json:"email"`
	Phone      string `json:"phone"`
}

// NewLogin is a login to save. Site is the address it is for. The agent that
// made it may use it on SiteKey (Ask.SiteKey) without asking.
type NewLogin struct {
	Name     string `json:"name"`
	Site     string `json:"site"`
	Username string `json:"username"`
	Password string `json:"password"`
	Notes    string `json:"notes,omitempty"`
	Agent    string `json:"agent"`
	SiteKey  string `json:"siteKey"`
}

// Change edits a login; a nil field stays as it is.
type Change struct {
	Username *string `json:"username,omitempty"`
	Password *string `json:"password,omitempty"`
}

// Kind says what went wrong, so a caller can tell "no such item" from "could
// not look".
type Kind string

// Kinds.
const (
	// KindUnavailable: the helper cannot be reached (not installed, not running).
	KindUnavailable Kind = "unavailable"
	// KindNotSetUp: no account has been entered yet.
	KindNotSetUp Kind = "not_set_up"
	// KindBadLogin, KindNeedsCode, KindBadCode: set-up only.
	KindBadLogin  Kind = "bad_login"
	KindNeedsCode Kind = "needs_code"
	KindBadCode   Kind = "bad_code"
	// KindLoginLost: the server no longer accepts the saved login (master
	// password changed, sessions ended). Only a new set-up repairs it.
	KindLoginLost Kind = "login_lost"
	// KindUnlock: the vault did not open with the saved master password.
	KindUnlock Kind = "unlock_failed"
	// KindServer: the Bitwarden server did not answer, or refused.
	KindServer Kind = "server"
	// KindNotFound: the vault was read, and the item is not in it.
	KindNotFound Kind = "not_found"
	// KindNoDevice: the user has to approve, and no device can.
	KindNoDevice Kind = "no_device"
	// KindNotApproved: the user's approval is missing, over, or for something
	// else.
	KindNotApproved Kind = "not_approved"
	// KindInvalid: the request itself is wrong.
	KindInvalid Kind = "invalid"
	// KindFailed: any other failure of the helper or of bw.
	KindFailed Kind = "failed"
)

// Error is a failed call. Message never holds a secret value.
type Error struct {
	Kind    Kind   `json:"kind"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Message }

// KindOf returns err's Kind: "" for nil, KindFailed for an error of another type.
func KindOf(err error) Kind {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return KindFailed
}

// CallTimeout bounds one call, as the gateway waits for it. It is longer than
// the helper's own limit on the bw runs one call makes, so the helper's answer
// (which says what failed) normally comes first.
const CallTimeout = 3 * time.Minute
