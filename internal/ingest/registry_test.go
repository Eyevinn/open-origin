package ingest

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// This build's registry, as an equality rather than a containment.
//
// It is the "declared, not built" line in one place. The schema declares five
// transports so that SRT, eRTMP and CMAF-Ingest need no schema change when they
// land, and this is what says which of them exist today — so a task that lands a
// reader adds one name here and the change is visible in a diff, and a task that
// declares a transport without landing one cannot make it look implemented.
//
// One name per landed reader, and that one line is the only shared thing a
// transport's arrival touches: udp.go and rtp.go registered the first two,
// srt.go the third, ertmp.go the fourth, cmafingest.go the fifth, hlspull.go the
// sixth.
func TestThisBuildImplementsTheTransportsWhoseReadersHaveLanded(t *testing.T) {
	want := []string{TransportCMAFIngest, TransportERTMP, TransportHLSPull, TransportRTP, TransportSRT, TransportUDP}
	if got := ImplementedTransports(); !slices.Equal(got, want) {
		t.Fatalf("the registry holds %v, want exactly %v", got, want)
	}
	for _, transport := range want {
		if !Implemented(transport) {
			t.Errorf("%q is listed and not implemented", transport)
		}
	}
	// Names outside the schema's vocabulary entirely. A transport that *is* in
	// the vocabulary and has no reader needs no entry here — the equality above
	// is already what says the registry holds nothing else — and listing them
	// would be a second place every parallel transport task had to edit.
	for _, transport := range []string{"moq", "rist", ""} {
		if Implemented(transport) {
			t.Errorf("%q is implemented by a build that has no reader for it", transport)
		}
	}
}

// Both gates on an unimplemented transport say the same thing, and both name the
// transport and the alternatives.
//
// Two gates because they catch it at two moments: the loader refuses the
// document, and validate refuses a source built from one that never went through
// the loader — a test, or a caller inside this process. An operator who fixes
// the first should never meet a differently-worded second, which is why the
// message is minted once.
func TestAnUnimplementedTransportIsRefusedInOneWording(t *testing.T) {
	// A name the schema does not carry, so the assertion survives every
	// transport this epic lands: a test pinned to one of the five would have to
	// be moved by whichever task implemented it next.
	message := UnimplementedTransport("moq")
	for _, want := range []string{`"moq"`, "does not implement"} {
		if !strings.Contains(message, want) {
			t.Errorf("the refusal does not contain %q:\n%s", want, message)
		}
	}
	// And the alternatives are the registry's own answer rather than a list
	// restated here, which is the other half of not churning.
	if alternatives := strings.Join(ImplementedTransports(), ", "); !strings.Contains(message, alternatives) {
		t.Errorf("the refusal does not offer %q:\n%s", alternatives, message)
	}

	o := CompositeOptions{
		Channel:   "bad",
		Clock:     timing.NewScriptedClock(epoch),
		Heartbeat: time.Second,
		Inputs: []InputSpec{{
			Name:    "main",
			Address: Address{Transport: "moq"},
			Tracks:  []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
		}},
	}
	err := o.validate()
	if err == nil {
		t.Fatal("a composite declaring a transport with no reader validated")
	}
	if !strings.Contains(err.Error(), message) {
		t.Errorf("validate says %q, want it to carry the one refusal %q", err, message)
	}

	if _, err := newSource(o, o.Inputs[0], nil); err == nil {
		t.Fatal("a source was built for a transport with no constructor")
	}
}

// The alternatives are sorted, because they reach an operator: a message whose
// "use one of" came out in map order would differ between two runs of one build.
func TestTheRefusalsAlternativesAreSorted(t *testing.T) {
	got := ImplementedTransports()
	if !slices.IsSorted(got) {
		t.Fatalf("ImplementedTransports returned %v, which is not sorted", got)
	}
}

// A second registration for one transport is two readers for one wire name, and
// which one a channel got would depend on link order. It panics rather than
// winning, and this is the test that keeps the guard from being a comment with
// syntax — it can only be introduced by editing this package, so it can only be
// caught here.
//
// Neither case reaches the map: register panics before it writes, so the
// registry is the same afterwards as before.
func TestRegisteringATransportTwiceIsARefusalRatherThanLastOneWins(t *testing.T) {
	for _, each := range []struct {
		name      string
		transport string
	}{
		{name: "a duplicate", transport: TransportUDP},
		{name: "the empty name", transport: ""},
	} {
		t.Run(each.name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("registering %q was accepted", each.transport)
				}
			}()
			register(each.transport, newUDPSource)
		})
	}
	if want := []string{TransportCMAFIngest, TransportERTMP, TransportHLSPull, TransportRTP, TransportSRT, TransportUDP}; !slices.Equal(ImplementedTransports(), want) {
		t.Fatalf("the refused registrations changed the registry to %v", ImplementedTransports())
	}
}
