package live

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// This file is the untagged half of internal/live: playlist parsing, HTTP
// availability probing, Prometheus metric parsing, and the diagnostic health/
// verdict arithmetic, all runnable under ordinary `go test` with no ffmpeg,
// process, or socket. It exists separately from the `//go:build live` files so
// this logic is checked on every `make check` run rather than only when a live
// scenario happens to exercise it.
//
// The two regression cases are historical probe failures, not made-up edge
// cases: TestAGapMarkerAppliesToTheNextURI pins that #EXT-X-GAP applies to the
// *next* URI rather than accumulating, and
// TestACleanPlaylistReportsItsRowsRatherThanThousandsOfDefects pins that a
// position ending "...4.m4s" keeps its digit 4 rather than being mangled by a
// naive `tr -d` cleanup that once turned a clean playlist into thousands of
// false defects. diagnosticHealthEvidence and diagnosticVerdict are the
// evidence gate TestReproducesOpenEveryPositionMarkedFinding depends on in
// smoke_live_test.go: a run is never called healthy on counts alone, and an
// unhealthy run reports inconclusive rather than a false reproduction or a
// false fix.

// The four verdicts TestReproducesOpenEveryPositionMarkedFinding can reach.
//
// The signature they replace was `exact-reproduction-120-of-120-audio-positions
// -marked-gap`, and it could not be met by any correct build. It asked for
// every one of 120 audio positions on a *healthy* feed to be marked
// EXT-X-GAP -- coherent only if audio positions were once routinely absent
// while nothing was wrong, which they are not. The reproducer never
// interrupted anything, so there was nothing to mark, and it measured
// `gap200=0 gap404=0 plain200=120 plain404=0` -- every position serving real
// content -- byte-for-byte identically on two runs two days apart. A stable
// measurement of a healthy channel, reported as a changed signature.
//
// What replaces it is a claim about an interruption rather than about a count:
// **a position the channel could not fill is advertised as EXT-X-GAP, and no
// position it could not fill is advertised without one.** Plain404 -- a
// position offered with no marker that does not serve -- is the defect, and it
// is the exact inverse of what TestNewlyAdvertisedPositionIsImmediatelyAvailable
// asserts on the happy path. Gap404 is the correct handling of a real miss, and
// its absence means the run never produced one, which is a statement about the
// harness and not about the build.
const (
	diagnosticEveryMissMarked = "every-missed-audio-position-marked-gap"
	diagnosticUnmarkedMiss    = "unmarked-missed-audio-position"
	diagnosticNoMissProduced  = "inconclusive-no-missed-position-produced"
	diagnosticInconclusive    = "inconclusive-unhealthy"
)

type Position struct {
	Number int64
	URI    string
	Gap    bool
	// Duration is the EXTINF the URI is listed under — the duration the
	// playlist advertises, which #70's flap lane holds the bytes to.
	Duration time.Duration
	// Init is the EXT-X-MAP in force for the URI, resolved the way the URI is.
	Init string
}

type PositionResult struct {
	Position
	Status int
}

type AvailabilityReport struct {
	Gap200, Gap404, Plain200, Plain404 int
	Unexpected                         map[string]int
	Positions                          []PositionResult
}

func ParseMediaPlaylist(base *url.URL, body []byte) ([]Position, error) {
	scanner := bufio.NewScanner(bytes.NewReader(body))
	gap := false
	var duration time.Duration
	init := ""
	sequence := int64(0)
	next := int64(0)
	var positions []Position
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			value := strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")
			var err error
			sequence, err = strconv.ParseInt(value, 10, 64)
			if err != nil {
				return nil, fmt.Errorf("media sequence %q: %w", value, err)
			}
			next = sequence
		case line == "#EXT-X-GAP":
			gap = true
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			seconds, err := strconv.ParseFloat(value, 64)
			if err != nil {
				return nil, fmt.Errorf("EXTINF %q: %w", value, err)
			}
			duration = time.Duration(math.Round(seconds * float64(time.Second)))
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			_, quoted, found := strings.Cut(line, `URI="`)
			if !found {
				return nil, fmt.Errorf("EXT-X-MAP without a URI: %q", line)
			}
			value, _, _ := strings.Cut(quoted, `"`)
			reference, err := url.Parse(value)
			if err != nil {
				return nil, fmt.Errorf("EXT-X-MAP URI %q: %w", value, err)
			}
			init = base.ResolveReference(reference).String()
		case line == "" || strings.HasPrefix(line, "#"):
			continue
		default:
			reference, err := url.Parse(line)
			if err != nil {
				return nil, fmt.Errorf("playlist URI %q: %w", line, err)
			}
			positions = append(positions, Position{
				Number: next, URI: base.ResolveReference(reference).String(), Gap: gap, Duration: duration, Init: init,
			})
			next++
			gap = false
			duration = 0
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return positions, nil
}

func ProbeAvailability(ctx context.Context, client *http.Client, positions []Position) (AvailabilityReport, error) {
	report := AvailabilityReport{Unexpected: map[string]int{}}
	for _, position := range positions {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, position.URI, nil)
		if err != nil {
			return report, err
		}
		response, err := client.Do(req)
		if err != nil {
			return report, fmt.Errorf("fetching %s: %w", position.URI, err)
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		classifyProbe(&report, position, response.StatusCode)
	}
	return report, nil
}

func classifyProbe(report *AvailabilityReport, position Position, status int) {
	report.Positions = append(report.Positions, PositionResult{Position: position, Status: status})
	switch {
	case position.Gap && status == http.StatusOK:
		report.Gap200++
	case position.Gap && status == http.StatusNotFound:
		report.Gap404++
	case !position.Gap && status == http.StatusOK:
		report.Plain200++
	case !position.Gap && status == http.StatusNotFound:
		report.Plain404++
	default:
		report.Unexpected[fmt.Sprintf("gap=%t status=%d", position.Gap, status)]++
	}
}

