package ingest

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/internal/demux"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The door's half of the inherited timeline (ING-14, m3-contribution AD-6): a
// channel whose anchor is its encoder's own tfdt tells this receiver its d, and
// a fragment whose boundary is not a multiple of it is refused here — named,
// counted and dropped — because no anchor can place it and re-fragmenting it is
// re-timing (PKG-6). A channel that states no d checks nothing, which is every
// arrival-time channel.

// the channel grid both feeders in this file run: 2 s at the 90 kHz this door
// delivers in.
const testGridTicks = 2 * deliveredTimescale

// testVideoTrack is one bound video track that knows the channel's grid.
// arrivalFor is the instant a tfdt denotes on a timeline whose origin is the
// Unix epoch — which is the instant a conforming encoder delivers that fragment
// at, and therefore the arrival these tests should hand the door.
//
// It exists because of #173: the door now refuses a *first* fragment whose tfdt
// is nowhere near the arrival it came with, and a test that paired a fixed tfdt
// with `time.Now()` was asserting a pairing no encoder produces. Using the
// instant the tfdt itself names keeps each test's own subject — the conversion,
// the position arithmetic, the sync-start rule — and makes none of them depend
// on what day it is.
func arrivalFor(tfdt, timescale int64) time.Time {
	return time.Unix(tfdt/timescale, (tfdt%timescale)*int64(time.Second)/timescale).UTC()
}

func testVideoTrack(t *testing.T, grid int64) *cmafTrack {
	t.Helper()
	track := &cmafTrack{id: "v1080", grid: grid}
	if _, _, err := track.header(testAVCInit(t, 90000)); err != nil {
		t.Fatalf("opening a test video track: %v", err)
	}
	return track
}

// TestAnOffGridFragmentBoundaryIsRefusedAndTheNextFragmentStillArrives is
// m3-contribution FR-8's refusal on an inherited timeline: a fragment whose
// boundary sits one frame past a grid position is refused by name, dropped
// whole, and the next on-grid fragment is still taken.
//
// Fixture claim: off-grid-fragment.
func TestAnOffGridFragmentBoundaryIsRefusedAndTheNextFragmentStillArrives(t *testing.T) {
	track := testVideoTrack(t, testGridTicks)
	arrival := time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)
	// Positions counted from this arrival's own place on the grid rather than
	// from zero, so the fragments are where an encoder feeding at that instant
	// would put them (#173). The offsets, which are this test's subject, are
	// untouched.
	base := int64(wallclockTfdt(arrival, testGridTicks))

	var units []api.MediaUnit
	fragment := decodeTestFragment(t,
		testFragment(t, 1, uint64(base+testGridTicks), testVideoSamples(2, 3600), 48))
	if _, err := track.units(fragment, arrival, &units); err != nil {
		t.Fatalf("an on-grid fragment at position 1: %v", err)
	}

	// One frame past position 2, which is what an encoder that fragments on its
	// own GOP rather than on the channel's d produces.
	offGrid := decodeTestFragment(t,
		testFragment(t, 2, uint64(base+2*testGridTicks+3600), testVideoSamples(2, 3600), 48))
	_, err := track.units(offGrid, arrival, &units)

	var refused *errIngestRefused
	if !errors.As(err, &refused) {
		t.Fatalf("an off-grid fragment gave %v, want a named refusal", err)
	}
	if refused.reason != RefusedOffGrid {
		t.Errorf("an off-grid fragment was refused as %q, want %q", refused.reason, RefusedOffGrid)
	}
	if status := ingestRefusalStatus(refused.reason); status != 400 {
		t.Errorf("an off-grid fragment is answered %d, want 400 (§5.3 item 5e)", status)
	}
	for _, number := range []string{"363600", "180000"} {
		if !strings.Contains(err.Error(), number) {
			t.Errorf("the refusal %q names neither the boundary nor d", err)
		}
	}
	if len(units) != 2 {
		t.Errorf("the refused fragment left %d units, want the 2 the accepted one produced — "+
			"a refused fragment is dropped whole", len(units))
	}

	// And the channel keeps running: the next on-grid fragment is taken.
	next := decodeTestFragment(t,
		testFragment(t, 3, uint64(3*testGridTicks), testVideoSamples(2, 3600), 48))
	if _, err := track.units(next, arrival, &units); err != nil {
		t.Fatalf("the fragment after a refusal: %v", err)
	}
	if len(units) != 4 {
		t.Errorf("the door produced %d units over two accepted fragments, want 4", len(units))
	}
}

