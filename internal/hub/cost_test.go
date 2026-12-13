package hub

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// runbookPath is the operator page the capacity table is committed in. The
// generated block is bounded by the two markers below, which are what lets this
// test compare the committed table against the constants without reading the
// prose around it.
const (
	runbookPath = "../../docs/runbook.md"

	tableBegin = "<!-- BEGIN GENERATED: internal/hub/cost_test.go weightTable -->"
	tableEnd   = "<!-- END GENERATED -->"
)

// TestWeighPricesOneTermAtATime is the cost model's table. Each case adds
// exactly one term to the channel before it, so a wrong constant names itself
// rather than showing up as a total that is off by something.
func TestWeighPricesOneTermAtATime(t *testing.T) {
	cases := []struct {
		name string
		cfg  config.ChannelConfig
		want int
	}{
		{
			// The floor, and the reason it is a floor: a configured channel with
			// nothing to ingest still has a supervisor, a timeline, a health cell
			// and a pair of manifest renderers. Zero would say it is free.
			name: "a channel with no inputs weighs the floor",
			cfg:  config.ChannelConfig{},
			want: weightChannelBase,
		},
		{
			name: "one UDP input with no tracks is the floor plus the transport",
			cfg:  channelOf(input("udp")),
			want: weightChannelBase + weightInputUDP,
		},
		{
			name: "RTP costs more than UDP: a reorder window and a jitter estimate",
			cfg:  channelOf(input("rtp")),
			want: weightChannelBase + weightInputRTP,
		},
		{
			// All three are reachable from a validated document since M3's
			// contribution epic, and all three terms are measurements since its
			// close-out — the sitting is named in cost.go's comment. These cases
			// read the constants rather than literals, so a recalibration moves
			// the weight and not the test.
			name: "SRT",
			cfg:  channelOf(input("srt")),
			want: weightChannelBase + weightInputSRT,
		},
		{
			name: "eRTMP",
			cfg:  channelOf(input(ingest.TransportERTMP)),
			want: weightChannelBase + weightInputRTMP,
		},
		{
			name: "CMAF-Ingest",
			cfg:  channelOf(input("cmaf-ingest")),
			want: weightChannelBase + weightInputCMAFIngest,
		},
		{
			// A transport nobody has taught this file about costs what the
			// cheapest known one does, rather than nothing: a term that silently
			// costs zero is the failure the whole file is about.
			name: "an unknown transport is not free",
			cfg:  channelOf(input("carrier-pigeon")),
			want: weightChannelBase + weightInputUDP,
		},
		{
			// Per channel, not per rendition, and only when the channel opts in:
			// the false case is the floor case above.
			name: "thumbnails add their term to the channel",
			cfg:  config.ChannelConfig{Thumbnails: true},
			want: weightChannelBase + weightThumbnails,
		},
		{
			name: "audio is small and is not zero",
			cfg:  channelOf(input("udp", track("a-main", "audio", 128_000))),
			want: weightChannelBase + weightInputUDP + weightAudio,
		},
		{
			name: "video below 2.5 Mbit/s is the small bucket",
			cfg:  channelOf(input("udp", track("v540", "video", 900_000))),
			want: weightChannelBase + weightInputUDP + weightVideoSmall,
		},
		{
			// The boundary is inclusive on the floor, which is the half the
			// arithmetic can get wrong without any test noticing.
			name: "video at exactly 2.5 Mbit/s is the medium bucket",
			cfg:  channelOf(input("udp", track("v1080", "video", videoMediumFloorBits))),
			want: weightChannelBase + weightInputUDP + weightVideoMedium,
		},
		{
			name: "video just under 9 Mbit/s is still the medium bucket",
			cfg:  channelOf(input("udp", track("v1080", "video", videoLargeFloorBits-1))),
			want: weightChannelBase + weightInputUDP + weightVideoMedium,
		},
		{
			name: "video at exactly 9 Mbit/s is the large bucket",
			cfg:  channelOf(input("udp", track("v2160", "video", videoLargeFloorBits))),
			want: weightChannelBase + weightInputUDP + weightVideoLarge,
		},
		{
			// Resolution is what the PRD asked the video term to read and what
			// the schema leaves empty in the ordinary case, so a weight that read
			// it would put almost every real channel in the cheapest bucket. This
			// case is the assertion that it does not: two tracks of the same
			// bitrate weigh the same whatever either one declares it is.
			name: "the video term reads bandwidth and not the declared resolution",
			cfg: channelOf(input("udp",
				resolutionOf(track("v2160", "video", 900_000), "3840x2160"))),
			want: weightChannelBase + weightInputUDP + weightVideoSmall,
		},
		{
			// The three-input ABR ladder in examples/abr-ladder.cue, priced
			// term by term: floor, three UDP inputs, a 6 Mbit/s and two
			// sub-2.5 Mbit/s renditions, one audio track.
			name: "a three-input ladder sums every term",
			cfg: channelOf(
				input("udp", track("v1080", "video", 6_000_000), track("a-main", "audio", 128_000)),
				input("udp", track("v720", "video", 1_800_000)),
				input("udp", track("v540", "video", 900_000)),
			),
			want: weightChannelBase + 3*weightInputUDP +
				weightVideoMedium + 2*weightVideoSmall + weightAudio,
		},
		{
			// The same ladder with thumbnails: one term, not one per rendition,
			// because the image track is decoded from one video variant.
			name: "thumbnails on a three-rendition ladder add one term",
			cfg: thumbnailsOn(channelOf(
				input("udp", track("v1080", "video", 6_000_000), track("a-main", "audio", 128_000)),
				input("udp", track("v720", "video", 1_800_000)),
				input("udp", track("v540", "video", 900_000)),
			)),
			want: weightChannelBase + 3*weightInputUDP +
				weightVideoMedium + 2*weightVideoSmall + weightAudio + weightThumbnails,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := Weigh(c.cfg); got != c.want {
				t.Errorf("Weigh = %d, want %d", got, c.want)
			}
		})
	}
}