// probeToleratingHangs is ProbeAvailability for a run that deliberately breaks
// the feed it is probing, where a fetch that never answers is a measurement
// rather than a reason to stop.
//
// It exists because of what the first interrupted run measured. The origin
// streams a segment as it grows and writes no Content-Length, so the response
// headers do not reach the client until the first chunk does (origin.go's
// serveMedia and stream, and OUT-3/OUT-7 behind them). Cut the leg and the
// position at the live edge is open with nothing in it: the fetch holds until
// the writer abandons the segment at its deadline, which is longer than this
// harness's two-second client timeout. ProbeAvailability turns that into an
// error and the run aborts three seconds after the cut, having measured
// nothing.
//
// A no-response is recorded under Unexpected with Status 0 and is deliberately
// *not* folded into the marked/unmarked verdict. An unmarked position that has
// not answered yet is a position the packager still expects to fill -- it has
// not missed its deadline -- so calling it an unmarked miss would invent a
// finding out of the harness's own impatience.
func probeToleratingHangs(ctx context.Context, client *http.Client, positions []Position) AvailabilityReport {
	report := AvailabilityReport{Unexpected: map[string]int{}}
	for _, position := range positions {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, position.URI, nil)
		if err != nil {
			report.Unexpected[fmt.Sprintf("gap=%t status=unrequestable", position.Gap)]++
			continue
		}
		response, err := client.Do(req)
		if err != nil {
			report.Positions = append(report.Positions, PositionResult{Position: position, Status: 0})
			report.Unexpected[fmt.Sprintf("gap=%t status=no-response", position.Gap)]++
			continue
		}
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
		classifyProbe(&report, position, response.StatusCode)
	}
	return report
}

func ParseMetrics(body []byte) map[string]float64 {
	values := map[string]float64{}
	scanner := bufio.NewScanner(bytes.NewReader(body))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if value, err := strconv.ParseFloat(fields[1], 64); err == nil {
			values[fields[0]] = value
		}
	}
	return values
}

// sampleRow is one line of hack/tsfeed/sample.py's stdout: the three growth
// series a soak gates on, at the instant the sampler read them.
type sampleRow struct {
	AtSeconds  float64 `json:"atSeconds"`
	RSSMB      float64 `json:"rssMB"`
	Goroutines int     `json:"goroutines"`
	FDs        int     `json:"fds"`
}

// parseSamplerOutput reads sample.py's own printed columns positionally
// (whitespace-split; every column sample.py prints is itself whitespace-free --
// "fresh(...)" values and the trailing "lifecycle/health" column both use "/"
// rather than a space as their internal separator) rather than re-deriving
// RSS/goroutines/fds from /metrics directly, so the evidence in the Markdown
// report is provably the same text sample.py's own stdout carries.
//
// Positional is the whole hazard, and it is why this function and its test are
// here rather than behind `//go:build live` with the two soak lanes that call
// it. The failure mode of every guard below is `continue`: a row that does not
// parse is dropped silently, and a row that parses as the wrong quantity is
// kept silently. So a column added to sample.py at or before index 7 does not
// break this parser -- it makes the filler soak compare goroutine counts as
// megabytes for two hours and pass. TestTheSamplerColumnsAreReadWhereSamplePy
// PrintsThem feeds it a committed line of real sample.py output and is the only
// thing that can see that; keep the line, and add the next column at the end.
func parseSamplerOutput(text string) []sampleRow {
	var rows []sampleRow
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 9 {
			continue
		}
		at, err := strconv.ParseFloat(fields[0], 64)
		if err != nil {
			continue // the header row, or a line sample.py never printed as data
		}
		rss, rssErr := strconv.ParseFloat(fields[6], 64)
		goroutines, goroutinesErr := strconv.Atoi(fields[7])
		fds, fdsErr := strconv.Atoi(fields[8])
		if rssErr != nil || goroutinesErr != nil || fdsErr != nil {
			continue
		}
		rows = append(rows, sampleRow{AtSeconds: at, RSSMB: rss, Goroutines: goroutines, FDs: fds})
	}
	return rows
}

// samplerFixture is real `hack/tsfeed/sample.py` stdout, captured verbatim on
// 2026-09-12 against a stub control listener: the header row it prints once and
// three data rows. It is committed rather than hand-written because a
// hand-written line is a restatement of what this parser already believes, and
// what is under test is exactly the disagreement between the two files.
const samplerFixture = `     t     state restarts         fresh(v720/a-main)  dropped  refused  rssMB goroutines    fds  streams
   0.0      LIVE        0                    1.4/0.9        0        0    2.9        187      8  running/healthy
   1.2      LIVE        0                    1.4/0.9        0        0    2.9        187      8  running/healthy
   2.3      LIVE        0                    1.4/0.9        0        0    2.9        187      8  running/healthy
`

