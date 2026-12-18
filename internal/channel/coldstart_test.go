package channel

import (
	"bytes"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// GEN-5 read as tests. Every one of them runs the real Sink over a channel
// nothing ever feeds, so what is asserted is what an operator gets from a node
// started before its encoders: a Configuration nobody described, slate going out
// under it, and the two ways real media can arrive afterwards.
//
// The one test that is not about cold start is the last, and it is the most
// important of them: a channel that declared nothing still fails by name. That
// is the contract README's Quickstart argues, and the whole of this change is
// that a channel which wrote its ladder down is no longer that channel.

// declaredFormatTracks is the two-track fixture with its format declared: the
// coded size a rendition's parameter sets are synthesised from, and the channel
// count an audio track's are.
func declaredFormatTracks() []trackSpec {
	return []trackSpec{
		{id: "v720", kind: kindOf("video"), timescale: timing.VideoTimescale,
			bandwidth: 4_000_000, width: 1280, height: 720},
		{id: "a-main", kind: kindOf("audio"), timescale: timing.AudioTimescale,
			bandwidth: 128_000, channels: 2},
	}
}

// declaring is the sink declaration these tests run under: the filler policy and
// the generator #7 already needs, plus the format that makes this channel one
// that may open a Configuration before its first ingest.
func declaring(o *SinkOptions) {
	filled(o)
	o.Tracks = declaredFormatTracks()
	o.FrameRate = api.Rational{Num: 25, Den: 1}
}

// startDeclaredOn is startLadderWith over a store and timeline the caller keeps,
// which is what the restart test needs and what nothing else in this package
// hands out.
func startDeclaredOn(t *testing.T, segments *store.Memory, events *timeline.InProcess,
	adjust func(*SinkOptions)) *starvedRun {

	t.Helper()
	return startDeclaredAtOn(t, sinkEpoch, segments, events, adjust)
}

// startDeclaredAtOn is startDeclaredOn with the instant the process starts at
// stated, which is the one variable a cold start's own arithmetic turns on:
// ADR-0002 snaps the anchor down to the grid boundary containing it, so how far
// into a position the channel opens decides how much of that position has
// already elapsed by the time anything fills it.
func startDeclaredAtOn(t *testing.T, at time.Time, segments *store.Memory,
	events *timeline.InProcess, adjust func(*SinkOptions)) *starvedRun {

	t.Helper()

	clock := timing.NewScriptedClock(at)
	states := &recordingStates{clk: clock}

	options := sinkOptions(segments, events, at)
	options.Clock = clock
	options.Report = states
	declaring(&options)
	adjust(&options)

	run := &starvedRun{
		states:   states,
		events:   events,
		segments: segments,
		clock:    clock,
		in:       make(chan api.MediaUnit),
		said:     make(chan api.SourceEvent),
		drained:  make(chan error, 1),
	}
	sink := NewSink(options)
	run.sink, run.t = sink, t
	go func() { run.drained <- sink.Drain(t.Context(), run.in, run.said) }()
	return run
}

// startDeclared is the ordinary case: a declaring channel over a fresh store and
// timeline, fed by nobody.
func startDeclared(t *testing.T) *starvedRun {
	t.Helper()

	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	return startDeclaredOn(t, store.NewMemory(store.Options{}), events, func(*SinkOptions) {})
}

// TestADeclaringChannelIsOnAirWithinTenSecondsOfStart is GEN-5's first
// criterion, measured rather than asserted: ready and serving conformant DASH
// and HLS inside ten seconds of a start with no feed, and no start-deadline
// failure by name.
//
// Three things are separately true and each of them fails on its own. The
// channel is *ready*, which here means it opened a Configuration and reported
// the state it is actually in — FILLER from its first row, never LIVE, because
// nothing real has ever arrived. It is *serving*, which is a completed segment
// in the store for every declared track and not merely a Configuration that
// exists. And both documents render over what it wrote, with no EXT-X-GAP and
// every position they advertise answering 200 — which is the only form of
// "conformant" a unit test can hold, and the form the conformance oracles in
// #11 then run against the same bytes.
func TestADeclaringChannelIsOnAirWithinTenSecondsOfStart(t *testing.T) {
	t.Parallel()
	const deadline = 10 * time.Second

	watch := &freshnessWatch{produced: map[api.TrackID][]time.Time{}}
	run := startDeclaredOn(t, store.NewMemory(store.Options{}), newEvents(t), func(o *SinkOptions) {
		watch.Reporter = o.Report
		o.Report = watch
	})

	run.starve(deadline)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain returned %v for a channel that declared its format and was never fed; "+
			"the start deadline's failure by name is what this change replaces", err)
	}

	if len(run.states.states) == 0 || run.states.states[0] != monitor.ChannelFiller {
		t.Fatalf("the channel opened in %v, want %s first: it is producing, so it is not "+
			"STOPPED, and nothing real has arrived, so it is not LIVE",
			run.states.states, monitor.ChannelFiller)
	}
	for _, state := range run.states.states {
		if state == monitor.ChannelLive {
			t.Errorf("a channel that has never been fed reported %s; states: %v",
				monitor.ChannelLive, run.states.states)
			break
		}
	}

	for _, track := range []api.TrackID{"v720", "a-main"} {
		produced := watch.produced[track]
		if len(produced) == 0 {
			t.Errorf("track %s completed no segment within %s of a start with no feed", track, deadline)
			continue
		}
		if late := produced[0].Sub(sinkEpoch); late > deadline {
			t.Errorf("track %s served its first segment %s after start, want within %s",
				track, late, deadline)
		}
	}

	// Where the Configuration's numbering takes over: the position the channel
	// started in, and not the grid's origin. The anchor a cold start publishes is
	// the identity map, which makes pinning it at availabilityStartTime look
	// harmless — and a Configuration that took its numbering over in 1970 would
	// render a DASH Period fifty-five years long and floor an HLS playlist half a
	// century of positions below the first segment that exists.
	configs := configurations(t, run)
	if len(configs) != 1 {
		t.Fatalf("a channel with no feed opened %d Configurations, want 1", len(configs))
	}
	handover, anchored := timing.AnchoredAt(channelEvents(t, run.events), configs[0].ConfigID, ladderGrid())
	if !anchored {
		t.Fatal("the synthesised Configuration opened no Interval, so nothing says where its " +
			"numbering takes over")
	}
	if started := timing.SegmentAt(ladderGrid(), sinkEpoch); handover < started {
		t.Errorf("the Configuration's numbering takes over at position %d, before the channel "+
			"started at %d", handover, started)
	}

	// The documents, which is where "serving" is actually stated.
	origin := originOver(t, run)
	nowMS := decimal(run.clock.Now().UnixMilli())
	manifest := fetch(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+nowMS)
	for _, track := range []api.TrackID{"v720", "a-main"} {
		if !bytes.Contains(manifest, []byte(string(track))) {
			t.Errorf("the MPD does not address track %s:\n%s", track, manifest)
		}
		playlist := fetch(t, origin, "/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+nowMS)
		if bytes.Contains(playlist, []byte("#EXT-X-GAP")) {
			t.Errorf("%s's media playlist carries EXT-X-GAP on a cold start:\n%s", track, playlist)
		}
		// What the playlist advertises, and not what the store happens to hold:
		// the two came apart on a real node, and it was the advertised set that
		// carried a position nothing had written (#23).
		for seg := range advertisedGapModes(string(playlist)) {
			fetch(t, origin, "/channels/ch-a/1/"+string(track)+"/"+decimal(seg)+".m4s")
		}
	}
}

