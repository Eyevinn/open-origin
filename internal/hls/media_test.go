package hls

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The media playlist is where HLS stops being a spelling difference from DASH. An
// MPD hands a client arithmetic and lets it derive every URL; a playlist
// enumerates. So these tests are about the set of numbers, and about the two
// bounds that decide it: the live edge, and the instant the Configuration was
// anchored.

// TestAMediaPlaylistSpansThreeTargetDurationsAtEveryPhase is RFC 8216 §6.2.2
// held end to end (#607): at the shortest window the loader accepts,
// timing.MinimumWindow, a media playlist lists at least three target durations
// at every instant across a segment, not only at a boundary. The playlist lists
// whole segments, so at some phases a window of exactly three target durations
// lists less: 4.8s of a 6s window at d = 1.6s, and 4.004s at d = 2.002s for 6ms
// of every segment. The view instant is a millisecond count (NowMS), so every
// millisecond of one segment is every phase there is. The I-frame playlist
// lists its parent's positions, so it is swept too.
//
// The playlist's top is the packaged-through watermark, not the clock (#662):
// the segment that just ended is listed once its completion is published, and
// in an outage the watermark waits up to timing.DeadlineGraceSegments for the
// backstop. So every phase is swept with the watermark at the segment that just
// ended and up to that many behind it.
func TestAMediaPlaylistSpansThreeTargetDurationsAtEveryPhase(t *testing.T) {
	for _, each := range []struct {
		name string
		grid api.GridConfig
	}{
		{"d 2s", gridOf(480000, pal)},
		{"d 1.6s", gridOf(384000, pal)},
		{"d 1.5s", gridOf(360000, pal)},
		{"d 1.4s", gridOf(336000, pal)},
		{"d 2.002s", grid2002ms},
		{"d 6.006s", gridOf(1441440, ntsc)},
	} {
		for _, track := range []api.TrackID{"v720", "v720-iframe"} {
			t.Run(each.name+"/"+string(track), func(t *testing.T) {
				spansThreeTargetDurations(t, each.grid, track)
			})
		}
	}
}

// spansThreeTargetDurations is the sweep above for one grid and one track.
func spansThreeTargetDurations(t *testing.T, grid api.GridConfig, track api.TrackID) {
	t.Helper()
	d := timing.SegmentDuration(grid)
	window := timing.MinimumWindow(d)
	for lag := range timing.DeadlineGraceSegments + 1 {
		for phase := time.Duration(0); phase < d; phase += time.Millisecond {
			// Well past the Configuration's opening, so the window and not
			// the handover is what bounds the list.
			at := renderEpoch.Add(window + 2*d + phase)
			in := onGrid(oneTrack(at, track), grid)
			in.Window = api.Window{From: at.Add(-window)}
			through := timing.SegmentAt(grid, at) - 1 - lag
			in.PackagedThrough = map[api.TrackID]int64{"v720": through, track: through}
			spansThree(t, mustRender(t, in), window, phase, d, lag)
		}
	}
}

// spansThree checks one rendered playlist of the sweep above.
func spansThree(t *testing.T, body string, window, phase, d time.Duration, lag int64) {
	t.Helper()
	target := time.Duration(attribute(t, body, "#EXT-X-TARGETDURATION:")) * time.Second
	var listed time.Duration
	for _, line := range strings.Split(body, "\n") {
		if value, ok := strings.CutPrefix(line, "#EXTINF:"); ok {
			seconds, err := strconv.ParseFloat(strings.TrimSuffix(value, ","), 64)
			if err != nil {
				t.Fatalf("EXTINF %q: %v", line, err)
			}
			listed += time.Duration(math.Round(seconds*1000)) * time.Millisecond
		}
	}
	if listed < 3*target {
		t.Fatalf("window %s, %s into a segment of d %s, watermark %d behind: the playlist lists %s, "+
			"less than three target durations (3 × %s):\n%s", window, phase, d, lag, listed, target, body)
	}
}

// TestTheMediaPlaylistIsAGolden pins one rendition's whole window.
func TestTheMediaPlaylistIsAGolden(t *testing.T) {
	testgolden.Assert(t, "v720.m3u8", []byte(mustRender(t, oneTrack(viewInstant6s, "v720"))))
}

// TestTheSameWindowRendersTheSameBytesEveryTime. The narrowed map has one entry, so
// map order cannot reorder it — but the events slice and the segment loop can, and
// a document whose bytes moved between two renders of one input is the failure HA-4
// forbids wherever it comes from.
func TestTheSameWindowRendersTheSameBytesEveryTime(t *testing.T) {
	in := oneTrack(viewInstant6s, "v720")
	first := mustRender(t, in)

	for range 32 {
		if again := mustRender(t, in); again != first {
			t.Fatalf("two renders of one window differ:\n%s\n---\n%s", first, again)
		}
	}
}

