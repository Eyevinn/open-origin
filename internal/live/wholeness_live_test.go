//go:build live

package live

import (
	"fmt"
	"math"
	"os/exec"
	"testing"
	"time"
)

// This file reads the bytes of positions nothing is wrong with, and owns no test
// of its own.
//
// Every other byte-level reading in this suite starts from a row: #70's arm
// probes the positions a `segment.concealed` row names, and the drain lane
// probes the one it closed short. A position no row describes was read by
// nothing, and that is where two defects lived. #84 left one honest 11 ms audio
// frame in a position for an hour and satisfied every "EXTINF equals the media
// present" reading in the tree, because something was always produced. #86
// stretched a picture to the grid boundary at every re-anchor, which Apple's
// validator reads as 1.5 fps against 25 on both neighbours, and the restart lane
// produces a re-anchor per cycle and reads playlists only.
//
// The readings are epic AD-5's three relations, taken from the served bytes:
// EXTINF against the sum of the sample durations, the media against the
// position's target duration, and — for video — sample count over EXTINF against
// the rate the feed declares. mediastreamvalidator computes that third one
// exactly this way (memory: msv-reads-framerate-off-extinf), which is why it is
// stated as a rate rather than as a count.

// feedVideoFrameRate is the rate startFeed's `testsrc2=…:rate=25` produces, and
// so the rate every configuration in this suite anchors to.
const feedVideoFrameRate = 25

// wholeTolerance is one frame of the track, in seconds.
//
// internal/live cannot import the unit table that defines the tolerance, so it
// is restated here with that table's own reason (internal/packager/gop_test.go's
// wholeTolerance, internal/channel/gap_test.go's relationTolerance, epic AD-2):
// one frame rather than zero because a 2 s audio position at 48 kHz is 93.75 AAC
// frames of 1024 samples, so a position holds 93 or 94 of them and only four
// together close on a whole second, and because a video tfdt is grid-locked at
// d·N whatever the position holds. At 25 fps the same tolerance is dead slack,
// and it is still three orders of magnitude away from the single frame #84 left
// behind.
func wholeTolerance(video bool) time.Duration {
	if video {
		return time.Second / feedVideoFrameRate
	}
	return 1024 * time.Second / 48000
}

// assertHealthyPositionsAreWhole reads every listed position of every named
// track that no row describes, and requires it to cover its span.
//
// target is the channel's segment duration, and it is asserted beside EXTINF
// rather than instead of it: a position whose media matches an EXTINF that is
// itself short satisfies the first relation and is still a hole in the grid.
func assertHealthyPositionsAreWhole(t *testing.T, h *Harness, records []timelineRecord, target time.Duration, tracks ...string) {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Logf("ffprobe is not on PATH; the wholeness arm measured nothing")
		return
	}
	damaged := damagedPositions(records)
	measured := 0
	for _, track := range tracks {
		positions, playlist, err := mediaPositions(h, track)
		if err != nil {
			t.Fatalf("reading the %s playlist: %v\n%s", track, err, playlist)
		}
		for _, position := range positions {
			if position.Gap {
				continue // nothing is served here; the gap assertions own it
			}
			if why, described := damaged[track][position.Number]; described {
				t.Logf("%s position %d carries a %s row, so the honesty assertions own it", track, position.Number, why)
				continue
			}
			if !stillServed(h, position) {
				t.Logf("%s position %d left the window before the wholeness arm reached it", track, position.Number)
				continue
			}
			probe := probeSegment(t, h, ffprobe, position)
			measured++
			tolerance := wholeTolerance(probe.video)
			if drift := (probe.duration - position.Duration).Abs(); drift > tolerance {
				t.Errorf("%s position %d: EXTINF %s over %s of media in %d samples, %s apart, and one frame is %s",
					track, position.Number, position.Duration, probe.duration, probe.samples, drift, tolerance)
			}
			if drift := (probe.duration - target).Abs(); drift > tolerance {
				t.Errorf("%s position %d: %s of media in a %s position, %s apart, and one frame is %s",
					track, position.Number, probe.duration, target, drift, tolerance)
			}
			if probe.video {
				assertDeclaredFrameRate(t, track, position, probe)
			}
		}
	}
	if measured == 0 {
		t.Errorf("no listed position of %v was left for the wholeness arm to read, so it measured nothing", tracks)
	}
}

