package main

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"foci/internal/config"
	"foci/internal/session"
)

// The user gets one request for each version of Chrome, whatever the answer,
// and only while they are there to see it. A restart of foci does not repeat it.
func TestChromeCopyAsksOnceForEachVersion(t *testing.T) {
	idx, err := session.NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	var asked []string
	version, present := "2.0", false
	var answer error
	restarted := func() *chromeCopy {
		return &chromeCopy{
			state:   idx,
			present: func() bool { return present },
			due:     func(context.Context) (string, error) { return version, nil },
			renew: func(_ context.Context, v string) (string, error) {
				asked = append(asked, v)
				return "", answer
			},
		}
	}
	c := restarted()
	step := func(what string, want ...string) {
		t.Helper()
		c.check(t.Context())
		if !slices.Equal(asked, want) {
			t.Fatalf("%s: asked for %v, want %v", what, asked, want)
		}
	}
	step("nobody there")
	present = true
	answer = errors.New("exit status 1")
	step("refused", "2.0")
	step("again", "2.0")
	c = restarted()
	step("after a restart", "2.0")
	version, answer = "3.0", nil
	step("the next version", "2.0", "3.0")
	version = ""
	step("nothing due", "2.0", "3.0")
}

// Without root's gateway nothing is started, and no state is looked at.
func TestChromeCopyOffWithoutTheProtectedGateway(t *testing.T) {
	startChromeCopy(t.Context(), &config.Config{}, nil)
}
