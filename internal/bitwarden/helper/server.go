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

// Serve answers requests on l until ctx is done, then lets the running ones
// finish. Who may connect is decided by the socket's group (the systemd
// socket unit), not here.
func Serve(ctx context.Context, l net.Listener, v *Vault) error {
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
		wg.Go(func() { serveConn(conn, v) })
	}
}

// serveConn answers the one request on conn. It has its own context, not the
// server's: a stop must not cut a write half way.
func serveConn(conn net.Conn, v *Vault) {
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
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	resp := v.Handle(ctx, req)
	_ = conn.SetWriteDeadline(time.Now().Add(readTimeout))
	if err := json.NewEncoder(conn).Encode(resp); err != nil {
		logger.Warnf("the answer to %q was not delivered: %v", req.Op, err)
	}
}
