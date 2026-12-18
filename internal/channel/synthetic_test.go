package channel

import (
	"bytes"
	"context"
	"encoding/gob"
	"os"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The synthetic source replays the golden unit stream that gen.go derived from the
// committed transport-stream capture. It is test-only, deliberately: there is no
// production synthetic ingest, and the shipped binary has no playable channel until
// a transport lands in the ingest slot.
//
// What it buys is that every trunk test below runs on units a real encoder produced
// — the same capture the real demux will later have to reproduce this stream from —
// with no socket, no ffmpeg, and no clock in the loop.

// wireUnit is one unit as gen.go's gob stream states it: gob matches the
// fields by name, so this mirrors gen.go's unit record. The arrival instant is
// an offset, because the replaying test chooses the wall clock it replays
// against.
type wireUnit struct {
	Track         string
	PTS, DTS      int64
	ArrivalOffset time.Duration
	RandomAccess  bool
	Codec         string
	ParamSets     [][]byte
	Payload       []byte
}

// fixtureUnit is one unit as the tests state and permute it.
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
	return readFixtureFile(t, "testdata/units.fixture")
}

// readFixtureFile parses one of gen.go's derivations. The path is a parameter
// because there are four of them and the damaged one is read by GEN-8's tests.
func readFixtureFile(t *testing.T, path string) []fixtureUnit {
	t.Helper()

	file, err := os.Open(path)
	if err != nil {
		t.Fatalf("reading the unit fixture: %v (run `go run gen.go` in internal/channel)", err)
	}
	defer func() { _ = file.Close() }()

	var wire []wireUnit
	if err := gob.NewDecoder(file).Decode(&wire); err != nil {
		t.Fatalf("parsing the unit fixture: %v; regenerate it with `go run gen.go`", err)
	}

	units := make([]fixtureUnit, 0, len(wire))
	for _, u := range wire {
		unit := fixtureUnit{
			track:         api.TrackID(u.Track),
			pts:           u.PTS,
			dts:           u.DTS,
			arrivalOffset: u.ArrivalOffset,
			randomAccess:  u.RandomAccess,
			payload:       u.Payload,
		}
		if u.Codec != "" {
			unit.paramSets = &api.ParamSets{Codec: api.CodecID(u.Codec), Records: u.ParamSets}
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

// repeated plays the capture through n times end to end, which is how a fixture
// test reaches a segment the six-second capture does not have.
//
// It is a continuation and not a restart: each track's timestamps advance by that
// track's own span plus one of its own steps, so the seam carries exactly the step
// the units either side of it carry and the anchoring stage sees no discontinuity.
// Arrival advances by the whole fixture's span, so the four tracks stay interleaved
// in the order a transport delivers them. The repeated units restate the same
// parameter sets, which compares equal and mints nothing.
//
// The capture is three segments long, and every check that has to watch a track for
// longer than one verdict — the persistent phase defect of sapMissesForDefect above
// all — needs more segments than that before it can say anything at all.
func repeated(units []fixtureUnit, n int) []fixtureUnit {
	span, step := map[api.TrackID]int64{}, map[api.TrackID]int64{}
	previous, arrival := map[api.TrackID]int64{}, time.Duration(0)
	for _, unit := range units {
		if seen, ok := previous[unit.track]; ok && step[unit.track] == 0 {
			step[unit.track] = unit.pts - seen
		}
		previous[unit.track] = unit.pts
		span[unit.track] = max(span[unit.track], unit.pts)
		arrival = max(arrival, unit.arrivalOffset)
	}

	out := make([]fixtureUnit, 0, len(units)*n)
	for pass := range n {
		for _, unit := range units {
			unit.pts += int64(pass) * (span[unit.track] + step[unit.track])
			unit.dts += int64(pass) * (span[unit.track] + step[unit.track])
			unit.arrivalOffset += time.Duration(pass) * arrival
			out = append(out, unit)
		}
	}
	return out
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