func TestTheSamplerColumnsAreReadWhereSamplePyPrintsThem(t *testing.T) {
	rows := parseSamplerOutput(samplerFixture)
	want := []sampleRow{
		{AtSeconds: 0.0, RSSMB: 2.9, Goroutines: 187, FDs: 8},
		{AtSeconds: 1.2, RSSMB: 2.9, Goroutines: 187, FDs: 8},
		{AtSeconds: 2.3, RSSMB: 2.9, Goroutines: 187, FDs: 8},
	}
	if len(rows) != len(want) {
		t.Fatalf("parsed %d rows from %d data lines of sample.py output: %+v", len(rows), len(want), rows)
	}
	for i := range want {
		if rows[i] != want[i] {
			t.Errorf("row %d: %+v, want %+v", i, rows[i], want[i])
		}
	}
	// The header is not a sample. It has the same number of fields as a data
	// row, so nothing but the leading "t" keeps it out.
	if got := parseSamplerOutput(strings.SplitN(samplerFixture, "\n", 2)[0]); got != nil {
		t.Errorf("the header row parsed as %d samples: %+v", len(got), got)
	}
	// And the shape a column inserted before rssMB produces: every field moves
	// one to the right, "2.9" is read where a goroutine count is expected, and
	// the row leaves through `continue` without a word. A soak fed a whole run
	// of these sees an empty series, not an error -- which is the cheaper half
	// of this failure; the expensive half is a shift where every field still
	// parses and the lane gates on the wrong quantity. Both are why the fd
	// column goes last.
	shifted := "   0.0      LIVE        0                    1.4/0.9        0        0      8    2.9        187  running/healthy"
	if got := parseSamplerOutput(shifted); got != nil {
		t.Errorf("a line with the fd column printed before rssMB parsed as %+v; "+
			"the fd column belongs after goroutines", got)
	}
}

// The bounds every lane that gates on growth argues against. They are one set
// and not one per lane: `filler-soak`, the composed macOS soak and `scale-soak`
// are asking the same question of the same three series, and a second pair of
// numbers somewhere else is a second thing to keep honest.
//
// The three are argued differently, and each difference is deliberate:
//
//   - RSS is a proportion plus a slack rather than a number of megabytes,
//     because a channel's working set is a function of its window and its
//     ladder and the claim is only that churn does not grow it. It is measured
//     between quarter means, for the reason growthSeries states.
//   - File descriptors are an absolute delta between the same two quarter
//     means. A count, so a proportion would say nothing; between quarters,
//     because the node's segment files open with its ring exactly as its memory
//     does, so the first row is no more a baseline here than it is for RSS.
//   - Goroutines are an absolute delta between the first and last rows, which is
//     how the milestone words the criterion and the one place this file follows
//     a wording rather than an argument. A goroutine set is up before the first
//     sample in a way a filled ring is not.
//
// Either count catching a leak needs no margin beyond this: one per cycle is
// arithmetic in the cycle count long before a soak is up.
const (
	growthRSSRatio       = 1.15
	growthRSSSlackMB     = 8.0
	growthGoroutineSlack = 8
	growthFDSlack        = 8.0

	// growthReadableFraction is how much of a run's fd or goroutine series has
	// to have answered for the series to be a measurement at all.
	//
	// It is a fraction and not zero misses. `lsof` is a process this sampler
	// forks once a second -- seven thousand times over a two-hour soak -- and a
	// single fork that loses to a loaded machine is a fact about that second,
	// not about the node; the goroutine scrape can miss the same way. A tenth
	// of a run unreadable is a different statement: the harness could not watch
	// the thing it claims to watch, and a lane that gates on either must say so
	// rather than pass. The misses in between are dropped from the means (fds)
	// or from the start/end rows (goroutines) rather than counted as a count of
	// minus one.
	growthReadableFraction = 0.9
)

// growthSeries is what hack/tsfeed/sample.py's three series did over one run.
//
// The quarters are where the flatness claim is actually made, and the first row
// is deliberately not a baseline: a channel's RAM ring is empty when it opens
// and fills to its window over the first minute, and its segment files open with
// it, so comparing the end of a soak against the instant the node started would
// charge the ring's own steady state to the churn. The second quarter is past
// that fill and still early; the last quarter is the end.
//
// Start/peak/end are kept beside them because they are what a reader of the
// report wants, not because anything gates on them -- except goroutines, whose
// claim is the plain end-against-start delta the milestone worded it as.
type growthSeries struct {
	Samples         int     `json:"samples"`
	StartRSSMB      float64 `json:"startRSSMB"`
	PeakRSSMB       float64 `json:"peakRSSMB"`
	EndRSSMB        float64 `json:"endRSSMB"`
	SettledRSSMB    float64 `json:"settledRSSMB"`
	FinalRSSMB      float64 `json:"finalRSSMB"`
	StartGoroutines int     `json:"startGoroutines"`
	PeakGoroutines  int     `json:"peakGoroutines"`
	EndGoroutines   int     `json:"endGoroutines"`
	StartFDs        int     `json:"startFDs"`
	PeakFDs         int     `json:"peakFDs"`
	EndFDs          int     `json:"endFDs"`
	SettledFDs      float64 `json:"settledFDs"`
	FinalFDs        float64 `json:"finalFDs"`

	// FDsUnreadable is how many samples the fd reader answered -1 for: neither
	// /proc/<pid>/fd nor lsof could be read. Those samples are left out of every
	// fd figure above rather than averaged in as a count of minus one.
	//
	// It is reported separately from the growth findings below and never folded
	// into them, because a series of -1 is perfectly flat and means nothing at
	// all -- the one shape a lane that gates on file descriptors must not pass.
	// fdsMeasured is where that line is drawn; every caller asks it.
	FDsUnreadable int `json:"fdsUnreadable"`

	// GoroutinesUnreadable is how many samples the goroutine reader answered -1
	// for: sample.py initialises the column to -1 before it scrapes /metrics and
	// only overwrites it on a successful go_goroutines read, exactly the sentinel
	// the fd column beside it uses. Start/Peak/EndGoroutines above are taken from
	// the first and last samples that answered, not from rows[0] and the last
	// row unconditionally, for the same reason FDsUnreadable's are: a miss is not
	// a process with minus one goroutines. goroutinesMeasured is where the line
	// is drawn for whether the series means anything at all.
	GoroutinesUnreadable int `json:"goroutinesUnreadable"`
}