// TestThePlaylistListsOnlyItsOwnTrack: the track selector is a narrowed Inits and
// nothing else, so the whole of "this document is about v720" has to be visible in
// the paths and in the one EXT-X-MAP.
func TestThePlaylistListsOnlyItsOwnTrack(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720"))

	if got, want := strings.Count(body, "#EXT-X-MAP:"), 1; got != want {
		t.Errorf("the playlist carries %d EXT-X-MAP tags, want %d:\n%s", got, want, body)
	}
	if want := `#EXT-X-MAP:URI="../7/v720/init-1.mp4"`; !strings.Contains(body, want) {
		t.Errorf("the playlist does not carry %s:\n%s", want, body)
	}
	for _, other := range []string{"v1080", "v540", "a-main"} {
		if strings.Contains(body, other) {
			t.Errorf("v720's playlist mentions %s:\n%s", other, body)
		}
	}
}

// TestTheMediaSequenceIsTheGridPosition. A media sequence number that was an index
// into the window would mean a different instant on every rendition and on every
// reload, and a player switching renditions asks the new one for the number the old
// one stopped at. On a wall-clock grid the only number with that property is the
// grid position itself — the same number DASH's $Number$ carries and the store keys
// by (PKG-6, ARC-1).
func TestTheMediaSequenceIsTheGridPosition(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720"))

	if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(int(firstSegment)); !strings.Contains(body, want) {
		t.Errorf("the playlist does not carry %s:\n%s", want, body)
	}
	for offset := range 3 {
		want := "../7/v720/" + decimal(int(firstSegment)+offset) + ".m4s"
		if !strings.Contains(body, want) {
			t.Errorf("the playlist does not list %s:\n%s", want, body)
		}
	}
}

// TestTheSegmentBeingWrittenIsNotListed. Segment N covers [d·N, d·(N+1)), so at the
// view instant the segment containing it is still being appended to. The origin will
// serve it, growing, to a client that asks for it (OUT-7) — but listing it with a
// full EXTINF states a duration the bytes do not have, which is a stall for every
// player that trusts the number. It is also the instant DASH makes a segment
// available at, so the two protocols advertise one live edge.
func TestTheSegmentBeingWrittenIsNotListed(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720"))

	inProgress := "../7/v720/" + decimal(int(firstSegment)+3) + ".m4s"
	if strings.Contains(body, inProgress) {
		t.Errorf("the playlist lists %s, which is still being written:\n%s", inProgress, body)
	}
	if got, want := strings.Count(body, "#EXTINF:"), 3; got != want {
		t.Errorf("the playlist lists %d segments six seconds in, want %d:\n%s", got, want, body)
	}
}

// TestTheWindowNeverPrecedesTheAnchor. The window a caller asks for is a duration
// back from the view instant and knows nothing about when the channel started, so
// without the second bound a channel two segments old would advertise a minute of
// segments that were never written — and every one of them a 404 a player counts
// against the rendition.
func TestTheWindowNeverPrecedesTheAnchor(t *testing.T) {
	in := oneTrack(renderEpoch.Add(4*time.Second), "v720")
	in.Window = api.Window{From: renderEpoch.Add(-time.Hour)}

	body := mustRender(t, in)
	if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(int(firstSegment)); !strings.Contains(body, want) {
		t.Errorf("the playlist does not start at the anchored segment (%s):\n%s", want, body)
	}
	if got, want := strings.Count(body, "#EXTINF:"), 2; got != want {
		t.Errorf("the playlist lists %d segments, want the %d the channel has produced:\n%s",
			got, want, body)
	}
}

// TestAShorterWindowTrimsTheOldSegments is the sliding half of the same rule: the
// advertised depth is the one operator knob DASH states as timeShiftBufferDepth, so
// the two protocols have to trim at the same instant.
func TestAShorterWindowTrimsTheOldSegments(t *testing.T) {
	at := renderEpoch.Add(10 * time.Second)
	in := oneTrack(at, "v720")
	in.Window = api.Window{From: at.Add(-4 * time.Second)}

	body := mustRender(t, in)
	if got, want := strings.Count(body, "#EXTINF:"), 2; got != want {
		t.Errorf("a four-second window lists %d segments, want %d:\n%s", got, want, body)
	}
	if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(int(firstSegment)+3); !strings.Contains(body, want) {
		t.Errorf("the playlist does not start at %s:\n%s", want, body)
	}
}

