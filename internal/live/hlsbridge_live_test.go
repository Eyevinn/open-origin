//go:build live

package live

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"
	"github.com/Eyevinn/mp4ff/mp4"
)

// The HLS bridge's lanes (dev-1244): test/cmafposter -source hls pulling the
// poster's own HLS origin (-serve hls, dev-1243) into a cmaf-ingest-tfdt channel,
// each segment's tfdt moved onto its EXT-X-PROGRAM-DATE-TIME.
//
// One origin process for everything a lane compares. The origin lays its
// timeline from a base it takes at start, and the fixture's 4.0107 s audio loop
// does not divide that base's 8 s grid, so two origins started in different 8 s
// buckets serve different audio bytes for the same position (dev-1252). Two
// bridges reading one origin is two pullers in place of one poster.

// bridgeTracks binds the template's two declared tracks to one video and one
// audio rendition of the origin's ladder.
var bridgeTracks = []string{"-track", "stream0=video0", "-track", "stream1=audio0"}

// startHLSOrigin starts the poster's HLS origin on a port the kernel chooses
// and returns its master playlist's URL, read off the origin's own line.
func startHLSOrigin(t *testing.T, extra ...string) string {
	t.Helper()
	master, _ := startHLSOriginProcess(t, extra...)
	return master
}

// startHLSOriginProcess is startHLSOrigin with the origin's process, for a lane
// that keeps its log as the feed's evidence.
func startHLSOriginProcess(t *testing.T, extra ...string) (string, *Process) {
	t.Helper()
	args := append([]string{"run", filepath.Join("..", "..", "test", "cmafposter"),
		"-serve", "hls", "-listen", "127.0.0.1:0",
		"-fixture", filepath.Join("..", "..", "test", "cmafposter", "testdata")}, extra...)
	origin := startProcess(t, "hls origin", "go", args...)
	t.Cleanup(func() { stopProcess(origin) })
	served := regexp.MustCompile(`serving HLS at (http://\S+/master\.m3u8)`)
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if match := served.FindStringSubmatch(processText(origin)); match != nil {
			return match[1], origin
		}
		if origin.hasExited() {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("the HLS origin never said where it serves:\n%s", processText(origin))
	return "", nil
}

// TestAnHLSBridgeFeedsAnInheritedTimelineChannel is dev-1244: a cmaf-ingest-tfdt
// channel fed by the bridge goes LIVE, and the position it publishes a
// segment's media at is the segment's PDT over d.
//
// The origin's PDT is stepped one segment (2 s) late on every segment, so the
// bridge's shift is not zero, and an odd number of segments, so a bridge that
// did not shift, or shifted by a segment too many, would put the fixture's other
// fragment (its loop is two) at each position. That is what the sample sizes
// compared below would show.
func TestAnHLSBridgeFeedsAnInheritedTimelineChannel(t *testing.T) {
	t.Parallel()
	master := startHLSOrigin(t, "-fault-pdt-step", "1", "-fault-pdt-step-at", "0")
	h := newHarness(t, "cmaf-ingest-anchored")
	h.startCMAFIngestFeed(append([]string{"-source", "hls", "-master", master}, bridgeTracks...)...)

	waitForLiveChannel(t, h, identityChannel, identityTracks...)
	assertAnchorIsDeterministic(t, "bridged", h)

	video := strings.Replace(master, "master.m3u8", "video0/media.m3u8", 1)
	compared := 0
	// Three closed positions after LIVE take about 3·d (6 s); the ceiling is
	// ten times that, and three runs measured 6.8 to 10.8 s.
	h.WaitFor(60*time.Second, "three video positions compared with the origin's segment at their PDT",
		func() (bool, string, error) {
			positions, body, err := channelPositions(h, identityChannel, identityVideoTrack)
			if err != nil {
				return false, body, nil
			}
			byPDT, err := originSegmentsByPDT(video)
			if err != nil {
				return false, err.Error(), nil
			}
			for _, position := range closed(positions) {
				segment, ok := byPDT[position.Number*2]
				if !ok || position.Gap {
					continue
				}
				published, have := fetchSegment(t, h, position.URI)
				if !have {
					continue
				}
				source, err := originGet(segment)
				if err != nil {
					continue
				}
				if got, want := sampleSizes(t, published), sampleSizes(t, source); got != want {
					t.Fatalf("position %d (PDT %d s) publishes samples sized %s; the origin's segment "+
						"at that PDT, %s, carries %s", position.Number, position.Number*2, got, segment, want)
				}
				compared++
			}
			return compared >= 3, fmt.Sprintf("%d compared", compared), nil
		})
	assertNoDoorRefusals(t, "bridged", h)
	t.Logf("%d video positions carry the origin's segment at their PDT", compared)
	h.Close()
}

// originSegmentsByPDT is the origin's listed segments by their PDT in whole
// seconds since the epoch, each as an absolute URL.
func originSegmentsByPDT(playlist string) (map[int64]string, error) {
	body, err := originGet(playlist)
	if err != nil {
		return nil, err
	}
	decoded, kind, err := m3u8.DecodeFrom(bytes.NewReader(body), false)
	if err != nil || kind != m3u8.MEDIA {
		return nil, fmt.Errorf("the origin's playlist: %v", err)
	}
	out := map[int64]string{}
	base := playlist[:strings.LastIndex(playlist, "/")+1]
	for _, segment := range decoded.(*m3u8.MediaPlaylist).Segments {
		if segment != nil && !segment.ProgramDateTime.IsZero() {
			out[segment.ProgramDateTime.Unix()] = base + segment.URI
		}
	}
	return out, nil
}

func originGet(target string) ([]byte, error) {
	client := http.Client{Timeout: 2 * time.Second}
	response, err := client.Get(target)
	if err != nil {
		return nil, err
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s answered %s", target, response.Status)
	}
	return io.ReadAll(response.Body)
}

// sampleSizes is a segment's sample sizes after its first, across every
// chunk: what a re-packaging keeps of the media it was given. The first sample
// is left out because a packager may carry parameter sets in band on it.
func sampleSizes(t *testing.T, body []byte) string {
	t.Helper()
	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("parsing %d bytes: %v", len(body), err)
	}
	var sizes []string
	for _, segment := range parsed.Segments {
		for _, fragment := range segment.Fragments {
			traf := fragment.Moof.Traf
			for _, trun := range traf.Truns {
				for _, sample := range trun.Samples {
					size := sample.Size
					if size == 0 && traf.Tfhd.HasDefaultSampleSize() {
						size = traf.Tfhd.DefaultSampleSize
					}
					sizes = append(sizes, fmt.Sprint(size))
				}
			}
		}
	}
	if len(sizes) < 2 {
		t.Fatalf("a segment of %d bytes carries %d samples", len(body), len(sizes))
	}
	return "[" + strings.Join(sizes[1:], " ") + "]"
}

