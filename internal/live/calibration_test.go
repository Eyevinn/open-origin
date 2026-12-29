package live

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// The calibration lane's untagged half: the document `make calibrate-weights`
// generates, and the two facts about it that hold before anything starts.
//
// It is here rather than beside the lane for the reason scale_test.go states
// about its own document: a shape assembled inside a `live`-tagged file is a
// shape nothing loads until the lane runs, and these runs take a quarter of an
// hour each to say so.
//
// What the lane measures is one number — the per-input term of internal/hub/
// cost.go, per transport, as a ratio against `weightInputUDP = 1`. So the
// document it generates is the *reference channel* (one video rendition, one
// audio track, one input; ReferenceChannelUnits' own shape) repeated, with the
// transport of the input as the only thing that varies between arms. Anything
// else that differed between two arms would be priced into the difference.

const (
	// The two points every transport is measured at. One reading cannot
	// separate the per-channel slope from the node's own fixed cost —
	// measurePerChannelCost divides the whole process by its channel count and
	// says so in its own comment — so each transport gets two and the weight
	// comes from the slope between them.
	//
	// Twenty and not fifty, for two reasons that both point the same way: the
	// contribution transports are connection-oriented, so twenty channels is
	// twenty live sockets rather than twenty UDP ports a single relay writes
	// to, and `make scale-soak` already records the twenty-channel UDP point
	// this arm is a ratio against.
	calibrationOneChannel   = 1
	calibrationManyChannels = scaleSoakChannels

	// calibrationUnitsHeadroom is units per channel in the generated document's
	// maxUnits, and it is deliberately far above what the heaviest reference
	// channel can weigh under any constant this lane might produce. See
	// calibrationDocument: the budget must not be the gate.
	calibrationUnitsHeadroom = 100
)

// calibrationTransports is what the calibration prices, control first: the
// transport `weightInputUDP = 1` names, then the three contribution doors
// (ING-4, ING-5, ING-14), then hls-pull (dev-1283), which has no door: the node
// dials out.
//
// "ertmp" and not "rtmp": these are #Address.transport spellings, and the
// document is generated from them.
var calibrationTransports = []string{"udp", "srt", "ertmp", "cmaf-ingest", "hls-pull"}

// calibrationNode is everything the generated calibration document is a
// function of.
type calibrationNode struct {
	// Transport is one of calibrationTransports, and it is the only thing that
	// differs between two arms of one run.
	Transport string

	Control, Public int

	// Door is the port of the one node-level listener this transport needs, and
	// it is zero for udp — the only one of the five whose inputs each own a
	// socket — and for hls-pull, which dials out. The three contribution
	// transports share one door and route on what the connection presents,
	// which is why twenty channels here is one bound port and not twenty.
	Door int

	// MasterURL is the HLS origin's master playlist, for the hls-pull arm alone.
	// One origin serves every channel: it sits outside the measured node, as the
	// TS arms' one ffmpeg does.
	MasterURL string

	// SegDir is where the harness writes the credential files the rendered
	// document points at: the SRT door's passphrase and, per channel, the eRTMP
	// stream key. It is never the value (OPS-5) — it is a path.
	SegDir string

	// UDPPorts is one port per channel, in channel order, for the udp arm
	// alone. Channels, and not its length, is the channel count: the other
	// three arms have no per-channel port at all.
	UDPPorts []int

	Channels int

	// Thumbnails declares `thumbnails: true` on every channel, which is the
	// one thing a thumbnails arm differs from its transport's arm in: the
	// weight it measures is the image track's decode and sheet, on top of the
	// same reference channel (dev-485).
	Thumbnails bool

	// Window is what every channel writes as window (CALIBRATE_WINDOW), or empty
	// for the arm's own default (window).
	Window string
}

// window is the window every channel of the arm writes: Window when set,
// otherwise calibrationThumbnailsWindow on a thumbnails arm and scaleWindow on
// any other. A thumbnails channel's window is held at least at the image
// playlist's minimum (dev-1162), and the node keeps the whole window in its RAM
// ring (the calibration node has no segdir), so a thumbnails arm is priced
// against a udp arm run on its own window, CALIBRATE_WINDOW=94s, and not against
// the 20s baseline arm: the difference would price ~28.9 MB a channel of ring as
// the image track.
func (n calibrationNode) window() string {
	switch {
	case n.Window != "":
		return n.Window
	case n.Thumbnails:
		return calibrationThumbnailsWindow()
	}
	return scaleWindow
}

