//go:build ignore

// oracle.go regenerates PKG-15's conformance oracles and checks the committed ones
// against them.
//
//	go run oracle.go            # rewrite testdata/oracle/* from Shaka and GPAC
//	go run oracle.go -check     # fail if what this package produces has drifted
//
// It needs docker, which is why it is a make target and not a test. A test that
// silently skipped when docker was absent is a test that silently stopped covering,
// and running containers per pull request would put knowledge in CI that a developer
// on a laptop does not have. So the fixtures are committed and diffed by ordinary
// `go test` through internal/testgolden, and this tool is the cadence that keeps
// them honest — the same split pkg/api/gen.go is on.
//
// What it diffs, and what it does not. Manifest equivalence is semantic and belongs
// to the DASH-IF validator; media-box equivalence is byte-exact once the boxes a
// packager is free to differ on are normalized away. Two independent packagers fed
// the same access units will not produce identical files — they choose different
// trun flag layouts, different styp brands, different mvhd creation times — so what
// is compared is the box tree and the fields that carry timing, which is where a
// tfdt, a composition offset or an edit list gets it wrong.
//
// The frozen instant matters as much as the tools. Every oracle is produced from the
// same committed GridUnit fixture at the same ?nowMS, so a diff is a change in this
// package rather than a change in what time it is (OUT-6).
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Eyevinn/open-origin/internal/packager"
)

const oracleDir = "testdata/oracle"

// oracles are the independent readers this package's boxes are diffed against.
//
// Each image is pinned by digest, not by a tag. A tag moves, and an oracle that
// moves when an upstream image does is an oracle that fails the nightly job for a
// reason nobody changed — which is the failure that teaches people to ignore it.
// The platform is stated for the same reason: GPAC publishes amd64 only, and
// selecting amd64 from Shaka's multi-arch manifest makes both runs identical on an
// arm64 host instead of allowing host architecture to become an oracle input.
var oracles = []oracle{
	{
		name:  "gpac",
		image: gpacImage,
		// MP4Box -info on a segment reports its fragments and each one's TFDT,
		// which is exactly the timing PKG-15 asks to be byte-exact about.
		argv: []string{"MP4Box", "-info", "-std", inputPlaceholder},
	},
	{
		name:  "gpac-boxes",
		image: gpacImage,
		// MP4Box -diso is the box tree, attribute by attribute, and it is here
		// because -info is not enough and it took a conformance run to notice.
		//
		// This file's own comment says the lane exists so that "a tfdt, a
		// composition offset or an edit list" cannot get it wrong quietly. -info
		// prints the TFDT and stops: a per-sample CTSOffset does not appear in it
		// at all, so for four phases the lane could not have seen a composition
		// offset even if a fixture had carried one — and none did, because every
		// capture in this tree was `-bf 0`. Both halves of that had to be fixed
		// together; a reordered fixture read by a reading that omits the field
		// would have been the same blindness with more bytes.
		//
		// -diso rather than a narrower flag because the failure mode being guarded
		// against is a field nobody thought to print. The dump is verbose and that
		// is the point: a box that appears, an attribute that moves, an edit list
		// that materialises are all one diff line.
		argv: []string{"MP4Box", "-diso", "-std", inputPlaceholder},
	},
	{
		name:  "shaka",
		image: shakaImage,
		// Shaka's stream-info reader independently parses the decoder
		// configuration, media timescale, dimensions, channels and codec string.
		// It is intentionally an init-only reading: --dump_stream_info reports a
		// fragmented MP4's moov and does not expose the media fragments' tfdt/trun
		// timing. GPAC's two readings above own that part of PKG-15 rather than
		// pretending a repeated Shaka stream-info dump covered it.
		argv:  []string{"packager", "input=" + inputPlaceholder, "--dump_stream_info", "--minloglevel=2"},
		match: func(input segmentGolden) bool { return strings.Contains(input.name, "init") },
	},
}

// gpacImage is the pinned reader both GPAC oracles run. One constant, because two
// rows that drifted onto different builds would make a diff between them a
// statement about GPAC rather than about this package.
const gpacImage = "gpac/ubuntu@sha256:1788b73cd50de4f7591ad70f4d694e42d5c7c40440dbf5ca793b70fac0151a07"

// shakaImage is Shaka Packager v3.9.3's immutable multi-arch manifest. The
// oracle selects linux/amd64 below; the corresponding child manifest is
// sha256:ae1a708f273b3fbff26b603802314fad4220fdf47ee3a6824aa7fa3d7bc21d93.
const shakaImage = "google/shaka-packager@sha256:3cc287d86a3d291a8b102c636b9c2bdd51f14cdbe7812f79254414e25de897e9"

const inputPlaceholder = "{input}"

// oracle is one containerized reader.
type oracle struct {
	name  string
	image string

	// argv is the command with inputPlaceholder replaced by the mounted file.
	// argv[0] is also the entrypoint, because these images set one of their own.
	argv []string

	// match narrows a reader to artifacts it genuinely understands. A nil match
	// reads every input. Shaka uses this to state its init-only coverage openly.
	match func(segmentGolden) bool
}

