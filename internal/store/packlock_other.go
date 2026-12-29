//go:build !unix

package store

import "os"

// lockFile takes no lock where flock does not exist: two processes on one segdir
// are not fenced there, as they were not before dev-2262.
func lockFile(*os.File, bool) error { return nil }
