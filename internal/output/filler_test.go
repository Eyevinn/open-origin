package output

import (
	"bytes"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file holds the read side of a filler span to the one standard that means
// anything: the bytes a catch-up read produces are compared against bytes
// captured while the span was live, from a run that actually filled — a real
// generator, the real packager, the real writer, the real store — rather than
// against a second call to the generator, which would prove only that a pure
// function is pure.
//
// The comparison is made across two nodes, not two moments on one. The live run
// keeps its store; the read is served by a second Origin over an *empty* store
// that shares only the timeline. So "regenerated from (Configuration, grid
// instant) alone" is the literal arrangement rather than a claim about one, and
// a regeneration that quietly read a byte back from anywhere has nowhere to
// read it from.

// fillerChunk is the CMAF chunk target both the live run and the regeneration
// package at — five chunks to a 2 s segment, so the assertion below has several
// fragments to disagree in rather than one.
const fillerChunk = 500 * time.Millisecond

// iframeTrack is the derived track the fixture's v720 is packaged beside. It is
// spelt out rather than reached for through internal/iframe, so that a change to
// the suffix has to be made deliberately here too.
const iframeTrack api.TrackID = "v720-iframe"

// filledSpan is the fixture's filler span, in grid positions: [spanFrom,
// spanTo) of the Configuration originEpoch opens.
var (
	spanFrom = firstSegment
	spanTo   = firstSegment + 4
)

// slateParamSets is a real, parseable 1280x720 AVC High parameter-set pair —
// its own literal bytes rather than origin_test.go's, because the slate backend
// decodes the SPS to lay a picture on it and a fixture that only had to satisfy
// a codec-string renderer would exercise nothing but the refusal path.
var slateParamSets = api.ParamSets{
	Codec: api.CodecAVC,
	Records: [][]byte{
		{
			0x67, 0x64, 0x00, 0x1f, 0xac, 0xd9, 0x40, 0x50, 0x05, 0xbb, 0x01, 0x10,
			0x00, 0x00, 0x03, 0x00, 0x10, 0x00, 0x00, 0x03, 0x03, 0x20, 0xf1, 0x83,
			0x19, 0x60,
		},
		{0x68, 0xeb, 0xe3, 0xcb, 0x22, 0xc0},
	},
}

// filledChannel is one live run that filled: the log it wrote, the store it
// wrote into, and the generator it filled with.
type filledChannel struct {
	events    *timeline.InProcess
	segments  *store.Memory
	generator api.SlateGenerator
	grid      api.GridConfig
	track     api.TrackID

	// writer is the live run's own session, kept so a test can state a further
	// fact about the same Configuration through the path internal/packager
	// states it through rather than by editing the log behind it.
	writer *Writer
}

// fillLive drives a filler span the way internal/channel's deliverFilled drives
// one: the position is marked, the generator is asked for it one position at a
// time with the elapsed the overlay clock reads, and the units go to the same
// packager an ingested unit would.
//
// It is spelt out here rather than reached for through internal/channel because
// this package must not depend on that one, and because the four calls that
// matter — MarkFiller, PublishFiller, Generate, Push — are exactly what a
// reader needs to see to check that the read side is inverting the same thing
// the write side did.
func fillLive(t *testing.T) filledChannel {
	t.Helper()
	return fillLiveJoining(t, spanFrom)
}

// fillLiveJoining is fillLive with v720's fill starting at joined rather than
// where the span opened: another track's fill opened the span at spanFrom and
// v720 joined it later, the way internal/channel records one input of several
// going after another (dev-563, dev-566).
func fillLiveJoining(t *testing.T, joined int64) filledChannel {
	t.Helper()
	return fillLiveAnnouncing(t, joined)
}

// fillLiveAnnouncing is fillLiveJoining with further inits announced beside
// v720's and its I-frame track's, the way internal/channel announces a derived
// track: in Inits and not in Tracks.
func fillLiveAnnouncing(t *testing.T, joined int64, extra ...Init) filledChannel {
	t.Helper()

	segments := store.NewMemory(store.Options{})
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	gridConfig := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:       "ch-a",
		ConfigID:      1,
		Store:         segments,
		Timeline:      events,
		Checkpoints:   events,
		Clock:         timing.NewScriptedClock(originEpoch),
		Grid:          gridConfig,
		ChunkDuration: fillerChunk,
		Tracks:        []api.TrackID{"v720"},
		Inits: append([]Init{
			{
				Ref:  api.InitRef{Track: "v720", Version: 1, ParamSets: slateParamSets},
				Data: []byte("video-init-bytes"),
			},
			// The I-frame track the packager derives from v720 (PKG-12). It is
			// announced in Inits and not in Tracks, exactly as internal/channel
			// announces it, because Inits is what the origin narrows by the {track}
			// path parameter and what configurationOf reads a regeneration's parameter
			// sets out of.
			{
				Ref:  api.InitRef{Track: iframeTrack, Version: 1, ParamSets: slateParamSets},
				Data: []byte("iframe-init-bytes"),
			},
		}, extra...),
		Anchor: api.TimingAnchor{PTS: 0, At: originEpoch},
	})
	if err != nil {
		t.Fatalf("NewWriter: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	generator := slate.New(slate.Options{})
	fillSpanJoining(t, writer, generator, gridConfig, fillerChunk, spanFrom, joined, spanTo)

	return filledChannel{
		events: events, segments: segments, generator: generator,
		grid: gridConfig, track: "v720", writer: writer,
	}
}

// fillSpan fills [from, to) through one run's writer at one chunk cadence, the
// way internal/channel's deliverFilled does: the span is opened, each position
// is marked, generated with the elapsed the overlay clock reads, and pushed
// through the packager an ingested unit would take.
//
// Its opening row names no track, which is a row written before FillerOpened
// had the field, and is read as every track of the Configuration.
func fillSpan(t *testing.T, writer *Writer, generator api.SlateGenerator, gridConfig api.GridConfig,
	chunk time.Duration, from, to int64) {
	t.Helper()
	fillSpanJoining(t, writer, generator, gridConfig, chunk, from, from, to)
}

// fillSpanJoining fills v720 over [joined, to) of a span that opened at from.
// When joined is later, the span is opened by a fill of "a-main" — a track this
// fixture never reads — and v720 joins it with a further row, as
// internal/channel's openFillerSpan writes one. The overlay clock counts from
// the span's start for every track (dev-563), so that is the elapsed the live
// slate is generated with.
func fillSpanJoining(t *testing.T, writer *Writer, generator api.SlateGenerator, gridConfig api.GridConfig,
	chunk time.Duration, from, joined, to int64) {
	t.Helper()

	grid, err := timing.NewGrid(gridConfig, chunk)
	if err != nil {
		t.Fatalf("NewGrid: %v", err)
	}
	pack, err := packager.New(packager.Options{
		Writer: writer,
		Tracks: []packager.TrackSpec{
			{
				ID: "v720", Kind: paramsets.KindVideo,
				Timescale: timing.VideoTimescale, ParamSets: slateParamSets,
			},
			{
				ID: iframeTrack, Kind: paramsets.KindVideo, DerivedFrom: "v720",
				Timescale: timing.VideoTimescale, ParamSets: slateParamSets,
			},
		},
		Clock: timing.NewScriptedClock(originEpoch),
	})
	if err != nil {
		t.Fatalf("packager.New: %v", err)
	}

	target := api.SlateTarget{
		Track: "v720", Timescale: timing.VideoTimescale,
		Grid: gridConfig, ParamSets: slateParamSets,
	}
	anchor := timing.Anchor{PTS: 0, Timescale: timing.VideoTimescale, At: gridConfig.AvailabilityStart}

	if joined == from {
		if err := writer.PublishFiller(true, timing.InstantOfSegment(gridConfig, from)); err != nil {
			t.Fatalf("PublishFiller(open): %v", err)
		}
	} else {
		if err := writer.PublishFiller(true, timing.InstantOfSegment(gridConfig, from), "a-main"); err != nil {
			t.Fatalf("PublishFiller(open): %v", err)
		}
		if err := writer.PublishFiller(true, timing.InstantOfSegment(gridConfig, joined), "v720"); err != nil {
			t.Fatalf("PublishFiller(join): %v", err)
		}
	}
	for seg := joined; seg < to; seg++ {
		units, genErr := generator.Generate(target, api.SlateSpan{
			FirstSegment: seg, Segments: 1,
			Elapsed: timing.InstantOfSegment(gridConfig, seg).
				Sub(timing.InstantOfSegment(gridConfig, from)),
		})
		if genErr != nil {
			t.Fatalf("Generate(%d): %v", seg, genErr)
		}
		writer.MarkFiller("v720", seg)
		writer.MarkFiller(iframeTrack, seg)
		for _, unit := range units {
			if err := pack.Push(timing.GridUnit{
				Unit: unit, Grid: grid, Anchor: anchor, Segment: seg,
			}); err != nil {
				t.Fatalf("Push(%d): %v", seg, err)
			}
		}
	}
	if err := pack.Close(); err != nil {
		t.Fatalf("packager.Close: %v", err)
	}
	if err := writer.PublishFiller(false, timing.InstantOfSegment(gridConfig, to)); err != nil {
		t.Fatalf("PublishFiller(close): %v", err)
	}
}

// viewNode is the second node: an origin over an empty store, sharing only the
// log. It holds no byte of the span it is about to answer for.
func (f filledChannel) viewNode(t *testing.T) *Origin {
	t.Helper()

	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: f.events,
		Clock:    timing.NewScriptedClock(originEpoch.Add(time.Hour)),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Slate: func(api.ChannelID) SlateSource {
			return SlateSource{Generator: f.generator, Chunk: fillerChunk}
		},
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin
}

// originNode is an origin over the live run's own store, for the questions that
// are about routing rather than about regeneration.
func (f filledChannel) originNode(t *testing.T) *Origin {
	t.Helper()

	origin, err := NewOrigin(OriginOptions{
		Store:    f.segments,
		Timeline: f.events,
		Clock:    timing.NewScriptedClock(originEpoch.Add(time.Hour)),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	return origin
}

// captured is the segment as it was while the span was live, read back off the
// store the live run wrote into.
func (f filledChannel) captured(t *testing.T, seg int64) []byte {
	t.Helper()
	return f.capturedOn(t, f.track, seg)
}

// capturedOn is the same read for a named track, which the derived track needs
// and the ordinary path does not.
func (f filledChannel) capturedOn(t *testing.T, track api.TrackID, seg int64) []byte {
	t.Helper()

	reader, size, err := f.segments.Read(
		api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: track}, seg)
	if err != nil {
		t.Fatalf("the live run did not store position %d of %s: %v", seg, track, err)
	}
	body := make([]byte, size)
	if _, readErr := reader.ReadAt(body, 0); readErr != nil && readErr != io.EOF {
		t.Fatalf("reading position %d back: %v", seg, readErr)
	}
	return body
}

// TestAPastFillerSpanIsRegeneratedByteIdenticalToWhatWasServedLive is the
// claim this file exists to hold.
//
// Every byte is compared and every differing one is located rather than counted.
// There is no excused offset: a sample byte, a tfdt, a trun duration, a styp and
// a moof's sequence_number are all bytes this test fails on, by offset.
//
// The sequence numbers used to be the exception. internal/packager numbered its
// fragments with a running counter, so the field measured how much that
// fragmenter had already written rather than where the segment sat on the grid,
// and three of the four positions below came back differing in exactly those
// four bytes per fragment and nowhere else. The fourth came back identical
// because the live counter happened to line up — which is what a defect looks
// like when it is hiding until the node has been up for a different length of
// time, and why the exception could not stay. The derivation is now the grid
// position and the fragment index (packager.fragmenter.sequenceNumber), so the
// two nodes agree on the whole segment and the invariant ARC-3 states is
// unqualified.
//
// The second case is a track whose fill started after the span opened (dev-563).
// Live counts its overlay clock from the span's start, as a read does, so its
// positions are byte-identical too; and its positions before it joined were
// its ingest's, so they are 404 rather than slate (dev-566).
func TestAPastFillerSpanIsRegeneratedByteIdenticalToWhatWasServedLive(t *testing.T) {
	for _, joined := range []int64{spanFrom, spanFrom + 2} {
		t.Run("joined at span+"+decimal(joined-spanFrom), func(t *testing.T) {
			assertSpanRegeneratedIdentically(t, joined)
		})
	}
}

func assertSpanRegeneratedIdentically(t *testing.T, joined int64) {
	t.Helper()

	live := fillLiveJoining(t, joined)
	origin := live.viewNode(t)

	for seg := spanFrom; seg < joined; seg++ {
		if body, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(seg)+".m4s"); response.Code != http.StatusNotFound {
			t.Errorf("GET position %d, before v720 joined the span at %d = %d (%d bytes), want 404",
				seg, joined, response.Code, len(body))
		}
	}
	for seg := joined; seg < spanTo; seg++ {
		want := live.captured(t, seg)

		body, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(seg)+".m4s")
		if response.Code != http.StatusOK {
			t.Fatalf("GET filled position %d = %d: %s", seg, response.Code, body)
		}
		if got, want := response.Header().Get("Content-Type"), "video/mp4"; got != want {
			t.Errorf("Content-Type = %q, want %q", got, want)
		}
		if got := response.Header().Get("Content-Length"); got == "" {
			t.Error("a regenerated segment was served without a Content-Length; it is whole by construction")
		}

		assertEveryByteMatches(t, seg, want, body)
	}
}

