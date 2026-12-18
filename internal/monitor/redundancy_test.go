package monitor

import (
	"net/http"
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
)

// The two documents below are the same channel twice: once with no role field
// at all, which is every document written before input redundancy existed, and
// once with the roles spelled out. What they are here to pin is OPS-1's answer
// to "what does a standby cost", and the shape of that answer is that there is
// nothing new to price.
//
// A standby is an ordinary input: one socket, one reorder window, one demux
// session and one jitter estimator, paid continuously so that a failover is a
// decision and not a connection setup. So hub.Weigh prices it by
// weightForTransport and weightForTrack like any other, and that is why a
// standby is not routed through the hub as a second channel — the rejected
// option in m3-contribution AD-5, which would have doubled a redundant
// channel's admission weight to buy nothing.
const (
	noRoleAnywhere = `channels: news: inputs: {
	main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
	}
	second: {
		address: {transport: "udp", host: "127.0.0.1", port: 5001}
		tracks: [{name: "v1080", kind: "video", bandwidth: 6_000_000}]
	}
}
`
	rolesSpelledOut = `channels: news: inputs: {
	main: {
		role:    "active"
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
	}
	second: {
		role:    "standby"
		address: {transport: "udp", host: "127.0.0.1", port: 5001}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
	}
}
`
)

func loadDocument(t *testing.T, document string) *config.Config {
	t.Helper()
	cfg, err := config.Load(config.FromBytes("config.cue", []byte(document)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	return cfg
}

// TestAStandbyIsPricedLikeAnyOtherInput is the cost half.
func TestAStandbyIsPricedLikeAnyOtherInput(t *testing.T) {
	// The standby declares the active's track set — 3 Mbit/s of video over UDP
	// — and the two-active document's second input declares a bigger rendition,
	// so these two weights are not expected to match. What is expected is that
	// the standby's weight is the weight of the input it is a copy of: a role is
	// not a discount and not a surcharge.
	standby := hub.Weigh(loadDocument(t, rolesSpelledOut).Channels["news"])

	const twoActivesSameLadder = `channels: news: inputs: {
	main: {
		address: {transport: "udp", host: "127.0.0.1", port: 5000}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
	}
	second: {
		role:    "active"
		address: {transport: "udp", host: "127.0.0.1", port: 5001}
		tracks: [{name: "v720b", kind: "video", bandwidth: 3_000_000}]
	}
}
`
	active := hub.Weigh(loadDocument(t, twoActivesSameLadder).Channels["news"])

	if standby != active {
		t.Errorf("a channel with a standby weighs %d and the same channel with two actives weighs %d; "+
			"a standby is an ordinary input and OPS-1 prices it as one", standby, active)
	}
}

// TestTheRoleFieldReachesNoStreamsBody is the API half, and it is a negative:
// the field is a control-plane fact about how the arbiter is wired, and
// /api/streams reports what a source is doing rather than what an operator
// typed. A body that differed would be a frozen surface moved by a new
// configuration field (NFR-11), so the two documents below must render the same
// bytes.
func TestTheRoleFieldReachesNoStreamsBody(t *testing.T) {
	bodies := map[string]string{}
	for name, document := range map[string]string{
		"no role anywhere":  noRoleAnywhere,
		"roles spelled out": rolesSpelledOut,
	} {
		handler, _ := control(t, func(sources ...config.Source) (*config.Config, error) {
			return config.Load(append(sources, config.FromBytes("config.cue", []byte(document)))...)
		}, nil)
		bodies[name] = do(t, handler, http.MethodGet, "/api/streams", nil).Body.String()
	}

	if bodies["no role anywhere"] != bodies["roles spelled out"] {
		t.Errorf("/api/streams differs on the role field:\nwithout:\n%s\nwith:\n%s",
			bodies["no role anywhere"], bodies["roles spelled out"])
	}
}