// TestAChannelThatStatesNoGridChecksNoFragmentBoundary: the check is the
// inherited timeline's, so a channel anchored on arrival — every other channel
// on this node — is unchanged by this task. Its anchor is snapped from an
// arrival instant and an off-grid boundary costs it nothing.
func TestAChannelThatStatesNoGridChecksNoFragmentBoundary(t *testing.T) {
	track := testVideoTrack(t, 0)

	var units []api.MediaUnit
	offGrid := decodeTestFragment(t,
		testFragment(t, 1, uint64(2*testGridTicks+3600), testVideoSamples(2, 3600), 48))
	if _, err := track.units(offGrid, time.Now(), &units); err != nil {
		t.Fatalf("a channel that stated no grid refused an off-grid boundary: %v", err)
	}
	if len(units) != 2 {
		t.Fatalf("got %d units, want 2", len(units))
	}
}

// TestTheDoorAcceptsExactlyTheBoundariesTheAnchorCanPlace is the property that
// keeps the two halves from disagreeing: both divisions are
// timing.InheritedSegment, so a fragment this door takes is one
// timing.InheritTimeline can anchor, and a fragment it refuses is one the anchor
// would have refused a stage later — where the answer would have been to fail
// the channel rather than to drop a fragment.
func TestTheDoorAcceptsExactlyTheBoundariesTheAnchorCanPlace(t *testing.T) {
	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("the channel's grid: %v", err)
	}

	// **The offsets are measured from a wall-clock base rather than from zero**,
	// and that is this test's property being kept rather than weakened. Since
	// #173 the door also refuses a *first* fragment whose timeline is nowhere
	// near this node's clock — a question `InheritedSegment` cannot answer,
	// because a zero-based timeline is perfectly on the grid — so a table of
	// zero-based tfdts would make the door refuse everything and the comparison
	// below meaningless. The base is a whole number of positions, so every
	// `tfdt % d` in the table is exactly what it was: the boundaries this test
	// is about are unchanged, and only the epoch they are counted from is.
	now := time.Now()
	base := wallclockTfdt(now, testGridTicks)

	for _, offset := range []int64{0, 3600, testGridTicks, testGridTicks + 1,
		7 * testGridTicks, 7*testGridTicks - 3600} {

		tfdt := int64(base) + offset
		track := testVideoTrack(t, testGridTicks)
		var units []api.MediaUnit
		fragment := decodeTestFragment(t,
			testFragment(t, 1, uint64(tfdt), testVideoSamples(1, 3600), 48))
		_, doorErr := track.units(fragment, now, &units)

		_, anchorErr := timing.InheritTimeline(grid, api.MediaUnit{
			TrackID: "v1080", DTS: tfdt, RandomAccess: true,
		}, deliveredTimescale)

		if (doorErr == nil) != (anchorErr == nil) {
			t.Errorf("tfdt %d (offset %d): the door says %v and the anchor says %v; the two "+
				"must agree about which boundaries are placeable", tfdt, offset, doorErr, anchorErr)
		}
	}
}

