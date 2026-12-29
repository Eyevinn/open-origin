//go:build live

package live

import (
	"fmt"
	"testing"
	"time"
)

// This file is the filler lane's Dolby arm (dev-108).
//
// dev-108 committed an AC-3 and an E-AC-3 silence syncframe and a backend that
// matches a live `dac3` or `dec3` record field for field before it will use one.
// What it could not do is drive that backend from a live encoder, because
// `internal/live` had no Dolby arm — so the whole of DOLBY's live half rested on
// a hermetic test whose "live record" was a struct literal.
//
// # Why the match is the subject, and why a near miss is invisible
//
// prepareDolby is stricter than prepareAAC on purpose, and the reason is byte
// length: at a given fscod an AC-3 syncframe's size is fixed by its rate code
// before a coefficient is coded, so a committed frame whose `bit_rate_code` or
// `data_rate` differs from the live stream's is a *different number of bytes*
// under an init that told the decoder otherwise. It therefore refuses on any
// mismatch across fscod, acmod, lfeon, bsid and the rate, and the refusal is the
// feature.
//
// The consequence for a lane is that a Dolby arm fed with the wrong flags does
// not fail loudly — it produces a channel that is simply not fillable, goes
// DEGRADED at the first outage (dev-24), and satisfies every assertion that only
// counts things. So the feed below is pinned to the exact shape the committed
// E-AC-3 frame carries and the lane asserts the fill *advanced*, per cycle,
// rather than that the channel reached a state.
//
// The shape, verified against the first syncframe ffmpeg 9.0.1 produces for
// these flags: sync 0x0B77, frmsiz 767 → 1536 bytes, fscod 0 (48 kHz),
// numblkscod 3 → six blocks → 1536 samples, acmod 7, lfeon 1, bsid 16, and
// therefore data_rate 384 kb/s. That is `eac3-silence-5.1-384k.ec3`'s row in
// internal/slate's matrix, which was itself read off
// internal/demux/testdata/capture-eac3.ts rather than chosen — so this feed, the
// committed capture and the committed silence all describe one stream.

// eac3FeedArgs is the audio half of every leg, and it is deliberately the same
// argument list gen_dolby.go derives the committed frame from.
//
// If the two ever drift apart the channel stops being fillable rather than
// starting to sound wrong, which is the subtler failure dev-108's head comment
// warns about. Keeping them spelled identically is not a guarantee — nothing
// here can import that tool — but it makes the drift visible in a diff.
var eac3FeedArgs = []string{"-c:a", "eac3", "-b:a", "384k", "-ac", "6", "-ar", "48000"}

// dolbyCycles is smaller than the HEVC lane's twenty, and the asymmetry is
// deliberate rather than a shortcut.
//
// Twenty exists on the video side because the state that survives a transit —
// a fill cursor, a slice cache, an Interval — is what repetition measures, and
// all of that is the generator's, shared by both tracks and exercised twenty
// times by the lane next door. What is new here is one decision: whether
// prepareDolby says yes to this record and hands back a frame of the right
// length. Three transits say that it does so repeatably; the twentieth would
// say nothing the third did not, and would cost three minutes of an encoder
// this lane is not measuring.
const dolbyCycles = 3

// waitForAudioOnlyFill is this lane's switchover observation, and it cannot be
// the video lane's.
//
// waitForFillerState waits for channel_state = FILLER, and a channel with a live
// picture and filled audio is never FILLER — it is DEGRADED, which is a
// deliberate part of the state vocabulary and the thing
// TestKillingTheAudioStreamAloneFillsAudioAndLeavesThePictureLive exists to pin:
// a channel still publishing real video is not off air. So a Dolby arm written
// on the video helper waits out its whole timeout on a channel that is doing
// exactly the right thing, which is how this lane first failed.
//
// The three conditions are taken together in one scrape rather than one after
// another, because they are only jointly the switchover: DEGRADED alone is the
// detector's verdict before anything has been generated, an advanced fill count
// alone could be the previous cycle's, and a filler.opened record alone says
// when the channel decided rather than that a position exists.
func waitForAudioOnlyFill(t *testing.T, h *Harness, before map[string]float64, spansBefore int) timelineRecord {
	t.Helper()
	var opened timelineRecord
	h.WaitFor(30*time.Second, "DEGRADED with this cycle's audio fill and a new filler.opened",
		func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, string(body), err
			}
			values := ParseMetrics(body)
			degraded := values[`open_origin_channel_state{channel="ladder",state="DEGRADED"}`] == 1
			filled := values[`open_origin_segments_filled_total{channel="ladder",track="a-main"}`]
			records := recordsOfType(withoutFillerJoins(timelineRecords(t, h)), "filler.opened")
			state := fmt.Sprintf("degraded=%t a-main filled=%.0f (was %.0f) spans=%d (was %d)",
				degraded, filled, before["a-main"], len(records), spansBefore)
			if !degraded || filled <= before["a-main"] || len(records) <= spansBefore {
				return false, state, nil
			}
			opened = records[len(records)-1]
			return true, state, nil
		})
	return opened
}

