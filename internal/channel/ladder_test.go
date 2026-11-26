package channel

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The ladder tests. Everything here is a fact a one-track channel could not have:
// that four independently fragmented tracks agree about what a segment number
// means, that a channel refuses to start when a declared input never arrives, and
// that losing one rendition mid-stream is a state rather than a failure.
//
// internal/dash's ladder_test.go (same basename) asks the same cross-rendition
// question one layer up: not that the trunk's stored segments agree, but that
// the manifest built from them advertises the agreement to a player.

// TestTheSameSegmentNumberIsTheSameInstantOnEveryRendition is PKG-6 through the
// whole trunk rather than as arithmetic. The renditions carry the same timestamps —
// one encoder, one source, aligned IDRs — but nothing in the write chain
// synchronizes them: four fragmenters open and close segments independently, and
// each one converts grid time in its own timescale. The invariant a player relies
// on when it switches renditions is that the number it asks the new one for names
// the instant the old one stopped at.
func TestTheSameSegmentNumberIsTheSameInstantOnEveryRendition(t *testing.T) {
	baseline := goroutineBaseline(t)

	run := runLadder(t, ladderFixture(readFixture(t)), ladderTracks())

	produced := map[api.TrackID][]int64{}
	for _, track := range []api.TrackID{"v1080", "v540", "v720", "a-main"} {
		produced[track] = storedSegments(t, run.segments, track)
		if len(produced[track]) == 0 {
			t.Fatalf("track %s produced no segments", track)
		}
	}

	// Every rendition covers the same span. Audio is allowed to differ at the
	// edges: its segment N starts at the first audio frame at or after the video
	// boundary (TIME-4), so the last one can be short of a boundary the video
	// tracks already crossed.
	for _, track := range []api.TrackID{"v540", "v720"} {
		if !equalInt64s(produced["v1080"], produced[track]) {
			t.Errorf("v1080 produced %v and %s produced %v; a player switching between them "+
				"would ask for a number the other rendition does not have",
				produced["v1080"], track, produced[track])
		}
	}

	// And the stored boxes say the numbers mean one instant. This reads the mdhd,
	// tfdt, and opening composition offset that a player reads rather than proving
	// the same arithmetic a second time. Video must land exactly on the shared
	// boundary. Audio starts at the first AAC frame at or after it (TIME-4).
	grid := run.grid(t)
	initVersions := map[api.TrackID]int{}
	for _, ref := range run.inits(t) {
		initVersions[ref.Track] = ref.Version
	}
	audioSegments := make(map[int64]bool, len(produced["a-main"]))
	for _, seg := range produced["a-main"] {
		audioSegments[seg] = true
	}
	for _, seg := range produced["v1080"] {
		want := durationAtTimescale(grid.PresentationStart(seg), grid.Config().Timescale)
		for _, track := range []api.TrackID{"v1080", "v720", "v540"} {
			got := storedSegmentOpening(t, run, track, initVersions[track], seg)
			if got != want {
				t.Errorf("segment %d starts at %v on %s and at %v on the grid", seg, got, track, want)
			}
		}
		if audioSegments[seg] {
			audioAt := storedSegmentOpening(t, run, "a-main", initVersions["a-main"], seg)
			delta := audioAt - want
			frame := 1024 * time.Second / time.Duration(timing.AudioTimescale)
			if delta < 0 || delta >= frame {
				t.Errorf("segment %d audio opens %v after video, want [0, %v)", seg, delta, frame)
			}
		}
	}

	assertNoGoroutineGrowth(t, baseline)
}

func storedSegmentOpening(
	t *testing.T, run trunkRun, track api.TrackID, initVersion int, seg int64,
) time.Duration {
	t.Helper()

	ref := api.TrackRef{Channel: "ch-a", ConfigID: run.sink.ConfigID(), Track: track}
	initBytes, err := run.segments.ReadInit(ref, initVersion)
	if err != nil {
		t.Fatalf("reading %s init %d: %v", track, initVersion, err)
	}
	initFile, err := mp4.DecodeFile(bytes.NewReader(initBytes))
	if err != nil {
		t.Fatalf("parsing %s init %d: %v", track, initVersion, err)
	}
	if initFile.Init == nil || len(initFile.Init.Moov.Traks) != 1 {
		t.Fatalf("parsing %s init %d: want one track", track, initVersion)
	}
	timescale := int64(initFile.Init.Moov.Traks[0].Mdia.Mdhd.Timescale)

	reader, size, err := run.segments.Read(ref, seg)
	if err != nil {
		t.Fatalf("reading %s segment %d: %v", track, seg, err)
	}
	body := make([]byte, size)
	if _, err := reader.ReadAt(body, 0); err != nil && !errors.Is(err, io.EOF) {
		t.Fatalf("reading %s segment %d: %v", track, seg, err)
	}
	media, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("parsing %s segment %d: %v", track, seg, err)
	}
	if len(media.Segments) != 1 || len(media.Segments[0].Fragments) == 0 {
		t.Fatalf("parsing %s segment %d: want one segment with fragments", track, seg)
	}
	opening := media.Segments[0].Fragments[0].Moof.Traf
	ticks := int64(opening.Tfdt.BaseMediaDecodeTime())
	if len(opening.Trun.Samples) == 0 {
		t.Fatalf("%s segment %d has no opening sample", track, seg)
	}
	ticks += int64(opening.Trun.Samples[0].CompositionTimeOffset)
	return durationAtTimescale(ticks, timescale)
}