// TestAFragmentWhoseFirstSampleIsNotASyncSampleIsRefusedOnAVideoTrack is the
// refusal that pays for what skipping observeGOP disables. On an inherited
// timeline the stage measures no IDR cadence, so PKG-6's checkGOP and
// checkSegmentStart both return early on GridUnit.GOP == 0 and nothing
// downstream checks that a segment starts on a random-access point. This is
// where that is checked instead — at the door, on the fragment, by name.
func TestAFragmentWhoseFirstSampleIsNotASyncSampleIsRefusedOnAVideoTrack(t *testing.T) {
	track := testVideoTrack(t, testGridTicks)

	samples := testVideoSamples(3, 3600)
	samples[0].Flags = nonSyncSample

	var units []api.MediaUnit
	_, err := track.units(
		decodeTestFragment(t, testFragment(t, 1, uint64(testGridTicks), samples, 48)),
		arrivalFor(testGridTicks, deliveredTimescale), &units)

	var refused *errIngestRefused
	if !errors.As(err, &refused) {
		t.Fatalf("a fragment opening on a non-sync sample gave %v, want a named refusal", err)
	}
	if refused.reason != RefusedNotSyncStart {
		t.Errorf("it was refused as %q, want %q", refused.reason, RefusedNotSyncStart)
	}
	if len(units) != 0 {
		t.Errorf("it produced %d units; a fragment no segment can start on is dropped whole", len(units))
	}
}

// TestAnAudioFragmentIsNeverHeldToTheGrid is the arithmetic, pinned: a 2 s
// boundary is 96000 ticks of 48 kHz and an AAC frame is 1024 samples, so a
// boundary falls 93.75 frames in and **every** audio fragment an encoder
// produces sits between two positions. Holding audio to the grid would refuse
// the whole track from its second fragment on — which is what a first version
// of this check did, and what the fixture's own loop offset would have shown in
// the lane as an audio track going missing after four seconds.
//
// TIME-4 is the same fact from the packaging side: an audio segment starts at
// the first frame at or past the boundary, not on it.
func TestAnAudioFragmentIsNeverHeldToTheGrid(t *testing.T) {
	track := &cmafTrack{id: "a-main", grid: testGridTicks}
	if _, _, err := track.header(testAACInit(t, 48000)); err != nil {
		t.Fatalf("opening a test audio track: %v", err)
	}

	// The committed fixture's own shape: two fragments of ~2 s of 1024-sample
	// frames, so the second loop's boundary is 188 frames past zero.
	const frames = 188
	if frames*1024*90000%(48000*testGridTicks) == 0 {
		t.Fatalf("%d AAC frames land exactly on a %d-tick boundary; pick a shape that does not",
			frames, testGridTicks)
	}

	var units []api.MediaUnit
	if _, err := track.units(
		decodeTestFragment(t, testFragment(t, 1, frames*1024, testVideoSamples(2, 1024), 48)),
		arrivalFor(int64(frames*1024), 48000), &units,
	); err != nil {
		t.Fatalf("an audio fragment between two grid positions was refused: %v", err)
	}
	if len(units) != 2 {
		t.Fatalf("got %d units, want 2", len(units))
	}
}

// TestAnAudioFragmentIsNotHeldToTheSyncStartRule: an audio track has no IDRs
// and opens no segment, so the rule is a video rule. An encoder that leaves the
// flag unset on an AAC frame is not a broken encoder.
func TestAnAudioFragmentIsNotHeldToTheSyncStartRule(t *testing.T) {
	track := &cmafTrack{id: "a-main", grid: testGridTicks}
	if _, _, err := track.header(testAACInit(t, 48000)); err != nil {
		t.Fatalf("opening a test audio track: %v", err)
	}

	samples := testVideoSamples(2, 1024)
	samples[0].Flags = nonSyncSample

	var units []api.MediaUnit
	// 48 kHz: position 2 is 2 × 96000 audio ticks.
	if _, err := track.units(
		decodeTestFragment(t, testFragment(t, 1, 2*96000, samples, 48)),
		arrivalFor(2*96000, 48000), &units,
	); err != nil {
		t.Fatalf("an audio fragment whose first frame is marked non-sync: %v", err)
	}
	if len(units) != 2 {
		t.Fatalf("got %d units, want 2", len(units))
	}
}

