package timing

import (
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The timing oracle (epic #1254, task #1256; PRD F10): laws 1a, 1b, 2, 4, 5 and 6
// over the stage, each judged on what leaves newStage and forward for fuzzed
// shapes drawn from a logged seed, for every named shape, and, under the make
// switch, for every shape of the cut rule's bound. Laws 3 and 7 are
// internal/packager's identity_test.go, law 8 internal/hls's extinf_law_test.go.
// Laws 1a and 4, which count lost positions, returned with #1480. Laws 9 and
// 10, a reference restarting alone and a ladder restarting together (#2113,
// #2115), judge the named shapes alone (namedLaws): Fuzz draws no restart.
//
// `make test` draws 1,000 shapes per law (the decision of 2026-10-21);
// `make test ORACLE_SHAPES=100000` draws 100,000 per law and also enumerates
// the bound's 122,353 shapes (decision 23). ORACLE_SEED replays a draw. A law
// states its domain as a predicate on the shape's inputs, never on the run's
// outcome. Laws 1a, 1b, 4 and 5, which judge loss and sync, hold on what the
// input contract covers; laws 2 and 6 and monotonic, which judge the output's
// form, hold on every input (user, 2026-10-28 and 2026-10-29 on #1256, which
// replaced decision 24's "no skipped row"). The defects the oracle found
// inside a domain are the expected-red list, timingshapes.ExpectedRed, each
// class tied to its open issue and held to exactly what it breaks; nothing is
// skipped. Every law draws its budget twice (oracleVectors): on the
// arrival-time stage, and on the inherited timeline the CMAF-Ingest tfdt and
// hls-pull PDT doors deliver (#1681), where invariant C4 is judged as a law.

// oracleBudget is the shapes per law and the seed (timingshapes.Budget).
func oracleBudget(t *testing.T) (shapes int, seed int64) {
	t.Helper()
	shapes, seed, err := timingshapes.Budget()
	if err != nil {
		t.Fatal(err)
	}
	return shapes, seed
}

// oracleExhaustive is the make switch: 100,000 shapes per law and the bound.
func oracleExhaustive(shapes int) bool { return shapes >= timingshapes.Exhaustive }

// TestTheBoundIsEnumeratedOnlyUnderTheMakeSwitch is #1650 (TC-F10): with
// ORACLE_SHAPES as `make test` passes it unset, the bound is not enumerated,
// and with the value the Makefile documents for its switch, it is. The test
// recipe must pass the variable through, or no value reaches go test.
func TestTheBoundIsEnumeratedOnlyUnderTheMakeSwitch(t *testing.T) {
	makefile, err := os.ReadFile("../../Makefile")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^test:\n\t.*\bORACLE_SHAPES=\$\(ORACLE_SHAPES\) `).Match(makefile) {
		t.Fatal("the Makefile's test recipe does not pass ORACLE_SHAPES=$(ORACLE_SHAPES) to go test")
	}
	m := regexp.MustCompile("`make test ORACLE_SHAPES=([0-9]+)`").FindSubmatch(makefile)
	if m == nil {
		t.Fatal("the Makefile documents no `make test ORACLE_SHAPES=<n>` switch")
	}
	for _, c := range []struct {
		value string
		want  bool
	}{{"", false}, {string(m[1]), true}} {
		t.Setenv("ORACLE_SHAPES", c.value)
		if shapes, _ := oracleBudget(t); oracleExhaustive(shapes) != c.want {
			t.Errorf("ORACLE_SHAPES=%q: %d shapes per law, the bound enumerated %v, want %v",
				c.value, shapes, !c.want, c.want)
		}
	}
}

// oracleOptions is the stage internal/channel builds for the feed: d and its
// policy as classificationPolicy derives them (internal/channel/stages.go),
// the declared tracks, ReferenceVideo the feed's first leg.
func oracleOptions(t *testing.T, f timingshapes.Feed) StageOptions {
	t.Helper()
	segment, whole := f.SegmentTicks(VideoTimescale)
	if !whole {
		t.Fatalf("%s: d = %v is no whole number of grid ticks", f, f.Segment)
	}
	options := StageOptions{
		SegmentDuration: segment,
		ChunkDuration:   500 * time.Millisecond,
		SourceTimescale: f.Source,
		MaxHeld:         1 << 16,
		Classification:  f.Policy(),
		Tracks:          map[api.TrackID]Track{},
		ReferenceVideo:  f.Reference(),
		PaceToArrival:   f.Paced,
	}
	// The check changes nothing the laws read; on the draw it only repeats the
	// runner, and TestTheProductionCheckCountsWhatTheRunnerJudges holds it there (#1678).
	options.TimingInvariants = f.Family == "named"
	for _, leg := range f.Legs {
		options.Tracks[leg.ID] = Track{Timescale: VideoTimescale, Video: true}
	}
	if f.Audio {
		options.Tracks[timingshapes.Audio] = Track{Timescale: AudioTimescale}
		options.ReferenceAudio = timingshapes.Audio
	}
	if f.Declared {
		options.FrameRate = f.Rate
	}
	if f.Resumed {
		options.Resumed = func(unit api.MediaUnit) bool { return unit.Discontinuity }
	}
	// Either door that inherits its timeline: internal/channel sets the
	// anchor for both alike, and the rate is declared (FuzzInherited).
	options.InheritedTimeline = f.Inherited != ""
	return options
}

// oracleKey finds a placed unit's shape unit. A step back repeats a track's
// timestamps, never its arrival with them.
type oracleKey struct {
	track   api.TrackID
	pts     int64
	arrival time.Time
}

func keyOf(u api.MediaUnit) oracleKey { return oracleKey{u.TrackID, u.PTS, u.ArrivalTS} }

// oracleRun is one shape through the stage.
type oracleRun struct {
	feed    timingshapes.Feed
	options StageOptions
	units   []timingshapes.Unit
	of      map[oracleKey]timingshapes.Unit
	placed  []GridUnit
	report  *recordingReporter
	fault   error
	// logged is what the stage logged at WARN and above.
	logged *strings.Builder
	// started is the unit whose forward the first placed unit left on.
	started timingshapes.Unit
}

// runOracle runs f through the stage oracleOptions builds, after adjust.
func runOracle(t *testing.T, f timingshapes.Feed, adjust ...func(*StageOptions)) oracleRun {
	t.Helper()
	r := oracleRun{feed: f, options: oracleOptions(t, f), units: f.Units(), of: map[oracleKey]timingshapes.Unit{},
		report: &recordingReporter{}, logged: &strings.Builder{}}
	r.options.Logger = slog.New(slog.NewTextHandler(r.logged, &slog.HandlerOptions{Level: slog.LevelWarn}))
	for _, u := range r.units {
		r.of[keyOf(u.MediaUnit)] = u
	}
	for _, a := range adjust {
		a(&r.options)
	}
	r.options.Report = r.report
	r.options.Fault = func(err error) { r.fault = err }
	s, err := newStage(r.options)
	if err != nil {
		t.Fatalf("%s: newStage: %v", f, err)
	}
	out := make(chan GridUnit, 4*len(r.units)+16)
	collect := func() {
		for len(out) > 0 {
			r.placed = append(r.placed, <-out)
		}
	}
	for _, u := range r.units {
		if !s.forward(t.Context(), u.MediaUnit, out) {
			break
		}
		if len(r.placed) == 0 && len(out) > 0 {
			r.started = u
		}
		collect()
	}
	s.flush(t.Context(), out)
	collect()
	return r
}

// referenceIDRs is the reference's cadence IDRs sent, in frame order.
func (r oracleRun) referenceIDRs() []timingshapes.Unit {
	var out []timingshapes.Unit
	for _, u := range r.units {
		if u.TrackID == r.feed.Reference() && u.RandomAccess {
			out = append(out, u)
		}
	}
	slices.SortFunc(out, func(a, b timingshapes.Unit) int { return a.Frame - b.Frame })
	return out
}

// misreadsLost is decision 18's qualifier on law 1a: a later IDR more than
// half a frame early against the jitter the last jump was anchored on may lose
// its own position, nothing else. The jump's anchoring IDR is the reference IDR
// whose own unit, or the frame after it, carries an Interval's Boundary. An
// IDR's own position is the one its frame is the first slot of, counted in
// d's frames from that anchoring IDR, one past where the misread placed it; an
// IDR inside a position has none (#2049). It is, per track, how many of the
// positions positionsLost counts are a misread IDR's own: a count of every
// misread instead forgave, on #1451's ladders, a loss no misread caused (a
// step's second position, #2041, or #1451's own).
func (r oracleRun) misreadsLost() map[api.TrackID]int {
	ref := r.feed.Reference()
	opened, placedIn := map[int]bool{}, map[int]int64{}
	channelFirst := int64(math.MaxInt64)
	for _, gu := range r.placed {
		channelFirst = min(channelFirst, gu.Segment)
		if gu.Unit.TrackID != ref {
			continue
		}
		frame := r.of[keyOf(gu.Unit)].Frame
		opened[frame] = opened[frame] || gu.Boundary
		if _, seen := placedIn[frame]; !seen && gu.Unit.RandomAccess {
			placedIn[frame] = gu.Segment
		}
	}
	perD := int(int64(r.feed.Segment) * r.feed.Rate.Num / (int64(time.Second) * r.feed.Rate.Den))
	frame := r.feed.FrameTicks()
	own := map[int64]bool{}
	anchorOff, anchorFrame := 0.0, 0
	for i, idr := range r.referenceIDRs() {
		if i == 0 || opened[idr.Frame] || opened[idr.Frame+1] {
			anchorOff, anchorFrame = idr.Offset, idr.Frame
			continue
		}
		at, placed := placedIn[idr.Frame]
		if placed && 2*(idr.Offset-anchorOff) < -frame && (idr.Frame-anchorFrame)%perD == 0 {
			own[at+1-channelFirst] = true
		}
	}
	out := map[api.TrackID]int{}
	for track, lost := range r.positionsLost() {
		for _, p := range lost {
			if own[p] {
				out[track]++
			}
		}
	}
	return out
}

// tracks is every declared track the feed sent.
func (r oracleRun) tracks() []api.TrackID {
	var out []api.TrackID
	for _, leg := range r.feed.Legs {
		out = append(out, leg.ID)
	}
	if r.feed.Audio {
		out = append(out, timingshapes.Audio)
	}
	return out
}

// A law is a claim the epic makes, the shapes it ranges over (a predicate on
// the shape's inputs) and its judgement of one run: every violation it found,
// none when it held.
type oracleLaw struct {
	name, claim, source string
	families            []string
	applies             func(timingshapes.Feed) bool
	holds               func(*testing.T, oracleRun) []string
}

// inContract is where the loss and sync laws' domains start, 1a, 1b, 4 and 5
// here (user, 2026-10-28 and 2026-10-29 on #1256): what the input contract
// covers, timingshapes.Feed.Outside saying why a feed is not.
func inContract(f timingshapes.Feed) bool { return f.Outside() == "" }

// anyInput is the domain of the laws that hold on every input: 2 and 6 here,
// and monotonic (user, 2026-10-29 on #1256).
func anyInput(timingshapes.Feed) bool { return true }

// one is a law's single violation, or none.
func one(broke string) []string {
	if broke == "" {
		return nil
	}
	return []string{broke}
}

// withinHalfFrame is law 1a's domain: every video frame sent within half of
// its own frame of its slot, nothing moved for good (no step, no restart) and
// no cadence IDR missing, on a grid whose positions all open on an IDR.
func withinHalfFrame(f timingshapes.Feed) bool {
	if !inContract(f) || f.StepAt >= 0 || f.Restart != nil || holeHasIDR(f) || !f.DividesD() {
		return false
	}
	for _, u := range f.Units() {
		if u.TrackID == timingshapes.Audio {
			continue
		}
		if 2*abs(u.Offset) > f.LegFrameTicks(u.TrackID) {
			return false
		}
	}
	return true
}

// holeHasIDR is whether the feed's hole takes a cadence IDR of the reference.
func holeHasIDR(f timingshapes.Feed) bool {
	for n := f.Hole[0]; n < f.Hole[0]+f.Hole[1]; n++ {
		if f.IDRAt(n) {
			return true
		}
	}
	return false
}

// steps is whether track takes the feed's step: a stepped leg, or the audio
// when StepAudio.
func steps(f timingshapes.Feed, track api.TrackID) bool {
	if f.StepAt < 0 {
		return false
	}
	if track == timingshapes.Audio {
		return f.StepAudio
	}
	for _, leg := range f.Legs {
		if leg.ID == track {
			return leg.Stepped
		}
	}
	return false
}

// skippedAhead is the positions an inherited timeline's forward step skips on
// a track that took it, which law 4 allows on top of its Intervals': the
// positions are the encoder's own and nothing re-anchors on them (TIME-3,
// ING-14), so each d the timeline skips is a gap the filler covers (ADR-0015
// behaviour 1; the user's decision of 2026-10-23 on #1249, kept by #1314),
// sent no media, as a hole that takes an IDR is. FuzzInherited steps by whole
// d.
func skippedAhead(f timingshapes.Feed, track api.TrackID) int {
	d, _ := f.SegmentTicks(f.Source)
	if f.Inherited == "" || f.Step <= 0 || !steps(f, track) {
		return 0
	}
	return int(f.Step / d)
}

// behindReference is whether law 4 leaves track out: on an inherited
// timeline, a track its input left behind the reference rendition, which
// stepped back when the reference did not, or did not step when the reference
// stepped forward. That ladder is from several encoders, which TIME-8 aligns
// on the reference rendition only (the user's decision of 2026-10-28 on
// #1260; #1452), so a track behind it has no position the stage owes it at the
// reference's end. A track ahead of it is judged (#1771): one the reference
// stepped back from is allowed nothing of its own, a cost that stays
// unmeasured. On a forward step, a track that stepped alone or stayed put is
// outside the band by a whole d, so law 4 never judges either: no in-contract
// shape in 300000 FuzzInherited draws was one (#2003).
// Laws 2, 6, monotonic and C4 keep every track: their domain is every input.
func behindReference(f timingshapes.Feed, track api.TrackID) bool {
	stepped := steps(f, track)
	return f.Inherited != "" && stepped != steps(f, f.Reference()) && stepped == (f.Step < 0)
}

// TestLawFourLeavesOutOnlyATrackBehindTheReference holds behindReference's
// four cases of a sibling stepping apart from the reference on an inherited
// timeline, and the arrival vector's none: at the oracle's CI size law 4
// inherited judges no track behind (#2003), so no drawn shape would.
func TestLawFourLeavesOutOnlyATrackBehindTheReference(t *testing.T) {
	for _, c := range []struct {
		inherited    string
		step         int64
		siblingSteps bool
		behind       bool
		why          string
	}{
		{timingshapes.TFDT, -1, true, true, "the sibling stepped back alone"},
		{timingshapes.TFDT, -1, false, false, "the reference stepped back from the sibling"},
		{timingshapes.TFDT, +1, true, false, "the sibling stepped forward alone"},
		{timingshapes.TFDT, +1, false, true, "the reference stepped forward from the sibling"},
		{"", -1, true, false, "an arrival anchor aligns every track"},
	} {
		f := timingshapes.Feed{
			Inherited: c.inherited, StepAt: 30, Step: c.step * 180000,
			Legs: []timingshapes.Leg{{ID: timingshapes.V1080, Stepped: !c.siblingSteps}, {ID: timingshapes.V720, Stepped: c.siblingSteps}},
		}
		if got := behindReference(f, timingshapes.V720); got != c.behind {
			t.Errorf("%s: behindReference is %v, want %v", c.why, got, c.behind)
		}
	}
}

// idrAlone is law 1b's domain: jitter within half a frame on cadence IDRs
// alone, every other frame exactly on its slot. A feed with no jitter at all
// is in it, as the bounded check's idr-alone counted it (343 shapes).
func idrAlone(f timingshapes.Feed) bool {
	if !inContract(f) || f.StepAt >= 0 || f.Restart != nil || f.Hole[1] > 0 || f.Clock > 1 || f.PPM != 0 || !f.DividesD() {
		return false
	}
	for _, u := range f.Units() {
		if u.TrackID == timingshapes.Audio || u.Offset == 0 {
			continue
		}
		if !u.RandomAccess || 2*abs(u.Offset) > f.LegFrameTicks(u.TrackID) {
			return false
		}
	}
	return true
}

func abs(v float64) float64 {
	if v < 0 {
		return -v
	}
	return v
}

// positionsLost is, for every track, the positions lostPositions counts,
// numbered from the channel's first: those from the first position any track
// was placed in to the last its sent media reaches that opened off a sync unit
// or not at all. Counted from the channel's first, a track that never gets its
// leading positions loses them, rather than starting its count later, which
// reads a worse loss as none. Every track a shape sends runs to the feed's last
// frame (timingshapes.Feed.Units), so each is counted to sentEnd, the position
// the reference's last sent frame maps to, or to its own last where that is
// later; a track that stops being placed before it, the reference too, loses
// the rest (#1480; review-1471-r3 B1, review-1701-r1 B1). Not the channel's
// last: an encoder restart re-maps the audio past the video's end (#1446's
// accepted limit), which no video track's media reaches.
func (r oracleRun) positionsLost() map[api.TrackID][]int64 {
	channelFirst, channelLast := int64(math.MaxInt64), int64(math.MinInt64)
	for _, gu := range r.placed {
		channelFirst, channelLast = min(channelFirst, gu.Segment), max(channelLast, gu.Segment)
	}
	end, placed := r.sentEnd()
	if !placed {
		end = channelLast
	}
	out := map[api.TrackID][]int64{}
	for _, track := range r.tracks() {
		heads := map[int64]bool{}
		last := end
		for _, gu := range r.placed {
			if gu.Unit.TrackID != track {
				continue
			}
			if _, seen := heads[gu.Segment]; !seen {
				heads[gu.Segment] = gu.Unit.RandomAccess
			}
			last = max(last, gu.Segment)
		}
		var lost []int64
		for segment := channelFirst; segment <= last; segment++ {
			if !heads[segment] {
				lost = append(lost, segment-channelFirst)
			}
		}
		out[track] = lost
	}
	return out
}

// sentEnd is the position the reference's last sent frame maps to, as the
// stage maps a unit (cellOf's floor, by the time placedBy reads: its decode
// time on an inherited timeline, which a reordered feed's last frame presents
// past, #1625), through the anchor of the channel's last
// Interval, or the one the reference was first placed on where none opened;
// false when no reference unit was placed. Not the anchor on the reference's
// last placed unit: a reference that stops before a re-anchor reaches it left
// that one behind, and after a step back it maps the end short (review-1701-r2
// N6). Not the last unit of any track's: #1446's re-mapped audio has its own.
func (r oracleRun) sentEnd() (int64, bool) {
	ref := r.feed.Reference()
	var at *GridUnit
	for i := range r.placed {
		if r.placed[i].Unit.TrackID == ref {
			at = &r.placed[i]
			break
		}
	}
	if at == nil {
		return 0, false
	}
	if b := boundaryUnits(r.placed); len(b) > 0 {
		at = &b[len(b)-1]
	}
	var last *timingshapes.Unit
	for i, u := range r.units {
		if u.TrackID == ref && (last == nil || u.Frame > last.Frame) {
			last = &r.units[i]
		}
	}
	track, err := at.Grid.Track(r.options.Tracks[ref].Timescale)
	if err != nil {
		panic(err) // the stage placed the reference on this grid
	}
	placedBy := last.PTS
	if r.options.InheritedTimeline {
		placedBy = last.DTS
	}
	return track.Segment(at.Anchor.GridTime(at.Grid, placedBy, track.Timescale)), true
}

// lostBeyond is each lost position of every track that lost more than bound
// allows it, one violation per position, so a worse loss is more violations.
func lostBeyond(r oracleRun, bound func(api.TrackID) int, why string) []string {
	var out []string
	lost := r.positionsLost()
	for _, track := range r.tracks() {
		if len(lost[track]) <= bound(track) {
			continue
		}
		for _, p := range lost[track] {
			out = append(out, fmt.Sprintf("%s lost position %d (of the channel's first; %d lost), %s allows %d",
				track, p, len(lost[track]), why, bound(track)))
		}
	}
	return out
}

// lipSync is law 5's bound: 20 ms (ADR-0012's note), or half a frame where
// that is longer (decision 28: normOf moves video up to half a frame).
func lipSync(f timingshapes.Feed) time.Duration {
	half := time.Duration(f.Rate.Den) * time.Second / time.Duration(2*f.Rate.Num)
	return max(20*time.Millisecond, half)
}

// mapGap is how far apart two anchors put one source instant on the grid.
func mapGap(a, b Anchor) time.Duration {
	return a.At.Sub(b.At) - time.Duration((a.PTS-b.PTS)*int64(time.Second)/a.Timescale)
}

var oracleLaws = []oracleLaw{
	{
		name:     "1b",
		claim:    "jitter on an IDR alone, its next frame back on the lattice, never re-anchors",
		source:   "decisions 11 and 17; #1257 criterion 4",
		families: []string{"jitter", timingshapes.AnchorJitter},
		applies:  idrAlone,
		holds: func(_ *testing.T, r oracleRun) []string {
			if b := boundaryUnits(r.placed); len(b) > 0 {
				return one(fmt.Sprintf("opened %d Intervals: %v", len(b), describe(b)))
			}
			return nil
		},
	},
	{
		name:     "2",
		claim:    "an anchor never moves without a Boundary on each track's first emitted unit",
		source:   "TIME-8; RFC 8216 §4.3.2.3; #1261",
		families: timingshapes.Families,
		applies:  anyInput,
		holds:    func(_ *testing.T, r oracleRun) []string { return one(boundaryOnEveryMove(r)) },
	},
	{
		name:     "5",
		claim:    "no track's map sits more than 20 ms (or half a frame) off the audio",
		source:   "ADR-0012's note; decision 28",
		families: []string{"jitter", "step", "hole", "ladder", "lead"},
		// An encoder restart re-maps the audio past the bound until the
		// next re-anchor: #1446's accepted limit (user guide, Known limits).
		applies: func(f timingshapes.Feed) bool { return inContract(f) && f.Audio && f.Restart == nil },
		holds:   lipSyncHolds,
	},
	{
		name:     "6",
		claim:    "an anchor move is the same (PTS, new anchor, Interval) under every arrival order of one sibling instant",
		source:   "ADR-0003; HA-4; #1262",
		families: []string{"ladder"},
		applies:  func(f timingshapes.Feed) bool { return len(f.Legs) > 1 },
		holds: func(t *testing.T, r oracleRun) []string {
			want := verdict(r)
			ids := make([]api.TrackID, len(r.feed.Legs))
			for i, leg := range r.feed.Legs {
				ids[i] = leg.ID
			}
			for _, order := range arrivalOrders(ids) {
				f := r.feed
				f.Order = order
				if got := verdict(runOracle(t, f)); got != want {
					return one(fmt.Sprintf("order %v: %s, against %s in order %v", order, got, want, r.feed.Order))
				}
			}
			return nil
		},
	},
	// Laws 1a and 4 come last (#1480), so each law before them keeps the
	// seed its index gives it (Seed plus its index) and the records drawn on it.
	{
		name:     "1a",
		claim:    "a feed whose frames are all within half a frame of the lattice loses no position, less the jitter a previous jump was anchored on",
		source:   "decisions 10, 17 and 18; TIME-8; #1103",
		families: []string{"jitter", "hole", "ladder", "lead"},
		applies:  withinHalfFrame,
		holds: func(_ *testing.T, r oracleRun) []string {
			forgiven := r.misreadsLost()
			return lostBeyond(r, func(track api.TrackID) int { return forgiven[track] }, "decision 18")
		},
	},
	{
		name: "4",
		claim: "per track and per Interval, a re-anchor costs at most one position for a step under a frame, " +
			"and for a step of a frame or more at most two of video and one of audio",
		source:   "ADR-0008's 2026-10-19 correction and its 2026-10-28 addendum; #1384; #1408's row; decision 18 (#2029)",
		families: timingshapes.Families,
		applies:  func(f timingshapes.Feed) bool { return inContract(f) && f.DividesD() && !holeHasIDR(f) },
		holds: func(_ *testing.T, r oracleRun) []string {
			intervals := len(boundaryUnits(r.placed))
			why := fmt.Sprintf("law 4 over %d Intervals", intervals)
			if skippedAhead(r.feed, r.feed.Reference()) > 0 {
				why += " and the positions the inherited timeline skipped"
			}
			// Decision 18's misreads, as law 1a allows them (user, 2026-11-15 on
			// #2029): a misread opens no Interval, so no re-anchor is exempted (#2049).
			forgiven := r.misreadsLost()
			if len(forgiven) > 0 {
				why += " and decision 18"
			}
			return lostBeyond(r, func(track api.TrackID) int {
				if behindReference(r.feed, track) {
					return math.MaxInt // outside law 4's domain
				}
				return intervals*perInterval(r.feed, track) + skippedAhead(r.feed, track) + forgiven[track]
			}, why)
		},
	},
}

// boundaryOnEveryMove is law 2's judgement: what broke, or "".
func boundaryOnEveryMove(r oracleRun) string {
	opened := map[Anchor]bool{}
	for _, gu := range boundaryUnits(r.placed) {
		opened[gu.Anchor] = true
	}
	first := map[Anchor]map[api.TrackID]bool{}
	var channel *Anchor
	for i, gu := range r.placed {
		if gu.Unit.TrackID == r.feed.Reference() {
			if channel != nil && gu.Anchor != *channel && !opened[gu.Anchor] {
				return fmt.Sprintf("%s pts %d moved to an anchor no Boundary opened", gu.Unit.TrackID, gu.Unit.PTS)
			}
			channel = &r.placed[i].Anchor
		}
		if !opened[gu.Anchor] || first[gu.Anchor][gu.Unit.TrackID] {
			continue
		}
		if first[gu.Anchor] == nil {
			first[gu.Anchor] = map[api.TrackID]bool{}
		}
		first[gu.Anchor][gu.Unit.TrackID] = true
		if !gu.Boundary {
			return fmt.Sprintf("%s's first unit on a new anchor, pts %d, carries no Boundary", gu.Unit.TrackID, gu.Unit.PTS)
		}
	}
	return ""
}

// lipSyncHolds is law 5's judgement: each position where a leg's map sits
// past the bound off the audio's.
func lipSyncHolds(_ *testing.T, r oracleRun) []string {
	bound := lipSync(r.feed)
	// Each track's anchors per position; a position a track holds on two
	// anchors is its seam, judged on neither.
	type held struct {
		anchor Anchor
		seam   bool
	}
	at := map[api.TrackID]map[int64]*held{}
	for _, gu := range r.placed {
		if at[gu.Unit.TrackID] == nil {
			at[gu.Unit.TrackID] = map[int64]*held{}
		}
		h := at[gu.Unit.TrackID][gu.Segment]
		switch {
		case h == nil:
			at[gu.Unit.TrackID][gu.Segment] = &held{anchor: gu.Anchor}
		case h.anchor != gu.Anchor:
			h.seam = true
		}
	}
	audio := at[timingshapes.Audio]
	var out []string
	for _, leg := range r.feed.Legs {
		for segment, v := range at[leg.ID] {
			a := audio[segment]
			if a == nil || a.seam || v.seam {
				continue
			}
			if gap := mapGap(v.anchor, a.anchor); gap > bound || gap < -bound {
				out = append(out, fmt.Sprintf("%s's map sits %v off the audio's in position %d", leg.ID, gap, segment))
			}
		}
	}
	return out
}

// verdict is a run's anchor moves: for each Interval, the reference unit that
// opened it and the anchor it moved to.
func verdict(r oracleRun) string {
	var moves []string
	for _, gu := range boundaryUnits(r.placed) {
		pts := "none"
		for _, ref := range r.placed {
			if ref.Boundary && ref.Anchor == gu.Anchor && ref.Unit.TrackID == r.feed.Reference() {
				pts = strconv.FormatInt(ref.Unit.PTS, 10)
				break
			}
		}
		moves = append(moves, fmt.Sprintf("(%s, %d@%s)", pts, gu.Anchor.PTS, gu.Anchor.At.Format(time.RFC3339Nano)))
	}
	return fmt.Sprintf("%d Intervals %s", len(moves), strings.Join(moves, " "))
}

// perInterval is law 4's cost of one Interval to track, in positions
// (ADR-0008's #1156 correction): one for a step under a frame, and for a step
// of a frame or more, two of video and one of audio.
func perInterval(f timingshapes.Feed, track api.TrackID) int {
	if f.StepAt >= 0 && float64(magnitude(f.Step)) >= f.FrameTicks() && track != timingshapes.Audio {
		return 2
	}
	return 1
}

// monotonic is the bound's last claim, which every law leans on: no track's
// positions go backward, and the stage never gives up (TIME-8; ARC-1). Its
// domain is every input (user, 2026-10-29 on #1256) but a step back of more
// than a frame: that puts the frame after an IDR behind the IDR, content
// placed where its timestamps say, behind the units before it, which the
// packager truncates (ADR-0008's #1156 correction, "a unit decoding behind the
// held one"; user, 2026-10-28 on #1256).
func monotonicApplies(f timingshapes.Feed) bool {
	return f.StepAt < 0 || float64(f.Step) >= -f.FrameTicks()
}

func monotonic(r oracleRun) string {
	if r.fault != nil {
		return fmt.Sprintf("the stage gave up: %v", r.fault)
	}
	last := map[api.TrackID]int64{}
	for _, gu := range r.placed {
		if was, seen := last[gu.Unit.TrackID]; seen && gu.Segment < was {
			return fmt.Sprintf("%s went back from position %d to %d", gu.Unit.TrackID, was, gu.Segment)
		}
		last[gu.Unit.TrackID] = gu.Segment
	}
	return ""
}

// c4 is invariant C4 judged as a law over the inherited vector: an inherited
// timeline sets none of the cut rule's or the band's state after any unit
// (internal/timing/invariants.go; user, 2026-11-09 on #1704).
var c4 = oracleLaw{
	name:     "C4",
	claim:    "an inherited timeline holds no judging, baseline, lastIDR or bands",
	source:   "timing/predicates.md §2; #1676; #1681",
	families: timingshapes.Families,
	applies:  anyInput,
	holds: func(_ *testing.T, r oracleRun) []string {
		return one(invariantsOf(r.options, mediaUnits(r.units))["C4"])
	},
}

// law1c is law 1b's claim for the frames after the anchoring IDR rather than
// the IDR: one or two of them jittered, the IDR on its slot, never re-anchors,
// at every broadcast rate (review-1819-r1 B1 on #1793). The slot is taken in
// observeRate, which an inherited timeline never runs. Not on a millisecond
// clock, whose cut puts no IDR on its slot, as law 1b's domain is not.
var law1c = oracleLaw{
	name:     "1c",
	claim:    "jitter on the frames after an anchoring IDR on its slot never re-anchors",
	source:   "the user's 2026-11-10 decision on #1793 (the map is frame 0's grid slot); decisions 11 and 17",
	families: []string{timingshapes.FollowerJitter},
	applies:  func(f timingshapes.Feed) bool { return inContract(f) && f.DividesD() && f.Clock <= 1 },
	holds:    oracleLaws[0].holds,
}

// restartsBehind is whether f's encoder restarts behind where it left: from
// frame At its timestamps begin again before the last frame's. The user's
// option D on #2113 judges a reference's siblings by it.
func restartsBehind(f timingshapes.Feed) bool {
	return f.Restart != nil && float64(f.Restart.Offset) < float64(f.Restart.At-1)*f.FrameTicks()
}

// leavesItsSiblings is whether f's restart moves the reference's timeline off
// its siblings': behind where it left (restartsBehind), or forward of where it
// left by more than DriftTolerance, which the user's option A on #2124 reads as
// the reference stepping ahead of its own clock. A forward step within
// DriftTolerance leaves a sibling within the band.
func leavesItsSiblings(f timingshapes.Feed) bool {
	if f.Restart == nil || restartsBehind(f) {
		return f.Restart != nil
	}
	ahead := float64(f.Restart.Offset) - float64(f.Restart.At)*f.FrameTicks()
	return ahead > f.Policy().DriftTolerance.Seconds()*float64(f.Source)
}

// onNewMap is, per track, how many units the stage placed on a map a break set.
func (r oracleRun) onNewMap() map[api.TrackID]int {
	out := map[api.TrackID]int{}
	for _, gu := range r.placed {
		if gu.OnInterval {
			out[gu.Unit.TrackID]++
		}
	}
	return out
}

// refused is, per track, how many units A26 refused.
func (r oracleRun) refused() map[api.TrackID]int {
	out := map[api.TrackID]int{}
	for _, u := range r.report.unanchorable {
		out[u.track]++
	}
	return out
}

// law9 is #2113's (#2115) and #2124's: a ladder's reference restarting alone,
// with its audio, behind where it left or ahead of it past DriftTolerance
// (leavesItsSiblings), while a sibling keeps counting. Only the
// reference moves the map (ADR-0012, #1262), so the sibling is missing data:
// none of it is placed on the map the restart set, A26 refuses it, and one WARN
// names it (#2042, #2090). What restarted is placed on that map, unrefused.
// Restart is Named's alone (Fuzz draws none), so the law, like law 10, ranges
// over the named shapes only (namedLaws), and no law's seed moves.
var law9 = oracleLaw{
	name:   "9",
	claim:  "a sibling its reference's restart alone strands, behind or ahead, is refused on A26 with one WARN, never placed",
	source: "the user's option D on #2113 and option A on #2124; ADR-0012; #1262; #2042",
	applies: func(f timingshapes.Feed) bool {
		return leavesItsSiblings(f) && f.Restarts(f.Reference()) &&
			slices.ContainsFunc(f.Legs, func(leg timingshapes.Leg) bool { return !f.Restarts(leg.ID) })
	},
	holds: func(_ *testing.T, r oracleRun) []string {
		placed, refused := r.onNewMap(), r.refused()
		var out []string
		for _, track := range r.tracks() {
			if r.feed.Restarts(track) {
				if placed[track] == 0 || refused[track] != 0 {
					out = append(out, fmt.Sprintf("%s restarted with the reference: %d units on its map, %d refused on A26, "+
						"want some and none", track, placed[track], refused[track]))
				}
				continue
			}
			named := strings.Count(r.logged.String(), "track="+string(track)+" reference="+string(r.feed.Reference()))
			if placed[track] != 0 || refused[track] == 0 || named != 1 {
				out = append(out, fmt.Sprintf("%s kept counting: %d units on the reference's new map, %d refused on A26, "+
					"named in %d WARNs, want none, some and one", track, placed[track], refused[track], named))
			}
		}
		return out
	},
}

// law10 is law 9's converse (#2121 review, #2115): a ladder whose every leg
// restarts on one instant, behind where it left, follows its reference onto
// the map the restart set whatever its legs' arrivals do, so every track is
// placed there, A26 refuses nothing and nothing is logged at WARN. Arrival is
// not a timestamp.
var law10 = oracleLaw{
	name:   "10",
	claim:  "a ladder restarting together is placed on its new map whatever its arrivals, with no A26 and no WARN",
	source: "#2113's converse (#2121 review); ADR-0012",
	applies: func(f timingshapes.Feed) bool {
		return restartsBehind(f) && len(f.Legs) > 1 && f.Restart.Legs == nil
	},
	holds: func(_ *testing.T, r oracleRun) []string {
		placed := r.onNewMap()
		var out []string
		for _, track := range r.tracks() {
			if placed[track] == 0 {
				out = append(out, fmt.Sprintf("%s restarted with the reference and placed nothing on its map", track))
			}
		}
		for track, n := range r.refused() {
			out = append(out, fmt.Sprintf("A26 refused %d of %s's units, want none", n, track))
		}
		if n := strings.Count(r.logged.String(), "level=WARN"); n != 0 {
			out = append(out, fmt.Sprintf("%d lines logged at WARN, want none", n))
		}
		return out
	},
}

// namedLaws are the laws judged over the named shapes alone: their domain is
// one Fuzz never draws.
var namedLaws = []oracleLaw{law9, law10}

// oracleVectors are the option vectors every law is judged under, each on its
// own draw of the same size (the lead's decision of 2026-11-09 on #1681): the
// arrival-time stage, and the inherited timeline of CMAF-Ingest's tfdt and
// hls-pull's PDT (timingshapes.FuzzInherited), where C4 is judged too. An
// inherited law's name, and its expected-red key, ends " inherited". Law 1c is
// the arrival vector's alone, drawn last so that no other law's seed moves.
var oracleVectors = []struct {
	suffix string
	fuzz   func(*rand.Rand, string) timingshapes.Feed
	laws   []oracleLaw
}{
	{"", timingshapes.Fuzz, oracleLaws},
	{" inherited", timingshapes.FuzzInherited, append(slices.Clone(oracleLaws), c4)},
	{"", timingshapes.Fuzz, []oracleLaw{law1c}},
}

// TestEveryLawHoldsOverItsOwnShapeFamilies draws each law's shapes from its
// own families, under each vector, until it has judged its budget of shapes
// in its domain, every one also held to monotonic. The seed is logged;
// ORACLE_SEED replays it. Each law draws on the seed plus its index, counted
// on from the arrival vector's into the inherited one's, so the arrival
// vector's records keep their seeds.
func TestEveryLawHoldsOverItsOwnShapeFamilies(t *testing.T) {
	shapes, seed := oracleBudget(t)
	t.Logf("ORACLE_SEED=%d ORACLE_SHAPES=%d", seed, shapes)
	index := 0
	for _, vector := range oracleVectors {
		for _, law := range vector.laws {
			name := law.name + vector.suffix
			r := rand.New(rand.NewSource(seed + int64(index)))
			index++
			t.Run("law "+name, func(t *testing.T) {
				t.Parallel()
				var tally, steady timingshapes.Tally
				var tracks, behind int
				counted := law.name == "4" && vector.suffix != "" // behindReference is an inherited timeline's alone (#2003)
				for draws := 0; tally.Checked() < shapes; draws++ {
					if draws > 20*shapes {
						t.Fatalf("law %s: %d draws reached its domain %d times", name, draws, tally.Checked())
					}
					f := vector.fuzz(r, law.families[r.Intn(len(law.families))])
					if !law.applies(f) {
						continue
					}
					run := runOracle(t, f)
					tally.Judge(f, timingshapes.Expected(f, name), law.holds(t, run)...)
					if monotonicApplies(f) {
						steady.Judge(f, timingshapes.Expected(f, "monotonic under "+name), monotonic(run))
					}
					if counted {
						for _, track := range run.tracks() {
							tracks++
							if behindReference(f, track) {
								behind++
							}
						}
					}
				}
				if counted {
					t.Logf("law %s left out %d of its shapes' %d tracks, those behind the reference (#1771)", name, behind, tracks)
				}
				tally.Report(t, name, law.claim, timingshapes.Draw(shapes, seed))
				steady.Report(t, "monotonic under "+name, "positions never go backward and the stage never stops",
					timingshapes.Draw(shapes, seed))
			})
		}
	}
	if oracleExhaustive(shapes) {
		t.Run("the bound", testOracleBound)
	}
}

// boundRun is what the bounded check read off one run of its single track
// (formal/cutrule_bounded_test.go's crResult): the frames whose unit carries
// Boundary, the frames where the anchor moved without one, the positions lost
// and the units placed in a position below one placed before them.
type boundRun struct {
	oracleRun
	boundaries, unboundary []int
	lost, backward         int
}

func readBound(t *testing.T, f timingshapes.Feed) boundRun {
	b := boundRun{oracleRun: runOracle(t, f)}
	b.lost = len(b.positionsLost()[f.Reference()])
	var anchor Anchor
	last, first := int64(math.MinInt64), true
	for _, gu := range b.placed {
		frame := b.of[keyOf(gu.Unit)].Frame
		if gu.Boundary {
			b.boundaries = append(b.boundaries, frame)
		}
		if !first && gu.Anchor != anchor && !gu.Boundary {
			b.unboundary = append(b.unboundary, frame)
		}
		anchor, first = gu.Anchor, false
		if gu.Segment < last {
			b.backward++
		}
		last = max(last, gu.Segment)
	}
	return b
}

// boundClaim is one of the bounded check's claims that is still a law or a
// criterion (decision 23): law1-never-reanchors went with decision 17 and
// hole-step with decision 19. no-loss is law 1a as first written and
// law4-one-position law 4 as first written, both counted for the table run.sh
// prints and not judged; law-1a, decision 18's qualifier with it, and law-4,
// ADR-0008's #1156 wording (user, 2026-10-28 on #1256), are (#1480).
type boundClaim struct {
	name, source string
	judged       bool
	applies      func(timingshapes.Feed) bool
	holds        func(boundRun) bool
}

func smallStep(f timingshapes.Feed) bool {
	return f.Family == "step" && 2*magnitude(f.Step) <= int64(f.FrameTicks())
}

var boundClaims = []boundClaim{
	{"no-loss", "#1257 criterion 1; decision 10; law 1a as first written", false,
		func(f timingshapes.Feed) bool { return f.Family == "jitter" },
		func(b boundRun) bool { return b.lost == 0 }},
	{"law-1a", "decisions 17 and 18", true,
		func(f timingshapes.Feed) bool { return f.Family == "jitter" },
		func(b boundRun) bool { return b.lost <= b.misreadsLost()[b.feed.Reference()] }},
	{"idr-alone", "#1257 criterion 4; decision 11; law 1b", true, idrAlone,
		func(b boundRun) bool { return len(b.boundaries) == 0 }},
	{"jump-on-own-idr", "#1257 criterion 4; decisions 11 and 13", false,
		func(f timingshapes.Feed) bool {
			_, followed := f.Legs[0].Jitter[f.StepIDR()+f.GOP+1]
			return smallStep(f) && !followed
		},
		func(b boundRun) bool {
			return len(b.boundaries) == 1 && b.boundaries[0] == b.feed.StepIDR() && b.lost == 0
		}},
	{"large-step-reanchors", "#1257; decisions 7, 19 and 20", true,
		func(f timingshapes.Feed) bool { return f.Family == "step" && !smallStep(f) },
		func(b boundRun) bool { return len(b.boundaries) >= 1 }},
	{"hole-gap", "#1257 criterion 6; decision 19", false,
		func(f timingshapes.Feed) bool { return f.Family == "hole" },
		func(b boundRun) bool { return len(b.boundaries) == 0 && b.lost == 0 }},
	{"law4-one-position", "law 4 as first written", false,
		func(timingshapes.Feed) bool { return true },
		func(b boundRun) bool { return b.lost <= len(b.boundaries) }},
	{"law-4", "law 4; ADR-0008's #1156 correction", true,
		func(timingshapes.Feed) bool { return true },
		func(b boundRun) bool { return b.lost <= len(b.boundaries)*perInterval(b.feed, b.feed.Reference()) }},
	{"law2-boundary", "law 2; TIME-8", true,
		func(timingshapes.Feed) bool { return true },
		func(b boundRun) bool { return len(b.unboundary) == 0 }},
	{"monotonic", "TIME-8; ARC-1", true,
		func(timingshapes.Feed) bool { return true },
		func(b boundRun) bool { return b.backward == 0 && b.fault == nil }},
}

// testOracleBound enumerates the cut rule's bound, 122,353 shapes, and prints
// its table in run.sh's form, so the counts can be held against
// `formal/run.sh --ref <head> --no-experiment` at the same head.
func testOracleBound(t *testing.T) {
	started := time.Now()
	tallies := make([]timingshapes.Tally, len(boundClaims))
	n := 0
	for f := range timingshapes.Bounded() {
		n++
		b := readBound(t, f)
		for i, c := range boundClaims {
			if !c.applies(f) {
				continue
			}
			broke := ""
			if !c.holds(b) {
				broke = fmt.Sprintf("Boundary at frames %v, %d positions lost, anchor moved without Boundary at %v, %d backward, fault %v",
					b.boundaries, b.lost, b.unboundary, b.backward, b.fault)
			}
			tallies[i].Judge(f, nil, broke)
		}
	}
	if n != timingshapes.BoundedCount {
		t.Errorf("the bound enumerated %d shapes, want %d", n, timingshapes.BoundedCount)
	}
	t.Logf("%d shapes in %v", n, time.Since(started).Round(time.Millisecond))
	for i, c := range boundClaims {
		tl := &tallies[i]
		verdict := "holds"
		if tl.Violated() > 0 {
			verdict = "VIOLATED"
		}
		t.Logf("%-22s %-8s %6d of %6d shapes violate  (%s)", c.name, verdict, tl.Violated(), tl.Checked(), c.source)
	}
	for i, c := range boundClaims {
		if c.judged {
			tallies[i].Report(t, c.name, c.source, -1)
		}
	}
}

// oracleNamedRows are the rows each fixing task proved itself with, gathered
// by reference (decision 24): the row stays in its own file as that task's
// proof, and its shape, ported into timingshapes.Named under the tag listed
// here, runs through every law whose domain holds it. #1109's row is #1465's,
// audio ahead at start; the rest of #1109 stays a known limit in both
// directions (user 2026-10-28, #1465), so the fuzzed "lead" family more than
// d + DriftTolerance ahead or DriftTolerance behind is outside the loss and sync
// laws' domains (timingshapes.Feed.Outside).
var oracleNamedRows = []struct{ issue, test, file, shape string }{
	{"#1102", "TestATornReturnsAudioResumesAtTheVideosPosition", "stranded_test.go", "#1102"},
	{"#1121", "TestAReanchorsOwnIDRIsNotTheClosedIntervalsTail", "stranded_test.go", "#1121"},
	{"#1121, law 2", "TestEveryTrackOpensTheIntervalItsAnchorMovedTo", "stranded_test.go", "#1121"},
	{"#1137", "TestARetiredTailBeyondTheToleranceIsNotPlaced", "stranded_test.go", "#1137"},
	{"#1103", "TestAKeyframeWithinHalfAFrameOfItsBoundaryLosesNoPosition", "stepboundary_test.go", "#1103"},
	{"#1257, a hole on the lattice", "TestAHoleOnTheLatticeIsAGapAtAnyLength", "stepboundary_test.go", "hole on the lattice"},
	{"#1257, a shift that persists", "TestARunWhoseIDRsMissTheirBoundariesReanchorsAtTheNextIDR", "stepboundary_test.go", "sub-half-frame step"},
	{"#1257, jitter on one IDR alone", "TestAKeyframeLateOnItsOwnTwiceInARowOpensNothing", "stepboundary_test.go", "IDR 200 alone"},
	{"#1257, keyframes late on their own", "TestAKeyframeLateOnItsOwnTwiceInARowOpensNothing", "stepboundary_test.go", "keyframes 2000 ticks late"},
	{"#1257, a leg off the map", "TestALegConstantlyOffTheMapOpensNoInterval", "stepboundary_test.go", "a leg constantly"},
	{"#1384", "TestAnEarlyStepPastHalfAFrameLosesAtMostOnePosition", "stepboundary_test.go", "#1384"},
	{"#1384, GOP d/2", "TestAnEarlyStepPastHalfAFrameAtGOPHalfOfDLosesAtMostOnePosition", "stepboundary_test.go", "#1384"},
	{"#1258", "TestAThreeSecondGOPIntoATwoSecondGridIsRefusedOnItsThirdKeyframe", "../channel/gopoffgrid_test.go", "#1258"},
	{"#1258", "TestGOPsThatDivideTheGridAreAccepted", "../channel/gopoffgrid_test.go", "#1258"},
	{"#1100", "TestOnlyTheReferenceLegMovesTheMapInEveryArrivalOrder", "reanchor_test.go", "#1100"},
	{"#1104", "TestOnlyTheReferenceLegMovesTheMapInEveryArrivalOrder", "reanchor_test.go", "#1104"},
	{"#1086", "TestOnlyTheReferenceLegMovesTheMapInEveryArrivalOrder", "reanchor_test.go", "#1086"},
	{"#1106", "TestLegsOnTheirOwnMillisecondClocksGetOneVerdictInEveryOrder", "reanchor_test.go", "#1106"},
	{"#1700, a ladder step", "TestASiblingAtTheHoldsLastInstantLosesTheSamePositionsInEveryArrivalOrder", "millisecondstep_test.go", "#1700 ladder step"},
	{"#1700, an early step", "TestAnAnchorOnAJitteredIDRLosesNoMoreOnALongerFeed", "millisecondstep_test.go", "#1700 step"},
	{"#1465", "TestAudioLeadingItsVideoAtStartLosesNothingAndSitsOnIt", "startlead_test.go", "#1465"},
	{"#2113", "TestAReferenceRestartingAloneLeavesItsSiblingsRefusedAtEveryArrivalPhase", "referencealone_test.go",
		"#2113 the reference restarting alone"},
	{"#2124", "TestAReferenceSteppingForwardAloneLeavesItsSiblingsRefused", "referencealone_test.go",
		"#2124 the reference stepping forward alone"},
	{"#2113, the converse", "TestALadderRestartingTogetherKeepsEverySiblingWhateverItsLegsArrivalsDo", "referencealone_test.go",
		"#2113 the ladder restarting together"},
}

// TestOracleNamedRowsAreGathered is criterion 3's table check: every listed
// test is defined in its file, and its shape is among the named shapes.
func TestOracleNamedRowsAreGathered(t *testing.T) {
	t.Parallel()
	named := timingshapes.Named()
	for _, row := range oracleNamedRows {
		source, err := os.ReadFile(row.file)
		if err != nil {
			t.Errorf("%s: %v", row.issue, err)
			continue
		}
		if !strings.Contains(string(source), "\nfunc "+row.test+"(t *testing.T) {") {
			t.Errorf("%s: %s defines no %s", row.issue, row.file, row.test)
		}
		if !slices.ContainsFunc(named, func(f timingshapes.Feed) bool { return strings.HasPrefix(f.Name, row.shape) }) {
			t.Errorf("%s: no named shape starts %q", row.issue, row.shape)
		}
	}
}

// TestEveryLawHoldsOverEachNamedShape runs every law whose domain holds the
// shape, namedLaws' too, and monotonic, over every named shape. Each expected-red class but #1482 and
// #2019 (which have no named shapes) carries named shapes of its own issue,
// so its count is held at every seed.
func TestEveryLawHoldsOverEachNamedShape(t *testing.T) {
	t.Parallel()
	laws := append(slices.Clone(oracleLaws), namedLaws...)
	tallies := map[string]*timingshapes.Tally{}
	for _, law := range laws {
		tallies[law.name] = &timingshapes.Tally{}
	}
	var steady timingshapes.Tally
	for _, f := range timingshapes.Named() {
		run := runOracle(t, f)
		for _, law := range laws {
			if law.applies(f) {
				tallies[law.name].Judge(f, timingshapes.Expected(f, law.name), law.holds(t, run)...)
			}
		}
		if monotonicApplies(f) {
			steady.Judge(f, nil, monotonic(run))
		}
	}
	for _, law := range laws {
		tallies[law.name].Report(t, law.name, law.claim, timingshapes.NamedDraw)
	}
	steady.Report(t, "monotonic", "positions never go backward and the stage never stops", timingshapes.NamedDraw)
}