// restartInstantAfter is when the run that follows this one starts, and the reason
// these two tests state it instead of starting both runs at sinkEpoch is that
// the projection they are about is asked a question with an instant in it.
// Sink.nextConfigID reads api.TimingLockAt(events, Clock.Now()), which considers
// only the rows dated at or before that instant — so a second run whose clock
// begins where the first one's did is asking what the log held *before the first
// run ran*, and the answer it deserves is "nothing". A real restart cannot ask
// that; a scripted clock rewound to the same epoch can.
//
// Measured, because it is not hypothetical and it was not rare. Both runs
// normally open their Configuration at sinkEpoch+5s, so the whole thing rested
// on eventsBefore including a row dated exactly *at* the instant asked about.
// When the first run's fill slipped one poll — 6s instead of 5s, which is what
// contention does to a scripted tick — its ConfigurationOpened was in the second
// run's future and invisible to it, and the second run minted ConfigID 1 over
// the first: 5 failures in 1000 `-race` runs on 2026-09-04, every one of them
// "both runs opened Configuration 1" with the rows arriving 4s/5s and 5s/6s.
//
// A segment of downtime rather than none, because a restart takes time and
// because zero would leave the two runs separated by nothing but that tie-break.
func restartInstantAfter(run *starvedRun) time.Time {
	return run.clock.Now().Add(sinkSegment)
}

// TestTheDeclaredConfigurationIsTheSameOneAfterARestart is GEN-5's stability
// criterion, and it is the one that makes a synthesised Configuration safe to
// serve at all.
//
// A Configuration derived from a declaration is derived from a file that does
// not change when the process does, so a restart has to land in the same
// namespace with the same init rather than mint a new one — a player holding a
// manifest across a supervisor blip would otherwise be handed a new Period, a
// new init and a new storage prefix for a channel whose configuration nobody
// touched. The projection ADR-0004 already runs is what reaches that conclusion:
// it compares the grid, the track set and the records, and all three are pure
// functions of the declaration.
func TestTheDeclaredConfigurationIsTheSameOneAfterARestart(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newEvents(t)

	first := startDeclaredOn(t, segments, events, func(*SinkOptions) {})
	first.starve(3 * sinkSegment)
	if err := first.stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	before := readInit(t, segments, "v720")

	second := startDeclaredAtOn(t, restartInstantAfter(first), segments, events, func(*SinkOptions) {})
	second.starve(3 * sinkSegment)
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}

	configs := configurations(t, second)
	if len(configs) != 2 {
		t.Fatalf("two runs of one declared channel recorded %d ConfigurationOpened rows, want 2",
			len(configs))
	}
	if configs[0].ConfigID != configs[1].ConfigID {
		t.Errorf("the second run opened Configuration %d and the first opened %d; a restart of a "+
			"channel nobody edited must reuse the namespace (ADR-0004)",
			configs[1].ConfigID, configs[0].ConfigID)
	}
	if after := readInit(t, segments, "v720"); !bytes.Equal(before, after) {
		t.Errorf("the init v720 was restarted under is %d bytes and the first run's was %d; a "+
			"synthesised Configuration that moved across a restart would re-initialise every player",
			len(after), len(before))
	}
}