// assertEveryByteMatches compares two encodings of one segment and names every
// byte that differs.
//
// It compares the bytes rather than decoding them, deliberately: a decode-and-
// re-encode comparison would compare mp4ff's opinion of the bytes twice and
// could agree about a segment neither node actually served.
func assertEveryByteMatches(t *testing.T, seg int64, want, got []byte) {
	t.Helper()

	if len(want) != len(got) {
		t.Fatalf("position %d: regenerated %d bytes, live was %d", seg, len(got), len(want))
	}
	if moofs := bytes.Count(want, []byte("mfhd")); moofs == 0 {
		t.Fatalf("position %d: the live segment carries no moof at all", seg)
	}

	differences := 0
	for i := range want {
		if want[i] == got[i] {
			continue
		}
		differences++
		if differences <= 8 {
			t.Errorf("position %d: byte %d differs (live %#x, regenerated %#x) — "+
				"the position was not regenerated identically",
				seg, i, want[i], got[i])
		}
	}
	if differences > 8 {
		t.Errorf("position %d: %d bytes differ in all", seg, differences)
	}
}

// TestAPositionOutsideEveryFillerSpanIsNotRegenerated is the gate on the
// projection: the archive holds real content, so a live position that has left
// this node is a 404 and never a picture invented to stand in for it.
//
// It is the assertion that would catch a regeneration keyed on "the store does
// not have it" rather than on the log — which would answer for every evicted
// position of every channel with slate.
func TestAPositionOutsideEveryFillerSpanIsNotRegenerated(t *testing.T) {
	live := fillLive(t)
	origin := live.viewNode(t)

	for _, seg := range []int64{spanFrom - 1, spanTo, spanTo + 10} {
		body, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(seg)+".m4s")
		if response.Code != http.StatusNotFound {
			t.Errorf("GET live position %d = %d (%d bytes), want 404 — only a filled position is regenerated",
				seg, response.Code, len(body))
		}
	}
}