// fdsMeasured reports whether enough of this run's fd samples answered for the
// series to mean anything. See growthReadableFraction.
func (g growthSeries) fdsMeasured() bool {
	return g.Samples > 0 && float64(g.Samples-g.FDsUnreadable) >= float64(g.Samples)*growthReadableFraction
}

// goroutinesMeasured is fdsMeasured for the goroutine column: whether enough
// samples answered for Start/EndGoroutines to mean anything. See
// growthReadableFraction.
func (g growthSeries) goroutinesMeasured() bool {
	return g.Samples > 0 && float64(g.Samples-g.GoroutinesUnreadable) >= float64(g.Samples)*growthReadableFraction
}

func summariseGrowth(rows []sampleRow) growthSeries {
	if len(rows) == 0 {
		return growthSeries{}
	}
	g := growthSeries{
		Samples:         len(rows),
		StartRSSMB:      rows[0].RSSMB,
		PeakRSSMB:       rows[0].RSSMB,
		EndRSSMB:        rows[len(rows)-1].RSSMB,
		StartGoroutines: -1,
		PeakGoroutines:  -1,
		EndGoroutines:   -1,
		StartFDs:        -1,
		PeakFDs:         -1,
		EndFDs:          -1,
	}
	for _, row := range rows {
		g.PeakRSSMB = max(g.PeakRSSMB, row.RSSMB)
		// The goroutine figures are over the samples that answered, the same
		// way the fd figures below are. A miss is not a process with minus one
		// goroutines, and rows[0]/rows[len-1] are not necessarily readable.
		if row.Goroutines < 0 {
			g.GoroutinesUnreadable++
		} else {
			if g.StartGoroutines < 0 {
				g.StartGoroutines = row.Goroutines
			}
			g.EndGoroutines, g.PeakGoroutines = row.Goroutines, max(g.PeakGoroutines, row.Goroutines)
		}
		// The fd figures are over the samples that answered. A miss is not a
		// process with minus one descriptors, and one averaged in as if it were
		// moves every fd number in the report.
		if row.FDs < 0 {
			g.FDsUnreadable++
			continue
		}
		if g.StartFDs < 0 {
			g.StartFDs = row.FDs
		}
		g.EndFDs, g.PeakFDs = row.FDs, max(g.PeakFDs, row.FDs)
	}
	settled, final := rows[len(rows)/4:len(rows)/2], rows[len(rows)-len(rows)/4:]
	g.SettledRSSMB, g.FinalRSSMB = meanOf(settled, func(r sampleRow) float64 { return r.RSSMB }), meanOf(final, func(r sampleRow) float64 { return r.RSSMB })
	g.SettledFDs, g.FinalFDs = meanReadableFDs(settled), meanReadableFDs(final)
	return g
}

// meanReadableFDs averages one slice's fd column over the samples that answered,
// and is zero for a slice where none did -- which cannot produce a finding,
// because a quarter with nothing in it can only read lower than the one before.
func meanReadableFDs(rows []sampleRow) float64 {
	total, read := 0.0, 0
	for _, row := range rows {
		if row.FDs >= 0 {
			total, read = total+float64(row.FDs), read+1
		}
	}
	if read == 0 {
		return 0
	}
	return total / float64(read)
}

// meanOf averages one slice of one series. A mean rather than a single row
// because ps reports whole kilobytes and a GC cycle moves the number between two
// adjacent samples; one row either side of a two-hour window would be comparing
// two GC phases.
func meanOf(rows []sampleRow, of func(sampleRow) float64) float64 {
	if len(rows) == 0 {
		return 0
	}
	total := 0.0
	for _, row := range rows {
		total += of(row)
	}
	return total / float64(len(rows))
}

// findings is the growth verdict: one sentence per series that grew, and an
// empty slice for a run that stayed flat. It says nothing about FDsUnreadable
// or GoroutinesUnreadable, which every caller checks itself -- see the fields.
func (g growthSeries) findings() []string {
	var findings []string
	if g.FinalRSSMB > g.SettledRSSMB*growthRSSRatio+growthRSSSlackMB {
		findings = append(findings, fmt.Sprintf(
			"RSS grew %.1f → %.1f MB between the settled quarter and the last one (start %.1f, peak %.1f, end %.1f)",
			g.SettledRSSMB, g.FinalRSSMB, g.StartRSSMB, g.PeakRSSMB, g.EndRSSMB))
	}
	if g.goroutinesMeasured() && g.EndGoroutines > g.StartGoroutines+growthGoroutineSlack {
		findings = append(findings, fmt.Sprintf("goroutines grew %d → %d (peak %d)",
			g.StartGoroutines, g.EndGoroutines, g.PeakGoroutines))
	}
	if g.fdsMeasured() && g.FinalFDs > g.SettledFDs+growthFDSlack {
		findings = append(findings, fmt.Sprintf(
			"file descriptors grew %.1f → %.1f between the settled quarter and the last one (start %d, peak %d, end %d)",
			g.SettledFDs, g.FinalFDs, g.StartFDs, g.PeakFDs, g.EndFDs))
	}
	return findings
}

func (g growthSeries) String() string {
	return fmt.Sprintf("RSS %.1f→%.1f MB (peak %.1f, settled quarter %.1f, last quarter %.1f), "+
		"goroutines %d→%d (peak %d), fds %d→%d (peak %d, settled quarter %.1f, last quarter %.1f), %d samples",
		g.StartRSSMB, g.EndRSSMB, g.PeakRSSMB, g.SettledRSSMB, g.FinalRSSMB,
		g.StartGoroutines, g.EndGoroutines, g.PeakGoroutines,
		g.StartFDs, g.EndFDs, g.PeakFDs, g.SettledFDs, g.FinalFDs, g.Samples)
}

