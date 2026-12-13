package channel

import (
	"bytes"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestTheChannelDocumentsCarriageReachesTheInitBytes is the one assertion that
// spans the whole chain this task adds: an operator writes one word in a
// channel document, and the init a player fetches carries a different sample
// entry.
//
// It is a single test rather than four because each link is already pinned
// where it lives — internal/config asserts the default and the vocabulary,
// internal/packager asserts the four inits and the prepend — and what is
// unpinned is that the links are connected. A carriage that reached
// api.ClassificationPolicy and stopped there would pass every one of those
// tests and ship avc1 to a channel that asked for avc3.
func TestTheChannelDocumentsCarriageReachesTheInitBytes(t *testing.T) {
	t.Parallel()
	out := classificationPolicy(config.ChannelConfig{Carriage: config.CarriageOutOfBand})
	if out.InbandParamSets {
		t.Error("an out-of-band channel produced a policy asking for inband parameter sets")
	}
	in := classificationPolicy(config.ChannelConfig{Carriage: config.CarriageInband})
	if !in.InbandParamSets {
		t.Fatal("an inband channel produced a policy asking for out-of-band parameter sets")
	}

	carriageSets := api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
	entries := map[bool]string{}
	for _, policy := range []api.ClassificationPolicy{out, in} {
		sink := NewSink(SinkOptions{
			SegmentDuration: sinkSegment,
			Channel:         "ch-a",
			Tracks:          declaredFixtureTracks(),
			Classification:  policy,
		})
		_, init, err := sink.describeTrack("v720", carriageSets, mustGrid(t))
		if err != nil {
			t.Fatalf("describing v720 under inbandParamSets=%t: %v", policy.InbandParamSets, err)
		}
		entries[policy.InbandParamSets] = sampleEntryName(t, init.Data)
	}

	if got, want := entries[false], "avc1"; got != want {
		t.Errorf("the out-of-band init's sample entry is %q, want %q — "+
			"every channel that says nothing about carriage must keep the bytes it had", got, want)
	}
	if got, want := entries[true], "avc3"; got != want {
		t.Errorf("the inband init's sample entry is %q, want %q", got, want)
	}
}

// mustGrid is the fixture grid the ladder tests use, built here so this test
// depends on no other test's run.
func mustGrid(t *testing.T) timing.Grid {
	t.Helper()
	grid, err := timing.NewGrid(ladderGrid(), 500*time.Millisecond)
	if err != nil {
		t.Fatalf("the fixture grid: %v", err)
	}
	return grid
}

// sampleEntryName finds the four-character sample entry name in an init
// segment's bytes.
//
// It searches the bytes rather than decoding them, deliberately: this package
// is the composition root for the packager and not a second reader of fMP4, and
// internal/packager's own tests are where the boxes are parsed. What is asserted
// here is that these particular bytes came out of the other branch.
func sampleEntryName(t *testing.T, init []byte) string {
	t.Helper()
	for _, name := range []string{"avc1", "avc3", "hvc1", "hev1"} {
		if bytes.Contains(init, []byte(name)) {
			return name
		}
	}
	t.Fatalf("the init carries none of the four video sample entry names")
	return ""
}
