//go:build darwin

package browser

import "golang.org/x/sys/unix"

// osVersion is the version of macOS, e.g. "26.7.1".
func osVersion() string {
	v, _ := unix.Sysctl("kern.osproductversion")
	return v
}