// TestAPositionRecordedMissingIsNotRegenerated is the other half of the same
// gate, and the two spans it turns on are different in kind: a filler span is a
// fact about the *channel* and a missing span is a fact about one *track*, so
// they overlap whenever one track is being filled and another is not.
//
// Both documents advertise a recorded position as EXT-X-GAP, which tells a
// client it MUST NOT load it. Regenerating slate for it answers 200 behind that
// marker — the shape internal/packager's closeSegment records as fatal to
// hls.js — and the origin has no other way to know: the position is inside a
// span, the store has nothing, and the generator will happily draw a picture for
// any position at all. Measured live at 3,870 regenerated bytes under a marker
// on a channel whose audio was filling while its video's head was missing (dev-21).
func TestAPositionRecordedMissingIsNotRegenerated(t *testing.T) {
	live := fillLive(t)

	// One position of the span the packager never produced for this track, said
	// the way internal/packager says it: an opening row and the amendment that
	// settles the extent.
	marked := spanFrom + 1
	for _, at := range []time.Time{originEpoch, originEpoch.Add(time.Second)} {
		if err := live.writer.RecordMissing(api.SegmentsMissing{
			ConfigID: 1, Track: "v720", From: marked, To: marked + 1, Detected: at,
		}); err != nil {
			t.Fatalf("recording the missing span: %v", err)
		}
	}

	// The I-frame track records no rows of its own: its playlist reads its
	// parent's, so the parent's gap is its gap too (dev-663).
	origin := live.viewNode(t)
	for _, track := range []api.TrackID{"v720", iframeTrack} {
		body, response := get(t, origin, "/channels/ch-a/1/"+string(track)+"/"+decimal(marked)+".m4s")
		if response.Code != http.StatusNotFound || response.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("GET %s position %d = %d %q (%d bytes), want 404 no-store: it is recorded missing, so "+
				"both documents advertise it as a gap and a client is told not to load it",
				track, marked, response.Code, response.Header().Get("Cache-Control"), len(body))
		}

		// And its neighbours inside the same span still are, so this refuses a
		// position rather than the span it sits in.
		for _, seg := range []int64{spanFrom, marked + 1} {
			if _, ok := get(t, origin, "/channels/ch-a/1/"+string(track)+"/"+decimal(seg)+".m4s"); ok.Code != http.StatusOK {
				t.Errorf("GET %s filled position %d = %d, want 200 — only the recorded position is refused",
					track, seg, ok.Code)
			}
		}
	}
}

