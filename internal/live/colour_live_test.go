//go:build live

package live

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
)

// The colour lane (#366): a colour-described feed through a node, and the
// colour read back off what the node serves.
//
// Until it, colour signalling — VUI → colr, mdcv, clli → HLS VIDEO-RANGE → DASH
// CICP — was held by unit tests alone, and the one HDR step anywhere near a
// player was the opt-in macOS one, which remuxes ffmpeg's own init with -c copy
// and so never meets a byte this packager wrote (macos_live_test.go,
// runHDRConformance). This lane reads **the served bytes, fetched over HTTP from
// the node's origin**: the init every document points at, the multivariant
// playlist and the MPD. The claim is one sentence — what the encoder described
// is what the node serves — and a node that got any of it wrong fails here.
//
// # Two captures, because one of them cannot fail the way that matters
//
// capture-hevc-hdr10.ts carries the whole HDR shape: PQ, the mastering display
// and the content light level in SEI, 10 bits. But it is 9/16/9, primaries equal
// to matrix, so a node writing its matrix where its primaries belong — in the
// VUI reader (probe C3) or in the CICP writer (C4) — serves this capture
// correctly by accident, and it is limited range, so a lost range flag (C2) is
// invisible too. capture-hevc-full-range.ts is 1/13/6 at full range, three
// different code points, and it is the channel on which each of those three
// mutations turns this lane red (hack/live/colour.cue.tmpl; measured through the
// live gate for #366, one throwaway commit per probe).
//
// # Senders
//
// Every sender that can send a transport stream file runs the lane, on the
// sender axis's rule (senders_test.go, replaySenders): ffmpeg, GStreamer,
// tsduck and hack/tsfeed. None of them decodes, so a 10-bit HEVC stream is no
// harder for one than another: ffmpeg copies with -re, GStreamer's tsparse and
// tsduck's regulate pace by the file's PCR, and tsfeed paces at its fixed mux
// rate. ffmpeg-bframes is the one sender named impossible, and the reason is in
// senderCannot: it differs from ffmpeg by its encode, and a replay has none.
//
// # Doors
//
// Three arms, one per way the node takes in a coded picture. UDP is the
// transport stream arm, and it stands for SRT and RTP as well: what this lane
// measures starts after the demux, and a transport stream reaches the demux the
// same way on every transport that carries one (srt_live_test.go's byte-identity
// lane is the evidence for SRT). eRTMP and CMAF-Ingest share no code with the
// demux (AD-2), so each is an arm of its own, fed the HDR capture (#381). Over
// both of them the parameter sets arrive out of band, in the FLV sequence
// header's hvcC or the CMAF header's, and ffmpeg's -c copy sends the mastering
// display and the content light level only as SEI inside the IRAP access units.
// Its CMAF header carries colr and no mdcv or clli, and its FLV colorInfo
// metadata carries the colour triplet and no HDR half (measured on ffmpeg
// 9.0.1). So these two arms go red on a door that does not lift that SEI into
// the epoch, and the UDP arm cannot.
//
// On those doors ffmpeg is the only sender (#273's accepted limits), and
// senderCannot names every other one with its reason.
//
// # What every sender replays
//
// Not the capture itself, looped, and each of the three ways of looping it was
// measured to be wrong for this lane:
//
//   - ffmpeg's -stream_loop with -c copy, over a capture with B-frames — both of
//     these have them — drops the first two packets of every lap after the
//     first, and the first of them is the lap's IDR (measured 2026-09-27 with
//     ffprobe on the looped output: 594 packets of 600 over four laps of the
//     HDR capture, no keyframe at 151, 301 or 451). capture.ts, which has no
//     B-frames, loops cleanly, which is why srt-identity's -stream_loop is fine;
//   - tsfeed --loop and tsduck's --infinite rewind the timestamps at every lap,
//     which is an encoder restart every four to six seconds;
//   - tsfeed paces at a fixed 1.5 Mbit/s whatever the file was muxed at, and the
//     captures were muxed at 1.2 Mbit/s and 500 kbit/s.
//
// So each capture is concatenated with itself, with ffmpeg's concat demuxer and
// -c copy, into one ninety-second transport stream at exactly tsfeed's mux rate.
// The concat demuxer opens each lap afresh rather than seeking, and on both
// captures the result has one IDR every fifty frames and a DTS step of exactly
// one frame everywhere, seams included. The coded bytes are the capture's: -c
// copy re-muxes and re-encodes nothing.
//
// # The switch (#557)
//
// An encoder that stops being HDR sends a new SPS and stops sending SEI 137 and
// 144, and nothing else says the HDR records are withdrawn. So on the doors
// that can carry it, the HDR channel is fed the HDR capture for
// colourSwitchAfter seconds and the full-range one after it, joined by the same
// concat demuxer (both are 25 fps HEVC, and the DTS steps one frame across the
// join, measured with ffprobe). The SDR Configuration that opens at the join
// must serve the full-range capture's colour and no mdcv or clli; before the
// fix its init kept the HDR10 ones beside an SDR colr.
//
// Over UDP the new SPS arrives in band, and over eRTMP ffmpeg's FLV muxer
// sends it in band too: it writes the sequence header at connect and never
// again (developer-guide §6). CMAF-Ingest has no arm, because ffmpeg's dash
// muxer posts one CMAF header for the life of the publish, so the door is never
// told of the switch; internal/ingest's TestACMAFHeaderThatLeavesHDRWithdrawsTheHDRRecords
// drives that door with the second header ffmpeg does not send.

