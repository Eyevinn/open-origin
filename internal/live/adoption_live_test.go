//go:build live

package live

import (
	"bytes"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// The format-adoption lanes: what a re-emitted parameter set costs a running
// channel, measured under each carriage on one recipe (m3-contribution AD-8).
//
// The feed is the only part of this that needed inventing, and test/tsfeed's
// README records why: a mid-stream bitrate change cannot be produced by one
// ffmpeg process, and without `-x264-params nal-hrd=cbr` a bitrate change does
// not reach the SPS at all. So the change is arranged at the transport layer —
// two encodes of one source, identical in size, rate, GOP structure, profile
// and level, differing only inside the SPS VUI, spliced at a PAT boundary with
// no PTS rewriting. Measured over the spliced stream, the only timeline break
// it introduces is a +120 ms forward DTS step bounded by ffmpeg's PSI interval,
// which is far inside `DriftTolerance` — so the splice cannot re-anchor, and the
// continuity-counter jump it does cause raises `MediaUnit.Discontinuity` alone,
// which `anomalous` says "on its own must not hold a unit up at all".
//
// **Out-of-band is the control**, and it is a reading that can be taken before
// any of the adoption chain exists: exactly one new Configuration, one new init,
// one new DASH Period, one EXT-X-DISCONTINUITY, the announced update cadence
// observed shortened around the handover and back, and the retired Configuration
// gone from both documents exactly one window later. **Inband is the treatment**:
// the same feed, the same splice, and zero of the first four.
//
// What this lane cannot do is assert the configIDs off `/api/streams`, which is
// what 161.md's criterion asks for: that endpoint carries a channel's
// `config_hash` — the hash of the *configuration document* — and no
// Configuration namespace at all. The namespace is observable where a client
// observes it, in the paths both documents address segments and inits under, and
// that is where this lane reads it (the same reading
// reconfiguration_live_test.go's configPathPattern takes).

const (
	// adoptionFirstBitrate and adoptionSecondBitrate are the two encodes'
	// bitrates, in kbit/s. Both fit under tsfeed's MUXRATE_BPS: a file muxed
	// above the rate the feeder paces at arrives slower than real time, which
	// reads as a slow source clock rather than as a format change.
	adoptionFirstBitrate  = 800
	adoptionSecondBitrate = 1100

	// adoptionFirstSize and adoptionSecondSize are the two frame sizes. The
	// absorbed lanes splice one size to itself and change only the bitrate; the
	// init-defining lane splices one size to the other and changes only the
	// size, so in each pair exactly one field of the SPS differs and the
	// boundary is attributable to it.
	adoptionFirstSize  = "640x360"
	adoptionSecondSize = "480x270"

	// adoptionSpliceAfter is how far into the run the second encode takes over.
	// It is more than one window past the channel going live, so the retired
	// Configuration has a full window of content behind it when it is retired —
	// a Configuration retired before it filled the window would leave nothing
	// for "served exactly one window" to be about.
	adoptionSpliceAfter = 30 * time.Second

	// adoptionWindow is test/live/adoption.cue.tmpl's window, restated so the
	// retirement arithmetic reads against one name. config_test.go's own case
	// holds the template to it, and its own comment says why it is 20 s.
	adoptionWindow = 20 * time.Second

	// adoptionSegment is the template's d, for the same reason.
	adoptionSegment = 2 * time.Second

	// adoptionSampleInterval is how often the lane reads both documents. Well
	// under the shortened cadence, because what is being measured is a value
	// that holds for a few refreshes: sampling at d would see the shortened
	// span two or three times and could see it once.
	adoptionSampleInterval = 250 * time.Millisecond

	// adoptionRefreshesEitherSide is internal/dash's adoptionRefreshes, restated
	// here because internal/live cannot import an unexported constant and a lane
	// that guessed it would decide "the announcement was unobservable" against
	// the wrong bound. internal/dash's own tests pin the mechanism; this is only
	// how wide a window the lane says it looked in.
	adoptionRefreshesEitherSide = 2
)

// adoptionFor is how long the feeder's plan runs: past the splice, past the
// retirement one window later, and a margin for the channel to have gone live
// before the splice at all.
func adoptionFor() time.Duration {
	return adoptionSpliceAfter + adoptionSettle() + 30*time.Second
}

// adoptionSettle is how long the lane samples past the splice. One whole window
// plus a segment's margin, because the retirement instant is one window after
// the *handover* and the handover is within a refresh of the splice — see
// reportHandoverLag, which asserts that rather than only reporting it.
func adoptionSettle() time.Duration {
	return adoptionWindow + 5*adoptionSegment
}

var (
	// minimumUpdatePeriodAttribute lifts the announced cadence out of an MPD.
	minimumUpdatePeriodAttribute = regexp.MustCompile(`minimumUpdatePeriod="([^"]+)"`)
	// initPathPattern is every init an HLS media playlist names, which is the
	// EXT-X-MAP set and therefore the Configurations the document describes.
	initPathPattern = regexp.MustCompile(`#EXT-X-MAP:URI="\.\./([0-9]+)/`)
	// adoptionSplicedLine is tsfeed's own announcement that the second encode
	// has taken over, which is the lane's zero rather than a wall-clock guess.
	adoptionSplicedLine = regexp.MustCompile(`\[\s*([0-9.]+)s\] splicing to`)
)

// TestABitrateOnlyParameterSetChangeIsAbsorbedUnderTheDefaultCarriage is the
// out-of-band reading, and it is not the reading 161.md asked for. The criterion
// wanted one new configID, one EXT-X-DISCONTINUITY, a shortened update cadence
// and a retirement — the cost this build used to charge. It charges none of it
// any more, and that is the task's own doing: the init-defining field comparison
// replaces the raw-byte one *under both carriages* (generation.go's
// describesTheSameInit), so a re-emitted parameter set whose only difference is
// the bitrate in the SPS VUI is absorbed whichever carriage the channel declares.
//
// The two criteria cannot both hold and the tree has chosen. This lane records
// the choice as a measurement rather than asserting a number the node no longer
// produces, and the code comment above describesTheSameInit already names the
// consequence as "the sharp edge of this change": under out-of-band carriage the
// init holds the previous encoder's records verbatim while describing the stream
// correctly in every field a decoder configures from.
func TestABitrateOnlyParameterSetChangeIsAbsorbedUnderTheDefaultCarriage(t *testing.T) {
	adoptionLane(t, "adoption", adoptionExpectation{
		sampleEntry: "avc1", absorbedAdoptions: 1, unchangedTracks: []string{"a-main"}})
}

// TestABitrateOnlyParameterSetChangeIsAbsorbedUnderInbandCarriage is the same
// recipe with one template line changed, and it has to come out the same: the
// comparison is carriage-independent, so the absorption is too.
//
// What the carriage does decide is what the init *says*, and that is the one
// assertion that differs between the pair — the sample entry a player selects a
// decoder by, read out of the init the documents point at. Under inband the sets
// ride in every sync sample instead, which ADR-0004 is what makes the absorption
// honest rather than merely cheap: the decoder takes its sets from the samples,
// so a Configuration whose records are frozen still describes the stream.
func TestABitrateOnlyParameterSetChangeIsAbsorbedUnderInbandCarriage(t *testing.T) {
	adoptionLane(t, "adoption-inband", adoptionExpectation{
		sampleEntry: "avc3", absorbedAdoptions: 1, unchangedTracks: []string{"a-main"}})
}

// TestAnInitDefiningChangeOpensExactlyOneBoundaryAndRetiresOneWindowLater is the
// other half of 161.md's lane criterion, reached the only way it still can be.
//
// A bitrate-only change is absorbed now, so it cannot produce a boundary to
// measure a Period, an announcement or a retirement against. A *resolution*
// change can: width and height are init-defining under any carriage, so this is
// the clause "under either carriage an init-defining change opens a
// Configuration exactly as today", and it is what recovers the four out-of-band
// readings the absorbed splice can no longer give.
//
// The change arrives through the same splice on the same continuous feed as the
// absorbed pair — the second encode is the same source at 480×270 — so every
// zero-tolerance counter the absorbed lanes assert is asserted here too,
// `open_origin_reanchors_total` included. That is the whole difference from the
// encoder restart this lane used to perform: a restart re-anchors, and a
// Configuration opened on a *fresh* anchor never had #172's defect to show.
func TestAnInitDefiningChangeOpensExactlyOneBoundaryAndRetiresOneWindowLater(t *testing.T) {
	adoptionLane(t, "adoption", adoptionExpectation{
		newConfigurations:         1,
		newDiscontinuity:          true,
		newPeriod:                 true,
		shortenedCadence:          true,
		retirement:                true,
		adoptedAdoptions:          1,
		sampleEntry:               "avc1",
		unchangedTracks:           []string{"a-main"},
		spliceToAnotherResolution: true,
	})
}

// The three init-defining changes DEMUX-10 names beside the frame size, each on
// the init-defining lane's recipe with one thing moved (#1648, criterion 1).
// Sender: ffmpeg encodes spliced by test/tsfeed over UDP, as on the lanes above;
// a mid-stream change cannot come out of one ffmpeg process.

// TestACodecChangeOnARunningChannelOpensANewConfiguration splices libx264 to
// libx265 at the same size, rate and bitrate. The PMT keeps its version and
// changes the video's stream type, which the demuxer follows with one WARN.
func TestACodecChangeOnARunningChannelOpensANewConfiguration(t *testing.T) {
	adoptionLane(t, "adoption", adoptionExpectation{
		newConfigurations: 1,
		newDiscontinuity:  true,
		newPeriod:         true,
		shortenedCadence:  true,
		retirement:        true,
		adoptedAdoptions:  1,
		sampleEntry:       "hvc1",
		unchangedTracks:   []string{"a-main"},
		splice:            spliceCodec,
	})
}

// TestAFrameRateChangeOnARunningChannelOpensANewConfiguration splices 25 to
// 50 fps. No parameter set carries a rate, so the node reads it off the step,
// and only once the track's timeline broke: the second encode's video stamps
// are moved by standbyClockOffset and its audio and PCR are not, the shape of
// internal/channel's rerate fixture (an encoder that stopped, reconfigured and
// came back). The SPS's VUI timing moves with the rate and is not
// init-defining, so it is absorbed; the rate is what opens the Configuration,
// with no re-anchor.
func TestAFrameRateChangeOnARunningChannelOpensANewConfiguration(t *testing.T) {
	adoptionLane(t, "adoption", adoptionExpectation{
		newConfigurations: 1,
		newDiscontinuity:  true,
		newPeriod:         true,
		shortenedCadence:  true,
		retirement:        true,
		absorbedAdoptions: 1,
		rateAdoptions:     1,
		sampleEntry:       "avc1",
		unchangedTracks:   []string{"a-main"},
		splice:            spliceRate,
	})
}

// TestATrackSetChangeOnARunningChannelOpensANewConfiguration starts the
// channel degraded on video alone and splices in an encode that also carries
// the declared audio: the one track-set change a running channel can see,
// since a track lost while running continues degraded on the rest (ADR-0012).
// The video's parameter sets are the same bytes on both sides, so nothing is
// adopted or absorbed on it.
func TestATrackSetChangeOnARunningChannelOpensANewConfiguration(t *testing.T) {
	adoptionLane(t, "adoption", adoptionExpectation{
		newConfigurations: 1,
		newDiscontinuity:  true,
		newPeriod:         true,
		shortenedCadence:  true,
		retirement:        true,
		sampleEntry:       "avc1",
		splice:            spliceTracks,
	})
}

// adoptionSplice is what the second encode changes beyond the bitrate or the
// frame size.
type adoptionSplice int

const (
	spliceNone   adoptionSplice = iota
	spliceCodec                 // libx264 to libx265
	spliceRate                  // 25 to 50 fps, its video stamps stepped
	spliceTracks                // video alone to video and audio
)

// adoptionExpectation is what a carriage is expected to charge. It is a struct
// rather than two functions because the two lanes differ in their *numbers* and
// in nothing else: the feed, the splice, the sampling and the readings are one
// recipe, which is what makes the pair a comparison at all.
// adoptionInitReleaseBound is how long after the retirement the lane waits for
// the retired init to go: internal/store releases it on the live namespace's
// next partition roll, and a partition at the templates' d = 2 s is the store's
// 10 s floor (partition.go, MinPartitionDuration), plus two segments of slack.
const adoptionInitReleaseBound = 10*time.Second + 2*2*time.Second

type adoptionExpectation struct {
	// newConfigurations is how many Configuration namespaces the documents
	// should acquire between the channel going live and the run ending.
	newConfigurations int

	// newDiscontinuity, newPeriod: whether the splice should produce an
	// EXT-X-DISCONTINUITY and a DASH Period beyond the ones the run started
	// with.
	newDiscontinuity, newPeriod bool

	// shortenedCadence is whether @minimumUpdatePeriod should be observed
	// shortened around the handover and back. It follows newPeriod — there is no
	// handover to announce without one — and is stated separately so that a
	// build which announced a boundary it did not have would fail here.
	shortenedCadence bool

	// retirement is whether the run should end with the retired Configuration
	// gone from both documents. It also follows newPeriod.
	retirement bool

	// sampleEntry is the four-character code the channel's video init must
	// carry: avc1 under out-of-band carriage, avc3 under inband. It is the one
	// fact that differs between the pair, and it is read out of the init bytes
	// the documents point at rather than off the configuration, because what
	// matters is what a player is handed.
	sampleEntry string

	// absorbedAdoptions and adoptedAdoptions are what
	// open_origin_format_adoptions_total must read for the **video** track at the
	// end of the run. They are the lane's only *positive* evidence that an
	// absorbed change arrived at all: an absorption is invisible in every
	// document by construction — same configID, same init bytes, no
	// discontinuity — so without this counter "absorbed" and "nothing
	// happened" are the same reading. The counter moves only when the records
	// really differed, never on a byte-identical re-send, which is what makes
	// it evidence rather than a tally of access units.
	absorbedAdoptions, adoptedAdoptions int

	// rateAdoptions is the same counter's "rate" outcome on the video track: a
	// settled frame-rate change, which no parameter set states.
	rateAdoptions int

	// splice is the init-defining change the second encode carries when it is
	// not the frame size.
	splice adoptionSplice

	// unchangedTracks are the tracks whose parameter sets never change over the
	// run and which must therefore be counted for nothing — "a-main" on the
	// spliced lanes, whose audio re-sends one unchanged AudioSpecificConfig
	// across the splice. A counter that moved per access unit rather than per
	// changed epoch fails here and nowhere else.
	//
	// The eRTMP lane names none: it publishes video alone, and the control it
	// puts in this one's place is stronger — a publisher that provably carries
	// no parameter set in any access unit at all (ertmpadoption_live_test.go).
	unchangedTracks []string

	// spliceToAnotherResolution turns the lane into the init-defining half: the
	// second encode is the same source at a different frame size, which is a
	// change no comparison may absorb, and it arrives through the same splice on
	// the same continuous feed.
	//
	// A *restarted* encoder would be the easier way to produce it and is what
	// this lane did until #172 was measured — but a restart breaks the anchor,
	// and the whole of #172 was a Configuration that inherits one. Read over a
	// restart the handover was 953 ms and nothing was wrong; read over the
	// splice it was 28 s. So the splice is the reading, and it is the path an
	// operator changing resolution on a running encoder is actually on.
	spliceToAnotherResolution bool
}

func adoptionLane(t *testing.T, template string, want adoptionExpectation) {
	first, second := adoptionEncodes(t, want)

	choice := feedChoice{
		spliceFrom:  first,
		spliceTo:    second,
		spliceAfter: adoptionSpliceAfter,
		spliceFor:   adoptionFor(),
	}
	body, err := os.ReadFile(filepath.Join("..", "..", "test", "live", template+".cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	// The track-set lane's first encode carries no audio, and a strict start
	// would refuse the channel for it; degraded is the policy that lets a
	// channel run on the tracks it has, which is the state the splice changes.
	if want.splice == spliceTracks {
		body = bytes.Replace(body, []byte(`startPolicy:     "strict"`), []byte(`startPolicy:     "degraded"`), 1)
	}
	h := newHarnessFromBody(t, template, body, choice)
	if want.splice == spliceCodec || want.splice == spliceTracks {
		h.expectsWarning("the PMT's streams changed at the same version", "ffmpeg numbers each encode's "+
			"PMT version 0, so the splice changes the program's streams without a new version")
	}
	// The lane ends by letting the feeder's plan elapse, which is the ordinary
	// way down every other paced lane takes.
	h.expectsWarning("input lost", "the lane ends by letting the feeder's plan elapse")
	h.expectsWarning("channel has been on filler", "the lane ends by letting the feeder's plan elapse")
	// A bitrate-only change is absorbed without an Interval closing, so the
	// cut it leaves is a hole the timeline does not count; an init-defining
	// change closes one, and its cut is that re-anchor's.
	splice := anyAmount
	if want.newConfigurations > 0 {
		splice = boundedByEvents
	}
	h.expectsTruncationDiscards(splice, "the encoder restarts at the splice, and its new run's IDR can land inside the position the "+
		"old run left open: 48 units in the run that first counted it")
	h.expectsDiscards("ingest-demux", "the feeder leaves the first encode at whatever datagram it reached and "+
		"enters the second at a PAT, so each PID's continuity counter jumps and the frame the first encode "+
		"had in progress is dropped at that break and counted (#2279): at most one per track at the splice, "+
		"none if it tears no frame")
	if want.splice == spliceTracks {
		h.expectsDiscards("sink", "the added audio track's units from before the first video random-access "+
			"point that opens a position are dropped below the handover and counted (#1878): the boundary "+
			"waits for that point, so the audio from the trigger up to it is the cost, "+
			"measured from the position the video is in, not the trigger's: up to one position plus how far the "+
			"audio's stamps trail the video's at the splice. This lane's byte splice puts the trigger 1.76 s into "+
			"the position before the video's, so 2.24 s, 105 units at 1024 samples and 48 kHz, in every run")
	} else if want.newConfigurations > 0 {
		h.expectsDiscards("sink", "the init-defining change opens a Configuration whose handover can be "+
			"pushed past its predecessor's, and the media below it is dropped: 21 units in the run that "+
			"first counted it")
	}
	if want.splice == spliceRate {
		h.expectsWarning("timing: the source settled at a new frame rate; a Configuration opens",
			"the splice changes the source's frame rate, which is what this lane drives")
		h.expectsReanchorDiscards(boundedByEvents, "the new rate's run is released from its first IDR, so the "+
			"video the splice joins ahead of it (a partial GOP) is dropped, and so is the audio that still maps "+
			"below the new Configuration's boundary: 97 video and 17 to 22 audio units in the runs that first "+
			"counted it, the same units a re-anchor at the splice drops")
	}

	if want.splice == spliceTracks {
		waitForAdoptionStateOn(t, h, "DEGRADED", "v1080")
	} else {
		waitForAdoptionLive(t, h)
	}

	monitor := startAdoptionMonitor(t, h)

	// The feeder's own line is the lane's zero. A wall-clock guess would be off
	// by however long the channel took to go live, and the splice is what this
	// lane is timed from.
	h.WaitFor(adoptionSpliceAfter+30*time.Second, "the feeder to splice in the second encode",
		func() (bool, string, error) {
			log := processText(h.feed)
			return adoptionSplicedLine.MatchString(log), log, nil
		})
	splicedAt := time.Now()
	t.Logf("the feeder spliced at %s", strings.TrimSpace(adoptionSplicedLine.FindString(processText(h.feed))))
	// Read at the splice, well inside the loss timeout a fill would wait out.
	filledAtSplice := adoptionFilled(t, h)

	// Past the splice by one window and a margin, which covers the retirement
	// instant whatever the handover lag turns out to be. Sampling continues
	// throughout.
	settle := adoptionSettle()
	h.WaitFor(settle+30*time.Second, "one window past the splice", func() (bool, string, error) {
		return time.Since(splicedAt) >= settle, fmt.Sprintf("%s of %s", time.Since(splicedAt), settle), nil
	})

	evidence := monitor.stop()
	dir := h.persistReport("adoption-"+template, evidence)
	t.Logf("adoption lane evidence in %s (%d samples)", dir, len(evidence.Samples))

	// DEMUX-10's clean switch costs no filler (#1173, criterion 2): the feed
	// never stopped, so no position from the splice to one window past it may
	// be slate. Read before the feeder's plan elapses, which is filled.
	if after := adoptionFilled(t, h); !maps.Equal(after, filledAtSplice) {
		t.Errorf("%s: open_origin_segments_filled_total moved across the splice, %v at it and %v one window"+
			" past it; a continuous feed's switch fills nothing", template, filledAtSplice, after)
	}

	assertAdoptionReading(t, h, template, want, evidence)
	// A19's input (#1167 C1), read here and not in assertAdoptionReading
	// because the counter is the TS door's alone (runbook A19): the eRTMP lane
	// shares that helper and has no producer. The splice is a parameter-set
	// change at the ingest edge, absorbed or adopted alike, and the counter
	// excludes the opening declaration (demux Session.FormatChanges), so the
	// splice is the only change it can count. Its one call site is
	// composite.go's reportFormatChanges; without it this reads 0.
	// The track-set lane's video is the same bytes on both sides, so its
	// counter has nothing to count.
	metrics, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping /metrics: %v", err)
	}
	series := `open_origin_format_changes_total{channel="adoption",track="v1080"}`
	if changes := ParseMetrics(metrics)[series]; changes < 1 && want.splice != spliceTracks {
		t.Errorf("%s: %s = %v after the splice, want at least 1: the second encode's parameter sets"+
			" never reached the ingest edge's counter", template, series, changes)
	}
	if want.newDiscontinuity {
		assertDiscontinuitySequenceBumped(t, template, evidence)
	}
	assertSampleEntry(t, h, template, want, evidence)
	if want.newConfigurations > 0 {
		assertEpochAcrossTheAdoption(t, template, evidence)
	}
	h.Close()
}

// adoptionFilled is open_origin_segments_filled_total for each of the lane's
// tracks; a series not yet exported is a track never filled.
func adoptionFilled(t *testing.T, h *Harness) map[string]float64 {
	t.Helper()
	body, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping /metrics: %v", err)
	}
	values := ParseMetrics(body)
	filled := map[string]float64{}
	for _, track := range []string{"v1080", "a-main"} {
		filled[track] = values[`open_origin_segments_filled_total{channel="adoption",track="`+track+`"}`]
	}
	return filled
}

// assertDiscontinuitySequenceBumped is DEMUX-10's "+ bump sequence" (#1173,
// criterion 3) on the closing sample, which is one window and five segments
// past the splice: the boundary segment has left the window, so its
// EXT-X-DISCONTINUITY has gone with it and EXT-X-DISCONTINUITY-SEQUENCE has
// taken it over (internal/hls's discontinuitySeq). The peak reading in
// assertAdoptionReading sums the two, so a tag dropped without the bump would
// pass there and fails here.
func assertDiscontinuitySequenceBumped(t *testing.T, template string, evidence adoptionEvidence) {
	t.Helper()

	opening, closing := evidence.Samples[0], evidence.Samples[len(evidence.Samples)-1]
	// And at every sample in between, from the boundary's first appearance on:
	// the count a client computes never dips while the tag hands over to the
	// header, as it would if the bump lagged the tag's departure.
	appeared := false
	for _, sample := range evidence.Samples {
		appeared = appeared || sample.DiscontinuityTotal > opening.DiscontinuityTotal
		if appeared && sample.DiscontinuityTotal != opening.DiscontinuityTotal+1 {
			t.Errorf("%s: at %s the playlist's discontinuity count is %d (sequence %d), want %d from the"+
				" boundary's first appearance on", template, sample.At.Format(time.RFC3339Nano),
				sample.DiscontinuityTotal, sample.DiscontinuitySequence, opening.DiscontinuityTotal+1)
			break
		}
	}
	if tags := closing.DiscontinuityTotal - closing.DiscontinuitySequence; tags != 0 {
		t.Errorf("%s: one window past the splice the playlist still lists %d EXT-X-DISCONTINUITY tags,"+
			" want the boundary's gone with its segment", template, tags)
	}
	if want := opening.DiscontinuityTotal + 1; closing.DiscontinuitySequence != want {
		t.Errorf("%s: one window past the splice EXT-X-DISCONTINUITY-SEQUENCE is %d, want %d — the %d the"+
			" run opened at and the boundary that left the window", template,
			closing.DiscontinuitySequence, want, opening.DiscontinuityTotal)
	}
	t.Logf("%s: EXT-X-DISCONTINUITY-SEQUENCE opened at %d and closed at %d with %d tags listed",
		template, opening.DiscontinuitySequence, closing.DiscontinuitySequence,
		closing.DiscontinuityTotal-closing.DiscontinuitySequence)
}

// assertEpochAcrossTheAdoption is TIME-1 on the lane that opens a
// Configuration (#980 row 1): every MPD sampled before and after the handover
// counts its grid from the epoch, so the new Configuration's Period@start and
// segment numbers place its media at the instants the old one's did.
func assertEpochAcrossTheAdoption(t *testing.T, template string, evidence adoptionEvidence) {
	t.Helper()

	for _, sample := range evidence.Samples {
		if sample.Periods == 0 {
			continue
		}
		if sample.AvailabilityStartTime != epochGridAvailabilityStartTime {
			t.Fatalf("%s: the MPD sampled at %s (Configurations %v) states %s, want the epoch literal %s",
				template, sample.At.Format(time.RFC3339Nano), observed(sample.Configurations),
				sample.AvailabilityStartTime, epochGridAvailabilityStartTime)
		}
	}
}

func assertAdoptionReading(
	t *testing.T, h *Harness, template string,
	want adoptionExpectation, evidence adoptionEvidence,
) {
	t.Helper()

	if len(evidence.Errors) > 0 {
		t.Fatalf("%s: the documents were not continuously well formed: %v", template, evidence.Errors)
	}
	if len(evidence.Samples) < 20 {
		t.Fatalf("%s: only %d samples; the lane measured almost nothing", template, len(evidence.Samples))
	}

	opening, closing := evidence.Samples[0], evidence.Samples[len(evidence.Samples)-1]

	// 1. The Configuration namespaces. Read from the paths both documents
	//    address inits under, which is where a client observes one.
	configurations := map[string]bool{}
	for _, sample := range evidence.Samples {
		for id := range sample.Configurations {
			configurations[id] = true
		}
	}
	gained := len(configurations) - len(opening.Configurations)
	t.Logf("%s: Configurations observed over the run: %v (opened with %v, gained %d)",
		template, observed(configurations), observed(opening.Configurations), gained)
	if gained != want.newConfigurations {
		t.Errorf("%s: the splice produced %d new Configurations, want %d — observed %v from %v",
			template, gained, want.newConfigurations,
			observed(configurations), observed(opening.Configurations))
	}

	// 2. The discontinuity. A client's count is the header plus the tags before
	//    a segment's URI, so the number that must not move is the *total*: a
	//    boundary that arrived and then slid out of the window moves the tag to
	//    the header and leaves the sum where it was.
	peak := 0
	for _, sample := range evidence.Samples {
		if sample.DiscontinuityTotal > peak {
			peak = sample.DiscontinuityTotal
		}
	}
	t.Logf("%s: discontinuity count opened at %d, peaked at %d, ended at %d",
		template, opening.DiscontinuityTotal, peak, closing.DiscontinuityTotal)
	if gainedBreaks := peak - opening.DiscontinuityTotal; gainedBreaks != boolCount(want.newDiscontinuity) {
		t.Errorf("%s: the splice produced %d discontinuities beyond the %d the run started at,"+
			" want %d", template, gainedBreaks, opening.DiscontinuityTotal,
			boolCount(want.newDiscontinuity))
	}

	// 3. The DASH Period the boundary minted.
	peakPeriods := 0
	for _, sample := range evidence.Samples {
		if sample.Periods > peakPeriods {
			peakPeriods = sample.Periods
		}
	}
	t.Logf("%s: Periods opened at %d, peaked at %d, ended at %d",
		template, opening.Periods, peakPeriods, closing.Periods)
	if gainedPeriods := peakPeriods - opening.Periods; gainedPeriods != boolCount(want.newPeriod) {
		t.Errorf("%s: the splice produced %d Periods beyond the %d the run started with, want %d",
			template, gainedPeriods, opening.Periods, boolCount(want.newPeriod))
	}

	// 3b. And the span over which the MPD carried both of them, which is the
	//     criterion's "gone from both manifests exactly one window later" read
	//     as a duration rather than as two instants. It is the reading #172
	//     made unobservable: with the new Configuration handing over one
	//     position after the channel began, its predecessor's Period had left
	//     the window before its successor's appeared and the document went from
	//     one Period to one Period without ever carrying two.
	if want.retirement {
		var first, last time.Time
		for _, sample := range evidence.Samples {
			if sample.Periods < 2 {
				continue
			}
			if first.IsZero() {
				first = sample.At
			}
			last = sample.At
		}
		if first.IsZero() {
			t.Errorf("%s: no sample carried two Periods, so the retirement was never"+
				" observed as a transition", template)
		} else {
			both := last.Sub(first)
			t.Logf("%s: both Periods were in the MPD for %s (%.1f refreshes at d = %s),"+
				" from %s to %s", template, both.Round(time.Millisecond),
				float64(both)/float64(adoptionSegment), adoptionSegment,
				first.Format(time.RFC3339), last.Format(time.RFC3339))
			// One window, plus at most a segment for the retirement to be
			// noticed and the sampling interval on each edge. Shorter is the
			// retired Configuration leaving early — content a client is still
			// inside; longer is a Period kept past the window it describes.
			if low, high := adoptionWindow-2*adoptionSegment, adoptionWindow+2*adoptionSegment; both < low || both > high {
				t.Errorf("%s: the MPD carried both Periods for %s, want between %s and %s —"+
					" the retired Configuration is served exactly one window",
					template, both.Round(time.Millisecond), low, high)
			}
		}
	}

	// 4. The handover lag, which is the measurement that explains the rest of
	//    this lane and is read from the documents alone.
	lag := reportHandoverLag(t, template, evidence)

	// 5. The announced update cadence, shortened around the handover and back.
	//    The claim is a count of refreshes, so what is asserted is the *span* of
	//    the shortened run in grid positions, and that it is one run rather than
	//    a flap — conditional on the announcement having been observable at all,
	//    which the lag decides.
	assertAnnouncedCadence(t, template, want, evidence, lag)

	// 6. The retirement, one window after the handover. Asserted on the closing
	//    sample, which is one window and five segments past the splice.
	if want.retirement {
		if len(closing.Configurations) != 1 {
			t.Errorf("%s: one window past the splice both documents still describe %v,"+
				" want the live Configuration alone", template, observed(closing.Configurations))
		}
		if closing.Periods != 1 {
			t.Errorf("%s: one window past the splice the MPD describes %d Periods, want 1",
				template, closing.Periods)
		}
		if closing.Maps != 1 {
			t.Errorf("%s: one window past the splice the playlist carries %d EXT-X-MAP tags,"+
				" want 1", template, closing.Maps)
		}
		// Both documents, at the same instant, which is the claim the two
		// mechanisms have to come out equal on.
		if (closing.Periods == 1) != (closing.Maps == 1) {
			t.Errorf("%s: the two documents disagree about the retirement: %d Periods against"+
				" %d EXT-X-MAP tags", template, closing.Periods, closing.Maps)
		}
		// And the retired Configuration's init is released with it. Both
		// documents stopped naming it when the window's start passed the
		// handover, and the store had already swept every segment it heads
		// out of that window (#528), so an init still answering would serve
		// no request that could go on to fetch a segment (#525, #545). The
		// store drops it on the live namespace's next partition roll after
		// that point, so it is polled for, bounded by one partition (the
		// store's 10 s floor at this d) and two segments of slack.
		for id := range opening.Configurations {
			uri := h.publicBase + "/channels/adoption/" + id + "/v1080/init-1.mp4"
			h.WaitFor(adoptionInitReleaseBound, "the retired Configuration's init "+uri+" to be released",
				func() (bool, string, error) {
					_, status, err := h.get(h.public, uri)
					if err != nil {
						return false, "", err
					}
					return status == 404, fmt.Sprintf("status=%d", status), nil
				})
		}
		t.Logf("%s: retired %s from both documents; its init is released",
			template, observed(opening.Configurations))
	}

	// The zero-tolerance counter all three lanes rest on, the init-defining one
	// included: the splice never moves the grid. A reconfiguration is not a
	// re-anchor — the Configuration changes and the map from the encoder's
	// timeline onto the grid does not — so a new Interval here would mean the
	// feed, and not the format, was what the node reacted to.
	body, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping /metrics: %v", err)
	}
	values := ParseMetrics(body)
	if got := reanchorsOf(values, "adoption"); got != 0 {
		t.Errorf("%s: the splice opened %v Intervals; its only timeline step is +120 ms and"+
			" `anomalous` needs both halves of its rule", template, got)
	}
	for _, name := range []string{
		`open_origin_segments_refused_total{channel="adoption",track="v1080"}`,
		`open_origin_pts_implausible_total{channel="adoption",track="v1080"}`,
		`open_origin_segments_missed_deadline_total{channel="adoption",track="v1080"}`,
	} {
		if got, present := values[name]; present && got != 0 {
			t.Errorf("%s: %s = %v across a spliced feed, want flat", template, name, got)
		}
	}
	for _, outcome := range []struct {
		name string
		want int
	}{
		{"absorbed", want.absorbedAdoptions},
		{"adopted", want.adoptedAdoptions},
		{"rate", want.rateAdoptions},
	} {
		series := fmt.Sprintf(
			`open_origin_format_adoptions_total{channel="adoption",outcome=%q,track="v1080"}`, outcome.name)
		got := values[series]
		t.Logf("%s: %s = %v", template, series, got)
		if int(got) != outcome.want {
			t.Errorf("%s: %s = %v, want %d", template, series, got, outcome.want)
		}
	}
	// The tracks whose parameter sets are identical across the run — on the
	// spliced lanes the audio one, which re-sends a single unchanged
	// AudioSpecificConfig — re-sent nothing and must be counted for nothing. A
	// counter that moved per access unit rather than per changed epoch would
	// fail here and nowhere else.
	for _, track := range want.unchangedTracks {
		for _, outcome := range []string{"absorbed", "adopted", "rate"} {
			series := fmt.Sprintf(
				`open_origin_format_adoptions_total{channel="adoption",outcome=%q,track=%q}`,
				outcome, track)
			if got := values[series]; got != 0 {
				t.Errorf("%s: %s = %v, want 0 — %s's epoch never changed",
					template, series, got, track)
			}
		}
	}
	t.Logf("%s: format changes seen at the ingest edge: %v", template,
		values[`open_origin_format_changes_total{channel="adoption",track="v1080"}`])
}