// TestNeitherHLSDocumentIsServedUntilTheFirstSegment: a Configuration that opened
// this second has no complete segment, and a live playlist with EXT-X-MAP and no
// segment is one players do not reload — Safari's native engine fails it with
// MEDIA_ERR_DECODE, hls.js raises levelEmptyError (#338). So until the first
// segment completes, the media playlist and the multivariant playlist that
// names it are api.ErrNothingListed, on which the origin holds the request
// (internal/output's hold_test.go). From the first segment both render, and the
// media playlist lists it.
func TestNeitherHLSDocumentIsServedUntilTheFirstSegment(t *testing.T) {
	for offset := time.Duration(0); offset <= 2*time.Second; offset += 250 * time.Millisecond {
		at := renderEpoch.Add(offset)
		documents := map[string]api.ManifestInput{
			"index.m3u8": ladder(at), "v720.m3u8": oneTrack(at, "v720"), "a-main.m3u8": oneTrack(at, "a-main"),
		}
		for name, in := range documents {
			body, _, err := api.RenderManifest(in)
			if offset < 2*time.Second {
				if !errors.Is(err, api.ErrNothingListed) {
					t.Errorf("%s at +%s, before the first segment completes: err = %v, want api.ErrNothingListed; body:\n%s",
						name, offset, err, body)
				}
				continue
			}
			if err != nil {
				t.Errorf("%s at +%s, once the first segment is complete: %v", name, offset, err)
				continue
			}
			if name != "index.m3u8" && strings.Count(string(body), "#EXTINF:") != 1 {
				t.Errorf("%s at +%s lists %d segments, want the first one:\n%s",
					name, offset, strings.Count(string(body), "#EXTINF:"), body)
			}
		}
	}
}

// TestTheLadderWaitsForEveryRenditionAPlayerStartsOn: the multivariant playlist
// is the document a client asks for first, so it is held until every video and
// audio playlist it names lists a segment — one that sent a client to a
// rendition answering 404 would be a ladder it cannot start on (#338). An
// I-frame playlist does not hold it: no player starts on one, which is also why
// internal/dash names none.
func TestTheLadderWaitsForEveryRenditionAPlayerStartsOn(t *testing.T) {
	in := ladder(viewInstant6s)
	in.PackagedThrough = map[api.TrackID]int64{"a-main": firstSegment - 1}
	if _, _, err := renderMultivariant(in); !errors.Is(err, api.ErrNothingListed) {
		t.Errorf("a ladder whose audio playlist lists nothing: err = %v, want api.ErrNothingListed", err)
	}

	in.PackagedThrough = map[api.TrackID]int64{"v720-iframe": firstSegment - 1}
	if _, _, err := renderMultivariant(in); err != nil {
		t.Errorf("a ladder whose one I-frame playlist lists nothing: %v, want the ladder", err)
	}
}

// TestTheTargetDurationComesFromTheGridRatherThanTheWindow. EXT-X-TARGETDURATION
// MUST NOT change over a playlist's lifetime, and a figure computed from whatever
// happens to be in the window would move as the window slid — which would move the
// polling cadence of every player at once. On a wall-clock grid d is the answer and
// it is immutable, so this is one of the few HLS tags that needs no state at all.
func TestTheTargetDurationComesFromTheGridRatherThanTheWindow(t *testing.T) {
	for _, at := range []time.Time{
		renderEpoch.Add(2 * time.Second), renderEpoch.Add(4 * time.Second), renderEpoch.Add(time.Hour),
	} {
		body := mustRender(t, oneTrack(at, "v720"))
		if !strings.Contains(body, "#EXT-X-TARGETDURATION:2\n") {
			t.Errorf("at %s the playlist states a different target duration:\n%s", at, body)
		}
	}
}

// TestTheVersionCoversTheTagsTheDocumentCarries: EXT-X-MAP in a playlist that is
// not I-frames-only requires version 6, and a playlist that under-declares is one a
// client is entitled to refuse. It is computed from the contents rather than
// asserted so a tag added later cannot leave the claim behind.
func TestTheVersionCoversTheTagsTheDocumentCarries(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720"))

	if !strings.Contains(body, "#EXT-X-VERSION:6\n") {
		t.Errorf("a playlist carrying EXT-X-MAP declares a version below 6:\n%s", body)
	}
}

// TestTheFirstSegmentIsDatedAndTheRestAreDerived. EXT-X-PROGRAM-DATE-TIME is what
// ties a media sequence number to the wall clock, which is the whole point of a
// wall-clock grid — but every later segment's date is the previous one plus its
// EXTINF, and on this grid that derivation is exact. Repeating the tag would restate
// a fact the client already has.
func TestTheFirstSegmentIsDatedAndTheRestAreDerived(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720"))

	if got, want := strings.Count(body, "#EXT-X-PROGRAM-DATE-TIME:"), 1; got != want {
		t.Errorf("the playlist carries %d date tags, want %d:\n%s", got, want, body)
	}
	// The date is the grid boundary the first listed segment starts at, which is
	// the instant the Configuration was anchored to.
	if want := "#EXT-X-PROGRAM-DATE-TIME:" + renderEpoch.Format(time.RFC3339); !strings.Contains(body, want) {
		t.Errorf("the playlist does not date its first segment %s:\n%s", want, body)
	}
}

