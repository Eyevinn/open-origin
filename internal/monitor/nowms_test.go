package monitor

import (
	"go/ast"
	"go/parser"
	"go/printer"
	"go/token"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// There are two notions of "now" in this service and keeping them apart is a
// correctness requirement, not a style preference. The pipeline's clock drives
// grid anchoring, prft and heartbeat cadence; a request's ?nowMS says what a
// manifest should look like at an instant (OUT-6). If a request could supply the
// pipeline's clock, a caller could move a channel's grid.
//
// The first tests here check the behaviour. The last two check the structure,
// because behaviour tests only cover the paths that exist today and the claim is
// about the paths that must never exist.

// viewEpoch is the instant the handler's clock is scripted to.
var viewEpoch = time.Date(2026, time.August, 14, 12, 0, 0, 0, time.UTC)

// countingClock reports a fixed instant and counts the readings, so a test can
// tell "fell back to the clock" from "did not need it".
type countingClock struct {
	now   time.Time
	reads atomic.Int64
}

func (c *countingClock) Now() time.Time {
	c.reads.Add(1)
	return c.now
}

func (c *countingClock) Since(t time.Time) time.Duration { return c.now.Sub(t) }

var _ timing.Clock = (*countingClock)(nil)

// TestAnAbsentNowMSFallsBackToTheInjectedClock: the fallback is the handler's
// own clock rather than time.Now, so a test pins view time by scripting the same
// clock it pins production time with.
func TestAnAbsentNowMSFallsBackToTheInjectedClock(t *testing.T) {
	clock := &countingClock{now: viewEpoch}
	request := httptest.NewRequest("GET", "/manifest.mpd", nil)

	nowMS, err := nowMSFromQuery(request, clock)
	if err != nil {
		t.Fatalf("nowMSFromQuery: %v", err)
	}
	if want := viewEpoch.UnixMilli(); nowMS != want {
		t.Errorf("nowMS = %d, want the clock's %d", nowMS, want)
	}
	if reads := clock.reads.Load(); reads != 1 {
		t.Errorf("the clock was read %d times, want exactly once", reads)
	}
}

// TestASuppliedNowMSReachesOnlyTheManifestInput: the parameter's whole journey
// is one field. Everything else about the input is the caller's, and the clock
// is not consulted at all — a supplied view instant does not become a clock
// reading anywhere.
func TestASuppliedNowMSReachesOnlyTheManifestInput(t *testing.T) {
	clock := &countingClock{now: viewEpoch}
	assembled := api.ManifestInput{
		Grid:     api.GridConfig{SegmentDuration: 480000, Timescale: 240000},
		Protocol: api.ProtocolDASH,
		Window:   api.Window{From: viewEpoch.Add(-time.Hour)},
		NowMS:    -1, // whatever the assembler put here must be replaced
	}

	request := httptest.NewRequest("GET", "/manifest.mpd?nowMS=1786700000000", nil)
	got, err := viewInput(assembled, request, clock)
	if err != nil {
		t.Fatalf("viewInput: %v", err)
	}

	if got.NowMS != 1786700000000 {
		t.Errorf("NowMS = %d, want the request's 1786700000000", got.NowMS)
	}
	if reads := clock.reads.Load(); reads != 0 {
		t.Errorf("the clock was read %d times for a request that stated its own view time", reads)
	}

	// Nothing else moved: comparing with NowMS equalized isolates the one field
	// the request is allowed to set.
	got.NowMS = assembled.NowMS
	if !reflect.DeepEqual(got, assembled) {
		t.Errorf("viewInput changed more than NowMS:\n got  %+v\n want %+v", got, assembled)
	}
}

// TestAMalformedNowMSIsAnError: ?nowMS exists so a manifest can be reproduced
// exactly. A typo that quietly rendered live time instead would make precisely
// the tests it exists for flaky, and the flake would look like a packager bug.
func TestAMalformedNowMSIsAnError(t *testing.T) {
	cases := []string{"?nowMS=soon", "?nowMS=1.5", "?nowMS=-1", "?nowMS="}

	for _, query := range cases {
		t.Run(query, func(t *testing.T) {
			clock := &countingClock{now: viewEpoch}
			request := httptest.NewRequest("GET", "/manifest.mpd"+query, nil)

			nowMS, err := nowMSFromQuery(request, clock)
			if query == "?nowMS=" {
				// An empty value is an absent one: a client that built a URL from
				// an unset variable asked for live, and saying so is friendlier
				// than a 400 nobody can act on.
				if err != nil {
					t.Fatalf("an empty %s was rejected: %v", viewTimeParameter, err)
				}
				return
			}
			if err == nil {
				t.Fatalf("%s was accepted as %d", query, nowMS)
			}
			if !strings.Contains(err.Error(), viewTimeParameter) {
				t.Errorf("error %q does not name the parameter it rejected", err)
			}
		})
	}
}

// TestRequestTimeIsReadInExactlyOnePlace is the structural half of the claim.
// The behaviour above proves this handler reads ?nowMS correctly; this proves
// nothing else reads it at all, so "in exactly one place" is a property of the
// tree rather than of a reviewer's memory.
func TestRequestTimeIsReadInExactlyOnePlace(t *testing.T) {
	const reader = "internal/monitor/handler.go"

	var found []string
	forEachSourceFile(t, func(path string, file *ast.File) {
		ast.Inspect(file, func(node ast.Node) bool {
			literal, ok := node.(*ast.BasicLit)
			if ok && literal.Kind == token.STRING && literal.Value == `"`+viewTimeParameter+`"` {
				found = append(found, path)
			}
			return true
		})
	})

	if len(found) != 1 || found[0] != reader {
		t.Errorf("the %s query parameter is named in %v, want only %s;\n"+
			"  view time is read once and travels as api.ManifestInput.NowMS (OUT-6, NFR-5)",
			viewTimeParameter, found, reader)
	}
}

// TestNoCodePathTurnsARequestIntoAClock is the other structural half. A request
// can only reach the pipeline's clock if some function turns one into the other,
// so the tree must contain no function that sees an *http.Request and produces a
// timing.Clock — and exactly one that sees a request and an api.ManifestInput
// together.
func TestNoCodePathTurnsARequestIntoAClock(t *testing.T) {
	const bridge = "internal/monitor/handler.go"

	var bridges []string
	forEachSourceFile(t, func(path string, file *ast.File) {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || !mentions(fn.Type.Params, "*http.Request") {
				continue
			}

			if mentions(fn.Type.Results, "timing.Clock") || mentions(fn.Type.Results, "Clock") {
				t.Errorf("%s: %s takes an *http.Request and returns a clock;\n"+
					"  production time is constructor-injected, and a request must not be able to\n"+
					"  supply the clock a channel's grid is anchored to (NFR-5)", path, fn.Name.Name)
			}
			if mentions(fn.Type.Params, "api.ManifestInput") || mentions(fn.Type.Results, "api.ManifestInput") {
				bridges = append(bridges, path+":"+fn.Name.Name)
			}
		}
	})

	if len(bridges) != 1 || !strings.HasPrefix(bridges[0], bridge+":") {
		t.Errorf("functions bridging *http.Request and api.ManifestInput: %v;\n"+
			"  want exactly one, in %s", bridges, bridge)
	}
}

