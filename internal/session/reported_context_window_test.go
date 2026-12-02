package session

import (
	"testing"
	"time"
)

// TestReportedContextWindow_PerAccountModel (#3333 Q10): a window is stored
// per account + model, a newer report overwrites it, and another account or
// model reads none.
func TestReportedContextWindow_PerAccountModel(t *testing.T) {
	idx := tempIndex(t)
	now := time.Now()
	if err := idx.SaveReportedContextWindow("codex", "gpt-x", 475000, now); err != nil {
		t.Fatal(err)
	}
	if n, err := idx.ReportedContextWindow("codex", "gpt-x"); err != nil || n != 475000 {
		t.Fatalf("codex/gpt-x = %d, %v; want 475000", n, err)
	}
	if err := idx.SaveReportedContextWindow("codex", "gpt-x", 500000, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if n, _ := idx.ReportedContextWindow("codex", "gpt-x"); n != 500000 {
		t.Errorf("after a newer report: %d, want 500000", n)
	}
	if n, _ := idx.ReportedContextWindow("claude-code:keychain:/b", "gpt-x"); n != 0 {
		t.Errorf("another account: %d, want 0", n)
	}
	if n, _ := idx.ReportedContextWindow("codex", "gpt-y"); n != 0 {
		t.Errorf("another model: %d, want 0", n)
	}
	// Nothing is stored for an empty key or a non-positive window.
	for _, c := range []struct {
		acct, model string
		tokens      int
	}{{"", "gpt-x", 1}, {"codex", "", 1}, {"codex", "gpt-z", 0}} {
		if err := idx.SaveReportedContextWindow(c.acct, c.model, c.tokens, now); err != nil {
			t.Fatal(err)
		}
	}
	if n, _ := idx.ReportedContextWindow("codex", "gpt-z"); n != 0 {
		t.Errorf("a zero window was stored: %d", n)
	}
}
