//go:build !darwin && !linux

package store

import "time"

// lockInit is a no-op where flock is not available; pigeonhole ships for
// darwin and linux, and the SQLITE_BUSY retry in open still applies.
func lockInit(dir string, wait time.Duration) (func(), error) { return func() {}, nil }
