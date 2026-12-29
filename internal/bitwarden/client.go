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

	"foci/internal/log"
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

// setup logs in to a and keeps it, replacing the account set up before. After
// a failure the earlier account still works.
func (c *Client) setup(ctx context.Context, a Account) error {
	_, err := c.call(ctx, Request{Op: OpSetup, Setup: &a})
	return err
}

// remove deletes the account and the vault copy from this host.
func (c *Client) remove(ctx context.Context) error {
	_, err := c.call(ctx, Request{Op: OpRemove})
	return err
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

// Fetch returns one item with its secret fields.
func (c *Client) Fetch(ctx context.Context, u Use, id string) (Secrets, error) {
	r, err := c.call(ctx, Request{Op: OpFetch, ID: id})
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

// Create saves a new login and returns it as stored.
func (c *Client) Create(ctx context.Context, u Use, l NewLogin) (Item, error) {
	return c.write(ctx, u, l.Name, Request{Op: OpCreate, Login: &l})
}

// Change edits one item and returns it as stored.
func (c *Client) Change(ctx context.Context, u Use, id string, ch Change) (Item, error) {
	return c.write(ctx, u, "id:"+id, Request{Op: OpChange, ID: id, Change: &ch})
}

// Trash moves one item to Bitwarden's trash, where the user can restore it.
func (c *Client) Trash(ctx context.Context, u Use, id string) (Item, error) {
	return c.write(ctx, u, "id:"+id, Request{Op: OpTrash, ID: id})
}

// Remembered lists the logins agents may use without asking.
func (c *Client) Remembered(ctx context.Context) ([]Remembered, error) {
	r, err := c.call(ctx, Request{Op: OpRemembered})
	return r.Remembered, err
}

// Remember lets r.Agent use the login r.ItemID on r.Site without asking.
func (c *Client) Remember(ctx context.Context, r Remembered) error {
	if _, err := c.call(ctx, Request{Op: OpRemember, Remember: &r}); err != nil {
		logger.Warnf("vault remember failed: agent=%s item=%q site=%q: %v", r.Agent, r.ItemName, r.Site, err)
		return err
	}
	logger.Infof("vault remember: agent=%s item=%q site=%q", r.Agent, r.ItemName, r.Site)
	return nil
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
		case OpCreate, OpChange, OpTrash:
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

// unreachable explains a helper that cannot be reached. Only the Linux install
// has one: it needs a system user of its own and systemd.
func unreachable(goos string, err error) error {
	if goos != "linux" {
		return &Error{KindUnavailable, "Bitwarden is not available on this host: it needs foci on Linux"}
	}
	return &Error{KindUnavailable, fmt.Sprintf("the Bitwarden helper cannot be reached (is foci-bitwarden.socket running?): %v", err)}
}

// CheckServerURL reports why s cannot be the address of a Bitwarden server.
func CheckServerURL(s string) error {
	if !strings.HasPrefix(s, "https://") || len(s) == len("https://") || strings.ContainsAny(s, " \t\r\n") {
		return fmt.Errorf("the Bitwarden server address must start with https:// (got %q)", s)
	}
	return nil
}
