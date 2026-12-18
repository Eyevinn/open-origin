package channel

import (
	"testing"

	"github.com/Eyevinn/open-origin/internal/config"

	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// The stage holds one SourceTimescale for the whole channel, so what reaches it
// is the timescale the channel's inputs agree on. The loader is what makes
// "agree" true (internal/config's checkTimescales); this is the reading that
// carries the agreed value, and the fallback for a channel with no inputs at
// all, which has no transport to ask.
func TestTheStageTakesItsSourceTimescaleFromTheChannelsInputs(t *testing.T) {
	t.Parallel()
	for _, each := range []struct {
		name  string
		specs []ingest.InputSpec
		want  int64
	}{
		{
			name:  "no inputs at all falls back to the transport-stream clock",
			specs: nil,
			want:  timing.MPEG2TSTimescale,
		},
		{
			name:  "the transport-stream readers",
			specs: []ingest.InputSpec{{Name: "hi", Timescale: 90000}, {Name: "lo", Timescale: 90000}},
			want:  90000,
		},
		{
			name: "a millisecond producer is carried and not defaulted away",
			// What #157's eRTMP reader declares. Nothing in this build can
			// produce it yet, which is exactly why it is asserted here: the
			// plumbing has to carry a value it has never seen.
			specs: []ingest.InputSpec{{Name: "publish", Timescale: 1000}},
			want:  1000,
		},
		{
			name:  "a transport with no reader contributes no reading",
			specs: []ingest.InputSpec{{Name: "future", Timescale: 0}},
			want:  timing.MPEG2TSTimescale,
		},
	} {
		t.Run(each.name, func(t *testing.T) {
			if got := sourceTimescale(each.specs); got != each.want {
				t.Fatalf("sourceTimescale = %d, want %d", got, each.want)
			}
		})
	}
}

// inputs() is the one construction site, so it is the one place the transport's
// timescale is read — an operator's document never carries the field.
func TestEveryInputSpecLeavesTheConstructionSiteCarryingItsTimescale(t *testing.T) {
	t.Parallel()
	cfg := socketConfig(15000)
	cfg.Inputs["standby"] = config.Input{
		Address: config.Address{Transport: "rtp", Host: "127.0.0.1", Port: 15002},
		Tracks:  cfg.Inputs["main"].Tracks,
	}
	specs := inputs(cfg)
	if len(specs) == 0 {
		t.Fatal("the fixture declares no inputs")
	}
	for _, spec := range specs {
		want := ingest.SourceTimescale(spec.Address.Transport)
		if spec.Timescale != want {
			t.Errorf("input %s declares timescale %d, want %d for transport %q",
				spec.Name, spec.Timescale, want, spec.Address.Transport)
		}
	}
}

// The stage unwraps 33-bit timestamps when any input is a TS framing, by
// segmentGranular's any-input rule (DS2, user 2026-11-13): the TS leg of a mixed
// pair must still cross 2^33 (DEMUX-4), so only a channel with no TS input at all
// is told it has none.
func TestOnlyAChannelWithNoTSInputIsToldItHasNone(t *testing.T) {
	t.Parallel()
	on := func(transports ...string) []ingest.InputSpec {
		var specs []ingest.InputSpec
		for _, transport := range transports {
			specs = append(specs, ingest.InputSpec{Address: ingest.Address{Transport: transport}})
		}
		return specs
	}
	for _, each := range []struct {
		name  string
		specs []ingest.InputSpec
		want  bool
	}{
		{"no inputs keeps the timescale's domain", nil, false},
		{"a TS input", on(ingest.TransportSRT), false},
		{"a CMAF-Ingest hot input with a UDP standby", on(ingest.TransportCMAFIngest, ingest.TransportUDP), false},
		{"CMAF-Ingest alone", on(ingest.TransportCMAFIngest), true},
		{"hls-pull alone", on(ingest.TransportHLSPull), true},
	} {
		if got := noTSFraming(each.specs); got != each.want {
			t.Errorf("%s: noTSFraming = %t, want %t", each.name, got, each.want)
		}
	}
}
