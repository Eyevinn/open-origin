package channel

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A node built without a health store hands Stages a nil Reporter, and the
// packager's contract for that is "nil reports nothing" (fragment.go). Wrapping
// the nil would turn every method the wrapper does not define into a call on a
// nil embedded interface — a panic where the contract promises silence.
func TestAnnouncingRefusalsWithoutAHealthStoreDoesNotPanic(t *testing.T) {
	t.Parallel()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	report := announceRefusals(nil, log, api.ChannelID("c1"), timing.NewScriptedClock(time.Time{}))
	if report == nil {
		return // no reporter is the documented way of reporting nothing
	}
	report.SegmentProduced(api.TrackID("v"), 1, time.Time{})
	report.SegmentRefused(api.TrackID("v"), 1, nil)
}

// TestTheOverlayKnobReachesTheGenerator is #13 at the seam it was lost on:
// filler.appearance.overlay validated, decoded into config.Filler, and was
// translated nowhere, so "overlay: false" left the clock on the slate.
//
// Both directions are asserted because only one of them can be got right by
// accident. The off case says the operator's word arrives; the on case says the
// representation kept internal/slate's zero-value convention — the value an
// operator who configured nothing gets has to remain the clock, which is what
// the schema defaults the field to.
func TestTheOverlayKnobReachesTheGenerator(t *testing.T) {
	t.Parallel()
	appearance := func(overlay bool) config.FillerAppearance {
		return config.FillerAppearance{Pattern: "bars", Color: "#000000", Overlay: overlay}
	}

	if got := slateAppearance(appearance(false), nil).Overlay; got != slate.OverlayNone {
		t.Errorf("overlay: false reached the generator as %q, want %q — an operator who turns "+
			"the clock off and still sees one cannot tell a broken knob from a stale slate",
			got, slate.OverlayNone)
	}
	if got := slateAppearance(appearance(true), nil).Overlay; got == slate.OverlayNone {
		t.Errorf("overlay: true reached the generator as %q, which is the one value that must "+
			"not be the default an operator gets", got)
	}
}

// TestAChannelKeepsOneGeneratorUntilItsAppearanceChanges is the table's whole
// contract, and the reason the origin can be handed what a channel fills with:
// asking twice is asking for one instance, so a live span and a regenerated one
// are the same picture rendered by the same object (Slates).
//
// The second half is the half a plain cache would get wrong. An operator who
// reconfigures the appearance has to get the picture they now ask for, on the
// live span and on the read of a past one alike.
func TestAChannelKeepsOneGeneratorUntilItsAppearanceChanges(t *testing.T) {
	t.Parallel()
	bars := config.ChannelConfig{}
	bars.Filler.Appearance = config.FillerAppearance{Pattern: "bars", Overlay: true}
	blue := bars
	blue.Filler.Appearance = config.FillerAppearance{Pattern: "color", Color: "#0000ff"}

	slates := NewSlates(nil)
	first := slates.For("c1", bars)

	if again := slates.For("c1", bars); again != first {
		t.Error("one channel's unchanged appearance built a second generator; the origin and " +
			"the fill would be two translations of one picture")
	}
	if reconfigured := slates.For("c1", blue); reconfigured == first {
		t.Error("a changed appearance kept the old generator; the channel would render what " +
			"the operator no longer asks for")
	}
}

// TestAChannelsGeneratorIsSizedFromItsDeclaredTracks (#667): the frame cache
// holds twice a channel's fill targets, and Slates.For is where the targets are
// counted: each declared track, and the I-frame track derived from each video
// one, 2V+A. A ladder that grows or shrinks gets a generator sized for it.
func TestAChannelsGeneratorIsSizedFromItsDeclaredTracks(t *testing.T) {
	t.Parallel()
	ladder := func(videos, audios int) config.ChannelConfig {
		var tracks []config.Track
		for i := range videos {
			tracks = append(tracks, config.Track{Name: fmt.Sprintf("v%d", i), Kind: "video"})
		}
		for i := range audios {
			tracks = append(tracks, config.Track{Name: fmt.Sprintf("a%d", i), Kind: "audio"})
		}
		return config.ChannelConfig{Inputs: map[string]config.Input{"main": {Tracks: tracks}}}
	}

	slates := NewSlates(nil)
	first := slates.For("c1", ladder(12, 8))
	if got, want := slates.built["c1"].targets, 2*12+8; got != want {
		t.Fatalf("a 12-rung ladder with 8 audio tracks sized its generator for %d targets, want %d", got, want)
	}
	if again := slates.For("c1", ladder(12, 8)); again != first {
		t.Error("an unchanged ladder built a second generator")
	}
	grown := slates.For("c1", ladder(40, 8))
	if grown == first {
		t.Error("a ladder that grew kept the generator sized for the old one")
	}
	if got, want := slates.built["c1"].targets, 2*40+8; got != want {
		t.Errorf("a 40-rung ladder sized its generator for %d targets, want %d", got, want)
	}
}

