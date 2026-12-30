package peercred

import (
	"os"
	"testing"
)

// PeerIdentity reads the peer's pid and pid-version from the audit token. Over a
// loopback connection within this process, the pid must be ours and the version
// must be set (it is a nonzero monotonic counter on macOS) (#3597).
func TestPeerIdentity(t *testing.T) {
	srv := dialedPair(t)
	pid, ver, err := PeerIdentity(srv)
	if err != nil {
		t.Fatalf("PeerIdentity: %v", err)
	}
	if pid != os.Getpid() {
		t.Fatalf("pid = %d, want %d", pid, os.Getpid())
	}
	if ver == 0 {
		t.Fatal("pid-version is 0; expected a set version from the audit token")
	}
}
