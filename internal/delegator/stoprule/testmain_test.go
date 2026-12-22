package stoprule

import (
	"os"
	"testing"
	"time"

	"foci/internal/delegator/pretool"
)

// TestMain raises the when-check time limits: the tests here assert a check's
// verdict, and a check cut off by its live 2s limit fails open, which reads as a
// wrong verdict (#3487). pretool's own tests cover the limits.
func TestMain(m *testing.M) {
	pretool.WhenTimeout, pretool.WhenBudget = time.Minute, time.Minute
	os.Exit(m.Run())
}
