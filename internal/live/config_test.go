package live

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
)

// This file is the other untagged half of internal/live, alongside
// probe_test.go: it checks the committed hack/live/*.cue.tmpl scenario
// templates and the multicast interface-resolution helper, both without
// starting a process or opening a socket. TestEveryLiveTemplateRendersToA
// ValidConfiguration replaces every declared @TOKEN@, rejects any token a
// template declares that the test has no replacement for, rejects any token
// left unreplaced after substitution, and validates the rendered document
// through the real config.Load — the same two-directional discipline
// fixtureclaims_test.go and fuzztargets_test.go use for their own
// enumerations, applied here to scenario config rather than test source.
// resolveInterfaceName is tested directly because interfaceNameForIP's own
// net.Interfaces() call cannot be driven from a table.

type namedInterfaceAddress struct{ name, address string }

func resolveInterfaceName(ip string, addresses []namedInterfaceAddress) (string, error) {
	want := net.ParseIP(ip)
	if want == nil {
		return "", fmt.Errorf("LIVE_MULTICAST_LOCALADDR %q is not an IP address", ip)
	}
	for _, candidate := range addresses {
		parsed, _, err := net.ParseCIDR(candidate.address)
		if err == nil && parsed.Equal(want) {
			return candidate.name, nil
		}
	}
	return "", fmt.Errorf("LIVE_MULTICAST_LOCALADDR %q does not belong to a local interface", ip)
}

//nolint:unused // Called by the live-tagged harness; ordinary lint omits that file.
func interfaceNameForIP(ip string) (string, error) {
	interfaces, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	var addresses []namedInterfaceAddress
	for _, iface := range interfaces {
		assigned, err := iface.Addrs()
		if err != nil {
			return "", err
		}
		for _, address := range assigned {
			addresses = append(addresses, namedInterfaceAddress{iface.Name, address.String()})
		}
	}
	return resolveInterfaceName(ip, addresses)
}

var tokenPattern = regexp.MustCompile(`@[A-Z0-9_]+@`)

func RenderTemplate(body []byte, replacements map[string]string) ([]byte, error) {
	rendered := string(body)
	for token, value := range replacements {
		rendered = strings.ReplaceAll(rendered, "@"+token+"@", value)
	}
	if token := tokenPattern.FindString(rendered); token != "" {
		return nil, fmt.Errorf("unreplaced live template token %s", token)
	}
	return []byte(rendered), nil
}