// reportHandoverLag is the lane's own measurement of how far behind a
// Configuration's opening its numbering takes over, and it is the number that
// turned this lane from a red mark into evidence.
//
// It is read from the MPD and nothing else: the newest Period's @start is an
// offset from the document's own @availabilityStartTime, so the instant that
// Period's numbering takes over is stated by the document — and the instant the
// document *first carried* that Period is when the lane sampled it. The
// difference is the lag.
//
// Both of this lane's remaining criteria depend on it being small. The retired
// Period is only in a document beside its successor while the window is longer
// than the lag, and @minimumUpdatePeriod is only ever observed shortened while
// the view instant is within adoptionRefreshes positions of the takeover.
//
// It was **28 s** on the first out-of-band run and both bounds were out of
// reach: a Configuration that inherits its anchor used to hand over one position
// after the *channel* started, so the lag was not a delay but the age of the run
// (#172). The template's window was 60 s for exactly that reason and is 20 s
// again now. So the magnitude is asserted rather than only reported, in both
// directions: a takeover in the future is a document promising a Period whose
// first segment cannot exist yet, and a takeover further behind than the
// announcement window is #172 returning.
func reportHandoverLag(t *testing.T, template string, evidence adoptionEvidence) time.Duration {
	t.Helper()

	opening := evidence.Samples[0]
	for _, sample := range evidence.Samples {
		if sample.Handover.IsZero() || sample.Handover.Equal(opening.Handover) {
			continue
		}
		lag := sample.At.Sub(sample.Handover)
		t.Logf("%s: the newest Period first appeared at %s naming a takeover at %s — a handover"+
			" lag of %s (%.1f refreshes at d = %s)", template,
			sample.At.Format(time.RFC3339), sample.Handover.Format(time.RFC3339),
			lag.Round(time.Millisecond), float64(lag)/float64(adoptionSegment), adoptionSegment)
		if lag < 0 {
			t.Errorf("%s: a Period appeared naming a takeover %s in the *future*; its first"+
				" segment cannot exist yet", template, (-lag).Round(time.Millisecond))
		}
		// The announcement window either side of the takeover is what a sampler
		// can reach at all, so it is also the honest bound on the lag: a Period
		// that appears later than that was never in a document while its own
		// boundary was being announced. The real cost is the boundary segment
		// completing plus one manifest refresh, well inside it.
		if bound := time.Duration(adoptionRefreshesEitherSide) * adoptionSegment; lag > bound {
			t.Errorf("%s: the new Period first appeared %s past its own takeover, beyond the"+
				" %s announcement window — a Configuration is handing over behind its own"+
				" first segment again (#172)", template, lag.Round(time.Millisecond), bound)
		}
		return lag
	}
	t.Logf("%s: no new Period appeared, so there is no handover lag to measure", template)
	return 0
}

