package ingest

import (
	"bytes"
	"context"
	"fmt"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest/inputclock"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// TestAResumedPDTCatchUpPastTheWindowIsNotRefusedAsNotWallclock is #2731's
// review B1. A resumed hls-program-date-time channel (d = 3.2 s, window 60 s,
// so a backstop of 19) whose origin lists 40 segments one segment behind the
// wall clock starts its catch-up the window behind the listed edge (D-2520-6),
// which puts that first segment more than 19 positions behind the wall. The
// wall-clock bound is measured on the clock the channel judges positions on,
// held by the catch-up, so every segment the catch-up fetches is offered. On
// the wall clock it was refused tfdt-not-wallclock and the position lost.
func TestAResumedPDTCatchUpPastTheWindowIsNotRefusedAsNotWallclock(t *testing.T) {
	const newest = 600_000_000
	const window = 60 * time.Second
	origin := &catchUpOrigin{t: t, oldest: newest - 39, newest: newest}
	server := httptest.NewServer(origin)
	defer server.Close()
	reporter := &recordingReporter{}
	s := testPullSession(t, server.URL, &bytes.Buffer{}, reporter)
	s.grid = int64(catchUpD/time.Millisecond) * deliveredTimescale / 1000
	s.branch.options.SegmentDuration, s.branch.options.Timescale = catchUpD, timing.VideoTimescale
	s.branch.options.DeadlineBackstop = packager.DeadlineBackstop(window, catchUpD)
	clock := timing.NewScriptedClock(time.Unix(0, 0).Add((newest+2)*catchUpD + 500*time.Millisecond))
	s.branch.options.Clock, s.opened = clock, clock.Now()
	frontier := inputclock.NewFrontier(window, catchUpD)
	frontier.Resume(newest-30, nil, 0, nil)
	s.branch.options.Frontier = frontier
	playlist, _ := url.Parse(server.URL + "/v/media.m3u8")
	f := &follower{s: s, track: "v", playlist: playlist}
	f.step(t.Context())

	if len(origin.requested) == 0 {
		t.Fatal("the resumed track fetched nothing")
	}
	first := origin.requested[0]
	if behind := time.Duration(newest+2-first)*catchUpD + 500*time.Millisecond; behind <= time.Duration(19)*catchUpD {
		t.Fatalf("the catch-up started %d, %s behind the wall: not past the backstop, so this proves nothing",
			first, behind)
	}
	if offered := len(s.units); offered != 80*len(origin.requested) {
		t.Errorf("%d units were offered from the %d segments fetched from %d, want %d: a catch-up's "+
			"first segment was refused", offered, len(origin.requested), first, 80*len(origin.requested))
	}
}

// TestAnHLSPullSegmentLongerThanTheDoorsCeilingIsTaken is #2731's review B2
// and B6. hls-pull reads segments through the CMAF-Ingest door's box reader,
// but no sourceIdleTimeout caps an origin's EXTINF, so the tracks dialHLSPull
// builds keep the uncapped sample bound: a segment of one moof of 1875
// samples, which is 10 s of E-AC-3, is delivered whole, where the door's 1500 at
// its default refuses it. The session is dialled as a channel dials it.
func TestAnHLSPullSegmentLongerThanTheDoorsCeilingIsTaken(t *testing.T) {
	origin := newPullOrigin(t)
	origin.samples = 1875
	server := httptest.NewServer(origin)
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	refused := refusedOn(make(chan string, 1))
	units, _, err := Composite(CompositeOptions{Channel: "pulled", Clock: timing.SystemClock{},
		Heartbeat: time.Hour, Report: &recordingReporter{}, Refusals: refused,
		Inputs: []InputSpec{pulledInput(server.URL)}})(ctx)
	if err != nil {
		t.Fatal(err)
	}
	offered := 0
	deadline := time.After(testsupport.WaitCap(t))
	for offered < 1875 {
		select {
		case <-units:
			offered++
		case reason := <-refused:
			t.Fatalf("after %d units an hls-pull segment of 1875 samples was refused %s", offered, reason)
		case <-deadline:
			t.Fatalf("%d units were offered, want a segment's 1875: an hls-pull segment of 1875 "+
				"samples was refused too-many-samples", offered)
		}
	}
}

// refusedOn hands the first refusal a door reports to the test.
type refusedOn chan string

func (r refusedOn) DoorRefused(_, reason string) {
	select {
	case r <- reason:
	default:
	}
}

// TestAnHLSPullBoundBeforeTheTargetIsItsOwnWhateverACMAFDoorDeclares is #2677's
// group D: before the playlist's target duration is known, hls-pull bounds a
// request by its own 8 s and calls a track idle after three of them, with no
// CMAF-Ingest door, with one declaring a shorter sourceIdleTimeout and with one
// declaring a longer. The door's bound is the door's: an hls-pull input is not
// behind it.
func TestAnHLSPullBoundBeforeTheTargetIsItsOwnWhateverACMAFDoorDeclares(t *testing.T) {
	if pullRequestBound != 8*time.Second { // the runbook's idle row prints 3 × 8 s
		t.Fatalf("pullRequestBound is %v; decision 9 and #2677 keep it at 8 s", pullRequestBound)
	}
	for _, declared := range []time.Duration{0, 2 * time.Second, 30 * time.Second} {
		t.Run(fmt.Sprintf("door %v", declared), func(t *testing.T) {
			if declared > 0 {
				testIdleDoor(t, declared)
			}
			s := testPullSession(t, "http://127.0.0.1:1", &bytes.Buffer{}, &recordingReporter{})
			clock := timing.NewScriptedClock(time.Unix(1_000_000, 0))
			refusals := &recordingRefusals{}
			s.branch.options.Clock, s.branch.options.Refusals, s.opened = clock, refusals, clock.Now()
			f := &follower{s: s, track: "v"}
			if headers, whole := f.bounds(); headers != pullRequestBound || whole != pullRequestBound {
				t.Errorf("a request before T is bounded %v for its headers and %v whole; want %v each",
					headers, whole, pullRequestBound)
			}
			clock.Advance(3*pullRequestBound - time.Millisecond)
			f.idle()
			if got := refusals.count(TransportHLSPull, RefusedIdle); got != 0 {
				t.Errorf("silent a millisecond short of 3 × %v: counted idle %d times, want 0", pullRequestBound, got)
			}
			clock.Advance(time.Millisecond)
			f.idle()
			if got := refusals.count(TransportHLSPull, RefusedIdle); got != 1 {
				t.Errorf("silent for 3 × %v: counted idle %d times, want 1", pullRequestBound, got)
			}
		})
	}
}