// mentions reports whether any field in the list has the given type expression,
// rendered as source. It compares text rather than types because the check is
// over the whole module and loading type information for it would cost more than
// the check is worth.
func mentions(fields *ast.FieldList, typeExpr string) bool {
	if fields == nil {
		return false
	}

	for _, field := range fields.List {
		var rendered strings.Builder
		if err := printer.Fprint(&rendered, token.NewFileSet(), field.Type); err != nil {
			continue
		}
		if rendered.String() == typeExpr {
			return true
		}
	}
	return false
}

// forEachSourceFile parses every non-test Go file in the module and hands it to
// visit, with the module-relative path. Test files are excluded: the rules above
// are about what the shipped binary can do.
func forEachSourceFile(t *testing.T, visit func(path string, file *ast.File)) {
	t.Helper()

	root := moduleRoot(t)
	fset := token.NewFileSet()

	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if name := entry.Name(); name == ".git" || name == "testdata" {
				return fs.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}

		file, parseErr := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if parseErr != nil {
			return parseErr
		}
		relative, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		visit(filepath.ToSlash(relative), file)
		return nil
	})
	if err != nil {
		t.Fatalf("walking the module: %v", err)
	}
}

// moduleRoot finds the directory holding go.mod by walking up from the test's
// working directory.
func moduleRoot(t *testing.T) string {
	t.Helper()

	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getting the working directory: %v", err)
	}

	for {
		if _, statErr := os.Stat(filepath.Join(dir, "go.mod")); statErr == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test's working directory")
		}
		dir = parent
	}
}
