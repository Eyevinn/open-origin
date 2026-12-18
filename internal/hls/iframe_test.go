package hls

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// PKG-12's second mechanism arrives here as two documents and no new machinery:
// the multivariant playlist gains an EXT-X-I-FRAME-STREAM-INF per rendition, and
// a derived track's media playlist is an ordinary one plus EXT-X-I-FRAMES-ONLY.
// What that buys is stated in internal/iframe and measured in internal/output —
// no EXT-X-BYTERANGE, no Range handling, and renderMedia still a pure function of
// api.ManifestInput (ARC-3, HA-4).

// TestTheIFramePlaylistIsAGolden pins one derived track's whole window, which is
// the cheapest way to keep every claim below honest about the same bytes.
func TestTheIFramePlaylistIsAGolden(t *testing.T) {
	testgolden.Assert(t, "v720-iframe.m3u8",
		[]byte(mustRender(t, oneTrack(viewInstant6s, "v720-iframe"))))
}

// TestTheIFramePlaylistAtA2002msGridIsAGolden pins the cadence where the two
// EXT-X-TARGETDURATION rules differ (#607): d = 2.002s, 60 frames at
// 30000/1001, whose rounded target 2 is valid only under the version 6 the
// playlist declares, every EXTINF being 2.002.
func TestTheIFramePlaylistAtA2002msGridIsAGolden(t *testing.T) {
	testgolden.Assert(t, "v720-iframe-2002ms.m3u8",
		[]byte(mustRender(t, onGrid(oneTrack(viewInstant10s, "v720-iframe"), grid2002ms))))
}

// TestAnIFrameTrackIsNotARendition. renditions classifies by parameter sets and a
// derived track carries its parent's, so without a third class it becomes a full
// EXT-X-STREAM-INF at a fraction of its parent's bandwidth — the cheapest rung in
// the ladder, selected by every ABR player with no estimate, and decoding as one
// picture every two seconds.
//
// Asserted negatively and in both directions: the derived playlist is named by
// exactly one tag, and that tag is the I-frame one.
func TestAnIFrameTrackIsNotARendition(t *testing.T) {
	body := mustRender(t, ladder(viewInstant6s))

	for _, derived := range []string{"v1080-iframe.m3u8", "v720-iframe.m3u8", "v540-iframe.m3u8"} {
		if strings.Contains(body, "\n"+derived+"\n") {
			t.Errorf("%s is listed as an EXT-X-STREAM-INF's URI, which makes it a rung of the "+
				"ladder:\n%s", derived, body)
		}
		if got := strings.Count(body, derived); got != 1 {
			t.Errorf("%s is named %d times, want exactly once — on its own tag:\n%s",
				derived, got, body)
		}
		if !strings.Contains(body, `URI="`+derived+`"`) {
			t.Errorf("%s is not named by an EXT-X-I-FRAME-STREAM-INF:\n%s", derived, body)
		}
	}
	if got, want := strings.Count(body, "#EXT-X-I-FRAME-STREAM-INF:"), 3; got != want {
		t.Errorf("the ladder carries %d I-frame variants, want one per video rendition (%d):\n%s",
			got, want, body)
	}
}

// TestAnIFrameVariantCarriesNeitherFrameRateNorAudio. RFC 8216 §4.3.4.3 lists
// neither attribute for this tag, and both would be false: an I-frame track runs
// at one frame per position rather than at the grid's rate, and a client fetching
// it is scrubbing rather than listening, so naming an audio group would tell it to
// pull a rendition it will not play.
func TestAnIFrameVariantCarriesNeitherFrameRateNorAudio(t *testing.T) {
	for _, line := range strings.Split(mustRender(t, ladder(viewInstant6s)), "\n") {
		if !strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:") {
			continue
		}
		for _, forbidden := range []string{"FRAME-RATE=", "AUDIO="} {
			if strings.Contains(line, forbidden) {
				t.Errorf("an I-frame variant carries %s, which this tag has no attribute for:\n  %s",
					forbidden, line)
			}
		}
		for _, required := range []string{"BANDWIDTH=", "CODECS=", "RESOLUTION=", "VIDEO-RANGE=", "URI="} {
			if !strings.Contains(line, required) {
				t.Errorf("an I-frame variant does not carry %s:\n  %s", required, line)
			}
		}
	}
}

