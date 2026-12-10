package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/testgolden"
)

// The CLI's text surfaces are the harness's first customer: cheap, deterministic
// once the stamped variables are normalized, and worth keeping golden for the
// life of the project — --help is the one place the tool states what it can do.

func TestHelpPrintsTheCommandReferenceToStdout(t *testing.T) {
	stdout, stderr, code := invoke(t, "--help")

	if code != exitOK {
		t.Errorf("exit code = %d, want %d", code, exitOK)
	}
	if stderr != "" {
		t.Errorf("--help wrote to stderr: %q", stderr)
	}
	testgolden.Assert(t, "help", []byte(stdout))
}

func TestHelpSpellingsAgree(t *testing.T) {
	want, _, _ := invoke(t, "--help")
	for _, spelling := range []string{"-h", "help"} {
		got, _, code := invoke(t, spelling)
		if code != exitOK {
			t.Errorf("%q exit code = %d, want %d", spelling, code, exitOK)
		}
		if got != want {
			t.Errorf("%q output differs from --help", spelling)
		}
	}
}

func TestVersionSubcommand(t *testing.T) {
	stampBuild(t)

	stdout, stderr, code := invoke(t, "version")

	if code != exitOK {
		t.Errorf("exit code = %d, want %d", code, exitOK)
	}
	if stderr != "" {
		t.Errorf("version wrote to stderr: %q", stderr)
	}
	testgolden.Assert(t, "version", []byte(stdout))
}

func TestVersionFlagMatchesTheSubcommand(t *testing.T) {
	stampBuild(t)

	want, _, _ := invoke(t, "version")
	for _, spelling := range []string{"--version", "-version"} {
		got, _, code := invoke(t, spelling)
		if code != exitOK {
			t.Errorf("%q exit code = %d, want %d", spelling, code, exitOK)
		}
		if got != want {
			t.Errorf("%q output = %q, want the version subcommand's %q", spelling, got, want)
		}
	}
}

func TestVersionRejectsArguments(t *testing.T) {
	stampBuild(t)

	stdout, stderr, code := invoke(t, "version", "--json")

	if code != exitUsage {
		t.Errorf("exit code = %d, want %d", code, exitUsage)
	}
	if stdout != "" {
		t.Errorf("a usage error wrote to stdout: %q", stdout)
	}
	if stderr == "" {
		t.Error("a usage error said nothing on stderr")
	}
}

func TestNoArgumentsPrintsUsageToStderr(t *testing.T) {
	stdout, stderr, code := invoke(t)

	if code != exitUsage {
		t.Errorf("exit code = %d, want %d", code, exitUsage)
	}
	if stdout != "" {
		t.Errorf("usage went to stdout: %q", stdout)
	}
	testgolden.Assert(t, "usage", []byte(stderr))
}

func TestUnknownCommandIsAUsageError(t *testing.T) {
	stdout, stderr, code := invoke(t, "record", "--channel", "a")

	if code != exitUsage {
		t.Errorf("exit code = %d, want %d", code, exitUsage)
	}
	if stdout != "" {
		t.Errorf("the error went to stdout: %q", stdout)
	}
	testgolden.Assert(t, "error", []byte(stderr))
}

func TestHelpDoesNotAnnounceUnimplementedCommands(t *testing.T) {
	// record arrives with the recordings milestone (ADR-0007); a stub in --help
	// would be a claim about what this binary does.
	stdout, _, _ := invoke(t, "--help")
	if bytes.Contains([]byte(stdout), []byte("\n  record")) {
		t.Error("--help lists record, which this build does not implement")
	}
}

// invoke runs the CLI in process and returns its streams and exit code.
func invoke(t *testing.T, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut)
	return out.String(), errOut.String(), code
}

// stampBuild pins the ldflags-stamped variables so the version goldens describe
// the format rather than the machine that ran the test.
func stampBuild(t *testing.T) {
	t.Helper()
	prevVersion, prevCommit, prevDate := version, commit, date
	version, commit, date = "v0.0.0-test", "0000000000000000000000000000000000000000", "2026-08-14T00:00:00Z"
	t.Cleanup(func() { version, commit, date = prevVersion, prevCommit, prevDate })
}

// validate is serve's loader and nothing more (#2586, D-2586-2): the field trial's
// build runs it on the built binary, so a document the node would refuse at start
// is refused before anything reaches the box.
func TestValidateAcceptsADocumentTheLoaderAccepts(t *testing.T) {
	stdout, stderr, code := invoke(t, "validate", "-config", "testdata/slate-node.cue")

	if code != exitOK {
		t.Errorf("exit code = %d, want %d; stderr: %s", code, exitOK, stderr)
	}
	if stderr != "" {
		t.Errorf("an accepted document wrote to stderr: %q", stderr)
	}
	if stdout != "testdata/slate-node.cue: valid\n" {
		t.Errorf("stdout = %q", stdout)
	}
}

func TestValidateRefusesWithTheLoadersWords(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bad.cue")
	if err := os.WriteFile(path, []byte("channels: demo: segmentDuration: \"banana\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := invoke(t, "validate", "-config", path)

	if code != exitFailure {
		t.Errorf("exit code = %d, want %d", code, exitFailure)
	}
	if stdout != "" {
		t.Errorf("a refused document wrote to stdout: %q", stdout)
	}
	if !strings.Contains(stderr, "channels.demo.segmentDuration") {
		t.Errorf("stderr does not name the refused field: %q", stderr)
	}
}

func TestValidateWithoutAConfigIsAUsageError(t *testing.T) {
	for _, args := range [][]string{{"validate"}, {"validate", "-config", "a.cue", "extra"}} {
		stdout, stderr, code := invoke(t, args...)
		if code != exitUsage {
			t.Errorf("%q exit code = %d, want %d", args, code, exitUsage)
		}
		if stdout != "" || stderr == "" {
			t.Errorf("%q stdout = %q, stderr = %q", args, stdout, stderr)
		}
	}
}
