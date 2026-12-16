//go:build !unix

package proctree

import "time"

// Descendants finds none on this platform.
func Descendants(int) []Proc { return nil }

// End ends nothing on this platform.
func End([]Proc, time.Duration) []Proc { return nil }