// assertAnnouncedCadence is criterion 4 on its own, because it is the one
// reading that is about a *span* rather than about a count at an instant.
//
// The mechanism is a count of refreshes: the shortened cadence holds for
// adoptionRefreshes grid positions either side of the takeover. Only the "after"
// half is reachable from a feed arriving at the wall clock — ADR-0002 snaps an
// anchor down, so the handover is at or below the view position — so the span a
// live lane can observe is the takeover position and the two after it, three
// positions, and the lane admits a range around that rather than a literal: what
// would be a defect is a cadence that never shortened, one that never came back,
// or one that flapped.
func assertAnnouncedCadence(
	t *testing.T, template string, want adoptionExpectation,
	evidence adoptionEvidence, lag time.Duration,
) {
	t.Helper()

	nominal, announced := "PT2S", "PT0.5S"

	var runs []struct{ from, to time.Time }
	var open *struct{ from, to time.Time }
	shortened := 0
	for _, sample := range evidence.Samples {
		if sample.UpdatePeriod == announced {
			shortened++
			if open == nil {
				runs = append(runs, struct{ from, to time.Time }{sample.At, sample.At})
				open = &runs[len(runs)-1]
			}
			open.to = sample.At
			continue
		}
		if sample.UpdatePeriod != nominal {
			t.Errorf("%s: the MPD announced minimumUpdatePeriod=%q at %s, want %q or %q",
				template, sample.UpdatePeriod, sample.At.Format(time.RFC3339Nano), nominal, announced)
		}
		open = nil
	}

	if !want.shortenedCadence {
		if shortened != 0 {
			t.Errorf("%s: the cadence was shortened at %d samples on a carriage that opens no"+
				" boundary, want none", template, shortened)
		}
		return
	}

	if len(runs) == 0 {
		// Unconditional since #172. The announcement is reachable exactly while
		// the Period appears inside the adoptionRefreshes positions either side
		// of its own takeover, and reportHandoverLag now asserts that rather
		// than reporting it — so a cadence that never shortened is the
		// announcement not happening, and the lag is printed beside it because
		// it is the first thing to look at if it ever does fail here.
		t.Errorf("%s: the cadence was never observed shortened across %d samples with a"+
			" handover lag of only %s; the announcement never happened",
			template, len(evidence.Samples), lag.Round(time.Millisecond))
		return
	}
	if len(runs) > 1 {
		t.Errorf("%s: the cadence was shortened in %d separate runs, want one — a flapping"+
			" cadence moves the polling interval of every player of the channel", template, len(runs))
	}

	span := runs[0].to.Sub(runs[0].from)
	refreshes := float64(span) / float64(adoptionSegment)
	t.Logf("%s: minimumUpdatePeriod was %s for %s (%.1f refreshes at d = %s) across %d samples,"+
		" and %s before and after", template, announced, span.Round(time.Millisecond),
		refreshes, adoptionSegment, shortened, nominal)

	// The takeover position and the two after it is three positions, which is a
	// span of two d between the first and last sample inside it; the sampling
	// interval costs up to one more on each edge. Two to five refreshes is that
	// bound, and it is the count the mechanism's own unit tests pin exactly.
	if refreshes < 1.5 || refreshes > 5 {
		t.Errorf("%s: the shortened cadence held for %.1f refreshes, want between 1.5 and 5 —"+
			" adoptionRefreshes is 2 either side of the takeover and only the after half is"+
			" reachable from a feed at the wall clock", template, refreshes)
	}
	// And it came back, which is the half a "was it ever shortened" assertion
	// cannot see: a cadence stuck at a quarter of d is every viewer of the
	// channel polling the origin four times as often, forever.
	if last := evidence.Samples[len(evidence.Samples)-1]; last.UpdatePeriod != nominal {
		t.Errorf("%s: the run ended with minimumUpdatePeriod=%q, want %q — the shortened"+
			" cadence never came back", template, last.UpdatePeriod, nominal)
	}
}