func durationAtTimescale(ticks, timescale int64) time.Duration {
	seconds, remainder := ticks/timescale, ticks%timescale
	return time.Duration(seconds)*time.Second +
		time.Duration(remainder)*time.Second/time.Duration(timescale)
}

// TestEachRenditionCarriesTheBandwidthItWasDeclaredWith: @bandwidth is what a
// player switches on, so a value attached to the wrong rendition is worse than a
// wrong value — a client asked to choose the lowest bitrate fetches the highest.
// Nothing in the stream states it, so the declaration is the only path.
func TestEachRenditionCarriesTheBandwidthItWasDeclaredWith(t *testing.T) {
	t.Parallel()
	run := runLadder(t, ladderFixture(readFixture(t)), ladderTracks())

	declared := map[api.TrackID]int{}
	for _, track := range ladderTracks() {
		declared[track.id] = track.bandwidth
	}

	announced := 0
	for _, ref := range run.inits(t) {
		if parent, kind := iframe.ParentOf(ref.Track); kind == iframe.KindIFrame {
			// PKG-12's I-frame track is announced beside its parent and declared
			// by nobody, so the operator's number is not its number: it carries
			// one frame where the rendition carries a position, and internal/hls
			// states a nominal for it until a segment has been weighed. Zero is
			// how an InitRef spells "undeclared", and stating the parent's figure
			// here would be a variant claiming twenty times the bitrate it
			// delivers.
			if _, known := declared[parent]; !known {
				t.Errorf("the Configuration announces an I-frame track for %s, which is not declared",
					parent)
			}
			if ref.Bandwidth != 0 {
				t.Errorf("%s is announced at %d bit/s, want no declaration at all",
					ref.Track, ref.Bandwidth)
			}
			continue
		}
		want, known := declared[ref.Track]
		if !known {
			t.Errorf("the Configuration announces an init for undeclared track %s", ref.Track)
			continue
		}
		if ref.Bandwidth != want {
			t.Errorf("%s is announced at %d bit/s, want the declared %d", ref.Track, ref.Bandwidth, want)
		}
		announced++
	}
	if announced != len(declared) {
		t.Errorf("the Configuration announces %d declared inits, want one per declared track (%d)",
			announced, len(declared))
	}
}