// TestARestartWithAnEditedDeclarationMintsANewConfiguration is the negative
// half of the test above, and it is what makes that test mean anything.
//
// "A restart reuses the namespace" is only a claim about restarts if something
// stops it being a claim about everything: a projection that answered "the same
// Configuration" unconditionally would pass the test above while writing an
// edited channel's media into a namespace whose stored init and published grid
// describe the channel before the edit. So the same two runs are repeated here
// with one field of the declaration changed between them — the segment duration,
// which is the grid itself (TIME-1) — and the projection has to reach the
// opposite answer: a new ConfigID, and a new Interval opened under it.
//
// The edit is a *grid* edit rather than a coded-size one on purpose. ADR-0004's
// comparison has three arms — grid, track set, parameter sets — and a resolution
// change only exercises the third, which
// TestMediaInAnotherFormatIsACleanConfigurationBoundary already covers from the
// media side. A segment-duration change is the arm no other test in this package
// reaches, and it is the one an operator is most likely to type: it renumbers
// every position, so a namespace silently reused across it would leave the
// previous run's segments addressable under numbers that now mean a different
// span of wall-clock time.
//
// It is a unit test rather than a live one because the fact it pins is a
// property of the *projection*, and the projection can only decide anything when
// it has a log to read. In the standalone profile the timeline is in-process
// (internal/timeline's InProcess), so a real restarted node projects an empty
// log and answers ConfigID 1 whatever the operator edited — the shared events
// here are the durable log HA-1's cluster profile configures, and the contract
// this states is the one that holds the moment there is a database behind it.
// Section 8.11 of docs/developer-guide.md states both halves.
func TestARestartWithAnEditedDeclarationMintsANewConfiguration(t *testing.T) {
	t.Parallel()
	segments, events := store.NewMemory(store.Options{}), newEvents(t)

	first := startDeclaredOn(t, segments, events, func(*SinkOptions) {})
	first.starve(3 * sinkSegment)
	if err := first.stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}

	edited := func(o *SinkOptions) { o.SegmentDuration = 2 * sinkSegment }
	second := startDeclaredAtOn(t, restartInstantAfter(first), segments, events, edited)
	second.starve(3 * sinkSegment)
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}

	configs := configurations(t, second)
	if len(configs) != 2 {
		t.Fatalf("two runs of one edited channel recorded %d ConfigurationOpened rows, want 2",
			len(configs))
	}
	if configs[1].ConfigID == configs[0].ConfigID {
		t.Fatalf("both runs opened Configuration %d; an edited segment duration renumbers every "+
			"position, so reusing the namespace writes the new grid over the old one (ADR-0004)",
			configs[1].ConfigID)
	}
	if configs[1].Grid.SegmentDuration == configs[0].Grid.SegmentDuration {
		t.Errorf("the second run published segment duration %d, the same as the first; the "+
			"ConfigID moved but the grid under it did not",
			configs[1].Grid.SegmentDuration)
	}

	// And an Interval under the new ConfigID, because a Configuration nothing
	// opened an Interval on is a namespace with no anchor — a Period the
	// renderers would truncate away, which would make the new ConfigID above a
	// number that changed and nothing else.
	opened := false
	for _, event := range channelEvents(t, second.events) {
		if interval, ok := event.(api.IntervalOpened); ok && interval.ConfigID == configs[1].ConfigID {
			opened = true
		}
	}
	if !opened {
		t.Errorf("Configuration %d opened no Interval; the edited grid has no anchor to place a "+
			"Period or floor a playlist at", configs[1].ConfigID)
	}
}