func TestAFlatRunHasNoGrowthFindingsAndEachLeakHasExactlyOne(t *testing.T) {
	flat := make([]sampleRow, 200)
	for i := range flat {
		flat[i] = sampleRow{AtSeconds: float64(i), RSSMB: 120, Goroutines: 90, FDs: 44}
	}
	if findings := summariseGrowth(flat).findings(); len(findings) != 0 {
		t.Errorf("a flat run reported %v", findings)
	}
	leaks := map[string]func(*sampleRow, int){
		"RSS":              func(r *sampleRow, i int) { r.RSSMB += float64(i) },
		"goroutines":       func(r *sampleRow, i int) { r.Goroutines += i },
		"file descriptors": func(r *sampleRow, i int) { r.FDs += i },
	}
	for name, leak := range leaks {
		rows := append([]sampleRow(nil), flat...)
		for i := range rows {
			leak(&rows[i], i)
		}
		findings := summariseGrowth(rows).findings()
		if len(findings) != 1 || !strings.HasPrefix(findings[0], name+" grew") {
			t.Errorf("one unit of %s leaked per sample reported %v", name, findings)
		}
	}
}

func TestAnFDSeriesNobodyCouldReadIsNotAFlatOne(t *testing.T) {
	rows := make([]sampleRow, 200)
	for i := range rows {
		rows[i] = sampleRow{AtSeconds: float64(i), RSSMB: 120, Goroutines: 90, FDs: -1}
	}
	g := summariseGrowth(rows)
	if g.FDsUnreadable != len(rows) {
		t.Errorf("%d of %d samples were unreadable, want all of them", g.FDsUnreadable, len(rows))
	}
	if g.fdsMeasured() {
		t.Error("a run where nothing answered counts as a measured fd series")
	}
	if findings := g.findings(); len(findings) != 0 {
		t.Errorf("an unreadable fd series reported growth findings %v; it is the caller that must refuse it", findings)
	}
}

// TestOneMissedFDSampleDoesNotSinkARunAndASustainedRunOfThemDoes is the other
// half of the same property. `lsof` is forked once a second -- seven thousand
// times over a two-hour soak -- and a single fork losing to a loaded machine is
// a fact about that second. Before this, one miss in seven thousand refused the
// whole run.
func TestOneMissedFDSampleDoesNotSinkARunAndASustainedRunOfThemDoes(t *testing.T) {
	rows := make([]sampleRow, 1000)
	for i := range rows {
		rows[i] = sampleRow{AtSeconds: float64(i), RSSMB: 120, Goroutines: 90, FDs: 44}
	}
	rows[500].FDs = -1
	g := summariseGrowth(rows)
	if !g.fdsMeasured() {
		t.Errorf("one missed sample in %d left the fd series unmeasured", len(rows))
	}
	// And the miss is dropped rather than averaged in as a count of minus one,
	// which is what would otherwise move every fd figure in the report.
	if g.StartFDs != 44 || g.EndFDs != 44 || g.PeakFDs != 44 {
		t.Errorf("a missed sample reached the fd figures: start=%d end=%d peak=%d", g.StartFDs, g.EndFDs, g.PeakFDs)
	}
	for _, unreadable := range []int{101, 500} {
		some := append([]sampleRow(nil), rows...)
		for i := range unreadable {
			some[i*7%len(some)].FDs = -1
		}
		if summariseGrowth(some).fdsMeasured() {
			t.Errorf("%d unreadable samples in %d still counts as a measured fd series", unreadable, len(some))
		}
	}
}

// TestAnUnreadableFinalGoroutineSampleDoesNotHideALeak pins the failure a real
// three-hour soak logged: goroutines 215->-1. Taking End from rows[len-1]
// unconditionally makes the gate `-1 > 215+8`, which is always false, so a
// goroutine leak of any size passes with nobody the wiser. End has to come
// from the last sample that answered, exactly as EndFDs already does.
func TestAnUnreadableFinalGoroutineSampleDoesNotHideALeak(t *testing.T) {
	rows := make([]sampleRow, 100)
	for i := range rows {
		rows[i] = sampleRow{AtSeconds: float64(i), RSSMB: 120, FDs: 44, Goroutines: 100 + i}
	}
	// The scrape failed on the last three samples -- the goroutine count did
	// not actually vanish.
	for i := len(rows) - 3; i < len(rows); i++ {
		rows[i].Goroutines = -1
	}
	g := summariseGrowth(rows)
	if g.GoroutinesUnreadable != 3 {
		t.Fatalf("GoroutinesUnreadable = %d, want 3", g.GoroutinesUnreadable)
	}
	if want := rows[len(rows)-4].Goroutines; g.EndGoroutines != want {
		t.Fatalf("EndGoroutines = %d, want the last readable sample's %d", g.EndGoroutines, want)
	}
	findings := g.findings()
	if len(findings) != 1 || !strings.HasPrefix(findings[0], "goroutines grew") {
		t.Fatalf("a goroutine count that grew from %d to %d reported %v; an unreadable final sample must not hide it",
			rows[0].Goroutines, rows[len(rows)-4].Goroutines, findings)
	}
}

