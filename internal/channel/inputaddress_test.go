package channel

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
)

// The start-deadline defect names an address the operator can find in their own
// document, on every transport (#157, measured on a running node).
//
// This is the one message that renders a declared input's address, and until
// this task it had a renderer of its own that predated per-transport rendering:
// `host:port`, which is ":0" for the three transports that declare a routing key
// instead. A channel whose eRTMP encoder never arrived reported "no input at
// ertmp://:0", and an operator hunting for that address in their document would
// not find it, because it is not in it.
//
// It is asserted for all five transports rather than only the new one, because
// the defect was not that eRTMP was missed — it was that a second renderer
// existed at all. The assertion that matters is the negative: no rendering
// contains ":0".
func TestTheStartDeadlineDefectNamesAnAddressTheDocumentContains(t *testing.T) {
	t.Parallel()
	for _, want := range []struct {
		what     string
		declared config.Address
		rendered string
	}{
		{
			what:     "udp",
			declared: config.Address{Transport: "udp", Host: "239.1.2.3", Port: 5000},
			rendered: "udp://239.1.2.3:5000",
		},
		{
			what:     "rtp",
			declared: config.Address{Transport: "rtp", Host: "127.0.0.1", Port: 5002},
			rendered: "rtp://127.0.0.1:5002",
		},
		{
			// A listener-mode SRT input has no host and no port at all: the
			// streamid is the whole of what routes a connection to it.
			what:     "srt in listener mode",
			declared: config.Address{Transport: "srt", Mode: "listener", StreamID: "ladder/hi"},
			rendered: "srt://ladder/hi",
		},
		{
			// A caller-mode one does dial out, so it has both.
			what:     "srt in caller mode",
			declared: config.Address{Transport: "srt", Mode: "caller", Host: "10.0.0.9", Port: 6000},
			rendered: "srt://10.0.0.9:6000",
		},
		{
			// The app and never the stream key, which is a #SecretRef this
			// struct does not carry (OPS-5).
			what:     "ertmp",
			declared: config.Address{Transport: "ertmp", App: "ladder"},
			rendered: "ertmp://ladder",
		},
		{
			what:     "cmaf-ingest",
			declared: config.Address{Transport: "cmaf-ingest", Path: "/ladder"},
			rendered: "cmaf-ingest:///ladder",
		},
	} {
		t.Run(want.what, func(t *testing.T) {
			got := address(want.declared)
			if got != want.rendered {
				t.Errorf("address(%s) = %q, want %q", want.what, got, want.rendered)
			}
			// The negative, which is the whole finding: a routing-key transport
			// that fell through to host:port renders ":0", and an operator
			// cannot find ":0" in their document.
			if strings.Contains(got, ":0") {
				t.Errorf("address(%s) = %q, which names a port nobody declared", want.what, got)
			}

			// And it reaches the message the operator actually reads.
			defect := absentInputs([]trackSpec{
				{id: "v720", input: "hi", address: got},
			}, 10*time.Second)
			if !strings.Contains(defect.Error(), want.rendered) {
				t.Errorf("the start-deadline defect says %q, want it to name %q",
					defect.Error(), want.rendered)
			}
		})
	}
}