// TestAMissingSpanRendersAsEXTXGAP is the fix for the failure
// 12-manual-verification-players.md recorded: a dead rendition's playlist kept
// advertising segments that 404, and with no EXT-X-GAP a client that reached one
// had been told nothing, so both hls.js and dash.js retried it forever instead of
// switching away. A gap is still listed, with the duration the grid says it
// should have had, and flagged.
func TestAMissingSpanRendersAsEXTXGAP(t *testing.T) {
	in := oneTrack(viewInstant6s, "v720")
	// Two rows — open, then the closing amendment internal/packager appends
	// once the track recovers — is what a *closed* one-position span looks
	// like on the wire (a single row means still open, and renders extended
	// to the live edge instead; see TestAStillOpenSpanExtendsToTheLiveEdge).
	in.Events = append(in.Events,
		api.SegmentsMissing{
			ConfigID: 7, Track: "v720",
			From: firstSegment + 1, To: firstSegment + 2,
			Detected: renderEpoch.Add(4 * time.Second),
		},
		api.SegmentsMissing{
			ConfigID: 7, Track: "v720",
			From: firstSegment + 1, To: firstSegment + 2,
			Detected: renderEpoch.Add(4200 * time.Millisecond),
		},
	)

	body := mustRender(t, in)

	if got, want := strings.Count(body, "#EXT-X-GAP\n"), 1; got != want {
		t.Fatalf("the playlist carries %d gap tags, want %d:\n%s", got, want, body)
	}

	lines := strings.Split(body, "\n")
	gapSegment := ""
	for i, line := range lines {
		if line == "#EXT-X-GAP" {
			gapSegment = uriAfterExtinf(lines, i+1)
		}
	}
	want := "../7/v720/" + decimal(int(firstSegment)+1) + ".m4s"
	if gapSegment != want {
		t.Errorf("EXT-X-GAP applies to %q, want %q:\n%s", gapSegment, want, body)
	}
	// The gap still carries its EXTINF: the missing span is listed, not hidden —
	// a client that skips a gap has to know how far it advanced the media
	// sequence by doing so.
	if got, want := strings.Count(body, "#EXTINF:"), 3; got != want {
		t.Errorf("a one-segment gap changed the segment count to %d, want %d:\n%s", got, want, body)
	}
}

// TestAMissingSpanOutsideTheWindowIsNotRendered: a stall that happened before the
// current live window is not a fact this playlist has anything to say about — the
// window's own bounds already decide what is listed.
func TestAMissingSpanOutsideTheWindowIsNotRendered(t *testing.T) {
	in := oneTrack(viewInstant6s, "v720")
	// Closed (two rows) — an old, long-since-recovered outage. A single row
	// this far back would be read as still open and would paint the *current*
	// window with it (see TestAStillOpenSpanExtendsToTheLiveEdge), which is
	// exactly the failure mode this test would otherwise not be able to tell
	// apart from the one it means to check.
	in.Events = append(in.Events,
		api.SegmentsMissing{
			ConfigID: 7, Track: "v720",
			From: firstSegment - 100, To: firstSegment - 99,
			Detected: renderEpoch,
		},
		api.SegmentsMissing{
			ConfigID: 7, Track: "v720",
			From: firstSegment - 100, To: firstSegment - 99,
			Detected: renderEpoch.Add(time.Millisecond),
		},
	)

	body := mustRender(t, in)
	if strings.Contains(body, "#EXT-X-GAP") {
		t.Errorf("a span outside the window still rendered a gap:\n%s", body)
	}
}

// TestAStillOpenSpanExtendsToTheBackstopsFrontier is the point of the
// coalescing change: internal/packager appends exactly one row while an outage
// is ongoing, and this window must still mark the positions that row's own To
// had not reached when it was appended.
//
// As far as the backstop can have reached at the view instant, and not one
// position further. The extension is an estimate of what the backstop has
// resolved, and the backstop cannot have resolved a position whose grace has
// not elapsed — so extending to the live edge marked positions nobody had ruled
// on, which is the false mark TestAPositionPastItsEndButNotItsDeadlineIsNotListed
// refuses at the other end of the same window. Live, those were the positions a
// fill was about to write, and the mark was taken back when the span closed:
// Apple's `gap mode not match previous playlist`, four CRITICAL MUST fix (#21).
func TestAStillOpenSpanExtendsToTheBackstopsFrontier(t *testing.T) {
	in := oneTrack(viewInstant10s, "v720")
	// The track died before the window opened, which is what leaves the whole
	// run to the span rather than to production.
	in.PackagedThrough = map[api.TrackID]int64{"v720": firstSegment - 1}
	in.Events = append(in.Events, api.SegmentsMissing{
		ConfigID: 7, Track: "v720",
		From: firstSegment, To: firstSegment + 1,
		Detected: renderEpoch,
	})

	body := mustRender(t, in)

	// firstSegment..firstSegment+2 are inside the grace's reach, and the one
	// recorded row must not cap the gap at just the first of them.
	if got, want := strings.Count(body, "#EXT-X-GAP\n"), 3; got != want {
		t.Errorf("a still-open span rendered %d gaps, want the %d positions the backstop can have "+
			"ruled on:\n%s", got, want, body)
	}
	unruled := "../7/v720/" + decimal(int(firstSegment)+3) + ".m4s"
	if strings.Contains(body, unruled) {
		t.Errorf("%s is inside the grace and was marked or listed anyway:\n%s", unruled, body)
	}
}

