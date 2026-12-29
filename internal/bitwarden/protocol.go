// Package bitwarden is the gateway's side of the user's Bitwarden vault (#3570).
//
// The gateway holds neither the master password nor the vault key: it runs as
// the same system user as every agent. A separate helper (cmd/foci-bitwarden,
// internal/bitwarden/helper) runs as its own system user, holds both, and
// alone runs the `bw` tool. It answers on a Unix socket that only the
// foci-secrets group can open; the gateway is in that group and drops it from
// every process it starts (internal/procx), so an agent's shell cannot connect.
//
// This file is the protocol both sides speak: one JSON request and one JSON
// response per connection. client.go is the gateway's API over it, setup.go
// the set-up and removal dialogs.
package bitwarden

import (
	"encoding/json"
	"errors"
	"time"
)

// SocketPath is where systemd listens for the helper
// (deploy/foci-bitwarden.socket.tmpl).
const SocketPath = "/run/foci-bitwarden.sock"

// MaxMessage bounds one request or response on the socket, in bytes.
const MaxMessage = 8 << 20

// Op names a request.
type Op string

// Ops.
const (
	OpStatus Op = "status"
	OpSetup  Op = "setup"
	OpRemove Op = "remove"
	OpFind   Op = "find"
	OpFetch  Op = "fetch"
	OpCreate Op = "create"
	OpChange Op = "change"
	OpTrash  Op = "trash"
	// What the user allowed without asking again (#3571).
	OpRemembered Op = "remembered"
	OpRemember   Op = "remember"
	OpForget     Op = "forget"
	// What keeps a remembered login signed in (#3574).
	OpKeep Op = "keep"
	OpKept Op = "kept"
)

// Request is one call to the helper. Only the fields of its Op are set.
type Request struct {
	Op     Op        `json:"op"`
	Setup  *Account  `json:"setup,omitempty"`
	Query  *Query    `json:"query,omitempty"`
	ID     string    `json:"id,omitempty"` // fetch, change, trash, forget
	Login  *NewLogin `json:"login,omitempty"`
	Change *Change   `json:"change,omitempty"`

	Remember *Remembered `json:"remember,omitempty"`
	Keep     *Kept       `json:"keep,omitempty"`  // keep
	Agent    string      `json:"agent,omitempty"` // kept
}

// Response is the helper's answer: Error, or the fields of the Op.
type Response struct {
	Error   *Error   `json:"error,omitempty"`
	Status  *Status  `json:"status,omitempty"`
	Items   []Item   `json:"items,omitempty"`   // find
	Item    *Item    `json:"item,omitempty"`    // create, change, trash
	Secrets *Secrets `json:"secrets,omitempty"` // fetch

	Remembered []Remembered `json:"remembered,omitempty"` // remembered, remember, forget
	Kept       []Kept       `json:"kept,omitempty"`       // kept
}

// Remembered is one login an agent may use on one site without asking. The
// helper keeps the list, because agents can write every file of the gateway's
// user: a list there would let an agent allow itself a login.
type Remembered struct {
	ID       string    `json:"id"` // given by the helper; names the entry for OpForget
	Agent    string    `json:"agent"`
	ItemID   string    `json:"itemId"`
	ItemName string    `json:"itemName"` // as it was when remembered
	Site     string    `json:"site"`
	Since    time.Time `json:"since"`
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

// Account is what the user enters to set the vault up. Code is the current
// code from an authenticator app, empty until the server asks for one.
type Account struct {
	Server   string `json:"server"`
	Email    string `json:"email"`
	Password string `json:"password"`
	Code     string `json:"code,omitempty"`
}

// Status is the helper's state. Problem is set when the vault is set up but
// cannot be used now.
type Status struct {
	SetUp   bool   `json:"setUp"`
	Server  string `json:"server,omitempty"`
	Problem *Error `json:"problem,omitempty"`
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

// Secrets is one fetched item. The one of Login, Card and Identity that fits
// its type is set.
type Secrets struct {
	Item     Item      `json:"item"`
	Login    *Login    `json:"login,omitempty"`
	Card     *Card     `json:"card,omitempty"`
	Identity *Identity `json:"identity,omitempty"`
}

// Login holds a login's secret fields. TOTP is the current code, made at the
// fetch; empty when the item has none.
type Login struct {
	Username string `json:"username"`
	Password string `json:"password"`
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

// Identity holds a person's details. The JSON names are Bitwarden's.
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
	Username   string `json:"username"`
	SSN        string `json:"ssn"`
	Passport   string `json:"passportNumber"`
	Licence    string `json:"licenseNumber"`
}

// NewLogin is a login to save. Site is the address it is for.
type NewLogin struct {
	Name     string `json:"name"`
	Site     string `json:"site"`
	Username string `json:"username"`
	Password string `json:"password"`
	Notes    string `json:"notes,omitempty"`
}

// Change edits an item; a nil field stays as it is. Username and Password
// apply to logins only. Bitwarden keeps a replaced password in the item's
// history.
type Change struct {
	Name     *string `json:"name,omitempty"`
	Notes    *string `json:"notes,omitempty"`
	Username *string `json:"username,omitempty"`
	Password *string `json:"password,omitempty"`
}

// Kind says what went wrong, so a caller can tell "no such item" from "could
// not look".
type Kind string

// Kinds.
const (
	// KindUnavailable: the helper cannot be reached (not Linux, not installed).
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