// TestMediaMatchingTheDeclaredFormatIsAdoptedWithNoConfigurationChange is
// GEN-5's third criterion. The encoder finally starts, sends exactly the format
// the channel declared, and nothing about the Configuration moves: one ConfigID,
// one init, one Period.
//
// "Matching" is byte-identical parameter sets, which is what an init is built
// from and therefore the only definition under which the criterion's own words
// — the init segment is unchanged — can be true.
func TestMediaMatchingTheDeclaredFormatIsAdoptedWithNoConfigurationChange(t *testing.T) {
	t.Parallel()
	run := startDeclared(t)
	run.starve(fillTimeout + 2*sinkSegment)

	if !run.states.sawState(monitor.ChannelFiller) {
		t.Fatalf("the declared channel never reached FILLER; states: %v", run.states.states)
	}
	before := readInit(t, run.segments, "v720")

	run.feedUnits(declaredFeed(t, run.clock.Now(), synthesisedSets(t)))
	run.starve(fillHysteresis + 3*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if configs := configurations(t, run); len(configs) != 1 {
		t.Errorf("media in the declared format opened %d Configurations, want 1: it is the "+
			"format the channel is already serving under", len(configs))
	}
	if after := readInit(t, run.segments, "v720"); !bytes.Equal(before, after) {
		t.Errorf("v720's init changed when media in the declared format arrived (%d bytes, was %d)",
			len(after), len(before))
	}
	if _, err := run.segments.ReadInit(coldRef("v720"), firstInitVersion+1); err == nil {
		t.Error("a second init was stored for v720; a player crossing from slate to the real feed " +
			"would have to load it")
	}
	if !run.states.recoveredTo(monitor.ChannelLive) {
		t.Errorf("the channel never returned to %s after its feed arrived; states: %v",
			monitor.ChannelLive, run.states.states)
	}
}

// TestMediaInAnotherFormatIsACleanConfigurationBoundary is GEN-5's fourth
// criterion, and the one that keeps the third honest. An encoder that sends
// something other than what was declared is not a mistake to be papered over: it
// is a Configuration boundary, and it has to be the ordinary one — a new
// ConfigID, a new init stored under it, and a configuration row on the timeline
// — rather than real media written under an init that does not describe it.
func TestMediaInAnotherFormatIsACleanConfigurationBoundary(t *testing.T) {
	t.Parallel()
	run := startDeclared(t)
	run.starve(fillTimeout + 2*sinkSegment)

	declared := readInit(t, run.segments, "v720")

	// 1080p and an ASC of its own: nothing this channel declared.
	run.feedUnits(declaredFeed(t, run.clock.Now(), api.ParamSets{
		Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS},
	}))
	run.starve(fillHysteresis + 3*sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	configs := configurations(t, run)
	if len(configs) != 2 {
		t.Fatalf("media in another format opened %d Configurations, want 2", len(configs))
	}
	if configs[1].ConfigID == configs[0].ConfigID {
		t.Errorf("both Configurations are %d; a format change is a new namespace", configs[1].ConfigID)
	}

	adopted, err := run.segments.ReadInit(api.TrackRef{
		Channel: "ch-a", ConfigID: configs[1].ConfigID, Track: "v720",
	}, firstInitVersion)
	if err != nil {
		t.Fatalf("the adopted Configuration stored no init for v720: %v", err)
	}
	if bytes.Equal(adopted, declared) {
		t.Error("the adopted Configuration's init is the declared one, so the real media is " +
			"described by parameter sets it did not send")
	}
	for _, seg := range run.segments.SegmentNumbers(api.TrackRef{
		Channel: "ch-a", ConfigID: configs[1].ConfigID, Track: "v720",
	}) {
		if instant := timing.InstantOfSegment(ladderGrid(), seg); instant.Before(configs[1].Opened) {
			t.Errorf("the adopted Configuration holds position %d, which is before its own "+
				"boundary at %s", seg, configs[1].Opened)
		}
	}
}

// TestAChannelThatDeclaredNothingStillFailsByName is the criterion that says
// what has *not* changed, and it is deliberately the same channel as the tests
// above with one field removed.
//
// The generator and the filler policy are still there, so what decides is the
// declaration and nothing else: a channel relying on discovery is a channel
// nobody has told what ladder it would be serving, and going on air with one
// would be exactly what README's Quickstart refuses.
func TestAChannelThatDeclaredNothingStillFailsByName(t *testing.T) {
	t.Parallel()
	run := startDeclaredOn(t, store.NewMemory(store.Options{}), newEvents(t), func(o *SinkOptions) {
		o.FrameRate = api.Rational{}
	})

	run.starve(4 * defaultStartGrace(sinkSegment))
	err := run.stop()

	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v for a channel that declared no format, want "+
			"hub.ErrPermanentDefect: the start deadline is unchanged for it", err)
	}
	for _, want := range []string{"v720", "a-main", "no input at"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason %q does not mention %q", err, want)
		}
	}
	if len(run.states.states) != 0 {
		t.Errorf("a channel that declared nothing reported %v; it opened no Configuration at all",
			run.states.states)
	}
}