// TestBothProtocolsStateTheSameBitrateForEveryRendition is the end of the
// bitrate's journey: examples/abr-ladder.cue declares a number, internal/config
// parses it, internal/channel folds it into the InitRef it announces, the writer
// weighs every segment it completes and publishes the result, and two renderers
// state the larger of the two. Each hop is covered on its own; this is the only
// test that runs a real capture through the whole of it.
//
// It has to be both protocols, and the reason is a conformance one. DASH-IF
// checks @bandwidth and Apple's mediastreamvalidator checks BANDWIDTH against
// real segment sizes, so a ladder whose two manifests disagreed would fail one
// gate and pass the other with nothing in either report naming the cause — while
// a player switching renditions would choose differently depending on which
// protocol it spoke.
//
// The HLS figure is the video track's plus the audio group's, and that is not a
// disagreement: a DASH Representation is one track, and an HLS variant is
// everything a client plays for it. Stating the video bitrate alone would
// under-declare the variant, which is the direction that stalls a player.
//
// The declaration is asserted as a floor rather than as the value, because the
// value is now partly a measurement — which is the defect mediastreamvalidator
// found, arriving here as a fixture whose v540 leg weighs slightly more than the
// 1200000 it declares. That one rendition is why the last assertion exists: a
// wiring that dropped the measurement anywhere between the segment writer and
// the renderer would still satisfy everything above it.
func TestBothProtocolsStateTheSameBitrateForEveryRendition(t *testing.T) {
	t.Parallel()
	run := runLadder(t, ladderFixture(readFixture(t)), ladderTracks())

	declared := map[api.TrackID]int{}
	for _, track := range ladderTracks() {
		declared[track.id] = track.bandwidth
	}

	origin, err := output.NewOrigin(output.OriginOptions{
		Store:    run.segments,
		Timeline: run.events,
		Clock:    timing.NewScriptedClock(sinkEpoch),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	nowMS := decimal(sinkEpoch.Add(6 * time.Second).UnixMilli())

	mpd := string(fetch(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+nowMS))
	if got, want := strings.Count(mpd, "<Representation "), 4; got != want {
		t.Errorf("the MPD carries %d Representations, want one per declared track (%d):\n%s",
			got, want, mpd)
	}

	// What the MPD states, read back rather than restated, so the HLS assertions
	// below are a relation between the two documents instead of a second literal.
	stated := map[api.TrackID]int{}
	for track := range declared {
		stated[track] = attributeAfter(t, mpd, `id="`+string(track)+`" bandwidth="`)
		if stated[track] < declared[track] {
			t.Errorf("%s states %d, below the %d it declares — the declaration is the floor",
				track, stated[track], declared[track])
		}
	}

	ladder := string(fetch(t, origin, "/channels/ch-a/hls/index.m3u8?nowMS="+nowMS))
	if got, want := strings.Count(ladder, "#EXT-X-STREAM-INF:"), 3; got != want {
		t.Errorf("the multivariant playlist has %d variants, want one per video rendition (%d):\n%s",
			got, want, ladder)
	}
	for _, track := range []api.TrackID{"v1080", "v720", "v540"} {
		want := "BANDWIDTH=" + decimal(int64(stated[track]+stated["a-main"])) + ","
		if !strings.Contains(ladder, want) {
			t.Errorf("%s's variant does not state %s, which is the MPD's %d plus audio's %d:\n%s",
				track, want, stated[track], stated["a-main"], ladder)
		}
		if playlist := string(fetch(t, origin,
			"/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+nowMS)); !strings.Contains(
			playlist, "#EXT-X-MAP:URI=\"../1/"+string(track)+"/init-1.mp4\"") {
			t.Errorf("%s's media playlist does not map its own init:\n%s", track, playlist)
		}
	}

	// And the measurement really reached the wire. The capture's v540 leg is
	// declared at 1200000 and weighs more than that, so exactly one rendition
	// here states a figure above its declaration — which is the whole defect, at
	// the only place in the tree where real bytes produce it.
	raised := 0
	for track, bandwidth := range stated {
		if bandwidth > declared[track] {
			raised++
		}
	}
	if raised == 0 {
		t.Errorf("no rendition states more than it declared, so nothing measured the segments:\n%s", mpd)
	}
}

// attributeAfter reads the integer following a prefix, so one document's number
// can be asserted against another's instead of against a literal that would have
// to be kept equal by eye.
func attributeAfter(t *testing.T, body, prefix string) int {
	t.Helper()

	at := strings.Index(body, prefix)
	if at < 0 {
		t.Fatalf("no %q in\n%s", prefix, body)
	}
	value := 0
	for _, c := range body[at+len(prefix):] {
		if c < '0' || c > '9' {
			break
		}
		value = value*10 + int(c-'0')
	}
	if value == 0 {
		t.Fatalf("the value after %q is not a positive integer", prefix)
	}
	return value
}

// TestAMisalignedGOPFailsTheChannelNamingBothNumbers. The capture's encoder holds a
// 2 s cadence, so a channel configured for 3 s segments can never open a segment on
// a random-access point: the IDRs land on 0, 2, 4, 6 and the boundaries on 0, 3, 6.
// The grid does not bend to the GOP (TIME-1), so one of the two numbers has to move
// and both of them are in the reason.
func TestAMisalignedGOPFailsTheChannelNamingBothNumbers(t *testing.T) {
	t.Parallel()
	options := sinkOptions(store.NewMemory(store.Options{}), newTimeline(t), sinkEpoch)
	options.Tracks = ladderTracks()
	options.SegmentDuration = 3 * time.Second

	err := drainFixture(t, options, ladderFixture(readFixture(t)))
	if err == nil {
		t.Fatal("a 2s IDR cadence against a 3s segment ran; no segment it produces can start on an IDR")
	}
	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Errorf("Drain returned %v, want it to carry hub.ErrPermanentDefect so the supervisor "+
			"fails at once rather than spending the restart-storm budget", err)
	}
	for _, want := range []string{"GOP 2s", "segmentDuration 3s"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason %q does not name %q", err.Error(), want)
		}
	}
}

// TestOneRenditionWithItsOwnCadenceFailsTheChannel is the -g 48 leg from the
// manual verification, as a test.
//
// A ladder is three separate encodes, and nothing stops an operator from getting
// one leg's -g wrong. That leg alone cannot start its segments on a random-access
// point, so the channel cannot be packaged as configured — and it is the same
// permanent defect as a channel-wide mismatch, because the grid does not bend for
// one rendition either (TIME-1, PKG-6).
//
// The distinction from TestAMisalignedGOPFailsTheChannelNamingBothNumbers matters:
// there every rendition shares the cadence and the disagreement is with d, so any
// track's measurement is the channel's. Here two legs are correct and one is not,
// which is the case ladderFixture cannot express on its own — it copies one unit
// into three renditions with identical timestamps, so every rendition has the same
// cadence by construction.
//
// Fixture claim: renditions-disagree-on-cadence.
func TestOneRenditionWithItsOwnCadenceFailsTheChannel(t *testing.T) {
	t.Parallel()
	options := sinkOptions(store.NewMemory(store.Options{}), newTimeline(t), sinkEpoch)
	options.Tracks = ladderTracks()

	// 48 frames at 25 fps is 1.92 s against the default d = 2 s: an IDR lands on a
	// grid boundary once every 48 seconds and nowhere in between.
	units := withCadence(ladderFixture(readFixture(t)), "v540", 48)

	err := drainFixture(t, options, units)
	if err == nil {
		t.Fatal("a rendition whose IDR cadence is 1.92s ran against a 2s grid; " +
			"no segment it produces can start on a random-access point")
	}
	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Errorf("Drain returned %v, want it to carry hub.ErrPermanentDefect", err)
	}
	for _, want := range []string{"v540", "1.92s", "segmentDuration 2s"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason %q does not name %q", err.Error(), want)
		}
	}
}