// waitForAdoptionLive is smoke_live_test.go's waitForLive against this lane's
// own channel, and it exists because that helper cannot be used here: its
// predicate names `channel="ladder"` literally, so on a channel called anything
// else it polls its whole 30-second deadline and then reports a timeout against
// a channel that has been LIVE and producing for twenty of them. That is what it
// did here, and the diagnostics said so — `channel_state{channel="adoption",
// state="LIVE"} 1`, both tracks' `track_missing` 0, fourteen segments produced —
// which is a predicate defect and not a channel that failed to go live.
//
// This waits on `segments_produced_total` for its own channel instead, with
// the two facts waitForLive actually holds.
func waitForAdoptionLive(t *testing.T, h *Harness) {
	t.Helper()
	waitForAdoptionLiveOn(t, h, "v1080", "a-main")
}

// waitForAdoptionLiveOn is waitForAdoptionLive with the declared tracks named,
// for the eRTMP lane: that channel publishes video alone, and a wait naming an
// audio track it never declared would poll its whole deadline against a channel
// that has been LIVE throughout — which is the very predicate defect the
// comment above records.
func waitForAdoptionLiveOn(t *testing.T, h *Harness, tracks ...string) {
	t.Helper()
	waitForAdoptionStateOn(t, h, "LIVE", tracks...)
}

