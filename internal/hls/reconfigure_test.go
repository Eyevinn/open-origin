package hls

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The reconfiguration tests. Everything here is a fact a single-Configuration
// channel could not have, and the whole suite was blind to all of it: every
// fixture in this package carried one ConfigurationOpened row, so "the playlist
// describes the Configuration in force" and "the playlist describes the channel"
// read identically.
//
// What that hid is measured rather than argued. A media playlist clipped to the
// Configuration in force renders, for a moment after a reconfiguration, as a
// valid, live, *empty* playlist — and hls.js escalates an empty level to
// networkError/levelEmptyError with fatal=true on a rendition with no alternate,
// at 1 of 2 boundaries before internal/dash's Period fix and 1 of 3 after it
// (24-manual-verification-dash-periods.md). The emptiness was honest about the
// new Configuration and wrong about the channel.
//
// internal/channel's reconfigure_test.go (same basename) proves the layer under
// this one: that the Sink itself opens a new Configuration on a paramset
// change. internal/dash's proves the MPD's equivalent claim — that a
// reconfiguration appends a Period rather than replacing one — and
// internal/output's proves the origin actually serves both Configurations'
// segments over HTTP. This file is the media playlist's own claim: that the
// previous Configuration's tail stays listed across the boundary.

// TestAReconfigurationCarriesThePreviousConfigurationsTail is the headline, and
// it is a golden because the defect is a whole-document property: what matters
// is that the older Configuration's segments are still listed, that the boundary
// carries a discontinuity and a second EXT-X-MAP, that each position is
// addressed under the Configuration that holds its bytes, and that the media
// sequence still counts grid positions across the join. Any assertion narrow
// enough to name one of those would pass over a document that got another wrong.
func TestAReconfigurationCarriesThePreviousConfigurationsTail(t *testing.T) {
	testgolden.Assert(t, "v720-reconfigured.m3u8",
		[]byte(mustRender(t, reconfiguredTrack(hlsHandoverAt.Add(6*time.Second)))))
}

