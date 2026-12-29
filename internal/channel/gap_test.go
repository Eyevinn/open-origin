package channel

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/loss"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Two invariants about the same seam, the document and the bytes behind it. The
// first is whether a position is served at all: it is advertised if and only if
// the origin will serve it. The second, below the first set of tests, is what
// the document says about a position it does serve — the three readings Apple's
// mediastreamvalidator derives, brought inside `make check`.
//
// EXT-X-GAP is the marker that tells a client to skip a position and consider
// another rendition, and HLS says a client MUST NOT load one. So a gap over
// bytes the origin answers 200 for is a position no client will ever fetch
// though it exists — internal/packager's closeSegment records that shape as the
// one hls.js treats as fatal — and a position advertised *without* a gap that
// 404s is the bare absence the packaged-through watermark exists to close. A
// gap that is advertised and then withdrawn is the third face of the same
// thing: Apple's mediastreamvalidator calls `gap mode not match previous
// playlist` CRITICAL, and a client that was told to skip a position is never
// told to come back for it.
//
// All three were reachable at once (dev-21). The seam is three files agreeing
// about one number, timing.DeadlineGraceSegments: the backstop waits it out
// before ruling on a position, the renderers extend a still-open span no
// further than it, and fillFrom refuses to write below it. Each of the three
// tests below fails when any one of them is moved.

// TestNoGapIsAdvertisedOverAPositionTheOriginServes drives live→filler→live and
// reads the playlist at every tick of it, which is the only way the withdrawal
// is visible at all: a gap mode is a fact about two consecutive polls, and a
// document rendered once after the run is over has no history in it.
//
// Both loss timeouts, because the two behave differently and the difference is
// the whole finding. At the schema's derived default — two segments, the
// backstop's own grace — the fill reaches every position before the backstop
// rules on any, and there is no span at all. Written down longer, as
// examples/filler.cue does with an operational argument the schema invites, the
// backstop reaches the head of the outage first and the positions it marked
// stay marked: a real hole, honestly advertised, rather than slate published
// behind a marker telling clients to skip it.
func TestNoGapIsAdvertisedOverAPositionTheOriginServes(t *testing.T) {
	t.Parallel()
	for _, timeout := range []time.Duration{fillTimeout, 3 * sinkSegment, 5 * sinkSegment} {
		t.Run(timeout.String(), func(t *testing.T) {
			const outage = 24 * time.Second

			units := ladderFixture(readFixture(t))
			run := startLadderWith(t, func(o *SinkOptions) {
				filled(o)
				o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: timeout, Hysteresis: fillHysteresis}}
			})
			origin := originOver(t, run)
			modes := newGapModes()

			run.feed(units)
			modes.poll(t, origin, run)
			modes.pollEach(t, origin, run, outage)
			run.feed(afterOutage(units, outage))
			modes.pollEach(t, origin, run, fillHysteresis+2*sinkSegment)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			for _, track := range ladderTrackIDs() {
				advertised := modes.positions(track)
				if len(advertised) == 0 {
					t.Fatalf("%s advertised no position at all across live→filler→live", track)
				}
				for _, seg := range advertised {
					seen := modes.seen(track, seg)
					if len(seen) > 1 {
						t.Errorf("%s position %d was advertised with gap modes %v in turn; a client "+
							"told to skip a position is never told to come back for it", track, seg, seen)
					}
					gap, code := seen[len(seen)-1], probeCode(t, origin, track, seg)
					switch {
					case gap && code == http.StatusOK:
						t.Errorf("%s position %d was advertised EXT-X-GAP and the origin answers 200 "+
							"for it", track, seg)
					case !gap && code != http.StatusOK:
						t.Errorf("%s position %d was advertised with nothing said about it and the "+
							"origin answers %d", track, seg, code)
					}
				}
			}
		})
	}
}

// --- helpers -----------------------------------------------------------------

// gapModes is every gap mode each position has been advertised with, in order,
// with a repeat of the mode it already had folded away — so a position with
// more than one entry is one whose marking changed under a client.
type gapModes struct {
	modes map[api.TrackID]map[int64][]bool
	order map[api.TrackID][]int64
}

func newGapModes() *gapModes {
	return &gapModes{modes: map[api.TrackID]map[int64][]bool{}, order: map[api.TrackID][]int64{}}
}

