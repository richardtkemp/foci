package helper

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"foci/internal/bitwarden"
)

const (
	// readTimeout bounds how long a client may take to send its request.
	readTimeout = 10 * time.Second
	// requestTimeout bounds one request, the wait for its turn included. It is
	// under bitwarden.CallTimeout, so the client hears what failed.
	requestTimeout = bitwarden.CallTimeout - 20*time.Second
)

// Gatekeeper decides, per request, whether a connection is the genuine gateway,
// and records a gateway that registers (#3597, macOS). nil means no such check:
// Linux gates with the socket's group and procx, and macOS without the group
// install serves every process of the user (no login is remembered then).
type Gatekeeper interface {
	// Register records the connecting process as the genuine gateway, or errors.
	Register(conn *net.UnixConn) error
	// Authorized reports whether conn is the registered gateway. It is read when
	// the request is handled, so a handed-off socket shows its current holder.
	Authorized(conn *net.UnixConn) bool
}

// Serve answers requests on l until ctx is done, then lets the running ones
// finish. Who may connect is l's to decide (cmd/foci-bitwarden); gk, if set,
// additionally gates each request by the gateway's identity.
func Serve(ctx context.Context, l net.Listener, v *Vault, gk Gatekeeper) error {
	var wg sync.WaitGroup
	defer wg.Wait()
	defer context.AfterFunc(ctx, func() { _ = l.Close() })()
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		wg.Go(func() { serveConn(conn, v, gk) })
	}
}

// serveConn answers the one request on conn. It has its own context, not the
// server's: a stop must not cut a write half way.
func serveConn(conn net.Conn, v *Vault, gk Gatekeeper) {
	defer func() { _ = conn.Close() }()
	_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
	var req bitwarden.Request
	if err := json.NewDecoder(io.LimitReader(conn, bitwarden.MaxMessage)).Decode(&req); err != nil {
		if !errors.Is(err, io.EOF) { // EOF: connected and left, e.g. a probe
			// Not the error itself: it can quote the request.
			logger.Warnf("a request could not be read")
		}
		return
	}
	reply := func(resp bitwarden.Response) {
		_ = conn.SetWriteDeadline(time.Now().Add(readTimeout))
		if err := json.NewEncoder(conn).Encode(resp); err != nil {
			logger.Warnf("the answer to %q was not delivered: %v", req.Op, err)
		}
	}
	// Identity (#3597, macOS): read the audit token NOW, when the request is
	// handled, so a handed-off socket shows its current holder, not the opener.
	uc, _ := conn.(*net.UnixConn)
	if req.Op == bitwarden.OpRegister {
		if gk == nil || uc == nil {
			reply(bitwarden.Response{Error: &bitwarden.Error{Kind: bitwarden.KindFailed, Message: "registration is not enabled on this helper"}})
			return
		}
		if err := gk.Register(uc); err != nil {
			logger.Warnf("%v", err) // names the refusal in the log, not to the caller
			reply(bitwarden.Response{Error: &bitwarden.Error{Kind: bitwarden.KindFailed, Message: "registration refused"}})
			return
		}
		reply(bitwarden.Response{})
		return
	}
	if gk != nil && (uc == nil || !gk.Authorized(uc)) {
		logger.Warnf("a %q request was refused: not the registered gateway", req.Op)
		reply(bitwarden.Response{Error: &bitwarden.Error{Kind: bitwarden.KindUnavailable, Message: "the Bitwarden helper does not serve this process"}})
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	reply(v.Handle(ctx, req))
}