// TestTheBoundaryIsADiscontinuityAndASecondMap. Two Configurations in one
// playlist means the init changes mid-document, and EXT-X-MAP is exactly the tag
// for that — it applies to the segments that follow it until the next one. The
// discontinuity beside it is the other half: a new Configuration is a new media
// timeline, which is what a client has to be told before it appends across the
// join.
func TestTheBoundaryIsADiscontinuityAndASecondMap(t *testing.T) {
	body := mustRender(t, reconfiguredTrack(hlsHandoverAt.Add(6*time.Second)))

	if got, want := strings.Count(body, "#EXT-X-MAP:"), 2; got != want {
		t.Fatalf("a two-Configuration playlist carries %d EXT-X-MAP tags, want %d:\n%s", got, want, body)
	}
	for _, want := range []string{
		`#EXT-X-MAP:URI="../1/v720/init-1.mp4"`,
		`#EXT-X-MAP:URI="../2/v720/init-1.mp4"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the playlist does not carry %s:\n%s", want, body)
		}
	}
	// The first tag is the older Configuration's, because the first segment
	// listed is the older Configuration's. A document that opened on the newer
	// init would hand a client the wrong init for every segment before the
	// boundary.
	if strings.Index(body, `"../1/v720/init-1.mp4"`) > strings.Index(body, `"../2/v720/init-1.mp4"`) {
		t.Errorf("the playlist opens on the newer Configuration's init:\n%s", body)
	}

	if got, want := strings.Count(body, "#EXT-X-DISCONTINUITY\n"), 1; got != want {
		t.Fatalf("the boundary produced %d discontinuity tags, want %d:\n%s", got, want, body)
	}
	lines := strings.Split(body, "\n")
	tagged := ""
	for i, line := range lines {
		if line == "#EXT-X-DISCONTINUITY" {
			tagged = uriAfterExtinf(lines, i+1)
		}
	}
	if want := "../2/v720/" + decimal(int(hlsHandover)) + ".m4s"; tagged != want {
		t.Errorf("the discontinuity applies to %q, want %q:\n%s", tagged, want, body)
	}
}

// TestEachPositionIsAddressedUnderTheConfigurationThatHoldsIt. Segment URIs
// carry the configID in the path (ARC-1), so a two-Configuration playlist that
// addressed everything under one of them would be a run of silent 404s — the
// failure this change would introduce rather than the one it fixes. The runs
// meet exactly: the older Configuration stops one position below the handover
// and the newer one opens on it.
func TestEachPositionIsAddressedUnderTheConfigurationThatHoldsIt(t *testing.T) {
	body := mustRender(t, reconfiguredTrack(hlsHandoverAt.Add(6*time.Second)))

	for seg := hlsFirstSegment; seg < hlsHandover; seg++ {
		if want := "../1/v720/" + decimal(int(seg)) + ".m4s"; !strings.Contains(body, want) {
			t.Errorf("the older Configuration's %s is not listed:\n%s", want, body)
		}
		if unwanted := "../2/v720/" + decimal(int(seg)) + ".m4s"; strings.Contains(body, unwanted) {
			t.Errorf("%s is addressed under the Configuration that does not hold it:\n%s", unwanted, body)
		}
	}
	for seg := hlsHandover; seg < hlsHandover+3; seg++ {
		if want := "../2/v720/" + decimal(int(seg)) + ".m4s"; !strings.Contains(body, want) {
			t.Errorf("the newer Configuration's %s is not listed:\n%s", want, body)
		}
		if unwanted := "../1/v720/" + decimal(int(seg)) + ".m4s"; strings.Contains(body, unwanted) {
			t.Errorf("%s is addressed under the Configuration that does not hold it:\n%s", unwanted, body)
		}
	}
}

// TestTheSequenceNumbersHoldAsTheWindowSlidesPastTheBoundary is the assertion
// that cannot be made at one instant, and it is the one most likely to be
// subtly wrong.
//
// EXT-X-MEDIA-SEQUENCE numbers the first segment and every later one is the
// previous plus one, so it stays the grid position only while the listed run is
// contiguous — which is what makes the two Configurations meeting exactly at the
// handover a property and not a coincidence. A media sequence that went
// backwards, or that stopped naming a wall-clock instant, is worse for a client
// than a stall.
//
// EXT-X-DISCONTINUITY-SEQUENCE is the same claim about the other counter. A
// segment's own discontinuity sequence number is the tag's value plus the number
// of EXT-X-DISCONTINUITY tags before its URI, so while the boundary segment is
// listed the tag stays where it was, and the instant that segment leaves the
// window the tag it carried is taken over by the header. Sampled every d from
// before the boundary to well past it, the number a client computes for the
// boundary segment never moves — and neither counter ever falls.
func TestTheSequenceNumbersHoldAsTheWindowSlidesPastTheBoundary(t *testing.T) {
	var (
		previousMedia  = int64(-1)
		previousDisc   = -1
		boundarySeen   = false
		boundaryNumber = -1
	)
	// Forty samples on the grid's own cadence: eight seconds before the
	// handover to seventy after it, which is past a one-minute window's whole
	// length and so covers the boundary arriving, being listed, becoming the
	// first segment, and leaving.
	for step := range 40 {
		at := hlsHandoverAt.Add(time.Duration(step-4) * 2 * time.Second)
		body := mustRender(t, reconfiguredTrack(at))

		media := int64(attribute(t, body, "#EXT-X-MEDIA-SEQUENCE:"))
		if media < previousMedia {
			t.Fatalf("the media sequence fell from %d to %d at %s:\n%s", previousMedia, media, at, body)
		}
		previousMedia = media

		disc := 0
		if strings.Contains(body, "#EXT-X-DISCONTINUITY-SEQUENCE:") {
			disc = attribute(t, body, "#EXT-X-DISCONTINUITY-SEQUENCE:")
		}
		if disc < previousDisc {
			t.Fatalf("the discontinuity sequence fell from %d to %d at %s:\n%s", previousDisc, disc, at, body)
		}
		previousDisc = disc

		// Every listed segment's media sequence number is its grid position,
		// which is the whole of PKG-6 and is only true while the run has no
		// hole in it.
		for i, uri := range listedURIs(body) {
			position := uri[strings.LastIndex(uri, "/")+1 : len(uri)-len(".m4s")]
			seg, err := strconv.ParseInt(position, 10, 64)
			if err != nil {
				t.Fatalf("the playlist lists %q, which is not a position:\n%s", uri, body)
			}
			if want := media + int64(i); seg != want {
				t.Fatalf("at %s the segment with media sequence %d is position %d:\n%s",
					at, want, seg, body)
			}
		}

		// And the boundary segment's own discontinuity sequence number, which
		// is what a client actually computes, is one number for its whole life
		// in the window.
		number, listed := discontinuityNumberOf(body, "../2/v720/"+decimal(int(hlsHandover))+".m4s", disc)
		if !listed {
			continue
		}
		boundarySeen = true
		if boundaryNumber < 0 {
			boundaryNumber = number
		}
		if number != boundaryNumber {
			t.Fatalf("at %s the boundary segment's discontinuity sequence number is %d, was %d:\n%s",
				at, number, boundaryNumber, body)
		}
	}
	if !boundarySeen {
		t.Fatal("the boundary segment was never listed, so this test measured nothing")
	}
	if previousDisc == 0 {
		t.Fatal("the window never slid past the boundary, so the header never took the tag over")
	}
}

// TestAnEarlierConfigurationsReanchorStillCounts. EXT-X-DISCONTINUITY-SEQUENCE
// used to be computed from the Configuration in force alone, so a reconfiguration
// silently dropped every discontinuity the Configuration before it had recorded
// and the counter went *backwards*. That was invisible while the document was
// clipped to one Configuration — there was nothing to compare against — and it is
// the same defect as a media sequence going backwards, on the other counter.
func TestAnEarlierConfigurationsReanchorStillCounts(t *testing.T) {
	at := hlsHandoverAt.Add(6 * time.Second)
	in := reconfiguredTrack(at)
	// A re-anchor two positions into the first Configuration, long before the
	// window this view lists.
	reanchorAt := hlsEpoch.Add(4 * time.Second)
	in.Events = append(in.Events, api.IntervalOpened{
		ConfigID: 1, IntervalID: 2,
		Anchor: api.TimingAnchor{PTS: 0, At: reanchorAt},
		Opened: reanchorAt,
	})
	in.Window = api.Window{From: hlsHandoverAt.Add(-6 * time.Second)}

	body := mustRender(t, in)
	if !strings.Contains(body, "#EXT-X-DISCONTINUITY-SEQUENCE:1\n") {
		t.Errorf("the earlier Configuration's re-anchor stopped being counted:\n%s", body)
	}
}

// TestAConfigurationLeavesThePlaylistWhenItsPositionsLeaveTheWindow is what
// keeps the document bounded: Configurations accumulate, so something has to
// drop them, and the rule is internal/dash's — a Configuration is gone once the
// position it hands over at is no longer in the window, because every position it
// owns is below that one.
func TestAConfigurationLeavesThePlaylistWhenItsPositionsLeaveTheWindow(t *testing.T) {
	straddling := mustRender(t, reconfiguredTrack(hlsHandoverAt.Add(6*time.Second)))
	if !strings.Contains(straddling, "../1/v720/") {
		t.Fatalf("the older Configuration is already gone while the window still covers it:\n%s", straddling)
	}

	// Two minutes on, against the fixture's one-minute window.
	past := mustRender(t, reconfiguredTrack(hlsHandoverAt.Add(2*time.Minute)))
	if strings.Contains(past, "../1/v720/") {
		t.Errorf("a Configuration outlived the window that named its positions:\n%s", past)
	}
	if got, want := strings.Count(past, "#EXT-X-MAP:"), 1; got != want {
		t.Errorf("a single-Configuration window carries %d EXT-X-MAP tags, want %d:\n%s", got, want, past)
	}
}

// TestTheOlderConfigurationsOwnGapsAreMarked. A missing span is per
// {Configuration, track}, so the run this document lists for a Configuration
// that has ended has to be marked with that Configuration's own spans and not
// with the live one's. Without it the tail of a reconfiguration — which is
// exactly where an encoder outage lives, because killing the encoder is what
// produced the new Configuration — is a run of bare 404s, and a bare 404 on a
// rendition with no alternate is what hls.js escalates to fatal.
func TestTheOlderConfigurationsOwnGapsAreMarked(t *testing.T) {
	in := reconfiguredTrack(hlsHandoverAt.Add(6 * time.Second))
	// The two positions the ending Configuration never produced, recorded by
	// internal/packager's closeMissingSpan as one closed span.
	for _, detected := range []time.Duration{0, time.Millisecond} {
		in.Events = append(in.Events, api.SegmentsMissing{
			ConfigID: 1, Track: "v720",
			From: hlsHandover - 2, To: hlsHandover,
			Detected: hlsHandoverAt.Add(detected),
		})
	}

	body := mustRender(t, in)
	if got, want := strings.Count(body, "#EXT-X-GAP\n"), 2; got != want {
		t.Fatalf("the ending Configuration's outage rendered %d gap tags, want %d:\n%s", got, want, body)
	}
	// Marked, not dropped: a gap keeps its EXTINF and its place, which is what
	// keeps the media sequence counting grid positions across it.
	for seg := hlsHandover - 2; seg < hlsHandover; seg++ {
		if want := "../1/v720/" + decimal(int(seg)) + ".m4s"; !strings.Contains(body, want) {
			t.Errorf("%s was dropped rather than marked:\n%s", want, body)
		}
	}
	// And the live Configuration is untouched by a span that is not its own.
	if strings.Contains(body, "../2/v720/"+decimal(int(hlsHandover))+".m4s\n#EXT-X-GAP") {
		t.Errorf("the older Configuration's span leaked into the newer one:\n%s", body)
	}
}

// TestTheRetentionFloorDoesNotOpenAHoleAtTheBoundary is the trap
// 24-manual-verification-dash-periods.md records internal/dash falling into,
// arriving here in the shape a playlist takes it in.
//
// The floor is a fact about the Configuration in force alone. Spending it on a
// document that also lists the Configuration before it raises the bottom of the
// *newer* run, which puts a hole between the two — and a hole is what a media
// sequence number cannot survive, because every segment after it stops naming
// its own grid position. Spending it on the document as a whole is worse: a
// Configuration that started ten seconds ago reports a floor at its own
// handover, so a document-wide floor would drop the Configuration before it and
// undo this change at every boundary.
//
// So it is spent only when the live Configuration is also the oldest one listed.
// What that costs is named rather than hidden: a node that has genuinely let go
// of the live Configuration's own early positions within one window of its birth
// goes on listing them until the older Configuration leaves.
func TestTheRetentionFloorDoesNotOpenAHoleAtTheBoundary(t *testing.T) {
	in := reconfiguredTrack(hlsHandoverAt.Add(6 * time.Second))
	// A floor two positions above the handover, which is where a floor scoped to
	// the live Configuration alone would start its run.
	in.RetainedFrom = map[api.TrackID]int64{"v720": hlsHandover + 2}

	body := mustRender(t, in)
	if !strings.Contains(body, "../1/v720/"+decimal(int(hlsHandover)-1)+".m4s") {
		t.Errorf("the live Configuration's floor erased the Configuration before it:\n%s", body)
	}
	// The two runs still meet, so the media sequence still counts grid
	// positions all the way through.
	first := int64(attribute(t, body, "#EXT-X-MEDIA-SEQUENCE:"))
	for i, uri := range listedURIs(body) {
		position := uri[strings.LastIndex(uri, "/")+1 : len(uri)-len(".m4s")]
		seg, err := strconv.ParseInt(position, 10, 64)
		if err != nil {
			t.Fatalf("the playlist lists %q, which is not a position:\n%s", uri, body)
		}
		if want := first + int64(i); seg != want {
			t.Fatalf("the floor opened a hole: media sequence %d names position %d:\n%s",
				want, seg, body)
		}
	}

	// And once the older Configuration has gone, the floor is the live one's
	// again: it is the oldest listed, so there is nothing for a hole to open in
	// front of.
	past := reconfiguredTrack(hlsHandoverAt.Add(2 * time.Minute))
	past.RetainedFrom = map[api.TrackID]int64{"v720": hlsHandover + 50}
	if body := mustRender(t, past); !strings.Contains(
		body, "#EXT-X-MEDIA-SEQUENCE:"+decimal(int(hlsHandover)+50)) {
		t.Errorf("a single-Configuration window stopped spending its floor:\n%s", body)
	}
}

// TestAConfigurationWithoutThisTrackTakesItsPredecessorsWithIt. A track set is
// not stable across a reconfiguration, and a Configuration that never carried
// this rendition has no init to name and no bytes to point at. Its positions
// therefore belong to nobody in this document — and a hole in the middle of a
// media playlist is the one thing the numbering cannot express, so everything
// older goes with it and the document starts after the break.
func TestAConfigurationWithoutThisTrackTakesItsPredecessorsWithIt(t *testing.T) {
	at := hlsHandoverAt.Add(6 * time.Second)
	in := reconfiguredTrack(at)
	for i, event := range in.Events {
		opened, ok := event.(api.ConfigurationOpened)
		if !ok || opened.ConfigID != 1 {
			continue
		}
		opened.Inits = []api.InitRef{{Track: "a-main", Version: 1, ParamSets: audioParamSets}}
		opened.Tracks = []api.TrackID{"a-main"}
		in.Events[i] = opened
	}

	body := mustRender(t, in)
	if strings.Contains(body, "../1/v720/") {
		t.Errorf("a Configuration that never carried v720 listed positions for it:\n%s", body)
	}
	if got, want := strings.Count(body, "#EXT-X-MAP:"), 1; got != want {
		t.Errorf("the playlist carries %d EXT-X-MAP tags, want %d:\n%s", got, want, body)
	}
	if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(int(hlsHandover)); !strings.Contains(body, want) {
		t.Errorf("the document does not start after the break (%s):\n%s", want, body)
	}
}

// TestALaterConfigurationThatAnchoredEarlierTakesTheOverlap. ADR-0002 snaps an
// anchor *down* to a grid boundary, so the Interval that opens a reconfiguration
// can land in a cell the Configuration before it already owns — and a
// Configuration after that one can land earlier still. Where two overlap the
// later one wins: its segments are the ones a client fetching that instant
// should get.
//
// Getting this wrong is not a short document, it is a wrong one. A Configuration
// left claiming positions its successor owns addresses them under its own
// configID, which is a run of 404s that no tag warns a client about — and the
// same positions listed twice is a media sequence that stops counting grid
// positions.
//
// It is also what makes a resumed Configuration one run rather than two: a
// channel restarting on a stream matching the Configuration it left resumes that
// ConfigID (internal/channel's nextConfigID), so the log holds two
// ConfigurationOpened rows naming one Configuration and one handover, and the
// second of them owns nothing.
func TestALaterConfigurationThatAnchoredEarlierTakesTheOverlap(t *testing.T) {
	at := hlsHandoverAt.Add(6 * time.Second)
	in := reconfiguredTrack(at)

	// A third Configuration, opened after the second and anchored *before* it:
	// its first IDR snapped down into the cell the Configuration before it had
	// already taken over at.
	opened, anchor := hlsHandoverAt.Add(4*time.Second), hlsHandoverAt.Add(-2*time.Second)
	in.Events = append(in.Events,
		api.ConfigurationOpened{
			ConfigID: 3,
			Grid:     in.Grid,
			Tracks:   []api.TrackID{"v720"},
			Inits:    []api.InitRef{{Track: "v720", Version: 1, ParamSets: paramSets720}},
			Opened:   opened,
		},
		api.IntervalOpened{
			ConfigID: 3, IntervalID: 1,
			Anchor: api.TimingAnchor{PTS: 0, At: anchor},
			Opened: opened,
		},
	)
	in.Inits = map[api.TrackID]api.InitRef{
		"v720": {Track: "v720", Version: 1, ParamSets: paramSets720, Bandwidth: 1_200_000},
	}

	body := mustRender(t, in)
	overlapped := int(hlsHandover) - 1
	if strings.Contains(body, "../2/v720/") {
		t.Errorf("a Configuration whose successor anchored before its own handover still lists:\n%s", body)
	}
	if want := "../3/v720/" + decimal(overlapped) + ".m4s"; !strings.Contains(body, want) {
		t.Errorf("the surviving Configuration does not open at %s:\n%s", want, body)
	}
	if unwanted := "../1/v720/" + decimal(overlapped) + ".m4s"; strings.Contains(body, unwanted) {
		t.Errorf("%s is claimed by the Configuration its successor took over from:\n%s", unwanted, body)
	}

	// Listed once each and still counting grid positions, which is the half a
	// "does it contain" assertion cannot see.
	first := int64(attribute(t, body, "#EXT-X-MEDIA-SEQUENCE:"))
	for i, uri := range listedURIs(body) {
		position := uri[strings.LastIndex(uri, "/")+1 : len(uri)-len(".m4s")]
		seg, err := strconv.ParseInt(position, 10, 64)
		if err != nil {
			t.Fatalf("the playlist lists %q, which is not a position:\n%s", uri, body)
		}
		if want := first + int64(i); seg != want {
			t.Fatalf("the overlap was listed twice: media sequence %d names position %d:\n%s",
				want, seg, body)
		}
	}
}

// TestAReconfiguredPlaylistRendersTheSameBytesEveryTime: the runs are built from
// a slice and the Configurations from maps, so the ordering guarantee this
// package already holds for one Configuration has to hold across two. HA-4
// requires the bytes of one input to be one answer.
func TestAReconfiguredPlaylistRendersTheSameBytesEveryTime(t *testing.T) {
	in := reconfiguredTrack(hlsHandoverAt.Add(6 * time.Second))
	first := mustRender(t, in)

	for range 32 {
		if again := mustRender(t, in); again != first {
			t.Fatalf("two renders of one reconfigured input differ:\n%s\n---\n%s", first, again)
		}
	}
}

// --- fixtures -------------------------------------------------------------

// hlsEpoch is the instant the first Configuration anchored at, and hlsHandoverAt
// is thirty seconds later, where the second one takes over.
var (
	hlsEpoch      = renderEpoch
	hlsHandoverAt = hlsEpoch.Add(30 * time.Second)
)

const (
	// hlsFirstSegment is the grid position renderEpoch falls in at d = 2 s, and
	// so the position cfg-1's only Interval anchors at.
	hlsFirstSegment = 893352600

	// hlsHandover is fifteen positions later: where cfg-2's Interval anchors,
	// and therefore where its numbering takes over.
	hlsHandover = hlsFirstSegment + 15
)

// reconfiguredTrack is one rendition of one channel across a resolution change:
// cfg-1 at 1280x720 from the epoch instant, cfg-2 at 960x540 thirty seconds
// later, with the second Configuration in force at the view instant and Inits
// narrowed the way internal/output's bridge narrows them.
//
// The resolutions differ because a playlist that described both Configurations
// with one init would look right in every attribute this fixture does not vary.
func reconfiguredTrack(at time.Time) api.ManifestInput {
	in := ladder(at)
	in.Protocol = ProtocolMedia

	first := api.ConfigurationOpened{
		ConfigID: 1,
		Grid:     in.Grid,
		Tracks:   []api.TrackID{"a-main", "v720"},
		Inits: []api.InitRef{
			{Track: "v720", Version: 1, ParamSets: paramSets720, Bandwidth: 4_000_000},
			{Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
		},
		Opened: hlsEpoch,
	}
	second := api.ConfigurationOpened{
		ConfigID: 2,
		Grid:     in.Grid,
		Tracks:   []api.TrackID{"a-main", "v720"},
		Inits: []api.InitRef{
			{Track: "v720", Version: 1, ParamSets: paramSets540, Bandwidth: 1_200_000},
			{Track: "a-main", Version: 1, ParamSets: audioParamSets, Bandwidth: 128_000},
		},
		Opened: hlsHandoverAt,
	}

	in.Inits = map[api.TrackID]api.InitRef{"v720": second.Inits[0]}
	in.Events = []api.TimelineEvent{
		first,
		api.IntervalOpened{
			ConfigID: 1, IntervalID: 1,
			Anchor: api.TimingAnchor{PTS: 0, At: hlsEpoch},
			Opened: hlsEpoch,
		},
		api.IntervalClosed{
			ConfigID: 1, IntervalID: 1,
			Reason: api.IntervalReconfigured,
			Closed: hlsHandoverAt,
		},
		second,
		api.IntervalOpened{
			ConfigID: 2, IntervalID: 1,
			Anchor: api.TimingAnchor{PTS: 0, At: hlsHandoverAt},
			Opened: hlsHandoverAt,
		},
	}
	return in
}

// listedURIs is every segment URI the playlist states, in document order. It
// reads the URI lines rather than recomputing the window, because a test that
// derived the positions from the same arithmetic the renderer used would agree
// with a renderer that was wrong.
func listedURIs(playlist string) []string {
	var out []string
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || !strings.HasSuffix(line, ".m4s") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// discontinuityNumberOf is the discontinuity sequence number a client computes
// for one segment: the playlist's EXT-X-DISCONTINUITY-SEQUENCE plus the number
// of EXT-X-DISCONTINUITY tags preceding that segment's URI (RFC 8216 §6.2.1).
// It is spelled out here rather than asserted against the header alone, because
// the header is only half of what a client reads.
func discontinuityNumberOf(playlist, uri string, header int) (int, bool) {
	count := header
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		if line == "#EXT-X-DISCONTINUITY" {
			count++
			continue
		}
		if line == uri {
			return count, true
		}
	}
	return 0, false
}
