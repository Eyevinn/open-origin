package main

import (
	"fmt"
	"io"
	"runtime/debug"
)

// runVersion reports the build identity (NFR-7).
//
// The output carries only embedded values — no Go version, no platform — so it
// is a property of the build rather than of the machine that ran it, which is
// what makes it a stable golden surface and a usable release check.
func runVersion(stdout, stderr io.Writer, args []string) int {
	if len(args) > 0 {
		_, _ = fmt.Fprintf(stderr, "open-origin version: unexpected argument %q\n", args[0])
		return exitUsage
	}
	return writeVersion(stdout)
}

func writeVersion(w io.Writer) int {
	_, _ = fmt.Fprintf(w, "open-origin %s\ncommit: %s\nbuilt:  %s\n", version, commit, date)
	return exitOK
}

// buildIdentity reads what the toolchain embedded: the module version and the
// vcs.revision and vcs.time build settings. Each value degrades independently
// to its default, so a partial answer — a build from a dirty tree, a test
// binary — reports what it knows rather than nothing.
func buildIdentity() (version, commit, date string) {
	version, commit, date = "dev", "none", "unknown"
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return
	}
	if v := info.Main.Version; v != "" && v != "(devel)" {
		version = v
	}
	for _, setting := range info.Settings {
		switch setting.Key {
		case "vcs.revision":
			commit = setting.Value
		case "vcs.time":
			date = setting.Value
		}
	}
	return
}
