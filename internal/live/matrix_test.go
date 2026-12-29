package live

import (
	"cmp"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
)

// The transport matrix's document generator.
//
// Every scenario in `matrix_live_test.go` is one body run over four transports,
// and this is what makes that possible: one channel, one input, and the
// transport as a parameter rather than as a file. It exists because the
// alternative had been tried — thirty hand-written templates under `test/live`,
// one per scenario per transport — and what that produced was not thirty
// careful documents but *drift*: the same scenario covered over UDP and not
// over a door, with nothing anywhere to say which transport was missing from
// which claim. A hole in a generated table is visible; an absent file is not.
//
// It emits a **token-bearing template**, the same `@CONTROL_PORT@` shape the
// committed templates use, rather than a finished document. That is deliberate
// and it is what keeps this cheap: port reservation, rendering, the secret
// files a #SecretRef points at, the retry on a port that went away and the
// teardown sweep are all the harness's already and none of them had to be
// reimplemented here. `calibration_test.go` proved the generator idea on the
// cost lane; this is that idea with the ports left to the harness.
//
// **What the transports do not share is stated here once**, so that a scenario
// body never has to ask what it is running over:
//
//   - the address, which is a host and port on UDP, a streamid on SRT, an
//     application and a stream key on eRTMP, and a publishing point on
//     CMAF-Ingest;
//   - the door, which three of them need and UDP does not;
//   - the track names, because a CMAF-Ingest track is routed by the last path
//     component an encoder posts to, so its names are the muxer's
//     $RepresentationID$s and not a choice;
//   - the one knob that is a clock: cmafIngest.readTimeout, which is the only
//     door-side patience with a silent encoder any of the four has (see the
//     wedged scenario).

// matrixTransports is the table every scenario runs over, in the order the
// scenarios report them: the datagram control first, then the three
// contribution doors in the order they shipped.
var matrixTransports = []string{"udp", "srt", "ertmp", "cmaf-ingest"}

// matrixFramings is what a transport can carry its transport stream in, and
// only UDP has a choice: the standard seven packets per datagram (ING-1), or
// the same packets behind an RTP header (ING-2).
//
// **RTP is a framing on the UDP row, not a fifth transport**, and the matrix
// is shaped the way the node is: the schema gives udp and rtp one #Address
// branch, the ingest package reads both off the same datagramSocket into the
// same demuxer, and every claim a scenario makes about a connectionless
// transport — nothing is reported, a loss is starved into — is one sentence
// for both. What RTP adds is state of its own (a sequence number, an SSRC, a
// reorder window), which is why it is a row and not a footnote: a sender
// restart is a different event for a reader that follows sequence numbers
// (dev-294). Only the config key spells it `transport: "rtp"`.
func matrixFramings(transport string) []string {
	if transport == "udp" {
		return []string{"ts", "rtp"}
	}
	return []string{"ts"}
}

// transportRow is one row of the matrix: a transport and a framing it carries.
type transportRow struct{ transport, framing string }

// matrixRows is every row, in matrixTransports' order.
func matrixRows() []transportRow {
	var rows []transportRow
	for _, transport := range matrixTransports {
		for _, framing := range matrixFramings(transport) {
			rows = append(rows, transportRow{transport, framing})
		}
	}
	return rows
}

// addressTransport is the value an input's address declares for a transport
// and a framing — the one place the config's vocabulary and the matrix's part.
func addressTransport(transport, framing string) string {
	if transport == "udp" && framing == "rtp" {
		return "rtp"
	}
	return transport
}

