package ingest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The fuzz-target floor (ING-12).
//
// `make fuzz-targets` discovers the nightly lane's matrix rather than reading a
// list — the workflow says why, and the consequence is that nothing in this
// repository writes a target's name down. That is the right arrangement for the
// matrix and it leaves one hole: a target can be deleted, renamed out of the
// `Fuzz` prefix, or moved into a build-tagged file, and no gate anywhere says a
// word. The lane would simply get smaller.
//
// So these two tests are the list, in the one form that cannot rot: the nine
// targets this package owns by name, and a floor on how many the tree has. The
// floor moves up when a target is added and is never lowered to make a change
// fit — the rule auth_test.go's route count is under, and for the same reason.
//
// They shell nothing. `go test -list` cannot be run from inside a test without
// making `make check` recursive, so the targets are found the way
// internal/live's fixture-claims gate finds its markers: go/ast over the tree.
// Reading the source rather than asking the toolchain also catches the one shape
// a `-list` run would hide, because it would not compile it — a target moved
// behind a build tag.

// fuzzTargetFloor is how many native Go fuzz targets this repository has.
//
// Twenty at first: thirteen over the transport-stream demux and the preview decoder; six
// in this package, one per parser of its doors plus FuzzRTPDepacketize; and one over the
// mp4ff parameter-set wrap, which dev-158 found was where the allocations mp4ff v0.56.0
// bounded are actually reached. Twenty-one since FuzzPreviewImage, over the
// decode-to-image half a thumbnail tile is made from (dev-479). Twenty-four since dev-1090's
// three law targets, which search a property over generated inputs rather than a parser
// over bytes, and twenty-five since its fourth, law 1's, which landed with the fix it
// exposed (dev-1239). Twenty-six since FuzzHLSPlaylist, over hls-pull's playlist parser
// (dev-1248), twenty-seven since FuzzHLSPullPlace, over hls-pull's PDT placement
// (dev-1335), and twenty-eight since FuzzParse, over internal/ads's SCTE-35 sections.
const fuzzTargetFloor = 28

// ingestFuzzTargets is every fuzz target in this package, named.
//
// Named and not counted, because the name is what the nightly matrix runs and
// what a crasher report cites: a target renamed loses its accumulated corpus
// under $GOCACHE/fuzz and its cache key in the workflow, which is a silent
// reset of the lane rather than a failure.
var ingestFuzzTargets = []string{
	"FuzzAFailoverOnOneClockCarriesEveryInstantOnce",
	"FuzzCMAFIngestFragment",
	"FuzzCMAFIngestPathAndAuth",
	"FuzzERTMPSequenceHeader",
	"FuzzERTMPVideoTag",
	"FuzzHLSPlaylist",
	"FuzzHLSPullPlace",
	"FuzzParseStreamID",
	"FuzzRTPDepacketize",
}

// TestEveryNewParserIsAFuzzTargetAndTheFloorNeverDrops is what
// `make fuzz-targets` cannot assert about itself.
func TestEveryNewParserIsAFuzzTargetAndTheFloorNeverDrops(t *testing.T) {
	t.Parallel()

	root := ingestRepositoryRoot(t)
	found := fuzzTargetsInTree(t, root)

	if len(found) < fuzzTargetFloor {
		t.Errorf("the tree has %d fuzz targets and the floor is %d;\n"+
			"  a target that disappeared takes a lane with it — fix the target, never the floor:\n  %v",
			len(found), fuzzTargetFloor, found)
	}
	if len(found) > fuzzTargetFloor {
		t.Errorf("the tree has %d fuzz targets and the floor is %d;\n"+
			"  raise fuzzTargetFloor to %d in the same commit as the new target",
			len(found), fuzzTargetFloor, len(found))
	}

	names := make([]string, 0, len(found))
	for name := range found {
		names = append(names, name)
	}
	slices.Sort(names)

	for _, want := range ingestFuzzTargets {
		where, listed := found[want]
		if !listed {
			t.Errorf("%s is not a fuzz target in this tree; the targets are %v", want, names)
			continue
		}
		if where != filepath.Join("internal", "ingest") {
			t.Errorf("%s lives in %s and this package's own targets are asserted here", want, where)
		}
	}

	// The converse: a tenth target in this package is a target this list does
	// not name, which is how the list stays the list rather than a sample.
	for name, where := range found {
		if where != filepath.Join("internal", "ingest") {
			continue
		}
		if !slices.Contains(ingestFuzzTargets, name) {
			t.Errorf("%s is a fuzz target in this package and ingestFuzzTargets does not name it", name)
		}
	}
}

// contributionFuzzTargets are the contribution doors' targets, mapped to the
// package each lives in.
//
// The four that arrived with the three doors, the paramset wrap dev-158 found was
// uncovered, and FuzzRTPDepacketize — which is older than the doors and is here
// because its layout is the one every new corpus copies.
var contributionFuzzTargets = map[string]string{
	"FuzzParseStreamID":         "internal/ingest",
	"FuzzERTMPVideoTag":         "internal/ingest",
	"FuzzERTMPSequenceHeader":   "internal/ingest",
	"FuzzCMAFIngestFragment":    "internal/ingest",
	"FuzzCMAFIngestPathAndAuth": "internal/ingest",
	"FuzzRTPDepacketize":        "internal/ingest",
	"FuzzParamSets":             "internal/paramsets",
}