// TestAMidRunCadenceThatNoLongerDividesDFailsTheChannel is the -g 48 leg again,
// arriving on a channel that is already running: v540's encoder restarts at -g 48
// one pass into the feed (#1168). It is refused exactly as at startup — the same
// permanent defect naming the same three things — because the decision was that a
// cadence the grid cannot use is the same defect whenever it is measured.
//
// Fixture claim: cadence-changes-mid-run.
func TestAMidRunCadenceThatNoLongerDividesDFailsTheChannel(t *testing.T) {
	t.Parallel()
	options := sinkOptions(store.NewMemory(store.Options{}), newTimeline(t), sinkEpoch)
	options.Tracks = ladderTracks()

	units := withCadenceChange(repeated(ladderFixture(readFixture(t)), 3), "v540", 150, 48)

	err := drainFixture(t, options, units)
	if err == nil {
		t.Fatal("v540's cadence changed mid-run to 1.92s against a 2s grid and the channel ran on")
	}
	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Errorf("Drain returned %v, want it to carry hub.ErrPermanentDefect", err)
	}
	for _, want := range []string{"v540", "1.92s", "segmentDuration 2s"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason %q does not name %q", err.Error(), want)
		}
	}
}

// TestAMidRunCadenceThatStillDividesDRuns is the other side of the one above: v540
// restarts at -g 25, a 1 s cadence whose IDRs still land on every 2 s boundary. A
// changed cadence is not the defect; one d cannot use is.
func TestAMidRunCadenceThatStillDividesDRuns(t *testing.T) {
	t.Parallel()
	options := sinkOptions(store.NewMemory(store.Options{}), newTimeline(t), sinkEpoch)
	options.Tracks = ladderTracks()

	units := withCadenceChange(repeated(ladderFixture(readFixture(t)), 3), "v540", 150, 25)

	if err := drainFixture(t, options, units); err != nil {
		t.Fatalf("v540's cadence changed mid-run from 2s to 1s, which still divides d = 2s; Drain: %v", err)
	}
}

// withCadenceChange keeps one track's capture cadence (every 50th unit) for its
// first at units and re-marks it to every nth from there, which is that rendition's
// encoder restarted mid-run with another -g. at is a multiple of 50, so the change
// starts on a grid boundary and the new cadence is the only thing that moved.
func withCadenceChange(units []fixtureUnit, track api.TrackID, at, every int) []fixtureUnit {
	out := make([]fixtureUnit, 0, len(units))
	seen := 0
	for _, unit := range units {
		if unit.track == track {
			if seen < at {
				unit.randomAccess = seen%50 == 0
			} else {
				unit.randomAccess = (seen-at)%every == 0
			}
			seen++
		}
		out = append(out, unit)
	}
	return out
}

// TestARenditionWhoseIDRsMissTheGridFailsTheChannel is the phase-offset case, and
// it is the one neither of the other two alignment checks can see.
//
// Three renditions, every one of them a clean 2 s cadence against d = 2 s, but one
// leg's random access points landing halfway between the grid's boundaries.
// GOPDividesSegment is satisfied per track — 2s divides 2s. SegmentInstantsAgree is
// satisfied — every timescale is exact. The segments are still numbered on the one
// shared grid, so EXT-X-MEDIA-SEQUENCE agrees across every variant and a manual
// check of the served manifests reports PKG-6 as met.
//
// What does not agree is where a sync sample falls. That rendition's segment N does
// not begin with one, so a player switching into it at a segment boundary cannot
// decode from there — which is the guarantee PKG-6 exists for, and which every MPD
// this renders asserts as startWithSAP="1". A manifest that says startWithSAP="1"
// over bytes that do not is worse than a slow switch: the client has no way to find
// out except by failing to decode.
//
// It is reachable rather than prevented by construction because the anchor is one
// per Interval, snapped from whichever GOP-start IDR came first (ADR-0002), and
// nothing then requires a second video track's IDRs to share that phase. The
// committed ladder feed does not expose it — one ffmpeg process over a shared
// source aligns the legs' IDRs by construction — so it takes two independent
// encoders, or one leg restarted, to produce.
func TestARenditionWhoseIDRsMissTheGridFailsTheChannel(t *testing.T) {
	t.Parallel()
	options := sinkOptions(store.NewMemory(store.Options{}), newTimeline(t), sinkEpoch)
	options.Tracks = ladderTracks()

	// A 25-frame cadence — one second at 25 fps, which divides d = 2 s exactly and
	// should therefore land on every second grid boundary — shifted by 12 frames so
	// that it lands on none of them. The cadence is chosen shorter than the 2 s the
	// other legs hold because a cadence is locked on two agreeing intervals, and
	// three IDRs two seconds apart is most of a six-second capture: the fixture has
	// to have segments left to open once the lock exists.
	// Three passes of the capture, because the phase verdict is now a run of
	// sapMissesForDefect consecutive segments and the capture is three segments
	// long — of which the first is the join and the second is where the cadence
	// locks. A misconfigured encoder misses every boundary, so the run costs it
	// three more segments and no waiting beyond them.
	units := withCadencePhase(repeated(ladderFixture(readFixture(t)), 3), "v540", 25, 12)

	err := drainFixture(t, options, units)
	if err == nil {
		t.Fatal("a rendition whose IDRs land mid-segment ran; every segment it produces " +
			"begins on a non-sync sample while the MPD asserts startWithSAP=\"1\"")
	}
	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Errorf("Drain returned %v, want hub.ErrPermanentDefect", err)
	}
	if !strings.Contains(err.Error(), "v540") {
		t.Errorf("the reason %q does not name the rendition whose IDRs miss the grid", err.Error())
	}
}

