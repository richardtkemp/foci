//go:build linux

package procinfo

import (
	"strings"
	"testing"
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
