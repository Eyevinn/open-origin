package channel

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The synthetic source replays the golden unit stream that gen.go derived from the
// committed transport-stream capture. It is test-only, deliberately: there is no
// production synthetic ingest, and the shipped binary has no playable channel until
// a transport lands in the ingest slot.
//
// What it buys is that every trunk test below runs on units a real encoder produced
// — the same capture the real demux will later have to reproduce this stream from —
// with no socket, no ffmpeg, and no clock in the loop.

// fixtureMagic is the header gen.go writes. It is checked rather than skipped
// because the reader is committed beside the writer, and a mismatch has to be a
// message rather than a garbled parse.
var fixtureMagic = []byte("FLUXUNIT1")

// fixtureUnit is one unit as the fixture states it. The arrival instant is an
// offset, because the replaying test chooses the wall clock it replays against.
type fixtureUnit struct {
	track         api.TrackID
	pts, dts      int64
	arrivalOffset time.Duration
	randomAccess  bool
	paramSets     *api.ParamSets
	payload       []byte
}

// readFixture parses testdata/units.fixture.
func readFixture(t *testing.T) []fixtureUnit {
	t.Helper()

	raw, err := os.ReadFile("testdata/units.fixture")
	if err != nil {
		t.Fatalf("reading the unit fixture: %v (run `go run gen.go` in internal/channel)", err)
	}
	if !bytes.HasPrefix(raw, fixtureMagic) {
		t.Fatalf("testdata/units.fixture does not start with %q; regenerate it with gen.go", fixtureMagic)
	}

	reader := &fixtureReader{data: raw[len(fixtureMagic):]}
	count := reader.uint()

	units := make([]fixtureUnit, 0, count)
	for range count {
		unit := fixtureUnit{
			track:         api.TrackID(reader.text()),
			pts:           reader.int(),
			dts:           reader.int(),
			arrivalOffset: time.Duration(reader.int()),
		}
		unit.randomAccess = reader.byteValue()&1 == 1

		codec := reader.text()
		records := make([][]byte, 0, reader.uint())
		for i := 0; i < cap(records); i++ {
			records = append(records, reader.bytes())
		}
		if codec != "" {
			unit.paramSets = &api.ParamSets{Codec: api.CodecID(codec), Records: records}
		}
		unit.payload = reader.bytes()

		if reader.err != nil {
			t.Fatalf("parsing the unit fixture: %v", reader.err)
		}
		units = append(units, unit)
	}
	return units
}

// syntheticSource replays the fixture as a hub source: it produces the units and
// nothing else, and it owns and closes both channels it returns.
//
// It sends as fast as the consumer takes them rather than pacing against the
// clock. The arrival instants are already on the units, so pacing would only add
// wall-clock time to a test whose whole point is not to have any — and the grid
// arithmetic reads the stamps, not the moment of the send.
func syntheticSource(units []fixtureUnit, base time.Time) func(context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
	return func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
		media := make(chan api.MediaUnit)
		events := make(chan api.SourceEvent)

		go func() {
			defer close(media)
			defer close(events)

			for _, unit := range units {
				select {
				case <-ctx.Done():
					return
				case media <- unit.mediaUnit(base):
				}
			}
			// The source has run out of stream. Ranging over a closed channel is
			// how a consumer learns that, which is the same contract a socket that
			// went away has.
		}()
		return media, events, nil
	}
}

// mediaUnit is the fixture unit as the pipeline sees it.
func (u fixtureUnit) mediaUnit(base time.Time) api.MediaUnit {
	return api.MediaUnit{
		TrackID:      u.track,
		Payload:      bytes.Clone(u.payload),
		PTS:          u.pts,
		DTS:          u.dts,
		ArrivalTS:    base.Add(u.arrivalOffset),
		RandomAccess: u.randomAccess,
		ParamSets:    u.paramSets,
	}
}

// declaredFixtureTracks is the track set the fixture carries, named and declared
// the way examples/single-track.cue names and declares it — bandwidths included,
// because the manifest golden below is the document that example produces and the
// bitrate is the one value in it that comes from the operator rather than from the
// stream.
func declaredFixtureTracks() []trackSpec {
	return []trackSpec{
		{id: "v720", kind: kindOf("video"), timescale: timing.VideoTimescale, bandwidth: 4_000_000},
		{id: "a-main", kind: kindOf("audio"), timescale: timing.AudioTimescale, bandwidth: 128_000},
	}
}

// ladderTracks is the three-input ABR ladder examples/abr-ladder.cue declares,
// minus the audio-only leg: three video renditions and one audio track, with three
// different declared bitrates so a value attached to the wrong rendition is visible.
func ladderTracks() []trackSpec {
	return []trackSpec{
		{id: "v1080", kind: kindOf("video"), timescale: timing.VideoTimescale, bandwidth: 6_000_000},
		{id: "v720", kind: kindOf("video"), timescale: timing.VideoTimescale, bandwidth: 3_000_000},
		{id: "v540", kind: kindOf("video"), timescale: timing.VideoTimescale, bandwidth: 1_200_000},
		{id: "a-main", kind: kindOf("audio"), timescale: timing.AudioTimescale, bandwidth: 128_000},
	}
}

