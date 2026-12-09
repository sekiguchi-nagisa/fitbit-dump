//go:build unix

package main

import (
	"os"
	"syscall"
)

// lockToken takes an exclusive lock next to the access token JSON file, so that
// concurrent runs (e.g. an overlapping cron job) do not refresh and rewrite the
// same token at once. It returns the release function. Locking is best effort: a
// token file in a read-only directory (e.g. a mounted secret) is still usable,
// just without the protection.
func lockToken(path string) func() {
	f, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return func() {}
	}
	// a blocking lock is intended: the later run waits for the earlier one
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		_ = f.Close()
		return func() {}
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}