// TestARegenerationWithNoSlateSourceIs404 is the posture a node takes when it
// was not given a generator: it does not guess one, because a channel's
// appearance is the operator's and a picture chosen here would be a different
// picture from the one that went out live.
func TestARegenerationWithNoSlateSourceIs404(t *testing.T) {
	live := fillLive(t)

	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: live.events,
		Clock:    timing.NewScriptedClock(originEpoch.Add(time.Hour)),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}
	_, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(spanFrom)+".m4s")
	if response.Code != http.StatusNotFound {
		t.Errorf("GET a filled position with no slate source = %d, want 404", response.Code)
	}
}

// TestTheOverlayClockIsCountedFromTheSpanAndNotFromThePosition pins the one
// number the read side has to reconstruct rather than read.
//
// The first position of a span and every later one carry the same picture
// except for the overlay's digits, so a regeneration that passed a zero elapsed
// — or the position's own instant since the epoch — would produce a valid
// segment of the right length with the wrong clock burnt into it. This asserts
// the two are different pictures in the first place, which is what makes the
// byte comparison above able to tell them apart.
func TestTheOverlayClockIsCountedFromTheSpanAndNotFromThePosition(t *testing.T) {
	live := fillLive(t)

	first := live.captured(t, spanFrom)
	later := live.captured(t, spanTo-1)
	if bytes.Equal(first, later) {
		t.Fatal("two positions of one span carry identical bytes; the overlay clock is not in the picture, " +
			"so the byte comparison cannot see an elapsed that was reconstructed wrongly")
	}
}