// TestTheFillerBlocksGOPPolicyIsCarriedIntoTheSink is the one hand-off in GEN-8's
// path that nothing else can see.
//
// The rest of the path fails loudly: a packager given a policy it does not know
// refuses to be built, and a sink whose policy is wrong publishes segments of the
// wrong length, which is what fill_test.go reads out of the store. This step
// fails silently — an unread field leaves fillerPolicy's zero value, which is
// "short" while the schema's default is "pad", so a channel configured for
// `splice`, or one that asked for nothing, would go on air with `short`.
func TestTheFillerBlocksGOPPolicyIsCarriedIntoTheSink(t *testing.T) {
	t.Parallel()
	for _, policy := range []string{"short", "pad", "splice"} {
		if got := fillerThresholds(config.Filler{GOPPolicy: policy}).GOPPolicy; got != policy {
			t.Errorf("a channel document asking for %q reaches the sink as %q", policy, got)
		}
	}
}

// TestTheSchemaAndThePackagerSpellGOPPolicyTheSameWay is the other half of
// #258, on the join above: generation.go converts the document's string to a
// packager.Policy with a bare cast, so the schema's `gopPolicy` enum and the
// packager's three constants are two independently-declared spellings of one
// vocabulary with nothing between them.
//
// This package is where that has to be asserted, because it is the only one
// that can see both — the same argument ingestAddress and kindOf are written
// under. The document is loaded rather than hand-built for the reason
// inputaddress_test.go loads its three: the claim is about what an operator can
// actually write, and a hand-built config.Filler would assert the cast against
// itself.
//
// A rename on either side is silent today in the direction that matters least
// and loud in the other: a schema value the packager does not know is refused
// when the packager is built (validPolicy), but a packager constant the schema
// no longer accepts makes a correct document unloadable, and neither failure
// names the drift. Both directions are read out here.
func TestTheSchemaAndThePackagerSpellGOPPolicyTheSameWay(t *testing.T) {
	t.Parallel()
	const document = `
listeners: cmafIngest: {host: "127.0.0.1", port: 9000}
channels: news: {
	filler: gopPolicy: %q
	inputs: contribution: {
		address: {transport: "cmaf-ingest", path: "/live/news"}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
	}
}
`
	for _, policy := range []packager.Policy{packager.PolicyShort, packager.PolicyPad, packager.PolicySplice} {
		cfg, err := config.Load(config.FromBytes("config.cue", []byte(fmt.Sprintf(document, string(policy)))))
		if err != nil {
			t.Errorf("the schema refuses gopPolicy: %q, which is one of the three names the "+
				"packager acts on: %v", policy, err)
			continue
		}
		if got := packager.Policy(cfg.Channels["news"].Filler.GOPPolicy); got != policy {
			t.Errorf("a channel declaring gopPolicy: %q reaches the packager as %q", policy, got)
		}
	}
	if _, err := config.Load(config.FromBytes("config.cue", []byte(fmt.Sprintf(document, "hold")))); err == nil {
		t.Error("the schema accepts gopPolicy: \"hold\"; a fourth name the packager does not know " +
			"is a channel that refuses to start, and the enumeration the loader exists to apply " +
			"has stopped being the packager's")
	}
}

// TestARecurringRefusalIsAnnouncedAgainWithItsCount is #79's second finding.
//
// One line per track for the life of the process was the right granularity for
// the fault it was written against — a corrupt input refusing every segment,
// where a line per segment is a log nobody reads — and the wrong one for a
// fault that recurs: thirty refusals across four ordinary recoveries produced
// two lines, and an operator sent to the log by runbook A7 found no sense of
// scale there. The two-hour soak's true count is unrecoverable for the same
// reason. So a track's refusals are announced again once a minute has passed
// since its last line, and every line after the first says how many the
// silence between covered.
func TestARecurringRefusalIsAnnouncedAgainWithItsCount(t *testing.T) {
	t.Parallel()
	var lines bytes.Buffer
	log := slog.New(slog.NewTextHandler(&lines, nil))
	clock := timing.NewScriptedClock(time.Date(2026, time.September, 7, 12, 0, 0, 0, time.UTC))
	report := announceRefusals(discardingReporter{}, log, api.ChannelID("c1"), clock)
	track := api.TrackID("v720")

	for seg := int64(1); seg <= 5; seg++ {
		report.SegmentRefused(track, seg, errors.New("differs"))
	}
	if got := strings.Count(lines.String(), "refused"); got != 1 {
		t.Fatalf("five refusals in one instant produced %d lines, want the first alone:\n%s", got, lines.String())
	}

	clock.Advance(30 * time.Second)
	for seg := int64(6); seg <= 8; seg++ {
		report.SegmentRefused(track, seg, errors.New("differs"))
	}
	if got := strings.Count(lines.String(), "refused"); got != 1 {
		t.Fatalf("refusals inside the minute produced %d lines, want them folded into the next:\n%s",
			got, lines.String())
	}

	clock.Advance(31 * time.Second)
	report.SegmentRefused(track, 9, errors.New("differs"))
	if got := strings.Count(lines.String(), "refused"); got != 2 {
		t.Fatalf("a refusal a minute after the last line produced %d lines, want a second:\n%s",
			got, lines.String())
	}
	second := lines.String()[strings.LastIndex(strings.TrimRight(lines.String(), "\n"), "\n")+1:]
	for _, want := range []string{"sinceLast=8", "total=9", "segment=9"} {
		if !strings.Contains(second, want) {
			t.Errorf("the second line does not carry %q:\n%s", want, second)
		}
	}

	// Another track is its own account.
	report.SegmentRefused(api.TrackID("a-main"), 9, errors.New("differs"))
	if got := strings.Count(lines.String(), "refused"); got != 3 {
		t.Errorf("a first refusal on another track produced %d lines in all, want 3", got)
	}
}

