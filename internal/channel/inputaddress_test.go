package channel

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
)

// The start-deadline defect names an address the operator can find in their own
// document, on every transport (#157, measured on a running node).
//
// This is the one message that renders a declared input's address, and until
// this task it had a renderer of its own that predated per-transport rendering:
// `host:port`, which is ":0" for the three transports that declare a routing key
// instead. A channel whose eRTMP encoder never arrived reported "no input at
// ertmp://:0", and an operator hunting for that address in their document would
// not find it, because it is not in it.
//
// It is asserted for all five transports rather than only the new one, because
// the defect was not that eRTMP was missed — it was that a second renderer
// existed at all. The assertion that matters is the negative: no rendering
// contains ":0".
func TestTheStartDeadlineDefectNamesAnAddressTheDocumentContains(t *testing.T) {
	for _, want := range []struct {
		what     string
		declared config.Address
		rendered string
	}{
		{
			what:     "udp",
			declared: config.Address{Transport: "udp", Host: "239.1.2.3", Port: 5000},
			rendered: "udp://239.1.2.3:5000",
		},
		{
			what:     "rtp",
			declared: config.Address{Transport: "rtp", Host: "127.0.0.1", Port: 5002},
			rendered: "rtp://127.0.0.1:5002",
		},
		{
			// A listener-mode SRT input has no host and no port at all: the
			// streamid is the whole of what routes a connection to it.
			what:     "srt in listener mode",
			declared: config.Address{Transport: "srt", Mode: "listener", StreamID: "ladder/hi"},
			rendered: "srt://ladder/hi",
		},
		{
			// A caller-mode one does dial out, so it has both.
			what:     "srt in caller mode",
			declared: config.Address{Transport: "srt", Mode: "caller", Host: "10.0.0.9", Port: 6000},
			rendered: "srt://10.0.0.9:6000",
		},
		{
			// The app and never the stream key, which is a #SecretRef this
			// struct does not carry (OPS-5).
			what:     "ertmp",
			declared: config.Address{Transport: "ertmp", App: "ladder"},
			rendered: "ertmp://ladder",
		},
		{
			what:     "cmaf-ingest",
			declared: config.Address{Transport: "cmaf-ingest", Path: "/ladder"},
			rendered: "cmaf-ingest:///ladder",
		},
	} {
		t.Run(want.what, func(t *testing.T) {
			got := address(want.declared)
			if got != want.rendered {
				t.Errorf("address(%s) = %q, want %q", want.what, got, want.rendered)
			}
			// The negative, which is the whole finding: a routing-key transport
			// that fell through to host:port renders ":0", and an operator
			// cannot find ":0" in their document.
			if strings.Contains(got, ":0") {
				t.Errorf("address(%s) = %q, which names a port nobody declared", want.what, got)
			}

			// And it reaches the message the operator actually reads.
			defect := absentInputs([]trackSpec{
				{id: "v720", input: "hi", address: got},
			}, 10*time.Second)
			if !strings.Contains(defect.Error(), want.rendered) {
				t.Errorf("the start-deadline defect says %q, want it to name %q",
					defect.Error(), want.rendered)
			}
		})
	}
}

// TestEveryDeclaredInputDescribesItselfAndNamesNoCredential is what /api/streams
// renders an input from (#166).
//
// The positive is that every declared input answers, on every transport,
// including the two that meter no arrival rate and were therefore absent from
// that body entirely — the description comes from the declaration and not from a
// reading, so it is there before the first byte and after the last one.
//
// The negative is OPS-5, and it is asserted against the *values* rather than
// against the refs: the document below declares an SRT passphrase and an eRTMP
// stream key, and neither the reference nor anything resolved from it may appear
// in a rendering that reaches a log line and a control-plane body.
func TestEveryDeclaredInputDescribesItselfAndNamesNoCredential(t *testing.T) {
	const passphrase, streamKey = "a-passphrase-of-at-least-ten-characters", "a-stream-key"

	cfg := config.ChannelConfig{Inputs: map[string]config.Input{
		"a-multicast": {Address: config.Address{Transport: "udp", Host: "239.1.2.3", Port: 5000}},
		"b-srt": {Address: config.Address{
			Transport: "srt", Mode: "listener", StreamID: "ladder/hi",
			PassphraseRef: &config.SecretRef{File: "/run/secrets/" + passphrase},
		}},
		"c-rtmp": {Address: config.Address{
			Transport: "ertmp", App: "live",
			StreamKeyRef: &config.SecretRef{Env: "RTMP_" + streamKey},
		}},
		"d-cmaf": {Address: config.Address{Transport: "cmaf-ingest", Path: "/live/ch-a"}},
	}}

	described := DescribeInputs(cfg)
	if len(described) != 4 {
		t.Fatalf("four declared inputs described %d of themselves: %+v", len(described), described)
	}

	want := map[string]struct {
		transport, endpoint string
		inherited           bool
	}{
		"a-multicast": {"udp", "udp://239.1.2.3:5000", false},
		"b-srt":       {"srt", "srt://ladder/hi", false},
		"c-rtmp":      {"ertmp", "ertmp://live", false},
		// The one transport that carries its own timeline, answered from the
		// declaration rather than from a fragment nobody has posted yet
		// (ING-14).
		"d-cmaf": {"cmaf-ingest", "cmaf-ingest:///live/ch-a", true},
	}
	for _, input := range described {
		expected, declared := want[input.Name]
		if !declared {
			t.Errorf("an input called %q was described and never declared", input.Name)
			continue
		}
		if input.Transport != expected.transport || input.Endpoint != expected.endpoint {
			t.Errorf("%s describes itself as %s on %q, want %s on %q",
				input.Name, input.Transport, input.Endpoint, expected.transport, expected.endpoint)
		}
		if input.TimelineInherited != expected.inherited {
			t.Errorf("%s reports timelineInherited=%t on %s, want %t",
				input.Name, input.TimelineInherited, input.Transport, expected.inherited)
		}
		for _, secret := range []string{passphrase, streamKey} {
			if strings.Contains(input.Endpoint, secret) {
				t.Errorf("%s renders %q, which carries a credential (OPS-5)", input.Name, input.Endpoint)
			}
		}
	}

	// In the order the document's names sort in, which is the order the body
	// lists them in: a reader comparing two nodes' answers compares two lists,
	// not two sets.
	for i := 1; i < len(described); i++ {
		if described[i-1].Name >= described[i].Name {
			t.Errorf("the descriptions are out of order: %q before %q",
				described[i-1].Name, described[i].Name)
		}
	}
}
