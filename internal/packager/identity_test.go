package packager

import (
	"bytes"
	"fmt"
	"iter"
	"log/slog"
	"math/rand"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// identityRun packages placed units on one policy with a reporter and a WARN
// log, calling inject on the v720 fragmenter after the unit at index at.
func identityRun(t *testing.T, placed []timing.GridUnit, policy Policy, at int, inject func(*fragmenter)) (*recordingReporter, string) {
	t.Helper()
	return identityRunOn(t, placed, policy, "v720", at, inject)
}

// identityRunOn is identityRun, calling inject on track's fragmenter.
func identityRunOn(t *testing.T, placed []timing.GridUnit, policy Policy, track api.TrackID, at int,
	inject func(*fragmenter),
) (*recordingReporter, string) {
	t.Helper()

	written := newRecordingWriter()
	report := &recordingReporter{}
	logged := &bytes.Buffer{}
	media, err := New(Options{
		Writer:    written,
		Tracks:    []TrackSpec{videoSpec(), audioSpec()},
		Clock:     frozenClock{at: packagerEpoch},
		Missing:   written,
		Concealed: written,
		GOPPolicy: policy,
		Conceal:   newSlateConcealer(t),
		Report:    report,
		Logger:    slog.New(slog.NewTextHandler(logged, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for i, unit := range placed {
		if err := media.Push(unit); err != nil {
			t.Fatalf("Push: %v", err)
		}
		if i == at && inject != nil {
			inject(media.tracks[track])
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return report, logged.String()
}

// TestTheOutputIdentitiesHoldOnEveryRecordedPath is criterion 2's other side
// (decisions 4 and 5 on #1259): a clean capture, a reordered one, a hole GEN-8
// completed short, padded or spliced, and a lost head, raise no WARN and no
// count, since every break in them is one a segment.concealed row records.
func TestTheOutputIdentitiesHoldOnEveryRecordedPath(t *testing.T) {
	healthy := readUnitFixture(t, healthyFixture)
	lostHead, _ := loseTheHead(t)
	// Every timestamp moved by -1, 0 or +1 ms, as tsfeed --jitter 1 moves a
	// feed's: an audio frame straddling a boundary then runs up to a frame and
	// a millisecond past it, which is the step into the next position.
	var jittered []api.MediaUnit
	for i, unit := range healthy {
		shift := int64(i*7%3-1) * timing.MPEG2TSTimescale / 1000
		unit.PTS, unit.DTS = unit.PTS+shift, unit.DTS+shift
		jittered = append(jittered, unit)
	}
	for name, units := range map[string][]api.MediaUnit{
		"healthy":   healthy,
		"jittered":  jittered,
		"reordered": readBFrameFixture(t),
		"damaged":   readUnitFixture(t, damagedFixture),
		"lost head": lostHead,
	} {
		placed := placeOnTheGrid(t, units)
		for _, policy := range []Policy{PolicyShort, PolicyPad, PolicySplice} {
			report, logged := identityRun(t, placed, policy, -1, nil)
			if len(report.violations) > 0 || strings.Contains(logged, "packager: a position's") {
				t.Errorf("%s, %s: %v\n%s", name, policy, report.violations, logged)
			}
		}
	}
}

// TestAPadItsGeneratorLeftShortIsHeldToItsShortfall (#1412): the healthy
// capture's last audio position is configured pad, the slate returns nothing for
// AAC, and its row says short. The EXTINF sum reads that row as the listed
// duration, nominal less the shortfall, so the position holds clean (the
// recorded-path test above) and media two frames past it is counted. A pad row
// there would hold the position only to "nominal less the shortfall, or more",
// which two frames more than one frame of media still is.
func TestAPadItsGeneratorLeftShortIsHeldToItsShortfall(t *testing.T) {
	placed := placeOnTheGrid(t, readUnitFixture(t, healthyFixture))
	report, logged := identityRun(t, placed, PolicyPad, len(placed)-1, func(f *fragmenter) {
		audio := f.packager.tracks["a-main"]
		audio.tfdt += uint64(2 * audio.frameDuration)
	})
	if got := report.violations; !slices.Equal(got, []string{"a-main/" + IdentityEXTINFSum}) {
		t.Errorf("counted %v, want one a-main %s\n%s", got, IdentityEXTINFSum, logged)
	}
}

// TestABrokenOutputIdentityIsWarnedAndCountedOnce is criterion 2: a position
// whose decode time advanced by one tick more than its samples last breaks the
// tfdt chain to the next, and one whose media runs two frames past its EXTINF
// breaks the EXTINF sum; each raises one WARN and one count, on its own
// identity, and nothing else does.
func TestABrokenOutputIdentityIsWarnedAndCountedOnce(t *testing.T) {
	placed := placeOnTheGrid(t, readUnitFixture(t, healthyFixture))
	// A unit of v720 well inside its second position.
	at, first := -1, int64(-1)
	for i, gu := range placed {
		if gu.Unit.TrackID != "v720" {
			continue
		}
		if first < 0 {
			first = gu.Segment
		}
		if gu.Segment == first+1 && !gu.Unit.RandomAccess {
			at = i
			break
		}
	}
	if at < 0 {
		t.Fatal("the healthy capture has no second video position")
	}
	for _, c := range []struct {
		name     string
		by       func(f *fragmenter) uint64
		identity string
		message  string
	}{
		{"one tick", func(*fragmenter) uint64 { return 1 }, IdentityTFDTChain, "tfdt is not the previous one's"},
		{"two frames", func(f *fragmenter) uint64 { return uint64(2 * f.frameDuration) }, IdentityEXTINFSum, "more than a frame off the EXTINF"},
	} {
		t.Run(c.name, func(t *testing.T) {
			report, logged := identityRun(t, placed, PolicyShort, at, func(f *fragmenter) { f.tfdt += c.by(f) })
			counted := 0
			for _, v := range report.violations {
				if v == "v720/"+c.identity {
					counted++
				}
			}
			if counted != 1 || strings.Count(logged, c.message) != 1 {
				t.Errorf("%d %s counts and %d WARNs, want one of each\n%v\n%s",
					counted, c.identity, strings.Count(logged, c.message), report.violations, logged)
			}
			if c.identity == IdentityTFDTChain && len(report.violations) != 1 {
				t.Errorf("a one-tick break counted %v, want the tfdt chain alone", report.violations)
			}
		})
	}
}

// TestTheTFDTChainIsHeldInsideOneAnchor pins the chain's anchor clause (#1473,
// probe B1 of the milestone #4 close-out audit): TIME-3 chains a position's tfdt
// to the previous one's end inside one Interval, so a position opening on a new
// Interval's anchor starts a chain of its own. The one-tick break above, with
// every v720 position after the broken one moved onto a new anchor that maps
// each unit to the same grid time, is counted nowhere.
func TestTheTFDTChainIsHeldInsideOneAnchor(t *testing.T) {
	placed := placeOnTheGrid(t, readUnitFixture(t, healthyFixture))
	at, first, moved := -1, int64(-1), false
	for i, gu := range placed {
		if gu.Unit.TrackID != "v720" {
			continue
		}
		if first < 0 {
			first = gu.Segment
		}
		if gu.Segment == first+1 && !gu.Unit.RandomAccess && at < 0 {
			at = i
		}
		if gu.Segment < first+2 {
			continue
		}
		if !moved && !gu.Unit.RandomAccess {
			t.Fatal("the healthy capture's third video position opens on no keyframe, so no Interval can open there")
		}
		old := gu.Anchor
		anchor := timing.Anchor{PTS: old.PTS + old.Timescale, Timescale: old.Timescale, At: old.At.Add(time.Second)}
		if anchor.GridTime(gu.Grid, gu.Unit.DTS, timing.VideoTimescale) != old.GridTime(gu.Grid, gu.Unit.DTS, timing.VideoTimescale) {
			t.Fatal("the new anchor moves a unit's decode time")
		}
		placed[i].Anchor, placed[i].Boundary = anchor, gu.Boundary || !moved
		moved = true
	}
	if at < 0 || !moved {
		t.Fatal("the healthy capture has no second and third video position")
	}
	report, logged := identityRun(t, placed, PolicyShort, at, func(f *fragmenter) { f.tfdt++ })
	if len(report.violations) > 0 || strings.Contains(logged, "packager: a position's") {
		t.Errorf("a break across a new anchor counted %v, want nothing\n%s", report.violations, logged)
	}
}

// TestAOneSamplePositionStartsTheChain is N9 on #1420 (#1259 decision 4): a
// track's first position holding one sample, which the deadline backstop
// completes before any step measures a frame, has no frame to hold its own
// identities to, but it still starts the chain, so the next position's tfdt is
// read from its end. Completed as it is, short by all but its sample, its row
// records the gap and nothing is counted; one whose decode time ran a frame and
// more past the next position's tfdt breaks the chain there, once.
func TestAOneSamplePositionStartsTheChain(t *testing.T) {
	var placed []timing.GridUnit
	first := int64(noSegment)
	for _, gu := range placeOnTheGrid(t, readUnitFixture(t, healthyFixture)) {
		if gu.Unit.TrackID != "v720" {
			continue
		}
		if first == noSegment {
			first = gu.Segment
		}
		if gu.Segment == first && len(placed) > 0 {
			continue
		}
		placed = append(placed, gu)
	}
	trackGrid, err := placed[0].Grid.Track(timing.VideoTimescale)
	if err != nil {
		t.Fatal(err)
	}
	overdue := placed[0].Grid.InstantOf(trackGrid.PresentationStart(first+1)+
		timing.DeadlineGraceSegments*trackGrid.SegmentDuration, trackGrid.Timescale)
	// Past the next position's start by two frames at 25 fps.
	overlap := uint64(trackGrid.SegmentDuration + 2*timing.VideoTimescale/25)
	for _, c := range []struct {
		name string
		by   uint64
		want []string
	}{{"as completed", 0, nil}, {"overlapping the next", overlap, []string{"v720/" + IdentityTFDTChain}}} {
		t.Run(c.name, func(t *testing.T) {
			report, logged := identityRun(t, placed, PolicyShort, 0, func(f *fragmenter) {
				f.tfdt += c.by
				if err := f.packager.CheckDeadlines(overdue); err != nil {
					t.Fatalf("CheckDeadlines: %v", err)
				}
				if f.frameDuration != 0 {
					t.Fatalf("the backstop completed the one-sample position with a %d-tick frame, want none measured", f.frameDuration)
				}
			})
			if !slices.Equal(report.violations, c.want) || strings.Count(logged, "packager: a position's") != len(c.want) {
				t.Errorf("counted %v, want %v\n%s", report.violations, c.want, logged)
			}
		})
	}
}

// TestFiveIntervalsOpeningInsideOnePositionAreReadAsItsSeam is #1632's
// criterion 2: five Intervals open while v720's second position is open, each
// on the a-main unit that carries its Boundary, and the rest of the position
// comes on the first of them with none, as a unit the closed Interval carries
// does. Each anchor maps every unit to the grid time it had. Marked on an
// Interval's anchor, the position holds a re-anchor's seam, so its media two
// frames past the EXTINF is counted nowhere; marked a track's own re-map, it is
// held to the EXTINF and counted once. A memory of the last four anchors had
// lost the first by the fifth and counted the seam.
func TestFiveIntervalsOpeningInsideOnePositionAreReadAsItsSeam(t *testing.T) {
	healthy := placeOnTheGrid(t, readUnitFixture(t, healthyFixture))
	base := healthy[0].Anchor
	// v720's second position's opener, and its first unit after five a-main
	// units have followed that opener.
	opener, inside, first, audio := -1, -1, int64(-1), 0
	for i, gu := range healthy {
		switch {
		case gu.Anchor != base || gu.OnInterval:
			t.Fatalf("unit %d is not on the capture's first anchor, which no break set", i)
		case gu.Unit.TrackID != "v720":
			if opener >= 0 {
				audio++
			}
		case first < 0:
			first = gu.Segment
		case gu.Segment == first+1 && opener < 0:
			opener = i
		case gu.Segment == first+1 && audio >= 5 && inside < 0:
			inside = i
		}
	}
	if inside < 0 {
		t.Fatal("the healthy capture's second video position holds no unit five audio units past its opener")
	}
	anchor := func(k int64) timing.Anchor {
		return timing.Anchor{PTS: base.PTS + k*base.Timescale, Timescale: base.Timescale, At: base.At.Add(time.Duration(k) * time.Second)}
	}
	for _, c := range []struct {
		name       string
		onInterval bool
		want       []string
	}{
		{"an Interval's anchor", true, nil},
		{"a track's own re-map", false, []string{"v720/" + IdentityEXTINFSum}},
	} {
		t.Run(c.name, func(t *testing.T) {
			placed := slices.Clone(healthy)
			opened := int64(0)
			for i := opener + 1; i < len(placed); i++ {
				gu := &placed[i]
				timescale := int64(timing.AudioTimescale)
				if gu.Unit.TrackID == "v720" {
					timescale = timing.VideoTimescale
					if i < inside {
						continue
					}
					gu.Anchor, gu.OnInterval = anchor(1), c.onInterval
				} else {
					gu.Boundary = opened < 5
					opened = min(opened+1, 5)
					gu.Anchor, gu.OnInterval = anchor(opened), true
				}
				if gu.Anchor.GridTime(gu.Grid, gu.Unit.PTS, timescale) != base.GridTime(gu.Grid, gu.Unit.PTS, timescale) {
					t.Fatalf("unit %d's new anchor moves it on the grid", i)
				}
			}
			report, logged := identityRun(t, placed, PolicyShort, inside, func(f *fragmenter) {
				f.tfdt += uint64(2 * f.frameDuration)
			})
			if !slices.Equal(report.violations, c.want) {
				t.Errorf("counted %v, want %v\n%s", report.violations, c.want, logged)
			}
		})
	}
}

// TestAReturnOntoABreaksMapAfterAnOwnOverrideIsHeldToTheEXTINF (#1963): the
// audio leaves the break's map A_1 for an own override and comes back onto A_1
// inside the position it opened on the override. The return is no Interval
// opening, so that position is held to its EXTINF and its media two frames past
// it is counted once, as on a return onto A_0. The break's Boundary opens its
// position: the audio waits for its video's restart rather than enter A_1 inside
// a position it opened on an override of its own (#2496). A seam inside one is
// TestFiveIntervalsOpeningInsideOnePositionAreReadAsItsSeam's.
func TestAReturnOntoABreaksMapAfterAnOwnOverrideIsHeldToTheEXTINF(t *testing.T) {
	placed := identityPlace(t, timingshapes.ReturnAfterOwnOverride())
	var seam, own, back int
	var broke timing.Anchor
	var before, last int64 // the audio's position before the break's Boundary, and its latest
	seam, own, back = -1, -1, -1
	for i, gu := range placed {
		switch {
		case gu.Unit.TrackID != timingshapes.Audio:
		case seam < 0 && gu.Boundary:
			seam, broke, before = i, gu.Anchor, last
		case seam >= 0 && own < 0 && gu.Anchor != broke:
			own = i
		case own >= 0 && back < 0 && gu.Anchor == broke && gu.Segment == placed[own].Segment:
			back = i
		case own >= 0 && gu.Anchor != broke && gu.Segment > placed[own].Segment:
			own = i
		}
		if gu.Unit.TrackID == timingshapes.Audio {
			last = gu.Segment
		}
	}
	if back < 0 {
		t.Fatalf("no audio unit returns onto the break's map inside a position its own override opened (seam %d, own %d)", seam, own)
	}
	if placed[seam].Segment == before {
		t.Errorf("the break's Boundary entered position %d inside it, after audio on another map; "+
			"waiting for its video's restart, it opens its position (#2496)", before)
	}
	if !placed[seam].OnInterval || placed[back].OnInterval {
		t.Errorf("the break's Boundary is marked %v and the return %v, want true and false", placed[seam].OnInterval, placed[back].OnInterval)
	}
	if report, logged := identityRun(t, placed, PolicyShort, -1, nil); len(report.violations) > 0 {
		t.Errorf("the healthy return counted %v, want nothing\n%s", report.violations, logged)
	}
	report, logged := identityRunOn(t, placed, PolicyShort, timingshapes.Audio, back, func(f *fragmenter) {
		f.tfdt += uint64(2 * f.frameDuration)
	})
	if want := []string{"a-main/" + IdentityEXTINFSum}; !slices.Equal(report.violations, want) {
		t.Errorf("the return counted %v, want %v\n%s", report.violations, want, logged)
	}
}

// Laws 3 and 7 of the timing oracle (epic #1254, task #1256), over what the
// packager writes for the oracle's shapes: internal/timing's oracle_test.go
// holds the stage's laws, and these drive timing.Stage into a packager because
// loseHead is the packager's and the packager imports internal/timing. Each
// shape is packaged under GEN-8's short and pad policies, and its 25 fps, 2 s
// shapes under splice too, whose slate is built for that grid.

// identityStage is the stage internal/channel builds for the feed, as the
// oracle's oracleOptions builds it.
func identityStage(t *testing.T, f timingshapes.Feed) timing.StageOptions {
	t.Helper()
	segment, whole := f.SegmentTicks(timing.VideoTimescale)
	if !whole {
		t.Fatalf("%s: d = %v is no whole number of grid ticks", f, f.Segment)
	}
	options := timing.StageOptions{
		SegmentDuration:   segment,
		Timescale:         timing.VideoTimescale,
		ChunkDuration:     500 * time.Millisecond,
		AvailabilityStart: timing.Epoch(),
		SourceTimescale:   f.Source,
		MaxHeld:           1 << 16,
		Classification:    f.Policy(),
		Tracks:            map[api.TrackID]timing.Track{},
		ReferenceVideo:    f.Reference(),
		PaceToArrival:     f.Paced,
	}
	for _, leg := range f.Legs {
		options.Tracks[leg.ID] = timing.Track{Timescale: timing.VideoTimescale, Video: true}
	}
	if f.Audio {
		options.Tracks[timingshapes.Audio] = timing.Track{Timescale: timing.AudioTimescale}
		options.ReferenceAudio = timingshapes.Audio
	}
	if f.Declared {
		options.FrameRate = f.Rate
	}
	if f.Resumed {
		options.Resumed = func(unit api.MediaUnit) bool { return unit.Discontinuity }
	}
	return options
}

// identityPlace runs a shape through timing.Stage.
func identityPlace(t *testing.T, f timingshapes.Feed) []timing.GridUnit {
	t.Helper()
	in := make(chan api.MediaUnit)
	out, err := timing.Stage(t.Context(), in, identityStage(t, f))
	if err != nil {
		t.Fatalf("%s: Stage: %v", f, err)
	}
	go func() {
		defer close(in)
		for _, u := range f.Units() {
			u.Payload = payload(0x21, 64)
			in <- u.MediaUnit
		}
	}()
	var placed []timing.GridUnit
	for gu := range out {
		placed = append(placed, gu)
	}
	return placed
}

// identityPackage packages placed units under one policy.
func identityPackage(t *testing.T, f timingshapes.Feed, placed []timing.GridUnit, policy Policy) *recordingWriter {
	t.Helper()
	written := newRecordingWriter()
	var specs []TrackSpec
	for _, leg := range f.Legs {
		spec := videoSpec()
		spec.ID = leg.ID
		specs = append(specs, spec)
	}
	if f.Audio {
		specs = append(specs, audioSpec())
	}
	media, err := New(Options{
		Writer: written, Tracks: specs, Clock: frozenClock{at: packagerEpoch},
		Missing: written, Concealed: written, GOPPolicy: policy, Conceal: newSlateConcealer(t),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for _, gu := range placed {
		if err := media.Push(gu); err != nil {
			t.Fatalf("%s, %s: Push: %v", f, policy, err)
		}
	}
	if err := media.Close(); err != nil {
		t.Fatalf("%s, %s: Close: %v", f, policy, err)
	}
	return written
}

// identityPolicies are the policies a shape is packaged under.
func identityPolicies(f timingshapes.Feed) []Policy {
	if f.Rate == (api.Rational{Num: 25, Den: 1}) && f.Segment == 2*time.Second {
		return []Policy{PolicyShort, PolicyPad, PolicySplice}
	}
	return []Policy{PolicyShort, PolicyPad}
}

// writtenSegments is a track's segments in position order.
func writtenSegments(w *recordingWriter, track api.TrackID) []int64 {
	var out []int64
	for key := range w.segments {
		if key.track == track {
			out = append(out, key.seg)
		}
	}
	slices.Sort(out)
	return out
}

// lawNoOrphanedFrame is law 3: a non-sync frame is never published into a
// position whose reference IDR was not, so every position a video track
// publishes opens on a sync sample (loseHead, internal/packager/gop.go).
func lawNoOrphanedFrame(t *testing.T, f timingshapes.Feed, w *recordingWriter) []string {
	t.Helper()
	var out []string
	for _, leg := range f.Legs {
		for _, seg := range writtenSegments(w, leg.ID) {
			body, _ := w.segment(leg.ID, seg)
			if len(body) == 0 {
				continue
			}
			if samples := allSamples(t, body); len(samples) > 0 && samples[0].Flags != mp4.SyncSampleFlags {
				out = append(out, fmt.Sprintf("%s position %d opens on a non-sync sample", leg.ID, seg))
			}
		}
	}
	return out
}

// lawTFDTChain is law 7 (Apple HLS authoring 7.3): inside one Interval, each
// completed position's tfdt is the previous one's plus its duration. As #1259's
// decision 4 reads it, that is exact where no segment.concealed row sits on
// either side; a row records a break by design (a lost tail is not decoded, a
// policy's run ends up to a frame past the boundary, a late head is short), and
// the break is then held to within a frame of the two rows' shortfalls, a frame
// being the cadence or a longer boundary-straddling step, up to two. A track's
// chain restarts where an Interval opens: at a position holding a Boundary unit
// or opening on another anchor than the one before it. A track the stage
// refused units of is held to it like any other (user, 2026-10-28 on #1256).
// A lost head's spliced slate is held exactly, across an Interval too: it ends
// at the next position's tfdt whenever that tfdt lies within a frame past
// d·(N+1), the next unit being in hand when push closes the slate (user,
// 2026-11-10 on #1799).
// Every chain break is a violation of its own.
func lawTFDTChain(t *testing.T, f timingshapes.Feed, placed []timing.GridUnit, w *recordingWriter) []string {
	t.Helper()
	var out []string
	type opened struct {
		anchor   timing.Anchor
		boundary bool
		lostHead bool
	}
	positions := map[api.TrackID]map[int64]*opened{}
	for _, gu := range placed {
		if positions[gu.Unit.TrackID] == nil {
			positions[gu.Unit.TrackID] = map[int64]*opened{}
		}
		p := positions[gu.Unit.TrackID][gu.Segment]
		if p == nil {
			p = &opened{anchor: gu.Anchor, lostHead: !gu.Unit.RandomAccess}
			positions[gu.Unit.TrackID][gu.Segment] = p
		}
		p.boundary = p.boundary || gu.Boundary || gu.Anchor != p.anchor
	}
	if len(placed) == 0 {
		return out
	}
	tracks := []api.TrackID{}
	for _, leg := range f.Legs {
		tracks = append(tracks, leg.ID)
	}
	if f.Audio {
		tracks = append(tracks, timingshapes.Audio)
	}
	for _, track := range tracks {
		timescale, frame := timing.VideoTimescale, int64(0)
		if track == timingshapes.Audio {
			timescale, frame = timing.AudioTimescale, 1024
		} else {
			frame = int64(float64(timescale) * f.LegFrameTicks(track) / float64(f.Source))
		}
		trackGrid, err := placed[0].Grid.Track(timescale)
		if err != nil {
			t.Fatal(err)
		}
		short := map[int64]int64{}
		rowed, spliced := map[int64]bool{}, map[int64]bool{}
		for _, row := range w.concealedOn(track) {
			short[row.Position] += timing.TicksIn(row.Shortfall, timescale)
			rowed[row.Position] = true
			spliced[row.Position] = row.Policy == api.ConcealSplice
		}
		var prevSeg, prevEnd, prevLast int64
		have := false
		for _, seg := range w.completed(track) {
			body, _ := w.segment(track, seg)
			fragments := mustParseSegment(t, body).Segments[0].Fragments
			tfdt := int64(fragments[0].Moof.Traf.Tfdt.BaseMediaDecodeTime())
			end, last := tfdt, int64(0)
			for _, fragment := range fragments {
				for _, sample := range fragment.Moof.Traf.Trun.Samples {
					end, last = end+int64(sample.Dur), int64(sample.Dur)
				}
			}
			p := positions[track][seg]
			chained := have && seg == prevSeg+1 && p != nil && !p.boundary &&
				positions[track][prevSeg] != nil && positions[track][prevSeg].anchor == p.anchor
			gap := tfdt - prevEnd
			// A frame is the cadence, or the step straddling the boundary
			// where it was longer, up to two (#1259's choice 4).
			slack := max(frame, min(max(last, prevLast), 2*frame))
			boundary := trackGrid.PresentationStart(seg)
			slate := have && seg == prevSeg+1 && spliced[prevSeg] && positions[track][prevSeg] != nil &&
				positions[track][prevSeg].lostHead
			switch {
			case chained && (!rowed[prevSeg] && !rowed[seg] && gap != 0 ||
				gap < -slack || gap > short[prevSeg]+short[seg]+slack):
				out = append(out, fmt.Sprintf("%s position %d's tfdt %d is %d ticks off position %d's end %d (rows record %d)",
					track, seg, tfdt, gap, prevSeg, prevEnd, short[prevSeg]+short[seg]))
			case slate && gap != 0 && tfdt >= boundary && tfdt < boundary+frame:
				out = append(out, fmt.Sprintf("%s position %d's slate ends at %d, %d ticks off position %d's tfdt %d",
					track, prevSeg, prevEnd, gap, seg, tfdt))
			}
			prevSeg, prevEnd, prevLast, have = seg, end, last, true
		}
	}
	return out
}

// identityShapes is every shape laws 3 and 7 range over: the named shapes, the
// budget's fuzzed shapes drawn across every family, and, under the make
// switch, the bound, on every input, inside the input contract or not (user,
// 2026-10-29 on #1256), and the draw the expected-red list records them
// under.
func identityShapes(t *testing.T) (iter.Seq[timingshapes.Feed], int) {
	shapes, seed, err := timingshapes.Budget()
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("ORACLE_SEED=%d ORACLE_SHAPES=%d", seed, shapes)
	all := func(yield func(timingshapes.Feed) bool) {
		for _, f := range timingshapes.Named() {
			if !yield(f) {
				return
			}
		}
		r := rand.New(rand.NewSource(seed))
		for range shapes {
			if !yield(timingshapes.Fuzz(r, timingshapes.Families[r.Intn(len(timingshapes.Families))])) {
				return
			}
		}
		if shapes >= timingshapes.Exhaustive {
			for f := range timingshapes.Bounded() {
				if !yield(f) {
					return
				}
			}
		}
	}
	return all, timingshapes.Draw(shapes, seed)
}

// TestLawsThreeAndSevenHoldOverEveryShapeTheGeneratorEmits is laws 3 and 7 over every shape the generator emits,
// each packaged shape counted once per policy, held to the expected-red list
// (timingshapes.ExpectedRed).
func TestLawsThreeAndSevenHoldOverEveryShapeTheGeneratorEmits(t *testing.T) {
	var law3, law7 timingshapes.Tally
	shapes, draw := identityShapes(t)
	for f := range shapes {
		placed := identityPlace(t, f)
		for _, policy := range identityPolicies(f) {
			written := identityPackage(t, f, placed, policy)
			name := fmt.Sprintf("%s; %s", f, policy)
			law3.Judge(name, timingshapes.ExpectedUnder(f, "3", string(policy)), lawNoOrphanedFrame(t, f, written)...)
			law7.Judge(name, timingshapes.ExpectedUnder(f, "7", string(policy)), lawTFDTChain(t, f, placed, written)...)
		}
	}
	law3.Report(t, "3", "a non-sync frame is never published into a position whose reference IDR was not", draw)
	law7.Report(t, "7", "each position's tfdt is the previous one's plus its duration", draw)
}