// TestStrictRejectsTheChannelNamingTheTrackWhoseInputNeverArrived. At start the
// likeliest cause of a silent input is a wrong port or a group with no route, and a
// channel that went on air with a thinner ladder would serve a manifest missing a
// rendition nobody knows about. The reason has to carry the address, because that is
// the field that was mistyped.
func TestStrictRejectsTheChannelNamingTheTrackWhoseInputNeverArrived(t *testing.T) {
	t.Parallel()
	options := sinkOptions(store.NewMemory(store.Options{}), newTimeline(t), sinkEpoch)
	options.Tracks = ladderTracks()
	options.Tracks[2].input = "lo"
	options.Tracks[2].address = "udp://239.0.0.7:5002"
	options.StartPolicy = "strict"
	// Two segments of media rather than the derived five, so the decision lands
	// inside the six seconds the capture covers.
	options.StartGrace = 4 * time.Second

	units := withoutTrack(ladderFixture(readFixture(t)), "v540")
	err := drainFixture(t, options, units)
	if err == nil {
		t.Fatal("a channel with a declared track that never arrived went on air under strict")
	}
	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Errorf("Drain returned %v, want hub.ErrPermanentDefect", err)
	}
	for _, want := range []string{"track v540", "input lo", "udp://239.0.0.7:5002", "4s"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason %q does not name %q", err.Error(), want)
		}
	}
}

// TestDegradedGoesOnAirWithoutTheTrackAndSaysSo is the other half of the policy,
// and the reason it is a policy at all: an operator who knows one leg of the ladder
// is down would rather serve three renditions than none. What must not happen is
// that it looks healthy — so the Configuration's track set is what the stream
// described, the missing track is flagged, and the state is DEGRADED in the metric
// and in the log from the first row.
func TestDegradedGoesOnAirWithoutTheTrackAndSaysSo(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newTimeline(t)
	tracker := &recordingStates{}

	options := sinkOptions(segments, events, sinkEpoch)
	options.Tracks = ladderTracks()
	options.StartPolicy = "degraded"
	options.StartGrace = 4 * time.Second
	options.Report = tracker

	if err := drainFixture(t, options, withoutTrack(ladderFixture(readFixture(t)), "v540")); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	lock, err := api.TimingLockAt(channelEvents(t, events), sinkEpoch.Add(time.Hour))
	if err != nil {
		t.Fatalf("projecting the channel's timeline: %v", err)
	}
	for _, track := range lock.Tracks {
		if track == "v540" {
			t.Error("the Configuration's track set includes a track the stream never described")
		}
	}
	if got, want := len(lock.Tracks), 3; got != want {
		t.Errorf("the Configuration carries %d tracks, want %d", got, want)
	}

	// The state reaches the log as well as the metric, and it is the *first* row
	// rather than a transition: a Configuration that opened without a declared
	// track was never LIVE, and a log saying LIVE and then DEGRADED at one instant
	// would record a change that never happened. A dashboard that knew a channel
	// had been degraded while the archive did not would leave a view service
	// replaying the log unable to say when.
	if state := firstState(t, events); state != monitor.ChannelDegraded {
		t.Errorf("the Configuration opened in state %s, want %s", state, monitor.ChannelDegraded)
	}
	if !tracker.sawState(monitor.ChannelDegraded) {
		t.Errorf("channel_state never reported DEGRADED; states: %v", tracker.states)
	}
	if !tracker.sawMissing("v540", true) {
		t.Error("the absent rendition is not flagged")
	}
	for _, track := range []api.TrackID{"v1080", "v720", "a-main"} {
		if tracker.sawMissing(track, true) {
			t.Errorf("healthy rendition %s was flagged with the absent one", track)
		}
	}

	// And the healthy renditions produced, which is the whole point of the policy.
	for _, track := range []api.TrackID{"v1080", "v720", "a-main"} {
		if len(storedSegments(t, segments, track)) == 0 {
			t.Errorf("track %s produced nothing on a channel that went on air degraded", track)
		}
	}
}