// TestAMissingSpanOnAnotherTrackIsNotRendered: the gap is per track, so one
// rendition's stall must not paint every other rendition's playlist with it.
func TestAMissingSpanOnAnotherTrackIsNotRendered(t *testing.T) {
	in := oneTrack(viewInstant6s, "v720")
	in.Events = append(in.Events, api.SegmentsMissing{
		ConfigID: 7,
		Track:    "v1080",
		From:     firstSegment + 1,
		To:       firstSegment + 2,
		Detected: renderEpoch.Add(4 * time.Second),
	})

	body := mustRender(t, in)
	if strings.Contains(body, "#EXT-X-GAP") {
		t.Errorf("v1080's gap leaked into v720's playlist:\n%s", body)
	}
}

// TestAReanchorIsADiscontinuity: every Interval beyond a Configuration's first
// is a re-anchor (TIME-8), and a client's media-time bookkeeping resets there.
func TestAReanchorIsADiscontinuity(t *testing.T) {
	in := oneTrack(viewInstant6s, "v720")
	reanchorAt := renderEpoch.Add(4 * time.Second)
	in.Events = append(in.Events, api.IntervalOpened{
		ConfigID:   7,
		IntervalID: 2,
		Anchor:     api.TimingAnchor{PTS: 0, At: reanchorAt},
		Opened:     reanchorAt,
	})

	body := mustRender(t, in)

	if got, want := strings.Count(body, "#EXT-X-DISCONTINUITY\n"), 1; got != want {
		t.Fatalf("the playlist carries %d discontinuity tags, want %d:\n%s", got, want, body)
	}
	// A discontinuity inside the window contributes nothing to the starting
	// sequence, which is why the library omits the tag entirely at zero rather
	// than printing it: EXT-X-DISCONTINUITY-SEQUENCE is what a client joining
	// mid-window needs, and this one did not.
	if strings.Contains(body, "#EXT-X-DISCONTINUITY-SEQUENCE:") {
		t.Errorf("a discontinuity inside the window must not move the starting sequence:\n%s", body)
	}

	lines := strings.Split(body, "\n")
	discSegment := ""
	for i, line := range lines {
		if line == "#EXT-X-DISCONTINUITY" {
			discSegment = uriAfterExtinf(lines, i+1)
		}
	}
	want := "../7/v720/" + decimal(int(firstSegment)+2) + ".m4s"
	if discSegment != want {
		t.Errorf("the discontinuity applies to %q, want %q (segment at %s):\n%s",
			discSegment, want, reanchorAt, body)
	}
}

// TestADiscontinuityBeforeTheWindowMovesTheStartingSequence. A client joining
// mid-window still has to count discontinuities that happened before the first
// segment this playlist lists, because EXT-X-DISCONTINUITY-SEQUENCE is what lets
// it reconcile media time across a rendition switch.
func TestADiscontinuityBeforeTheWindowMovesTheStartingSequence(t *testing.T) {
	at := renderEpoch.Add(10 * time.Second)
	in := oneTrack(at, "v720")
	in.Window = api.Window{From: at.Add(-4 * time.Second)}
	reanchorAt := renderEpoch.Add(2 * time.Second)
	in.Events = append(in.Events, api.IntervalOpened{
		ConfigID:   7,
		IntervalID: 2,
		Anchor:     api.TimingAnchor{PTS: 0, At: reanchorAt},
		Opened:     reanchorAt,
	})

	body := mustRender(t, in)
	if !strings.Contains(body, "#EXT-X-DISCONTINUITY-SEQUENCE:1\n") {
		t.Errorf("the starting sequence did not count the earlier discontinuity:\n%s", body)
	}
	if strings.Contains(body, "#EXT-X-DISCONTINUITY\n") {
		t.Errorf("a discontinuity before the window must not also be tagged inside it:\n%s", body)
	}
}

// uriAfterExtinf reads the segment URI two lines after an #EXTINF tag starting
// at from, which is the shape hls-m3u8 always writes a segment in: EXTINF, then
// the URI, with any per-segment tags (gap, discontinuity, date) between them.
func uriAfterExtinf(lines []string, from int) string {
	for i := from; i < len(lines); i++ {
		if strings.HasPrefix(lines[i], "#EXTINF:") {
			continue
		}
		if strings.HasPrefix(lines[i], "#") {
			continue
		}
		if lines[i] == "" {
			continue
		}
		return lines[i]
	}
	return ""
}