// waitForAdoptionStateOn is waitForAdoptionLiveOn in a state named: DEGRADED for
// the track-set lane, which starts on its video alone.
func waitForAdoptionStateOn(t *testing.T, h *Harness, state string, tracks ...string) {
	t.Helper()

	h.WaitFor(45*time.Second, "the adoption channel "+state+" with the named tracks producing",
		func() (bool, string, error) {
			body, err := h.metrics()
			text := string(body)
			if err != nil {
				return false, text, err
			}
			if !strings.Contains(text, `open_origin_channel_state{channel="adoption",state="`+state+`"} 1`) {
				return false, text, nil
			}
			for _, track := range tracks {
				if !strings.Contains(text,
					fmt.Sprintf(`open_origin_track_missing{channel="adoption",track=%q} 0`, track)) {
					return false, text, nil
				}
				// And producing, which is the fact the lane's readings rest on:
				// track_missing is 0 before the first segment as well as after.
				value, ok, _, metricErr := h.metric(fmt.Sprintf(
					`open_origin_segments_produced_total{channel="adoption",track=%q}`, track))
				if metricErr != nil || !ok || value <= 0 {
					return false, text, metricErr
				}
			}
			return true, text, nil
		})
}

// --- the sampler ----------------------------------------------------------

// adoptionSample is one reading of both documents at one instant. Both, at the
// same instant, because half this lane's claims are that the two agree.
type adoptionSample struct {
	At           time.Time `json:"at"`
	UpdatePeriod string    `json:"updatePeriod"`
	Periods      int       `json:"periods"`
	Maps         int       `json:"maps"`

	// Handover is the instant the newest Period's own @start names, derived
	// from that attribute and the document's @availabilityStartTime and from
	// nothing else. It is what lets the lane state the *lag* between a
	// Configuration being opened and the position its numbering takes over at,
	// which is a document-only reading and the one number that explains what a
	// 20-second window could not observe.
	Handover time.Time `json:"handover"`

	// DiscontinuityTotal is the number a client computes for the newest
	// boundary: the header plus every tag in the document. The sum and not the
	// header, because a boundary sliding out of the window moves its count from
	// one to the other and a lane reading either alone would see a change that
	// is not one.
	DiscontinuityTotal int `json:"discontinuityTotal"`

	// DiscontinuitySequence is the header alone, EXT-X-DISCONTINUITY-SEQUENCE.
	DiscontinuitySequence int `json:"discontinuitySequence"`

	// Configurations is every Configuration namespace either document addresses
	// something under, which is where a client observes one.
	Configurations map[string]bool `json:"configurations"`

	// AvailabilityStartTime is the MPD's attribute as served, quotes and all
	// (restart_live_test.go's availabilityStartTimeAttribute).
	AvailabilityStartTime string `json:"availabilityStartTime"`

	MPD      string `json:"mpd,omitempty"`
	Playlist string `json:"playlist,omitempty"`
}

