package output

import (
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestARetiredPeriodIsFetchableByTimeAfterASegmentDurationChange is dev-564: since
// dev-533, timeline.mpd keeps a retired Configuration's Period on that
// Configuration's own grid for a window, so every S@t it lists is a multiple of
// the retired d. The $Time$ route has to divide by the same d, the one the
// path's configID recorded, or every address the document lists for that
// Period is a 404 that a re-read of the document only repeats.
//
// The addresses are read out of the served document rather than recomputed, so
// the route is held to what the renderer claims (OUT-8: the URL is the store
// key), and each one is held to the bytes the $Number$ route serves for the
// same position.
func TestARetiredPeriodIsFetchableByTimeAfterASegmentDurationChange(t *testing.T) {
	const d1 = 2 * timing.VideoTimescale
	for _, d2 := range []int64{1 * timing.VideoTimescale, 3 * timing.VideoTimescale, 4 * timing.VideoTimescale} {
		t.Run(strconv.FormatInt(d2*1000/timing.VideoTimescale, 10)+"ms", func(t *testing.T) {
			_, written := fixture(t)

			// Configuration 1 wrote three segments from originEpoch. Configuration 2
			// opens on the first boundary of its own grid at or after their end, and
			// Configuration 1 goes on producing up to it, as a live writer does.
			grid2 := secondGrid(d2)
			from := timing.SegmentAt(grid2, originEpoch.Add(6*time.Second-time.Nanosecond)) + 1
			opened := timing.InstantOfSegment(grid2, from)
			last := timing.SegmentAt(secondGrid(d1), opened) - 1
			for seg := firstSegment + 3; seg <= last; seg++ {
				for _, track := range []api.TrackID{"a-main", "v720"} {
					segment, err := written.writer.BeginSegment(track, seg)
					if err != nil {
						t.Fatalf("BeginSegment: %v", err)
					}
					if err := segment.Append([]byte("later-segment-bytes")); err != nil {
						t.Fatalf("Append: %v", err)
					}
					if err := segment.Complete(); err != nil {
						t.Fatalf("Complete: %v", err)
					}
				}
			}
			reconfigureOn(t, written, grid2, opened, from, 2)
			view := timing.InstantOfSegment(grid2, from+2)

			// The origin's own clock is what the route reads the projection at, so
			// it stands at the view instant: Configuration 2 is the one in force.
			origin, err := NewOrigin(OriginOptions{
				Store: written.segments, Timeline: written.events,
				Clock:  timing.NewScriptedClock(view),
				Window: func(api.ChannelID) time.Duration { return 60 * time.Second },
			})
			if err != nil {
				t.Fatalf("NewOrigin: %v", err)
			}

			document, response := get(t, origin, "/channels/ch-a/dash/timeline.mpd?nowMS="+millis(view))
			if response.Code != http.StatusOK {
				t.Fatalf("GET timeline.mpd = %d: %s", response.Code, document)
			}
			retired := 0
			for _, address := range listedAddresses(t, string(document)) {
				byTime, timeResponse := get(t, origin, address)
				if timeResponse.Code != http.StatusOK {
					t.Errorf("%s is listed and answers %d by time, want 200: %s",
						address, timeResponse.Code, strings.TrimSpace(string(byTime)))
					continue
				}
				if !strings.HasPrefix(address, "/channels/ch-a/1/") {
					continue
				}
				retired++
				at, err := strconv.ParseInt(strings.TrimSuffix(address[strings.LastIndex(address, "/")+1:], ".m4s"), 10, 64)
				if err != nil {
					t.Fatalf("reading the time out of %s: %v", address, err)
				}
				number := strings.Replace(address, "/time/"+strconv.FormatInt(at, 10), "/"+strconv.FormatInt(at/d1, 10), 1)
				byNumber, numberResponse := get(t, origin, number)
				if numberResponse.Code != http.StatusOK || string(byNumber) != string(byTime) {
					t.Errorf("%s serves %q, and %s answers %d with %q: two addresses, two answers",
						address, byTime, number, numberResponse.Code, byNumber)
				}
			}
			// Every segment Configuration 1 wrote, on each of two tracks: the
			// retired Period is in the document, so the loop above is not vacuous.
			if want := int(2 * (last - firstSegment + 1)); retired != want {
				t.Fatalf("timeline.mpd lists %d retired-Period addresses, want %d:\n%s", retired, want, document)
			}

			for _, tc := range []struct {
				name string
				at   int64
			}{
				// Half a retired segment in is a boundary on a 1 s grid, so this is
				// the case that tells the two d's apart.
				{"a time inside a retired segment", firstSegment*d1 + d1/2},
				// A boundary on the retired grid past what Configuration 1 wrote: a
				// position outside its span stays a 404.
				{"a retired boundary past the Configuration's span", (last + 1) * d1},
			} {
				path := "/channels/ch-a/1/v720/time/" + decimal(tc.at) + ".m4s"
				if body, response := get(t, origin, path); response.Code != http.StatusNotFound {
					t.Errorf("%s: GET %s = %d, want 404: %s", tc.name, path, response.Code, body)
				}
			}
		})
	}
}