// TestTheChannelsGridReachesADoorInTheTimescaleItDeliversIn: d is restated
// through the grid the stage actually builds — timing.TrackSegmentDuration, the
// function the anchor and PKG-6's check already share — rather than measured a
// second time off the operator's duration.
func TestTheChannelsGridReachesADoorInTheTimescaleItDeliversIn(t *testing.T) {
	options := CompositeOptions{SegmentDuration: 2 * time.Second, Timescale: timing.VideoTimescale}

	ticks, err := options.gridTicks(deliveredTimescale)
	if err != nil {
		t.Fatalf("d in the delivered timescale: %v", err)
	}
	if ticks != 180000 {
		t.Errorf("a 2 s grid is %d ticks of 90 kHz, want 180000", ticks)
	}

	// A channel that stated no grid: the zero is "nothing to check" and not an
	// error, which is what keeps every arrival-time channel on this path.
	if ticks, err := (CompositeOptions{}).gridTicks(deliveredTimescale); err != nil || ticks != 0 {
		t.Errorf("a channel with no grid gave (%d, %v), want (0, nil)", ticks, err)
	}
}

// inheritedSession is one bound video track on an inherited-timeline channel
// with a 2 s grid, driven the way a POST drives it: through deliver, which is
// where the grid reaches the track.
func inheritedSession() *cmafSession {
	return videoSession(CompositeOptions{SegmentDuration: 2 * time.Second, Timescale: timing.VideoTimescale})
}

// videoSession is one bound video track, v1080, on a channel with options.
func videoSession(options CompositeOptions) *cmafSession {
	return &cmafSession{
		branch: &branch{
			options: options,
			log:     slog.New(slog.DiscardHandler),
			said:    map[string]bool{},
		},
		tracks: map[api.TrackID]*cmafTrack{"v1080": {id: "v1080"}},
		units:  make(chan api.MediaUnit, ingestUnitBuffer),
		closed: make(chan struct{}),
	}
}

// deliverBody reads a body through the door's own box loop and delivers each
// item, returning the first refusal's reason and how many items were taken.
func deliverBody(t *testing.T, session *cmafSession, body []byte, arrival time.Time) (int, string) {
	t.Helper()
	items, err := collect(body, defaultFragmentBudget)
	if err != nil {
		t.Fatalf("reading the test stream: %v", err)
	}
	accepted, reason := 0, ""
	for _, item := range items {
		err := session.deliver("v1080", item, arrival)
		var refused *errIngestRefused
		switch {
		case err == nil:
			accepted++
		case errors.As(err, &refused):
			if reason == "" {
				reason = refused.reason
			}
		default:
			t.Fatalf("delivering the test stream: %v", err)
		}
	}
	return accepted, reason
}

// TestTheDoorsGridIsInTheTicksItChecksAtEveryEncoderTimescale is #551. Every
// inherited-timeline rule reads the grid against a tfdt already converted into
// the delivered 90 kHz, so the grid must be in 90 kHz whatever the encoder's
// mdhd timescale. It was computed in the mdhd timescale: at 12800 (ffmpeg's mp4
// muxer at 25 fps) and 240000 on-grid fragments were refused off-grid, and at
// 1000 — which divides 90000 — a fragment half a segment off the grid was
// taken, as was a first fragment past the wall-clock bound.
func TestTheDoorsGridIsInTheTicksItChecksAtEveryEncoderTimescale(t *testing.T) {
	arrival := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	for _, timescale := range []int64{90000, 12800, 240000, 1000} {
		t.Run(fmt.Sprint(timescale), func(t *testing.T) {
			d := 2 * timescale // the 2 s grid in the encoder's own ticks
			first := arrival.Unix() / 2 * d

			// Eight on-grid fragments: tfdt = N·d in the encoder's timescale.
			session := inheritedSession()
			body := encodeInit(t, testAVCInit(t, uint32(timescale)))
			for n := range int64(8) {
				body = append(body, testFragment(t, uint32(n+1), uint64(first+n*d),
					testVideoSamples(2, uint32(timescale)), 48)...)
			}
			if accepted, reason := deliverBody(t, session, body, arrival); accepted != 9 {
				t.Fatalf("a header and eight on-grid fragments: %d taken, first refusal %q; want all 9",
					accepted, reason)
			}
			if got := session.tracks["v1080"].grid; got != 2*deliveredTimescale {
				t.Errorf("the track's grid is %d ticks, want %d: 2 s in the delivered timescale",
					got, 2*deliveredTimescale)
			}

			// And one half a segment off the grid is refused.
			off := testFragment(t, 9, uint64(first+8*d+d/2), testVideoSamples(2, uint32(timescale)), 48)
			if _, reason := deliverBody(t, session, off, arrival); reason != RefusedOffGrid {
				t.Errorf("a fragment half a segment off the grid gave %q, want %q", reason, RefusedOffGrid)
			}

			// The wall-clock bound is maxWallclockPositions positions of d: a
			// first fragment just inside it is taken and one just past it is not.
			for _, row := range []struct {
				positions int64
				want      string
			}{
				{maxWallclockPositions - 1, ""},
				{maxWallclockPositions + 1, RefusedTfdtNotWallclock},
			} {
				session := inheritedSession()
				body := encodeInit(t, testAVCInit(t, uint32(timescale)))
				body = append(body, testFragment(t, 1, uint64(first-row.positions*d),
					testVideoSamples(2, uint32(timescale)), 48)...)
				if _, reason := deliverBody(t, session, body, arrival); reason != row.want {
					t.Errorf("a first fragment %d positions behind the clock gave %q, want %q",
						row.positions, reason, row.want)
				}
			}
		})
	}
}