type adoptionEvidence struct {
	Samples []adoptionSample `json:"samples"`
	Errors  []string         `json:"errors"`
}

type adoptionMonitor struct {
	t    *testing.T
	h    *Harness
	quit chan struct{}
	done chan struct{}
	once sync.Once

	mu       sync.Mutex
	evidence adoptionEvidence
}

// startAdoptionMonitor samples both documents continuously from the instant the
// channel is live. Continuously and not at hand-picked instants, for
// hlsContinuityMonitor's reason one file over: the shortened cadence holds for a
// few refreshes and the retirement is a single transition, so a sampler that
// only read before and after would miss both and report a pass.
func startAdoptionMonitor(t *testing.T, h *Harness) *adoptionMonitor {
	t.Helper()

	m := &adoptionMonitor{t: t, h: h, quit: make(chan struct{}), done: make(chan struct{})}
	t.Cleanup(func() { m.stop() })
	go m.run()
	return m
}

func (m *adoptionMonitor) run() {
	defer close(m.done)
	ticker := time.NewTicker(adoptionSampleInterval)
	defer ticker.Stop()
	for {
		m.sample()
		select {
		case <-m.quit:
			return
		case <-ticker.C:
		}
	}
}

func (m *adoptionMonitor) sample() {
	mpd, dashStatus, dashErr := m.h.get(m.h.public,
		m.h.publicBase+"/channels/adoption/dash/manifest.mpd")
	playlist, hlsStatus, hlsErr := m.h.get(m.h.public,
		m.h.publicBase+"/channels/adoption/hls/v1080.m3u8")

	sample := adoptionSample{At: time.Now(), Configurations: map[string]bool{}}
	if dashErr != nil || dashStatus != 200 || hlsErr != nil || hlsStatus != 200 {
		m.record(sample, fmt.Sprintf("dash status=%d err=%v; hls status=%d err=%v",
			dashStatus, dashErr, hlsStatus, hlsErr))
		return
	}

	sample.MPD, sample.Playlist = string(mpd), string(playlist)
	sample.Periods = strings.Count(sample.MPD, "<Period ")
	sample.Maps = strings.Count(sample.Playlist, "#EXT-X-MAP:")
	if match := minimumUpdatePeriodAttribute.FindStringSubmatch(sample.MPD); len(match) == 2 {
		sample.UpdatePeriod = match[1]
	}
	sample.AvailabilityStartTime = availabilityStartTimeAttribute.FindString(sample.MPD)
	if start, ok := newestPeriodStart(sample.MPD); ok {
		// Every MPD this tree writes states the grid origin as its
		// @availabilityStartTime, and a Period@start is an offset from it.
		sample.Handover = availabilityStart(sample.MPD).Add(start)
	}
	sample.DiscontinuityTotal = strings.Count(sample.Playlist, "#EXT-X-DISCONTINUITY\n")
	if match := discontinuitySequencePattern.FindStringSubmatch(sample.Playlist); len(match) == 2 {
		sample.DiscontinuitySequence, _ = strconv.Atoi(match[1])
		sample.DiscontinuityTotal += sample.DiscontinuitySequence
	}
	for _, match := range periodIDPattern.FindAllStringSubmatch(sample.MPD, -1) {
		sample.Configurations[strings.TrimPrefix(match[1], "cfg-")] = true
	}
	for _, match := range initPathPattern.FindAllStringSubmatch(sample.Playlist, -1) {
		sample.Configurations[match[1]] = true
	}

	failure := ""
	switch {
	case sample.UpdatePeriod == "":
		failure = "the MPD announced no minimumUpdatePeriod"
	case sample.Periods == 0:
		failure = "the MPD describes no Period"
	case sample.Maps == 0:
		failure = "the playlist carries no EXT-X-MAP"
	}
	m.record(sample, failure)
}

// record keeps the documents themselves only where something is wrong with
// them. A quarter-second sampler over a ninety-second lane is ~360 samples, and
// two whole documents each would make the persisted report tens of megabytes of
// evidence nobody reads — while a sample that failed is exactly the one whose
// bytes are the evidence.
func (m *adoptionMonitor) record(sample adoptionSample, failure string) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if failure == "" {
		sample.MPD, sample.Playlist = "", ""
	} else {
		m.evidence.Errors = append(m.evidence.Errors, fmt.Sprintf("%s: %s",
			sample.At.Format(time.RFC3339Nano), failure))
	}
	m.evidence.Samples = append(m.evidence.Samples, sample)
}

func (m *adoptionMonitor) stop() adoptionEvidence {
	m.once.Do(func() {
		close(m.quit)
		<-m.done
	})
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.evidence
}

// assertSampleEntry reads the four-character code the channel's video init
// carries, which is the one fact the carriage decides and the only observable
// difference between the two absorbed lanes.
//
// Out of the init bytes and not out of the configuration: what matters is what a
// player is handed, and the init is what both documents point at. avc1 carries
// its parameter sets in the avcC of the sample entry; avc3 requires none there
// and the sets ride in every sync sample instead (ADR-0004, m3-contribution
// AD-8). The wrong entry with the right records is a stream Safari will play and
// a stream an inband decoder will not, and vice versa, so it is asserted as an
// exclusive choice rather than as a presence.
//
// It reads the init of the Configuration the documents describe at the end of
// the run. On a lane that retires the first one, that Configuration's init is
// released with it (#525, #545), and the carriage is the same on both sides of
// the splice, so the live init is the one a player is handed.
func assertSampleEntry(t *testing.T, h *Harness, template string, want adoptionExpectation,
	evidence adoptionEvidence,
) {
	t.Helper()

	if want.sampleEntry == "" {
		return
	}
	live := 1
	if n := len(evidence.Samples); n > 0 {
		for id := range evidence.Samples[n-1].Configurations {
			if number, err := strconv.Atoi(id); err == nil && number > live {
				live = number
			}
		}
	}
	uri := h.publicBase + "/channels/adoption/" + strconv.Itoa(live) + "/v1080/init-1.mp4"
	body, status, err := h.get(h.public, uri)
	if err != nil || status != 200 || len(body) == 0 {
		t.Fatalf("%s: fetching %s: status=%d err=%v", template, uri, status, err)
	}

	// The entry the *other* carriage would have written, per codec: avc1/avc3
	// for AVC and hvc1/hev1 for HEVC. It is a lookup rather than an if, because
	// what makes this assertion exclusive is that the pair is named — an entry
	// with no counterpart here would be asserted as a presence and pass on an
	// init carrying both.
	other, paired := map[string]string{
		"avc1": "avc3", "avc3": "avc1", "hvc1": "hev1", "hev1": "hvc1",
	}[want.sampleEntry]
	if !paired {
		t.Fatalf("%s: %q names no carriage pair; the sample entry is one choice of two",
			template, want.sampleEntry)
	}
	if !bytes.Contains(body, []byte(want.sampleEntry)) {
		t.Errorf("%s: the video init does not carry the %s sample entry", template, want.sampleEntry)
	}
	if bytes.Contains(body, []byte(other)) {
		t.Errorf("%s: the video init carries %s as well as %s; the carriage is one choice",
			template, other, want.sampleEntry)
	}
	t.Logf("%s: the video init's sample entry is %s (%d bytes)", template, want.sampleEntry, len(body))
}