// TestEveryDeclaredInputDescribesItselfAndNamesNoCredential is what /api/streams
// renders an input from (#166).
//
// The positive is that every declared input answers, on every transport,
// including the two that meter no arrival rate and were therefore absent from
// that body entirely — the description comes from the declaration and not from a
// reading, so it is there before the first byte and after the last one.
//
// The negative is OPS-5, and it is asserted against the *values* rather than
// against the refs: the document below declares an SRT passphrase and an eRTMP
// stream key, and neither the reference nor anything resolved from it may appear
// in a rendering that reaches a log line and a control-plane body.
func TestEveryDeclaredInputDescribesItselfAndNamesNoCredential(t *testing.T) {
	t.Parallel()
	const passphrase, streamKey = "a-passphrase-of-at-least-ten-characters", "a-stream-key"
	const pathToken = "a-path-token"

	cfg := config.ChannelConfig{Inputs: map[string]config.Input{
		"a-multicast": {Address: config.Address{Transport: "udp", Host: "239.1.2.3", Port: 5000}},
		"a-rtp":       {Address: config.Address{Transport: "rtp", Host: "239.1.2.4", Port: 5004}},
		"b-srt": {Address: config.Address{
			Transport: "srt", Mode: "listener", StreamID: "ladder/hi",
			PassphraseRef: &config.SecretRef{File: "/run/secrets/" + passphrase},
		}},
		"c-rtmp": {Address: config.Address{
			Transport: "ertmp", App: "live",
			StreamKeyRef: &config.SecretRef{Env: "RTMP_" + streamKey},
		}},
		"d-cmaf": {Address: config.Address{Transport: "cmaf-ingest", Path: "/live/ch-a"}},
		// An origin's token rides in the query or the path, so the master is
		// rendered as its host alone (#1248, the user's D-2538-1 on #2538), its
		// port kept.
		"e-pull": {Address: config.Address{
			Transport: "hls-pull", URL: "https://origin.example/live/" + pathToken + "/master.m3u8?token=" + streamKey,
		}},
		"f-pull": {Address: config.Address{
			Transport: "hls-pull", URL: "http://origin.example:8080/" + pathToken + "/master.m3u8",
		}},
	}}

	described := DescribeInputs(cfg)
	if len(described) != 7 {
		t.Fatalf("seven declared inputs described %d of themselves: %+v", len(described), described)
	}

	want := map[string]struct {
		transport, endpoint string
		inherited           bool
	}{
		"a-multicast": {"udp", "udp://239.1.2.3:5000", false},
		"a-rtp":       {"rtp", "rtp://239.1.2.4:5004", false},
		"b-srt":       {"srt", "srt://ladder/hi", false},
		"c-rtmp":      {"ertmp", "ertmp://live", false},
		// False on the CMAF-Ingest input too, and that is the assertion rather
		// than an oversight: this document declares no anchorSource, so the
		// channel is on the arrival-time anchor and its timing stage estimates
		// the grid for every input it has, whichever door the bytes came
		// through. The transports do not differ here; the anchor does, and this
		// document declares none (#248). The channel that declares one is
		// TestAnInputSaysWhetherItsChannelReadsTheGridOrEstimatesIt's subject.
		"d-cmaf": {"cmaf-ingest", "cmaf-ingest:///live/ch-a", false},
		"e-pull": {"hls-pull", "hls-pull://origin.example", false},
		"f-pull": {"hls-pull", "hls-pull://origin.example:8080", false},
	}
	for _, input := range described {
		expected, declared := want[input.Name]
		if !declared {
			t.Errorf("an input called %q was described and never declared", input.Name)
			continue
		}
		if input.Transport != expected.transport || input.Endpoint != expected.endpoint {
			t.Errorf("%s describes itself as %s on %q, want %s on %q",
				input.Name, input.Transport, input.Endpoint, expected.transport, expected.endpoint)
		}
		if input.TimelineInherited != expected.inherited {
			t.Errorf("%s reports timelineInherited=%t on %s, want %t",
				input.Name, input.TimelineInherited, input.Transport, expected.inherited)
		}
		for _, secret := range []string{passphrase, streamKey, pathToken} {
			if strings.Contains(input.Endpoint, secret) {
				t.Errorf("%s renders %q, which carries a credential (OPS-5)", input.Name, input.Endpoint)
			}
		}
	}

	// In the order the document's names sort in, which is the order the body
	// lists them in: a reader comparing two nodes' answers compares two lists,
	// not two sets.
	for i := 1; i < len(described); i++ {
		if described[i-1].Name >= described[i].Name {
			t.Errorf("the descriptions are out of order: %q before %q",
				described[i-1].Name, described[i].Name)
		}
	}
}

