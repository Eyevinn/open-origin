//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Two hls-pull nodes on one origin (dev-1338; ING-14, ING-15, ADR-0015). The
// sender is test/cmafposter -serve hls and no other: hls-pull has no feeder,
// so the origin is this lane's one sender, and one origin process because two
// would serve different audio bytes for one position (hlsbridge_live_test.go's
// header says why).

// twoNodePullDocument is a node with the identity lanes' channel and tracks
// (identityChannel, identityTracks) on an hls-pull input of the origin at
// master, on the PDT anchor with d left to the source, so compareRound and the
// bridge lane's start-up exemption read it unchanged.
func twoNodePullDocument(master string) []byte {
	return []byte(fmt.Sprintf(`listeners: {
	control: {host: "127.0.0.1", port: @CONTROL_PORT@}
	public: {host: "127.0.0.1", port: @PUBLIC_PORT@}
}
logging: {handler: "text", level: "info", utc: true}
node: role: "all-in-one"
node: timingInvariants: true
channels: %s: {
	anchorSource: "hls-program-date-time"
	frameRate:    "25"
	inputs: origin: {
		address: {transport: "hls-pull", url: %q}
		tracks: [
			{name: "stream0", kind: "video", bandwidth: 4000000, resolution: "1280x720", rendition: "video0"},
			{name: "stream1", kind: "audio", bandwidth: 128000, channels: 2, rendition: "audio0"},
		]
	}
	window:      "20s"
	startPolicy: "degraded"
}
`, identityChannel, master))
}

// TestTwoHLSPullNodesPublishIdenticalSegments is dev-1338's lane: two nodes, each
// pulling the one origin on its own, publish the same segment names and bytes
// for every position both hold. The PDT anchor is stateless (PDT over d), so
// two nodes that joined the origin at two instants still number one segment
// alike; each track's positions up to the later node's first are exempt, for
// the bridge lane's reason (exemptStartUp).
func TestTwoHLSPullNodesPublishIdenticalSegments(t *testing.T) {
	t.Parallel()
	master := startHLSOrigin(t)
	left := newHarnessFromBody(t, "hls-pull", twoNodePullDocument(master), feedChoice{})
	right := newHarnessFromBody(t, "hls-pull", twoNodePullDocument(master), feedChoice{})
	nodes := map[string]*Harness{"left": left, "right": right}

	for name, node := range nodes {
		waitForLiveChannel(t, node, identityChannel, identityTracks...)
		gauge := fmt.Sprintf(`open_origin_channel_anchor_nondeterministic{channel=%q,source="hls-program-date-time"}`,
			identityChannel)
		if value, present, body, err := node.metric(gauge); err != nil || !present || value != 0 {
			t.Fatalf("the %s node does not export %s 0 (err %v)\n%s", name, gauge, err, body)
		}
	}

	seen := map[string]map[segmentKey]string{"left": {}, "right": {}}
	compared := exemptStartUp(t, nodes)
	misses, lastMiss := 0, ""
	// Six positions per track take about 6·d (12 s) once both are LIVE; the
	// ceiling is ten times that, the bridge lane's.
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
	right.Close()
	left.Close()
	for _, name := range []string{"left", "right"} {
		t.Logf("%s node: configID(s) %s, positions %s",
			name, strings.Join(configIDsIn(seen[name]), ","), extentOf(seen[name]))
	}
	t.Logf("byte-identity: %d keys compared on both nodes (%d start-up keys exempt), %d seen left, %d seen right",
		len(compared)-countExempt(compared), countExempt(compared), len(seen["left"]), len(seen["right"]))
}