// TestAColdStartedChannelServesEveryPositionItAdvertisedFromTheFirstRow is the
// same criterion read the way a client reads it: from before the first playlist
// exists, fetching each row the instant it appears.
//
// A cold-started channel advertised its very first position and answered 404
// for it, on both tracks together and still three seconds later, so it was
// never a live-edge race (#23). What it was is the two ends of one run
// disagreeing: both documents floor a Configuration's run at its handover, and
// the watermark it seeds there says so, while the fill took over at the
// position the *clock* was in — so however much of the handover position had
// already elapsed when the fill first ran was a position advertised and
// written by nobody.
//
// The offsets sweep one whole grid position, because that is the variable: at
// none of them may the channel advertise a position it will not serve. The
// polling is what makes it an assertion rather than an observation — a document
// read once at the end of the run cannot see a row that was advertised, was a
// 404, and then had a later position written above it.
func TestAColdStartedChannelServesEveryPositionItAdvertisedFromTheFirstRow(t *testing.T) {
	t.Parallel()
	offsets := []time.Duration{
		0,
		sinkSegment / 5,
		sinkSegment / 2,
		sinkSegment - sinkSegment/5,
		sinkSegment - time.Millisecond,
	}
	for _, offset := range offsets {
		t.Run(offset.String(), func(t *testing.T) {
			run := startDeclaredAtOn(t, sinkEpoch.Add(offset),
				store.NewMemory(store.Options{}), newEvents(t), func(*SinkOptions) {})
			origin := originOver(t, run)

			// Every position each track has ever named, and the poll it was
			// first named at. Polling begins before the channel has opened a
			// Configuration at all, which is where #23's reproduction began.
			advertised := map[api.TrackID]map[int64]bool{}
			for _, track := range []api.TrackID{"v720", "a-main"} {
				advertised[track] = map[int64]bool{}
			}

			const watch = 16 * time.Second
			for elapsed := time.Duration(0); elapsed < watch; elapsed += pollStep {
				run.starve(pollStep)
				nowMS := decimal(run.clock.Now().UnixMilli())
				for _, track := range []api.TrackID{"v720", "a-main"} {
					body, code := probePlaylist(origin, track, nowMS)
					if code != http.StatusOK {
						// Before the Configuration exists there is no document
						// to read, which is a channel starting and not a fault.
						continue
					}
					for seg := range advertisedGapModes(body) {
						if advertised[track][seg] {
							continue
						}
						advertised[track][seg] = true
						if got := probeCode(t, origin, track, seg); got != http.StatusOK {
							t.Errorf("%s advertised position %d and the origin answered %d for it "+
								"the instant it appeared", track, seg, got)
						}
					}
				}
			}
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			for _, track := range []api.TrackID{"v720", "a-main"} {
				if len(advertised[track]) == 0 {
					t.Fatalf("%s advertised no position at all in %s of a cold start", track, watch)
				}
				// And still, which is what says the 404 was never the live edge.
				for seg := range advertised[track] {
					if got := probeCode(t, origin, track, seg); got != http.StatusOK {
						t.Errorf("%s position %d was advertised and answers %d after the run",
							track, seg, got)
					}
				}
			}
		})
	}
}

// TestTheJoinToAnAdoptedEncoderServesEveryPositionItAdvertises is #231, which
// is the test above one Configuration boundary later and was reached by the
// same kind of probe.
//
// A cold-started channel that adopts the encoder joining it gains a second
// EXT-X-MAP and an EXT-X-DISCONTINUITY, and the first position under the new
// Configuration was advertised and never served: measured over CMAF-Ingest,
// eRTMP and UDP alike, it answered 404 from the instant the EXT-X-MAP moved
// until it aged out of a sixty-second window — so it stopped being advertised
// by rolling out rather than by arriving.
//
// The segment existed the whole time, under the *previous* Configuration's
// namespace. The fill wrote the cell the joining encoder's first unit arrived
// in, "the slot the fill won stays won" (fill.go) drops the encoder's own units
// for that cell, and the new Configuration's handover landed on it anyway — so
// the playlist pointed a client at a position that the rule making the position
// the fill's guaranteed nobody would ever write there. handoverFloor now clears
// every position the generator won, which is where ADR-0004's "a Configuration's
// content is [handover, next handover)" was being broken.
//
// Both tracks, because a handover is one position for the whole channel, and
// every position either playlist ever named rather than only the boundary: an
// assertion narrow enough to name the boundary would pass over a fix that moved
// the hole rather than closed it.
func TestTheJoinToAnAdoptedEncoderServesEveryPositionItAdvertises(t *testing.T) {
	t.Parallel()
	run := startDeclaredOn(t, store.NewMemory(store.Options{}), newEvents(t), func(*SinkOptions) {})
	origin := originOver(t, run)
	run.starve(fillTimeout + 2*sinkSegment)

	// 1080p and an ASC of its own, which is the join that opens a Configuration
	// — TestMediaInAnotherFormatIsACleanConfigurationBoundary's feed, read here
	// for what the documents do about it rather than for the boundary itself.
	run.feedUnits(declaredFeed(t, run.clock.Now(), api.ParamSets{
		Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS},
	}))

	advertised := map[string]bool{}
	const watch = 20 * time.Second
	for elapsed := time.Duration(0); elapsed < watch; elapsed += pollStep {
		run.starve(pollStep)
		nowMS := decimal(run.clock.Now().UnixMilli())
		for _, track := range []api.TrackID{"v720", "a-main"} {
			body, code := probePlaylist(origin, track, nowMS)
			if code != http.StatusOK {
				continue
			}
			for _, uri := range listedSegmentURIs(body) {
				advertised[uri] = true
			}
		}
	}
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	if configs := configurations(t, run); len(configs) != 2 {
		t.Fatalf("the join opened %d Configurations, want 2: with one there is no boundary here "+
			"and this test measured nothing", len(configs))
	}
	// The adopted Configuration is still FILLER for the hysteresis the cold
	// start's fill carries across the join, but its media is flowing, so no span
	// opens for it: that outage already has one, under the Configuration it ran
	// under. The live cold-start lane read a second, empty span here (#279).
	opened, closed := fillerSpans(t, run)
	for i := range min(len(opened), len(closed)) {
		if opened[i].ConfigID == 2 && closed[i].To.Equal(opened[i].From) {
			t.Errorf("the join wrote an empty filler span at %s under the Configuration the "+
				"encoder opened; the cold start's span is the outage's only one",
				opened[i].From.Sub(sinkEpoch))
		}
	}
	crossed := false
	for uri := range advertised {
		crossed = crossed || strings.HasPrefix(uri, "../2/")
	}
	if !crossed {
		t.Fatal("no playlist ever named a position under the adopted Configuration, so the " +
			"window never reached the boundary this test is about")
	}

	// After the run rather than the instant each row appeared, which is the one
	// difference from the test above. The origin serves a position whose segment
	// is still open by handing over the bytes and blocking for the rest (OUT-7),
	// and on a scripted clock nothing is left to advance it — so a live edge
	// probed in the loop is a deadlock rather than a status. The defect this
	// guards against is not a live-edge race in any case: the position stayed
	// unfetchable for a whole window.
	for _, uri := range slices.Sorted(maps.Keys(advertised)) {
		if got := probeURI(origin, uri); got != http.StatusOK {
			t.Errorf("the playlist advertised %s and the origin answers %d for it; the bytes for "+
				"that position are under the Configuration the playlist did not name", uri, got)
		}
	}
}

