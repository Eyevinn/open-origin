//go:build live

package live

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
)

// PKG-12's I-frame track is packaged from the units a real encoder sends, and
// there is one claim about it no hermetic test can make: that it holds up over a
// live feed, position after position, with the whole write chain in the loop.
//
// It is also the claim `hlsreport` and `mediastreamvalidator` make for their own
// reasons in `make macos-check`, and this is the version of it that runs on a
// Linux runner: every I-frame playlist the ladder names is served, says what it
// is, and every position it advertises answers with exactly one picture.
//
// It is live-only by construction rather than by preference. A capture replayed
// offline delivers the same samples in the same order every time, so the
// hermetic tests can only ever show that the packager does the right thing with
// a fixed arrival order; what these need is an encoder emitting IDRs on a wall
// clock the node did not choose, so which position a derived segment closes on
// -- and therefore whether its watermark can overtake its parent's -- is decided
// by arrival.

// TestTheLaddersIFramePlaylistsAreServedAndAreIFramesOnly.
func TestTheLaddersIFramePlaylistsAreServedAndAreIFramesOnly(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")

	renditions := []string{"v1080", "v720", "v540"}
	master, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/index.m3u8")
	if err != nil {
		t.Fatalf("fetching the multivariant playlist: %v", err)
	}
	if status != 200 {
		t.Fatalf("the multivariant playlist answered %d:\n%s", status, master)
	}
	for _, rendition := range renditions {
		want := `URI="` + rendition + `-iframe.m3u8"`
		if !strings.Contains(string(master), want) {
			t.Fatalf("the ladder does not name %s's I-frame playlist:\n%s", rendition, master)
		}
	}

	for _, rendition := range renditions {
		track := rendition + "-iframe"
		var positions []Position
		h.WaitFor(20*time.Second, "advertised positions in "+track+"'s I-frame playlist",
			func() (bool, string, error) {
				listed, body, err := mediaPositions(h, track)
				if err != nil {
					return false, body, err
				}
				positions = listed
				return len(listed) >= 2, body, nil
			})

		playlist, status, err := h.get(h.public, h.publicBase+"/channels/ladder/hls/"+track+".m3u8")
		if err != nil || status != 200 {
			t.Fatalf("fetching %s's playlist: status=%d err=%v", track, status, err)
		}
		body := string(playlist)
		if !strings.Contains(body, "#EXT-X-I-FRAMES-ONLY") {
			t.Errorf("%s's playlist does not say it is I-frames-only:\n%s", track, body)
		}
		// Version 6 like its rendition's, the one whose EXT-X-TARGETDURATION
		// rounding it states (dev-607).
		if !strings.Contains(body, "#EXT-X-VERSION:6") {
			t.Errorf("%s's playlist does not declare version 6:\n%s", track, body)
		}

		report, err := ProbeAvailability(t.Context(), h.public, positions)
		if err != nil {
			t.Fatalf("probing %s's advertised positions: %v", track, err)
		}
		if report.Plain404 != 0 {
			t.Fatalf("%s advertised unmarked 404s: %#v", track, report)
		}

		// And the bytes are what the tag promises. Every advertised position is
		// fetched and counted rather than a sample of them, because "one sample"
		// is a property of each segment and a run that held fifty in one of them
		// is exactly the failure this catches.
		for _, position := range positions {
			segment, status, err := h.get(h.public, position.URI)
			if err != nil || status != 200 {
				t.Fatalf("fetching %s: status=%d err=%v", position.URI, status, err)
			}
			count, err := samplesInSegment(segment)
			if err != nil {
				t.Fatalf("parsing %s: %v", position.URI, err)
			}
			if count != 1 {
				t.Errorf("%s holds %d samples, and an I-frames-only playlist promises one",
					position.URI, count)
			}
		}
	}

	// The derived track is not in the channel's health, which is what makes it
	// safe for it to lag: a stalled sibling must not decide readiness for a
	// channel whose renditions are fine (MON-11).
	//
	// Scanned once the janitor has spoken about every track, not at whatever
	// instant the loop above happens to end. Its per-track families are absent
	// until a namespace has rolled a partition — K = 5 on a 2s grid — and a
	// derived namespace rolls behind its parent's, because one sample a position
	// reaches it a whole segment later than the chunks that drive the parent's
	// sweep. So the scan this assertion is made of was running before the only
	// families that leak had written anything, and passed by being early: an
	// eviction row for every declared track is the cheapest published fact that
	// says the sweep has been all the way round.
	var metrics []byte
	h.WaitFor(60*time.Second, "the janitor to have swept every declared track",
		func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, string(body), err
			}
			metrics = body
			for _, track := range []string{"v1080", "v720", "v540", "a-main"} {
				if !strings.Contains(string(body),
					`open_origin_partition_evictions_total{channel="ladder",track="`+track+`"}`) {
					return false, string(body), nil
				}
			}
			return true, string(body), nil
		})
	for _, line := range strings.Split(string(metrics), "\n") {
		if strings.Contains(line, `-iframe"`) {
			t.Errorf("a metric carries a derived track as a label value: %s", line)
		}
	}

	h.Close()
}

// TestTheIFrameTrackNeverRunsAheadOfItsRendition over a live feed, sampled
// repeatedly rather than once: the watermark this reads is published per segment,
// so the instant that matters is any instant, and a single sample would miss the
// one where the ordering inverts.
func TestTheIFrameTrackNeverRunsAheadOfItsRendition(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")

	deadline := time.Now().Add(20 * time.Second)
	samples := 0
	for time.Now().Before(deadline) {
		parent, _, err := mediaPositions(h, "v1080")
		if err != nil || len(parent) == 0 {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		derived, _, err := mediaPositions(h, "v1080-iframe")
		if err != nil || len(derived) == 0 {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		samples++
		if got, want := derived[len(derived)-1].Number, parent[len(parent)-1].Number; got > want {
			t.Fatalf("v1080-iframe advertises position %d while v1080 stops at %d: a player would "+
				"scrub to a keyframe whose rendition segment nothing has begun writing", got, want)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if samples < 10 {
		t.Fatalf("only %d usable samples in 20 s, which proves nothing about an ordering", samples)
	}
	h.Close()
}

// samplesInSegment is how many samples a CMAF segment holds, across its fragments.
func samplesInSegment(body []byte) (int, error) {
	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	if len(parsed.Segments) != 1 {
		return 0, fmt.Errorf("parsed as %d segments, want one", len(parsed.Segments))
	}
	count := 0
	for _, fragment := range parsed.Segments[0].Fragments {
		count += len(fragment.Moof.Traf.Trun.Samples)
	}
	return count, nil
}
