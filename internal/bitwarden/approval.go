package bitwarden

import "time"

// approval.go is what the user's device shows and signs (#3583). The gateway
// only passes it on: agents run as its user, so nothing it says counts. The
// rules and the attacks they answer are in docs/BITWARDEN.md, "Signed
// approvals"; the cryptography is internal/signed.

// Action names what a statement asks the user for.
type Action string

// Actions.
const (
	ActionLogin          Action = "login"
	ActionChangePassword Action = "change_password"
	ActionCard           Action = "card"
	ActionConfirm        Action = "confirm_logins" // wake the entries that sleep
	ActionSetup          Action = "setup"
	ActionSetupCode      Action = "setup_code" // the two-step code of a set-up
	ActionRemove         Action = "remove"
	ActionRegister       Action = "register"
	ActionRemoveDevice   Action = "remove_device"
)

// StatementVersion is Statement.V. An app refuses any other, and any field it
// does not know, because it could not show what the user signs.
const StatementVersion = 1

// Statement is one question to the user. The helper writes it as JSON, and that
// text is what is shown and signed.
type Statement struct {
	V    int    `json:"v"`
	ID   string `json:"id"`   // random, so that a signature is good for one request
	Host string `json:"host"` // the host of the helper
	// Helper is the helper's public key (P-256, uncompressed SEC1, base64). The
	// app seals what the user types to it.
	Helper string `json:"helper"`
	// Devices are the keys that may answer (signed.KeyID). Absent where any
	// device may: the first set-up, and a registration.
	Devices []string `json:"devices,omitempty"`
	Action  Action   `json:"action"`

	Agent     string        `json:"agent,omitempty"`
	Site      string        `json:"site,omitempty"`
	SiteKey   string        `json:"siteKey,omitempty"`
	Item      *StatedItem   `json:"item,omitempty"`
	Code      bool          `json:"code,omitempty"`      // login: a two-step code goes out too
	AlwaysAsk bool          `json:"alwaysAsk,omitempty"` // login: it cannot be remembered on this host
	Fills     []string      `json:"fills,omitempty"`
	Deliver   string        `json:"deliverTo,omitempty"`
	Picture   *PictureHash  `json:"picture,omitempty"`
	Cut       bool          `json:"cut,omitempty"`
	Logins    []StatedLogin `json:"logins,omitempty"` // confirm_logins
	Device    *StatedDevice `json:"device,omitempty"` // remove_device
	Server    string        `json:"server,omitempty"`
	Pake      string        `json:"pake,omitempty"` // register: the helper's share, base64
}

// StatedItem is the item, as the vault has it now.
type StatedItem struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Username string `json:"username,omitempty"`
}

// StatedLogin is one login of ActionConfirm.
type StatedLogin struct {
	Agent    string `json:"agent"`
	ItemID   string `json:"itemId"`
	Name     string `json:"name"`
	Username string `json:"username,omitempty"`
	SiteKey  string `json:"siteKey"`
}

// StatedDevice is a registered device.
type StatedDevice struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// PictureHash names the picture of the page a card is filled in. The app shows
// a picture only if it is this one.
type PictureHash struct {
	SHA256 string `json:"sha256"` // hex
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// Ask is what the gateway wants a statement for.
type Ask struct {
	Action Action `json:"action"`
	Agent  string `json:"agent,omitempty"`
	// Site is what the user reads. SiteKey is what a permission is for: the
	// registrable domain, or several joined by " + ".
	Site     string        `json:"site,omitempty"`
	SiteKey  string        `json:"siteKey,omitempty"`
	ItemID   string        `json:"itemId,omitempty"`
	Fills    []string      `json:"fills,omitempty"`
	Deliver  string        `json:"deliverTo,omitempty"`
	Picture  *PictureHash  `json:"picture,omitempty"`
	Cut      bool          `json:"cut,omitempty"`
	DeviceID string        `json:"deviceId,omitempty"`
	Server   string        `json:"server,omitempty"`
	Wait     time.Duration `json:"wait,omitempty"` // how long the user is waited for
}

// What an app puts in signed.Answer.Body, by action. An action not named here
// has an empty one.
type (
	// LoginBody is ActionLogin's.
	LoginBody struct {
		Remember bool `json:"remember,omitempty"`
	}
	// SealedBody is ActionSetup's and ActionSetupCode's: an Entered, sealed to
	// Statement.Helper.
	SealedBody struct {
		Sealed string `json:"sealed"`
	}
	// RegisterBody is ActionRegister's. Replaces is the id of the device's own
	// earlier key.
	RegisterBody struct {
		Name     string `json:"name"`
		Pake     string `json:"pake"`
		Replaces string `json:"replaces,omitempty"`
	}
)

// Entered is what the user types to set the vault up. Key is the key of the
// device, which signs too: a relay cannot put in its own.
type Entered struct {
	Email    string `json:"email,omitempty"`
	Password string `json:"password,omitempty"`
	Code     string `json:"code,omitempty"`
	Key      string `json:"key"`
	Name     string `json:"name,omitempty"`
}

// Approved is the outcome of a right signature. For ActionLogin,
// ActionChangePassword and ActionCard the statement's id is the Grant of the
// calls that use it.
type Approved struct {
	Remembered bool `json:"remembered,omitempty"`
	// NotRemembered says why a ticked login is not remembered.
	NotRemembered string `json:"notRemembered,omitempty"`
	// Confirm proves to a device it was registered with the helper that has the
	// password (signed.Pake), base64.
	Confirm string `json:"confirm,omitempty"`
}

// Device is a registered device.
type Device struct {
	ID    string    `json:"id"`
	Name  string    `json:"name"`
	Added time.Time `json:"added"`
}