// TestTheCheapestPlayableRenditionIsStillListedFirst is the ordering trap, and it
// is not something the existing sort gives for free. An I-frame variant's
// bandwidth is far below the cheapest rendition's, so ordering every variant by
// BANDWIDTH alone puts the I-frame tags at the top of the document — ahead of the
// variant a player with no estimate picks, and that variant is one it cannot play
// at all.
func TestTheCheapestPlayableRenditionIsStillListedFirst(t *testing.T) {
	lines := strings.Split(mustRender(t, ladder(viewInstant6s)), "\n")

	firstVariant, lastLadder, firstIFrame := -1, -1, -1
	for i, line := range lines {
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			if firstVariant < 0 {
				firstVariant = i
			}
			lastLadder = i
		case strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:"):
			if firstIFrame < 0 {
				firstIFrame = i
			}
			if firstVariant < 0 {
				firstVariant = i
			}
		}
	}
	if firstIFrame < 0 || lastLadder < 0 {
		t.Fatalf("the ladder carries no I-frame variants or no renditions, so this proved nothing")
	}
	if firstIFrame < lastLadder {
		t.Errorf("an EXT-X-I-FRAME-STREAM-INF is listed before the last rendition (%d before %d)",
			firstIFrame, lastLadder)
	}
	if !strings.Contains(lines[firstVariant], "RESOLUTION=960x540") ||
		!strings.HasPrefix(lines[firstVariant], "#EXT-X-STREAM-INF:") {
		t.Errorf("the first variant listed is %q, want the cheapest playable rendition",
			lines[firstVariant])
	}
}

// TestAnIFramePlaylistDeclaresTheVersionItsTargetDurationMeans. EXT-X-MAP in a
// playlist that is not I-frames-only is version 6; in one that is, the pair is
// version 5. But EXT-X-TARGETDURATION is the rounded longest segment only from
// version 6 on, and below it the longest segment with no rounding, so an
// I-frame playlist stating the rounded target declares 6 like its parent
// (#607, decided 2026-10-02). TestTheIFramePlaylistAtA2002msGridIsAGolden shows
// the case where the two rules differ.
func TestAnIFramePlaylistDeclaresTheVersionItsTargetDurationMeans(t *testing.T) {
	derived := mustRender(t, oneTrack(viewInstant6s, "v720-iframe"))
	if !strings.Contains(derived, "#EXT-X-I-FRAMES-ONLY\n") {
		t.Errorf("a derived track's playlist does not say it is I-frames-only:\n%s", derived)
	}
	if !strings.Contains(derived, "#EXT-X-VERSION:6\n") {
		t.Errorf("the I-frame playlist does not declare version 6, the one whose "+
			"EXT-X-TARGETDURATION it states:\n%s", derived)
	}

	parent := mustRender(t, oneTrack(viewInstant6s, "v720"))
	if strings.Contains(parent, "#EXT-X-I-FRAMES-ONLY") {
		t.Errorf("a rendition's own playlist says it is I-frames-only:\n%s", parent)
	}
	if !strings.Contains(parent, "#EXT-X-VERSION:6\n") {
		t.Errorf("the rendition's playlist no longer declares version 6:\n%s", parent)
	}
}