// TestAMediaPlaylistRefusesAWholeLadder. The narrowing is the whole of the track
// selector, so handing this renderer four tracks is a bridge that forgot to narrow —
// and the honest failure is a refusal naming the count, not whichever rendition the
// map iterated first.
func TestAMediaPlaylistRefusesAWholeLadder(t *testing.T) {
	in := ladder(viewInstant6s)
	in.Protocol = ProtocolMedia

	_, _, err := api.RenderManifest(in)
	if err == nil {
		t.Fatal("a four-track input rendered as one rendition's playlist")
	}
	if !strings.Contains(err.Error(), "one track") {
		t.Errorf("the error does not say what it wanted: %v", err)
	}
}

// The packaged-through watermark. The three tests below are the whole of the
// head-of-outage defect 17-manual-verification-players-phase-4.md recorded, and
// the arithmetic they turn on is worth stating once. At d = 2 s and a view
// instant six seconds in, position firstSegment+2 covers [4 s, 6 s): its nominal
// end has just passed, so the predictive bound lists it — while its deadline, d·(N+1) plus
// one d of grace, does not fall until 8 s. Those two seconds are the race, and
// they are why the third test's view instant is the one it is rather than a round
// number chosen for looks.

// TestAWatermarkAtTheLiveEdgeSpendsNoLatency is the property the whole design
// rests on: in healthy operation the watermark is at or past the newest position
// the predictive bound would list, so clamping to it must change nothing at all. Asserted as byte-identity against
// the same render with no watermark, because "the same number of segments" would
// still pass if the window had slid.
func TestAWatermarkAtTheLiveEdgeSpendsNoLatency(t *testing.T) {
	unclaimed := mustRender(t, oneTrack(viewInstant6s, "v720"))

	in := oneTrack(viewInstant6s, "v720")
	in.PackagedThrough = map[api.TrackID]int64{"v720": firstSegment + 2}
	claimed := mustRender(t, in)

	if claimed != unclaimed {
		t.Errorf("a healthy watermark changed the playlist:\n--- with ---\n%s\n--- without ---\n%s",
			claimed, unclaimed)
	}
}

// TestAnOutageStillListsItsMarkedRun is the regression this change must not
// make. EXT-X-GAP is what lets a client leave a dead rendition (Phase 3's item 3),
// so trimming the window to the watermark must stop at a position a recorded span
// accounts for rather than walking straight through it — otherwise closing the
// head of an outage would silently reopen the failure the marking exists to fix.
func TestAnOutageStillListsItsMarkedRun(t *testing.T) {
	in := oneTrack(viewInstant10s, "v720")
	in.PackagedThrough = map[api.TrackID]int64{"v720": firstSegment}
	// One row: the span is open, so it extends to the backstop's frontier,
	// which at this instant is what covers both positions above the watermark.
	in.Events = append(in.Events, api.SegmentsMissing{
		ConfigID: 7, Track: "v720",
		From: firstSegment + 1, To: firstSegment + 2,
		Detected: renderEpoch.Add(4 * time.Second),
	})

	body := mustRender(t, in)

	if got, want := strings.Count(body, "#EXTINF:"), 3; got != want {
		t.Errorf("an open outage listed %d segments, want %d — a marked position was trimmed:\n%s",
			got, want, body)
	}
	if got, want := strings.Count(body, "#EXT-X-GAP\n"), 2; got != want {
		t.Errorf("the outage rendered %d gap tags, want %d:\n%s", got, want, body)
	}
}

// TestAPositionPastItsEndButNotItsDeadlineIsNotListed is the defect itself. The
// packager has not called firstSegment+2 missing — its deadline is two seconds
// away — and nothing produced it either, so the playlist has no business naming
// it. Before the watermark it was listed bare, and a client that fetched it got a
// 404 hls.js escalates to fatal on a rendition with no alternate.
func TestAPositionPastItsEndButNotItsDeadlineIsNotListed(t *testing.T) {
	in := oneTrack(viewInstant6s, "v720")
	in.PackagedThrough = map[api.TrackID]int64{"v720": firstSegment + 1}

	body := mustRender(t, in)

	if got, want := strings.Count(body, "#EXTINF:"), 2; got != want {
		t.Fatalf("the playlist listed %d segments, want %d:\n%s", got, want, body)
	}
	unproduced := "../7/v720/" + decimal(int(firstSegment)+2) + ".m4s"
	if strings.Contains(body, unproduced) {
		t.Errorf("%s was advertised with nothing said about it:\n%s", unproduced, body)
	}
	// Trimmed, not marked: a position nobody has ruled on is not a gap, and
	// saying it is would be the false mark shortening the grace was rejected for.
	if strings.Contains(body, "#EXT-X-GAP") {
		t.Errorf("an unadjudicated position was marked as a gap:\n%s", body)
	}
}

