package main

import (
	"flag"
	"fmt"
	"io"

	"github.com/Eyevinn/open-origin/internal/config"
)

// runValidate runs the configuration loader on one file and exits (#2586,
// D-2586-2): exitOK when serve's loader would accept it, exitFailure with the
// loader's refusal when not. It is the loader only: it resolves no secret, reads
// no schedule, binds no listener and touches no segdir, so it says what a start
// would refuse on the document and nothing about the machine.
func runValidate(stdout, stderr io.Writer, args []string) int {
	set := flag.NewFlagSet("validate", flag.ContinueOnError)
	set.SetOutput(stderr)
	path := set.String("config", "", "path to the CUE configuration document to validate")
	if err := set.Parse(args); err != nil {
		return exitUsage
	}
	if set.NArg() > 0 {
		_, _ = fmt.Fprintf(stderr, "open-origin validate: unexpected argument %q\n", set.Arg(0))
		return exitUsage
	}
	if *path == "" {
		_, _ = fmt.Fprintln(stderr, "open-origin validate: -config is required")
		return exitUsage
	}
	if _, err := config.Load(config.FromFile(*path)); err != nil {
		_, _ = fmt.Fprintf(stderr, "open-origin: %v\n", err)
		return exitFailure
	}
	_, _ = fmt.Fprintf(stdout, "%s: valid\n", *path)
	return exitOK
}
