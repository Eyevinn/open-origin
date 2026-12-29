package hls

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// FuzzTheDiscontinuityNumbersHoldAsTheWindowSlides searches the law
// TestTheSequenceNumbersHoldAsTheWindowSlidesPastTheBoundary states for one
// boundary (dev-1090, law 3): as the window slides by one position at a time,
// EXT-X-DISCONTINUITY-SEQUENCE never falls, and the number a client computes for
// a listed segment, the header plus the EXT-X-DISCONTINUITY tags before its URI
// (RFC 8216 §6.2.1), is one number for as long as the segment is listed.
//
// reanchors sets a re-anchor at each position its bits name after the first
// Configuration opens, and handover, when not zero, is the position a second
// Configuration takes over at. Every boundary is generated on the grid, and the
// window is the fixture's minute, so the slide covers each boundary arriving,
// being listed, becoming the first segment and leaving.
func FuzzTheDiscontinuityNumbersHoldAsTheWindowSlides(f *testing.F) {
	f.Add(uint64(0), uint8(15))           // the hand test's boundary alone
	f.Add(uint64(1)<<20|1<<3, uint8(15))  // re-anchors on both sides of it
	f.Add(uint64(0b1011)<<30, uint8(0))   // adjacent re-anchors, one Configuration
	f.Add(uint64(1)<<15|1<<16, uint8(16)) // a re-anchor the position before a handover

	f.Fuzz(func(t *testing.T, reanchors uint64, handover uint8) {
		base := ladder(hlsEpoch)
		grid := base.Grid
		first := timing.SegmentAt(grid, hlsEpoch)
		instant := func(p int) time.Time { return timing.InstantOfSegment(grid, first+int64(p)) }
		inits := []api.InitRef{
			{Track: "v720", Version: 1, ParamSets: paramSets720, Bandwidth: 4_000_000},
			{Track: "v720", Version: 1, ParamSets: paramSets540, Bandwidth: 1_200_000},
		}

		config, interval := api.ConfigID(1), api.IntervalID(1)
		events := []api.TimelineEvent{
			api.ConfigurationOpened{
				ConfigID: config, Grid: grid, Tracks: []api.TrackID{"v720"},
				Inits: inits[:1], Opened: instant(0),
			},
			api.IntervalOpened{
				ConfigID: config, IntervalID: interval,
				Anchor: api.TimingAnchor{PTS: 0, At: instant(0)}, Opened: instant(0),
			},
		}
		last := 0
		for p := 1; p < 64; p++ {
			reconfigured := handover != 0 && p == int(handover%64)
			if !reconfigured && reanchors&(1<<p) == 0 {
				continue
			}
			last = p
			reason := api.IntervalAnchorBroken
			if reconfigured {
				reason = api.IntervalReconfigured
			}
			events = append(events, api.IntervalClosed{
				ConfigID: config, IntervalID: interval, Reason: reason, Closed: instant(p),
			})
			if reconfigured {
				config, interval = config+1, 0
				events = append(events, api.ConfigurationOpened{
					ConfigID: config, Grid: grid, Tracks: []api.TrackID{"v720"},
					Inits: inits[1:], Opened: instant(p),
				})
			}
			interval++
			events = append(events, api.IntervalOpened{
				ConfigID: config, IntervalID: interval,
				Anchor: api.TimingAnchor{PTS: 0, At: instant(p)}, Opened: instant(p),
			})
		}

		header, numbers := -1, map[string]int{}
		window := int(hlsEpoch.Sub(base.Window.From) / instant(1).Sub(instant(0)))
		for p := 1; p <= last+window+1; p++ {
			in := ladder(instant(p))
			in.Protocol = ProtocolMedia
			in.Inits = map[api.TrackID]api.InitRef{"v720": inits[config-1]}
			in.Events = events
			body := mustRender(t, in)

			disc := 0
			if rest, found := cutPrefix(body, "#EXT-X-DISCONTINUITY-SEQUENCE:"); found {
				var err error
				if disc, err = strconv.Atoi(rest[:strings.IndexByte(rest, '\n')]); err != nil {
					t.Fatalf("the discontinuity sequence is not a number: %v\n%s", err, body)
				}
			}
			if disc < header {
				t.Fatalf("at position %d the discontinuity sequence fell from %d to %d:\n%s", p, header, disc, body)
			}
			header = disc

			for _, uri := range listedURIs(body) {
				number, _ := discontinuityNumberOf(body, uri, disc)
				if was, seen := numbers[uri]; seen && number != was {
					t.Fatalf("at position %d %s has discontinuity sequence number %d, was %d:\n%s",
						p, uri, number, was, body)
				}
				numbers[uri] = number
			}
		}
	})
}