// TestATrackWithNoWatermarkKeepsThePredictiveEdge: absence is no evidence rather
// than no production. A golden test, an adapter compiled before the field existed
// and a view service with no checkpoint all render as they did before it.
func TestATrackWithNoWatermarkKeepsThePredictiveEdge(t *testing.T) {
	in := oneTrack(viewInstant6s, "v720")
	// A claim about a different rendition entirely, so the map is non-nil and
	// the lookup still misses — the case a nil map cannot tell apart.
	in.PackagedThrough = map[api.TrackID]int64{"v1080": firstSegment}

	body := mustRender(t, in)
	if got, want := strings.Count(body, "#EXTINF:"), 3; got != want {
		t.Errorf("an unclaimed track listed %d segments, want the predictive %d:\n%s", got, want, body)
	}
}

// TestAShortConcealedPositionListsItsRealDuration is #70's first defect. EXTINF
// is the segment's duration (RFC 8216 §4.3.2.1), and a position the packager
// completed short under GEN-8's short policy holds less than the grid says —
// measured, 6 frames and 0.24 s advertised as 2.000, which a player buffers and
// then starves on. The truth is already on the timeline, so the playlist states
// it from there and from nothing else (ARC-3); a padded or spliced position is
// full length by construction and stays nominal, and another track's damage is
// not this rendition's.
func TestAShortConcealedPositionListsItsRealDuration(t *testing.T) {
	in := oneTrack(viewInstant6s, "v720")
	in.Events = append(in.Events,
		api.SegmentConcealed{
			ConfigID: 7, Track: "v720", Position: firstSegment + 1,
			Policy: api.ConcealShort, Shortfall: 1760 * time.Millisecond,
			Concealed: renderEpoch.Add(4 * time.Second),
		},
		api.SegmentConcealed{
			ConfigID: 7, Track: "v720", Position: firstSegment + 2,
			Policy: api.ConcealSplice, Shortfall: 1080 * time.Millisecond,
			Concealed: renderEpoch.Add(6 * time.Second),
		},
		api.SegmentConcealed{
			ConfigID: 7, Track: "a-main", Position: firstSegment,
			Policy: api.ConcealShort, Shortfall: 1720 * time.Millisecond,
			Concealed: renderEpoch.Add(2 * time.Second),
		},
	)

	body := mustRender(t, in)

	for offset, want := range map[int]string{0: "#EXTINF:2.000,", 1: "#EXTINF:0.240,", 2: "#EXTINF:2.000,"} {
		uri := "../7/v720/" + decimal(int(firstSegment)+offset) + ".m4s"
		if got := extinfBefore(body, uri); got != want {
			t.Errorf("%s is listed under %q, want %q:\n%s", uri, got, want, body)
		}
	}
	// The row changes one number and nothing else: no marker, because the
	// origin answers 200 for these bytes, and no change to the target duration,
	// which is d's and must not move over a playlist's lifetime.
	if strings.Contains(body, "#EXT-X-GAP") {
		t.Errorf("a concealed position rendered a gap marker over bytes the origin serves:\n%s", body)
	}
	if !strings.Contains(body, "#EXT-X-TARGETDURATION:2\n") {
		t.Errorf("a short position moved the target duration:\n%s", body)
	}
}

// TestAPadItsGeneratorLeftShortListsItsRealDuration is #1412's half in this
// renderer: an audio position pad was configured for and the generator returned
// nothing for holds one AAC frame (1024 ticks at 48 kHz), and the packager's
// row states the answer applied, short, with the 94976 ticks it lacks. It is
// listed at nominal less that, one frame's 0.021 s.
func TestAPadItsGeneratorLeftShortListsItsRealDuration(t *testing.T) {
	in := oneTrack(viewInstant6s, "a-main")
	in.Events = append(in.Events, api.SegmentConcealed{
		ConfigID: 7, Track: "a-main", Position: firstSegment + 1,
		Policy: api.ConcealShort, Shortfall: time.Duration(94976) * time.Second / 48000,
		Concealed: renderEpoch.Add(4 * time.Second),
	})

	body := mustRender(t, in)
	uri := "../7/a-main/" + decimal(int(firstSegment)+1) + ".m4s"
	if got, want := extinfBefore(body, uri), "#EXTINF:0.021,"; got != want {
		t.Errorf("%s is listed under %q, want %q:\n%s", uri, got, want, body)
	}
}

// extinfBefore is the #EXTINF tag a URI is listed under: the nearest one above
// it, since hls-m3u8 writes any per-segment tags between the two.
func extinfBefore(body, uri string) string {
	extinf := ""
	for _, line := range strings.Split(body, "\n") {
		if strings.HasPrefix(line, "#EXTINF:") {
			extinf = line
		}
		if line == uri {
			return extinf
		}
	}
	return ""
}

// --- fixtures -------------------------------------------------------------

// pal and ntsc are the two frame rates the grids below are whole frames of.
var (
	pal  = api.Rational{Num: 25, Den: 1}
	ntsc = api.Rational{Num: 30000, Den: 1001}
)