// TestARenditionLostMidStreamDegradesAndRecovers is ADR-0012's rule, which is not a
// policy: a track that has produced media and stopped is an outage, and taking the
// healthy renditions off air over it would be the wrong blast radius.
//
// It is detected without a clock, which is why it works here at all. Segment numbers
// mean the same instant on every track, so the channel's leading edge is the highest
// any track reached and a track two segments behind it has missed a whole one while
// its neighbours produced.
func TestARenditionLostMidStreamDegradesAndRecovers(t *testing.T) {
	t.Parallel()
	tracker := &recordingStates{}

	// The capture is six seconds, which is three segments at the default d, so the
	// window is chosen against those boundaries rather than round numbers: v540 goes
	// quiet inside the first segment and comes back inside the third. Its neighbours
	// carry the leading edge two segments past it — which is the lag — and then it
	// catches up, which is the transition a gauge that only ever went up could not
	// express.
	silenced := silenceBetween(ladderFixture(readFixture(t)), "v540",
		time.Second, 4500*time.Millisecond)

	options := sinkOptions(store.NewMemory(store.Options{}), newTimeline(t), sinkEpoch)
	options.Tracks = ladderTracks()
	options.Report = tracker

	if err := drainFixture(t, options, silenced); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if !tracker.sawState(monitor.ChannelDegraded) {
		t.Errorf("a channel that lost a rendition mid-stream never reported DEGRADED; states: %v",
			tracker.states)
	}
	if !tracker.sawMissing("v540", true) {
		t.Error("the lost rendition was never flagged as missing")
	}
	// Back to LIVE, and back before the channel stopped: a state that only moved
	// one way would make every recovered channel read as broken until it restarted.
	if !tracker.recoveredTo(monitor.ChannelLive) {
		t.Errorf("the channel never returned to LIVE after the rendition resumed; states: %v",
			tracker.states)
	}
	if !tracker.sawMissing("v540", false) {
		t.Error("the resumed rendition was never cleared")
	}
	for _, track := range []api.TrackID{"v1080", "v720", "a-main"} {
		if tracker.sawMissing(track, true) {
			t.Errorf("track %s was flagged missing while a different rendition was down", track)
		}
	}
}

// TestASilentLadderIsJudgedOnTheChannelsOwnClock is what is left of
// TestASilentChannelIsNotADegradedOne once the decision it pinned was taken the
// other way.
//
// That test asserted that a channel whose whole ladder stopped never reported
// DEGRADED, on the argument that the missing-track rule is relative and "producing
// on some tracks and not others" is what the word means. It is not: a channel
// serving no media is not live, and the argument lost to success criterion #4,
// which is about the case it excluded (see presence.go and starvation_test.go).
//
// What survives is the property that made widening the rule safe rather than the
// property it widened. Starvation is now judged against the channel's injected
// Clock, and this fixture never moves one: the units carry their own arrival
// stamps, the scripted clock stays at sinkEpoch, and no deadline can fire. A rule
// written against wall time would instead find sinkEpoch's deadlines years overdue
// on the first poll and report every fixture run — every *test* — as a starved
// channel, which is exactly what the old comment warned a time-based rule would
// do. So this stays, as the guard on that.
func TestASilentLadderIsJudgedOnTheChannelsOwnClock(t *testing.T) {
	t.Parallel()
	tracker := &recordingStates{}

	// The whole ladder stops at four seconds.
	units := ladderFixture(readFixture(t))
	truncated := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		if unit.arrivalOffset <= 4*time.Second {
			truncated = append(truncated, unit)
		}
	}

	options := sinkOptions(store.NewMemory(store.Options{}), newTimeline(t), sinkEpoch)
	options.Tracks = ladderTracks()
	options.Report = tracker

	if err := drainFixture(t, options, truncated); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	if tracker.sawState(monitor.ChannelDegraded) {
		t.Errorf("a ladder that stopped under a clock that never advanced reported DEGRADED; "+
			"states: %v — the deadline that decides starvation is read off the channel's own "+
			"Clock, and a rule that reached past it to the wall clock would report a stalled "+
			"test and a stalled channel identically", tracker.states)
	}
}

// --- fixtures -------------------------------------------------------------

// newTimeline is an in-process log closed with the test.
func newTimeline(t *testing.T) *timeline.InProcess {
	t.Helper()

	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	return events
}

// runLadder drains a fixture through a fresh store and timeline and fails on any
// error, for the tests whose subject is what was produced rather than how it
// stopped.
func runLadder(t *testing.T, units []fixtureUnit, tracks []trackSpec) trunkRun {
	t.Helper()

	segments, events := store.NewMemory(store.Options{}), newTimeline(t)
	options := sinkOptions(segments, events, sinkEpoch)
	options.Tracks = tracks

	sink := NewSink(options)
	if err := drainInto(t, sink, units); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	return trunkRun{sink: sink, segments: segments, events: events}
}

// drainFixture runs one pass and returns what Drain returned, which is the subject
// of the reject-at-start tests.
func drainFixture(t *testing.T, options SinkOptions, units []fixtureUnit) error {
	t.Helper()
	return drainInto(t, NewSink(options), units)
}