// colourReplaySeconds is how long each replayed file lasts. A cell is on air
// for about fifteen seconds, and the margin is so that no feeder reaches the end
// of its file inside a cell, which would be an input loss nothing here declares.
const colourReplaySeconds = 90

// colourReplayMuxRate is hack/tsfeed/tsfeed.py's MUXRATE_BPS: tsfeed sends at
// this rate whatever the file says, so the file is muxed at exactly it.
const colourReplayMuxRate = 1_500_000

// colourSwitchAfter is how many seconds of the HDR capture the switching
// replay carries before the full-range one: past the time a cell takes to read
// the HDR Configuration, so that read is of the epoch before the switch.
const colourSwitchAfter = 36

// colourSwitch is the files key of the switching replay.
const colourSwitch = "hdr10-then-sdr"

// colourChannel is one of hack/live/colour.cue.tmpl's channels: the capture it
// is fed, and what the node must serve for it.
type colourChannel struct {
	name, track string

	// capture is the committed file under internal/demux/testdata, and seconds
	// is its length.
	capture string
	seconds int

	// relay is the PTS tap's listening port for the input this channel binds:
	// the sender feeds it and the tap forwards to the node.
	relay func(Ports) int

	// codecs and videoRange are the multivariant playlist's words for it.
	codecs, videoRange string

	// The colr box the init carries, which the DASH CICP triplet restates.
	primaries, transfer, matrix uint16
	fullRange                   bool

	// hdr is whether the init must carry mdcv and clli, with x265's
	// master-display and max-cll values verbatim.
	hdr bool
}

var colourChannels = []colourChannel{
	{
		name: "hdr10", track: "v720", capture: "capture-hevc-hdr10.ts", seconds: 6,
		relay:  func(p Ports) int { return p.RelayHi },
		codecs: "hvc1.2.4.L93.90", videoRange: "PQ",
		primaries: 9, transfer: 16, matrix: 9, hdr: true,
	},
	{
		name: "fullrange", track: "v360", capture: "capture-hevc-full-range.ts", seconds: 4,
		relay:  func(p Ports) int { return p.RelayMid },
		codecs: "hvc1.1.6.L63.90", videoRange: "SDR",
		primaries: 1, transfer: 13, matrix: 6, fullRange: true,
	},
}

// colourDoor is one arm of the lane: the door the captures come in by, the
// scenario that binds it, and the channels it carries.
type colourDoor struct {
	// transport is the door as the sender axis's cells spell it.
	transport string
	template  string
	channels  []colourChannel

	// switches is whether the HDR channel is fed the switching replay (the
	// file comment's "The switch").
	switches bool
}

// colourDoors is every arm. The two doors other than UDP carry the HDR capture
// alone, because what they can lose is the HDR half; the colour triplet comes
// off the SPS's VUI whichever door delivered the SPS. Each channel's track is
// the name its template declares, and over CMAF-Ingest that is the one ffmpeg's
// dash muxer posts under.
func colourDoors() []colourDoor {
	hdr10 := func(track string) []colourChannel {
		channel := colourChannels[0]
		channel.track = track
		return []colourChannel{channel}
	}
	return []colourDoor{
		{transport: "udp", template: "colour", channels: colourChannels, switches: true},
		{transport: "ertmp", template: "rtmp-colour", channels: hdr10("v720"), switches: true},
		{transport: "cmaf-ingest", template: "cmaf-ingest-colour", channels: hdr10("stream0")},
	}
}