// pollEach advances the run in the deadline poll's own steps and reads every
// document at every one of them, which is a client refreshing on the cadence
// EXT-X-TARGETDURATION gives it.
func (g *gapModes) pollEach(t *testing.T, origin *output.Origin, run *starvedRun, d time.Duration) {
	t.Helper()

	for elapsed := time.Duration(0); elapsed < d; elapsed += pollStep {
		run.starve(pollStep)
		g.poll(t, origin, run)
	}
}

func (g *gapModes) poll(t *testing.T, origin *output.Origin, run *starvedRun) {
	t.Helper()

	for _, track := range ladderTrackIDs() {
		request := httptest.NewRequest(http.MethodGet, "/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+
			decimal(run.clock.Now().UnixMilli()), nil)
		response := httptest.NewRecorder()
		origin.ServeHTTP(response, request)
		body := response.Body.String()
		if response.Code == http.StatusNotFound && strings.Contains(body, "nothing is complete yet") {
			// Before the first segment completes the playlist advertises nothing,
			// as a 404 (dev-338).
			continue
		}
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s's playlist = %d: %s", track, response.Code, body)
		}
		for seg, gap := range advertisedGapModes(body) {
			if g.modes[track] == nil {
				g.modes[track] = map[int64][]bool{}
			}
			seen := g.modes[track][seg]
			if len(seen) == 0 {
				g.order[track] = append(g.order[track], seg)
			}
			if len(seen) == 0 || seen[len(seen)-1] != gap {
				g.modes[track][seg] = append(seen, gap)
			}
		}
	}
}

// positions is every position the track has ever advertised, first appearance
// first.
func (g *gapModes) positions(track api.TrackID) []int64 { return g.order[track] }

// seen is the modes one position was advertised with, in order.
func (g *gapModes) seen(track api.TrackID, seg int64) []bool { return g.modes[track][seg] }

// advertisedGapModes reads a media playlist's own rows rather than recomputing
// them: which positions it names, and whether the EXT-X-GAP preceding each URI
// applies to it. Recomputing would assert that this test agrees with itself.
func advertisedGapModes(playlist string) map[int64]bool {
	out := map[int64]bool{}
	gap := false
	for _, line := range strings.Split(playlist, "\n") {
		switch {
		case line == "#EXT-X-GAP":
			gap = true
		case strings.HasPrefix(line, "../"):
			path := strings.Split(strings.TrimSuffix(line, ".m4s"), "/")
			if seg, err := strconv.ParseInt(path[len(path)-1], 10, 64); err == nil {
				out[seg] = gap
			}
			gap = false
		}
	}
	return out
}

// probeCode is fetch without the fatal: what the origin answers for one
// position, which for a marked one is the 404 that makes the mark honest.
func probeCode(t *testing.T, origin *output.Origin, track api.TrackID, seg int64) int {
	t.Helper()

	request := httptest.NewRequest(http.MethodGet,
		"/channels/ch-a/1/"+string(track)+"/"+decimal(seg)+".m4s", nil)
	response := httptest.NewRecorder()
	origin.ServeHTTP(response, request)
	return response.Code
}

