package main

import (
	"fmt"
	"io"
)

// versionCommand reports the ldflags-stamped build identity (NFR-7).
//
// The output carries only stamped values — no Go version, no platform — so it is
// a property of the build rather than of the machine that ran it, which is what
// makes it a stable golden surface and a usable release check.
func versionCommand() command {
	return command{
		name:    "version",
		summary: "Print the version, commit, and build date",
		run: func(stdout, stderr io.Writer, args []string) int {
			if len(args) > 0 {
				_, _ = fmt.Fprintf(stderr, "fluxpackr version: unexpected argument %q\n", args[0])
				return exitUsage
			}
			return writeVersion(stdout)
		},
	}
}

func writeVersion(w io.Writer) int {
	_, _ = fmt.Fprintf(w, "fluxpackr %s\ncommit: %s\nbuilt:  %s\n", version, commit, date)
	return exitOK
}