// switchedColour is what the HDR channel must serve after the switch: the
// full-range capture's colour, and no HDR records, on the HDR channel's name
// and track.
func switchedColour(hdr colourChannel) colourChannel {
	sdr := colourChannels[1]
	sdr.name, sdr.track, sdr.relay = hdr.name, hdr.track, hdr.relay
	sdr.capture = sdr.capture + ", after " + hdr.capture
	return sdr
}

// TestTheColourAnEncoderDescribedIsWhatTheNodeServes is #366's live half, and
// #381's: every door, once per sender that can replay a capture through it.
func TestTheColourAnEncoderDescribedIsWhatTheNodeServes(t *testing.T) {
	t.Parallel()
	senders, err := replaySenders(os.Getenv(sendersVar))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{}
	for _, channel := range colourChannels {
		files[channel.name] = colourReplayFile(t, dir, channel)
	}
	files[colourSwitch] = colourSwitchFile(t, dir, colourChannels[0], colourChannels[1])

	for _, door := range colourDoors() {
		t.Run(door.transport, func(t *testing.T) {
			cell := cellShape{transport: door.transport, framing: "ts", replaysCapture: true, hevc: true}
			for _, sender := range senders {
				t.Run(sender, func(t *testing.T) {
					assertColourOverDoor(t, door, cell, sender, files)
				})
			}
		})
	}
}

// assertColourOverDoor is one cell: a node binding door, sender replaying each
// of the door's captures into it, and the served colour read back.
func assertColourOverDoor(t *testing.T, door colourDoor, cell cellShape, sender string, files map[string]string) {
	if reason := senderCannot(sender, cell); reason != "" {
		t.Skipf("impossible cell: %s", reason)
	}
	version, missing := replaySenderStatus(sender)
	if missing != "" {
		t.Skipf("%s is not available here: %s", sender, missing)
	}
	t.Logf("sender: %s", version)

	// The feeders start after the node, because there are two of them over
	// UDP and the harness's enforced order starts one: coldStart is its name
	// for "the scenario starts its own feed", which the matrix uses for the
	// same reason. The other two doors bind, so their feeder is second anyway.
	h := newHarnessWith(t, door.template, feedChoice{coldStart: true})
	h.sender = sender + " " + version
	h.expectsWarning("slate: no filler for this track",
		"capture-hevc-hdr10.ts is Main 10 behind x265's weighted-prediction PPS, which hi265 "+
			"cannot code a P-skip against (#111); nothing in this lane is about filler")
	if door.transport != "udp" {
		h.expectsWarning("the input went away", "the cell ends with the encoder still publishing")
		h.waitForDoor(door.transport)
	}

	for _, channel := range door.channels {
		file := files[channel.name]
		if door.switches && channel.hdr {
			file = files[colourSwitch]
		}
		feed, marker := launchReplay(t, h, sender, door.transport, channel, file)
		// Owned before it is waited on, so a feeder that never says it is
		// sending is still stopped with the harness.
		if h.feed == nil {
			h.feed = feed
		} else {
			h.retired = append(h.retired, feed)
			t.Cleanup(func() { stopProcess(feed) })
		}
		h.WaitFor(30*time.Second, fmt.Sprintf("%s replaying %s over %s", sender, channel.capture, door.transport),
			func() (bool, string, error) {
				log := processText(feed)
				return strings.Contains(log, marker), log, nil
			})
	}
	for _, channel := range door.channels {
		waitForLiveChannel(t, h, channel.name, channel.track)
	}

	evidence := map[string]any{}
	for _, channel := range door.channels {
		evidence[channel.name] = assertServedColour(t, h, channel)
	}
	// The switch, read the same way once the node serves it.
	switched := 0
	for _, channel := range door.channels {
		if !door.switches || !channel.hdr {
			continue
		}
		sdr := switchedColour(channel)
		awaitTheSwitch(t, h, sdr)
		evidence[channel.name+" after the switch"] = assertServedColour(t, h, sdr)
		switched++
	}
	if door.switches && switched == 0 {
		t.Fatalf("the %s arm switches and carries no HDR channel to switch", door.transport)
	}
	// One Configuration per channel, and it is the one served above: a door
	// that opened a first epoch without the HDR records and a second with
	// them would pass every check on the live edge's init and cost each
	// player a discontinuity at the join. A switched channel opens exactly one
	// more, at the join.
	opened := recordsOfType(timelineRecords(t, h), "configuration.opened")
	for _, channel := range door.channels {
		count := 0
		for _, record := range opened {
			if record.Channel == channel.name {
				count++
			}
		}
		want := 1
		if door.switches && channel.hdr {
			want = 2
		}
		if count != want {
			t.Errorf("%s over %s opened %d Configurations, want %d", channel.name, door.transport, count, want)
		}
	}
	report := h.persistReport("colour-"+door.transport, evidence)
	if !t.Failed() {
		t.Logf("%s over %s: every channel served the colour its capture describes; evidence in %s",
			sender, door.transport, report)
	}
	h.Close()
}