// TestEveryContributionFuzzTargetCarriesACommittedSeedCorpus is what makes
// `make check` run any of this. `check` never fuzzes — seconds of fuzzing prove
// nothing — so the committed corpus under testdata/fuzz/<Target>/ is the whole
// of what every developer's gate exercises, and a target with an empty one is a
// target the gate does not reach.
//
// It is scoped to the contribution doors' targets rather than the tree's: four
// of the twelve older ones seed themselves in code only, which is a gap worth
// closing. Naming the set here keeps the assertion honest about which targets it
// speaks for.
func TestEveryContributionFuzzTargetCarriesACommittedSeedCorpus(t *testing.T) {
	t.Parallel()

	root := ingestRepositoryRoot(t)
	inTree := fuzzTargetsInTree(t, root)

	for name, where := range contributionFuzzTargets {
		if found, listed := inTree[name]; !listed {
			t.Errorf("%s is not a fuzz target in this tree", name)
			continue
		} else if found != filepath.FromSlash(where) {
			t.Errorf("%s lives in %s and this list says %s", name, found, where)
			continue
		}
		corpus := filepath.Join(root, filepath.FromSlash(where), "testdata", "fuzz", name)
		entries, err := os.ReadDir(corpus)
		if err != nil {
			t.Errorf("%s has no committed seed corpus at %s/testdata/fuzz/%s: %v", name, where, name, err)
			continue
		}
		seeds := 0
		for _, entry := range entries {
			if !entry.IsDir() {
				seeds++
			}
		}
		if seeds == 0 {
			t.Errorf("%s's corpus directory holds no seed", name)
		}
	}
}

// TestTheFragmentCorpusCarriesEveryAllocationShapeTheBumpBounded pins the seeds
// by the shape they are, rather than by counting files.
//
// Four shapes came out of the mp4ff v0.56.0 changelog — a malformed SPS, a
// malformed PPS, a malformed VPS, and a header missing a box the receiver reads
// — and dev-158 found a fifth the changelog does not mention: an `alst` sample-group
// entry whose declared description length is not bounded against the box it came
// out of, which turns 478 bytes into about 4 GB of `[]uint16` (dev-170). That one is
// the reason this test names shapes: it is unfixed upstream, so its seed is the
// only thing standing between the next reader and re-finding it.
func TestTheFragmentCorpusCarriesEveryAllocationShapeTheBumpBounded(t *testing.T) {
	t.Parallel()

	entries, err := os.ReadDir(filepath.Join("testdata", "fuzz", "FuzzCMAFIngestFragment"))
	if err != nil {
		t.Fatalf("reading the fragment corpus: %v", err)
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		names = append(names, entry.Name())
	}

	for shape, substring := range map[string]string{
		"a malformed SPS inside an avcC":                       "avcc-malformed-sps",
		"a malformed PPS inside an avcC":                       "avcc-malformed-pps",
		"a malformed VPS inside an hvcC":                       "hvcc-malformed-vps",
		"a header missing a box the receiver reads":            "trak-with-no-tkhd",
		"the alst description length nothing bounds (dev-170)": "alst",
	} {
		if !slices.ContainsFunc(names, func(name string) bool {
			return strings.Contains(name, substring)
		}) {
			t.Errorf("no seed in the fragment corpus carries %s (looked for %q);\n  the corpus is %v",
				shape, substring, names)
		}
	}
}

// ingestRepositoryRoot is two directories up, checked rather than assumed.
func ingestRepositoryRoot(t *testing.T) string {
	t.Helper()

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("locating the repository root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("../.. is not the module root: %v", err)
	}
	return root
}

// fuzzTargetsInTree is `go test -list '^Fuzz' ./...` read off the source: every
// exported function named Fuzz* whose one parameter is a *testing.F, mapped to
// the directory it is declared in, relative to the root.
func fuzzTargetsInTree(t *testing.T, root string) map[string]string {
	t.Helper()

	targets := map[string]string{}
	fileSet := token.NewFileSet()

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || name == "testdata" || name == "node_modules" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		parsed, err := parser.ParseFile(fileSet, path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Errorf("parsing %s: %v", path, err)
			return nil
		}
		for _, declaration := range parsed.Decls {
			function, isFunction := declaration.(*ast.FuncDecl)
			switch {
			case !isFunction, function.Recv != nil:
				continue
			case !strings.HasPrefix(function.Name.Name, "Fuzz"):
				continue
			case !takesATestingF(function):
				continue
			}
			where, err := filepath.Rel(root, filepath.Dir(path))
			if err != nil {
				t.Fatalf("locating %s: %v", path, err)
			}
			if already, twice := targets[function.Name.Name]; twice {
				t.Errorf("%s is declared in both %s and %s", function.Name.Name, already, where)
			}
			targets[function.Name.Name] = where
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking the tree: %v", err)
	}
	if len(targets) == 0 {
		t.Fatal("this gate found no fuzz target at all, which means it is reading the wrong tree")
	}
	return targets
}

// takesATestingF is the half of the signature that separates a fuzz target from
// an ordinary function whose name happens to start with Fuzz.
func takesATestingF(function *ast.FuncDecl) bool {
	parameters := function.Type.Params
	if parameters == nil || len(parameters.List) != 1 {
		return false
	}
	pointer, isPointer := parameters.List[0].Type.(*ast.StarExpr)
	if !isPointer {
		return false
	}
	selector, isSelector := pointer.X.(*ast.SelectorExpr)
	if !isSelector || selector.Sel.Name != "F" {
		return false
	}
	pkg, isIdentifier := selector.X.(*ast.Ident)
	return isIdentifier && pkg.Name == "testing"
}