// discardingReporter is a Reporter that keeps nothing, for wrapping tests that
// need a non-nil one to wrap.
type discardingReporter struct{ monitor.Reporter }

func (discardingReporter) SegmentRefused(api.TrackID, int64, error) {}

// TestOnlyTheChannelDeclaringThumbnailsDeclaresAnImageTrack is F9 at the
// composition root (#1004): the node hands Stages one tile decoder, and only
// a channel whose document says thumbnails: true is given it. Two declaring
// channels, identical but for that field, are run through the Stages a node
// builds, and the Configuration each opens is read back: the first declares
// v720-thumbs, the second no image track at all, so no channel takes a decode
// load it did not ask for.
func TestOnlyTheChannelDeclaringThumbnailsDeclaresAnImageTrack(t *testing.T) {
	t.Parallel()
	channel := func(port int, thumbnails bool) string {
		return fmt.Sprintf(`{
	frameRate:       "25"
	segmentDuration: "2s"
	thumbnails:      %t
	inputs: main: {
		address: {transport: "udp", host: "127.0.0.1", port: %d}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 2_500_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", bandwidth: 96_000, channels: 2},
		]
	}
}`, thumbnails, port)
	}
	cfg, err := config.Load(config.FromBytes("config.cue", fmt.Appendf(nil, "channels: {\n\"thumbs\": %s\n\"plain\": %s\n}\n",
		channel(5000, true), channel(5002, false))))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}

	events := newEvents(t)
	stages := Stages(Options{Store: store.NewMemory(store.Options{}), Timeline: events, Thumbnails: &greyDecoder{}})
	for _, tc := range []struct {
		id   api.ChannelID
		want string
	}{
		{"thumbs", "[v720-thumbs]"},
		{"plain", "[]"},
	} {
		t.Run(string(tc.id), func(t *testing.T) {
			clock := timing.NewScriptedClock(sinkEpoch)
			_, sink := stages(hub.StageOptions{ID: tc.id, Config: cfg.Channels[tc.id], Clock: clock})
			run := &starvedRun{
				clock:   clock,
				in:      make(chan api.MediaUnit),
				said:    make(chan api.SourceEvent),
				drained: make(chan error, 1),
				t:       t,
			}
			go func() { run.drained <- sink(t.Context(), run.in, run.said) }()
			// A declaring channel fed nothing cold-starts once its loss timeout
			// has passed (coldStartGrace), and opens its Configuration then.
			run.starve(cfg.Channels[tc.id].Filler.LossTimeout.Duration() + sinkSegment)
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}

			rows, err := events.QueryChannel(tc.id, time.Time{}, time.Time{})
			if err != nil {
				t.Fatalf("QueryChannel: %v", err)
			}
			opened := 0
			for _, row := range rows {
				configuration, ok := row.(api.ConfigurationOpened)
				if !ok {
					continue
				}
				opened++
				var images []api.TrackID
				for _, ref := range configuration.Inits {
					if _, kind := iframe.ParentOf(ref.Track); kind == iframe.KindThumbnail {
						images = append(images, ref.Track)
					}
				}
				if got := fmt.Sprint(images); got != tc.want {
					t.Errorf("channel %s (thumbnails: %t) opened with image tracks %s, want %s",
						tc.id, cfg.Channels[tc.id].Thumbnails, got, tc.want)
				}
			}
			if opened == 0 {
				t.Fatalf("channel %s opened no Configuration, so this asserts nothing", tc.id)
			}
		})
	}
}

// TestAnHLSPullPlaylistIsBoundToTheWindowOverDPlusThree is ING-15's playlist
// bound (#1336, the coverage audit's gap 9): window/d plus the three of the
// live-edge rule, on the loader's 1 s floor while d is unread, and none for an
// input that pulls nothing.
func TestAnHLSPullPlaylistIsBoundToTheWindowOverDPlusThree(t *testing.T) {
	pull := config.Input{Address: config.Address{Transport: "hls-pull"}}
	for _, each := range []struct {
		input  config.Input
		d      time.Duration
		wanted int
	}{
		{pull, 2 * time.Second, 33},
		{pull, 0, 63},
		{config.Input{Address: config.Address{Transport: "srt"}}, 2 * time.Second, 0},
	} {
		cfg := config.ChannelConfig{Window: config.Duration(time.Minute), SegmentDuration: config.Duration(each.d)}
		if got := playlistEntries(each.input, cfg); got != each.wanted {
			t.Errorf("a %s input, a 60s window over d = %v: bound %d segments, want %d",
				each.input.Address.Transport, each.d, got, each.wanted)
		}
	}
}