// waitForDoor waits for the node's own line naming the address a binding door
// took, which is when there is something to publish to.
func (h *Harness) waitForDoor(transport string) {
	h.t.Helper()
	marker := fmt.Sprintf("rtmp=127.0.0.1:%d", h.ports.RTMP)
	if transport == "cmaf-ingest" {
		marker = fmt.Sprintf("cmafIngest=127.0.0.1:%d", h.ports.CMAFIngest)
	}
	h.WaitFor(15*time.Second, "the node's "+transport+" door to name the address it bound",
		func() (bool, string, error) {
			log := processText(h.node)
			return strings.Contains(log, marker), log, nil
		})
}

// colourReplayFile writes one channel's replay: the capture concatenated with
// itself for colourReplaySeconds, -c copy, at tsfeed's mux rate. See the file
// comment for why it is not the capture looped.
func colourReplayFile(t *testing.T, dir string, channel colourChannel) string {
	t.Helper()
	var laps []string
	for lap := 0; lap*channel.seconds < colourReplaySeconds; lap++ {
		laps = append(laps, channel.capture)
	}
	return concatReplay(t, dir, channel.name, laps)
}

// colourSwitchFile is the switching replay: hdr's capture for
// colourSwitchAfter seconds, then sdr's to colourReplaySeconds, one concat.
func colourSwitchFile(t *testing.T, dir string, hdr, sdr colourChannel) string {
	t.Helper()
	var laps []string
	for lap := 0; lap*hdr.seconds < colourSwitchAfter; lap++ {
		laps = append(laps, hdr.capture)
	}
	for lap := 0; colourSwitchAfter+lap*sdr.seconds < colourReplaySeconds; lap++ {
		laps = append(laps, sdr.capture)
	}
	return concatReplay(t, dir, colourSwitch, laps)
}

// concatReplay joins the committed captures laps names, in order, with the
// concat demuxer and -c copy, at tsfeed's mux rate.
func concatReplay(t *testing.T, dir, name string, laps []string) string {
	t.Helper()
	var list strings.Builder
	for _, lap := range laps {
		capture, err := filepath.Abs(filepath.Join("..", "demux", "testdata", lap))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(capture); err != nil {
			t.Fatalf("the capture is not where it should be: %v", err)
		}
		fmt.Fprintf(&list, "file '%s'\n", capture)
	}
	listPath := filepath.Join(dir, name+".concat")
	if err := os.WriteFile(listPath, []byte(list.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, name+".ts")
	command := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-f", "concat", "-safe", "0", "-i", listPath, "-map", "0", "-c", "copy",
		"-f", "mpegts", "-muxrate", fmt.Sprint(colourReplayMuxRate), "-pcr_period", "20",
		"-pat_period", "0.1", "-mpegts_flags", "+resend_headers", out)
	if log, err := command.CombinedOutput(); err != nil {
		t.Fatalf("concatenating %s: %v\n%s", name, err, log)
	}
	return out
}