// TestAnUnreadableFirstGoroutineSampleDoesNotManufactureALeak is the other
// direction of the same defect. Taking Start from rows[0] unconditionally
// makes the gate `end > -1+8` for an unreadable first sample, which almost any
// healthy goroutine count exceeds, reporting a leak in a run that never grew
// one. Start has to come from the first sample that answered.
func TestAnUnreadableFirstGoroutineSampleDoesNotManufactureALeak(t *testing.T) {
	rows := make([]sampleRow, 100)
	for i := range rows {
		rows[i] = sampleRow{AtSeconds: float64(i), RSSMB: 120, FDs: 44, Goroutines: 90}
	}
	rows[0].Goroutines = -1
	rows[1].Goroutines = -1
	g := summariseGrowth(rows)
	if g.GoroutinesUnreadable != 2 {
		t.Fatalf("GoroutinesUnreadable = %d, want 2", g.GoroutinesUnreadable)
	}
	if g.StartGoroutines != 90 {
		t.Fatalf("StartGoroutines = %d, want the first readable sample's 90", g.StartGoroutines)
	}
	if findings := g.findings(); len(findings) != 0 {
		t.Fatalf("a flat goroutine count with an unreadable first sample reported %v", findings)
	}
}

type healthSampleFacts struct {
	Live                   bool    `json:"live"`
	AudioFreshness         float64 `json:"audioFreshnessSeconds"`
	AudioFreshnessPresent  bool    `json:"audioFreshnessPresent"`
	AudioProduced          float64 `json:"audioProducedTotal"`
	AudioProducedPresent   bool    `json:"audioProducedPresent"`
	DeadlineCounter        float64 `json:"deadlineCounter"`
	DeadlineCounterPresent bool    `json:"deadlineCounterPresent"`
	RestartCounter         float64 `json:"restartCounter"`
	RestartCounterPresent  bool    `json:"restartCounterPresent"`
	Degraded               bool    `json:"degraded"`
}

type diagnosticHealth struct {
	Healthy                      bool                `json:"healthy"`
	ConfiguredDeadlineSeconds    float64             `json:"configuredDeadlineSeconds"`
	MaximumAudioFreshnessSeconds float64             `json:"maximumAudioFreshnessSeconds"`
	FreshnessWithinDeadline      bool                `json:"freshnessWithinDeadline"`
	AudioProducedStart           float64             `json:"audioProducedStart"`
	AudioProducedEnd             float64             `json:"audioProducedEnd"`
	AudioProductionAdvanced      bool                `json:"audioProductionAdvanced"`
	DeadlineCounterStart         float64             `json:"deadlineCounterStart"`
	DeadlineCounterEnd           float64             `json:"deadlineCounterEnd"`
	DeadlineSeriesObserved       bool                `json:"deadlineSeriesObserved"`
	RestartCounterStart          float64             `json:"restartCounterStart"`
	RestartCounterEnd            float64             `json:"restartCounterEnd"`
	RestartSeriesObserved        bool                `json:"restartSeriesObserved"`
	Restarted                    bool                `json:"restarted"`
	DegradedSamples              int                 `json:"degradedSamples"`
	RawSamples                   []healthSampleFacts `json:"rawSamples"`
}

func parseHealthSample(sample string) healthSampleFacts {
	const (
		liveKey       = `open_origin_channel_state{channel="ladder",state="LIVE"}`
		degradedKey   = `open_origin_channel_state{channel="ladder",state="DEGRADED"}`
		freshnessKey  = `open_origin_segment_freshness_seconds{channel="ladder",track="a-main"}`
		productionKey = `open_origin_segments_produced_total{channel="ladder",track="a-main"}`
		deadlineKey   = `open_origin_segments_missed_deadline_total{channel="ladder",track="a-main"}`
		restartKey    = `open_origin_channel_restarts_total{channel="ladder"}`
	)
	metrics := ParseMetrics([]byte(sample))
	facts := healthSampleFacts{Live: metrics[liveKey] == 1, Degraded: metrics[degradedKey] == 1}
	facts.AudioFreshness, facts.AudioFreshnessPresent = metrics[freshnessKey]
	facts.AudioProduced, facts.AudioProducedPresent = metrics[productionKey]
	facts.DeadlineCounter, facts.DeadlineCounterPresent = metrics[deadlineKey]
	facts.RestartCounter, facts.RestartCounterPresent = metrics[restartKey]
	return facts
}

func diagnosticHealthEvidence(samples []string, configuredDeadline time.Duration) diagnosticHealth {
	evidence := diagnosticHealth{ConfiguredDeadlineSeconds: configuredDeadline.Seconds()}
	allLive, allFreshness, allProduction, allRestarts := len(samples) > 1, len(samples) > 1, len(samples) > 1, len(samples) > 1
	for i, sample := range samples {
		facts := parseHealthSample(sample)
		evidence.RawSamples = append(evidence.RawSamples, facts)
		allLive = allLive && facts.Live
		allFreshness = allFreshness && facts.AudioFreshnessPresent
		allProduction = allProduction && facts.AudioProducedPresent
		allRestarts = allRestarts && facts.RestartCounterPresent
		if facts.AudioFreshnessPresent && facts.AudioFreshness > evidence.MaximumAudioFreshnessSeconds {
			evidence.MaximumAudioFreshnessSeconds = facts.AudioFreshness
		}
		if facts.Degraded {
			evidence.DegradedSamples++
		}
		if i == 0 {
			evidence.AudioProducedStart = facts.AudioProduced
			evidence.DeadlineCounterStart = facts.DeadlineCounter
			evidence.RestartCounterStart = facts.RestartCounter
		}
		evidence.AudioProducedEnd = facts.AudioProduced
		evidence.DeadlineCounterEnd = facts.DeadlineCounter
		evidence.RestartCounterEnd = facts.RestartCounter
		evidence.DeadlineSeriesObserved = evidence.DeadlineSeriesObserved || facts.DeadlineCounterPresent
		evidence.RestartSeriesObserved = evidence.RestartSeriesObserved || facts.RestartCounterPresent
	}
	evidence.AudioProductionAdvanced = evidence.AudioProducedEnd > evidence.AudioProducedStart
	evidence.FreshnessWithinDeadline = allFreshness && evidence.MaximumAudioFreshnessSeconds <= evidence.ConfiguredDeadlineSeconds
	evidence.Restarted = evidence.RestartCounterEnd != evidence.RestartCounterStart
	evidence.Healthy = allLive && allProduction && evidence.AudioProductionAdvanced && evidence.FreshnessWithinDeadline &&
		allRestarts && !evidence.Restarted && evidence.DegradedSamples == 0
	return evidence
}