// assertBytesEitherSideOfEachReanchor reads the frame-rate relation at the two
// positions a re-anchor sits between: the one the closing Interval died inside,
// and the first one the Interval that replaced it published.
//
// Those two are where #86 lived and nowhere else — the neighbours read 25 fps
// throughout — so a scenario that restarts an encoder and reads only playlists
// crosses the defect once per cycle and sees nothing.
func assertBytesEitherSideOfEachReanchor(t *testing.T, h *Harness, records []timelineRecord, target time.Duration, tracks ...string) {
	t.Helper()
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Logf("ffprobe is not on PATH; the re-anchor arm measured nothing")
		return
	}
	boundaries := reanchorBoundaries(t, records)
	if len(boundaries) == 0 {
		t.Errorf("no interval.closed row: this scenario re-anchors, so the re-anchor arm read nothing")
		return
	}
	measured := 0
	for _, boundary := range boundaries {
		dying, reborn := boundary.dyingPosition(target), gridPositionAt(boundary.opened, target)
		for _, track := range tracks {
			positions := listedFrom(t, h, track, reborn, target)
			for _, wanted := range []struct {
				number int64
				side   string
			}{{dying, "the position the Interval died inside"}, {firstAtOrAfter(positions, reborn), "the first position of the Interval that opened"}} {
				position, listed := positionNumbered(positions, wanted.number)
				if !listed || !stillServed(h, position) {
					t.Logf("%s: %s (%d) is not served, so the re-anchor arm did not read it", track, wanted.side, wanted.number)
					continue
				}
				probe := probeSegment(t, h, ffprobe, position)
				measured++
				t.Logf("%s: %s, position %d holds %d samples over EXTINF %s", track, wanted.side, position.Number, probe.samples, position.Duration)
				assertDeclaredFrameRate(t, track, position, probe)
			}
		}
	}
	if measured == 0 {
		t.Errorf("neither position of any of the %d re-anchor(s) was still served, so the re-anchor arm measured nothing", len(boundaries))
	}
}

// assertDeclaredFrameRate is AD-5's third relation, and it is written as a rate
// rather than as a sample count because the rate is the reading that goes wrong:
// mediastreamvalidator computes videoFrameRate as sample count over EXTINF, and
// #86's stretched picture read as 1.5 fps against 25 on either side of it with
// no discontinuity tag to fence the change. One frame per position is the
// tolerance, which over a 2 s position is half a frame per second.
func assertDeclaredFrameRate(t *testing.T, track string, position Position, probe segmentProbe) {
	t.Helper()
	span := position.Duration.Seconds()
	if span <= 0 {
		t.Errorf("%s position %d is listed under EXTINF %s", track, position.Number, position.Duration)
		return
	}
	rate, tolerance := float64(probe.samples)/span, 1/span
	if math.Abs(rate-feedVideoFrameRate) > tolerance {
		t.Errorf("%s position %d: %d samples over EXTINF %s reads as %.3f fps against the declared %d, and one frame per position is %.3f fps",
			track, position.Number, probe.samples, position.Duration, rate, feedVideoFrameRate, tolerance)
	}
}

// damagedPositions is every position some row describes: one per
// segment.concealed row, and every position inside a segments.missing span,
// whose From and To are grid positions.
//
// Selected on the kind of row and not on what covered it (developer guide §6):
// an arm that filtered for a policy stopped selecting anything the day the
// default moved, which is #89's lesson and PR #90's fix.
func damagedPositions(records []timelineRecord) map[string]map[int64]string {
	damaged := map[string]map[int64]string{}
	mark := func(track string, position int64, why string) {
		if damaged[track] == nil {
			damaged[track] = map[int64]string{}
		}
		damaged[track][position] = why
	}
	for _, row := range recordsOfType(records, "segment.concealed") {
		track, _ := row.Payload["track"].(string)
		position, _ := row.Payload["position"].(float64)
		mark(track, int64(position), "segment.concealed")
	}
	for _, row := range recordsOfType(records, "segments.missing") {
		track, _ := row.Payload["track"].(string)
		from, _ := row.Payload["from"].(float64)
		to, _ := row.Payload["to"].(float64)
		for position := int64(from); position < int64(to); position++ {
			mark(track, position, "segments.missing")
		}
	}
	return damaged
}