// TestAnIFramePlaylistListsItsParentsPositionsWithItsParentsDurations. In an
// I-frames-only playlist EXTINF is the span from this I-frame to the next one, and
// that is the parent segment's duration — including GEN-8's short correction,
// because a position its parent completed short is a position the next I-frame
// arrives early after.
//
// The same rows, not a second reading of them: a derived track records no
// concealment of its own, so a figure computed from its own rows would be the
// grid's for every position and the two playlists would disagree about how long
// the same two seconds lasted.
func TestAnIFramePlaylistListsItsParentsPositionsWithItsParentsDurations(t *testing.T) {
	concealed := []api.TimelineEvent{
		api.SegmentConcealed{
			ConfigID: 7, Track: "v720", Position: firstSegment + 1,
			Policy: api.ConcealShort, Shortfall: 1760 * time.Millisecond,
			Concealed: renderEpoch.Add(4 * time.Second),
		},
	}

	derived := oneTrack(viewInstant6s, "v720-iframe")
	derived.Events = append(derived.Events, concealed...)
	parent := oneTrack(viewInstant6s, "v720")
	parent.Events = append(parent.Events, concealed...)

	derivedBody, parentBody := mustRender(t, derived), mustRender(t, parent)

	if got, want := strings.Count(derivedBody, "#EXTINF:"), strings.Count(parentBody, "#EXTINF:"); got != want {
		t.Fatalf("the I-frame playlist lists %d positions and its parent lists %d:\n%s",
			got, want, derivedBody)
	}
	for offset := range 3 {
		position := decimal(int(firstSegment) + offset)
		got := extinfBefore(derivedBody, "../7/v720-iframe/"+position+".m4s")
		want := extinfBefore(parentBody, "../7/v720/"+position+".m4s")
		if got != want {
			t.Errorf("position %s is listed at %q on the I-frame playlist and %q on its parent's",
				position, got, want)
		}
	}
	if !strings.Contains(derivedBody, "#EXTINF:0.240,") {
		t.Errorf("the I-frame playlist does not carry its parent's short position:\n%s", derivedBody)
	}
}

// TestAnIFramePlaylistCarriesItsParentsGaps. A position the packager recorded
// missing holds no bytes on either track, so a client told to skip it on the video
// playlist must be told to skip it here — and a derived track writes no
// SegmentsMissing rows at all (it is invisible to MON-11), so the rows are the
// parent's or there are none.
//
// This is the assertion that fails if the derived playlist is ever given a second
// opinion about which positions exist: the symptom in a player is a scrub that
// lands on a keyframe the video rendition has already been told is not there.
func TestAnIFramePlaylistCarriesItsParentsGaps(t *testing.T) {
	missing := []api.TimelineEvent{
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
	}

	in := oneTrack(viewInstant6s, "v720-iframe")
	in.Events = append(in.Events, missing...)
	body := mustRender(t, in)

	if got, want := strings.Count(body, "#EXT-X-GAP\n"), 1; got != want {
		t.Fatalf("the I-frame playlist carries %d gap tags, want its parent's %d:\n%s",
			got, want, body)
	}
	lines := strings.Split(body, "\n")
	marked := ""
	for i, line := range lines {
		if line == "#EXT-X-GAP" {
			marked = uriAfterExtinf(lines, i+1)
		}
	}
	if want := "../7/v720-iframe/" + decimal(int(firstSegment)+1) + ".m4s"; marked != want {
		t.Errorf("EXT-X-GAP applies to %q, want %q:\n%s", marked, want, body)
	}
}

// TestAnIFramePlaylistNamesItsOwnInit. The bytes a client parses these segments
// with are the derived track's, under the derived track's key — that is what makes
// it a track rather than a byte range, and it is the whole reason the origin serves
// both documents and all of these segments through the handlers it already had.
func TestAnIFramePlaylistNamesItsOwnInit(t *testing.T) {
	body := mustRender(t, oneTrack(viewInstant6s, "v720-iframe"))

	if !strings.Contains(body, `#EXT-X-MAP:URI="../7/v720-iframe/init-1.mp4"`) {
		t.Errorf("the I-frame playlist does not name its own init:\n%s", body)
	}
	if strings.Contains(body, `"../7/v720/init-1.mp4"`) {
		t.Errorf("the I-frame playlist names its parent's init:\n%s", body)
	}
	if strings.Contains(body, "#EXT-X-BYTERANGE") {
		t.Errorf("the I-frame playlist carries a byte range, which this design exists not to "+
			"need and which the origin does not honour:\n%s", body)
	}
}

