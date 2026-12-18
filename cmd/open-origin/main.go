// Command open-origin is the single static binary: one build, one process, roles
// selected by config (NFR-7, ADR-0013).
//
// The command set is deliberately small and honest: serve and version. record
// is absent until the recordings milestone gives it flags and semantics, because
// a command that only says "not yet" is a claim about capability in --help.
package main

import (
	"fmt"
	"io"
	"os"
)

// The build identity the Go toolchain embeds (NFR-7): the VCS revision and
// commit time travel in every `go build` of a clean checkout, so there is no
// stamping recipe for a second build path to miss. An unstamped binary — a test
// binary, a build outside version control — reports these defaults rather than
// lying about a version.
var version, commit, date = buildIdentity()

// Exit codes. Usage errors are distinguished from runtime failures so a
// supervisor can tell a bad invocation from a bad run.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
	// exitRestart is serve's status after a restart asked for on the control
	// listener (the console's Restart, user, 2026-11-04): the node drained as on
	// SIGTERM, and whatever supervises it starts the binary on disk again. 75 is
	// sysexits' EX_TEMPFAIL, "try again", which no other path here returns.
	exitRestart = 75
)

const usage = `open-origin — a real-time CMAF packager on a wall-clock grid.

Usage:
  open-origin <command> [arguments]

Commands:
  serve    Run the node: load config, bind both listeners, serve until SIGTERM
  version  Print the version, commit, and build date

Options:
  --version  Print the version, commit, and build date, then exit
  --help     Print this message and exit
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// run is main's testable body: every stream is a parameter, and the exit code is
// a return value rather than an os.Exit deep in a handler.
func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		writeUsage(stderr)
		return exitUsage
	}

	switch args[0] {
	case "help", "-h", "--help":
		writeUsage(stdout)
		return exitOK
	case "-version", "--version":
		return writeVersion(stdout)
	case "serve":
		return runServe(stdout, stderr, args[1:])
	case "version":
		return runVersion(stdout, stderr, args[1:])
	}

	// A failed write to stderr cannot be reported anywhere useful, so it is
	// discarded explicitly rather than silently.
	_, _ = fmt.Fprintf(stderr, "open-origin: unknown command %q\n\n", args[0])
	writeUsage(stderr)
	return exitUsage
}

func writeUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, usage)
}