// gridOf is the ladder's grid, timescale 240000 from the Unix epoch, with a
// segment of ticks at rate.
func gridOf(ticks int64, rate api.Rational) api.GridConfig {
	return api.GridConfig{
		SegmentDuration:   ticks,
		Timescale:         240000,
		FrameRate:         rate,
		AvailabilityStart: time.Unix(0, 0).UTC(),
	}
}

// grid2002ms is the 29.97 fps cadence: d = 2.002s, 60 frames at 30000/1001, a
// d whose rounded target duration is not d.
var grid2002ms = gridOf(480480, ntsc)

// onGrid is in with its Configuration on grid instead, in the input and in the
// event that opened it.
func onGrid(in api.ManifestInput, grid api.GridConfig) api.ManifestInput {
	in.Grid = grid
	in.Events = slices.Clone(in.Events)
	for i, event := range in.Events {
		if opened, ok := event.(api.ConfigurationOpened); ok {
			opened.Grid = grid
			in.Events[i] = opened
		}
	}
	return in
}

// oneTrack is the ladder with Inits narrowed to one rendition, which is exactly what
// internal/output's bridge hands this renderer.
func oneTrack(at time.Time, track api.TrackID) api.ManifestInput {
	in := ladder(at)
	in.Protocol = ProtocolMedia
	in.Inits = map[api.TrackID]api.InitRef{track: in.Inits[track]}
	return in
}

// TestAnAdoptedWindowListsItsOutageInsideOneRun is #119's half of this renderer:
// nothing new, which is the claim worth asserting.
//
// A restart that resumes its namespace reaches its Configuration's anchor back
// to the oldest position the volume holds and records the outage between that
// media and its own first position as a closed missing span. This renderer has
// had everything it needs for that since the gap tag went in: the playlist is
// floored at the handover, the span becomes EXT-X-GAP, and the media sequence
// stays the grid position of the first segment listed — so the adopted window,
// the outage and this run's own positions are one contiguous run a client counts
// through without its media sequence ever meaning two different instants.
//
// The one thing that would break it is the outage splitting the document into
// two runs, which a media playlist cannot express at all: every segment after a
// hole would be numbered as the one before it plus one, and every media
// sequence number past the hole would stop being its grid position.
func TestAnAdoptedWindowListsItsOutageInsideOneRun(t *testing.T) {
	at := renderEpoch.Add(20 * time.Second)
	in := oneTrack(at, "v720")

	// The volume holds the first three positions, the restart cost the next
	// four, and this process has produced from there to the live edge. The
	// Configuration was opened at the restart, which is well after the Interval
	// this run anchored back to where that media begins — the shape a resumption
	// writes, and one no other fixture in this package produces.
	// Both log rows were recorded at the restart; only the anchor reaches back
	// to where that media begins, which is the shape a resumption writes and no
	// other fixture in this package produces.
	const adopted, resumedAt = 3, 7
	restart := timing.InstantOfSegment(in.Grid, firstSegment+resumedAt)
	for i, event := range in.Events {
		switch row := event.(type) {
		case api.ConfigurationOpened:
			row.Opened = restart
			in.Events[i] = row
		case api.IntervalOpened:
			row.Opened = restart
			in.Events[i] = row
		}
	}
	in.PackagedThrough = map[api.TrackID]int64{"v720": firstSegment + 9}
	in.RetainedFrom = map[api.TrackID]int64{"v720": firstSegment}
	in.Events = append(in.Events,
		api.SegmentsMissing{
			ConfigID: 7, Track: "v720",
			From: firstSegment + adopted, To: firstSegment + resumedAt,
			Detected: at,
		},
		api.SegmentsMissing{
			ConfigID: 7, Track: "v720",
			From: firstSegment + adopted, To: firstSegment + resumedAt,
			Detected: at,
		},
	)

	body := mustRender(t, in)

	if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(int(firstSegment)); !strings.Contains(body, want) {
		t.Errorf("the playlist does not begin at the oldest position the volume holds (%s); a "+
			"resumed run that began at the live edge would list the previous window for nobody "+
			"(#119):\n%s", want, body)
	}
	if got, want := strings.Count(body, "#EXTINF:"), 10; got != want {
		t.Errorf("the playlist lists %d positions, want %d — the adopted window, the outage and "+
			"this run's own, in one run:\n%s", got, want, body)
	}
	if got, want := strings.Count(body, "#EXT-X-GAP\n"), resumedAt-adopted; got != want {
		t.Errorf("the playlist marks %d positions a gap, want %d — the outage is listed and "+
			"flagged, never omitted, or the media sequence stops being the grid position:\n%s",
			got, want, body)
	}
	for seg := firstSegment; seg < firstSegment+10; seg++ {
		if uri := "../7/v720/" + decimal(int(seg)) + ".m4s"; !strings.Contains(body, uri) {
			t.Errorf("the playlist does not list %s; a run with a hole in it is two runs, which a "+
				"media playlist has no way to express:\n%s", uri, body)
		}
	}
}