func drainInto(t *testing.T, sink *Sink, units []fixtureUnit) error {
	t.Helper()

	source := syntheticSource(units, sinkEpoch)
	media, sourceEvents, err := source(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()
	return sink.Drain(t.Context(), media, nil)
}

// channelEvents is the channel's log, for the projection assertions.
func channelEvents(t *testing.T, events *timeline.InProcess) []api.TimelineEvent {
	t.Helper()

	all, err := events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	return all
}

// firstState is the content condition the Configuration opened in.
func firstState(t *testing.T, events *timeline.InProcess) api.ChannelState {
	t.Helper()

	for _, event := range channelEvents(t, events) {
		if change, ok := event.(api.StateChange); ok {
			return change.State
		}
	}
	t.Fatal("the log records no state at all")
	return ""
}

func equalInt64s(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// recordingStates is the hand-written Reporter these tests judge through — no
// mocking framework, per the tree's convention. It keeps the order of the
// transitions, because "went degraded and came back" is a sequence and not a final
// value.
type recordingStates struct {
	states  []api.ChannelState
	missing []trackFlag

	// clk, when set, stamps each transition with the scripted instant it was
	// reported at, and remembers when the deadline backstop first fired.
	//
	// The starvation tests judge *when* the channel changed state, and reading
	// that from outside while the sink is still running is a race the -race
	// build is right to fail. Recording it on the reporting goroutine and
	// asserting once Drain has returned is the same fact without one — and it is
	// scripted time, so it does not depend on how quickly that goroutine woke up.
	clk         timing.Clock
	stamps      []time.Time
	firstMissed time.Time

	// missed is every position the deadline backstop gave up on, per track and
	// in order: segments_missed_deadline_total as a test sees it. Per track and
	// not a count, because runbook A6 forgives one miss per track per outage and
	// a total cannot say which track a second one was on.
	missed map[api.TrackID][]int64

	// exceeded is the max-filler alarm's last reported value and alarms is how
	// many times it moved. The count is what proves the gauge is written on a
	// change rather than on every tick the detector is evaluated on.
	exceeded bool
	alarms   int

	// refused is every span the archive would not take.
	refused []refusal

	// filled is the grid positions the generator produced for each track, in
	// order. Per track and not a count, because "which rendition was on slate,
	// and over which positions" is what a partial loss looks like.
	filled map[api.TrackID][]int64

	// dropped is open_origin_dropped_units_total per edge. Under its own lock,
	// because the stages report drops from their own goroutines and not only
	// from the sink's.
	droppedMu     sync.Mutex
	dropped       map[monitor.Edge]int
	droppedTracks map[monitor.Edge]map[api.TrackID]int

	// violations is every output identity a position broke, "track/identity"
	// (#1259), under droppedMu for the same reason.
	violations []string
}

func (r *recordingStates) OutputIdentityViolated(track api.TrackID, identity string) {
	r.droppedMu.Lock()
	defer r.droppedMu.Unlock()
	r.violations = append(r.violations, string(track)+"/"+identity)
}

// identityViolations is what OutputIdentityViolated recorded.
func (r *recordingStates) identityViolations() []string {
	r.droppedMu.Lock()
	defer r.droppedMu.Unlock()
	return append([]string(nil), r.violations...)
}

func (r *recordingStates) Dropped(edge monitor.Edge, n int) {
	r.droppedMu.Lock()
	defer r.droppedMu.Unlock()
	if r.dropped == nil {
		r.dropped = map[monitor.Edge]int{}
	}
	r.dropped[edge] += n
}

// DroppedOn records the track as well, so a test can say which track a stage
// drop landed on (#768).
func (r *recordingStates) DroppedOn(edge monitor.Edge, track api.TrackID, n int) {
	r.Dropped(edge, n)
	r.droppedMu.Lock()
	defer r.droppedMu.Unlock()
	if r.droppedTracks == nil {
		r.droppedTracks = map[monitor.Edge]map[api.TrackID]int{}
	}
	if r.droppedTracks[edge] == nil {
		r.droppedTracks[edge] = map[api.TrackID]int{}
	}
	r.droppedTracks[edge][track] += n
}

// droppedOnTracks is what was reported on one edge, per track.
func (r *recordingStates) droppedOnTracks(edge monitor.Edge) map[api.TrackID]int {
	r.droppedMu.Lock()
	defer r.droppedMu.Unlock()
	return maps.Clone(r.droppedTracks[edge])
}

// droppedOn is what was reported on one edge.
func (r *recordingStates) droppedOn(edge monitor.Edge) int {
	r.droppedMu.Lock()
	defer r.droppedMu.Unlock()
	return r.dropped[edge]
}

type trackFlag struct {
	track   api.TrackID
	missing bool
}

var _ monitor.Reporter = (*recordingStates)(nil)

func (r *recordingStates) SegmentProduced(api.TrackID, int64, time.Time)  {}
func (r *recordingStates) QueueDepth(monitor.Edge, int)                   {}
func (r *recordingStates) Anchored(string, bool)                          {}
func (r *recordingStates) PTSImplausible(api.TrackID, int64)              {}
func (r *recordingStates) UnitsUnanchorable(api.TrackID, int64)           {}
func (r *recordingStates) GOPOffGrid(api.TrackID)                         {}
func (r *recordingStates) Reanchored(uint64, timing.ReanchorCause)        {}
func (r *recordingStates) IngestClockSkew(api.TrackID, time.Duration)     {}
func (r *recordingStates) FormatAdopted(api.TrackID, monitor.Adoption)    {}
func (r *recordingStates) AVDrift(time.Duration)                          {}
func (r *recordingStates) TrackOffset(api.TrackID, time.Duration)         {}
func (r *recordingStates) PTSResidual(api.TrackID, time.Duration)         {}
func (r *recordingStates) FrameNoise(api.TrackID, time.Duration)          {}
func (r *recordingStates) JumpWithinNoise(api.TrackID)                    {}
func (r *recordingStates) DTSRepeated(api.TrackID)                        {}
func (r *recordingStates) TimingInvariantViolated(string, int)            {}
func (r *recordingStates) IngestJitter(string, time.Duration)             {}
func (r *recordingStates) MuxDelay(string, time.Duration)                 {}
func (r *recordingStates) InputActive(string, bool)                       {}
func (r *recordingStates) IngestRate(string, float64, float64, time.Time) {}
func (r *recordingStates) DialRejected(string, string)                    {}
func (r *recordingStates) FetchFailed(string, string, string)             {}
func (r *recordingStates) Hedged(string, string, string)                  {}
func (r *recordingStates) SRTLatency(string, time.Duration)               {}
func (r *recordingStates) UDPReceiveBuffer(string, int)                   {}
func (r *recordingStates) OneWayLatency(string, string, time.Duration)    {}
func (r *recordingStates) DTSRecurred(string, api.TrackID)                {}
func (r *recordingStates) Reordered(string, int)                          {}
func (r *recordingStates) FormatChanged(api.TrackID, int)                 {}
func (r *recordingStates) SRTConnection(string, func() ingest.SRTStats) func() {
	return func() {}
}

// filled counts the segments the generator produced, per track — GEN-4's
// per-track fill counter as a test sees it.
func (r *recordingStates) SegmentFilled(track api.TrackID, seg int64) {
	if r.filled == nil {
		r.filled = map[api.TrackID][]int64{}
	}
	r.filled[track] = append(r.filled[track], seg)
}

// SegmentRefused is recorded rather than discarded: a run that produced every
// position it should have and had half of them refused is not a run that worked,
// and the counter is the only evidence — the packager drops the span and the
// channel keeps going (ING-12).
func (r *recordingStates) SegmentRefused(track api.TrackID, seg int64, cause error) {
	r.refused = append(r.refused, refusal{track: track, seg: seg, cause: cause})
}

func (r *recordingStates) FillerExceeded(exceeded bool) {
	r.exceeded = exceeded
	r.alarms++
}

// ThumbnailFailed is dropped: no ladder test declares thumbnails.
func (r *recordingStates) ThumbnailFailed(string, int) {}

// The DEMUX-6 readout is dropped rather than recorded. It travels this
// interface because it is the seam a stage reports through, but no assertion in
// this package is about it: what a service name does once it is reported is
// internal/monitor's, and what a stream has to send for one to be reported is
// internal/demux's. Recording it here would be a third place to keep in step
// with a fact neither of those two would consult.
func (r *recordingStates) ServiceObserved(uint16, string, string, time.Time) {}

func (r *recordingStates) SegmentMissed(track api.TrackID, seg int64) {
	if r.clk != nil && r.firstMissed.IsZero() {
		r.firstMissed = r.clk.Now()
	}
	if r.missed == nil {
		r.missed = map[api.TrackID][]int64{}
	}
	r.missed[track] = append(r.missed[track], seg)
}

func (r *recordingStates) State(s api.ChannelState) {
	r.states = append(r.states, s)
	if r.clk != nil {
		r.stamps = append(r.stamps, r.clk.Now())
	}
}

// enteredAt is the instant the channel first entered a state, which is what the
// starvation tests measure the criterion's "within one segment duration of the
// last media the channel accepted" (#1081) against.
func (r *recordingStates) enteredAt(want api.ChannelState) (time.Time, bool) {
	return r.enteredAtAfter(want, time.Time{})
}

// enteredAtAfter is the same for a state a channel entered, left and entered
// again: a recovery is the second LIVE and not the first.
func (r *recordingStates) enteredAtAfter(want api.ChannelState, after time.Time) (time.Time, bool) {
	for i, state := range r.states {
		if state != want || i >= len(r.stamps) {
			continue
		}
		if r.stamps[i].After(after) || after.IsZero() {
			return r.stamps[i], true
		}
	}
	return time.Time{}, false
}

func (r *recordingStates) TrackMissing(track api.TrackID, missing bool) {
	r.missing = append(r.missing, trackFlag{track: track, missing: missing})
}

func (r *recordingStates) sawState(want api.ChannelState) bool {
	for _, state := range r.states {
		if state == want {
			return true
		}
	}
	return false
}

// recoveredTo reports whether the state reached want after having been something
// else, which is what distinguishes a recovery from never having left.
func (r *recordingStates) recoveredTo(want api.ChannelState) bool {
	for i := 1; i < len(r.states); i++ {
		if r.states[i] == want && r.states[i-1] != want {
			return true
		}
	}
	return false
}

func (r *recordingStates) sawMissing(track api.TrackID, missing bool) bool {
	for _, flag := range r.missing {
		if flag.track == track && flag.missing == missing {
			return true
		}
	}
	return false
}
