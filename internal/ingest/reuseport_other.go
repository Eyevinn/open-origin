//go:build !unix

package ingest

import "syscall"

// setReusePort does nothing where the option does not exist.
//
// It is a build-tagged no-op rather than a compile error because the option is an
// optimization for running two packagers on one group, not a correctness
// requirement: a single reader binds the port either way. A platform that reaches
// here still ingests; it just cannot share a port with a sibling process.
func setReusePort(_, _ string, _ syscall.RawConn) error { return nil }