// scenarioSpec is one node's worth of declaration: a channel with one input on
// one transport, plus the knobs a scenario varies.
//
// Zero values are the ordinary channel — no bound, the schema's own loss
// timeout, tracks discovered rather than declared — so a scenario states only
// what it is about.
type scenarioSpec struct {
	// Transport is one of matrixTransports.
	Transport string

	// Framing is one of matrixFramings(Transport). Empty is "ts".
	Framing string

	// LossTimeout, when set, is the channel's written-down filler timeout. The
	// outage scenarios set it to five segments so that the reported path and
	// the starvation path are distinguishable; empty leaves the schema's
	// derived 2·d.
	LossTimeout string

	// Window is the time-shift window. Empty is the outage scenarios' 20s; the
	// cold start asks for a minute, because what it measures has to outlive
	// the strict start deadline.
	Window string

	// AttemptsPerMinute bounds one source's connection attempts on the door,
	// and is the flap scenario's whole subject. Zero is no bound, which is the
	// schema's meaning too. It is silently nothing on UDP, which has no door —
	// the honest empty cell in that scenario's table.
	AttemptsPerMinute int

	// ReadTimeout is the CMAF-Ingest door's deadline on a whole request, which
	// is not its patience with a connection that has stopped delivering —
	// SourceIdleTimeout is that (dev-237). Empty is "0s", which is what a
	// long-running chunked POST needs and what every scenario wants.
	ReadTimeout string

	// SourceIdleTimeout is the CMAF-Ingest door's own clock: how long a bound
	// input may deliver nothing before the door reports it gone (dev-235, dev-237).
	// Empty leaves the schema's 8 s; the outage and wedged scenarios write a
	// number down so that each arm measures a bound it declared rather than a
	// default it inherited.
	SourceIdleTimeout string

	// Declared makes this a cold start: the grid's rate, the video track's
	// coded size and the audio track's channel count are written down, so the
	// channel can synthesise slate before its first packet.
	Declared bool

	// Passphrase carries the SRT door's pre-shared key. It is off by default
	// because the scenarios that dial the door hundreds of times would pay a
	// key exchange per dial for a fact they are not measuring; the scenarios
	// that connect once turn it on, since an unencrypted SRT arm prices a path
	// no operator deploys.
	Passphrase bool

	// SegDir gives the node a spill directory, which serve --takeover needs:
	// the takeover arm of the restart scenario sets it (dev-2264).
	SegDir bool

	// InputHost and AllowSources are the UDP row's input address, read on that
	// row alone. Empty InputHost is 127.0.0.1. The allowlist lane binds every
	// interface so that an injector can arrive from a second address (dev-826).
	InputHost    string
	AllowSources []string

	// Schedule is the absolute path of an XMLTV file the channel reads its
	// planned Programmes from (scheduleField). Empty is the hourly default.
	Schedule string
}

// matrixXMLTVChannel is the XMLTV channel id a generated schedule reads, and
// matrixScheduleRefresh the refresh it declares: an hour, so the programme
// block is never stale within a run (stale past twice the refresh).
const (
	matrixXMLTVChannel    = "ladder.open-origin.test"
	matrixScheduleRefresh = "1h"
)

// scheduleField is the channel field that reads file as its schedule. It is a
// field rather than a block, so a document the matrix does not generate (the
// hls-pull arm's) can carry it as one more `channels: ladder:` line.
func scheduleField(file string) string {
	return fmt.Sprintf("schedule: xmltv: {file: %q, channel: %q, refresh: %q}",
		file, matrixXMLTVChannel, matrixScheduleRefresh)
}

// matrixTrackNames is the one place a scenario's track names come from.
//
// A CMAF-Ingest track is routed by the last path component of the object the
// encoder posts, and both feeders on that door name their objects from a DASH
// $RepresentationID$ — so `stream0` and `stream1` are what make one path
// routable without the receiver guessing. Every other transport carries its
// tracks inside one stream and can be told what to call them.
func matrixTrackNames(transport string) (video, audio string) {
	if transport == "cmaf-ingest" {
		return "stream0", "stream1"
	}
	return "v720", "a-main"
}

// matrixStreamID, matrixApp and matrixIngestPath are the routing keys the three
// doors match exactly. They are constants rather than parameters because a
// near miss reaches no input at all, and a scenario that mistyped one would
// not fail — it would time out waiting for a channel nothing could reach.
const (
	matrixStreamID   = "ladder/hi"
	matrixApp        = "ladder"
	matrixIngestPath = "/live/ladder"
)

