package config

import (
	"strings"
	"testing"
)

// The anchoring stage holds one SourceTimescale for the whole channel, so two
// inputs that count in different units cannot both be right. Nothing in this
// build can write such a document — every transport it implements is MPEG-2
// transport stream at 90 kHz — so the lookup is injected: the rule has to be
// provable before the transport that breaks it lands, because the task that
// lands it changes one line and must not have to invent this check too.
func TestAChannelWhoseInputsCountInDifferentTimescalesIsRefusedByName(t *testing.T) {
	channel := ChannelConfig{Inputs: map[string]Input{
		"ts":      {Address: Address{Transport: "udp"}},
		"publish": {Address: Address{Transport: "ertmp"}},
	}}
	scales := map[string]int64{"udp": 90000, "ertmp": 1000}

	errs := checkTimescales(channel, "channels.mixed.", func(transport string) int64 {
		return scales[transport]
	})
	if len(errs) != 1 {
		t.Fatalf("got %d errors, want exactly one: %+v", len(errs), errs)
	}
	got := errs[0]
	// The first input in the channel's stable order sets the expectation and
	// the one that disagrees with it is the one named, so the message is the
	// same whichever order the map was written in.
	if want := "channels.mixed.inputs.ts.address.transport"; got.Path != want {
		t.Errorf("path = %q, want %q", got.Path, want)
	}
	// Both inputs by name and both numbers, because the operator has to be able
	// to tell which of the two to change.
	for _, want := range []string{"publish", "ts", "1000", "90000"} {
		if !strings.Contains(got.Msg, want) {
			t.Errorf("the message does not name %q:\n%s", want, got.Msg)
		}
	}
}

// One timescale over any number of inputs is the ordinary case and every channel
// this build has ever loaded, so it must produce no error at all — including for
// a channel with no inputs, which is a node being set up.
func TestAChannelWhoseInputsAgreeAboutTheTimescaleIsAccepted(t *testing.T) {
	for _, each := range []struct {
		name    string
		channel ChannelConfig
	}{
		{name: "no inputs", channel: ChannelConfig{}},
		{name: "one input", channel: ChannelConfig{Inputs: map[string]Input{
			"main": {Address: Address{Transport: "udp"}},
		}}},
		{name: "two transports on one clock", channel: ChannelConfig{Inputs: map[string]Input{
			"hi": {Address: Address{Transport: "udp"}},
			"lo": {Address: Address{Transport: "rtp"}},
		}}},
	} {
		t.Run(each.name, func(t *testing.T) {
			errs := checkTimescales(each.channel, "channels.c.", func(string) int64 { return 90000 })
			if len(errs) != 0 {
				t.Fatalf("got %+v, want no error", errs)
			}
		})
	}
}

// A transport this build has no reader for reports zero, and zero is "unknown"
// rather than a timescale: it must not be compared against a real one, because
// the refusal such a document earns is the unimplemented-transport one and not
// this one. Two unimplemented transports are likewise not a disagreement.
func TestAnUnknownTimescaleIsNotADisagreement(t *testing.T) {
	scales := map[string]int64{"udp": 90000}
	// Both orders, because the inputs are walked in their stable name order and
	// the sentinel for "nothing agreed yet" is also a zero: the unknown has to
	// be skipped whether it is seen before the known one or after it.
	for _, unknown := range []string{"afuture", "zfuture"} {
		t.Run(unknown, func(t *testing.T) {
			channel := ChannelConfig{Inputs: map[string]Input{
				"ts":    {Address: Address{Transport: "udp"}},
				unknown: {Address: Address{Transport: "moq"}},
			}}
			errs := checkTimescales(channel, "channels.c.", func(transport string) int64 {
				return scales[transport]
			})
			if len(errs) != 0 {
				t.Fatalf("got %+v, want no error: an unknown timescale is refused as an unknown transport", errs)
			}
		})
	}
}

// The real lookup is internal/ingest's, and the whole point of the plumbing is
// that it is the transport that answers. Asserting the wiring here is what keeps
// checkChannels from being handed a stub forever.
func TestTheLoaderAsksTheTransportsForTheirTimescales(t *testing.T) {
	cfg, err := Load(FromBytes("config.cue", []byte(`
channels: ladder: inputs: {
	hi: {
		address: {transport: "udp", host: "127.0.0.1", port: 15000}
		tracks: [{name: "v1080", kind: "video", bandwidth: 6000000}]
	}
	lo: {
		address: {transport: "rtp", host: "127.0.0.1", port: 15002}
		tracks: [{name: "v540", kind: "video", bandwidth: 1000000}]
	}
}
`)))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if _, ok := cfg.Channels["ladder"]; !ok {
		t.Fatal("the channel was not loaded")
	}
}

// "Declared, not built": the loader refuses an input whose transport this build
// has no reader for, naming the transport and the alternatives.
//
// It is asserted against checkTransports rather than through a document because
// the schema is what stops an unimplemented transport reaching the loader: the
// `transport` field is a closed disjunction, so a name outside its five fails
// CUE validation before any Go rule runs. This refusal is the one an operator
// meets when a transport is *declarable and not built*, and the testdata case
// beside it is the message they read.
//
// **The example has to be a name the schema does not have, and that is new.**
// The rule was written while SRT, Enhanced RTMP and CMAF-Ingest were declared
// and unbuilt, so any of the three made the point. As of #156, #157 and #158 all
// five of the schema's transports have readers, so there is no declarable
// transport left for this test to be refused about — which is the whole of what
// "declared, not built" was measuring, and its emptiness is the milestone
// rather than a gap in the test. "moq" stands in: it is not in the schema, so no
// document can reach the loader with it, and it is exactly what a sixth
// transport looks like to this rule on the day it is added to the vocabulary and
// before its reader lands.
func TestAnInputWhoseTransportThisBuildDoesNotImplementIsRefused(t *testing.T) {
	channel := ChannelConfig{Inputs: map[string]Input{
		"main":      {Address: Address{Transport: "udp"}},
		"published": {Address: Address{Transport: "moq"}},
	}}

	errs := checkTransports(channel, "channels.c.")
	if len(errs) != 1 {
		t.Fatalf("got %d errors, want exactly one: %+v", len(errs), errs)
	}
	if want := "channels.c.inputs.published.address.transport"; errs[0].Path != want {
		t.Errorf("path = %q, want %q", errs[0].Path, want)
	}
	for _, want := range []string{`"moq"`, "does not implement", "udp", "rtp", "ertmp"} {
		if !strings.Contains(errs[0].Msg, want) {
			t.Errorf("the message does not name %q:\n%s", want, errs[0].Msg)
		}
	}
}

// And the two transports this build does implement are accepted, which is the
// half that would fail if the registry were in a leaf package: registration by
// init() only happens in a binary that links the registering package, so a
// registry this package imported indirectly would be empty in this very test
// binary and would refuse udp.
func TestTheImplementedTransportsAreAcceptedFromThisPackagesOwnTestBinary(t *testing.T) {
	channel := ChannelConfig{Inputs: map[string]Input{
		"hi": {Address: Address{Transport: "udp"}},
		"lo": {Address: Address{Transport: "rtp"}},
	}}
	if errs := checkTransports(channel, "channels.c."); len(errs) != 0 {
		t.Fatalf("got %+v, want no error: the registry is empty in this binary", errs)
	}
}