// --- reading a Period's own arithmetic ------------------------------------

var (
	periodStartAttribute       = regexp.MustCompile(`<Period[^>]+start="([^"]+)"`)
	availabilityStartAttribute = regexp.MustCompile(`availabilityStartTime="([^"]+)"`)
	xsDurationPattern          = regexp.MustCompile(
		`^P(?:(\d+)D)?T(?:(\d+)H)?(?:(\d+)M)?(?:([0-9.]+)S)?$`)
)

// newestPeriodStart is the last Period's @start as a duration. The last,
// because that is the Period a reconfiguration just minted and the only one
// whose start can be evidence about *this* boundary — newestPeriod's own
// comment in reconfiguration_live_test.go makes the same distinction for the
// same reason.
func newestPeriodStart(document string) (time.Duration, bool) {
	matches := periodStartAttribute.FindAllStringSubmatch(document, -1)
	if len(matches) == 0 {
		return 0, false
	}
	return parseXSDuration(matches[len(matches)-1][1])
}

func availabilityStart(document string) time.Time {
	match := availabilityStartAttribute.FindStringSubmatch(document)
	if match == nil {
		return time.Time{}
	}
	at, err := time.Parse(time.RFC3339, match[1])
	if err != nil {
		return time.Time{}
	}
	return at
}

// parseXSDuration reads the subset of xs:duration the MPD writer emits — the
// days/hours/minutes/seconds form, with fractional seconds. Written here rather
// than pulled from the MPD library on purpose: a lane that parsed the attribute
// with the same code that wrote it would agree with a writer that was wrong.
func parseXSDuration(value string) (time.Duration, bool) {
	match := xsDurationPattern.FindStringSubmatch(value)
	if match == nil {
		return 0, false
	}
	var total time.Duration
	for i, unit := range []time.Duration{24 * time.Hour, time.Hour, time.Minute} {
		if match[i+1] == "" {
			continue
		}
		count, err := strconv.ParseInt(match[i+1], 10, 64)
		if err != nil {
			return 0, false
		}
		total += time.Duration(count) * unit
	}
	if match[4] != "" {
		seconds, err := strconv.ParseFloat(match[4], 64)
		if err != nil {
			return 0, false
		}
		total += time.Duration(seconds * float64(time.Second))
	}
	return total, true
}

// --- the feed -------------------------------------------------------------

// adoptionEncodes are the two transport streams the feeder splices, generated
// once per run by the command test/tsfeed/README.md records.
//
// Generated rather than committed: a stream long
// enough to carry a window on each side of the splice is tens of megabytes, and
// `silence-check`'s own rationale is that a committed asset nothing re-derives
// is a blob again within a release. LIVE_ADOPTION_FEEDS names a pre-generated
// pair when a reader wants the encode cost out of the lane.
//
// -profile:v high -level 3.1 are pinned rather than left to x264, which picks a
// level from the resolution *and* the bitrate: unpinned, the two encodes could
// differ in a field that really is init-defining and the lane would measure the
// wrong thing. Measured on the absorbed pair: the two SPSs are byte-identical
// through the profile, the level and the resolution and divergent only inside
// the VUI's nal_hrd_parameters.
//
// The init-defining lane moves the other variable and holds the bitrate: the
// same source at 480×270 at the same rate, so its SPS differs in the frame size
// and in nothing else the comparison reads. One pair, one field each. The
// codec, rate and track-set lanes (#1648) hold both and move one thing more:
// libx265 for libx264, 50 fps for 25, or a first encode with no audio.
func adoptionEncodes(t *testing.T, want adoptionExpectation) (first, second string) {
	t.Helper()

	if pair := os.Getenv("LIVE_ADOPTION_FEEDS"); pair != "" && want.splice == spliceNone {
		paths := strings.Split(pair, ":")
		if len(paths) != 2 {
			t.Fatalf("LIVE_ADOPTION_FEEDS=%q, want two paths separated by a colon", pair)
		}
		for _, path := range paths {
			if _, err := os.Stat(path); err != nil {
				t.Fatalf("LIVE_ADOPTION_FEEDS names %s: %v", path, err)
			}
		}
		t.Logf("adoption encodes: %s and %s", paths[0], paths[1])
		return paths[0], paths[1]
	}

	// A margin over the plan, so the feeder's own plan is what ends the run
	// rather than either file running out — which would look like an input that
	// stopped rather than a lane that finished.
	seconds := int(adoptionFor().Seconds()) + 60
	dir := t.TempDir()
	encodes := []adoptionEncode{
		{size: adoptionFirstSize, bitrate: adoptionFirstBitrate, rate: 25, codec: "libx264", audio: true},
		{size: adoptionFirstSize, bitrate: adoptionSecondBitrate, rate: 25, codec: "libx264", audio: true},
	}
	switch {
	case want.spliceToAnotherResolution:
		encodes[1].size, encodes[1].bitrate = adoptionSecondSize, adoptionFirstBitrate
	case want.splice == spliceCodec:
		encodes[1].bitrate, encodes[1].codec = adoptionFirstBitrate, "libx265"
	case want.splice == spliceRate:
		encodes[1].bitrate, encodes[1].rate = adoptionFirstBitrate, 50
	case want.splice == spliceTracks:
		encodes[0].audio = false
		encodes[1].bitrate = adoptionFirstBitrate
	}
	paths := make([]string, 2)
	for i, encode := range encodes {
		paths[i] = filepath.Join(dir, fmt.Sprintf("adoption-%d-%s-%d-%d-%t.ts",
			i, encode.size, encode.bitrate, encode.rate, encode.audio))
		args := encode.args(seconds, paths[i])
		t.Logf("generating a %ds adoption encode: %+v", seconds, encode)
		if out, err := exec.Command("ffmpeg", args...).CombinedOutput(); err != nil {
			t.Fatalf("generating the %+v adoption encode: %v\n%s", encode, err, out)
		}
	}
	if want.splice == spliceRate {
		stepVideoStamps(t, paths[1], standbyClockOffset)
	}
	return paths[0], paths[1]
}

// adoptionEncode is one of the pair: the source, the encoder and what the
// lanes vary between the two.
type adoptionEncode struct {
	size    string
	bitrate int
	rate    int // frames per second, the GOP held at two seconds
	codec   string
	audio   bool
}

