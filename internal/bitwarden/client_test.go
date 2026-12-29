package bitwarden

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Without a helper every call says so: on Linux what to check, elsewhere that
// the feature is not there. It is never "not found" or an empty result.
func TestNoHelper(t *testing.T) {
	c := NewClient(filepath.Join(t.TempDir(), "none"))
	_, err := c.Find(t.Context(), Query{Type: TypeLogin, Name: "x"})
	if KindOf(err) != KindUnavailable {
		t.Errorf("find with no helper = %v", err)
	}
	if err := unreachable("darwin", errors.New("x")); !strings.Contains(err.Error(), "not available on this host") {
		t.Errorf("on macOS: %v", err)
	}
	if err := unreachable("linux", errors.New("x")); !strings.Contains(err.Error(), "foci-bitwarden.socket") {
		t.Errorf("on Linux: %v", err)
	}
	m := &Manager{Client: c, Server: func() string { return "https://vault.example.com" }}
	if err := m.Setup(t.Context()); KindOf(err) != KindUnavailable {
		t.Errorf("set-up with no helper = %v", err)
	}
}

// The set-up needs an https server address before it asks for anything.
func TestSetupNeedsServer(t *testing.T) {
	for _, server := range []string{"", "http://vault.example.com", "vault.example.com", "https://"} {
		m := &Manager{Client: NewClient("unused"), Server: func() string { return server }}
		if err := m.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "https://") {
			t.Errorf("Setup with server %q = %v", server, err)
		}
	}
}

// A dialog nobody answers closes, and counts as a cancel.
func TestDialogTimesOut(t *testing.T) {
	var shown, dismissed string
	m := &Manager{Timeout: time.Millisecond,
		Present: func(d Dialog) error { shown = d.ID; return nil },
		Dismiss: func(id string) { dismissed = id },
	}
	f := &flow{Manager: m, shown: make(chan struct{})}
	if _, err := f.show(Dialog{Title: "t"}); !errors.Is(err, errStopped) {
		t.Errorf("err = %v", err)
	}
	if shown == "" || dismissed != shown {
		t.Errorf("shown %q, dismissed %q", shown, dismissed)
	}
}

// The units carry the separation that keeps the vault from agents: the helper
// has its own user, only the secrets group may open the socket, and the state
// directory is private. The socket is where the gateway looks for it.
func TestUnitsKeepAgentsOut(t *testing.T) {
	for file, lines := range map[string][]string{
		"foci-bitwarden.socket.tmpl":  {"ListenStream=" + SocketPath, "SocketUser=root", "SocketGroup=@SECRETS_GROUP@", "SocketMode=0660"},
		"foci-bitwarden.service.tmpl": {"User=@BITWARDEN_USER@", "StateDirectoryMode=0700", "NoNewPrivileges=yes", "LimitCORE=0"},
	} {
		b, err := os.ReadFile("../../deploy/" + file)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range lines {
			if !strings.Contains(string(b), "\n"+line+"\n") {
				t.Errorf("%s lacks the line %q", file, line)
			}
		}
	}
}