// TestAJoinWhoseAudioArrivesAfterItsVideoIsStillOneSpan is #314: the test
// above, with a tick landing between the joining encoder's first video unit and
// its first audio unit.
//
// A muxer interleaves by decode time, and a reordered feed's video decodes up
// to its reorder depth ahead of the audio it presents with, so the video that
// opens the new Configuration reaches the sink before any audio does, and the
// commit that video makes widens the gap (9 ms in the instrumented eRTMP run
// that confirmed the cause). A tick inside
// that window found audio still covered by the cold start's fill and not
// flowing, and took it for dead air under the Configuration the feed had just
// opened. Measured on the live cold-start lane, 4 of 25 B-frame runs, in two
// shapes:
//   - the handover still ahead of the clock: holdFillerSpan opened a span on it,
//     and the span closed empty when the hysteresis released the fill;
//   - the clock already in the handover position: the fill wrote audio slate
//     into it, and the encoder's own audio for it was dropped as the fill's.
//
// Both are a second span for an outage that ended when this feed arrived.
func TestAJoinWhoseAudioArrivesAfterItsVideoIsStillOneSpan(t *testing.T) {
	t.Parallel()
	for _, shape := range []struct {
		name string
		// start is where the process starts on the grid, which places the
		// ticks against the grid's boundaries; lead is how far past the last
		// tick the encoder's video arrives.
		start, lead time.Duration
	}{
		// Ticks on the boundaries: every position is filled at its first
		// instant, so the handover is the position after the clock's.
		{"the handover is ahead of the clock", 0, 0},
		// Ticks half a second off the boundaries: the video arrives just
		// past a boundary the fill has not reached yet, so the handover is
		// the position the clock is in.
		{"the clock is in the handover position", 1500 * time.Millisecond, 600 * time.Millisecond},
	} {
		t.Run(shape.name, func(t *testing.T) {
			run := startDeclaredAtOn(t, sinkEpoch.Add(shape.start), store.NewMemory(store.Options{}),
				newEvents(t), func(*SinkOptions) {})
			run.starve(fillTimeout + 2*sinkSegment)
			run.clock.Advance(shape.lead)

			var video, audio []api.MediaUnit
			for _, unit := range declaredFeed(t, run.clock.Now(), api.ParamSets{
				Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS},
			}) {
				if unit.TrackID == "v720" {
					video = append(video, unit)
				} else {
					audio = append(audio, unit)
				}
			}
			run.feedUnits(video[:3])
			run.starve(pollStep)
			run.feedUnits(append(audio, video[3:]...))
			// Inside the feed's four seconds, and stopped there: the drain closes
			// whatever span is open, and a fixture that ran out would be a real
			// outage with a span of its own.
			run.starve(sinkSegment)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			if configs := configurations(t, run); len(configs) != 2 {
				t.Fatalf("the join opened %d Configurations, want 2: with one there is no "+
					"boundary here and this test measured nothing", len(configs))
			}
			opened, closed := fillerSpans(t, run)
			if len(opened) != 1 || len(closed) != 1 {
				for _, span := range opened {
					t.Logf("filler.opened under Configuration %d at %s",
						span.ConfigID, span.From.Sub(sinkEpoch))
				}
				for _, span := range closed {
					t.Logf("filler.closed under Configuration %d at %s",
						span.ConfigID, span.To.Sub(sinkEpoch))
				}
				t.Errorf("%d filler.opened and %d filler.closed records, want one of each: the "+
					"cold start is one span, and the audio its encoder sends a tick after "+
					"its video is not a second outage", len(opened), len(closed))
			}
		})
	}
}

