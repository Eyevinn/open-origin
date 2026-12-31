package main

import (
	"fmt"
	"io"
	"runtime/debug"
	"time"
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

// deliveryVersion is the build as the Open-Origin header of every delivery
// answer names it, in the form livesim2 uses: "v0.3.0, date: 2027-01-01". The
// date is the commit's, in UTC, and is left out of a build that carries none.
func deliveryVersion(version, date string) string {
	at, err := time.Parse(time.RFC3339, date)
	if err != nil {
		return version
	}
	return version + ", date: " + at.UTC().Format(time.DateOnly)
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