// calibrationThumbnailsWindow is the thumbnails arm's default window: the least
// a thumbnails channel may have on the lane's grid (timing.MinimumThumbnailWindow,
// dev-1162), 94s at 2s. dev-485's thumbnails weight was measured at scaleWindow, 20s,
// on both arms, before the loader refused that.
func calibrationThumbnailsWindow() string {
	d, err := time.ParseDuration(scaleSegmentDuration)
	if err != nil {
		panic(err)
	}
	return strconv.FormatFloat(timing.MinimumThumbnailWindow(d).Seconds(), 'f', -1, 64) + "s"
}

// calibrationTrackNames is the pair of track names one arm declares.
//
// The CMAF-Ingest arm's are the fixture's own — test/cmafposter posts
// `stream0` and `stream1`, and Interface 1 routes on the track name in the
// path, so a declared name that did not match the posted one would receive
// nothing. The other four carry the scale lanes' names, so that a UDP arm
// here and a twenty-channel scale soak are the same channel by every field
// either document names.
func calibrationTrackNames(transport string) (video, audio string) {
	if transport == "cmaf-ingest" {
		return "stream0", "stream1"
	}
	return "v720", "a-main"
}

// calibrationStreamKeyFile is where the harness writes channel index's eRTMP
// stream key, and what the rendered document's #SecretRef points at.
//
// One file per channel and not one door-level key, because the routing pair is
// (app, stream key): twenty channels behind one app are told apart by the key
// alone, so twenty keys is what routing to twenty inputs costs.
func calibrationStreamKeyFile(index int) string {
	return fmt.Sprintf("rtmp-key-%02d", index)
}

// calibrationStreamID is the SRT routing key channel index's input matches
// exactly, and calibrationIngestPath is the URL prefix its CMAF-Ingest input
// receives on.
//
// Both are derived from the channel name rather than from the index, so that
// neither can collide and neither can be a prefix of another: the loader
// refuses two CMAF-Ingest inputs whose paths are prefixes of one another, and
// `ch-00` … `ch-19` are all the same width.
func calibrationStreamID(index int) string {
	return string(scaleChannelName(index)) + "/main"
}

func calibrationIngestPath(index int) string {
	return "/live/" + string(scaleChannelName(index))
}