func TestEveryLiveTemplateRendersToAValidConfiguration(t *testing.T) {
	templates, err := filepath.Glob(filepath.Join("..", "..", "hack", "live", "*.cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	if len(templates) == 0 {
		t.Fatal("no live templates found")
	}
	segdir := t.TempDir()
	values := map[string]string{"CONTROL_PORT": "18080", "PUBLIC_PORT": "18081", "INPUT_HI_PORT": "15000", "INPUT_MID_PORT": "15001", "INPUT_LO_PORT": "15002", "SEGDIR": strconv.Quote(segdir), "MULTICAST_GROUP": "239.192.0.77", "MULTICAST_INTERFACE": "en0", "SRT_PORT": "15003", "RTMP_PORT": "11935", "CMAF_INGEST_PORT": "18082", "INPUT_STANDBY_PORT": "15004"}
	for _, name := range templates {
		t.Run(filepath.Base(name), func(t *testing.T) {
			body, err := os.ReadFile(name)
			if err != nil {
				t.Fatal(err)
			}
			declared := tokenPattern.FindAllString(string(body), -1)
			for _, token := range declared {
				key := strings.Trim(token, "@")
				if _, ok := values[key]; !ok {
					t.Fatalf("template declares %s without a test replacement", token)
				}
			}
			rendered, err := RenderTemplate(body, values)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := config.Load(config.FromBytes(name, rendered))
			if err != nil {
				t.Fatalf("rendered template is invalid: %v\n%s", err, rendered)
			}
			assertScenarioTemplate(t, filepath.Base(name), cfg, segdir)
		})
	}
}

func assertScenarioTemplate(t *testing.T, name string, cfg *config.Config, segdir string) {
	t.Helper()
	ladder := cfg.Channels["ladder"]
	switch name {
	case "spill.cue.tmpl", "spill-overrun.cue.tmpl":
		if cfg.Node.SegDir != segdir || int64(cfg.Node.SegDirQuota) != 1<<30 {
			t.Fatalf("%s storage = {%q, %d}, want rendered segdir and 1 GiB", name, cfg.Node.SegDir, cfg.Node.SegDirQuota)
		}
		if ladder.Window.String() != "1m0s" {
			t.Fatalf("%s window = %s, want 60s", name, ladder.Window)
		}
		// spill-overrun's one deviation, asserted as the relation its scenario
		// leans on: a deadline shorter than a segment is one a channel finishing
		// the position it is writing must overrun. Drifted back to a segment or
		// more, the lane would seal, keep, and pass without reaching the path it
		// measures; stated on spill.cue.tmpl, the graceful lane would stop
		// measuring a drain that finishes.
		if short := cfg.Listeners.DrainTimeout.Duration() < ladder.SegmentDuration.Duration(); short != (name == "spill-overrun.cue.tmpl") {
			t.Fatalf("%s drainTimeout = %s against a %s grid; only spill-overrun.cue.tmpl may be shorter than a segment", name, cfg.Listeners.DrainTimeout, ladder.SegmentDuration)
		}
		// The segment duration is pinned, and not as a restatement of the
		// template. internal/store derives a partition as max(10s, 5·d), so d =
		// 2 s is what makes K = 5 — and K is the arithmetic the spill lanes land
		// their signals with: livePartitionPositions, the offset inside a
		// partition that says how much of it is left, and the margin
		// TestASIGKILLMidPartitionLeavesAGapInsideTheResumedWindow needs between
		// the last check and the kill (#120). Lengthen d here and K stops being
		// 5, the offset guard starts admitting signals with no margin, and a
		// lane that can no longer land mid-partition reports a flake rather than
		// a changed template.
		if ladder.SegmentDuration.Duration() != 2*time.Second {
			t.Fatalf("%s segmentDuration = %s, want 2s: the spill lanes' partition arithmetic (K = 5 at d = 2s) is derived from it", name, ladder.SegmentDuration)
		}
	case "ladder.cue.tmpl":
		// The one lane `make macos-check` runs hlsreport over, so it is the one
		// lane whose audio has to declare a language: EXT-X-MEDIA with no
		// LANGUAGE is a Must Fix (item 3, OUT-10), and the packager only ever
		// omitted it because nothing here declared one. The refusal is asserted
		// beside it because the first attempt at this was a hardcoded "und",
		// which mediastreamvalidator rejects as an unrecognized primary subtag —
		// a template that drifted to it would trade one finding for another.
		language, found := "", false
		for _, track := range ladder.Inputs["hi"].Tracks {
			if track.Kind == "audio" {
				language, found = track.Language, true
			}
		}
		if !found {
			t.Fatalf("ladder hi input = %#v, want an audio track beside the video", ladder.Inputs["hi"].Tracks)
		}
		if language == "" || language == "und" {
			t.Fatalf("ladder audio language = %q, want a declared subtag that is not the placeholder", language)
		}
	case "quota.cue.tmpl":
		if cfg.Node.SegDir != segdir || int64(cfg.Node.SegDirQuota) != 1<<20 {
			t.Fatalf("quota storage = {%q, %d}, want rendered segdir and 1 MiB", cfg.Node.SegDir, cfg.Node.SegDirQuota)
		}
		if ladder.Window.String() != "1m0s" || int64(cfg.Node.SegDirQuota)*8 >= int64(ladder.Inputs["hi"].Tracks[0].Bandwidth)*60 {
			t.Fatalf("quota must be deliberately below the 60-second video window: quota=%d window=%s", cfg.Node.SegDirQuota, ladder.Window)
		}
	case "reconfigure.cue.tmpl":
		if len(ladder.Inputs) != 3 {
			t.Fatalf("reconfigure inputs = %d, want three-rendition ladder", len(ladder.Inputs))
		}
		var tracks []string
		for _, input := range ladder.Inputs {
			for _, track := range input.Tracks {
				tracks = append(tracks, track.Name)
			}
		}
		slices.Sort(tracks)
		if !slices.Equal(tracks, []string{"a-main", "v1080", "v540", "v720"}) {
			t.Fatalf("reconfigure tracks = %v, want complete ladder", tracks)
		}
	case "adoption.cue.tmpl", "adoption-inband.cue.tmpl":
		adoption := cfg.Channels["adoption"]
		// The carriage each of the pair declares, asserted from the *decoded*
		// document rather than from the template text: what matters about the
		// out-of-band one is what the loader defaulted the unset field to, and
		// a control that quietly acquired a policy would be a second reading of
		// the treatment rather than a control.
		wantCarriage := config.CarriageOutOfBand
		if name == "adoption-inband.cue.tmpl" {
			wantCarriage = config.CarriageInband
		}
		if adoption.Carriage != wantCarriage {
			t.Fatalf("%s carriage = %q, want %q", name, adoption.Carriage, wantCarriage)
		}
		// The window is what the retirement reading is a count of, and it is
		// pinned short on purpose. It was 60 s between the first out-of-band run
		// and #172, because a Configuration that inherited its anchor handed over
		// one position after the *channel* started and the retired one had left
		// `Window.From` before its successor's Period appeared — the MPD went
		// from one Period to one Period and the boundary the lane exists to read
		// was never in a document. With the handover where the change is, the
		// short window is the stronger reading: two Periods co-resident for one
		// window and no longer.
		if adoption.Window.Duration() != 20*time.Second {
			t.Fatalf("adoption window = %s, want 20s: the lane reads the retirement as a"+
				" count of this window", adoption.Window)
		}
		// The grid is pinned because the lane's MUP reading is counted in grid
		// positions: the shortened cadence holds for adoptionRefreshes positions
		// either side of the takeover, so d is what turns "four refreshes" into
		// a span of seconds the lane can sample against.
		if adoption.SegmentDuration.Duration() != 2*time.Second {
			t.Fatalf("adoption segmentDuration = %s, want 2s: the lane reads the announced"+
				" update cadence as a count of refreshes at this d", adoption.SegmentDuration)
		}
		// One input and one video track, because the splice is one transport
		// stream: a ladder here would be several encoders and several IDR
		// phases, and the format change the lane injects arrives on one of them.
		if len(adoption.Inputs) != 1 {
			t.Fatalf("adoption declares %d inputs, want the one the splice arrives on",
				len(adoption.Inputs))
		}
		video, audio := 0, 0
		for _, track := range adoption.Inputs["spliced"].Tracks {
			switch track.Kind {
			case "video":
				video++
			case "audio":
				audio++
				if track.Language == "" || track.Language == "und" {
					t.Fatalf("adoption audio language = %q, want a declared subtag:"+
						" mediastreamvalidator reads this lane", track.Language)
				}
			}
		}
		if video != 1 || audio != 1 {
			t.Fatalf("adoption declares %d video and %d audio tracks, want one each",
				video, audio)
		}
	case "rtmp-adoption.cue.tmpl":
		// The eRTMP adoption lane, held to the *same* shape as the spliced pair
		// above, because the comparison between the doors is only a comparison
		// if the grid and the window the readings are counted in are the same.
		adoption := cfg.Channels["adoption"]
		if adoption.Carriage != config.CarriageOutOfBand {
			t.Fatalf("rtmp-adoption carriage = %q, want %q — the lane's whole subject is the"+
				" out-of-band announcement", adoption.Carriage, config.CarriageOutOfBand)
		}
		if adoption.Window.Duration() != 20*time.Second {
			t.Fatalf("rtmp-adoption window = %s, want the spliced lanes' 20s", adoption.Window)
		}
		if adoption.SegmentDuration.Duration() != 2*time.Second {
			t.Fatalf("rtmp-adoption segmentDuration = %s, want the spliced lanes' 2s",
				adoption.SegmentDuration)
		}
		// One input carrying video alone. The publisher announces out of band
		// and puts no parameter set in any access unit, and an audio track here
		// would be a second invented elementary stream in a lane whose subject
		// is the video parameter-set door.
		if len(adoption.Inputs) != 1 {
			t.Fatalf("rtmp-adoption declares %d inputs, want the one the publish arrives on",
				len(adoption.Inputs))
		}
		video, audio := 0, 0
		for _, track := range adoption.Inputs["hi"].Tracks {
			switch track.Kind {
			case "video":
				video++
			case "audio":
				audio++
			}
		}
		if video != 1 || audio != 0 {
			t.Fatalf("rtmp-adoption declares %d video and %d audio tracks, want video alone",
				video, audio)
		}
		// The door, and the credential as a reference rather than a literal
		// (OPS-5): the harness writes the value where this points before the
		// node starts.
		if cfg.Listeners.RTMP == nil {
			t.Fatal("rtmp-adoption declares no listeners.rtmp door; a publisher has nowhere to dial")
		}
		if ref := adoption.Inputs["hi"].Address.StreamKeyRef; ref == nil || ref.File == "" {
			t.Fatalf("rtmp-adoption streamKeyRef = %#v, want a file reference: a committed"+
				" document must not carry a credential (OPS-5)", ref)
		}
	case "redundancy.cue.tmpl":
		// Four things this template must keep, and every one of them is
		// invisible in the rendered file: it would still load, and every other
		// scenario would still pass, with any of them changed.
		//
		// The roles are the first, and they are what builds the arbiter at all:
		// a channel with no standby constructs none, so a template that drifted
		// to two actives would be refused at load — two inputs claiming one
		// track name — and a template that drifted to two standbys would be
		// refused as standing in for nothing. Either way the lane would fail on
		// the document rather than on the failover.
		main, backup := ladder.Inputs["main"], ladder.Inputs["backup"]
		if main.Role != config.InputActive || backup.Role != config.InputStandby {
			t.Fatalf("redundancy roles = %q and %q, want %q and %q",
				main.Role, backup.Role, config.InputActive, config.InputStandby)
		}
		// The second is the pairing: the standby declares the *whole* video
		// track set, which is what lets every video track switch at once and
		// leaves canBreakAnchor's "another track still agrees" arm with nothing
		// to refuse. A partial standby is a load-time refusal, and this is the
		// admitted shape.
		if fmt.Sprint(main.Tracks) != fmt.Sprint(backup.Tracks) {
			t.Fatalf("redundancy legs declare different tracks: %#v against %#v",
				main.Tracks, backup.Tracks)
		}
		// The third is switchBack, without which the lane measures twenty
		// switches and no returns — half its subject — and would sit on the
		// standby from the first cycle.
		if ladder.SwitchBack != config.SwitchBackPreferred {
			t.Fatalf("redundancy switchBack = %q, want %q: the lane counts returns",
				ladder.SwitchBack, config.SwitchBackPreferred)
		}
		// And the fourth is the pair of thresholds, asserted as the relation the
		// lane's wall clock depends on rather than as literals. Every cycle
		// costs one lossTimeout to detect the cut and one hysteresis to believe
		// the return, so twenty of them is twenty times their sum; at the
		// derived default (two segments) plus the default window that is over
		// three minutes of lane for a fact that is established in one. Both are
		// deliberately below their defaults and both must stay above the floor
		// the guide names — presence reports silence at d minus the poll
		// interval, so a threshold under that buys nothing.
		floor := ladder.SegmentDuration.Duration() / 2
		for _, threshold := range []struct {
			name  string
			value time.Duration
		}{
			{"lossTimeout", ladder.Filler.LossTimeout.Duration()},
			{"hysteresis", ladder.Filler.Hysteresis.Duration()},
		} {
			if threshold.value <= floor {
				t.Fatalf("redundancy %s = %s, want more than the %s floor presence reports silence at",
					threshold.name, threshold.value, floor)
			}
			if threshold.value >= 2*ladder.SegmentDuration.Duration() {
				t.Fatalf("redundancy %s = %s, want below the derived default so twenty cycles fit a lane",
					threshold.name, threshold.value)
			}
		}
	case "multicast.cue.tmpl":
		address := ladder.Inputs["multicast"].Address
		if address.Host != "239.192.0.77" || address.Interface != "en0" || address.Port != 15000 {
			t.Fatalf("multicast address = %#v, want rendered group, interface, and port", address)
		}
	case "srt-identity.cue.tmpl":
		// The measurement's whole design is that the two channels are identical
		// in every respect except the transport, so anything that differs
		// between their segments is the transport's doing and nothing else's.
		// A template that drifted — a different grid, a different track set, a
		// window on one and not the other — would still load, and the lane
		// would compare bytes that were never supposed to match.
		overSRT, overUDP := cfg.Channels["srt"], cfg.Channels["udp"]
		if len(overSRT.Inputs) != 1 || len(overUDP.Inputs) != 1 {
			t.Fatalf("srt-identity declares %d and %d inputs, want one each",
				len(overSRT.Inputs), len(overUDP.Inputs))
		}
		if overSRT.SegmentDuration != overUDP.SegmentDuration ||
			overSRT.ChunkDuration != overUDP.ChunkDuration ||
			overSRT.Window != overUDP.Window ||
			overSRT.StartPolicy != overUDP.StartPolicy {
			t.Fatalf("srt-identity's two channels do not share a grid: %#v against %#v",
				overSRT, overUDP)
		}
		if fmt.Sprint(overSRT.Inputs["hi"].Tracks) != fmt.Sprint(overUDP.Inputs["hi"].Tracks) {
			t.Fatalf("srt-identity's two channels declare different tracks: %#v against %#v",
				overSRT.Inputs["hi"].Tracks, overUDP.Inputs["hi"].Tracks)
		}
		srtSide, udpSide := overSRT.Inputs["hi"].Address, overUDP.Inputs["hi"].Address
		if srtSide.Transport != "srt" || srtSide.Mode != "listener" || srtSide.StreamID != "srt/hi" {
			t.Fatalf("srt-identity's srt channel = %#v, want a listener-mode input routed by srt/hi", srtSide)
		}
		if udpSide.Transport != "udp" || udpSide.Port != 15000 {
			t.Fatalf("srt-identity's udp channel = %#v, want the rendered @INPUT_HI_PORT@", udpSide)
		}
	case "srt-caller.cue.tmpl":
		// The turned-around direction, and the assertion is the absence: a
		// caller binds nothing, so a listeners.srt block here would be a door
		// this scenario never uses and a port nobody dials.
		if cfg.Listeners.SRT != nil {
			t.Fatalf("srt-caller declares a listeners.srt door; a caller-mode input binds nothing")
		}
		address := ladder.Inputs["hi"].Address
		if address.Transport != "srt" || address.Mode != "caller" {
			t.Fatalf("srt-caller address = %#v, want a caller-mode SRT input", address)
		}
		if address.Host != "127.0.0.1" || address.Port != 15003 {
			t.Fatalf("srt-caller peer = %s:%d, want the rendered @SRT_PORT@ on loopback",
				address.Host, address.Port)
		}
		// The same grid as the listener template, so the two lanes' segments
		// are comparable and neither direction has a timing argument of its own.
		if ladder.SegmentDuration.Duration() != 2*time.Second {
			t.Fatalf("srt-caller segmentDuration = %s, want the listener template's 2s", ladder.SegmentDuration)
		}
	case "srt.cue.tmpl":
		// The template loading at all is the assertion #156 owes: config.Load
		// refused a document naming transport "srt" until the reader
		// registered a constructor for it (checkTransports), so this case
		// existing and this test being green *is* "a document naming srt now
		// loads".
		if cfg.Listeners.SRT == nil {
			t.Fatalf("srt declares no listeners.srt door; a listener-mode input has nothing to arrive on")
		}
		if cfg.Listeners.SRT.Port != 15003 {
			t.Fatalf("srt door port = %d, want the rendered @SRT_PORT@", cfg.Listeners.SRT.Port)
		}
		address := ladder.Inputs["hi"].Address
		if address.Transport != "srt" || address.Mode != "listener" {
			t.Fatalf("srt address = %#v, want a listener-mode SRT input", address)
		}
		// The streamid is asserted as the route it has to resolve to and not
		// as a string: internal/ingest parses it into (channel, input) and
		// registers the route under that, so a streamid naming some other
		// channel would register a route no connection to this input could
		// reach — and the template would load and the lane would time out.
		if address.StreamID != "ladder/hi" {
			t.Fatalf("srt streamid = %q, want the route this input is reached at", address.StreamID)
		}
		// The allowlist reaches the decoded document, which is the half a
		// loader that accepted the field and dropped it would fail silently —
		// the same silent nothing the multicast refusal exists to prevent. The
		// lane then admits a peer dialling from exactly this address.
		if len(address.AllowSources) != 1 || address.AllowSources[0] != "127.0.0.1" {
			t.Fatalf("srt allowSources = %#v, want the loopback the feeder dials from", address.AllowSources)
		}
		// lossTimeout is the lane's subject and it is asserted as the relation
		// the measurement needs, never as a literal: the claim is that a
		// disconnect reaches FILLER at least one segment duration ahead of the
		// starvation path, so the two paths have to be distinguishable at all.
		// Five segments is the deviation the template's own comment argues
		// for; drifted back to the derived two, the margin would be two
		// segments with the poll interval a material share of it.
		if want := 5 * ladder.SegmentDuration.Duration(); ladder.Filler.LossTimeout.Duration() != want {
			t.Fatalf("srt lossTimeout = %s, want five of the %s grid: the disconnect-beats-starvation "+
				"margin is measured against it", ladder.Filler.LossTimeout, ladder.SegmentDuration)
		}
		if ladder.SegmentDuration.Duration() != 2*time.Second {
			t.Fatalf("srt segmentDuration = %s, want 2s", ladder.SegmentDuration)
		}
	case "srt-flap.cue.tmpl":
		// The attempt bound is this template's whole reason to exist, so it is
		// asserted as the arithmetic its lane depends on rather than as a
		// number somebody can change without reading: the flap connects once a
		// second for sixteen seconds, and a budget the flap cannot cross inside
		// that window is a lane that measures nothing. Eight is crossed at
		// about eight seconds, which leaves half the flap on the refusing side.
		door := cfg.Listeners.SRT
		if door == nil {
			t.Fatal("srt-flap declares no listeners.srt door; a listener-mode input has nothing to arrive on")
		}
		if door.Limits.AttemptsPerMinute <= 0 || door.Limits.AttemptsPerMinute > 16 {
			t.Fatalf("srt-flap attemptsPerMinute = %d, want a budget a sixteen-second flap at one "+
				"connect a second crosses well inside its own window",
				door.Limits.AttemptsPerMinute)
		}
		// And only that bound. A connection or byte bound here would refuse the
		// flap for a second reason, and "nothing was refused for any other
		// reason" is one of the lane's assertions.
		if door.Limits.Connections != 0 || door.Limits.BytesPerSecond != 0 {
			t.Fatalf("srt-flap declares bounds beside the attempt one: %#v", door.Limits)
		}
		if door.PassphraseRef != nil {
			t.Fatal("srt-flap declares a passphrase; the encrypted path is srt.cue.tmpl's subject " +
				"and a key would cost every one of this lane's hundreds of dials a handshake")
		}
		address := ladder.Inputs["hi"].Address
		if address.Transport != "srt" || address.Mode != "listener" || address.StreamID != "ladder/hi" {
			t.Fatalf("srt-flap address = %#v, want a listener-mode SRT input routed by ladder/hi", address)
		}
		// lossTimeout is five segments for srt.cue.tmpl's reason and the lane
		// needs the same relation: the claim is that each cut fills on the
		// report, so the starvation path has to be far enough away to be
		// distinguishable from it.
		if want := 5 * ladder.SegmentDuration.Duration(); ladder.Filler.LossTimeout.Duration() != want {
			t.Fatalf("srt-flap lossTimeout = %s, want five of the %s grid: the fill-on-the-report "+
				"claim is measured against it", ladder.Filler.LossTimeout, ladder.SegmentDuration)
		}
	case "srt-wedged.cue.tmpl", "srt-wedged-short.cue.tmpl":
		// The pair is a comparison, and what makes it one is that the two arms
		// sit on either side of gosrt's 5 s peer-idle timeout: above it the
		// channel's own timeout is unreachable, below it — by a whole fill tick
		// — it is reached as written. Both halves are asserted as that relation
		// and neither as a literal.
		if cfg.Listeners.SRT == nil {
			t.Fatalf("%s declares no listeners.srt door; a listener-mode input has nothing to arrive on", name)
		}
		address := ladder.Inputs["hi"].Address
		if address.Transport != "srt" || address.Mode != "listener" || address.StreamID != "ladder/hi" {
			t.Fatalf("%s address = %#v, want a listener-mode SRT input routed by ladder/hi", name, address)
		}
		// The library's own default and the channel's own cadence, written out
		// here for the reason the lane writes them out: the first is the node's
		// dependency and not this tree's constant, and the second is what makes
		// a starvation fill quantised where a reported one is not (the tick
		// runs twice per segment, internal/channel/fill.go). A move in either
		// should fail a named comparison rather than quietly re-derive both
		// arms' expectations.
		const peerIdleTimeout = 5 * time.Second
		tick := ladder.SegmentDuration.Duration() / 2
		timeout := ladder.Filler.LossTimeout.Duration()
		if name == "srt-wedged.cue.tmpl" {
			if want := 5 * ladder.SegmentDuration.Duration(); timeout != want {
				t.Fatalf("srt-wedged lossTimeout = %s, want five of the %s grid",
					ladder.Filler.LossTimeout, ladder.SegmentDuration)
			}
			if timeout <= peerIdleTimeout {
				t.Fatalf("srt-wedged lossTimeout = %s, which is not past gosrt's %s peer-idle "+
					"timeout: this arm exists to show a written-down timeout the transport "+
					"pre-empts", ladder.Filler.LossTimeout, peerIdleTimeout)
			}
		}
		if name == "srt-wedged-short.cue.tmpl" {
			// Above one segment so a healthy feed's jitter cannot fill the
			// channel, and a whole tick below the peer-idle timeout so the two
			// clocks are not in a photo finish. The schema's derived 2·d is the
			// top of that window, which is why this arm does not use it.
			if timeout <= ladder.SegmentDuration.Duration() || timeout > peerIdleTimeout-tick {
				t.Fatalf("srt-wedged-short lossTimeout = %s, want inside (%s, %s]: longer than one "+
					"segment of this grid and at least one %s fill tick below gosrt's %s peer-idle "+
					"timeout", ladder.Filler.LossTimeout, ladder.SegmentDuration,
					peerIdleTimeout-tick, tick, peerIdleTimeout)
			}
		}
	case "rtmp.cue.tmpl":
		// The template loading at all is the assertion #157 owes, the same way
		// #156's srt case is: config.Load refused a document naming transport
		// "ertmp" until the reader registered a constructor for it
		// (checkTransports), so this case existing and this test being green
		// *is* "a document naming ertmp now loads".
		if cfg.Listeners.RTMP == nil {
			t.Fatalf("rtmp declares no listeners.rtmp door; a publish has nothing to arrive on")
		}
		if cfg.Listeners.RTMP.Port != 11935 {
			t.Fatalf("rtmp door port = %d, want the rendered @RTMP_PORT@", cfg.Listeners.RTMP.Port)
		}
		address := ladder.Inputs["hi"].Address
		if address.Transport != "ertmp" {
			t.Fatalf("rtmp address = %#v, want an Enhanced RTMP input", address)
		}
		// The app is asserted as the routing key it has to be and not as a
		// string: the door splits a publish's URL path into an app and a
		// stream key and matches the app exactly, so an app naming something
		// else would register a route no publish to this input could reach —
		// and the template would load and the lane would time out.
		if address.App != "ladder" {
			t.Fatalf("rtmp app = %q, want the application this input is published to", address.App)
		}
		// The stream key is a #SecretRef and never a literal, which is the
		// half of OPS-5 a committed template can break on its own. A file
		// reference specifically, because the harness writes the value into
		// its own temporary directory: an env reference would be process-wide
		// and this suite runs four harnesses at once.
		if address.StreamKeyRef == nil {
			t.Fatal("rtmp declares no streamKeyRef; the door would admit any publish on the app")
		}
		if address.StreamKeyRef.File == "" {
			t.Fatalf("rtmp streamKeyRef = %#v, want a file reference the harness can write",
				*address.StreamKeyRef)
		}
		// Two seconds of grid, so the lane's -g 50 at 25 fps puts a key frame
		// on every segment boundary. Drifted, the publish would still work and
		// the segments would open on non-sync samples, which is a different
		// lane's failure (PKG-6) reported against this one.
		if ladder.SegmentDuration.Duration() != 2*time.Second {
			t.Fatalf("rtmp segmentDuration = %s, want 2s: the lane's GOP of 50 at 25 fps is derived "+
				"from it", ladder.SegmentDuration)
		}
	case "rtmp-ratelock.cue.tmpl":
		// The 29.97 lane's own document (#207), and the one field it may differ
		// from rtmp.cue.tmpl in is asserted as the arithmetic rather than as a
		// string. At the video timescale a 30000/1001 frame is 240000·1001/30000
		// = 8008 ticks; 2.002 s is 480480 ticks, which is exactly 60 of them,
		// and 2 s is 480000, which is 59.94 and is what timing.NewGrid refuses
		// (#189). Drifted back to 2 s the lane would lock its rate, build no
		// grid, open no Configuration and time out waiting for a manifest that
		// never carries a frameRate — which is the failure this template was
		// split off to end. The arithmetic is spelled out rather than taken from
		// internal/timing so that this file keeps importing only internal/config.
		const videoTimescale, rateNum, rateDen = 240000, 30000, 1001
		frame := int64(videoTimescale) * rateDen / rateNum
		ticks := ladder.SegmentDuration.Duration().Nanoseconds() * videoTimescale / int64(time.Second)
		if frame <= 0 || ticks%frame != 0 {
			t.Fatalf("rtmp-ratelock segmentDuration = %s (%d ticks), which is %d frames and a remainder "+
				"of %d at %d/%d fps; the lane's own rate cannot be packaged on it",
				ladder.SegmentDuration, ticks, ticks/frame, ticks%frame, rateNum, rateDen)
		}
		// The door itself, on rtmp.cue.tmpl's rules: a publish has to have
		// somewhere to arrive, the app is the routing key the door matches
		// exactly, and the stream key is a #SecretRef the harness writes rather
		// than a credential in a committed file (OPS-5).
		if cfg.Listeners.RTMP == nil {
			t.Fatal("rtmp-ratelock declares no listeners.rtmp door; a publish has nothing to arrive on")
		}
		address := ladder.Inputs["hi"].Address
		if address.Transport != "ertmp" || address.App != "ladder" {
			t.Fatalf("rtmp-ratelock address = %#v, want an Enhanced RTMP input on the ladder app", address)
		}
		if address.StreamKeyRef == nil || address.StreamKeyRef.File == "" {
			t.Fatalf("rtmp-ratelock streamKeyRef = %#v, want a file reference the harness can write",
				address.StreamKeyRef)
		}
		// The channel declares no frame rate, and that is load-bearing rather
		// than an omission: a declared rate is judged by config.Load's own
		// checkGrid, and this lane's whole subject is the rate the *stream*
		// locks.
		if _, declared := ladder.Rate(); declared {
			t.Fatal("rtmp-ratelock declares a frame rate; the lane's subject is the rate the stream locks")
		}
	case "rtp.cue.tmpl":
		address := ladder.Inputs["rtp"].Address
		if address.Transport != "rtp" || address.Host != "127.0.0.1" || address.Port != 15000 {
			t.Fatalf("RTP address = %#v, want rendered loopback RTP input", address)
		}
	case "filler-slow.cue.tmpl":
		// The one template here whose loss timeout is deliberately *not* the
		// derived default, and the assertion says so in the relation the
		// finding is about: five segments of wait against a deadline backstop
		// that gives a position two. A template that drifted back to the
		// default would make its scenario measure nothing and pass.
		if want := 5 * ladder.SegmentDuration.Duration(); ladder.Filler.LossTimeout.Duration() != want {
			t.Fatalf("filler-slow lossTimeout = %s, want five of the %s grid", ladder.Filler.LossTimeout, ladder.SegmentDuration)
		}
		if ladder.Filler.Hysteresis.Duration() != 5*time.Second {
			t.Fatalf("filler-slow hysteresis = %s, want the default; only lossTimeout may differ from filler.cue.tmpl", ladder.Filler.Hysteresis)
		}
	case "cmaf-ingest-anchored.cue.tmpl":
		// The two-node lane's template, and the three things it must keep are
		// the three the lane's whole claim rests on — every one of them
		// invisible in the rendered file, because the document loads and every
		// other scenario passes with any of them changed.
		//
		// The anchor is the first: without it the channel is numbered from an
		// IDR's arrival, the two nodes can differ by exactly one segment for
		// the life of the anchor (ADR-0002), and the lane would fail as a byte
		// difference rather than as the declaration it lost.
		if ladder.AnchorSource != config.AnchorCMAFIngestTfdt {
			t.Fatalf("anchored cmaf-ingest anchorSource = %q, want %q",
				ladder.AnchorSource, config.AnchorCMAFIngestTfdt)
		}

		// The declared format is the second, and it is what the loader ties to
		// the first: the grid is built from frameRate before the first fragment
		// arrives, so a channel on this anchor with a half-declared format is
		// refused outright. It is asserted through DeclaresFormat rather than
		// field by field, because the all-or-nothing rule is the loader's.
		if !ladder.DeclaresFormat() {
			t.Fatal("anchored cmaf-ingest does not declare its whole media format, which " +
				"anchorSource cmaf-ingest-tfdt requires")
		}

		// And the long lossTimeout is the third. A channel that declares its
		// format opens a Configuration on slate after exactly this long with
		// nothing arriving (GEN-5), and the default — two segments, four
		// seconds — is the same order as the gap between the node binding its
		// door and the poster's first fragment. A cold start inside that race
		// would have the lane compare two nodes' slate instead of one
		// encoder's media, intermittently.
		if got := ladder.Filler.LossTimeout.Duration(); got < 10*time.Second {
			t.Fatalf("anchored cmaf-ingest lossTimeout = %s, want at least 10s so a cold start "+
				"cannot win the race against the poster's first fragment", got)
		}
		fallthrough
	case "cmaf-ingest.cue.tmpl":
		// Three things this template must keep, and all three are invisible in
		// the rendered file: it would still load, and every other scenario
		// would still pass, with any of them changed.
		//
		// The track names are the first, and they are the muxer's rather than
		// an aesthetic choice: both of the lane's feeders name their objects
		// from a DASH $RepresentationID$ — hack/cmafposter reads one directory
		// per track and ffmpeg's dash muxer templates the same value — so
		// stream0 and stream1 are what make one path routable by both without
		// the receiver guessing. A track name is a storage-key component, so
		// renaming one here silently changes every segment URL the lane
		// fetches, and the lane would then fail on a missing position rather
		// than on the rename.
		tracks := ladder.Inputs["contribution"].Tracks
		if len(tracks) != 2 || tracks[0].Name != "stream0" || tracks[1].Name != "stream1" {
			t.Fatalf("cmaf-ingest tracks = %#v, want stream0 (video) and stream1 (audio)", tracks)
		}
		if tracks[0].Kind != "video" || tracks[1].Kind != "audio" {
			t.Fatalf("cmaf-ingest track kinds = %q and %q, want video and audio",
				tracks[0].Kind, tracks[1].Kind)
		}

		// The publishing point is the second, and the lane's feeders append a
		// track to exactly this string (cmafIngestLanePath in the harness).
		if got := ladder.Inputs["contribution"].Address.Path; got != "/live/ladder" {
			t.Fatalf("cmaf-ingest path = %q, want /live/ladder", got)
		}

		// And the door's readTimeout is the third, asserted as the *zero* it
		// has to be rather than as a number that happens to be large. A
		// long-running chunked POST is read over the length of the stream, so
		// any positive readTimeout closes a healthy encoder's connection
		// mid-stream — and the failure that produces is a channel that goes to
		// filler every readTimeout seconds, which reads as a flaky lane rather
		// than as a configuration this template got wrong.
		door := cfg.Listeners.CMAFIngest
		if door == nil {
			t.Fatal("cmaf-ingest.cue.tmpl declares no cmafIngest door")
		}
		if door.ReadTimeout.Duration() != 0 {
			t.Fatalf("cmaf-ingest readTimeout = %s, want 0s: a long-running POST is read over the "+
				"length of the stream", door.ReadTimeout)
		}
		if door.Auth.Mode != "none" {
			t.Fatalf("cmaf-ingest auth mode = %q, want none: the lane drives the door without a "+
				"credential, and mode (a) is what a plaintext contribution door is",
				door.Auth.Mode)
		}
	case "filler.cue.tmpl", "filler-deadline.cue.tmpl":
		// Video and audio on two separate inputs is the whole partial-loss
		// criterion, and it is invisible in the rendered file unless something
		// says so: both templates would still load, and every other filler
		// scenario would still pass, with a-main moved back beside v720 on one
		// leg. What would stop working is the one scenario that cuts audio
		// alone — and it would stop by cutting the picture with it, which is
		// the failure ladder.cue.tmpl's own cutLeg comment records.
		video, audio := ladder.Inputs["hi"].Tracks, ladder.Inputs["mid"].Tracks
		if len(video) != 1 || video[0].Name != "v720" || video[0].Kind != "video" {
			t.Fatalf("%s hi input = %#v, want v720 alone", name, video)
		}
		if len(audio) != 1 || audio[0].Name != "a-main" || audio[0].Kind != "audio" {
			t.Fatalf("%s mid input = %#v, want a-main alone", name, audio)
		}
		// lossTimeout is asserted as a relation and never as a number: the
		// scenarios wait 2·d because the acceptance criterion is written in d,
		// and a literal "4s" here would pin a constant the schema is free to
		// stop deriving.
		if want := 2 * ladder.SegmentDuration.Duration(); ladder.Filler.LossTimeout.Duration() != want {
			t.Fatalf("%s lossTimeout = %s, want twice the %s grid", name, ladder.Filler.LossTimeout, ladder.SegmentDuration)
		}
		deadline := ladder.Filler.MaxDuration.Duration()
		if name == "filler.cue.tmpl" && deadline != 0 {
			t.Fatalf("filler.cue.tmpl maxDuration = %s, want the never-declare-dead default", ladder.Filler.MaxDuration)
		}
		if name == "filler-deadline.cue.tmpl" && deadline != 30*time.Second {
			t.Fatalf("filler-deadline.cue.tmpl maxDuration = %s, want 30s", ladder.Filler.MaxDuration)
		}
	}
}

func TestRenderingRejectsAnUnknownToken(t *testing.T) {
	if _, err := RenderTemplate([]byte("port: @PORT@"), nil); err == nil {
		t.Fatal("RenderTemplate accepted an unreplaced token")
	}
}

func TestMulticastLocalIPResolvesToItsInterfaceName(t *testing.T) {
	addresses := []namedInterfaceAddress{{"lo0", "127.0.0.1/8"}, {"en7", "192.0.2.44/24"}}
	name, err := resolveInterfaceName("192.0.2.44", addresses)
	if err != nil || name != "en7" {
		t.Fatalf("resolve = %q, %v, want en7", name, err)
	}
	for _, ip := range []string{"en7", "192.0.2.99"} {
		if _, err := resolveInterfaceName(ip, addresses); err == nil {
			t.Fatalf("resolveInterfaceName(%q) unexpectedly passed", ip)
		}
	}
}

// TestTheTwoAdoptionTemplatesDifferOnlyInTheirCarriage is the assertion that
// makes the pair of adoption lanes a comparison rather than two measurements.
//
// One lane is the control and one is the treatment, and the whole reading — no
// new Configuration, no new init, no Period, no discontinuity — is the
// *difference* between them. A second variable would make that difference
// unattributable, and the way a second variable arrives is a maintainer editing
// one template and not the other. So the templates are diffed, line for line,
// and the one permitted difference is named.
//
// Line for line and not field by field: a field-by-field comparison of two
// decoded configurations passes over a field this test does not know to read,
// and the whole failure mode here is a field somebody added to one of them.
func TestTheTwoAdoptionTemplatesDifferOnlyInTheirCarriage(t *testing.T) {
	read := func(name string) []string {
		body, err := os.ReadFile(filepath.Join("..", "..", "hack", "live", name))
		if err != nil {
			t.Fatal(err)
		}
		var kept []string
		for _, line := range strings.Split(string(body), "\n") {
			// The comments are each template's own argument for itself and are
			// meant to differ; what has to match is the document.
			if trimmed := strings.TrimSpace(line); trimmed != "" && !strings.HasPrefix(trimmed, "//") {
				kept = append(kept, trimmed)
			}
		}
		return kept
	}

	base, inband := read("adoption.cue.tmpl"), read("adoption-inband.cue.tmpl")
	const carriage = `carriage:        "inband"`

	extra := 0
	for _, line := range inband {
		if line == carriage {
			extra++
		}
	}
	if extra != 1 {
		t.Fatalf("adoption-inband.cue.tmpl declares %d `%s` lines, want exactly one", extra, carriage)
	}

	withoutCarriage := make([]string, 0, len(inband))
	for _, line := range inband {
		if line != carriage {
			withoutCarriage = append(withoutCarriage, line)
		}
	}
	if !slices.Equal(base, withoutCarriage) {
		t.Fatalf("the two adoption templates differ in more than the carriage:\n%s\n---\n%s",
			strings.Join(base, "\n"), strings.Join(withoutCarriage, "\n"))
	}
}
