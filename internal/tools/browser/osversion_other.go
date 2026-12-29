//go:build !darwin

package browser

// osVersion is empty: Chromium names the version of macOS and Windows only.
func osVersion() string { return "" }
