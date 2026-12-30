package bitwarden

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"time"

	"foci/internal/log"
	"foci/internal/signed"
)

var logger = log.NewComponentLogger("bitwarden")

// Use says who uses the vault and why. It goes into the log line that every
// fetch and write leaves.
type Use struct {
	Agent   string
	Site    string // the site it is for; empty when there is none
	Purpose string // e.g. "log in"
}

// Client asks the helper. The zero value is not usable: see NewClient.
type Client struct {
	socket string
}

// NewClient returns a client of the helper at socket (SocketPath in production).
func NewClient(socket string) *Client { return &Client{socket: socket} }

// Status reports whether the vault is set up and can be used now.
func (c *Client) Status(ctx context.Context) (Status, error) {
	r, err := c.call(ctx, Request{Op: OpStatus})
	if err != nil {
		return Status{}, err
	}
	if r.Status == nil {
		return Status{}, incomplete(OpStatus)
	}
	return *r.Status, nil
}

// Register tells the helper that this process is the genuine gateway (#3597,
// macOS). The helper reads this process's pid and pid-version from the kernel
// and persists them; it then serves only this process. Called once at startup,
// while foci-gw still holds the marker group, before it sheds the group.
//
// launchd gives no order between the helper (a daemon, at boot) and foci-gw (an
// agent, at login), so while the helper cannot be reached Register tries again,
// until ctx is done.
func (c *Client) Register(ctx context.Context) error {
	for {
		_, err := c.call(ctx, Request{Op: OpRegister})
		if KindOf(err) != KindUnavailable {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(registerRetry):
		}
	}
}

const registerRetry = 100 * time.Millisecond

// Ask returns the statement (a Statement as JSON) that the user has to sign
// for q. It must reach the device unchanged.
func (c *Client) Ask(ctx context.Context, q Ask) (string, error) {
	r, err := c.call(ctx, Request{Op: OpAsk, Ask: &q})
	if err == nil && r.Statement == "" {
		err = incomplete(OpAsk)
	}
	return r.Statement, err
}

// Approve hands in the device's answer to the statement with this id
// (StatementID). The helper decides whether it counts.
func (c *Client) Approve(ctx context.Context, id string, a signed.Answer) (Approved, error) {
	r, err := c.call(ctx, Request{Op: OpApprove, ID: id, Answer: &a})
	if err == nil && r.Approved == nil {
		err = incomplete(OpApprove)
	}
	if err != nil {
		return Approved{}, err
	}
	return *r.Approved, nil
}

// StatementID reads the id of a statement.
func StatementID(statement string) (string, error) {
	var s struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(statement), &s); err != nil || s.ID == "" {
		return "", errors.New("the Bitwarden helper made a statement without an id")
	}
	return s.ID, nil
}

// Find lists the items q selects, without any secret field. No match is an
// empty list and no error; an error means the vault could not be read.
func (c *Client) Find(ctx context.Context, q Query) ([]Item, error) {
	r, err := c.call(ctx, Request{Op: OpFind, Query: &q})
	if err != nil {
		return nil, err
	}
	return r.Items, nil
}

// Fetch returns parts of a login or a card, for an approval or a standing
// permission. u.Agent and u.Site are part of what was allowed.
func (c *Client) Fetch(ctx context.Context, u Use, id, grant string, parts ...Part) (Secrets, error) {
	r, err := c.call(ctx, Request{Op: OpFetch, Fetch: &Fetch{Agent: u.Agent, ItemID: id, Site: u.Site, Grant: grant, Parts: parts}})
	if err == nil && r.Secrets == nil {
		err = incomplete(OpFetch)
	}
	if err != nil {
		logUse(OpFetch, u, "id:"+id, err)
		return Secrets{}, err
	}
	logUse(OpFetch, u, r.Secrets.Item.Name, nil)
	return *r.Secrets, nil
}

// Address returns the name and address of one identity.
func (c *Client) Address(ctx context.Context, u Use, id string) (Identity, error) {
	r, err := c.call(ctx, Request{Op: OpAddress, ID: id})
	if err == nil && r.Identity == nil {
		err = incomplete(OpAddress)
	}
	logUse(OpAddress, u, "id:"+id, err)
	if err != nil {
		return Identity{}, err
	}
	return *r.Identity, nil
}

// Create saves a new login and returns it as stored. u.Agent may use it on
// u.Site from then on.
func (c *Client) Create(ctx context.Context, u Use, l NewLogin) (Item, error) {
	l.Agent, l.SiteKey = u.Agent, u.Site
	return c.write(ctx, u, l.Name, Request{Op: OpCreate, Login: &l})
}

// Change edits one login and returns it as stored: with the approval grant, or
// with none a login that u.Agent has just made.
func (c *Client) Change(ctx context.Context, u Use, id, grant string, ch Change) (Item, error) {
	return c.write(ctx, u, "id:"+id, Request{Op: OpChange, ID: id, Agent: u.Agent, Grant: grant, Change: &ch})
}

