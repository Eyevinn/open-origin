package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// TestAnUnresolvedChannelsFirstReadRefusesAPlaylistOverItsWindowOverOneSecondPlusThree
// holds, on the first-read path, the playlist bound a channel has while its d is
// still unread: the channel's window over the loader's 1 s floor, plus the three
// of the live-edge rule (the lead's decision 3 on #1248, stages.go's
// playlistEntries). At the 60 s window that is 63. channel's stages_test.go
// pins the function; nothing pinned that firstReads.run, which reads before any
// d is known, hands the door that bound (#2673 item 5; KBP5's kill was at the
// function, not here).
//
// 63 and 64 are literals, not read from playlistEntries, so the test holds the
// bound whatever the stand-in is computed from. The origin lists 2 s segments:
// the read resolves d to 2 s, and had the bound been taken after it, 60/2 + 3 =
// 33 would refuse both rows.
func TestAnUnresolvedChannelsFirstReadRefusesAPlaylistOverItsWindowOverOneSecondPlusThree(t *testing.T) {
	for _, tc := range []struct {
		name   string
		listed int
		refuse bool
	}{
		{"63 segments are admitted", 63, false},
		{"64 segments are refused", 64, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/master.m3u8" {
					_, _ = io.WriteString(w, "#EXTM3U\n"+
						"#EXT-X-STREAM-INF:BANDWIDTH=4000000\nv4000/media.m3u8\n"+
						"#EXT-X-STREAM-INF:BANDWIDTH=1000000\nv1000/media.m3u8\n")
					return
				}
				var playlist strings.Builder
				playlist.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:9\n")
				for n := range tc.listed {
					fmt.Fprintf(&playlist, "#EXTINF:2.000,\n%d.m4s\n", 9+n)
				}
				_, _ = io.WriteString(w, playlist.String())
			}))
			t.Cleanup(origin.Close)

			reads := newFirstReads()
			loadApplied(t, reads, pulledChannel(origin.URL, "arrival-time", 0, `window: "60s"`))
			reapplied := startReads(t, reads, nil)

			// Whichever comes first: the read applies, or the channel holds its
			// failure. Waiting on one alone makes the other direction of a moved
			// bound wait out the whole cap.
			var applied bool
			var failure string
			tick := time.NewTicker(10 * time.Millisecond)
			defer tick.Stop()
			deadline := time.After(testsupport.WaitCap(t))
		outcome:
			for {
				select {
				case applied = <-reapplied:
					break outcome
				case <-tick.C:
					if failure = reads.failure("news"); failure != "" {
						break outcome
					}
				case <-deadline:
					t.Fatalf("a playlist of %d segments was neither applied nor refused by the test's deadline", tc.listed)
				}
			}

			const want = "more than the 63 this channel's window over 1s"
			switch {
			case tc.refuse && (applied || !strings.Contains(failure, want)):
				t.Errorf("a playlist of %d segments, past the bound of 63: applied %t, held failure %q, want it refused naming %q",
					tc.listed, applied, failure, want)
			case !tc.refuse && !applied:
				t.Errorf("a playlist of %d segments was refused (%q); the bound is 63", tc.listed, failure)
			}
		})
	}
}
