// Command fluxpackr is the single static binary: one build, one process, roles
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
	"strings"
)

// Stamped by the Makefile's ldflags (NFR-7). `make build` is the only build
// path, so there is exactly one place that knows the stamping recipe; an
// unstamped binary reports these defaults rather than lying about a version.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// Exit codes. Usage errors are distinguished from runtime failures so a
// supervisor can tell a bad invocation from a bad run.
const (
	exitOK      = 0
	exitFailure = 1
	exitUsage   = 2
)

const tagline = "fluxpackr — a real-time CMAF packager on a wall-clock grid."

// command is one subcommand. Registration is a slice entry: a later milestone
// adds a command by returning it from commands(), and --help follows
// automatically.
type command struct {
	name    string
	summary string
	run     func(stdout, stderr io.Writer, args []string) int
}

func commands() []command {
	return []command{
		serveCommand(),
		versionCommand(),
	}
}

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
	}

	for _, c := range commands() {
		if c.name == args[0] {
			return c.run(stdout, stderr, args[1:])
		}
	}

	// A failed write to stderr cannot be reported anywhere useful, so it is
	// discarded explicitly rather than silently.
	_, _ = fmt.Fprintf(stderr, "fluxpackr: unknown command %q\n\n", args[0])
	writeUsage(stderr)
	return exitUsage
}

func writeUsage(w io.Writer) {
	var b strings.Builder

	b.WriteString(tagline + "\n\n")
	b.WriteString("Usage:\n")
	b.WriteString("  fluxpackr <command> [arguments]\n\n")

	b.WriteString("Commands:\n")
	width := 0
	for _, c := range commands() {
		width = max(width, len(c.name))
	}
	for _, c := range commands() {
		fmt.Fprintf(&b, "  %-*s  %s\n", width, c.name, c.summary)
	}

	b.WriteString("\nOptions:\n")
	b.WriteString("  --version  Print the version, commit, and build date, then exit\n")
	b.WriteString("  --help     Print this message and exit\n")

	_, _ = fmt.Fprint(w, b.String())
}