func (e adoptionEncode) args(seconds int, path string) []string {
	bitrate := strconv.Itoa(e.bitrate) + "k"
	gop := strconv.Itoa(2 * e.rate) // one GOP per adoptionSegment
	args := []string{"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=" + e.size + ":rate=" + strconv.Itoa(e.rate),
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-t", strconv.Itoa(seconds), "-map", "0:v"}
	if e.audio {
		args = append(args, "-map", "1:a")
	}
	// The codec by name and not through videoEncoderArgs: the whole recipe is
	// a software SPS whose VUI carries a bitrate, and a hardware encoder
	// writes a different VUI or none.
	// -pix_fmt is pinned because x264 will not hold a profile across a pixel
	// format, and the two encodes differing in their chroma format would differ
	// in a field the comparison reads (paramsets.Sampling) — an adopted change
	// dressed as an absorbed one. -level is pinned for the same class of
	// reason: x264 picks a level from the resolution *and* the bitrate, and the
	// level is in the codec string. And nal-hrd=cbr writes nothing at all
	// without -maxrate and -bufsize beside it, which is what actually puts the
	// bitrate in the SPS VUI.
	args = append(args, "-c:v", e.codec, "-pix_fmt", "yuv420p")
	if e.codec == "libx265" {
		// repeat-headers=1 because the splice lands mid-file: the parameter
		// sets have to be in band at whichever key frame follows it.
		args = append(args, "-preset", "veryfast", "-x265-params",
			"keyint="+gop+":min-keyint="+gop+":scenecut=0:open-gop=0:repeat-headers=1:"+
				"vbv-maxrate="+strconv.Itoa(e.bitrate)+":vbv-bufsize="+strconv.Itoa(2*e.bitrate)+":log-level=error")
	} else {
		args = append(args, "-profile:v", "high", "-level", "3.1", "-preset", "veryfast",
			"-g", gop, "-keyint_min", gop, "-sc_threshold", "0",
			"-x264-params", "nal-hrd=cbr", "-minrate", bitrate, "-maxrate", bitrate,
			"-bufsize", strconv.Itoa(e.bitrate*2)+"k")
	}
	args = append(args, "-b:v", bitrate)
	if e.audio {
		args = append(args, "-c:a", "aac", "-b:a", "96k")
	}
	return append(args, "-f", "mpegts", "-muxrate", "1500000", "-y", path)
}

// stepVideoStamps moves every video PES's PTS and DTS in a transport stream by
// step and leaves the audio and the PCR where they were: an encoder that
// stopped, was reconfigured and came back on a clock of its own, which is what
// a track's timeline breaking looks like at the door. A frame-rate change is
// read off the step only across such a break (classificationPolicy,
// internal/channel/stages.go), so the rate lane's second encode needs one. The
// step is standbyClockOffset for that constant's reasons: past one segment and
// the drift tolerance, short of the lead and plausibility bounds.
func stepVideoStamps(t *testing.T, path string, step time.Duration) {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	ticks := uint64(step / (time.Second / 90000))
	moved := 0
	for packet := 0; packet+188 <= len(data); packet += 188 {
		p := data[packet : packet+188]
		if p[0] != 0x47 || p[1]&0x40 == 0 {
			continue
		}
		at := 4
		switch p[3] >> 4 & 3 {
		case 0, 2:
			continue
		case 3:
			at += 1 + int(p[4])
		}
		if at+19 > len(p) || p[at] != 0 || p[at+1] != 0 || p[at+2] != 1 || p[at+3] < 0xe0 || p[at+3] > 0xef {
			continue
		}
		flags := p[at+7] >> 6
		if flags&2 != 0 {
			writeStamp(p[at+9:at+14], readStamp(p[at+9:at+14])+ticks)
		}
		if flags == 3 {
			writeStamp(p[at+14:at+19], readStamp(p[at+14:at+19])+ticks)
		}
		moved++
	}
	if moved == 0 {
		t.Fatalf("%s: no video PES header to step", path)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("stepped %d video PES headers in %s by %s", moved, path, step)
}

// readStamp is the 33-bit PTS/DTS field mediaPESPTS reads.
func readStamp(p []byte) uint64 {
	return uint64(p[0]&0x0e)<<29 | uint64(p[1])<<22 | uint64(p[2]&0xfe)<<14 | uint64(p[3])<<7 | uint64(p[4]>>1)
}

// writeStamp is readStamp's inverse, keeping the field's own prefix nibble.
func writeStamp(p []byte, v uint64) {
	v &= 1<<33 - 1
	p[0] = p[0]&0xf0 | byte(v>>29)&0x0e | 1
	p[1] = byte(v >> 22)
	p[2] = byte(v>>14)&0xfe | 1
	p[3] = byte(v >> 7)
	p[4] = byte(v<<1) | 1
}

// TestACMAFIngestHeaderChangeOpensANewConfigurationWithNoFillerGap is #1648's
// criterion 2, on the decision of 2026-11-11 (a). Sender: cmafposter
// (synthetic), the committed fixture, whose video track posts a second CMAF
// header mid-session: the same capture re-encoded at 640x360, built here, with
// its decode times carried on from where the first had reached
// (-switch-fixture). The door opens an epoch on parameter sets that differ, so
// the claim is a newest Period at the new size under a new Configuration, the
// first of its video positions directly after the old one's last, and no
// segment filled on either track across the change.
func TestACMAFIngestHeaderChangeOpensANewConfigurationWithNoFillerGap(t *testing.T) {
	t.Parallel()
	second := t.TempDir()
	small := filepath.Join(second, "small.ts")
	// ffmpeg runs in second, so the capture is named absolutely, and the dash
	// muxer writes into stream0/ but does not create it.
	capture, err := filepath.Abs(filepath.Join("..", "..", "internal", "channel", "testdata", "capture.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(second, "stream0"), 0o755); err != nil {
		t.Fatal(err)
	}
	// One GOP per 2 s fragment at 25 fps, the committed fixture's shape, and
	// the TS hop gives the 90 kHz timescale the door refuses to change.
	for _, args := range [][]string{
		{"-i", capture, "-t", "4", "-map", "0:v",
			"-c:v", "libx264", "-preset", "veryfast", "-s", "640x360", "-r", "25", "-g", "50", "-keyint_min", "50",
			"-sc_threshold", "0", "-bf", "0", "-f", "mpegts", small},
		{"-i", small, "-c", "copy", "-tag:v", "avc1", "-f", "dash", "-seg_duration", "2", "-use_template", "1",
			"-use_timeline", "0", "-init_seg_name", "stream$RepresentationID$/init.cmf",
			"-media_seg_name", "stream$RepresentationID$/$Number%04d$.cmf", filepath.Join(second, "out.mpd")},
	} {
		command := exec.Command("ffmpeg", append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...)...)
		command.Dir = second
		if out, err := command.CombinedOutput(); err != nil {
			t.Fatalf("building the second fixture: %v: %s", err, out)
		}
	}

	r := startMatrix(t, scenarioSpec{Transport: "cmaf-ingest", LossTimeout: "10s"}, "cmafposter")
	// cmafidle's derivation: waitForLive's 30 s, then eight 2 s segments.
	const switchAfter = 30*time.Second + 8*matrixSegment
	r.waitForDoor()
	r.feed = startProcess(t, "cmafposter", buildThePoster(r.Harness),
		"-url", fmt.Sprintf("http://127.0.0.1:%d%s", r.ports.CMAFIngest, matrixIngestPath),
		"-fixture", filepath.Join("..", "..", "test", "cmafposter", "testdata"),
		"-switch-fixture", second, "-switch-after", switchAfter.String())
	waitForLive(t, r.Harness, r.tracks()...)

	newest := func() (string, string, error) {
		document, status, err := r.get(r.public, r.publicBase+"/channels/ladder/dash/manifest.mpd")
		if err != nil || status != 200 {
			return "", string(document), fmt.Errorf("manifest status %d: %v", status, err)
		}
		ids := periodIDPattern.FindAllSubmatch(document, -1)
		if len(ids) == 0 {
			return "", string(document), nil
		}
		return strings.TrimPrefix(string(ids[len(ids)-1][1]), "cfg-"), newestPeriod(document), nil
	}
	var old string
	r.WaitFor(switchAfter, "real video segments and a Period before the switch", func() (bool, string, error) {
		id, period, err := newest()
		old = id
		return err == nil && id != "" && realSegments(ParseMetrics(mustScrape(t, r.Harness)), r.video) > 0, period, err
	})
	before := ParseMetrics(mustScrape(t, r.Harness))
	if strings.Contains(processText(r.feed), "second CMAF header") {
		t.Fatalf("the poster switched before the channel was producing, so the readings straddle it; "+
			"the start took longer than %s", switchAfter)
	}

	r.WaitFor(switchAfter+30*time.Second, "the poster to post the second header", func() (bool, string, error) {
		log := processText(r.feed)
		return strings.Contains(log, "second CMAF header"), log, nil
	})
	var latest string
	r.WaitFor(reconfigureFirstSegmentBound, "a newest Period at 640x360", func() (bool, string, error) {
		id, period, err := newest()
		latest = id
		return err == nil && strings.Contains(period, `width="640" height="360"`), period, err
	})
	if latest == old {
		t.Fatalf("the 640x360 Period names Configuration %s, the one in force before the header changed", old)
	}
	var positions []Position
	r.WaitFor(reconfigureFirstSegmentBound, "a video position under Configuration "+latest, func() (bool, string, error) {
		var playlist string
		var err error
		positions, playlist, err = mediaPositions(r.Harness, r.video)
		for _, position := range positions {
			if strings.Contains(position.URI, "/"+latest+"/"+r.video+"/") {
				return true, playlist, err
			}
		}
		return false, playlist, err
	})
	for i, position := range positions {
		if !strings.Contains(position.URI, "/"+latest+"/"+r.video+"/") {
			continue
		}
		if i == 0 {
			t.Fatalf("Configuration %s's first position %d heads the playlist, so the boundary is not in it",
				latest, position.Number)
		}
		if previous := positions[i-1]; previous.Gap || previous.Number != position.Number-1 {
			t.Errorf("Configuration %s opens at position %d after %d (gap %v): the header change left a hole",
				latest, position.Number, previous.Number, previous.Gap)
		}
		break
	}
	after := ParseMetrics(mustScrape(t, r.Harness))
	for _, track := range r.tracks() {
		key := fmt.Sprintf(`open_origin_segments_filled_total{channel="ladder",track=%q}`, track)
		if filled := after[key] - before[key]; filled != 0 {
			t.Errorf("%s filled %.0f segments across the header change; a new Configuration on an "+
				"unbroken timeline fills nothing", track, filled)
		}
	}
	t.Logf("Configuration %s became %s on the second header, with no filled segment", old, latest)
	r.Close()
}

// --- small helpers --------------------------------------------------------

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

// observed is a stable rendering of a sampled set, so a failure message names
// the same thing twice in a row.
func observed(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	slices.Sort(out)
	return out
}