// TestAPositionIsRuledBeforeAnythingIsPublishedAboveIt is dev-27: the window in
// which a position is listed with nothing said about it, 404s, and is marked
// EXT-X-GAP on the client's next reload.
//
// The shape that reaches it is a cut that takes a position's boundary IDR. The
// frames after it open nothing (dev-70's lost head), so the position is reached by
// the ingest but never opened by the packager: the fill starts above it, and the
// packaged-through watermark moves the moment the fill's first chunk lands
// (internal/output's Append), which lists the position below. What ruled it was
// either the backstop's deadline or the fill's first position *completing* — a
// whole poll after it opened when the fill wrote one position that tick. A
// client polling on EXT-X-TARGETDURATION reads it un-marked once and marked
// next, which mediastreamvalidator reports as `gap mode not match previous
// playlist`, CRITICAL, and which no series, alarm or log line on the node can
// see.
//
// The rule is that a producer moving above an unruled position rules it first:
// the missing span is recorded before the position above it opens, so no
// document can list a position whose fate is undecided. The loss timeout is
// written so that the fill's first tick lands one position above the lost one
// and writes only it, which is the one-poll window at its widest.
func TestAPositionIsRuledBeforeAnythingIsPublishedAboveIt(t *testing.T) {
	t.Parallel()
	units := lostHeadLadder(t, 4*time.Second)
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.Filler = fillerPolicy{Policy: loss.Policy{LossTimeout: sinkSegment + sinkSegment/4, Hysteresis: fillHysteresis}}
	})
	origin := originOver(t, run)
	modes := newGapModes()

	run.feed(units)
	modes.poll(t, origin, run)
	modes.pollEach(t, origin, run, 12*time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	lost := timing.SegmentAt(ladderGrid(), sinkEpoch.Add(4*time.Second))
	for _, track := range ladderTrackIDs() {
		if track == "a-main" {
			// The audio has no head to lose: its cut position is open with the
			// frames that did arrive, and the fill's first push completes it.
			continue
		}
		if seen := modes.seen(track, lost); len(seen) == 0 || !seen[len(seen)-1] {
			t.Errorf("%s position %d lost its IDR and is advertised %v; it holds nothing and should "+
				"be marked", track, lost, seen)
		}
		for _, seg := range modes.positions(track) {
			seen := modes.seen(track, seg)
			if len(seen) > 1 {
				t.Errorf("%s position %d was advertised with gap modes %v in turn; a client "+
					"told to skip a position is never told to come back for it", track, seg, seen)
			}
			gap, code := seen[len(seen)-1], probeCode(t, origin, track, seg)
			switch {
			case gap && code == http.StatusOK:
				t.Errorf("%s position %d was advertised EXT-X-GAP and the origin answers 200 "+
					"for it", track, seg)
			case !gap && code != http.StatusOK:
				t.Errorf("%s position %d was advertised with nothing said about it and the "+
					"origin answers %d", track, seg, code)
			}
		}
	}
}

// lostHeadLadder is the ladder cut at an instant, with every video track's
// boundary IDR at that instant taken with it: the feed died a frame into a
// position, and the frame it lost was the one the position opens on.
//
// Everything that arrived before the cut plus a tenth of a second stays, so
// each video position at the cut is reached by a non-sync frame and opened by
// nothing (internal/packager's loseHead), and the audio position at the cut is
// open with the frames that made it.
func lostHeadLadder(t *testing.T, at time.Duration) []fixtureUnit {
	t.Helper()

	boundary := timing.TicksIn(at, timing.MPEG2TSTimescale)
	var out []fixtureUnit
	for _, unit := range ladderFixture(readFixture(t)) {
		if unit.arrivalOffset >= at+100*time.Millisecond {
			continue
		}
		if unit.track != "a-main" && unit.randomAccess && unit.pts >= boundary {
			continue
		}
		out = append(out, unit)
	}
	return out
}

// --- what mediastreamvalidator computes, hermetically -------------------------
//
// The invariant above is about whether a position is served at all. This one is
// about what it says when it is: the three readings Apple's validator derives
// from a media playlist and the bytes behind it, brought inside `make check`
// rather than left to `make conformance` on a macOS runner.
//
//	(i)   EXTINF against the sum of the position's sample durations
//	(ii)  the next position's tfdt minus this one's, against this EXTINF
//	(iii) for video, sample count over EXTINF, against the declared frame rate
//
// dev-86 failed the third — a picture stretched to the boundary read as 1.5 fps
// against 25 on both neighbours — and dev-89 the second, because a video tfdt is
// grid-locked at d·N whatever the position holds, so a short EXTINF and the next
// segment's decode time disagree by the shortfall. Neither was visible to any
// hermetic assertion in this tree; both are MUSTs.

// relationTolerance is one frame of a track, which is what all three relations
// are stated to. It is one frame rather than zero because a 2 s audio position
// is 93.75 AAC frames and a video tfdt is grid-locked at d·N: neither reading
// closes exactly on a single position, and only four of them together do.
func relationTolerance(track api.TrackID) float64 {
	if track == "a-main" {
		return 1024 / float64(timing.AudioTimescale)
	}
	return 1 / 25.0
}

// trackTimescale is the clock a track's tfdt and sample durations are counted
// in, which ladderTracks declares.
func trackTimescale(track api.TrackID) float64 {
	if track == "a-main" {
		return float64(timing.AudioTimescale)
	}
	return float64(timing.VideoTimescale)
}

