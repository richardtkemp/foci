//go:build !linux && !darwin

package procinfo

import "time"

// MemTotalKB is unsupported on this platform.
func MemTotalKB() (int64, error) { return 0, ErrUnsupported }

// RSSKB is unsupported on this platform.
func RSSKB(int) (int64, error) { return 0, ErrUnsupported }

// Snapshot is unsupported on this platform.
func Snapshot() ([]Proc, error) { return nil, ErrUnsupported }

// ChildrenFunc finds no children on this platform.
func ChildrenFunc() func(int) []int { return func(int) []int { return nil } }

// Cmdline is unsupported on this platform.
func Cmdline(int) ([]string, error) { return nil, ErrUnsupported }

// Uptime is unsupported on this platform.
func Uptime() (time.Duration, error) { return 0, ErrUnsupported }

// FootprintKB is unsupported on this platform.
func FootprintKB(int) (int64, error) { return 0, ErrUnsupported }

// Age is unsupported on this platform.
func Age(int) (time.Duration, error) { return 0, ErrUnsupported }

// StartStamp is unsupported on this platform.
func StartStamp(int) (int64, error) { return 0, ErrUnsupported }

// EnvValue is unsupported on this platform.
func EnvValue(int, string) (string, error) { return "", ErrUnsupported }

// Cwd is unsupported on this platform.
func Cwd(int) (string, error) { return "", ErrUnsupported }