func main() {
	check := flag.Bool("check", false, "compare the committed oracles instead of rewriting them")
	flag.Parse()

	if err := run(*check); err != nil {
		fmt.Fprintf(os.Stderr, "oracle: %v\n", err)
		os.Exit(1)
	}
}

func run(check bool) error {
	if err := requireDocker(); err != nil {
		return err
	}
	if err := pullOracleImages(); err != nil {
		return err
	}
	if err := os.MkdirAll(oracleDir, 0o755); err != nil {
		return fmt.Errorf("preparing %s: %w", oracleDir, err)
	}

	// The input is this package's own committed output: the init and media segment
	// goldens the fragment tests pin. Feeding the oracles anything else would make
	// the diff a statement about two fixtures rather than about this packager.
	inputs, err := packagerGoldens()
	if err != nil {
		return err
	}

	var failures []error
	counts := make(map[string]int, len(oracles))
	expectedPaths := make([]string, 0, len(inputs)*len(oracles))
	// Derived from the same slice the paths below are, so a reader added here
	// without a thought for the extras check still has its outputs checked, and
	// a reader removed still leaves its committed outputs behind as obsolete.
	oracleSuffixes := make([]string, 0, len(oracles))
	for _, oracle := range oracles {
		oracleSuffixes = append(oracleSuffixes, "."+oracle.name+".txt")
	}
	for _, input := range inputs {
		for _, oracle := range oracles {
			if oracle.match != nil && !oracle.match(input) {
				continue
			}
			path := filepath.Join(oracleDir, input.name+"."+oracle.name+".txt")
			expectedPaths = append(expectedPaths, path)
			counts[oracle.name]++
			produced, produceErr := oracle.read(input.path)
			if produceErr != nil {
				failures = append(failures, fmt.Errorf("%s over %s: %w", oracle.name, input.name, produceErr))
				continue
			}

			if !check {
				if err := os.WriteFile(path, produced, 0o644); err != nil {
					return fmt.Errorf("writing %s: %w", path, err)
				}
				fmt.Printf("oracle: wrote %s\n", path)
				continue
			}

			committed, readErr := os.ReadFile(path)
			if readErr != nil {
				failures = append(failures, fmt.Errorf(
					"%s is missing: run `cd internal/packager && go run oracle.go`", path))
				continue
			}
			if !bytes.Equal(committed, produced) {
				failures = append(failures, fmt.Errorf(
					"%s has drifted:\n%s", path, firstDifference(committed, produced)))
			}
		}
	}
	if check {
		unexpected, err := packager.UnexpectedOracleFiles(oracleDir, oracleSuffixes, expectedPaths)
		if err != nil {
			return fmt.Errorf("checking the oracle file set: %w", err)
		}
		for _, path := range unexpected {
			failures = append(failures, fmt.Errorf(
				"%s is obsolete: remove it after confirming its source golden was removed; regeneration does not delete files", path))
		}
	}

	if len(failures) > 0 {
		return errors.Join(failures...)
	}
	if check {
		readings := make([]string, 0, len(oracles))
		total := 0
		for _, oracle := range oracles {
			readings = append(readings, fmt.Sprintf("%s=%d", oracle.name, counts[oracle.name]))
			total += counts[oracle.name]
		}
		fmt.Printf("oracle: %d readings diff clean (%s)\n", total, strings.Join(readings, ", "))
	}
	return nil
}

// pullOracleImages separates acquisition from evidence. On a cold host,
// `docker run` writes pull progress to stderr; read appends stderr to each
// oracle, so allowing the first reading to pull would make its committed output
// depend on whether that host happened to have the image cached. Pull once and
// discard progress before any reader runs. A missing digest or registry failure
// remains a named, fail-closed error.
func pullOracleImages() error {
	seen := map[string]bool{}
	for _, oracle := range oracles {
		if seen[oracle.image] {
			continue
		}
		seen[oracle.image] = true
		command := exec.Command("docker", "pull", "--platform", "linux/amd64", oracle.image)
		var stderr bytes.Buffer
		command.Stderr = &stderr
		if err := command.Run(); err != nil {
			return fmt.Errorf("pulling pinned oracle image %s: %w\n%s", oracle.image, err, stderr.String())
		}
	}
	return nil
}

// segmentGolden is one of this package's committed artifacts, by the name the oracle
// files take from it.
type segmentGolden struct {
	name string
	path string
}