// TestAJoinThatBringsNoAudioIsFilledFromItsHandover is the bound on the test
// above: the handover position is the one a lagging track is waited for, and a
// feed that really came back without its audio has that position, and every one
// after it, filled.
func TestAJoinThatBringsNoAudioIsFilledFromItsHandover(t *testing.T) {
	t.Parallel()
	run := startDeclared(t)
	run.starve(fillTimeout + 2*sinkSegment)

	var video []api.MediaUnit
	for _, unit := range declaredFeed(t, run.clock.Now(), api.ParamSets{
		Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS},
	}) {
		if unit.TrackID == "v720" {
			video = append(video, unit)
		}
	}
	run.feedUnits(video)
	// To the end of the feed's four seconds, which is the tick the clock leaves the
	// handover position on while the video is still flowing.
	run.starve(2 * sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	configs := configurations(t, run)
	if len(configs) != 2 {
		t.Fatalf("the join opened %d Configurations, want 2", len(configs))
	}
	handover, anchored := timing.AnchoredAt(channelEvents(t, run.events), configs[1].ConfigID, ladderGrid())
	if !anchored {
		t.Fatal("the adopted Configuration opened no Interval, so nothing says where its numbering takes over")
	}
	edge := timing.SegmentAt(ladderGrid(), run.clock.Now())
	for at := handover; at < edge; at++ {
		if !slices.Contains(run.states.filled["a-main"], at) {
			t.Errorf("audio position %d was not filled under the adopted Configuration (handover %d, "+
				"clock in %d); filled: %v", at, handover, edge, run.states.filled["a-main"])
		}
	}
}

// TestAHandoverNothingIsArrivingOnIsFilledOnTheFirstTick is the other half of
// that wait: it is for a feed that is arriving. A Configuration nothing is
// arriving on — a cold start's own — has the position the clock is in filled on
// the first pass after it opens, as every pass does (fill.go).
//
// The Configuration opens on the first poll a loss timeout (two positions) after
// the sink reads its start, so it opens as far into its handover position as the
// start was into its own. Half a second in leaves the next poll, a pollStep
// later, still inside it; a second and a half in puts it past.
//
// The sink reads that start off the clock when its loop first asks for a
// ticker, so the clock waits for that before it moves (#1775): a step taken
// first is a start one pollStep later than the one this test names.
func TestAHandoverNothingIsArrivingOnIsFilledOnTheFirstTick(t *testing.T) {
	t.Parallel()
	run := startDeclaredAtOn(t, sinkEpoch.Add(500*time.Millisecond), store.NewMemory(store.Options{}),
		newEvents(t), func(*SinkOptions) {})
	if !awaitPoll(t, run.clock, run.drained) {
		t.Fatal("the sink asked for no ticker before the test's deadline")
	}
	for range 20 {
		if len(configurations(t, run)) > 0 {
			break
		}
		run.starve(pollStep)
	}
	run.starve(pollStep)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	configs := configurations(t, run)
	if len(configs) != 1 {
		t.Fatalf("the cold start opened %d Configurations, want 1", len(configs))
	}
	handover, anchored := timing.AnchoredAt(channelEvents(t, run.events), configs[0].ConfigID, ladderGrid())
	if !anchored {
		t.Fatal("the cold start's Configuration opened no Interval, so nothing says where its numbering takes over")
	}
	if edge := timing.SegmentAt(ladderGrid(), run.clock.Now()); edge != handover {
		t.Fatalf("the tick after the Configuration opened is in position %d, not its handover %d, so "+
			"this test measured nothing", edge, handover)
	}
	for _, track := range []api.TrackID{"v720", "a-main"} {
		if !slices.Contains(run.states.filled[track], handover) {
			t.Errorf("%s: the handover position %d was not filled on the first tick after the "+
				"Configuration opened; filled: %v", track, handover, run.states.filled[track])
		}
	}
}

// --- helpers -----------------------------------------------------------------

// listedSegmentURIs is the segment URIs a media playlist names, as it spells
// them: relative, and carrying the configID whose namespace holds the bytes
// (ARC-1). Reading the rows rather than recomputing them is what lets a caller
// ask whether the document addressed a position under the right Configuration
// at all — advertisedGapModes keeps only the position, which is the half of the
// URI that was never in doubt.
func listedSegmentURIs(playlist string) []string {
	var out []string
	for _, line := range strings.Split(playlist, "\n") {
		if strings.HasPrefix(line, "../") {
			out = append(out, line)
		}
	}
	return out
}

// probeURI is probeCode for a URI the playlist stated, rather than for a
// position under a Configuration the caller names: the two differ exactly where
// a document spans a boundary, which is the case that has to be asked this way.
func probeURI(origin *output.Origin, uri string) int {
	request := httptest.NewRequest(http.MethodGet,
		"/channels/ch-a/"+strings.TrimPrefix(uri, "../"), nil)
	response := httptest.NewRecorder()
	origin.ServeHTTP(response, request)
	return response.Code
}