// TestAnInputWhoseTimescaleCannotExpressTheGridIsRefusedBeforeItBinds: the
// remainder is refused at construction rather than per fragment, because a d
// that is not a whole number of a door's ticks is a channel that can never
// check a boundary — and the operator hears it once, at the start, with both
// numbers.
func TestAnInputWhoseTimescaleCannotExpressTheGridIsRefusedBeforeItBinds(t *testing.T) {
	// 2.002 s against a 44.1 kHz door: 88288.2 ticks.
	options := CompositeOptions{
		Clock:           timing.NewScriptedClock(time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)),
		Heartbeat:       time.Second,
		SegmentDuration: 2002 * time.Millisecond,
		Timescale:       timing.VideoTimescale,
		Inputs: []InputSpec{{
			Name:      "contribution",
			Address:   Address{Transport: TransportCMAFIngest, Path: "/live/ladder"},
			Tracks:    []demux.TrackBinding{{ID: "v1080", Kind: demux.KindVideo}},
			Timescale: 44100,
		}},
	}
	err := options.validate()
	if err == nil {
		t.Fatal("an input whose timescale cannot express d was accepted")
	}
	for _, number := range []string{"480480", "44100"} {
		if !strings.Contains(err.Error(), number) {
			t.Errorf("the refusal %q does not name %s", err, number)
		}
	}
}

// decodeTestFragment reads one encoded moof+mdat pair back into the fragment
// shape the receiver hands to a track, through the receiver's own box loop, so
// these tests exercise the path a POST takes.
func decodeTestFragment(t *testing.T, body []byte) *mp4.Fragment {
	t.Helper()
	items, err := collect(body, defaultFragmentBudget)
	if err != nil {
		t.Fatalf("decoding a test fragment: %v", err)
	}
	if len(items) != 1 || items[0].Fragment == nil {
		t.Fatalf("a test fragment decoded to %d items", len(items))
	}
	return items[0].Fragment
}