// TestEveryListedPositionReadsAsTheDocumentSaysItDoes runs the three relations
// over a ladder whose v720 leg dies inside a position and resumes on the next
// position's own IDR.
//
// One leg, so that v1080 and v540 carry the identical media undamaged and the
// audio runs through the whole thing: they are the healthy control, and without
// them a relation that always held vacuously would look like a pass. All three
// policies, because what differs between them is exactly which of the three
// relations the dying position can break.
//
// The last position the document lists is excluded. It is the live edge: the
// window's upper bound is the newest position the *clock* says is over, and on a
// capture that stops the packager has not ruled on it yet — DeadlineGraceSegments
// later it will. Reading it is reading the frontier, which is dev-27's subject and
// not this one's.
func TestEveryListedPositionReadsAsTheDocumentSaysItDoes(t *testing.T) {
	t.Parallel()
	// nominal is d as a playlist states it, which relation (ii) needs as a
	// second reading: a video tfdt is grid-locked at d·N whatever the position
	// holds, so the grid's own figure is what the spacing falls back to.
	const nominal = float64(sinkSegment) / float64(time.Second)

	for _, policy := range []string{"short", "pad", "splice"} {
		t.Run(policy, func(t *testing.T) {
			run := startLadderWith(t, func(o *SinkOptions) {
				filled(o)
				o.Filler.GOPPolicy = policy
			})
			origin := originOver(t, run)

			run.feed(dieMidPositionLadder(t))
			// Up to the last position the doubled capture fills, so that every
			// position but the frontier has both bytes and a successor:
			// relation (ii) is a statement about two consecutive rows.
			run.starve(6 * sinkSegment)

			checked, shortened := 0, 0
			for _, track := range ladderTrackIDs() {
				body := fetch(t, origin, "/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+
					decimal(run.clock.Now().UnixMilli()))
				listed := listedPositions(string(body))
				if len(listed) < 4 {
					t.Fatalf("%s lists %d positions; the relations need more than the frontier",
						track, len(listed))
				}
				timescale, tolerance := trackTimescale(track), relationTolerance(track)

				for i, row := range listed[:len(listed)-1] {
					if row.gap {
						// Nothing is served here, so there are no bytes to read
						// the document against; the invariant above owns it.
						continue
					}
					samples := segmentSamples(t, readSegment(t, run, track, row.seg))
					var held float64
					for _, sample := range samples {
						held += float64(sample.Dur)
					}
					held /= timescale

					// (i) EXTINF against the media actually present.
					if diff(row.extinf, held) > tolerance {
						t.Errorf("%s position %d is listed EXTINF %.3f over %d samples holding %.3fs;\n"+
							"  a client buffers what the tag says and plays what the bytes hold",
							track, row.seg, row.extinf, len(samples), held)
					}

					// (ii) EXTINF against the distance to the next position's
					// tfdt. A position the document lists short is `short`'s own
					// hole and is asserted from the other side: the grid does
					// not move for it, so the next decode time is a whole d away
					// and the difference is precisely what dev-89 named — which is
					// why pad, not short, is the default. Asserting the two
					// agree there would be asserting that short is safe.
					next, spacing := i+1, 0.0
					if listed[next].seg == row.seg+1 && !listed[next].gap {
						this := float64(decodeTime(t, readSegment(t, run, track, row.seg)))
						after := float64(decodeTime(t, readSegment(t, run, track, row.seg+1)))
						spacing = (after - this) / timescale
						want := row.extinf
						if diff(row.extinf, nominal) > tolerance {
							shortened++
							want = nominal
						}
						if diff(spacing, want) > tolerance {
							t.Errorf("%s position %d is listed EXTINF %.3f and the next position's"+
								" tfdt is %.3fs past this one's, wanted %.3f;\n"+
								"  the difference is a hole no HLS tag states (dev-89)",
								track, row.seg, row.extinf, spacing, want)
						}
					}

					// (iii) the frame rate an external reader derives.
					if track != "a-main" {
						rate := float64(ladderGrid().FrameRate.Num) / float64(ladderGrid().FrameRate.Den)
						if diff(float64(len(samples)), rate*row.extinf) > 1 {
							t.Errorf("%s position %d holds %d samples over EXTINF %.3f, which reads as"+
								" %.2f fps against the declared %.2f;\n"+
								"  that is `Framerate change without discontinuity tag`, a MUST (dev-86)",
								track, row.seg, len(samples), row.extinf,
								float64(len(samples))/row.extinf, rate)
						}
					}
					checked++
				}
			}
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			// The second arm through the same observer. Under short the cut has
			// to produce exactly one position listed under d — if it produced
			// none, the fixture stopped carrying the damage and every relation
			// above held over undamaged media. Under a covering policy the tail
			// is covered, so none may be listed short at all.
			switch {
			case policy == "short" && shortened != 1:
				t.Errorf("short listed %d positions under d, want the one the cut killed;"+
					" the relations were read over a ladder with no damage in it", shortened)
			case policy != "short" && shortened != 0:
				t.Errorf("%s left %d positions listed under d; a covering policy covers"+
					" a position its input died inside (dev-89)", policy, shortened)
			}
			if checked < 12 {
				t.Fatalf("only %d listed positions were read; the relations proved almost nothing", checked)
			}
		})
	}
}