// TestTwoHLSBridgesFeedTwoNodesByteIdenticalSegments is dev-1244: two bridges,
// each pulling the one origin on its own into its own node, and the nodes
// publish byte-identical segments for every position both hold.
//
// Unlike the one-poster lane (anchor_live_test.go), the two feeds start at two
// instants, so each node's first position is where its own bridge joined. The
// bytes and the key sets are held equal only over the positions both nodes
// span past their start-up: each track's positions up to and including the
// later of the two nodes' first published position are exempt. That position
// holds only what the later bridge's first segment covers, and an audio
// segment (96256 ticks against a 96000-tick position) starts partway into one
// almost every time, so it is short on one node by construction when the two
// bridges join one segment apart.
func TestTwoHLSBridgesFeedTwoNodesByteIdenticalSegments(t *testing.T) {
	t.Parallel()
	master := startHLSOrigin(t)
	left := newHarness(t, "cmaf-ingest-anchored")
	right := newHarness(t, "cmaf-ingest-anchored")
	bridge := append([]string{"-source", "hls", "-master", master}, bridgeTracks...)
	left.startCMAFIngestFeed(bridge...)
	right.startCMAFIngestFeed(bridge...)
	assertTwoFeedsIdentical(t, left, right)
}

// assertTwoFeedsIdentical compares two nodes that a feed of its own each has
// started on, over the positions both hold past their start-up, until six on
// every track are byte-identical. It closes both nodes.
func assertTwoFeedsIdentical(t *testing.T, left, right *Harness) {
	t.Helper()
	nodes := map[string]*Harness{"left": left, "right": right}
	for name, node := range nodes {
		waitForLiveChannel(t, node, identityChannel, identityTracks...)
		assertAnchorIsDeterministic(t, name, node)
	}

	seen := map[string]map[segmentKey]string{"left": {}, "right": {}}
	compared := exemptStartUp(t, nodes)
	misses, lastMiss := 0, ""
	// Six positions per track take about 6·d (12 s) after both are LIVE; the
	// ceiling is ten times that, and three runs measured 21 to 24 s in all.
	for started := time.Now(); !eachTrackCompared(compared, 6); {
		if reason := compareRound(t, nodes, seen, compared); reason != "" {
			misses, lastMiss = misses+1, reason
			if misses >= 10 {
				t.Fatalf("ten consecutive rounds could not read both nodes' playlists; the last said: %s", lastMiss)
			}
		} else {
			misses = 0
		}
		if time.Since(started) > 2*time.Minute {
			t.Fatalf("after 2m only %d segments were comparable on both nodes (last playlist trouble: %q)",
				len(compared)-countExempt(compared), lastMiss)
		}
		time.Sleep(2 * time.Second)
	}
	assertOverlapAgrees(t, seen)
	assertNoDoorRefusals(t, "right", right)
	assertNoDoorRefusals(t, "left", left)
	right.Close()
	left.Close()
	for _, name := range []string{"left", "right"} {
		t.Logf("%s node: configID(s) %s, positions %s",
			name, strings.Join(configIDsIn(seen[name]), ","), extentOf(seen[name]))
	}
	t.Logf("byte-identity: %d keys compared on both nodes (%d start-up keys exempt), %d seen left, %d seen right",
		len(compared)-countExempt(compared), countExempt(compared), len(seen["left"]), len(seen["right"]))
}