// diagnosticVerdict reads the availability counts in the order of what each one
// would mean. Health comes first because an unhealthy run's counts are not
// evidence about marking: a channel that restarted mid-run produced its missed
// positions for a reason the interruption cannot be credited with.
func diagnosticVerdict(report AvailabilityReport, health diagnosticHealth) string {
	if !health.Healthy {
		return diagnosticInconclusive
	}
	if report.Plain404 > 0 {
		return diagnosticUnmarkedMiss
	}
	if report.Gap404 == 0 {
		return diagnosticNoMissProduced
	}
	return diagnosticEveryMissMarked
}

func TestAGapMarkerAppliesToTheNextURI(t *testing.T) {
	base, _ := url.Parse("http://example.test/live/media.m3u8")
	positions, err := ParseMediaPlaylist(base, []byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:40\n#EXT-X-GAP\nseg-4.m4s\nseg-5.m4s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(positions) != 2 || !positions[0].Gap || positions[1].Gap {
		t.Fatalf("gap did not apply to exactly the next URI: %#v", positions)
	}
	if positions[0].URI != "http://example.test/live/seg-4.m4s" {
		t.Fatalf("URI lost data while resolving: %s", positions[0].URI)
	}
	if positions[0].Number != 40 {
		t.Fatalf("segment number = %d, want 40", positions[0].Number)
	}
}

// TestAPositionCarriesItsEXTINFAndItsInit: #70's flap lane holds a segment's
// bytes to the duration its playlist advertises, so a position has to carry the
// EXTINF its URI is listed under and the EXT-X-MAP in force for it — resolved
// the way the URI is, since the playlist writes both relative to itself.
func TestAPositionCarriesItsEXTINFAndItsInit(t *testing.T) {
	base, _ := url.Parse("http://example.test/channels/ladder/hls/v720.m3u8")
	positions, err := ParseMediaPlaylist(base, []byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:40\n"+
		"#EXT-X-MAP:URI=\"../7/v720/init-1.mp4\"\n#EXTINF:2.000,\n../7/v720/40.m4s\n#EXTINF:0.240,\n../7/v720/41.m4s\n"))
	if err != nil {
		t.Fatal(err)
	}
	if len(positions) != 2 || positions[0].Duration != 2*time.Second || positions[1].Duration != 240*time.Millisecond {
		t.Fatalf("EXTINF did not reach the positions: %#v", positions)
	}
	if want := "http://example.test/channels/ladder/7/v720/init-1.mp4"; positions[0].Init != want || positions[1].Init != want {
		t.Fatalf("EXT-X-MAP did not reach the positions: %#v", positions)
	}
}