// calibrationDocument renders one arm of the calibration run.
func calibrationDocument(n calibrationNode) []byte {
	video, audio := calibrationTrackNames(n.Transport)
	var b strings.Builder
	fmt.Fprintf(&b, "// Generated by internal/live/calibration_test.go for make calibrate-weights:\n")
	fmt.Fprintf(&b, "// %d channels of the reference shape, each fed over %q, so that the per-input\n", n.Channels, n.Transport)
	fmt.Fprintf(&b, "// term of internal/hub/cost.go can be measured rather than guessed.\n")
	b.WriteString("listeners: {\n")
	fmt.Fprintf(&b, "\tcontrol: {host: \"127.0.0.1\", port: %d}\n", n.Control)
	fmt.Fprintf(&b, "\tpublic: {host: \"127.0.0.1\", port: %d}\n", n.Public)
	switch n.Transport {
	case "srt":
		// The door carries its pre-shared key, because SRT's encryption is its
		// admission rule and an unencrypted arm would price a path no operator
		// deploys. A file reference and never the value (OPS-5).
		fmt.Fprintf(&b, "\tsrt: {host: \"127.0.0.1\", port: %d, passphraseRef: file: %s + \"/srt-passphrase\"}\n",
			n.Door, strconv.Quote(n.SegDir))
	case "ertmp":
		fmt.Fprintf(&b, "\trtmp: {host: \"127.0.0.1\", port: %d}\n", n.Door)
	case "cmaf-ingest":
		// readTimeout 0s and no auth, exactly as test/live/cmaf-ingest.cue.tmpl
		// declares them: a chunked POST that runs for the length of the
		// measurement is the protocol's normal shape, and an idle-read deadline
		// would end it.
		fmt.Fprintf(&b, "\tcmafIngest: {host: \"127.0.0.1\", port: %d, readTimeout: \"0s\", auth: mode: \"none\"}\n", n.Door)
	}
	b.WriteString("}\n")
	b.WriteString("logging: {handler: \"text\", level: \"info\", utc: true}\n")
	b.WriteString("node: {\n\trole: \"all-in-one\"\n")
	// Neither admission gate may be what refuses a channel here, and that is not
	// generosity: the weights this lane exists to measure *are* the budget's
	// arithmetic, so a run whose twentieth channel was refused `over_budget`
	// would be measuring the provisional numbers it is replacing. maxUnits
	// cannot be waived — the schema takes `int & >0` — so it is named far above
	// anything this document can weigh.
	fmt.Fprintf(&b, "\tmaxChannels: %d\n\tmaxUnits: %d\n", n.Channels+1, (n.Channels+1)*calibrationUnitsHeadroom)
	b.WriteString("}\n")
	b.WriteString("channels: {\n")
	for index := range n.Channels {
		fmt.Fprintf(&b, "\t%s: {\n", strconv.Quote(string(scaleChannelName(index))))
		b.WriteString("\t\tinputs: main: {address: ")
		switch n.Transport {
		case "udp":
			fmt.Fprintf(&b, "{transport: \"udp\", host: \"127.0.0.1\", port: %d}", n.UDPPorts[index])
		case "srt":
			fmt.Fprintf(&b, "{transport: \"srt\", mode: \"listener\", streamid: %s, allowSources: [\"127.0.0.1\"]}",
				strconv.Quote(calibrationStreamID(index)))
		case "ertmp":
			fmt.Fprintf(&b, "{transport: \"ertmp\", app: \"ladder\", streamKeyRef: file: %s + %s}",
				strconv.Quote(n.SegDir), strconv.Quote("/"+calibrationStreamKeyFile(index)))
		case "cmaf-ingest":
			fmt.Fprintf(&b, "{transport: \"cmaf-ingest\", path: %s}", strconv.Quote(calibrationIngestPath(index)))
		case "hls-pull":
			fmt.Fprintf(&b, "{transport: \"hls-pull\", url: %s}", strconv.Quote(n.MasterURL))
		}
		// hls-pull binds each track to the origin's rendition whose URI holds
		// this substring (the loader refuses a track without one, and refuses it
		// on any other transport).
		videoRendition, audioRendition := "", ""
		if n.Transport == "hls-pull" {
			videoRendition, audioRendition = `, rendition: "video0"`, `, rendition: "audio0"`
		}
		fmt.Fprintf(&b, ", tracks: [{name: %q, kind: \"video\", bandwidth: %d%s}, {name: %q, kind: \"audio\", bandwidth: %d, language: \"en\"%s}]}\n",
			video, scaleVideoBandwidth, videoRendition, audio, scaleAudioBandwidth, audioRendition)
		fmt.Fprintf(&b, "\t\tsegmentDuration: %q\n\t\tchunkDuration: %q\n\t\twindow: %q\n\t\tstartPolicy: \"strict\"\n",
			scaleSegmentDuration, scaleChunkDuration, n.window())
		if n.Thumbnails {
			b.WriteString("\t\tthumbnails: true\n")
		}
		b.WriteString("\t}\n")
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

// TestEveryCalibrationDocumentIsAValidConfiguration loads all ten documents
// the calibration run generates — five transports at both channel counts —
// because the arms are not the same document: each takes a different branch of
// calibrationDocument's two switches, and a branch nothing loads is a branch
// that fails a quarter of an hour into a measurement run.
func TestEveryCalibrationDocumentIsAValidConfiguration(t *testing.T) {
	for _, transport := range calibrationTransports {
		for _, channels := range []int{calibrationOneChannel, calibrationManyChannels} {
			t.Run(fmt.Sprintf("%s/%d", transport, channels), func(t *testing.T) {
				document := calibrationDocument(calibrationNode{
					Transport: transport, Control: 18080, Public: 18081, Door: 18082, MasterURL: "http://127.0.0.1:18083/master.m3u8",
					SegDir: t.TempDir(), UDPPorts: scalePorts(15000, channels), Channels: channels,
				})
				cfg, err := config.Load(config.FromBytes("calibration.cue", document))
				if err != nil {
					t.Fatalf("the generated %d-channel %s document is invalid: %v\n%s", channels, transport, err, document)
				}
				if len(cfg.Channels) != channels {
					t.Fatalf("the document declares %d channels, want %d", len(cfg.Channels), channels)
				}
				for index := range channels {
					channel, declared := cfg.Channels[scaleChannelName(index)]
					if !declared {
						t.Fatalf("channel %s is missing from the loaded document", scaleChannelName(index))
					}
					input, hasInput := channel.Inputs["main"]
					if !hasInput {
						t.Fatalf("channel %s declares no main input", scaleChannelName(index))
					}
					// The transport is the one field this lane varies, so it is
					// the one field asserted here: an arm that silently
					// rendered udp would measure udp four times.
					if got := string(input.Address.Transport); got != transport {
						t.Fatalf("channel %s reads transport %q, want %q", scaleChannelName(index), got, transport)
					}
				}
			})
		}
	}
}

// TestAThumbnailsArmDiffersFromItsTransportsArmInThumbnailsAlone holds the
// thumbnails arm (dev-485) to being the same document as the arm it is compared
// with, but for the one field: a difference anywhere else would be priced as
// the image track's. Its window is the image playlist's minimum (dev-1162), so the
// arm it is compared with is the udp arm on that window (CALIBRATE_WINDOW), and
// the udp baseline arm keeps scaleWindow.
func TestAThumbnailsArmDiffersFromItsTransportsArmInThumbnailsAlone(t *testing.T) {
	node := calibrationNode{Transport: "udp", Control: 18080, Public: 18081,
		SegDir: t.TempDir(), UDPPorts: scalePorts(15000, calibrationManyChannels), Channels: calibrationManyChannels}
	if baseline := calibrationDocument(node); !strings.Contains(string(baseline), fmt.Sprintf("\t\twindow: %q\n", scaleWindow)) {
		t.Fatalf("the udp baseline arm does not write window %s:\n%s", scaleWindow, baseline)
	}
	node.Thumbnails = true
	thumbnails := calibrationDocument(node)
	cfg, err := config.Load(config.FromBytes("calibration.cue", thumbnails))
	if err != nil {
		t.Fatalf("the thumbnails arm's document is invalid: %v\n%s", err, thumbnails)
	}
	for index := range calibrationManyChannels {
		if !cfg.Channels[scaleChannelName(index)].Thumbnails {
			t.Fatalf("channel %s of the thumbnails arm does not declare thumbnails", scaleChannelName(index))
		}
	}
	node.Thumbnails, node.Window = false, calibrationThumbnailsWindow()
	matched := calibrationDocument(node)
	if got := strings.ReplaceAll(string(thumbnails), "\t\tthumbnails: true\n", ""); got != string(matched) {
		t.Fatalf("the thumbnails arm differs from the udp arm on its window in more than thumbnails:\n%s", thumbnails)
	}
}

// TestTheCalibrationChannelIsTheReferenceChannel is the lane's whole premise,
// checked without starting anything.
//
// The numbers this lane produces become the per-input terms of
// internal/hub/cost.go, and a per-input term is only a per-input term if
// everything else about the channel is held still. The reference channel is
// what hub.ReferenceChannelUnits names — one medium video rendition, one audio
// track, one input — so the generated channel has to be that channel and not a
// heavier one, or the difference between two arms carries a ladder as well as a
// transport.
func TestTheCalibrationChannelIsTheReferenceChannel(t *testing.T) {
	for _, transport := range calibrationTransports {
		document := calibrationDocument(calibrationNode{
			Transport: transport, Control: 18080, Public: 18081, Door: 18082, MasterURL: "http://127.0.0.1:18083/master.m3u8",
			SegDir: t.TempDir(), UDPPorts: scalePorts(15000, 1), Channels: 1,
		})
		cfg, err := config.Load(config.FromBytes("calibration.cue", document))
		if err != nil {
			t.Fatalf("the generated %s document is invalid: %v", transport, err)
		}
		channel := cfg.Channels[scaleChannelName(0)]
		if got := len(channel.Inputs); got != 1 {
			t.Errorf("%s: the calibration channel declares %d inputs, want exactly 1", transport, got)
		}
		tracks := channel.Inputs["main"].Tracks
		if got := len(tracks); got != 2 {
			t.Fatalf("%s: the calibration channel declares %d tracks, want one video and one audio", transport, got)
		}
		if string(tracks[0].Kind) != "video" || string(tracks[1].Kind) != "audio" {
			t.Errorf("%s: the calibration channel declares (%s, %s), want (video, audio)",
				transport, tracks[0].Kind, tracks[1].Kind)
		}
	}
}

// TestTheHLSPullArmIsTheReferenceChannelOnTheDefaultAnchor holds the hls-pull
// arm (dev-1283) to differing from the udp arm in its input alone: the same
// document once the input's address and the tracks' renditions are taken out,
// so no anchor, d or window is what gets priced as the transport.
func TestTheHLSPullArmIsTheReferenceChannelOnTheDefaultAnchor(t *testing.T) {
	arm := func(transport string) string {
		return string(calibrationDocument(calibrationNode{Transport: transport, Control: 18080, Public: 18081,
			MasterURL: "http://127.0.0.1:18083/master.m3u8", UDPPorts: scalePorts(15000, 1), Channels: 1}))
	}
	pull := arm("hls-pull")
	if strings.Contains(pull, "anchorSource") {
		t.Fatalf("the hls-pull arm names an anchor, and the arm is on the default (arrival-time):\n%s", pull)
	}
	for _, want := range []string{`url: "http://127.0.0.1:18083/master.m3u8"`, `rendition: "video0"`, `rendition: "audio0"`} {
		if !strings.Contains(pull, want) {
			t.Fatalf("the hls-pull arm's document lacks %s:\n%s", want, pull)
		}
	}
	strip := strings.NewReplacer(
		`{transport: "hls-pull", url: "http://127.0.0.1:18083/master.m3u8"}`, "ADDR",
		`{transport: "udp", host: "127.0.0.1", port: 15000}`, "ADDR",
		`, rendition: "video0"`, "", `, rendition: "audio0"`, "",
		`fed over "hls-pull"`, "", `fed over "udp"`, "")
	if a, b := strip.Replace(pull), strip.Replace(arm("udp")); a != b {
		t.Fatalf("the hls-pull arm differs from the udp arm in more than its input:\nhls-pull:\n%s\nudp:\n%s", a, b)
	}
}

// calibrationJoinsMidStream is whether the arm's channels can join a running
// transport stream mid-PES: not one channel, which joins alone; not udp, which
// receives from the instant the feeder starts; and not hls-pull, which fetches
// whole CMAF segments.
func calibrationJoinsMidStream(transport string, channels int) bool {
	return channels > 1 && transport != "udp" && transport != "hls-pull"
}

// calibrationDropEdge is the edge the arm's dropped units are counted on.
func calibrationDropEdge(transport string) string {
	if transport == "hls-pull" {
		return "hls-pull"
	}
	return "ingest-demux"
}

// TestOnlyAMultiChannelTSDoorArmDeclaresTheJoinSpread holds dev-1287: the
// join-spread declaration would hide a real ingest-demux drop on an arm that
// has no handshake to spread, and hls-pull's drops count on its own edge.
func TestOnlyAMultiChannelTSDoorArmDeclaresTheJoinSpread(t *testing.T) {
	for transport, want := range map[string]bool{"udp": false, "hls-pull": false, "srt": true, "ertmp": true, "cmaf-ingest": true} {
		if got := calibrationJoinsMidStream(transport, calibrationManyChannels); got != want {
			t.Errorf("%s at %d channels: declares the join spread = %t, want %t", transport, calibrationManyChannels, got, want)
		}
		if calibrationJoinsMidStream(transport, 1) {
			t.Errorf("%s at one channel declares the join spread", transport)
		}
	}
	if calibrationDropEdge("hls-pull") != "hls-pull" || calibrationDropEdge("srt") != "ingest-demux" {
		t.Errorf("the dropped-units edge is wrong: hls-pull %q, srt %q", calibrationDropEdge("hls-pull"), calibrationDropEdge("srt"))
	}
}

// calibrationEncode is the media every arm carries: 720p25 H.264 with AAC, the
// reference channel's own shape, at its declared 3 Mbit/s and a GOP of exactly
// d. The transport-stream arms take it live, piped to one -c copy fan-out; the
// CMAF-Ingest and hls-pull arms take a fixture cut from it
// (calibrationFixtureCommands). The input term is a ratio of two slopes, and a
// slope grows with the bytes a channel holds, so two arms fed different media
// measure their media: the 2026-10-23 run priced CMAF-Ingest at 0.48 times udp
// on a 1.21 Mbit/s fixture against a 3.13 Mbit/s encode, and at 1.20 times when
// both carried this encode (dev-1320).
func calibrationEncode(segment time.Duration) []string {
	gop := strconv.Itoa(int(segment.Seconds() * 25))
	return []string{"-f", "lavfi", "-i", "testsrc2=size=1280x720:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-preset", "veryfast",
		"-g", gop, "-keyint_min", gop, "-sc_threshold", "0",
		"-b:v", "3000k", "-maxrate", "3000k", "-bufsize", "6000k",
		"-c:a", "aac", "-b:a", "128k"}
}

// calibrationPipeContainer is the container the encode reaches the fan-out
// ffmpeg in. FLV for the eRTMP arm, a transport stream for the rest: a
// transport stream carries AAC as ADTS with no AudioSpecificConfig, so an
// ffmpeg reading it publishes FLV whose first audio sequence header is empty
// (the real config follows a frame later), and the node rightly refuses that
// header and says so (dev-1353). FLV carries the config in its own sequence
// header, so the copy publishes it from the first tag.
func calibrationPipeContainer(transport string) string {
	if transport == "ertmp" {
		return "flv"
	}
	return "mpegts"
}

// calibrationFanout is the second ffmpeg of the three feeder arms (udp, srt,
// ertmp): the encode's pipe, in container pipe, read to every output. `-re` because without it the demuxer
// holds the pipe through its probe and then drains the backlog at 11x (dev-1352:
// speed=11x, 6x, 4x in the first seconds), so the node's first seconds were a
// start-up burst no real encoder sends (a reconnecting sender's catch-up is the
// input-loss path) and the start-up re-anchor and settled-position refusal of
// dev-1354 followed.
func calibrationFanout(pipe string, outputs []string) []string {
	args := append([]string{"ffmpeg", "-hide_banner", "-loglevel", "error", "-re", "-f", pipe, "-i", "-"}, outputs...)
	return append(args, "-progress", "pipe:1", "-nostats")
}

// calibrationFixtureCommands are the two ffmpeg runs that write, under dir, a
// CMAF fixture of one window of calibrationEncode in the layout
// test/cmafposter reads (stream0 video, stream1 audio, init.cmf and numbered
// fragments of d): the encode to a transport stream, then test/cmafposter's
// gen.go command over it, cut at the same length so that the audio does not
// outlast the video and walk the poster's loop off the grid (the capture.ts
// trap startFeeders tells). A window, so the node's window holds distinct
// objects rather than one fragment repeated.
func calibrationFixtureCommands(dir string, segment, window time.Duration) [][]string {
	seconds := strconv.FormatFloat(window.Seconds(), 'f', -1, 64)
	source := filepath.Join(dir, "source.ts")
	encode := append([]string{"ffmpeg", "-hide_banner", "-loglevel", "error", "-y"}, calibrationEncode(segment)...)
	encode = append(encode, "-t", seconds, "-f", "mpegts", source)
	cut := []string{"ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-i", source, "-t", seconds, "-c", "copy",
		"-tag:v", "avc1", "-tag:a", "mp4a", "-f", "dash",
		"-seg_duration", strconv.FormatFloat(segment.Seconds(), 'f', -1, 64),
		"-use_template", "1", "-use_timeline", "0",
		"-init_seg_name", "stream$RepresentationID$/init.cmf",
		"-media_seg_name", "stream$RepresentationID$/$Number%04d$.cmf", filepath.Join(dir, "out.mpd")}
	return [][]string{encode, cut}
}

// calibrationPosterArgs is the `go` command line of the CMAF-Ingest arm's
// poster for channel index, reading fixture: the directory calibrationFixture
// cut, never the committed test/cmafposter/testdata (dev-1347).
func calibrationPosterArgs(door, index int, fixture string) []string {
	return []string{"run", filepath.Join("..", "..", "test", "cmafposter"),
		"-url", fmt.Sprintf("http://127.0.0.1:%d%s", door, calibrationIngestPath(index)),
		"-fixture", fixture, "-wallclock"}
}

// calibrationOriginArgs are the flags the hls-pull arm adds to
// startHLSOriginProcess's, which name the committed fixture first: a later
// -fixture wins, so this one must be there for the origin to serve fixture.
func calibrationOriginArgs(fixture string) []string {
	return []string{"-bandwidths", strconv.Itoa(scaleVideoBandwidth), "-fixture", fixture}
}

// TestTheCMAFFeedersReadTheCutFixture is dev-1347's guard: the poster and the
// origin read the fixture the arm cut, so a slip back to the committed one
// (1.21 Mbit/s against the encode's 3.13, dev-1320) fails here, not in a
// calibration run.
func TestTheCMAFFeedersReadTheCutFixture(t *testing.T) {
	lastFixture := func(args []string) string {
		value := ""
		for i := 0; i+1 < len(args); i++ {
			if args[i] == "-fixture" {
				value = args[i+1]
			}
		}
		return value
	}
	if got := lastFixture(calibrationPosterArgs(1, 0, "/cut")); got != "/cut" {
		t.Errorf("the CMAF-Ingest poster reads %q, not the cut fixture", got)
	}
	if got := lastFixture(calibrationOriginArgs("/cut")); got != "/cut" {
		t.Errorf("the hls-pull origin serves %q, not the cut fixture", got)
	}
}

func TestTheCMAFArmsAreFedTheUDPArmsEncode(t *testing.T) {
	segment, err := time.ParseDuration(scaleSegmentDuration)
	if err != nil {
		t.Fatal(err)
	}
	window, err := time.ParseDuration(scaleWindow)
	if err != nil {
		t.Fatal(err)
	}
	commands := calibrationFixtureCommands("/fixture", segment, window)
	encode, want := strings.Join(commands[0], " "), strings.Join(calibrationEncode(segment), " ")
	if !strings.Contains(encode, want) {
		t.Fatalf("the CMAF fixture is not cut from the udp arm's encode:\n got %s\nwant it to carry %s", encode, want)
	}
	if !strings.Contains(encode, "-t "+strconv.FormatFloat(window.Seconds(), 'f', -1, 64)+" ") {
		t.Fatalf("the CMAF fixture is not one window (%s) long: %s", scaleWindow, encode)
	}
	if cut := strings.Join(commands[1], " "); !strings.Contains(cut, "-seg_duration "+strconv.FormatFloat(segment.Seconds(), 'f', -1, 64)+" ") ||
		!strings.Contains(cut, "-i /fixture/source.ts -t "+strconv.FormatFloat(window.Seconds(), 'f', -1, 64)+" -c copy") {
		t.Fatalf("the CMAF fixture is not a stream copy of that encode cut at d (%s): %s", scaleSegmentDuration, cut)
	}
}

func TestOnlyTheERTMPArmPipesItsEncodeAsFLV(t *testing.T) {
	for _, transport := range []string{"udp", "srt", "cmaf-ingest", "hls-pull"} {
		if got := calibrationPipeContainer(transport); got != "mpegts" {
			t.Errorf("%s pipes %s, want mpegts", transport, got)
		}
	}
	if got := calibrationPipeContainer("ertmp"); got != "flv" {
		t.Errorf("ertmp pipes %s, want flv: a transport stream leaves the first AAC sequence header empty (dev-1353)", got)
	}
}

// The fan-out is paced: an unpaced read of the encode pipe is a start-up burst
// of eleven times real time, which is the rig's, not the node's (dev-1354).
func TestTheCalibrationFanoutReadsItsInputInRealTime(t *testing.T) {
	args := calibrationFanout("mpegts", []string{"-f", "mpegts", "udp://127.0.0.1:1"})
	re, in := -1, -1
	for i, a := range args {
		switch a {
		case "-re":
			re = i
		case "-i":
			in = i
		}
	}
	if re < 0 || in < 0 || re > in {
		t.Fatalf("-re must precede -i to pace the input: %v", args)
	}
}
