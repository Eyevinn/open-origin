package channel

import (
	"bytes"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// GEN-5 with `codec: hevc` declared. Everything about a cold start that is not
// the codec is asserted next door in coldstart_test.go and is not restated here;
// what is here is the dispatch, the bound the AVC half already meets, and the
// one property that would silently break every channel written before HEVC could
// be synthesised at all.

// hevcDeclaredTracks is declaredFormatTracks with the video track declaring
// HEVC. The audio track is untouched, because there is one audio backend and a
// declaration cannot ask for another.
func hevcDeclaredTracks() []trackSpec {
	tracks := declaredFormatTracks()
	for i := range tracks {
		if tracks[i].kind == kindOf("video") {
			tracks[i].codec = hevcCodec
		}
	}
	return tracks
}

// TestSynthesiseTrackDispatchesOnTheDeclaredCodec is the dispatch, stated as the
// three answers the document can reach.
//
// The third row is the one that matters most and looks least interesting. A
// video track that declared a size and no codec is every cold-start channel
// written before this build could synthesise HEVC, and its records have to be
// the AVC ones they have always been: the records *are* the ConfigID (ADR-0004
// projects it by comparing them), so a node coming up after an upgrade that had
// quietly changed the default would mint a new Configuration and hand every
// player a new init segment for an upgrade that changed nothing they asked for.
func TestSynthesiseTrackDispatchesOnTheDeclaredCodec(t *testing.T) {
	t.Parallel()
	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   2 * timing.VideoTimescale,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}, 500*time.Millisecond)
	if err != nil {
		t.Fatalf("building the grid: %v", err)
	}

	video := trackSpec{id: "v720", kind: kindOf("video"), timescale: timing.VideoTimescale,
		width: 1280, height: 720}
	audio := trackSpec{id: "a-main", kind: kindOf("audio"), timescale: timing.AudioTimescale,
		channels: 2}

	avc, err := slate.SynthesiseAVC(1280, 720, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("synthesising the AVC reference: %v", err)
	}
	hevc, err := slate.SynthesiseHEVC(1280, 720, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("synthesising the HEVC reference: %v", err)
	}
	aac, err := slate.SynthesiseAAC(int(timing.AudioTimescale), 2)
	if err != nil {
		t.Fatalf("synthesising the AAC reference: %v", err)
	}

	for name, dispatched := range map[string]struct {
		track trackSpec
		want  api.ParamSets
	}{
		"a declared hevc video track":             {track: withCodec(video, hevcCodec), want: hevc},
		"a declared avc video track":              {track: withCodec(video, "avc"), want: avc},
		"a video track declaring no codec at all": {track: video, want: avc},
		"an audio track":                          {track: audio, want: aac},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := synthesiseTrack(dispatched.track, grid)
			if err != nil {
				t.Fatalf("synthesising: %v", err)
			}
			if got.Codec != dispatched.want.Codec {
				t.Fatalf("synthesised codec %q, want %q", got.Codec, dispatched.want.Codec)
			}
			if len(got.Records) != len(dispatched.want.Records) {
				t.Fatalf("synthesised %d records, want %d", len(got.Records), len(dispatched.want.Records))
			}
			for i := range got.Records {
				if !bytes.Equal(got.Records[i], dispatched.want.Records[i]) {
					t.Errorf("record %d is not the one internal/slate synthesises directly", i)
				}
			}
		})
	}
}

func withCodec(track trackSpec, codec string) trackSpec {
	track.codec = codec
	return track
}

// TestADeclaringHEVCChannelIsOnAirWithinTheSameBound asks of the HEVC half what
// TestADeclaringChannelIsOnAirWithinTenSecondsOfStart asks of the AVC one: a
// channel that declared `codec: hevc` and is fed by nobody is serving a
// completed segment on every declared track within the ten seconds GEN-5 asks
// for, reporting FILLER from its first row and never LIVE.
//
// It is a separate test rather than a table row on the AVC one because the two
// answer different questions. That one is about the cold start; this one is
// about whether a second slate backend costs anything at the same bound, and
// hi265's encoder is the slower of the two by roughly four to one (GEN-9's
// table: ~35 ms against ~9 ms for a 1280x720 timecode frame). A backend fast
// enough in a benchmark and too slow to make the bound would pass every other
// test in this package.
func TestADeclaringHEVCChannelIsOnAirWithinTheSameBound(t *testing.T) {
	const deadline = 10 * time.Second

	watch := &freshnessWatch{produced: map[api.TrackID][]time.Time{}}
	run := startDeclaredOn(t, store.NewMemory(store.Options{}), newEvents(t), func(o *SinkOptions) {
		o.Tracks = hevcDeclaredTracks()
		watch.Reporter = o.Report
		o.Report = watch
	})

	run.starve(deadline)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain returned %v for an HEVC channel that declared its format and was never fed", err)
	}

	if len(run.states.states) == 0 || run.states.states[0] != monitor.ChannelFiller {
		t.Fatalf("the channel opened in %v, want %s first", run.states.states, monitor.ChannelFiller)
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

	configs := configurations(t, run)
	if len(configs) != 1 {
		t.Fatalf("a channel with no feed opened %d Configurations, want 1", len(configs))
	}
}

// TestADeclaredHEVCChannelOpensOnTheHEVCRecords is the assertion the bound test
// above cannot make: that what went out was HEVC, and not an AVC slate under an
// `hvc1` expectation.
//
// It reads the init segment the channel actually stored rather than the sets a
// helper synthesised, because the failure worth catching is a dispatch that
// works in synthesiseTrack and is bypassed somewhere between the declaration and
// the sink — a codec dropped in declaredTracks, say, which no test of
// synthesiseTrack alone would ever see. The init is where a Configuration
// becomes bytes a player reads, so it is the last place the two could still
// differ.
//
// The negative half is not decoration. An init that carried both codecs' records
// would satisfy every positive assertion here, and it is exactly what a dispatch
// that appended instead of choosing would produce.
func TestADeclaredHEVCChannelOpensOnTheHEVCRecords(t *testing.T) {
	segments := store.NewMemory(store.Options{})
	run := startDeclaredOn(t, segments, newEvents(t), func(o *SinkOptions) {
		o.Tracks = hevcDeclaredTracks()
	})
	run.starve(10 * time.Second)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain returned %v: %v", err, run.states.states)
	}
	if configs := configurations(t, run); len(configs) != 1 {
		t.Fatalf("the channel opened %d Configurations, want 1", len(configs))
	}

	rate := api.Rational{Num: 25, Den: 1}
	want, err := slate.SynthesiseHEVC(1280, 720, rate)
	if err != nil {
		t.Fatalf("synthesising the HEVC reference: %v", err)
	}
	unwanted, err := slate.SynthesiseAVC(1280, 720, rate)
	if err != nil {
		t.Fatalf("synthesising the AVC reference: %v", err)
	}

	init := readInit(t, segments, "v720")
	if !bytes.Contains(init, []byte("hvc1")) {
		t.Errorf("the %d-byte init a track declaring hevc opened on carries no hvc1 sample entry",
			len(init))
	}
	for i, record := range want.Records {
		if !bytes.Contains(init, record) {
			t.Errorf("the init does not carry synthesised HEVC record %d", i)
		}
	}
	for i, record := range unwanted.Records {
		if bytes.Contains(init, record) {
			t.Errorf("the init carries synthesised AVC record %d as well; the dispatch appended "+
				"where it should have chosen", i)
		}
	}
}
