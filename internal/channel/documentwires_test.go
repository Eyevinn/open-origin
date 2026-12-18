package channel

import (
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
)

// Three fields of a channel document that reach internal/ingest through this
// package's translation and through nothing else. Until #368 each was held only
// by a default `make live` lane, and `make check` does not run the live suite, so
// a copy dropped here passed every gate a commit is held to (the M3 close-out
// audit, probes A2, B1 and B3).
//
// Each test reads the value off what this package hands the ingest side, the
// way TestADocumentsRepublishPolicyReachesTheDoor reads republish, and each goes
// through the real loader so the schema's default is part of what is asserted.
// What internal/ingest then does with the value is that package's own test,
// from the same field.

// loadedChannel is the one channel a document declares, loaded as a node would.
func loadedChannel(t *testing.T, document string) config.ChannelConfig {
	t.Helper()

	cfg, err := config.Load(config.FromBytes("config.cue", []byte(document)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	return cfg.Channels["ch-a"]
}

// TestAnSRTCallersLatencyReachesTheDial is SRT caller `address.latency` on its
// way to the dial: internal/ingest sets gosrt's Latency from InputSpec's
// Address.Latency, and TestACallerReportsTheLatencyItNegotiatedAndNotTheOneItAskedFor
// dials with that field. Dropped here, every caller would dial with gosrt's own
// 120 ms whatever the document said.
//
// The undeclared arm is the schema's default arriving too. It is the same number
// gosrt would pick on its own, so it is the declared arm that fails first; the
// default is asserted so that a document that says nothing is known to say 120 ms
// rather than to fall through to a library.
func TestAnSRTCallersLatencyReachesTheDial(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		latency string
		want    time.Duration
	}{
		"declared":   {latency: `, latency: "300ms"`, want: 300 * time.Millisecond},
		"undeclared": {want: 120 * time.Millisecond},
	} {
		t.Run(name, func(t *testing.T) {
			specs := inputs(loadedChannel(t, `
channels: "ch-a": inputs: main: {
	address: {transport: "srt", mode: "caller", host: "127.0.0.1", port: 6000`+row.latency+`}
	tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
}
`))
			if len(specs) != 1 {
				t.Fatalf("one declared input became %d InputSpecs", len(specs))
			}
			if got := specs[0].Address.Latency; got != row.want {
				t.Errorf("the caller dials with a TSBPD delay of %s, want the document's %s", got, row.want)
			}
		})
	}
}

// TestAStandbyInputIsAStandbyLegAndAnActiveOneIsNot is `#Input.role` on its way
// to the merge: InputSpec.Standby is ING-13's one bit, whether merge forwards what
// a branch produces before a failover. Dropped here, a standby would be one more
// active, and a hot/standby pair would be two encoders feeding one channel at
// once.
//
// Both halves, because either mistake is a wrong channel: a standby read as an
// active interleaves two sources, and an active read as a standby carries
// nothing until it has "failed over" to itself.
func TestAStandbyInputIsAStandbyLegAndAnActiveOneIsNot(t *testing.T) {
	t.Parallel()
	specs := inputs(loadedChannel(t, redundantChannel("")))

	want := map[string]bool{"main": false, "backup": true}
	if len(specs) != len(want) {
		t.Fatalf("two declared inputs became %d InputSpecs", len(specs))
	}
	for _, spec := range specs {
		standby, declared := want[spec.Name]
		if !declared {
			t.Fatalf("an InputSpec named %q, which the document does not declare", spec.Name)
		}
		if spec.Standby != standby {
			t.Errorf("input %q reached the merge with Standby = %t, want %t", spec.Name, spec.Standby, standby)
		}
	}
}

// TestTheChannelsSwitchBackReachesTheRedundancyArbiter is `switchBack` on its
// way to the arbiter, which reads it off ingest.Redundancy and nowhere else.
// internal/ingest reads an empty value as manual, so a copy dropped here would
// leave a channel that asked for "preferred" on its standby for good after the
// first failover, and nothing on the channel would say why.
func TestTheChannelsSwitchBackReachesTheRedundancyArbiter(t *testing.T) {
	t.Parallel()
	for name, row := range map[string]struct {
		switchBack string
		want       string
	}{
		"preferred":  {switchBack: `switchBack: "preferred"`, want: ingest.SwitchBackPreferred},
		"manual":     {switchBack: `switchBack: "manual"`, want: ingest.SwitchBackManual},
		"undeclared": {want: ingest.SwitchBackManual},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := loadedChannel(t, redundantChannel(row.switchBack))
			if got := redundancyFor(cfg, inputs(cfg)).SwitchBack; got != row.want {
				t.Errorf("the arbiter was handed switchBack %q, want %q", got, row.want)
			}
		})
	}
}

// redundantChannel is examples/redundant-inputs.cue's pair, an active and its
// standby on one track set, with one more line of the channel block if given.
func redundantChannel(extra string) string {
	return `
channels: "ch-a": {
	inputs: {
		main: {
			role: "active"
			address: {transport: "udp", host: "127.0.0.1", port: 5000}
			tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
		}
		backup: {
			role: "standby"
			address: {transport: "udp", host: "127.0.0.1", port: 5001}
			tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
		}
	}
	` + extra + `
}
`
}