// TestAnEAC3ChannelFillsItsAudioWithSilence is dev-108's live half: the audio leg
// of a 5.1 E-AC-3 channel cut and restored, with the picture left alone.
func TestAnEAC3ChannelFillsItsAudioWithSilence(t *testing.T) {
	t.Parallel()
	h := newHarnessWith(t, "filler", feedChoice{audio: eac3FeedArgs})
	h.expectsFillerReturnDiscards(requiredAtEvents, "the E-AC-3 audio returns into positions the fill wrote: 162 to 257 units in the run that "+
		"first counted it")
	waitForLive(t, h, "v720", "a-main")
	waitForPublishedHLSPlaylists(t, h)
	waitForCompletedSegments(t, h, "v720", "a-main")

	configID := configIDInForce(t, h, "a-main")
	initBefore := fetchInitDigest(t, h, configID, "a-main")
	videoProducedKey := `open_origin_segments_produced_total{channel="ladder",track="v720"}`
	openings := make([]time.Time, 0, dolbyCycles)

	for cycle := 1; cycle <= dolbyCycles; cycle++ {
		filledBefore := filledCounts(t, h, "a-main", "v720")
		spansBefore := len(recordsOfType(withoutFillerJoins(timelineRecords(t, h)), "filler.opened"))
		videoBefore, _, _, err := h.metric(videoProducedKey)
		if err != nil {
			t.Fatalf("cycle %d: reading the video production baseline: %v", cycle, err)
		}

		// The audio leg alone. On test/live/filler.cue.tmpl the audio track rides
		// its own input, which is the structural reason that template exists and
		// the only way "audio filled while the picture stays live" can be
		// produced at all.
		h.cutLeg("mid")
		openings = append(openings, payloadInstant(t, waitForAudioOnlyFill(t, h, filledBefore, spansBefore), "from"))

		// judgeGaps rather than "no gap at all", for the reason the HEVC lane
		// states at length: the position an outage began inside is marked and
		// refused, and it is not a filled position. What this forbids is the
		// shape an unfillable Dolby record produces — every position of the
		// track marked for as long as the input is away, most of them nowhere
		// near the head of the span, and none of them served.
		observation := observeAcrossSpan(t, h, hevcSegment, "v720", "a-main")
		judgeGapsAcrossSpans(t, h, observation, openings, hevcSegment)

		// The picture is untouched. A fill that reached the video track would
		// mean the loss detector had judged the channel rather than the track.
		after := filledCounts(t, h, "v720")
		if after["v720"] != filledBefore["v720"] {
			t.Fatalf("cycle %d: the live video track was filled during an audio-only loss: %.0f -> %.0f",
				cycle, filledBefore["v720"], after["v720"])
		}
		videoAfter, _, metrics, err := h.metric(videoProducedKey)
		if err != nil {
			t.Fatalf("cycle %d: %v", cycle, err)
		}
		if videoAfter <= videoBefore {
			t.Fatalf("cycle %d: video production did not advance during an audio-only loss: %.0f -> %.0f\n%s",
				cycle, videoBefore, videoAfter, metrics)
		}

		h.restoreLeg("mid")
		waitForLive(t, h, "v720", "a-main")

		// GEN-4's shared init, on the audio track this time: the silence is
		// decoded under the `dec3` the live encoder wrote, so a fill that had
		// needed its own init would not be a fill.
		if got := fetchInitDigest(t, h, configIDInForce(t, h, "a-main"), "a-main"); got != initBefore {
			t.Fatalf("cycle %d: the a-main init changed across an E-AC-3 fill: %x -> %x", cycle, initBefore, got)
		}
		assertNoRepeatedPosition(t, h, "a-main")
		assertNoRepeatedPosition(t, h, "v720")
	}

	records := timelineRecords(t, h)
	opened := recordsOfType(withoutFillerJoins(records), "filler.opened")
	closed := recordsOfType(withoutFillerJoins(records), "filler.closed")
	filled := filledCounts(t, h, "a-main", "v720")
	dir := h.persistReport("dolby-filler", map[string]any{
		"cycles": dolbyCycles, "fillerOpened": len(opened), "fillerClosed": len(closed),
		"audioFilledTotal": filled["a-main"], "videoFilledTotal": filled["v720"],
		"refusals": refusalCount(t, h), "initDigestAMain": initBefore,
	})
	t.Logf("%d E-AC-3 audio transits: %d filler.opened, %d filler.closed, "+
		"segments_filled_total a-main=%.0f v720=%.0f, refusals=%.0f; evidence in %s",
		dolbyCycles, len(opened), len(closed), filled["a-main"], filled["v720"], refusalCount(t, h), dir)

	if len(opened) != dolbyCycles || len(closed) != dolbyCycles {
		t.Fatalf("%d audio-only transits produced %d filler.opened and %d filler.closed, want exactly %d of each; "+
			"evidence in %s", dolbyCycles, len(opened), len(closed), dolbyCycles, dir)
	}
	if filled["v720"] != 0 {
		t.Fatalf("the video track was filled %.0f times across %d audio-only outages", filled["v720"], dolbyCycles)
	}

	// The wholeness invariants on the audio track specifically: dev-84 was a single
	// 11 ms audio frame left in a position for an hour, and it satisfied every
	// "EXTINF equals the media present" reading in this tree.
	assertHealthyPositionsAreWhole(t, h, records, 2*time.Second, "a-main", "v720")

	positions, _, err := mediaPositions(h, "a-main")
	if err != nil {
		t.Fatal(err)
	}
	report, err := ProbeAvailability(t.Context(), h.public, positions)
	requireCompleteAvailability(t, "filled E-AC-3 a-main", positions, report, err)
	h.Close()
}