// packagerGoldens lists the init and media segments the fragment tests pin. They are
// found rather than listed, so a new golden joins the conformance lane by existing.
func packagerGoldens() ([]segmentGolden, error) {
	var found []segmentGolden

	err := filepath.WalkDir("testdata", func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".golden") {
			return nil
		}
		if strings.Contains(path, string(filepath.Separator)+"oracle"+string(filepath.Separator)) {
			return nil
		}
		// Only the fMP4 goldens; the text ones describe boxes rather than being
		// them.
		name := strings.TrimSuffix(filepath.Base(path), ".golden")
		if !strings.Contains(name, "init") && !strings.Contains(name, "segment") {
			return nil
		}
		if strings.Contains(name, "boxes") {
			return nil
		}
		found = append(found, segmentGolden{name: name, path: path})
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing this package's goldens: %w", err)
	}
	if len(found) == 0 {
		return nil, errors.New("no fMP4 goldens under testdata; run `go test ./internal/packager` first")
	}

	sort.Slice(found, func(i, j int) bool { return found[i].name < found[j].name })
	return found, nil
}

// read runs the oracle over one file, with the file's directory mounted read-only
// and no network. The container gets nothing it does not need, which is also what
// keeps its output a function of the file.
func (o oracle) read(path string) ([]byte, error) {
	absolute, err := filepath.Abs(filepath.Dir(path))
	if err != nil {
		return nil, fmt.Errorf("resolving %s: %w", path, err)
	}

	args := []string{
		"run", "--rm", "--network=none",
		"--platform", "linux/amd64",
		"--volume", absolute + ":/work:ro",
		"--entrypoint", o.argv[0],
		o.image,
	}
	input := "/work/" + filepath.Base(path)
	for _, arg := range o.argv[1:] {
		args = append(args, strings.ReplaceAll(arg, inputPlaceholder, input))
	}

	command := exec.Command("docker", args...)
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr

	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("%s: %w\n%s", o.argv[0], err, stderr.String())
	}
	// These tools write their findings to stdout and their remarks to stderr, and
	// the remarks are part of the reading: "movie fragment but no moov" is what a
	// bare CMAF segment is supposed to provoke, so a change in it is a change worth
	// seeing.
	return normalize(append(stdout.Bytes(), stderr.Bytes()...)), nil
}

// ansiEscape matches the colour codes these tools emit when they think they are
// talking to a terminal. They carry no information and they would make a diff
// unreadable.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

// normalize strips what changes between runs or between hosts and keeps what a
// packager cannot be free about: the box tree and the timing fields, which is the
// part PKG-15 calls byte-exact.
//
// What is dropped is deliberately narrow. A path is where the file happened to be
// mounted; a docker platform notice is a property of the host; a creation time is a
// property of the run. Everything else stays, including the tools' warnings, because
// a warning that appears or disappears is a change in the boxes.
func normalize(out []byte) []byte {
	var kept []string
	for _, line := range strings.Split(string(out), "\n") {
		trimmed := strings.TrimRight(ansiEscape.ReplaceAllString(line, ""), " \t\r")
		lower := strings.ToLower(trimmed)

		switch {
		case trimmed == "":
			continue
		case strings.Contains(lower, "/work/"):
			continue
		case strings.HasPrefix(lower, "warning: the requested image's platform"):
			continue
		case strings.Contains(lower, "created") || strings.Contains(lower, "modified"):
			continue
		}
		kept = append(kept, trimmed)
	}
	return []byte(strings.Join(kept, "\n") + "\n")
}

// daemonProbeTimeout bounds the "is the daemon up" question. An unreachable daemon
// does not always refuse — a half-started Docker Desktop leaves the socket open and
// answers nothing — so without a deadline this target hangs rather than failing, and
// a nightly job that hangs is worse than one that goes red.
const daemonProbeTimeout = 10 * time.Second

// requireDocker fails with the sentence a developer needs rather than with an exec
// error. This is the one piece of knowledge the conformance lane holds that the
// hermetic lane does not, and it says so where a developer reads it.
func requireDocker() error {
	if _, err := exec.LookPath("docker"); err != nil {
		return errors.New("docker is not on PATH; the oracle lane runs Shaka and GPAC in containers " +
			"and is deliberately not part of `make check`")
	}

	ctx, cancel := context.WithTimeout(context.Background(), daemonProbeTimeout)
	defer cancel()

	probe := exec.CommandContext(ctx, "docker", "info")
	if err := probe.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("docker did not answer within %v; the daemon is installed but not reachable",
				daemonProbeTimeout)
		}
		return fmt.Errorf("docker is installed but not running: %w", err)
	}
	return nil
}

// firstDifference renders where two outputs stopped agreeing, with a little context
// either side — the same shape internal/testgolden's diff takes, for the same
// reason.
func firstDifference(want, got []byte) string {
	wantLines := strings.Split(string(want), "\n")
	gotLines := strings.Split(string(got), "\n")

	for i := range max(len(wantLines), len(gotLines)) {
		wantLine, gotLine := at(wantLines, i), at(gotLines, i)
		if wantLine == gotLine {
			continue
		}
		var out strings.Builder
		for context := max(0, i-3); context < i; context++ {
			fmt.Fprintf(&out, "  %s\n", at(wantLines, context))
		}
		fmt.Fprintf(&out, "- %s\n+ %s\n", wantLine, gotLine)
		return out.String()
	}
	return "the two differ in length only"
}

func at(lines []string, i int) string {
	if i < len(lines) {
		return lines[i]
	}
	return ""
}