// TestTheRealStoreStillAnswersToTheFillerMark is the structural assertion
// writer.go's fillerMarker needs: the interface is satisfied by a type
// assertion, so a rename on either side would otherwise turn the whole refusal
// into a silent no-op and every test above would still pass — the archive would
// simply be holding slate.
func TestTheRealStoreStillAnswersToTheFillerMark(t *testing.T) {
	session, err := store.NewMemory(store.Options{}).OpenWrite(t.Context(),
		api.WriteScope{Channel: "ch-a", ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenWrite: %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })

	if _, marks := session.(fillerMarker); !marks {
		t.Fatal("internal/store's write session no longer implements fillerMarker; " +
			"the durable tiers would hold every filled position and nothing would say so")
	}
}

// TestAFillerSpanChangesNoManifestByte is ARC-3's regenerability invariant read
// over a span that has both producers in it: a manifest is a function of (grid
// config, init segments, timeline events, interval), and a filler span adds
// rows to the events without adding anything to any of the four documents.
//
// That is the whole of "the timeline is unbroken". A filler span opens no
// Interval and closes none — internal/channel's fill.go argues why — so there
// is no period to break, no discontinuity to declare, and no EXT-X-GAP to
// advertise. Asserting it as byte equality against the same log without the two
// rows is stronger than reading the documents for the absence of a tag, because
// it also catches a renderer that started listing one position differently
// because a row it did not recognise went past.
func TestAFillerSpanChangesNoManifestByte(t *testing.T) {
	origin, written := fixture(t)
	at := "?nowMS=" + millis(originEpoch.Add(6*time.Second))

	documents := []string{
		"/channels/ch-a/dash/manifest.mpd",
		"/channels/ch-a/dash/timeline.mpd",
		"/channels/ch-a/hls/index.m3u8",
		"/channels/ch-a/hls/v720.m3u8",
	}
	before := make(map[string][]byte, len(documents))
	for _, document := range documents {
		body, response := get(t, origin, document+at)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", document, response.Code, body)
		}
		before[document] = body
	}

	grid := api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		AvailabilityStart: timing.Epoch(),
	}
	if err := written.writer.PublishFiller(true, timing.InstantOfSegment(grid, firstSegment+1)); err != nil {
		t.Fatalf("PublishFiller(open): %v", err)
	}
	if err := written.writer.PublishFiller(false, timing.InstantOfSegment(grid, firstSegment+2)); err != nil {
		t.Fatalf("PublishFiller(close): %v", err)
	}

	// The rows are in the log the manifests are projected from, or the equality
	// below would hold for the reason that nothing happened.
	events, err := written.events.QueryChannel("ch-a", time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	rows := 0
	for _, event := range events {
		if api.KindOf(event.Type()) == api.KindFiller {
			rows++
		}
	}
	if rows != 2 {
		t.Fatalf("the log carries %d filler rows, want 2", rows)
	}

	for _, document := range documents {
		body, response := get(t, origin, document+at)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s after the span = %d: %s", document, response.Code, body)
		}
		if !bytes.Equal(body, before[document]) {
			t.Errorf("%s changed when a filler span was recorded:\n--- before\n%s\n--- after\n%s",
				document, before[document], body)
		}
	}
}