// scenarioDocument renders the spec as a template the harness can fill.
func scenarioDocument(s scenarioSpec) []byte {
	video, audio := matrixTrackNames(s.Transport)
	window := s.Window
	if window == "" {
		window = "20s"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "// Generated by internal/live/matrix_test.go: one channel on %q.\n",
		addressTransport(s.Transport, s.Framing))
	b.WriteString("//\n// Not a committed template. The transport matrix runs one scenario body over\n")
	b.WriteString("// every transport that can carry it, so the document is a parameter of the\n")
	b.WriteString("// run rather than a file somebody has to remember to write.\n")
	b.WriteString("listeners: {\n")
	b.WriteString("\tcontrol: {host: \"127.0.0.1\", port: @CONTROL_PORT@}\n")
	b.WriteString("\tpublic: {host: \"127.0.0.1\", port: @PUBLIC_PORT@}\n")
	switch s.Transport {
	case "srt":
		b.WriteString("\tsrt: {\n\t\thost: \"127.0.0.1\", port: @SRT_PORT@\n")
		if s.Passphrase {
			b.WriteString("\t\tpassphraseRef: file: @SEGDIR@ + \"/srt-passphrase\"\n")
		}
		writeLimits(&b, s.AttemptsPerMinute)
		b.WriteString("\t}\n")
	case "ertmp":
		b.WriteString("\trtmp: {\n\t\thost: \"127.0.0.1\", port: @RTMP_PORT@\n")
		writeLimits(&b, s.AttemptsPerMinute)
		b.WriteString("\t}\n")
	case "cmaf-ingest":
		readTimeout := s.ReadTimeout
		if readTimeout == "" {
			readTimeout = "0s"
		}
		b.WriteString("\tcmafIngest: {\n\t\thost: \"127.0.0.1\", port: @CMAF_INGEST_PORT@\n")
		fmt.Fprintf(&b, "\t\treadTimeout: %q\n", readTimeout)
		if s.SourceIdleTimeout != "" {
			fmt.Fprintf(&b, "\t\tsourceIdleTimeout: %q\n", s.SourceIdleTimeout)
		}
		b.WriteString("\t\tauth: mode: \"none\"\n")
		writeLimits(&b, s.AttemptsPerMinute)
		b.WriteString("\t}\n")
	}
	b.WriteString("}\n")
	b.WriteString("logging: {handler: \"text\", level: \"info\", utc: true}\n")
	b.WriteString("node: role: \"all-in-one\"\n")
	b.WriteString("node: timingInvariants: true\n")
	if s.SegDir {
		b.WriteString("node: segdir: @SEGDIR@\n")
		b.WriteString("node: segdirQuota: \"1GiB\"\n")
	}
	b.WriteString("channels: ladder: {\n")
	if s.Declared {
		// The grid's rate, declared: a grid whose rate is discovered has
		// nothing to synthesise slate against before the first packet.
		b.WriteString("\tframeRate: \"25\"\n")
	}
	b.WriteString("\tinputs: hi: {\n\t\taddress: ")
	switch s.Transport {
	case "udp":
		host := cmp.Or(s.InputHost, "127.0.0.1")
		fmt.Fprintf(&b, "{transport: %q, host: %q, port: @INPUT_HI_PORT@", addressTransport(s.Transport, s.Framing), host)
		if len(s.AllowSources) > 0 {
			quoted := make([]string, len(s.AllowSources))
			for i, source := range s.AllowSources {
				quoted[i] = strconv.Quote(source)
			}
			fmt.Fprintf(&b, ", allowSources: [%s]", strings.Join(quoted, ", "))
		}
		b.WriteString("}\n")
	case "srt":
		fmt.Fprintf(&b, "{transport: \"srt\", mode: \"listener\", streamid: %q, allowSources: [\"127.0.0.1\"]}\n",
			matrixStreamID)
	case "ertmp":
		fmt.Fprintf(&b, "{transport: \"ertmp\", app: %q, streamKeyRef: file: @SEGDIR@ + \"/rtmp-stream-key\"}\n",
			matrixApp)
	case "cmaf-ingest":
		fmt.Fprintf(&b, "{transport: \"cmaf-ingest\", path: %q}\n", matrixIngestPath)
	}
	b.WriteString("\t\ttracks: [\n")
	if s.Declared {
		// The cold start's declaration, and `channels: 1` is load-bearing: the
		// synthesised AudioSpecificConfig for mono at 48 kHz is byte-identical
		// to ffmpeg's, so the audio half adopts nothing when the encoder joins
		// and the discontinuity the scenario observes is the video half's
		// alone (dev-77).
		fmt.Fprintf(&b, "\t\t\t{name: %q, kind: \"video\", codec: \"avc\", resolution: \"1280x720\", bandwidth: 4000000},\n", video)
		fmt.Fprintf(&b, "\t\t\t{name: %q, kind: \"audio\", codec: \"aac\", channels: 1, bandwidth: 128000},\n", audio)
	} else {
		fmt.Fprintf(&b, "\t\t\t{name: %q, kind: \"video\", bandwidth: 3000000},\n", video)
		fmt.Fprintf(&b, "\t\t\t{name: %q, kind: \"audio\", bandwidth: 128000},\n", audio)
	}
	b.WriteString("\t\t]\n\t}\n")
	b.WriteString("\tsegmentDuration: \"2s\"\n\tchunkDuration: \"500ms\"\n")
	fmt.Fprintf(&b, "\twindow: %q\n\tstartPolicy: \"strict\"\n", window)
	if s.LossTimeout != "" {
		fmt.Fprintf(&b, "\tfiller: lossTimeout: %q\n", s.LossTimeout)
	}
	if s.Schedule != "" {
		b.WriteString("\t" + scheduleField(s.Schedule) + "\n")
	}
	b.WriteString("}\n")
	return []byte(b.String())
}

