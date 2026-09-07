package channel

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/output"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// One invariant, from both ends: a position is advertised if and only if the
// origin will serve it.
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
// All three were reachable at once (#21). The seam is three files agreeing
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
	for _, timeout := range []time.Duration{fillTimeout, 3 * sinkSegment, 5 * sinkSegment} {
		t.Run(timeout.String(), func(t *testing.T) {
			const outage = 24 * time.Second

			units := ladderFixture(readFixture(t))
			run := startLadderWith(t, func(o *SinkOptions) {
				filled(o)
				o.Filler = fillerPolicy{LossTimeout: timeout, Hysteresis: fillHysteresis}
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
		body := fetch(t, origin, "/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+
			decimal(run.clock.Now().UnixMilli()))
		for seg, gap := range advertisedGapModes(string(body)) {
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

// TestAPositionIsRuledBeforeAnythingIsPublishedAboveIt is #27: the window in
// which a position is listed with nothing said about it, 404s, and is marked
// EXT-X-GAP on the client's next reload.
//
// The shape that reaches it is a cut that takes a position's boundary IDR. The
// frames after it open nothing (#70's lost head), so the position is reached by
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
	units := lostHeadLadder(t, 4*time.Second)
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.Filler = fillerPolicy{LossTimeout: sinkSegment + sinkSegment/4, Hysteresis: fillHysteresis}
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