// reanchorBoundary is one interval.closed, the interval.opened that replaced it,
// and the instant the dead air between them started.
//
// Three instants for two positions, because an Interval does not close where its
// media stopped: the anchor breaks when the *next* media arrives with a
// timestamp no anchor explains, so interval.closed and interval.opened are both
// stamped on the far side of the outage and land in the same position. The
// position the Interval died inside is the one the last real media was written
// into, which is the position before the dead air — and that is the one #86
// stretched to the boundary.
type reanchorBoundary struct{ deadAir, closed, opened time.Time }

// dyingPosition is the last position the closing Interval could have written
// real media into. An outage nothing filled leaves the closed instant as the
// only reading there is, which is the same position as the reborn one and is
// reported as such rather than guessed at.
func (b reanchorBoundary) dyingPosition(target time.Duration) int64 {
	if b.deadAir.IsZero() {
		return gridPositionAt(b.closed, target)
	}
	return gridPositionAt(b.deadAir.Add(-time.Nanosecond), target)
}

func reanchorBoundaries(t *testing.T, records []timelineRecord) []reanchorBoundary {
	t.Helper()
	var boundaries []reanchorBoundary
	var deadAir time.Time
	for _, record := range withoutFillerJoins(records) {
		switch record.Type {
		case "filler.opened":
			deadAir = payloadInstant(t, record, "from")
		case "interval.closed":
			boundaries = append(boundaries, reanchorBoundary{deadAir: deadAir, closed: payloadInstant(t, record, "closed")})
			deadAir = time.Time{}
		case "interval.opened":
			if last := len(boundaries) - 1; last >= 0 && boundaries[last].opened.IsZero() {
				boundaries[last].opened = payloadInstant(t, record, "opened")
			}
		}
	}
	for i, boundary := range boundaries {
		if boundary.opened.IsZero() {
			t.Errorf("the Interval closed at %s was replaced by none", boundary.closed)
			boundaries[i].opened = boundary.closed
		}
	}
	return boundaries
}

// listedFrom reads a track's playlist once the position a re-anchor opened into
// has been published, so the two sides of a boundary are read from one document
// and the fresher of them is not merely absent yet.
func listedFrom(t *testing.T, h *Harness, track string, reborn int64, target time.Duration) []Position {
	t.Helper()
	var positions []Position
	h.WaitFor(4*target, fmt.Sprintf("%s to list a position at or after %d, the one the re-anchored Interval opened into", track, reborn), func() (bool, string, error) {
		listed, playlist, err := mediaPositions(h, track)
		if err != nil {
			return false, playlist, err
		}
		positions = listed
		return firstAtOrAfter(listed, reborn) >= reborn, playlist, nil
	})
	return positions
}

// firstAtOrAfter is the earliest listed position at or after number, or number
// itself when the playlist has none — which positionNumbered then reports as not
// listed rather than reading some other position in its place.
func firstAtOrAfter(positions []Position, number int64) int64 {
	for _, position := range positions {
		if position.Number >= number {
			return position.Number
		}
	}
	return number
}

func positionNumbered(positions []Position, number int64) (Position, bool) {
	for _, position := range positions {
		if position.Number == number {
			return position, !position.Gap
		}
	}
	return Position{}, false
}

// stillServed asks the origin for the position before probeSegment does.
//
// A position that left the window between the playlist read and the fetch is not
// a defect — the sweep walks a live playlist, and the origin stops serving what
// the window no longer lists — but probeSegment fails on a non-200, and it is
// right to.
func stillServed(h *Harness, position Position) bool {
	_, status, err := h.get(h.public, position.URI)
	return err == nil && status == 200
}
