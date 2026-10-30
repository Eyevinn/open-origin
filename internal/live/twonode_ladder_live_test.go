//go:build live

package live

import (
	"bytes"
	"fmt"
	"net"
	"sort"
	"testing"
	"time"
)

// Concern: two nodes fed by the same two-encoder ladder serve an identical
// reference rendition (#1452).

// TestTwoNodesFedByATwoEncoderLadderServeAnIdenticalReferenceRendition is
// #1452: two nodes, each running the two-encoder ladder's channel (#1255), fed
// by the same two encoders. Each leg's datagrams are copied to both nodes, so
// the legs share one clock and both nodes read the same bytes, each copy
// through that node's own tap and input socket.
//
// #1260's input contract, as the user decided on 2026-10-28: two-node byte
// identity holds for one encoder (TestTwoNodesFedByOneEncoderServeByteIdenticalSegments)
// and, for a multi-encoder ladder, only on the reference rendition. The
// channel's map is the reference's alone (#1262, decision O1), so v1080, the
// first declared video, and a-main, the audio its encoder carries, are
// asserted byte-identical on both nodes over the window: the same keys listed
// on both (edges trimmed, as runTwoNodeIdentity does), the same init and the
// same bytes at each, and a position served on one node only fails too.
// a-main is placed from its own PTS on the reference's map, so lo's arrival
// order reaches it only where it reaches v1080 as well (the user's decision of
// 2026-10-28 on #1452, from review r1 of PR #1453).
//
// This is the reference-identity lane. It does not measure #1449's order
// dependence (law 6), where the sibling is placed differently depending on how
// its units fall among the reference's. That needs the map to move while lo's
// keyframe of the same instant is within a frame of hi's IDR, and here neither
// happens: hi is unjittered, so the reference never re-anchors, and lo starts
// once both nodes place hi's video, 0.6 to 1.9 s behind it (#1448's rig). v540
// is compared and each difference logged, not asserted, and its count is
// expected to be 0. A sibling difference that refuses or drops a unit, as all
// 165 of #1449 review r3's were, would fail the teardown sweep rather than be
// logged. The rig that makes the sibling's arrival order differ between the
// nodes is #1454.
//
// The legs are TestALegOutsideTheBandIsAlarmedNotArbitrated's inside the band:
// hi unjittered and carrying the audio, lo 30 ms late jittering ±1 ms, started
// once the channel places hi's video. Positions are compared from the first one
// after both nodes are LIVE on every track, so each node's start (slate, then
// hi, then lo joining) is not in the claim.
func TestTwoNodesFedByATwoEncoderLadderServeAnIdenticalReferenceRendition(t *testing.T) {
	t.Parallel()
	const (
		channel   = "twoencoders"
		reference = "v1080"
		positions = 25 // positions of each asserted track compared on both nodes: 50 s of media
	)
	tracks := []string{reference, "v540", "a-main"}
	asserted := map[string]bool{reference: true, "a-main": true}
	left := newHarnessFromBody(t, channel, []byte(twoLegLadderDocument), feedChoice{coldStart: true})
	right := newHarnessFromBody(t, channel, []byte(twoLegLadderDocument), feedChoice{coldStart: true})
	nodes := map[string]*Harness{"left": left, "right": right}

	left.startLadderLegOnEach(ladderLeg{input: "hi", size: "640x360", audio: true}, right)
	for name, h := range nodes {
		h.WaitFor(15*time.Second, "the "+name+" node placing the hi leg's video, so it anchored on hi", func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, err.Error(), nil
			}
			_, placed := ParseMetrics(body)[`fluxpackr_ingest_clock_skew_seconds{channel="twoencoders",track="v1080"}`]
			return placed, string(body), nil
		})
	}
	left.startLadderLegOnEach(ladderLeg{input: "lo", size: "320x180", offset: 30 * time.Millisecond, jitter: 1, seed: 1106}, right)
	floor := int64(-1)
	for name, h := range nodes {
		waitForLiveChannel(t, h, channel, tracks...)
		for _, track := range tracks {
			listed, _, err := channelPositions(h, channel, track)
			if err != nil {
				t.Fatalf("the %s node's %s playlist: %v", name, track, err)
			}
			for _, position := range listed {
				floor = max(floor, position.Number)
			}
		}
	}
	t.Logf("both nodes LIVE on %v; comparing positions above %d", tracks, floor)

	differ := map[string][]string{}   // per track, each differing key
	compared := map[segmentKey]bool{} // every key compared, identical or not
	// seen is each node's listed keys of the asserted tracks, for assertKeySetsAgree.
	seen := map[string]map[segmentKey]string{"left": {}, "right": {}}
	// pair fetches one segment from both nodes. It reports why the two differ,
	// a 404 on one node only included, and false when there is nothing to
	// compare: a GET this harness could not complete, or a position that rolled
	// out of both windows between the playlist read and the fetch.
	pair := func(what, leftURI, rightURI string) (string, bool) {
		var bodies [2][]byte
		var statuses [2]int
		for i, side := range []struct {
			h   *Harness
			uri string
		}{{left, leftURI}, {right, rightURI}} {
			body, status, err := side.h.get(side.h.public, side.uri)
			if err != nil {
				t.Logf("GET %s: %v (not compared)", side.uri, err)
				return "", false
			}
			if status != 200 && status != 404 {
				t.Fatalf("GET %s = %d", side.uri, status)
			}
			bodies[i], statuses[i] = body, status
		}
		switch {
		case statuses[0] == 404 && statuses[1] == 404:
			return "", false
		case statuses[0] != statuses[1]:
			return fmt.Sprintf("its %s is served on one node only (left %d, right %d)", what, statuses[0], statuses[1]), true
		case !bytes.Equal(bodies[0], bodies[1]):
			return fmt.Sprintf("its %s differs: %d bytes on the left, %d on the right, first difference at byte %d\nleft:\n%s\nright:\n%s",
				what, len(bodies[0]), len(bodies[1]), firstDifference(bodies[0], bodies[1]), boxTree(bodies[0]), boxTree(bodies[1])), true
		}
		return "", true
	}
	deadline := time.Now().Add(positions*2*time.Second + time.Minute)
	for misses := 0; ; time.Sleep(2 * time.Second) {
		listed := map[string]map[string][]Position{}
		for name, h := range nodes {
			listed[name] = map[string][]Position{}
			for _, track := range tracks {
				found, _, err := channelPositions(h, channel, track)
				if err != nil {
					// A playlist this harness could not read is not the nodes
					// disagreeing; only a run of them is (runTwoNodeIdentity's rule).
					if misses++; misses >= 10 {
						t.Fatalf("ten consecutive rounds could not read both nodes' playlists; the last: the %s node's %s: %v", name, track, err)
					}
					listed = nil
					break
				}
				listed[name][track] = found
			}
			if listed == nil {
				break
			}
		}
		if listed != nil {
			misses = 0
			for _, track := range tracks {
				if asserted[track] {
					for name, found := range listed {
						for _, position := range found[track] {
							if position.Number > floor {
								seen[name][segmentKey{configID: configIDOf(t, position.URI), track: track, number: position.Number}] = position.URI
							}
						}
					}
				}
				leftSide, rightSide := listed["left"][track], listed["right"][track]
				byLeft, byRight := byNumber(leftSide), byNumber(rightSide)
				for _, number := range sharedPositions(leftSide, rightSide) {
					if number <= floor {
						continue
					}
					l, r := byLeft[number], byRight[number]
					key := segmentKey{configID: configIDOf(t, l.URI), track: track, number: number}
					if compared[key] {
						continue
					}
					why := ""
					switch rightConfig := configIDOf(t, r.URI); {
					case key.configID != rightConfig:
						why = "under Configuration " + rightConfig + " on the right"
					case l.Gap != r.Gap:
						why = fmt.Sprintf("a gap on one node only (left %t, right %t)", l.Gap, r.Gap)
					default:
						ok := true
						if l.Init != "" && r.Init != "" {
							why, ok = pair("init", l.Init, r.Init)
						}
						if ok && why == "" {
							why, ok = pair("media segment", l.URI, r.URI)
						}
						if !ok {
							continue
						}
					}
					compared[key] = true
					if why == "" {
						continue
					}
					if asserted[track] {
						t.Fatalf("%s, from the reference encoder, is NOT byte-identical on the two nodes: %s. The channel's map is "+
							"the reference's alone (#1262) and both nodes read the same bytes from the same encoders", key, why)
					}
					differ[track] = append(differ[track], key.String())
					t.Logf("measured, not asserted (#1452): %s differs on the two nodes: %s", key, why)
				}
			}
		}
		// Every asserted track, not the reference alone: a track whose GETs
		// keep failing, or that is a gap on both nodes, is compared never.
		short := ""
		for track := range asserted {
			done := 0
			for key := range compared {
				if key.track == track {
					done++
				}
			}
			if done < positions {
				short = fmt.Sprintf("%s (%d)", track, done)
			}
		}
		if short == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("by the deadline fewer than %d positions of %s were compared on both nodes", positions, short)
		}
	}

	// The two nodes' playlists are read moments apart, so in the last round a
	// boundary can fall between the reads and one node's newest key be the
	// other's newest but one. assertKeySetsAgree trims each node's own newest,
	// so keys above the lower of the two are dropped first.
	for track := range asserted {
		newest := map[string]int64{}
		for name, keys := range seen {
			for key := range keys {
				if key.track == track {
					newest[name] = max(newest[name], key.number)
				}
			}
		}
		for _, keys := range seen {
			for key := range keys {
				if key.track == track && key.number > min(newest["left"], newest["right"]) {
					delete(keys, key)
				}
			}
		}
	}
	assertKeySetsAgree(t, seen)

	// Both nodes are closed here, the right first: each still has both legs
	// while it is swept, which the cleanups' order (the lo encoder's first)
	// would not give the second.
	right.Close()
	left.Close()

	for _, track := range tracks {
		total := 0
		for key := range compared {
			if key.track == track {
				total++
			}
		}
		sort.Strings(differ[track])
		t.Logf("%s: %d of %d positions differ on the two nodes %v", track, len(differ[track]), total, differ[track])
	}
}

