//go:build !unix

package main

// lockToken is a no-op where flock is unavailable. Only the release build
// targets unix, so this only affects development on other platforms.
func lockToken(path string) func() {
	return func() {}
}