// TestAnIFramePlaylistRestatesItsInitAfterADiscontinuity. EXT-X-MAP holds until
// the next one in an ordinary media playlist, but RFC 8216 §4.3.2.5 asks an
// I-frames-only playlist to supply it again on the first segment after each
// EXT-X-DISCONTINUITY whose resource does not begin with the init — and these
// segments never do (internal/iframe). mediastreamvalidator holds it as a MUST
// (#1025). A re-anchor keeps the Configuration, so the init restated is the same
// one, and the parent's playlist still states it once: there a MAP is a
// Configuration. A break whose first segment is a gap is still that segment, and
// so is a break the window has slid onto.
func TestAnIFramePlaylistRestatesItsInitAfterADiscontinuity(t *testing.T) {
	reanchoredAt := func(in api.ManifestInput, at time.Time) api.ManifestInput {
		in.Events = append(in.Events, api.IntervalOpened{
			ConfigID:   7,
			IntervalID: 2,
			Anchor:     api.TimingAnchor{PTS: 0, At: at},
			Opened:     at,
		})
		return in
	}
	const iframeMap = `#EXT-X-MAP:URI="../7/v720-iframe/init-1.mp4"`

	for name, build := range map[string]func(track api.TrackID) api.ManifestInput{
		"re-anchor": func(track api.TrackID) api.ManifestInput {
			return reanchoredAt(oneTrack(viewInstant6s, track), renderEpoch.Add(4*time.Second))
		},
		"re-anchor onto a gap": func(track api.TrackID) api.ManifestInput {
			in := reanchoredAt(oneTrack(viewInstant6s, track), renderEpoch.Add(4*time.Second))
			in.Events = append(in.Events, api.SegmentsMissing{
				ConfigID: 7, Track: "v720",
				From: firstSegment + 2, To: firstSegment + 3,
				Detected: renderEpoch.Add(6 * time.Second),
			})
			return in
		},
		"a window that starts on the break": func(track api.TrackID) api.ManifestInput {
			at := renderEpoch.Add(10 * time.Second)
			in := oneTrack(at, track)
			in.Window = api.Window{From: at.Add(-4 * time.Second)}
			return reanchoredAt(in, at.Add(-4*time.Second))
		},
	} {
		t.Run(name, func(t *testing.T) {
			body := mustRender(t, build("v720-iframe"))

			if got, want := strings.Count(body, "#EXT-X-DISCONTINUITY\n"), 1; got != want {
				t.Fatalf("the I-frame playlist carries %d discontinuity tags, want %d:\n%s",
					got, want, body)
			}
			if got, want := strings.Count(body, iframeMap+"\n"), 2; got != want {
				t.Errorf("the I-frame playlist states its init %d times, want %d "+
					"(at its head and after the discontinuity):\n%s", got, want, body)
			}
			lines := strings.Split(body, "\n")
			for i, line := range lines {
				if line != "#EXT-X-DISCONTINUITY" {
					continue
				}
				restated := false
				for _, tag := range lines[i+1:] {
					if strings.HasPrefix(tag, "#EXTINF:") {
						break
					}
					restated = restated || tag == iframeMap
				}
				if !restated {
					t.Errorf("the segment after the discontinuity carries no EXT-X-MAP:\n%s", body)
				}
			}

			parent := mustRender(t, build("v720"))
			if got, want := strings.Count(parent, "#EXT-X-MAP:"), 1; got != want {
				t.Errorf("the parent's playlist states %d inits for one Configuration, want %d:\n%s",
					got, want, parent)
			}
		})
	}
}
