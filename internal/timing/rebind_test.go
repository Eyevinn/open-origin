package timing

import (
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file holds the stage's half of #471 to the flag it was decided for. A
// session's first unit after a lost one has the run it opens judged on the
// anchor to its end (StageOptions.Resumed, holdingTorn); every other source of
// api.MediaUnit.Discontinuity — a continuity-counter break, a signalled PCR
// discontinuity, an arrival gap inside one session (#252) — is judged on its
// own unit, as before. The runs below carry no Resumed at all, so they are the
// stage as it behaved before #471 and must stay that way. It is one of three
// rebind_test.go files (same basename): internal/ingest's proves the stamp is
// made, and internal/packager's runs a stamped return through the packager.

// tornBurstFeed is video, and optionally audio, delivered a hundred times faster
// than it plays — a capture replayed at socket speed — with one unit flagged,
// as a torn datagram on a loopback socket flags it.
func tornBurstFeed(audio bool, flagged api.TrackID, at int) []api.MediaUnit {
	arrival := func(pts int64) time.Time {
		return stageEpoch.Add(time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale*100))
	}
	var units []api.MediaUnit
	for frame := range 400 {
		pts := int64(frame) * videoStep
		units = append(units, api.MediaUnit{TrackID: "v720", PTS: pts, DTS: pts, ArrivalTS: arrival(pts),
			RandomAccess: frame%ladderGOP == 0, Discontinuity: flagged == "v720" && frame == at})
	}
	if audio {
		for frame := range 750 {
			pts := int64(frame) * audioStep
			units = append(units, api.MediaUnit{TrackID: "a-main", PTS: pts, DTS: pts, ArrivalTS: arrival(pts),
				RandomAccess: true, Discontinuity: flagged == "a-main" && frame == at})
		}
	}
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
	return units
}

// TestAContinuityBreakOnABurstDeliveredFeedOpensNoInterval is the review's
// first probe of #476. A burst-delivered feed's units sit far ahead of their
// arrival by design (TestABurstDeliveredFeedIsNotADiscontinuity), so a flagged
// unit on one fails the anchor — and when the whole run it opened was judged
// on the anchor, every unit after it failed too, corroborated, and re-anchored
// a feed whose timeline never moved. On audio, which cannot break the anchor,
// the track was re-mapped alone and landed seconds off its video.
func TestAContinuityBreakOnABurstDeliveredFeedOpensNoInterval(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		audio   bool
		flagged api.TrackID
		at      int
	}{
		{"video", false, "v720", 200},
		{"audio beside video", true, "a-main", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			options := videoOnly()
			if tc.audio {
				options = twoTracks()
			}
			options.Classification = ladderPolicy()
			placed := runStage(t, tornBurstFeed(tc.audio, tc.flagged, tc.at), options)

			if got := len(boundaryUnits(placed)); got != 0 {
				t.Errorf("a continuity break on a burst-delivered feed opened %d Intervals, want 0", got)
			}
			anchors := map[api.TrackID]map[Anchor]bool{}
			for _, p := range placed {
				if anchors[p.Unit.TrackID] == nil {
					anchors[p.Unit.TrackID] = map[Anchor]bool{}
				}
				anchors[p.Unit.TrackID][p.Anchor] = true
			}
			for track, seen := range anchors {
				if len(seen) != 1 {
					t.Errorf("%s was placed through %d anchors, want 1 — a flag re-mapped a track "+
						"whose timeline never moved", track, len(seen))
				}
			}
		})
	}
}

// TestAReceiverCatchingUpAfterAStallOpensNoInterval is the review's second
// probe of #476: a live input stalls for five seconds inside one session and
// then catches up at ten times real time. The arrival-gap rule (#252) flags
// the first unit after the stall, which is late by the whole stall, and the
// units after it are late by less and less. Judged on its own unit, the stall
// is concealed; judged on the anchor to the end of the run, the first
// debounce of catch-up corroborated and re-anchored, and a later ordinary
// continuity break re-anchored a second time.
func TestAReceiverCatchingUpAfterAStallOpensNoInterval(t *testing.T) {
	t.Parallel()
	const stall = 5 * time.Second
	var units []api.MediaUnit
	for frame := range 750 {
		pts := int64(frame) * videoStep
		media := time.Duration(pts) * time.Second / time.Duration(MPEG2TSTimescale)
		arrival := media
		if media >= 10*time.Second {
			arrival = max(media, 10*time.Second+stall+(media-10*time.Second)/10)
		}
		units = append(units, api.MediaUnit{TrackID: "v720", PTS: pts, DTS: pts,
			ArrivalTS: stageEpoch.Add(arrival), RandomAccess: frame%ladderGOP == 0,
			// The arrival gap's flag, and an ordinary continuity break later.
			Discontinuity: frame == 250 || frame == 600})
	}

	options := videoOnly()
	options.Classification = ladderPolicy()
	placed := runStage(t, units, options)
	if got := len(boundaryUnits(placed)); got != 0 {
		t.Errorf("a stall and its catch-up opened %d Intervals, want 0 — neither flag is a "+
			"session that followed a lost one", got)
	}
}