// diff is the distance between two readings, which is what every tolerance here
// is stated against.
func diff(a, b float64) float64 {
	if a > b {
		return a - b
	}
	return b - a
}

// listedRow is one row of a media playlist: the position, the duration the
// document declares for it, and whether it is marked to be skipped.
type listedRow struct {
	seg    int64
	extinf float64
	gap    bool
}

// listedPositions reads a media playlist's own rows in document order, which is
// the order a client reads them in and the order relation (ii) needs.
func listedPositions(playlist string) []listedRow {
	var out []listedRow
	row := listedRow{}
	for _, line := range strings.Split(playlist, "\n") {
		switch {
		case line == "#EXT-X-GAP":
			row.gap = true
		case strings.HasPrefix(line, "#EXTINF:"):
			field := strings.TrimSuffix(strings.TrimPrefix(line, "#EXTINF:"), ",")
			row.extinf, _ = strconv.ParseFloat(field, 64)
		case strings.HasPrefix(line, "../"):
			path := strings.Split(strings.TrimSuffix(line, ".m4s"), "/")
			if seg, err := strconv.ParseInt(path[len(path)-1], 10, 64); err == nil {
				row.seg = seg
				out = append(out, row)
			}
			row = listedRow{}
		}
	}
	return out
}

// The cut that stands in for one input dying: v720 keeps position 1's head and
// twenty frames, and everything from there to position 2's own IDR is gone. It
// is internal/packager's dieMidPosition at ladder scale, and the twenty is that
// fixture's twenty — enough for pad to have a picture worth continuing.
const (
	ladderDiedFrom = 70
	ladderDiedTo   = 100
)

// dieMidPositionLadder is the ladder with one video leg's tail cut out of a
// position, so the hole runs from inside that position to the first unit of the
// one after it.
//
// It guards what it cuts the way lostHeadLadder's opposite number does: the unit
// the leg resumes on has to *be* a sync sample, or this is dev-70's lost head and
// not an input that stopped. One leg only, so the other two renditions and the
// audio are the undamaged control the relations are also read over.
func dieMidPositionLadder(t *testing.T) []fixtureUnit {
	t.Helper()

	// Twice through the capture, because one pass is three positions and the
	// last of them is the frontier: the relations need positions either side of
	// the cut and a run of undamaged ones to read as the control.
	units := repeated(ladderFixture(readFixture(t)), 2)
	var base int64
	for _, unit := range units {
		if unit.track == "v720" {
			base = unit.dts
			break
		}
	}

	var (
		out    []fixtureUnit
		resync bool
	)
	for _, unit := range units {
		if unit.track == "v720" {
			frame := (unit.dts - base) / ladderFrameStep
			if frame >= ladderDiedFrom && frame < ladderDiedTo {
				continue
			}
			if frame == ladderDiedTo {
				resync = unit.randomAccess
			}
		}
		out = append(out, unit)
	}
	if !resync {
		t.Fatalf("frame %d of the capture is not a sync sample; this cut is a lost head, not an input that died",
			ladderDiedTo)
	}
	return out
}

// ladderFrameStep is one 25 fps frame in the 90 kHz clock the fixture states its
// timestamps in.
const ladderFrameStep = 3600