// An input's `timeline_inherited` is its channel's anchor, not its own
// transport. This is #248.
//
// The two configurations behave completely differently and the operator surface
// used to describe only one of them. On the inherited anchor the grid position
// is the fragment's own tfdt over d, so `drift` judges nothing and `place`'s
// plausibility clamp is off entirely (internal/timing's stage.go, and
// docs/runbook.md's "What it means on a channel whose anchor is the encoder's
// own timeline"). On the arrival-time anchor — the default, and what every
// document here but the second and third declares — the clamp is on and drift is
// judged. Reading the transport's name said "inherited" about the first kind of
// channel and the second alike, which is what sent #233's investigation to the
// wrong stage.
//
// Each document is loaded rather than hand-built, because two of the three cases
// are claims about what an operator can actually write: that the default really
// is the arrival-time anchor, and that the inherited anchor really is reachable
// on a transport other than CMAF-Ingest. Nothing in config.Load ties the anchor
// to a door — checkTransports refuses an unimplemented transport and
// checkChannels refuses an inherited channel that did not declare its format,
// and neither relates the two — so the third document is a document a node will
// run, and the transport check got it wrong in the opposite direction.
func TestAnInputSaysWhetherItsChannelReadsTheGridOrEstimatesIt(t *testing.T) {
	t.Parallel()
	const arrivalCMAF = `
channels: news: inputs: contribution: {
	address: {transport: "cmaf-ingest", path: "/live/news"}
	tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
}
`
	const inheritedCMAF = `
channels: news: {
	anchorSource: "cmaf-ingest-tfdt"
	frameRate:    "25"
	inputs: contribution: {
		address: {transport: "cmaf-ingest", path: "/live/news"}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 2},
		]
	}
}
`
	const inheritedSRT = `
channels: news: {
	anchorSource: "cmaf-ingest-tfdt"
	frameRate:    "25"
	inputs: contribution: {
		address: {transport: "srt", mode: "listener", streamid: "news/contribution"}
		tracks: [
			{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720"},
			{name: "a-main", kind: "audio", bandwidth: 128_000, channels: 2},
		]
	}
}
`
	// hls-pull on its own anchor and on arrival (ADR-0015, #1248): the PDT
	// anchor is the second inherited one, and inheritedTimeline says so.
	pulled := func(anchor string) string {
		return `
channels: news: {
	anchorSource: "` + anchor + `"
	frameRate:    "25"
	inputs: contribution: {
		address: {transport: "hls-pull", url: "https://origin.example/master.m3u8"}
		tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000, resolution: "1280x720", rendition: "720"}]
	}
}
`
	}
	for _, want := range []struct {
		what      string
		document  string
		transport string
		inherited bool
	}{
		{"an hls-pull input on a channel anchored on its playlist's PDT",
			pulled("hls-program-date-time"), "hls-pull", true},
		{"an hls-pull input on a channel anchored on arrival",
			pulled("arrival-time"), "hls-pull", false},
		// The defect itself: the door that can carry a timeline, on a channel
		// that did not ask for it.
		{"a cmaf-ingest input on a channel declaring no anchorSource",
			arrivalCMAF, "cmaf-ingest", false},
		{"a cmaf-ingest input on a channel anchored on the encoder's timeline",
			inheritedCMAF, "cmaf-ingest", true},
		// The same mislabel in the other direction, and reachable: the anchor is
		// a channel's declaration and no rule ties it to a door.
		{"an srt input on a channel anchored on the encoder's timeline",
			inheritedSRT, "srt", true},
	} {
		t.Run(want.what, func(t *testing.T) {
			// Both doors, since an input whose door is undeclared is refused (#776).
			const doors = "listeners: {srt: {host: \"127.0.0.1\", port: 6000}, " +
				"cmafIngest: {host: \"127.0.0.1\", port: 9000}}\n"
			cfg, err := config.Load(config.FromBytes("config.cue", []byte(doors+want.document)))
			if err != nil {
				t.Fatalf("loading %s: %v", want.what, err)
			}
			described := DescribeInputs(cfg.Channels["news"])
			if len(described) != 1 {
				t.Fatalf("one declared input described %d of themselves: %+v", len(described), described)
			}
			input := described[0]
			if input.Transport != want.transport {
				t.Fatalf("the input describes itself as %s, want %s — the case under test is not "+
					"the one the document declares", input.Transport, want.transport)
			}
			if input.TimelineInherited != want.inherited {
				t.Errorf("%s reports timelineInherited=%t, want %t: it is the channel's "+
					"anchorSource %q that decides whether this node reads the grid or estimates "+
					"it, not the %s door the bytes arrive through (#248)",
					want.what, input.TimelineInherited, want.inherited,
					cfg.Channels["news"].AnchorSource, input.Transport)
			}
		})
	}
}