// TestAWallClockDerivedTfdtIsAcceptedAndConvertsExactly is the shape a
// conforming encoder for the inherited anchor produces, and the shape both of
// this door's original bounds refused.
//
// The position on that anchor is tfdt / d against a grid whose origin is the
// Unix epoch (ADR-0002's availabilityStart), so the only tfdt that puts a
// channel at the live edge is one counted from the same origin — ~1.6e14 ticks
// at 90 kHz today, which is past the 2^44 this receiver used to accept and past
// what the one-line rescale could multiply. What a tfdt near *zero* does instead
// is put the channel's live edge in 1970: measured, on the two-node lane's first
// run, as `packager: the deadline backstop did not catch up ... in 100000
// checks` and a restart every eight seconds.
func TestAWallClockDerivedTfdtIsAcceptedAndConvertsExactly(t *testing.T) {
	// 2026-09-16T12:00:00Z, on the grid: 894823200 positions of 2 s.
	const seconds = 1789646400
	const videoTfdt = seconds * 90000
	const audioTfdt = seconds * 48000

	if videoTfdt <= int64(1)<<44 {
		t.Fatalf("%d is inside the old 2^44 bound; this test is not the case it claims", videoTfdt)
	}

	video := testVideoTrack(t, testGridTicks)
	var units []api.MediaUnit
	if _, err := video.units(
		decodeTestFragment(t, testFragment(t, 1, videoTfdt, testVideoSamples(2, 3600), 48)),
		arrivalFor(videoTfdt, deliveredTimescale), &units,
	); err != nil {
		t.Fatalf("a wall-clock-derived video tfdt was refused: %v", err)
	}
	if len(units) == 0 || units[0].DTS != videoTfdt {
		t.Fatalf("the first unit carries DTS %d, want the tfdt %d verbatim", units[0].DTS, videoTfdt)
	}

	// And the audio track, where the conversion is the one that used to
	// overflow: 48 kHz into 90 kHz on an absolute epoch-scale value.
	audio := &cmafTrack{id: "a-main", grid: testGridTicks}
	if _, _, err := audio.header(testAACInit(t, 48000)); err != nil {
		t.Fatalf("opening a test audio track: %v", err)
	}
	units = nil
	if _, err := audio.units(
		decodeTestFragment(t, testFragment(t, 1, audioTfdt, testVideoSamples(2, 1024), 48)),
		arrivalFor(audioTfdt, 48000), &units,
	); err != nil {
		t.Fatalf("a wall-clock-derived audio tfdt was refused: %v", err)
	}
	if want := int64(videoTfdt); units[0].DTS != want {
		t.Errorf("the audio unit converted to %d, want %d — the same instant in the delivered "+
			"timescale", units[0].DTS, want)
	}
	if audio.inexact {
		t.Error("the conversion left a residue on a value that divides exactly")
	}
}

// TestAPositiveIDROffsetWithNoEditListIsNamedOnceOnTheInheritedAnchor is the
// operator's half of #317's normalisation. On this anchor the packager lands
// every IDR at its grid start by writing a position's offsets less its IDR's,
// which is what an encoder whose elst displaces its video by that offset meant.
// One with no elst meant its first picture later against its audio, and is
// shown earlier by the offset: the door says so once, with the offset in ms,
// and says nothing for an encoder with an elst, an IDR with no offset, or a
// channel that does not normalise.
func TestAPositiveIDROffsetWithNoEditListIsNamedOnceOnTheInheritedAnchor(t *testing.T) {
	const warning = "its CMAF header carries no edit list"
	for _, row := range []struct {
		name      string
		elst      int64 // the header's elst media_time; 0 is no edts at all
		idrOffset uint32
		inherited bool
		warns     bool
	}{
		{"no edit list and a positive IDR offset", 0, 7200, true, true},
		{"an edit list that displaces the offset", 7200, 7200, true, false},
		{"no edit list and no IDR offset", 0, 0, true, false},
		{"an arrival-anchored channel, which normalises nothing", 0, 7200, false, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			var logged bytes.Buffer
			options := CompositeOptions{}
			if row.inherited {
				options.SegmentDuration, options.Timescale = 2*time.Second, timing.VideoTimescale
			}
			session := &cmafSession{
				branch: &branch{
					options: options,
					log:     slog.New(slog.NewTextHandler(&logged, nil)),
					said:    map[string]bool{},
				},
				tracks: map[api.TrackID]*cmafTrack{"v1080": {id: "v1080"}},
				units:  make(chan api.MediaUnit, ingestUnitBuffer),
				closed: make(chan struct{}),
			}

			init := testAVCInit(t, 90000)
			if row.elst != 0 {
				edts := &mp4.EdtsBox{}
				edts.AddChild(&mp4.ElstBox{Entries: []mp4.ElstEntry{{MediaTime: row.elst, MediaRateInteger: 1}}})
				init.Moov.Traks[0].AddChild(edts)
			}
			body := encodeInit(t, init)
			arrival := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
			base := wallclockTfdt(arrival, testGridTicks)
			for position := range uint64(3) {
				samples := testVideoSamples(2, 3600)
				samples[0].CompositionTimeOffset = int32(row.idrOffset)
				body = append(body, testFragment(t, uint32(position+1), base+position*uint64(testGridTicks), samples, 48)...)
			}
			items, err := collect(body, defaultFragmentBudget)
			if err != nil {
				t.Fatalf("reading the test stream: %v", err)
			}
			for _, item := range items {
				if err := session.deliver("v1080", item, arrival); err != nil {
					t.Fatalf("delivering the test stream: %v", err)
				}
			}

			lines := strings.Count(logged.String(), warning)
			if want := map[bool]int{true: 1, false: 0}[row.warns]; lines != want {
				t.Fatalf("the door warned %d times over a header and three fragments, want %d; logged:\n%s",
					lines, want, logged.String())
			}
			if row.warns && !strings.Contains(logged.String(), "offsetMs=80") {
				t.Errorf("the warning does not name the offset as 80 ms: %s", logged.String())
			}
		})
	}
}