// awaitTheSwitch waits for the node to serve the switched Configuration at
// the live edge of both protocols: the MPD's last Period on the new codec
// string, and the HLS media playlist's last EXT-X-MAP on that Period's init.
// The full-range capture is Main and 360p where the HDR one is Main 10 and
// 720p, so CODECS changes at the join; and the media playlist lists the new
// init only with the new Configuration's first segment, which can trail the
// MPD (measured: a read between the two fetched Configuration 1's init). The
// wait is on the codec and the init's address, never on the colour, for
// assertServedColour's reason: a wait on the colour would turn a kept mdcv into
// a timeout.
func awaitTheSwitch(t *testing.T, h *Harness, sdr colourChannel) {
	t.Helper()
	base := h.publicBase + "/channels/" + sdr.name
	multivariantURI, mpdURI := base+"/hls/index.m3u8", base+"/dash/manifest.mpd"
	h.WaitFor(time.Duration(colourSwitchAfter+30)*time.Second, sdr.name+": both live edges on the "+sdr.codecs+" init",
		func() (bool, string, error) {
			document, status, err := h.get(h.public, mpdURI)
			if err != nil || status != 200 {
				return false, fmt.Sprintf("mpd status=%d\n%s", status, document), err
			}
			var parsed servedMPD
			if err := xml.Unmarshal(document, &parsed); err != nil || len(parsed.Periods) == 0 {
				return false, "mpd not parsed yet\n" + string(document), nil
			}
			init := ""
			for _, set := range parsed.Periods[len(parsed.Periods)-1].AdaptationSets {
				for _, representation := range set.Representations {
					if representation.Codecs == sdr.codecs {
						init = mustURL(mpdURI).ResolveReference(mustURL(strings.ReplaceAll(
							representation.Template.Initialization, "$RepresentationID$", representation.ID))).String()
					}
				}
			}
			if init == "" {
				return false, "mpd not switched yet\n" + string(document), nil
			}
			multivariant, status, err := h.get(h.public, multivariantURI)
			if err != nil || status != 200 {
				return false, fmt.Sprintf("multivariant status=%d\n%s", status, multivariant), err
			}
			lines := strings.Split(string(multivariant), "\n")
			variant := slices.IndexFunc(lines, func(line string) bool { return strings.HasPrefix(line, "#EXT-X-STREAM-INF:") })
			if variant < 0 || variant+1 >= len(lines) {
				return false, "no variant yet\n" + string(multivariant), nil
			}
			mediaURI := mustURL(multivariantURI).ResolveReference(mustURL(strings.TrimSpace(lines[variant+1]))).String()
			media, status, err := h.get(h.public, mediaURI)
			if err != nil || status != 200 || !mapURI.Match(media) {
				return false, fmt.Sprintf("media playlist status=%d\n%s", status, media), err
			}
			if edge := mustURL(mediaURI).ResolveReference(mustURL(lastMap(media))).String(); edge != init {
				return false, fmt.Sprintf("the HLS live edge is on %s, the MPD's on %s\n%s", edge, init, media), nil
			}
			return true, "switched", nil
		})
}

// replaySenderStatus is what a replay cell needs of a sender's tools, which is
// less than an encoding cell does: probeSender asks GStreamer for x264enc and
// tsduck for `make live-senders`' generated feeds, and a replay uses neither.
func replaySenderStatus(sender string) (version, missing string) {
	first := func(command string, args ...string) string {
		out, err := exec.Command(command, args...).CombinedOutput()
		if err != nil {
			return ""
		}
		return strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	}
	switch sender {
	case "ffmpeg":
		return first("ffmpeg", "-version"), ""
	case "gstreamer":
		if _, err := exec.LookPath("gst-launch-1.0"); err != nil {
			return "", "gst-launch-1.0 is not on PATH"
		}
		for _, element := range []string{"filesrc", "tsparse", "udpsink"} {
			if exec.Command("gst-inspect-1.0", element).Run() != nil {
				return "", "GStreamer has no " + element + " element"
			}
		}
		return first("gst-launch-1.0", "--version"), ""
	case "tsduck":
		if _, err := exec.LookPath("tsp"); err != nil {
			return "", "tsp is not on PATH"
		}
		for _, plugin := range [][]string{{"-P", "regulate"}, {"-P", "pcrextract"}, {"-O", "ip"}} {
			if exec.Command("tsp", append(plugin, "--help")...).Run() != nil {
				return "", "tsduck has no " + strings.Join(plugin, " ") + " plugin"
			}
		}
		return first("tsp", "--version"), ""
	case tsfeedSender:
		return "hack/tsfeed/tsfeed.py (" + first("python3", "--version") + ")", ""
	}
	return "", "no replay recipe for " + sender
}

