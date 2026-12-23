//go:build linux

package resources

import (
	"testing"

	"foci/internal/procinfo"
)

func TestPlatformCandidates(t *testing.T) {
	got := platformCandidates([]procinfo.Proc{
		{PID: 10, UID: 1000}, {PID: 11, UID: 1000}, {PID: 12, UID: 0},
	}, 1000, 10)
	if len(got) != 1 || got[0].PID != 11 {
		t.Errorf("platformCandidates = %+v, want pid 11 only: not foci-gw, not another user's", got)
	}
}