// ladderFixture turns the one-rendition golden into a ladder by replaying its video
// units under three names.
//
// That is what a pre-encoded ladder *is* for everything downstream of the merge: one
// process, one source, aligned IDRs, so the three renditions carry the same
// timestamps and the same random-access points. The payload bytes would differ in
// reality and nothing in the trunk reads them — the grid position comes from the
// timestamp and the sample flags from RandomAccess — so copying them keeps the
// fixture derived from real ffmpeg output instead of inventing three.
//
// The units stay in arrival order, interleaved across four tracks, which is the
// property that makes the alignment assertion mean something: four fragmenters
// advance independently and nothing synchronizes them.
func ladderFixture(units []fixtureUnit) []fixtureUnit {
	renditions := []api.TrackID{"v1080", "v720", "v540"}

	out := make([]fixtureUnit, 0, len(units)*len(renditions))
	for _, unit := range units {
		if unit.track != "v720" {
			out = append(out, unit)
			continue
		}
		for _, rendition := range renditions {
			copied := unit
			copied.track = rendition
			out = append(out, copied)
		}
	}
	return out
}

// withoutTrack drops one track from a fixture, which is how an input that never
// arrives is expressed: the other legs are healthy and this one says nothing about
// itself for the whole stream.
func withoutTrack(units []fixtureUnit, track api.TrackID) []fixtureUnit {
	out := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		if unit.track != track {
			out = append(out, unit)
		}
	}
	return out
}

// silenceBetween drops one track's units inside an arrival window, which is an
// input lost mid-stream and recovered: it produced media, stopped while its
// neighbours kept going, and came back.
func silenceBetween(units []fixtureUnit, track api.TrackID, from, to time.Duration) []fixtureUnit {
	out := make([]fixtureUnit, 0, len(units))
	for _, unit := range units {
		if unit.track == track && unit.arrivalOffset > from && unit.arrivalOffset < to {
			continue
		}
		out = append(out, unit)
	}
	return out
}

// fixtureReader is a cursor over the fixture's fixed-width encoding. It records the
// first error and then reads zeros, so a truncated file produces one message rather
// than a panic.
type fixtureReader struct {
	data []byte
	pos  int
	err  error
}

func (r *fixtureReader) uint() uint64 {
	if r.err != nil || r.pos+8 > len(r.data) {
		r.fail(8)
		return 0
	}
	value := binary.BigEndian.Uint64(r.data[r.pos : r.pos+8])
	r.pos += 8
	return value
}

func (r *fixtureReader) int() int64 { return int64(r.uint()) }

func (r *fixtureReader) byteValue() byte {
	if r.err != nil || r.pos+1 > len(r.data) {
		r.fail(1)
		return 0
	}
	value := r.data[r.pos]
	r.pos++
	return value
}

func (r *fixtureReader) bytes() []byte {
	length := int(r.uint())
	if r.err != nil || r.pos+length > len(r.data) {
		r.fail(length)
		return nil
	}
	value := bytes.Clone(r.data[r.pos : r.pos+length])
	r.pos += length
	return value
}

func (r *fixtureReader) text() string { return string(r.bytes()) }

func (r *fixtureReader) fail(wanted int) {
	if r.err == nil {
		r.err = fmt.Errorf("the fixture ends at byte %d with %d more expected", r.pos, wanted)
	}
}

// withCadence re-marks one track's random-access points to every nth video unit of
// that track, so a fixture can carry a rendition whose encoder used a different -g
// from its siblings'.
//
// ladderFixture copies one capture unit into three renditions, which gives every
// rendition the same cadence by construction — the one thing a ladder's alignment
// checks exist to catch is therefore the one thing that fixture cannot express.
func withCadence(units []fixtureUnit, track api.TrackID, every int) []fixtureUnit {
	return withCadencePhase(units, track, every, 0)
}

// withCadencePhase is withCadence with the cadence shifted, so a fixture can carry
// a rendition whose IDRs keep the right interval and land in the wrong places.
//
// That is the case neither alignment check can see: the cadence divides d, every
// timescale is exact, and the segments are still numbered on the shared grid, so
// the media sequence numbers agree across variants. What does not agree is where a
// random access point falls, and a segment whose first sample is not a sync sample
// is one a player switching in cannot decode from.
func withCadencePhase(units []fixtureUnit, track api.TrackID, every, offset int) []fixtureUnit {
	out := make([]fixtureUnit, 0, len(units))
	seen := 0
	for _, unit := range units {
		if unit.track == track {
			unit.randomAccess = (seen-offset)%every == 0 && seen >= offset
			seen++
		}
		out = append(out, unit)
	}
	return out
}