// TestTheVideoBucketsSwitchAtTheirStatedBitrates holds both floors from either
// side with the bitrates written out. The table above names its boundary cases
// with videoMediumFloorBits and videoLargeFloorBits, so a floor moved up or down
// moves both of a case's sides and the cases still agree with it; and a rendition
// well inside a bucket, like the 6 Mbit/s one in the ladder, holds the large floor
// from below only. The floors are the ratified hub weights' (the bucket boundaries
// of cost.go): 2.5 Mbit/s and 9 Mbit/s, inclusive.
func TestTheVideoBucketsSwitchAtTheirStatedBitrates(t *testing.T) {
	for _, c := range []struct {
		bandwidth int
		want      int
	}{
		{2_499_999, weightVideoSmall},
		{2_500_000, weightVideoMedium},
		{8_999_999, weightVideoMedium},
		{9_000_000, weightVideoLarge},
	} {
		got := Weigh(channelOf(input("udp", track("v", "video", c.bandwidth))))
		if want := weightChannelBase + weightInputUDP + c.want; got != want {
			t.Errorf("a %d bit/s video track makes the channel weigh %d, want %d", c.bandwidth, got, want)
		}
	}
}

// TestEveryImplementedTransportHasItsOwnWeight holds inputWeights to the
// transport registry in both directions, because the table above cannot: the
// eRTMP and UDP weights are both 1, so an eRTMP input that fell through to the
// default would be priced right by accident and every Weigh case would pass
// (#457). The registry is what the loader admits a transport against, so it is
// the set of transports a validated document can price.
//
// An implemented transport with no row is priced as UDP silently, which is the
// defect; a row with no implemented transport is a key no document can reach,
// which is how the defect looked from this side — a "rtmp" row beside an
// "ertmp" reader.
func TestEveryImplementedTransportHasItsOwnWeight(t *testing.T) {
	implemented := ingest.ImplementedTransports()
	for _, transport := range implemented {
		if _, priced := inputWeights[transport]; !priced {
			t.Errorf("transport %q is implemented and has no row in inputWeights, so it is priced as UDP", transport)
		}
	}
	for transport := range inputWeights {
		if !ingest.Implemented(transport) {
			t.Errorf("inputWeights prices %q, which no reader registers (implemented: %v)", transport, implemented)
		}
	}
}