// TestAPairedTracksStartDeadlineDefectNamesEveryLegActiveFirst is #2754 on the
// shipped examples/redundant-inputs.cue with neither leg delivering. A track a
// standby redeclares was waited on at two addresses, and the defect named only
// the input that sorts first: backup at :5001, never the active main at :5000,
// which is where an operator looks first. It names both now, the active first.
//
// The unpaired arm is the message every other channel reads, held to the byte.
func TestAPairedTracksStartDeadlineDefectNamesEveryLegActiveFirst(t *testing.T) {
	t.Parallel()
	cfg, err := config.Load(config.FromFile("../../examples/redundant-inputs.cue"))
	if err != nil {
		t.Fatalf("loading examples/redundant-inputs.cue: %v", err)
	}
	tracks := declaredTracks(cfg.Channels["backup-fed"])
	if len(tracks) == 0 {
		t.Fatal("examples/redundant-inputs.cue declared no tracks on backup-fed")
	}

	reasons := strings.Split(absentInputs(tracks, 10*time.Second).Error(), "; ")
	if len(reasons) != len(tracks) {
		t.Fatalf("%d declared tracks gave %d reasons: %q", len(tracks), len(reasons), reasons)
	}
	for _, reason := range reasons {
		active := strings.Index(reason, "input main")
		standby := strings.Index(reason, "input backup")
		if active < 0 || standby < 0 ||
			!strings.Contains(reason, "udp://127.0.0.1:5000") || !strings.Contains(reason, "udp://127.0.0.1:5001") {
			t.Errorf("the reason %q does not name both legs it waited on, main at udp://127.0.0.1:5000 "+
				"and backup at udp://127.0.0.1:5001", reason)
			continue
		}
		if standby < active {
			t.Errorf("the reason %q names the standby before the active", reason)
		}
	}

	// Two standbys, both sorting before their active: the active leads and the
	// standbys follow in name order. A standby is said to have given nothing in
	// time, never nothing at all: one that delivered is switched to a lossTimeout
	// after its first unit and describes a track at its next IDR, and either can
	// fall past the grace.
	threeLegs := declaredTracks(loadedChannel(t, `
channels: "ch-a": inputs: {
	"a-spare": {role: "standby", address: {transport: "udp", host: "127.0.0.1", port: 5001}, tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]}
	"b-backup": {role: "standby", address: {transport: "udp", host: "127.0.0.1", port: 5002}, tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]}
	main: {role: "active", address: {transport: "udp", host: "127.0.0.1", port: 5000}, tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]}
}
`))
	if got, want := absentInputs(threeLegs, 10*time.Second).Error(),
		"track v720 on input main: no input at udp://127.0.0.1:5000 after 10s, nor in time from "+
			"standby input a-spare at udp://127.0.0.1:5001 or standby input b-backup at udp://127.0.0.1:5002"; got != want {
		t.Errorf("a track on an active and two standbys is rejected with %q, want %q", got, want)
	}

	unpaired := absentInputs([]trackSpec{{id: "v720", input: "hi", address: "udp://239.1.2.3:5000"}}, 10*time.Second)
	if want := "track v720 on input hi: no input at udp://239.1.2.3:5000 after 10s"; unpaired.Error() != want {
		t.Errorf("an unpaired track's defect says %q, want %q", unpaired, want)
	}
}
