package hls

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestARetiredConfigurationOnAnotherDLeavesThePlaylistAtTheHandover (#533,
// decided 2026-09-30). A media sequence number is a grid position, so a media
// playlist never lists two grids: a Configuration on another d than its
// successor's leaves at the handover, where one on the same d stays one window.
// Before, its bound was the successor's handover as a number on the successor's
// grid. After a d decrease that is twice the retired numbers, so the retired
// Configuration was listed, init and all, for the life of the process over
// positions its writer never produced.
//
// Swept at one-second refreshes from the handover to past one window, for the
// same d, a d increase, a d decrease, and a handover off the retired grid's
// boundary in each direction. At every instant the retired init is named
// exactly while a retired segment is listed, the last retired segment is the
// last position that ends by the handover, and the playlist lists one grid.
func TestARetiredConfigurationOnAnotherDLeavesThePlaylistAtTheHandover(t *testing.T) {
	const d1 = 2 * time.Second
	for _, c := range []struct {
		name     string
		d2       time.Duration
		handover time.Duration // past hlsEpoch, on the successor's grid
	}{
		{"same d", d1, 30 * time.Second},
		{"d up", 6 * time.Second, 30 * time.Second},
		{"d down", time.Second, 30 * time.Second},
		{"d up off the retired grid", 3 * time.Second, 33 * time.Second},
		{"d down off the retired grid", time.Second, 31 * time.Second},
	} {
		t.Run(c.name, func(t *testing.T) {
			handoverAt := hlsEpoch.Add(c.handover)
			goneAt := handoverAt
			if c.d2 == d1 {
				goneAt = handoverAt.Add(retirementWindow)
			}
			lastRetired := "../1/v720/" + strconv.FormatInt(handoverAt.Truncate(d1).Unix()/2-1, 10) + ".m4s"
			target := "#EXT-X-TARGETDURATION:" + strconv.Itoa(int(c.d2/time.Second)) + "\n"

			gone := time.Time{}
			for step := range 75 {
				at := handoverAt.Add(time.Duration(step) * time.Second)
				rendered, _, err := renderMedia(regriddedTrack(at, c.d2, handoverAt))
				if errors.Is(err, api.ErrNothingListed) && c.d2 != d1 && at.Before(handoverAt.Add(c.d2)) {
					// The retired run has left and the successor has not
					// completed its first segment: the origin holds the request
					// as it does at a cold start.
					if gone.IsZero() {
						gone = at
					}
					continue
				}
				if err != nil {
					t.Fatalf("at %s: %v", at, err)
				}

				body := string(rendered)
				var retired []string
				for _, uri := range listedURIs(body) {
					if strings.HasPrefix(uri, "../1/") {
						retired = append(retired, uri)
					}
				}
				listed := len(retired)
				if named := strings.Contains(body, `"../1/v720/init-1.mp4"`); named != (listed > 0) {
					t.Errorf("at %s the retired init named = %v over %d retired segments:\n%s",
						at, named, listed, body)
				}
				if !strings.Contains(body, target) {
					t.Errorf("at %s the playlist does not state %q:\n%s", at, target, body)
				}
				if listed == 0 {
					if gone.IsZero() {
						gone = at
					}
					continue
				}
				if !gone.IsZero() {
					t.Fatalf("the retired Configuration left at %s and was listed again at %s:\n%s", gone, at, body)
				}
				if got := retired[listed-1]; got != lastRetired {
					t.Fatalf("at %s the last retired segment listed is %s, want %s:\n%s", at, got, lastRetired, body)
				}
			}
			if !gone.Equal(goneAt) {
				t.Errorf("the retired Configuration left the playlist at %s, want %s", gone, goneAt)
			}
		})
	}
}

// TestADiscontinuityOnARetiredGridIsCountedByItsInstant (#533). A re-anchor
// inside the retired Configuration is a boundary a client has passed, and
// EXT-X-DISCONTINUITY-SEQUENCE counts it once the playlist lists nothing before
// it. It is a position on the retired grid. Compared as a raw number with the
// first position of a playlist on a larger d, it is three times too big to be
// "before", so the count dropped by one at the handover and the boundary
// segment's discontinuity sequence number went backwards.
func TestADiscontinuityOnARetiredGridIsCountedByItsInstant(t *testing.T) {
	for _, d2 := range []time.Duration{2 * time.Second, 6 * time.Second, time.Second} {
		t.Run(d2.String(), func(t *testing.T) {
			boundary := "../2/v720/" + strconv.FormatInt(hlsHandoverAt.Unix()/int64(d2/time.Second), 10) + ".m4s"
			for _, offset := range []time.Duration{d2, retirementWindow, 2 * retirementWindow} {
				in := regriddedTrack(hlsHandoverAt.Add(offset), d2, hlsHandoverAt)
				in.Events = append(in.Events, api.IntervalOpened{
					ConfigID: 1, IntervalID: 2,
					Anchor: api.TimingAnchor{PTS: 0, At: hlsEpoch.Add(10 * time.Second)},
					Opened: hlsEpoch.Add(10 * time.Second),
				})
				body := mustRender(t, in)

				header := discontinuitySequenceOf(body)
				number, listed := discontinuityNumberOf(body, boundary, header)
				if !listed {
					number = header
				}
				if number != 2 {
					t.Errorf("at handover+%s the boundary segment's discontinuity sequence number is %d,"+
						" want 2 (the re-anchor, then the handover):\n%s", offset, number, body)
				}
			}
		})
	}
}

// regriddedTrack is reconfiguredTrack with the successor on d2 and taking over
// at handoverAt: its row, its Interval and the grid in force all say d2, and
// cfg-1 keeps d = 2 s, its writer stopping at the handover.
func regriddedTrack(at time.Time, d2 time.Duration, handoverAt time.Time) api.ManifestInput {
	in := reconfiguredTrack(at)
	in.Grid.SegmentDuration = int64(d2/time.Second) * in.Grid.Timescale
	closed := in.Events[2].(api.IntervalClosed)
	closed.Closed = handoverAt
	second := in.Events[3].(api.ConfigurationOpened)
	second.Grid, second.Opened = in.Grid, handoverAt
	opened := in.Events[4].(api.IntervalOpened)
	opened.Anchor.At, opened.Opened = handoverAt, handoverAt
	in.Events[2], in.Events[3], in.Events[4] = closed, second, opened
	return in
}
