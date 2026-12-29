package main

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
)

// retentionDocument declares channel "deep" at a window and segment duration
// that are neither of their defaults, and channel "plain" at both defaults.
const retentionDocument = `channels: {
	deep: {
		window:          "90s"
		segmentDuration: "3s"
		inputs: hi: {
			address: {transport: "udp", host: "239.0.0.1", port: 5000}
			tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, pid: 256}]
		}
	}
	plain: inputs: hi: {
		address: {transport: "udp", host: "239.0.0.1", port: 5002}
		tracks: [{name: "v1", kind: "video", bandwidth: 2_000_000, pid: 256}]
	}
}
`

// TestADocumentsWindowReachesRetentionAndTheLiveWindow is dev-1166: window is
// copied from the document into what the store keeps resident
// (channelRetention, which sizes the spill tier's eviction) and into what the
// origin and the thumbnail stage read as the channel's live window
// (channelWindow). The spill lanes run the default 60 s, so a copy that
// dropped the window there would change the DVR depth with only the
// advertised depth tested.
//
// The "plain" channel is what makes "deep" an assertion: a declared value
// equal to the default would pass with the copy deleted.
func TestADocumentsWindowReachesRetentionAndTheLiveWindow(t *testing.T) {
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(retentionDocument)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	configs := config.NewStore(cfg)
	retention, window := channelRetention(configs), channelWindow(configs)

	const wantWindow, wantSegment = 90 * time.Second, 3 * time.Second
	deep, plain := retention("deep"), retention("plain")
	if deep.Window != wantWindow || deep.SegmentDuration != wantSegment {
		t.Errorf("a channel declaring window %s and segmentDuration %s is retained as %+v",
			wantWindow, wantSegment, deep)
	}
	if plain.Window == wantWindow || plain.SegmentDuration == wantSegment {
		t.Errorf("the defaults retain %+v, which a declared channel's values must differ from", plain)
	}
	if got := window("deep"); got != wantWindow {
		t.Errorf("a channel declaring window %s has a live window of %s", wantWindow, got)
	}
	if got := window("plain"); got == wantWindow {
		t.Errorf("the default live window is %s, the declared channel's own", got)
	}
}