// startLadderLegOnEach starts one ladder leg's encoder, owned by h, and sends
// every datagram it writes to that leg's port on h and on each other harness.
// The copies go out one after the other on one socket, and each then passes
// its own node's tap to its own node's input.
func (h *Harness) startLadderLegOnEach(leg ladderLeg, others ...*Harness) {
	h.t.Helper()
	socket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.ParseIP("127.0.0.1")})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { _ = socket.Close() })
	var targets []*net.UDPAddr
	for _, node := range append([]*Harness{h}, others...) {
		targets = append(targets, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: node.ladderLegPort(leg.input)})
	}
	go func() {
		buffer := make([]byte, 64<<10)
		for {
			n, err := socket.Read(buffer)
			if err != nil {
				return
			}
			for _, target := range targets {
				_, _ = socket.WriteToUDP(buffer[:n], target)
			}
		}
	}()
	// The sender writes to h's port for its leg, so that port stands as the
	// copier's for the one call, as newFlipRelay does with the matrix's.
	// ladderLegPort above has already refused an input that is none of these.
	// Restored by defer, so a failed start still leaves Close's port check on
	// the tap's port and not the copier's.
	relay := map[string]*int{"hi": &h.ports.RelayHi, "mid": &h.ports.RelayMid, "lo": &h.ports.RelayLo}[leg.input]
	defer func(saved int) { *relay = saved }(*relay)
	*relay = socket.LocalAddr().(*net.UDPAddr).Port
	h.startLadderSenders(leg)
	h.t.Logf("ladder leg %s copied to %d node(s)", leg.input, len(targets))
}