// startUpExempt marks a key compareRound is to skip: a start-up position.
const startUpExempt = "exempt: start-up position"

// exemptStartUp waits until both nodes list a position on every track, and
// returns a compared set holding each track's start-up keys: every listed
// position up to and including the later of the two nodes' first one, which
// compareRound then skips as already compared.
func exemptStartUp(t *testing.T, nodes map[string]*Harness) map[segmentKey]string {
	t.Helper()
	listed := map[string]map[string][]Position{}
	nodes["left"].WaitFor(30*time.Second, "both nodes to list a position on every track",
		func() (bool, string, error) {
			for name, node := range nodes {
				listed[name] = map[string][]Position{}
				for _, track := range identityTracks {
					positions, body, err := channelPositions(node, identityChannel, track)
					if err != nil {
						return false, body, nil
					}
					for _, position := range positions {
						if !position.Gap {
							listed[name][track] = append(listed[name][track], position)
						}
					}
					if len(listed[name][track]) == 0 {
						return false, fmt.Sprintf("the %s node lists no %s position yet", name, track), nil
					}
				}
			}
			return true, "", nil
		})
	exempt := map[segmentKey]string{}
	for _, track := range identityTracks {
		through := max(listed["left"][track][0].Number, listed["right"][track][0].Number)
		for _, positions := range listed {
			for _, position := range positions[track] {
				if position.Number <= through {
					exempt[segmentKey{configIDOf(t, position.URI), track, position.Number}] = startUpExempt
				}
			}
		}
		t.Logf("track %s: left's first position %d, right's %d; exempt through %d",
			track, listed["left"][track][0].Number, listed["right"][track][0].Number, through)
	}
	return exempt
}

// eachTrackCompared reports whether every track has at least n keys compared,
// start-up keys not counted.
func eachTrackCompared(compared map[segmentKey]string, n int) bool {
	count := map[string]int{}
	for key, digest := range compared {
		if digest != startUpExempt {
			count[key.track]++
		}
	}
	for _, track := range identityTracks {
		if count[track] < n {
			return false
		}
	}
	return true
}

func countExempt(compared map[segmentKey]string) int {
	exempt := 0
	for _, digest := range compared {
		if digest == startUpExempt {
			exempt++
		}
	}
	return exempt
}

// assertOverlapAgrees holds the two nodes to the same keys over the positions
// both span, each track's newest and oldest shared position exempt for
// assertKeySetsAgree's reason.
func assertOverlapAgrees(t *testing.T, seen map[string]map[segmentKey]string) {
	t.Helper()
	for _, track := range identityTracks {
		low, high := map[string]int64{}, map[string]int64{}
		for name, keys := range seen {
			for key := range keys {
				if key.track != track {
					continue
				}
				if current, ok := low[name]; !ok || key.number < current {
					low[name] = key.number
				}
				if current, ok := high[name]; !ok || key.number > current {
					high[name] = key.number
				}
			}
		}
		from, to := max(low["left"], low["right"])+1, min(high["left"], high["right"])-1
		var differ []string
		inside := 0
		for name, other := range map[string]string{"left": "right", "right": "left"} {
			for key := range seen[name] {
				if key.track != track || key.number < from || key.number > to {
					continue
				}
				inside++
				if _, ok := seen[other][key]; !ok {
					differ = append(differ, fmt.Sprintf("%s only on the %s", key, name))
				}
			}
		}
		if len(differ) > 0 {
			t.Fatalf("track %s: the nodes' keys differ over positions %d..%d: %v", track, from, to, first(differ))
		}
		if inside == 0 {
			t.Fatalf("track %s: the nodes share no interior position (left %d..%d, right %d..%d)",
				track, low["left"], high["left"], low["right"], high["right"])
		}
		t.Logf("track %s: lowest seen left %d, right %d; keys agree over %d..%d",
			track, low["left"], low["right"], from, to)
	}
}