// TestWeighReadsOnlyTheTracksAndInputs is the purity claim from the other side.
// Weigh's signature already stops it reading a clock, hub state or the node
// configuration; what a signature cannot stop is it reading a channel field that
// has nothing to do with cost, which would make a window edit — an edit the
// channel absorbs without restarting — change what the node thinks it is
// carrying. The one channel-level field it does read is thumbnails, which
// TestWeighPricesOneTermAtATime prices.
func TestWeighReadsOnlyTheTracksAndInputs(t *testing.T) {
	cfg := channelOf(input("udp", track("v1080", "video", 3_000_000)))
	before := Weigh(cfg)

	cfg.Window = config.Duration(120 * time.Second)
	cfg.HeartbeatInterval = config.Duration(9 * time.Second)
	cfg.SegmentDuration = config.Duration(6 * time.Second)
	cfg.FrameRate = "30000/1001"
	cfg.StartPolicy = "degraded"
	cfg.Filler.MaxDuration = config.Duration(time.Hour)

	if after := Weigh(cfg); after != before {
		t.Errorf("Weigh = %d after editing fields that are not tracks or inputs, want %d", after, before)
	}
}

// TestEveryExampleChannelWeighsWhatItSays prices the shipped examples by name.
// They are the documents an operator copies, so they are the shapes the weights
// are read through — and a calibration that made the four-channel capacity
// example stop demonstrating what its prose says would show up here first.
func TestEveryExampleChannelWeighsWhatItSays(t *testing.T) {
	// Two examples are absent deliberately: minimal.cue and ha-profile.cue
	// configure no channels at all.
	want := map[string]map[api.ChannelID]int{
		// Floor only: four channels with no inputs, which is what makes the
		// example about the count gate and not about the budget.
		"capacity-limited.cue": {"news": 4, "sports": 4, "traffic": 4, "weather": 4},
		"three-channels.cue":   {"news": 4, "sports": 4, "weather": 4},
		"view-node.cue":        {"news": 4, "sports": 4},

		// The reference shape — one UDP input, one medium-bucket video
		// rendition, one audio track — which is the channel the built-in budget
		// is fifty of.
		"cold-start.cue":      {"demo": ReferenceChannelUnits},
		"cold-start-hevc.cue": {"demo": ReferenceChannelUnits},
		"dvr-spill.cue":       {"demo": ReferenceChannelUnits},
		"filler.cue":          {"demo": ReferenceChannelUnits},
		"multicast.cue":       {"demo": ReferenceChannelUnits},
		"single-track.cue":    {"demo": ReferenceChannelUnits},

		// Floor, three UDP inputs, 6 Mbit/s + 1.8 Mbit/s + 0.9 Mbit/s video, one
		// audio track: 4 + 3 + 8 + 4 + 4 + 1. Twice the reference channel, which
		// is the whole claim of the cost model — this is the shape a count-only
		// gate admits as one of fifty.
		"abr-ladder.cue": {"ladder": 28},
	}

	for name, channels := range want {
		t.Run(name, func(t *testing.T) {
			cfg, err := config.Load(config.FromFile(filepath.Join("..", "..", "examples", name)))
			if err != nil {
				t.Fatalf("loading examples/%s: %v", name, err)
			}
			if len(cfg.Channels) != len(channels) {
				t.Fatalf("examples/%s configures %d channels, this test names %d",
					name, len(cfg.Channels), len(channels))
			}
			for id, units := range channels {
				if got := Weigh(cfg.Channels[id]); got != units {
					t.Errorf("%s weighs %d units, want %d", id, got, units)
				}
			}
		})
	}
}