// probePlaylist is fetch without the fatal: a media playlist and the code it
// came back with, because a channel polled from before it opened answers 404
// for a while and that is the state this file starts in.
func probePlaylist(origin *output.Origin, track api.TrackID, nowMS string) (string, int) {
	request := httptest.NewRequest(http.MethodGet,
		"/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+nowMS, nil)
	response := httptest.NewRecorder()
	origin.ServeHTTP(response, request)
	return response.Body.String(), response.Code
}

func newEvents(t *testing.T) *timeline.InProcess {
	t.Helper()
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	return events
}

// coldRef addresses the first Configuration of the cold-start fixture's channel.
func coldRef(track api.TrackID) api.TrackRef {
	return api.TrackRef{Channel: "ch-a", ConfigID: 1, Track: track}
}

func readInit(t *testing.T, segments *store.Memory, track api.TrackID) []byte {
	t.Helper()

	data, err := segments.ReadInit(coldRef(track), firstInitVersion)
	if err != nil {
		t.Fatalf("reading %s's init: %v", track, err)
	}
	return data
}

// synthesisedSets is what the declared channel synthesised for its video track,
// derived the same way the sink derives it. A test that hardcoded the bytes
// would be asserting that hi264 has not changed rather than that media matching
// the declaration is adopted.
func synthesisedSets(t *testing.T) api.ParamSets {
	t.Helper()

	sets, err := slate.SynthesiseAVC(1280, 720, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("synthesising the declared format: %v", err)
	}
	return sets
}

// declaredFeed is an encoder starting: four seconds of 25 fps video carrying
// video, and the audio the channel declared, from an instant of the caller's
// choosing. It is reconfigureUnits' shape with the parameter sets as a
// parameter, because what these tests vary is exactly that.
func declaredFeed(t *testing.T, at time.Time, video api.ParamSets) []api.MediaUnit {
	t.Helper()

	audio, err := slate.SynthesiseAAC(int(timing.AudioTimescale), 2)
	if err != nil {
		t.Fatalf("synthesising the declared audio format: %v", err)
	}

	var units []api.MediaUnit
	for frame := range 2 * reconfGOP {
		pts := int64(frame) * reconfVideoStep
		unit := api.MediaUnit{
			TrackID:      "v720",
			Payload:      []byte{0x00, 0x00, 0x00, 0x01, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    at.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: frame%reconfGOP == 0,
		}
		if frame == 0 {
			unit.ParamSets = &video
		}
		units = append(units, unit)
	}
	for frame := range 4 * 47 {
		pts := int64(frame) * reconfAudioStep
		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    at.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: true,
		}
		if frame == 0 {
			unit.ParamSets = &audio
		}
		units = append(units, unit)
	}
	return units
}

// audioOnlyFeed is a contribution feed carrying audio and no video at all, long
// enough to reach the anchoring stage's buffer bound.
//
// One unit past the bound and no further: the stage stops reading when it gives
// up, so a fixture that kept sending would block the test rather than exercise
// it. The bound is checked before the unit is appended, so the unit that trips
// it is the one after the buffer is full.
func audioOnlyFeed(t *testing.T, at time.Time) []api.MediaUnit {
	t.Helper()

	sets, err := slate.SynthesiseAAC(int(timing.AudioTimescale), 2)
	if err != nil {
		t.Fatalf("synthesising the declared audio format: %v", err)
	}

	units := make([]api.MediaUnit, 0, timing.DefaultMaxHeld+1)
	for frame := range timing.DefaultMaxHeld + 1 {
		pts := int64(frame) * reconfAudioStep
		unit := api.MediaUnit{
			TrackID:      "a-main",
			Payload:      []byte{0x21, byte(frame)},
			PTS:          pts,
			DTS:          pts,
			ArrivalTS:    at.Add(time.Duration(pts) * time.Second / 90000),
			RandomAccess: true,
		}
		if frame == 0 {
			unit.ParamSets = &sets
		}
		units = append(units, unit)
	}
	return units
}

// TestAColdStartedChannelFedNoVideoFailsByNameRatherThanStopping is #75, found
// by hand: a declaring channel on air on slate, whose video leg is still being
// patched through when its audio leg starts producing.
//
// The channel cannot be packaged — ADR-0002 anchors an interval on a video
// GOP-start IDR and there is no video to supply one — so stopping is right. What
// was wrong is that it stopped the way a drained channel stops: hub read the
// closed stage as its source having ended and recorded LifecycleStopped with an
// empty reason, so there was no log line, no failure gauge, no restart, and
// nothing for runbook A14 to page on. A channel that went off air said nothing
// about why.
//
// The same channel with its declaration removed has always failed loudly here,
// on the start deadline, naming the address that produced nothing. Cold start is
// what removed that guard: coldStart opens the Configuration, so place routes to
// push rather than observe from then on and decideAbsent is never reached again.
// This asserts the declaring channel reaches the same kind of verdict.
func TestAColdStartedChannelFedNoVideoFailsByNameRatherThanStopping(t *testing.T) {
	t.Parallel()
	run := startDeclared(t)
	run.starve(fillTimeout + 2*sinkSegment)

	if !run.states.sawState(monitor.ChannelFiller) {
		t.Fatalf("the declared channel never reached FILLER; states: %v", run.states.states)
	}

	run.feedUnits(audioOnlyFeed(t, run.clock.Now()))
	err := run.stop()

	if !errors.Is(err, hub.ErrPermanentDefect) {
		t.Fatalf("Drain returned %v for a cold-started channel whose feed carries no video, want "+
			"hub.ErrPermanentDefect: a channel that cannot be packaged must fail rather than stop", err)
	}
	for _, want := range []string{"anchor", "ADR-0002"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the reason %q does not mention %q, so it does not say why the channel is off air",
				err, want)
		}
	}
}