// Undo puts back the password that the change approved by grant replaced.
func (c *Client) Undo(ctx context.Context, u Use, grant string) (Item, error) {
	return c.write(ctx, u, "", Request{Op: OpUndo, Grant: grant})
}

// Trash moves a login that u.Agent has just made to Bitwarden's trash, where
// the user can restore it.
func (c *Client) Trash(ctx context.Context, u Use, id string) (Item, error) {
	return c.write(ctx, u, "id:"+id, Request{Op: OpTrash, ID: id, Agent: u.Agent})
}

// Remembered lists the logins agents may use without asking.
func (c *Client) Remembered(ctx context.Context) ([]Remembered, error) {
	r, err := c.call(ctx, Request{Op: OpRemembered})
	return r.Remembered, err
}

// Forget removes one remembered login and returns it.
func (c *Client) Forget(ctx context.Context, id string) (Remembered, error) {
	r, err := c.call(ctx, Request{Op: OpForget, ID: id})
	if err != nil {
		return Remembered{}, err
	}
	if len(r.Remembered) != 1 {
		return Remembered{}, incomplete(OpForget)
	}
	f := r.Remembered[0]
	logger.Infof("vault forget: agent=%s item=%q site=%q", f.Agent, f.ItemName, f.Site)
	return f, nil
}

// Keep saves what keeps a remembered login signed in. KindNotFound: the login
// is not, or no longer, remembered, so nothing may be kept.
func (c *Client) Keep(ctx context.Context, k Kept) error {
	_, err := c.call(ctx, Request{Op: OpKeep, Keep: &k})
	return err
}

// Kept returns what is kept for agent, the last saved first.
func (c *Client) Kept(ctx context.Context, agent string) ([]Kept, error) {
	r, err := c.call(ctx, Request{Op: OpKept, Agent: agent})
	return r.Kept, err
}

// write makes a call that changes the vault. label names the item in the log
// line of a call that failed before the item's name was known.
func (c *Client) write(ctx context.Context, u Use, label string, req Request) (Item, error) {
	r, err := c.call(ctx, req)
	if err == nil && r.Item == nil {
		err = incomplete(req.Op)
	}
	if err != nil {
		logUse(req.Op, u, label, err)
		return Item{}, err
	}
	logUse(req.Op, u, r.Item.Name, nil)
	return *r.Item, nil
}

// logUse writes the one line a fetch or a write leaves. It never holds a value.
func logUse(op Op, u Use, item string, err error) {
	if err != nil {
		logger.Warnf("vault %s failed: agent=%s item=%q site=%q purpose=%q: %s: %v", op, u.Agent, item, u.Site, u.Purpose, KindOf(err), err)
		return
	}
	logger.Infof("vault %s: agent=%s item=%q site=%q purpose=%q", op, u.Agent, item, u.Site, u.Purpose)
}

func incomplete(op Op) error {
	return &Error{KindFailed, fmt.Sprintf("the Bitwarden helper gave an incomplete answer to %q", op)}
}

// call sends one request and reads its answer.
func (c *Client) call(ctx context.Context, req Request) (Response, error) {
	ctx, cancel := context.WithTimeout(ctx, CallTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", c.socket)
	if err != nil {
		return Response{}, unreachable(runtime.GOOS, err)
	}
	defer func() { _ = conn.Close() }()
	// A done ctx, by cancel or by timeout, unblocks the reads and writes below.
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	lost := func(err error) error {
		msg := fmt.Sprintf("no answer from the Bitwarden helper: %v", err)
		if ctx.Err() != nil {
			msg = fmt.Sprintf("no answer from the Bitwarden helper: %v", ctx.Err())
		}
		switch req.Op {
		case OpCreate, OpChange, OpUndo, OpTrash:
			msg += " (the change may or may not be saved)"
		}
		return &Error{KindFailed, msg}
	}
	if err := json.NewEncoder(conn).Encode(req); err != nil {
		return Response{}, lost(err)
	}
	var r Response
	if err := json.NewDecoder(io.LimitReader(conn, MaxMessage)).Decode(&r); err != nil {
		if errors.Is(err, io.EOF) {
			err = errors.New("it closed the connection")
		}
		return Response{}, lost(err)
	}
	if r.Error != nil {
		return Response{}, r.Error
	}
	return r, nil
}

// unreachable explains a helper that cannot be reached. On macOS it is a
// separate install, because the rest of foci needs no root there.
func unreachable(goos string, err error) error {
	hint := "is foci-bitwarden.socket running?"
	if goos == "darwin" {
		hint = "is it installed? It needs an administrator once: docs/BITWARDEN.md, \"On macOS\""
	}
	return &Error{KindUnavailable, fmt.Sprintf("the Bitwarden helper cannot be reached (%s): %v", hint, err)}
}

// CheckServerURL reports why s cannot be the address of a Bitwarden server.
func CheckServerURL(s string) error {
	if !strings.HasPrefix(s, "https://") || len(s) == len("https://") || strings.ContainsAny(s, " \t\r\n") {
		return fmt.Errorf("the Bitwarden server address must start with https:// (got %q)", s)
	}
	return nil
}