// TestTheDefaultBudgetIsFiftyReferenceChannels ties the schema's built-in
// maxUnits to the constants it was derived from. Without it the two drift on the
// first calibration: task #147 rewrites cost.go, defaults.cue keeps a number
// that used to mean fifty channels, and the node is silently sized for something
// nobody chose.
func TestTheDefaultBudgetIsFiftyReferenceChannels(t *testing.T) {
	cfg := mustLoad(t, `
channels: reference: inputs: hi: {
	address: {transport: "udp", host: "127.0.0.1", port: 5000}
	tracks: [
		{name: "v1080", kind: "video", bandwidth: 3_000_000},
		{name: "a-main", kind: "audio", bandwidth: 128_000},
	]
}`)

	// The reference channel is a document and not an arithmetic identity: if
	// Weigh stopped agreeing with the sum the constant is written as, the
	// constant would still be self-consistent and would mean nothing.
	if got := Weigh(cfg.Channels["reference"]); got != ReferenceChannelUnits {
		t.Fatalf("the reference channel weighs %d units, and ReferenceChannelUnits is %d",
			got, ReferenceChannelUnits)
	}
	if want := cfg.Node.MaxChannels * ReferenceChannelUnits; cfg.Node.MaxUnits != want {
		t.Errorf("the built-in maxUnits is %d and %d reference channels weigh %d.\n"+
			"Either defaults.cue's maxUnits or internal/hub/cost.go moved without the other; "+
			"the budget is meant to be maxChannels reference channels exactly.",
			cfg.Node.MaxUnits, cfg.Node.MaxChannels, want)
	}
}

// TestOccupancySumsEveryAdmittedLifecycleAndNoRejectedOne is the summation, with
// five differently-weighted channels — the first test in this repository that
// would notice the sum being taken over the wrong set. Three channels was the
// largest fixture here before the cost model, and three equal channels cannot
// tell a sum from a count.
func TestOccupancySumsEveryAdmittedLifecycleAndNoRejectedOne(t *testing.T) {
	states := []State{
		{ID: "ch-a", Lifecycle: LifecycleRunning, Weight: 14},
		{ID: "ch-b", Lifecycle: LifecycleAdmitted, Weight: 28},
		// Failed and restarting both still hold what they were admitted with:
		// the operator's fix is to repair the channel, not to have the node hand
		// its capacity away while they are looking at it.
		{ID: "ch-c", Lifecycle: LifecycleFailed, Weight: 9},
		{ID: "ch-d", Lifecycle: lifecycleRestarting, Weight: 5},
		// Never admitted, so it holds neither a slot nor a unit.
		{ID: "ch-e", Lifecycle: LifecycleRejected, Weight: 40},
	}

	running, used := Occupancy(states)
	if running != 4 {
		t.Errorf("running = %d, want 4 — every lifecycle but rejected holds a slot", running)
	}
	if want := 14 + 28 + 9 + 5; used != want {
		t.Errorf("used = %d, want %d — the rejected channel's %d units are not the node's",
			used, want, 40)
	}
}

// TestTheRunbookCarriesTheTableTheConstantsRender is AD-6's other half. The
// weights ship provisional and task #147 calibrates them; a runbook table an
// operator sizes a node from, left behind by that commit, is worse than no table
// at all — so the committed block is generated and this is what fails when it
// goes stale.
func TestTheRunbookCarriesTheTableTheConstantsRender(t *testing.T) {
	raw, err := os.ReadFile(runbookPath)
	if err != nil {
		t.Fatalf("reading %s: %v", runbookPath, err)
	}

	_, after, found := strings.Cut(string(raw), tableBegin)
	if !found {
		t.Fatalf("%s carries no %s marker; the generated table has no home", runbookPath, tableBegin)
	}
	committed, _, found := strings.Cut(after, tableEnd)
	if !found {
		t.Fatalf("%s opens the generated block and never closes it with %s", runbookPath, tableEnd)
	}

	if got, want := strings.TrimSpace(committed), strings.TrimSpace(weightTable()); got != want {
		t.Errorf("the capacity table in %s is not what internal/hub/cost.go renders.\n"+
			"Paste this between the markers:\n\n%s\n\ncommitted:\n\n%s", runbookPath, want, got)
	}
}

// weightRow is one line of the table weightTable renders below, as the runbook
// prints it.
type weightRow struct {
	term     string
	constant string
	units    int
}