// TestAFeedFurtherBehindThanTheDeadlineGraceIsNamedOnceOnTheInheritedAnchor is
// #346. On this anchor a position is tfdt / d, so an encoder's delivery delay is
// not absorbed by the anchor, and one that delivers more than the packager's
// deadline grace (2·d) behind the wall clock loses every audio position to the
// backstop. Behaviour is unchanged by decision; the door names it once per
// input, with the lag and the bound, and says nothing for a feed at the bound or
// for a channel on the arrival anchor, which absorbs the same delay.
func TestAFeedFurtherBehindThanTheDeadlineGraceIsNamedOnceOnTheInheritedAnchor(t *testing.T) {
	const warning = "further behind the wall clock than this channel's anchor allows"
	for _, row := range []struct {
		name      string
		lag       time.Duration
		inherited bool
		warns     bool
	}{
		{"three segments behind", 6 * time.Second, true, true},
		{"exactly at the grace", 4 * time.Second, true, false},
		{"an arrival-anchored channel three segments behind", 6 * time.Second, false, false},
	} {
		t.Run(row.name, func(t *testing.T) {
			var logged bytes.Buffer
			options := CompositeOptions{}
			if row.inherited {
				options.SegmentDuration, options.Timescale = 2*time.Second, timing.VideoTimescale
			}
			session := &cmafSession{
				branch: &branch{
					options: options,
					log:     slog.New(slog.NewTextHandler(&logged, nil)),
					said:    map[string]bool{},
				},
				tracks: map[api.TrackID]*cmafTrack{"v1080": {id: "v1080"}},
				units:  make(chan api.MediaUnit, ingestUnitBuffer),
				closed: make(chan struct{}),
			}

			start := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
			base := wallclockTfdt(start, testGridTicks)
			body := encodeInit(t, testAVCInit(t, 90000))
			for position := range uint64(3) {
				body = append(body, testFragment(t, uint32(position+1),
					base+position*uint64(testGridTicks), testVideoSamples(2, 3600), 48)...)
			}
			items, err := collect(body, defaultFragmentBudget)
			if err != nil {
				t.Fatalf("reading the test stream: %v", err)
			}
			// Each fragment arrives row.lag after the instant its tfdt names,
			// so the lag is the same on every one and only the first may say it.
			tfdt := int64(base)
			for _, item := range items {
				arrival := arrivalFor(tfdt, deliveredTimescale).Add(row.lag)
				if err := session.deliver("v1080", item, arrival); err != nil {
					t.Fatalf("delivering the test stream: %v", err)
				}
				if item.Fragment != nil {
					tfdt += testGridTicks
				}
			}

			lines := strings.Count(logged.String(), warning)
			if want := map[bool]int{true: 1, false: 0}[row.warns]; lines != want {
				t.Fatalf("the door warned %d times over a header and three fragments, want %d; logged:\n%s",
					lines, want, logged.String())
			}
			if row.warns && !strings.Contains(logged.String(), "lagMs=6000 boundMs=4000") {
				t.Errorf("the warning does not name a 6000 ms lag against a 4000 ms bound: %s", logged.String())
			}
		})
	}
}