// launchReplay starts sender pacing file into the channel's input over
// transport and returns at once, with the line it prints once it is sending.
//
// Over UDP that is the PTS tap's relay port. Over the two binding doors it is
// ffmpeg alone, the one sender senderCannot lets through: FLV to the RTMP door,
// or the dash muxer POSTing hvc1 CMAF to the CMAF-Ingest door. Both are -c copy,
// so the SEI in the access units is x265's and nothing on the way re-encodes it.
// `-tag:v hvc1` is what the mp4 muxer needs to take HEVC out of a transport
// stream, and it puts the parameter sets in the hvcC and out of the samples.
func launchReplay(t *testing.T, h *Harness, sender, transport string, channel colourChannel, file string) (*Process, string) {
	t.Helper()
	port := channel.relay(h.ports)
	target := fmt.Sprintf("127.0.0.1:%d", port)
	name := sender + " replay " + channel.name
	if transport != "udp" && sender != "ffmpeg" {
		t.Fatalf("no %s replay recipe for %s; senderCannot should have named this cell", transport, sender)
	}
	switch sender {
	case "ffmpeg":
		args := []string{"-hide_banner", "-loglevel", "error", "-re", "-i", file, "-map", "0", "-c", "copy"}
		switch transport {
		case "ertmp":
			args = append(args, "-f", "flv", h.rtmpURL())
		case "cmaf-ingest":
			args = append(args, "-tag:v", "hvc1",
				"-f", "dash", "-seg_duration", "2", "-use_template", "1", "-use_timeline", "0",
				"-method", "POST", "-streaming", "1", "-http_persistent", "1",
				"-init_seg_name", "stream$RepresentationID$/init.cmf",
				"-media_seg_name", "stream$RepresentationID$/$Number%04d$.cmf",
				h.cmafIngestURL()+"/manifest.mpd")
		default:
			args = append(args, "-f", "mpegts", "udp://"+target+"?pkt_size=1316")
		}
		return startProcess(t, name, "ffmpeg", append(args, "-progress", "pipe:1", "-nostats")...), "frame="
	case "gstreamer":
		// alignment=7 is seven packets a buffer, so a datagram is the 1316
		// bytes every other sender sends; set-timestamps paces by the PCR.
		return startProcess(t, name, "gst-launch-1.0", "-e", "filesrc", "location="+file, "!",
			"tsparse", "set-timestamps=true", "alignment=7", "!",
			"udpsink", "host=127.0.0.1", fmt.Sprintf("port=%d", port), "sync=true"), "Setting pipeline to PLAYING"
	case "tsduck":
		return startProcess(t, name, "tsp", "-I", "file", file, "-P", "regulate",
			"-P", "pcrextract", "--pcr", "--log", "-O", "ip", target), "pcrextract:"
	default: // tsfeed
		return startProcess(t, name, "python3", filepath.Join("..", "..", "hack", "tsfeed", "tsfeed.py"),
			"--file", file, "--host", "127.0.0.1", "--port", fmt.Sprint(port),
			"--plan", fmt.Sprintf("clean:%d", colourReplaySeconds)), "-> clean"
	}
}

// servedMPD is as much of an MPD as the colour claim reads.
type servedMPD struct {
	Periods []struct {
		AdaptationSets []struct {
			ContentType  string `xml:"contentType,attr"`
			Supplemental []struct {
				Scheme string `xml:"schemeIdUri,attr"`
				Value  string `xml:"value,attr"`
			} `xml:"SupplementalProperty"`
			Representations []struct {
				ID       string `xml:"id,attr"`
				Codecs   string `xml:"codecs,attr"`
				Template struct {
					Initialization string `xml:"initialization,attr"`
				} `xml:"SegmentTemplate"`
			} `xml:"Representation"`
		} `xml:"AdaptationSet"`
	} `xml:"Period"`
}

// videoRangeAttribute lifts VIDEO-RANGE out of an EXT-X-STREAM-INF line.
var videoRangeAttribute = regexp.MustCompile(`VIDEO-RANGE=([A-Z]+)`)