// weightTable renders the capacity section's weight table from cost.go's
// constants, as GitHub-flavoured Markdown.
//
// It lives in the test because the test is the whole generation path: the
// runbook's copy is checked against it by
// TestTheRunbookCarriesTheTableTheConstantsRender, and a stale table is
// regenerated by reading what that failure prints and pasting it. No make
// target and nothing in production renders this, so a node carries no Markdown
// writer for a document it never serves — task #147 edits the constants, runs
// the test, and pastes. That is the whole of AD-6's "calibration is one commit
// and not a doc sweep".
func weightTable() string {
	rows := []weightRow{
		{"Every channel, before any track or input", "weightChannelBase", weightChannelBase},
		{"Video track under " + mbit(videoMediumFloorBits) + " Mbit/s", "weightVideoSmall", weightVideoSmall},
		{"Video track from " + mbit(videoMediumFloorBits) + " up to " + mbit(videoLargeFloorBits) + " Mbit/s", "weightVideoMedium", weightVideoMedium},
		{"Video track at " + mbit(videoLargeFloorBits) + " Mbit/s and above", "weightVideoLarge", weightVideoLarge},
		{"Audio track", "weightAudio", weightAudio},
		{"Channel with `thumbnails: true` — measured 2026-10-14 (`make calibrate-weights`)", "weightThumbnails", weightThumbnails},
		{"Input over UDP", "weightInputUDP", weightInputUDP},
		{"Input over RTP", "weightInputRTP", weightInputRTP},
		{"Input over SRT — re-sat 2026-11-09 on the Linux gate box at the sized door (`make calibrate-weights`, three sittings, #1359): RSS 0.9–1.1×, CPU 1.5× udp's with no media lost, so the rule reads 2, as the user decided on 2026-11-10 (#1359), with the caveats that the box-wide `Udp RcvbufErrors` moved in every twenty-channel arm while no sequence was skipped at read, and that the grant was measured with `rmem_max` raised, not on a default Linux", "weightInputSRT", weightInputSRT},
		{"Input over eRTMP — measured 2026-10-25 (`make calibrate-weights`, three sittings): RSS 1.2×, CPU 0.7× udp's on the same media (#1347)", "weightInputRTMP", weightInputRTMP},
		{"Input over CMAF-Ingest — measured 2026-10-24 (`make calibrate-weights`, three sittings): RSS 1.2×, CPU 0.9× udp's on the same media (#1320)", "weightInputCMAFIngest", weightInputCMAFIngest},
		{"Input over hls-pull — tracks CMAF-Ingest's (#1283); measured beside it 2026-10-24: RSS 1.2×, CPU 1.0× udp's (#1320)", "weightInputHLSPull", weightInputHLSPull},
		{"**The reference channel**: HD video, one audio track, one UDP input",
			"ReferenceChannelUnits", ReferenceChannelUnits},
	}

	var out strings.Builder
	out.WriteString("| Term | Constant in `internal/hub/cost.go` | Units |\n")
	out.WriteString("|---|---|---|\n")
	for _, row := range rows {
		fmt.Fprintf(&out, "| %s | `%s` | %d |\n", row.term, row.constant, row.units)
	}
	return out.String()
}

// mbit renders a bucket floor in bits per second as the table's Mbit/s label,
// with no trailing zeros, so a moved floor moves its row's words (#2677).
func mbit(bits int) string {
	return strconv.FormatFloat(float64(bits)/1e6, 'f', -1, 64)
}

// --- fixtures -------------------------------------------------------------

// channelOf builds a ChannelConfig out of inputs alone. The inputs are keyed by
// position, because Weigh sums over them and nothing here depends on the name.
func channelOf(inputs ...config.Input) config.ChannelConfig {
	cfg := config.ChannelConfig{Inputs: make(map[string]config.Input, len(inputs))}
	for i, in := range inputs {
		cfg.Inputs[string(rune('a'+i))] = in
	}
	return cfg
}

func thumbnailsOn(cfg config.ChannelConfig) config.ChannelConfig {
	cfg.Thumbnails = true
	return cfg
}

func input(transport string, tracks ...config.Track) config.Input {
	return config.Input{Address: config.Address{Transport: transport}, Tracks: tracks}
}

func track(name, kind string, bandwidth int) config.Track {
	return config.Track{Name: name, Kind: kind, Bandwidth: bandwidth}
}

func resolutionOf(t config.Track, resolution string) config.Track {
	t.Resolution = resolution
	return t
}
