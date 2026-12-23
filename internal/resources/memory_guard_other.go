//go:build !linux && !darwin

package resources

import (
	"errors"

	"foci/internal/procinfo"
)

// errNoMemorySource is returned on platforms with no implemented source.
var errNoMemorySource = errors.New("memory guard: no memory source on this platform")

func platformPressure() (float64, error) { return 0, errNoMemorySource }

func platformCandidates([]procinfo.Proc, int, int) []procinfo.Proc { return nil }
