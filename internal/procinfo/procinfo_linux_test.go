//go:build linux

package procinfo

import (
	"strings"
	"testing"
	"time"
)

func TestParseFootprint(t *testing.T) {
	for _, c := range []struct {
		name, status string
		want         int64
		wantErr      bool
	}{
		{"resident and swapped", "Name:\tnode\nVmRSS:\t  300 kB\nVmData:\t 9999 kB\nVmSwap:\t  700 kB\n", 1000, false},
		{"kernel thread", "Name:\tkthreadd\n", 0, false},
		{"malformed", "VmRSS:\tlots kB\n", 0, true},
	} {
		got, err := parseFootprint(strings.NewReader(c.status))
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("%s: parseFootprint = (%d, %v), want (%d, err=%v)", c.name, got, err, c.want, c.wantErr)
		}
	}
}

func TestParseStartTime(t *testing.T) {
	stat := "42 (a) b (c) S 1 42 42 0 -1 4194560 1 2 3 4 5 6 7 8 20 0 1 0 12345 999 88"
	if got, err := parseStartTime(stat); err != nil || got != 123450*time.Millisecond {
		t.Errorf("parseStartTime = (%v, %v), want 2m3.45s", got, err)
	}
	if _, err := parseStartTime("42 (x) S 1"); err == nil {
		t.Error("short line: want an error")
	}
}
