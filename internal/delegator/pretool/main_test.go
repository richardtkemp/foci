package pretool

import (
	"os"
	"testing"
	"time"
)

// TestMain raises the when-check time limits: most tests here assert a check's
// verdict, and a check cut off by its live 2s limit fails open, which reads as a
// wrong verdict (#3487). The tests of the limits set their own (setWhenLimits).
func TestMain(m *testing.M) {
	WhenTimeout, WhenBudget = time.Minute, time.Minute
	os.Exit(m.Run())
}