func TestACleanPlaylistReportsItsRowsRatherThanThousandsOfDefects(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer server.Close()
	base, _ := url.Parse(server.URL + "/media.m3u8")
	positions, err := ParseMediaPlaylist(base, []byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:4\n4.m4s\n14.m4s\n"))
	if err != nil {
		t.Fatal(err)
	}
	report, err := ProbeAvailability(t.Context(), server.Client(), positions)
	if err != nil {
		t.Fatal(err)
	}
	if report.Plain200 != 2 || report.Plain404 != 0 || len(report.Positions) != 2 {
		t.Fatalf("unexpected report: %#v", report)
	}
}

func TestMetricsKeepLabelsAsPartOfTheEvidenceKey(t *testing.T) {
	got := ParseMetrics([]byte("# HELP x x\nopen_origin_channel_state{channel=\"ladder\",state=\"LIVE\"} 1\n"))
	if got[`open_origin_channel_state{channel="ladder",state="LIVE"}`] != 1 {
		t.Fatalf("metrics = %#v", got)
	}
}

func TestDiagnosticHealthRequiresContinuousLiveEvidenceAndProductionProgress(t *testing.T) {
	samples := []string{
		"open_origin_channel_state{channel=\"ladder\",state=\"LIVE\"} 1\nopen_origin_channel_state{channel=\"ladder\",state=\"DEGRADED\"} 0\nopen_origin_segment_freshness_seconds{channel=\"ladder\",track=\"a-main\"} 0.2\nopen_origin_segments_produced_total{channel=\"ladder\",track=\"a-main\"} 10\nopen_origin_channel_restarts_total{channel=\"ladder\"} 0\n",
		"open_origin_channel_state{channel=\"ladder\",state=\"LIVE\"} 1\nopen_origin_channel_state{channel=\"ladder\",state=\"DEGRADED\"} 0\nopen_origin_segment_freshness_seconds{channel=\"ladder\",track=\"a-main\"} 0.4\nopen_origin_segments_produced_total{channel=\"ladder\",track=\"a-main\"} 11\nopen_origin_channel_restarts_total{channel=\"ladder\"} 0\n",
	}
	health := diagnosticHealthEvidence(samples, 4*time.Second)
	if !health.Healthy || health.AudioProducedEnd-health.AudioProducedStart != 1 || health.MaximumAudioFreshnessSeconds != 0.4 {
		t.Fatalf("health evidence = %#v", health)
	}
	if health.DeadlineSeriesObserved || health.DeadlineCounterStart != 0 || health.DeadlineCounterEnd != 0 {
		t.Fatalf("absent deadline series did not produce explicit zero endpoints: %#v", health)
	}

	samples[1] = strings.Replace(samples[1], `state="LIVE"} 1`, `state="LIVE"} 0`, 1)
	if diagnosticHealthEvidence(samples, 4*time.Second).Healthy {
		t.Fatal("health accepted a non-LIVE sample")
	}
}

func TestHealthSampleParserRecordsDeadlineRestartAndDegradationFacts(t *testing.T) {
	facts := parseHealthSample("open_origin_channel_state{channel=\"ladder\",state=\"LIVE\"} 0\nopen_origin_channel_state{channel=\"ladder\",state=\"DEGRADED\"} 1\nopen_origin_segments_missed_deadline_total{channel=\"ladder\",track=\"a-main\"} 3\nopen_origin_channel_restarts_total{channel=\"ladder\"} 2\n")
	if facts.Live || !facts.Degraded || !facts.DeadlineCounterPresent || facts.DeadlineCounter != 3 || !facts.RestartCounterPresent || facts.RestartCounter != 2 {
		t.Fatalf("parsed health facts = %#v", facts)
	}
}

func TestDiagnosticHealthRejectsFreshnessPastConfiguredDeadlineAndRestarts(t *testing.T) {
	samples := []string{
		"open_origin_channel_state{channel=\"ladder\",state=\"LIVE\"} 1\nopen_origin_segment_freshness_seconds{channel=\"ladder\",track=\"a-main\"} 1\nopen_origin_segments_produced_total{channel=\"ladder\",track=\"a-main\"} 10\nopen_origin_channel_restarts_total{channel=\"ladder\"} 0\n",
		"open_origin_channel_state{channel=\"ladder\",state=\"LIVE\"} 1\nopen_origin_segment_freshness_seconds{channel=\"ladder\",track=\"a-main\"} 5\nopen_origin_segments_produced_total{channel=\"ladder\",track=\"a-main\"} 11\nopen_origin_channel_restarts_total{channel=\"ladder\"} 1\n",
	}
	health := diagnosticHealthEvidence(samples, 4*time.Second)
	if health.Healthy || health.FreshnessWithinDeadline || !health.Restarted {
		t.Fatalf("health evidence = %#v", health)
	}
}

// The hang this pins is the origin's documented live-edge behaviour, not a
// contrivance: serveMedia writes no Content-Length and the headers do not reach
// the client until the first chunk does, so a position that is open with
// nothing in it holds the connection. The first interrupted run of
// TestReproducesOpenEveryPositionMarkedFinding aborted three seconds after the
// cut for exactly this reason, having measured nothing.
func TestProbeToleratingHangsRecordsANonAnsweringPositionInsteadOfAbandoningTheRun(t *testing.T) {
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/hangs.m4s") {
			<-release
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	// Order matters and is easy to get wrong: httptest.Server.Close waits for
	// its outstanding handlers, so the handler has to be let go before the
	// server is closed, which means this defer has to be registered after it.
	defer server.Close()
	defer close(release)
	base, _ := url.Parse(server.URL + "/media.m3u8")
	positions, err := ParseMediaPlaylist(base, []byte("#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:4\nhangs.m4s\nanswers.m4s\n"))
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Timeout: 250 * time.Millisecond}
	report := probeToleratingHangs(t.Context(), client, positions)
	if report.Plain200 != 1 {
		t.Fatalf("the answering position was not counted: %#v", report)
	}
	if report.Plain404 != 0 {
		t.Fatalf("a position that never answered was counted as an unmarked miss, which is a finding it does not support: %#v", report)
	}
	if report.Unexpected["gap=false status=no-response"] != 1 {
		t.Fatalf("the hang was not recorded: %#v", report.Unexpected)
	}
	if len(report.Positions) != 2 || report.Positions[0].Status != 0 {
		t.Fatalf("the hung position must still appear in the rows, with no status: %#v", report.Positions)
	}
}

func TestDiagnosticVerdictSeparatesAnUnmarkedMissFromAnUninterruptedRun(t *testing.T) {
	health := diagnosticHealth{Healthy: true}
	// An interruption happened and every position it cost was marked. This is
	// the outcome a correct build produces, and the old signature had no way to
	// say it.
	clean := AvailabilityReport{Gap404: 6, Plain200: 40}
	if got := diagnosticVerdict(clean, health); got != diagnosticEveryMissMarked {
		t.Fatalf("clean verdict = %q", got)
	}
	// One position offered with no marker that does not serve. One is enough:
	// this is a player fetching a segment the playlist promised.
	if got := diagnosticVerdict(AvailabilityReport{Gap404: 6, Plain200: 40, Plain404: 1}, health); got != diagnosticUnmarkedMiss {
		t.Fatalf("unmarked-miss verdict = %q", got)
	}
	// The shape the old reproducer measured for two runs running: a healthy
	// feed, nothing missed, nothing to mark. It is not a finding about marking
	// and must not be reported as one.
	if got := diagnosticVerdict(AvailabilityReport{Plain200: 120}, health); got != diagnosticNoMissProduced {
		t.Fatalf("uninterrupted verdict = %q", got)
	}
	health.Healthy = false
	if got := diagnosticVerdict(clean, health); got != diagnosticInconclusive {
		t.Fatalf("unhealthy verdict = %q", got)
	}
}