// assertServedColour reads one channel's three documents off the origin once
// each has something in it, and holds what they say against the capture.
//
// The wait is for the documents to exist and never for them to be right: a
// wait on the right value would turn a mis-signalled init into a timeout, and a
// timeout that names nothing is the vacuous-lane failure #347 found.
func assertServedColour(t *testing.T, h *Harness, channel colourChannel) map[string]any {
	t.Helper()
	base := h.publicBase + "/channels/" + channel.name
	multivariantURI, mpdURI := base+"/hls/index.m3u8", base+"/dash/manifest.mpd"

	var multivariant, media, document []byte
	var mediaURI string
	h.WaitFor(30*time.Second, channel.name+": a multivariant playlist, a media playlist with a position and an MPD",
		func() (bool, string, error) {
			body, status, err := h.get(h.public, multivariantURI)
			if err != nil || status != 200 {
				return false, fmt.Sprintf("multivariant status=%d\n%s", status, body), err
			}
			lines := strings.Split(string(body), "\n")
			variant := slices.IndexFunc(lines, func(line string) bool {
				return strings.HasPrefix(line, "#EXT-X-STREAM-INF:")
			})
			if variant < 0 || variant+1 >= len(lines) {
				return false, "no variant yet\n" + string(body), nil
			}
			multivariant = body
			mediaURI = mustURL(multivariantURI).ResolveReference(mustURL(strings.TrimSpace(lines[variant+1]))).String()
			playlist, status, err := h.get(h.public, mediaURI)
			if err != nil || status != 200 {
				return false, fmt.Sprintf("media playlist status=%d\n%s", status, playlist), err
			}
			positions, parseErr := ParseMediaPlaylist(mustURL(mediaURI), playlist)
			if parseErr != nil || len(positions) == 0 || !mapURI.Match(playlist) {
				return false, fmt.Sprintf("media playlist not yet published (%v)\n%s", parseErr, playlist), nil
			}
			media = playlist
			mpd, status, err := h.get(h.public, mpdURI)
			if err != nil || status != 200 {
				return false, fmt.Sprintf("mpd status=%d\n%s", status, mpd), err
			}
			document = mpd
			return true, "published", nil
		})

	// The multivariant playlist: every variant is this capture's codec, which
	// is the guard that the harness fed this channel the file it names, and
	// states the range the transfer function implies (PKG-13).
	var ranges []string
	for _, line := range strings.Split(string(multivariant), "\n") {
		if !strings.HasPrefix(line, "#EXT-X-STREAM-INF:") && !strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:") {
			continue
		}
		codecs := codecsAttribute.FindStringSubmatch(line)
		if codecs == nil || codecs[1] != channel.codecs {
			t.Errorf("%s: a variant declares CODECS %v, want %q — the channel is not carrying %s:\n%s",
				channel.name, codecs, channel.codecs, channel.capture, multivariant)
		}
		found := videoRangeAttribute.FindAllStringSubmatch(line, -1)
		if len(found) != 1 || found[0][1] != channel.videoRange {
			t.Errorf("%s: a variant states VIDEO-RANGE %v, want exactly one VIDEO-RANGE=%s:\n%s",
				channel.name, found, channel.videoRange, multivariant)
		}
		for _, match := range found {
			ranges = append(ranges, match[1])
		}
	}

	// The MPD: the CICP triplet on the video AdaptationSet, each descriptor its
	// own code point, and the init every Representation points at.
	var parsed servedMPD
	if err := xml.Unmarshal(document, &parsed); err != nil || len(parsed.Periods) == 0 {
		t.Fatalf("%s: the MPD does not parse or has no Period (%v):\n%s", channel.name, err, document)
	}
	period := parsed.Periods[len(parsed.Periods)-1]
	cicp := map[string]string{}
	inits := []string{mustURL(mediaURI).ResolveReference(mustURL(lastMap(media))).String()}
	sets := 0
	for _, set := range period.AdaptationSets {
		if set.ContentType != "video" {
			continue
		}
		sets++
		for _, property := range set.Supplemental {
			if strings.HasPrefix(property.Scheme, "urn:mpeg:mpegB:cicp:") {
				cicp[strings.TrimPrefix(property.Scheme, "urn:mpeg:mpegB:cicp:")] = property.Value
			}
		}
		for _, representation := range set.Representations {
			if representation.Codecs != channel.codecs {
				t.Errorf("%s: Representation %s declares codecs %q, want %q",
					channel.name, representation.ID, representation.Codecs, channel.codecs)
			}
			initialization := strings.ReplaceAll(representation.Template.Initialization,
				"$RepresentationID$", representation.ID)
			if resolved := mustURL(mpdURI).ResolveReference(mustURL(initialization)).String(); !slices.Contains(inits, resolved) {
				inits = append(inits, resolved)
			}
		}
	}
	if sets != 1 {
		t.Errorf("%s: the MPD's last Period has %d video AdaptationSets, want 1:\n%s", channel.name, sets, document)
	}
	wantCICP := map[string]string{
		"ColourPrimaries":         fmt.Sprint(channel.primaries),
		"TransferCharacteristics": fmt.Sprint(channel.transfer),
		"MatrixCoefficients":      fmt.Sprint(channel.matrix),
	}
	for scheme, want := range wantCICP {
		if cicp[scheme] != want {
			t.Errorf("%s: the MPD's %s descriptor is %q, want %q (the capture's VUI):\n%s",
				channel.name, scheme, cicp[scheme], want, document)
		}
	}
	if len(cicp) != len(wantCICP) {
		t.Errorf("%s: the MPD carries CICP descriptors %v, want exactly the three", channel.name, cicp)
	}

	// The init, fetched from every place a document points at it, and read the
	// way a player's demuxer reads it.
	boxes := map[string]any{}
	for _, uri := range inits {
		boxes[uri] = assertServedInit(t, h, channel, uri)
	}
	return map[string]any{
		"capture": channel.capture, "videoRange": ranges, "cicp": cicp, "inits": boxes,
		"multivariant": string(multivariant), "mpd": string(document),
	}
}