// writeLimits writes the door's bounds, and writes nothing when there are none.
//
// Nothing rather than zeroes, because zero means "no limit" to the schema and
// an explicit `limits: {}` in every generated document would make the flap
// scenario's one real bound harder to see in a diff of two rendered arms.
func writeLimits(b *strings.Builder, attempts int) {
	if attempts <= 0 {
		return
	}
	fmt.Fprintf(b, "\t\tlimits: attemptsPerMinute: %d\n", attempts)
}

// matrixDoorFor reports the door a transport binds, as internal/output names it
// in the line the node logs on the way up ("srt=127.0.0.1:9000"). UDP has none.
func matrixDoorFor(transport string) string {
	switch transport {
	case "srt":
		return "srt"
	case "ertmp":
		return "rtmp"
	case "cmaf-ingest":
		return "cmafIngest"
	}
	return ""
}

// TestEveryGeneratedScenarioDocumentLoads is the generator's own gate, and it
// is the reason the matrix can be trusted to *have* run what it claims.
//
// A hand-written template that no scenario uses is dead weight a reviewer can
// see; a generated one that does not load is a scenario that fails at start-up
// with a configuration error, four transports at a time, in a lane whose
// failure message is about ports. So every shape the matrix generates is
// rendered with the test replacements and loaded here, in `make test`, where
// it costs milliseconds.
func TestEveryGeneratedScenarioDocumentLoads(t *testing.T) {
	segdir := t.TempDir()
	values := map[string]string{"CONTROL_PORT": "18080", "PUBLIC_PORT": "18081",
		"INPUT_HI_PORT": "15000", "INPUT_MID_PORT": "15001", "INPUT_LO_PORT": "15002",
		"SEGDIR": strconv.Quote(segdir), "MULTICAST_GROUP": "239.192.0.77", "MULTICAST_INTERFACE": "en0",
		"SRT_PORT": "15003", "RTMP_PORT": "11935", "CMAF_INGEST_PORT": "18082",
		"INPUT_STANDBY_PORT": "15004"}
	shapes := map[string]scenarioSpec{
		"outage":     {LossTimeout: "10s", Passphrase: true},
		"flap":       {LossTimeout: "10s", AttemptsPerMinute: 8},
		"cold-start": {Declared: true, Window: "1m", Passphrase: true},
		"wedged":     {LossTimeout: "10s", SourceIdleTimeout: "5s", Passphrase: true},
		"no-idle":    {LossTimeout: "10s", SourceIdleTimeout: "0s", ReadTimeout: "5s"},
		"plain":      {},
		"allow":      {InputHost: "0.0.0.0", AllowSources: []string{"127.0.0.1", "10.0.0.4"}},
		"schedule":   {Passphrase: true, Schedule: filepath.Join(segdir, "programmes.xml")},
	}
	for _, row := range matrixRows() {
		transport, framing := row.transport, row.framing
		for name, shape := range shapes {
			t.Run(transport+"/"+framing+"/"+name, func(t *testing.T) {
				shape.Transport, shape.Framing = transport, framing
				rendered, err := RenderTemplate(scenarioDocument(shape), values)
				if err != nil {
					t.Fatalf("rendering: %v", err)
				}
				cfg, err := config.Load(config.FromBytes(transport+"/"+name, rendered))
				if err != nil {
					t.Fatalf("generated document is invalid: %v\n%s", err, rendered)
				}
				if !cfg.Node.TimingInvariants {
					t.Fatal("generated document leaves node.timingInvariants off (dev-1678, dev-1755)")
				}
				ladder := cfg.Channels["ladder"]
				address := ladder.Inputs["hi"].Address
				if want := addressTransport(transport, framing); address.Transport != want {
					t.Fatalf("address transport = %q, want %q", address.Transport, want)
				}
				if transport == "udp" && (address.Host != cmp.Or(shape.InputHost, "127.0.0.1") ||
					strings.Join(address.AllowSources, ",") != strings.Join(shape.AllowSources, ",")) {
					t.Fatalf("address host %q allowSources %q, want %q and %q", address.Host, address.AllowSources,
						shape.InputHost, shape.AllowSources)
				}
				// The door is asserted as present-or-absent rather than by
				// port, because "which transports need a door" is the fact a
				// scenario body leans on when it decides whether to wait for
				// one to bind.
				door := matrixDoorFor(transport)
				bound := cfg.Listeners.SRT != nil || cfg.Listeners.RTMP != nil || cfg.Listeners.CMAFIngest != nil
				if (door != "") != bound {
					t.Fatalf("%s: door %q but listeners srt=%v rtmp=%v cmaf=%v", transport, door,
						cfg.Listeners.SRT != nil, cfg.Listeners.RTMP != nil, cfg.Listeners.CMAFIngest != nil)
				}
				video, audio := matrixTrackNames(transport)
				tracks := ladder.Inputs["hi"].Tracks
				if len(tracks) != 2 || tracks[0].Name != video || tracks[1].Name != audio {
					t.Fatalf("tracks = %#v, want %s and %s", tracks, video, audio)
				}
				if shape.Declared {
					if ladder.FrameRate == "" || tracks[0].Resolution == "" || tracks[1].Channels != 1 {
						t.Fatalf("a declared shape is missing its declaration: frameRate=%q video=%#v audio=%#v",
							ladder.FrameRate, tracks[0], tracks[1])
					}
				}
				if shape.Schedule == "" && ladder.Schedule != nil {
					t.Fatalf("a shape that names no schedule declares one: %#v", ladder.Schedule)
				}
				if want := (config.XMLTVSchedule{File: shape.Schedule, Channel: matrixXMLTVChannel,
					Refresh: config.Duration(time.Hour)}); shape.Schedule != "" &&
					(ladder.Schedule == nil || ladder.Schedule.XMLTV != want) {
					t.Fatalf("schedule = %#v, want XMLTV %#v", ladder.Schedule, want)
				}
				if shape.LossTimeout != "" && ladder.Filler.LossTimeout.String() != "10s" {
					t.Fatalf("lossTimeout = %s, want the 10s the shape asked for", ladder.Filler.LossTimeout)
				}
				if shape.AttemptsPerMinute > 0 {
					limits := map[string]config.DoorLimits{}
					if cfg.Listeners.SRT != nil {
						limits["srt"] = cfg.Listeners.SRT.Limits
					}
					if cfg.Listeners.RTMP != nil {
						limits["ertmp"] = cfg.Listeners.RTMP.Limits
					}
					if cfg.Listeners.CMAFIngest != nil {
						limits["cmaf-ingest"] = cfg.Listeners.CMAFIngest.Limits
					}
					if door != "" && limits[transport].AttemptsPerMinute != shape.AttemptsPerMinute {
						t.Fatalf("%s door limits = %#v, want attemptsPerMinute %d and nothing else",
							transport, limits[transport], shape.AttemptsPerMinute)
					}
				}
			})
		}
	}
}