// lastMap is the last EXT-X-MAP a media playlist carries, which is the
// Configuration at the live edge (initAtTheLiveEdge's reason).
func lastMap(playlist []byte) string {
	matches := mapURI.FindAllSubmatch(playlist, -1)
	return string(matches[len(matches)-1][1])
}

// assertServedInit fetches one init and holds its colour boxes against the
// capture: colr always, mdcv and clli exactly when the capture carried HDR SEI.
func assertServedInit(t *testing.T, h *Harness, channel colourChannel, uri string) map[string]any {
	t.Helper()
	body, status, err := h.get(h.public, uri)
	if err != nil || status != 200 {
		t.Fatalf("%s: fetching the init %s: status=%d err=%v", channel.name, uri, status, err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil || parsed.Init == nil || len(parsed.Init.Moov.Traks) == 0 {
		t.Fatalf("%s: the init %s does not parse as an init segment: %v", channel.name, uri, err)
	}
	entry := parsed.Init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd.HvcX
	if entry == nil {
		t.Fatalf("%s: the init %s carries no hvc1 sample entry", channel.name, uri)
	}
	var colr *mp4.ColrBox
	for _, child := range entry.Children {
		if box, ok := child.(*mp4.ColrBox); ok {
			colr = box
		}
	}
	if colr == nil || colr.ColorType != "nclx" ||
		colr.ColorPrimaries != channel.primaries || colr.TransferCharacteristics != channel.transfer ||
		colr.MatrixCoefficients != channel.matrix || colr.FullRangeFlag != channel.fullRange {
		t.Errorf("%s: the served init's colr is %+v, want nclx %d/%d/%d full range %t",
			channel.name, colr, channel.primaries, channel.transfer, channel.matrix, channel.fullRange)
	}
	if channel.hdr {
		// x265's master-display and max-cll strings, verbatim: the units are
		// SEI 137's and SEI 144's own (ISO/IEC 23008-2 D.3.28, D.3.35), so
		// nothing on the way converts them.
		mdcv, clli := entry.Mdcv, entry.Clli
		if mdcv == nil || mdcv.DisplayPrimariesX != [3]uint16{13250, 7500, 34000} ||
			mdcv.DisplayPrimariesY != [3]uint16{34500, 3000, 16000} ||
			mdcv.WhitePointX != 15635 || mdcv.WhitePointY != 16450 ||
			mdcv.MaxDisplayMasteringLuminance != 10000000 || mdcv.MinDisplayMasteringLuminance != 1 {
			t.Errorf("%s: the served init's mdcv is %+v, want x265's master-display verbatim", channel.name, mdcv)
		}
		if clli == nil || clli.MaxContentLightLevel != 1000 || clli.MaxPicAverageLightLevel != 400 {
			t.Errorf("%s: the served init's clli is %+v, want max-cll=1000,400", channel.name, clli)
		}
	} else if entry.Mdcv != nil || entry.Clli != nil {
		t.Errorf("%s: the served init carries mdcv %v and clli %v; the capture has no HDR SEI",
			channel.name, entry.Mdcv, entry.Clli)
	}
	return map[string]any{"bytes": len(body), "colr": colr, "mdcv": entry.Mdcv, "clli": entry.Clli}
}
