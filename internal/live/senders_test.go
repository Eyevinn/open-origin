package live

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// The sender axis (dev-273): every scenario a transport supports runs with every
// sender that can carry that transport, and each cell is either measured or
// named impossible — the transport matrix's own rule, extended from
// transports to senders.
//
// **Why senders are a parameter at all.** Every arm used to run the one ffmpeg
// command, so the lanes were fitted to one encoder's habits: ffmpeg's restart
// replays the timestamps it began on, it sends no fourCcList, its dash muxer
// posts one fragment at a time. A different sender takes different paths
// through the node — GStreamer's audio reaches the node first on every SRT
// return and ffmpeg's never does, and dev-268's stuck-DEGRADED case showed with
// ffmpeg alone — so a sender picked per scenario would have missed one of the
// two. No sender is tied to a scenario; a hole in this table is visible, and
// an absent sender is not.
//
// **The senders.** ffmpeg and GStreamer encode colour bars and a sine live, on
// the same media shape every arm declares (25 fps, a key frame every segment,
// mono AAC). tsduck encodes nothing: it paces a long transport stream that
// `make live-senders` generates with ffmpeg once, so its cells test tsduck's
// UDP, RTP and SRT sending and pacing with another encoder's content, and a
// tsduck restart replays the file from its start the way an encoder that
// restarts on its own first timestamps does.
//
// ffmpeg-bframes is ffmpeg with that file's encode — libx264 with B-frames,
// has_b_frames=2 — in place of the zero-latency one (dev-297). ffmpeg's and
// GStreamer's live encoders never reorder, so before it the only B-frame
// content in the matrix was tsduck's, which reaches neither eRTMP nor
// CMAF-Ingest; a reordered feed's positions decode ahead of d·N, and every
// seam slate shares with them is where that shows.
//
// This file is the part of the axis that needs no node: which senders a run
// asks for, and which cells are impossible and why. senders_live_test.go
// starts them.

// matrixSenders is every sender in scope, in the order a cell's subtests run.
// OBS and GPAC are out of scope for now (dev-273).
var matrixSenders = []string{"ffmpeg", "gstreamer", "tsduck", bframeSender}

// bframeSender is ffmpeg with a B-frame encode (senders_live_test.go).
const bframeSender = "ffmpeg-bframes"

// sendersVar is the environment variable that selects the senders a run
// uses. Unset is ffmpeg and ffmpeg-bframes, which is what plain `make live`
// runs: the B-frame sender doubles the matrix's ffmpeg cells, measured at about
// two minutes of a four-way parallel run (dev-297), and a seam only a reordered
// feed shows is the kind of regression the default suite is for. `make
// live-senders` sets all four.
const sendersVar = "LIVE_SENDERS"

// senderRepeatsVar is how many times the scenarios whose findings are
// occasional run each cell. Only the loss and the encoder-restart scenarios
// read it: dev-271's seam overlap showed about one run in ten, so a single pass
// of those two would be a coin toss rather than a measurement. It is per
// scenario and never per sender, for the axis's own rule.
const senderRepeatsVar = "LIVE_SENDER_REPEATS"

// requestedSenders parses the sendersVar value: a comma-separated subset of
// matrixSenders, empty meaning ffmpeg and ffmpeg-bframes.
func requestedSenders(value string) ([]string, error) {
	if strings.TrimSpace(value) == "" {
		return []string{"ffmpeg", bframeSender}, nil
	}
	var out []string
	for _, name := range strings.Split(value, ",") {
		name = strings.TrimSpace(name)
		if !slices.Contains(matrixSenders, name) {
			return nil, fmt.Errorf("%s names %q, and the senders are %v", sendersVar, name, matrixSenders)
		}
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out, nil
}

// cellShape is what a cell asks of its sender, beyond the transport it is on.
type cellShape struct {
	transport, framing string

	// placesTimeline is a restart that must begin a chosen distance behind
	// where the first run ended (dev-269's replay arms), which only a sender whose
	// timeline the rig can move is able to do.
	placesTimeline bool

	// replaysCapture is a cell whose sender sends a committed capture's own
	// coded bytes instead of encoding colour bars: the colour lane (dev-366),
	// whose subject is what one particular encoder wrote into its VUI and SEI.
	replaysCapture bool

	// hevc is a cell whose video is HEVC, which on eRTMP is a different wire
	// form from AVC's: the Enhanced RTMP FourCC path rather than legacy FLV.
	hevc bool
}

// tsfeedSender is test/tsfeed, this suite's own paced feeder. It is not on the
// axis, because it encodes nothing and so has no cell of its own in the
// transport matrix; a replay cell runs it as well as every sender that is, on
// cmafposter's precedent (forEachSender).
const tsfeedSender = "tsfeed"

// replaySenders is who a replay cell runs with: every sender on the axis, or
// the subset sendersVar names, and tsfeed.
//
// Every sender and not plain `make live`'s ffmpeg pair, and that is the axis's
// own rule applied to a cost it does not have here. The pair exists because an
// encoding sender doubles a matrix of cells; a replay encodes nothing, and
// `make live-senders` runs the transport matrix alone, so a replay lane that
// waited for the variable would never meet GStreamer or tsduck in any target.
// A sender that is not installed is still a skip that names what is missing.
func replaySenders(value string) ([]string, error) {
	senders := slices.Clone(matrixSenders)
	if strings.TrimSpace(value) != "" {
		requested, err := requestedSenders(value)
		if err != nil {
			return nil, err
		}
		senders = requested
	}
	return append(senders, tsfeedSender), nil
}

// senderCannot is the table of impossible cells: why sender cannot carry a
// cell of this shape, or "" when it can. Every reason is a fact about the
// sender, measured on 2026-09-23 (dev-273), and not a choice about which
// scenarios it deserves.
func senderCannot(sender string, cell cellShape) string {
	switch sender {
	case bframeSender:
		if cell.replaysCapture {
			// Not a limit of the tool: ffmpeg-bframes replays a file exactly as
			// ffmpeg does. What it adds is its encode, and a replay has none,
			// so its cell would be ffmpeg's cell run twice under two names.
			return "ffmpeg-bframes differs from ffmpeg only in its encode, and a replayed capture is not encoded: the cell is ffmpeg's"
		}
	case tsfeedSender:
		// Not on the axis, so the grid never asks; a replay cell does.
		if cell.transport != "udp" {
			return "test/tsfeed sends transport stream datagrams over UDP, raw or behind RTP, and nothing else"
		}
	case "gstreamer":
		switch {
		case cell.transport == "cmaf-ingest":
			return "GStreamer has no DASH-IF CMAF-Ingest client"
		case cell.transport == "ertmp" && cell.hevc:
			// Measured on 1.28.4 (dev-273, and again for dev-381 on the HDR
			// capture): eflvmux takes video/x-h265 and writes tags whose first
			// byte is 0x18, with no extended-header bit, no FourCC and no
			// hvcC, which ffprobe reads as H.263.
			return "GStreamer's HEVC over FLV is not Enhanced RTMP: eflvmux writes no extended header, FourCC or hvcC"
		case cell.placesTimeline:
			// Measured on 1.28.4: mpegtsmux begins every run at PTS 3600 s, and
			// neither the sources' timestamp-offset nor the muxer's
			// start-time-selection=set moves it. A restart therefore replays
			// the timestamps it began on, as ffmpeg's does, and the unplaced
			// restart arm is that cell.
			return "a GStreamer transport stream begins at PTS 3600 s on every run and nothing the rig sets moves it"
		}
	case "tsduck":
		switch {
		case cell.transport == "ertmp":
			return "tsduck is not an RTMP sender"
		case cell.transport == "cmaf-ingest":
			return "tsduck is not a CMAF-Ingest sender"
		case cell.placesTimeline:
			// Measured 2026-09-23: tsduck paces a file, and a file started
			// part-way begins mid-GOP, so the restart's first decodable
			// picture is the next key frame rather than the chosen point. On
			// a 2 s GOP the step back came out at about zero, and the node
			// rightly read it as a continuation.
			return "tsduck started part-way into its file begins mid-GOP, so the step back cannot be placed"
		}
	}
	return ""
}

// senderRepeats is how many times an occasional-finding scenario runs a cell.
func senderRepeats(value string) (int, error) {
	if strings.TrimSpace(value) == "" {
		return 1, nil
	}
	var n int
	if _, err := fmt.Sscanf(value, "%d", &n); err != nil || n < 1 {
		return 0, fmt.Errorf("%s = %q, want a whole number of at least 1", senderRepeatsVar, value)
	}
	return n, nil
}

// TestTheSenderAxisIsFfmpegUnlessAskedAndRefusesAnUnknownSender pins the one
// property plain `make live` depends on: an unset variable is ffmpeg, with and
// without B-frames (dev-297), so the default suite runs the arms it ran before the
// axis and their B-frame twins.
func TestTheSenderAxisIsFfmpegUnlessAskedAndRefusesAnUnknownSender(t *testing.T) {
	if got, err := requestedSenders(""); err != nil || !slices.Equal(got, []string{"ffmpeg", bframeSender}) {
		t.Fatalf("an unset %s gave %v (%v), want ffmpeg and %s", sendersVar, got, err, bframeSender)
	}
	if got, err := requestedSenders("tsduck, ffmpeg,tsduck"); err != nil || !slices.Equal(got, []string{"tsduck", "ffmpeg"}) {
		t.Fatalf("got %v (%v), want tsduck and ffmpeg once each, in the order asked", got, err)
	}
	if _, err := requestedSenders("obs"); err == nil {
		t.Fatal("an unknown sender was accepted; a typo would silently run a smaller grid")
	}
	if n, err := senderRepeats(""); err != nil || n != 1 {
		t.Fatalf("an unset %s gave %d (%v), want 1", senderRepeatsVar, n, err)
	}
	if _, err := senderRepeats("0"); err == nil {
		t.Fatal("zero repeats was accepted, which would run nothing and pass")
	}
}

// TestEveryImpossibleCellIsNamed is the grid the issue writes down, as the
// table's own output: nine sender-transport pairs, twelve with RTP on the UDP
// row, and every other pair refused with a reason — plus ffmpeg-bframes on
// every row ffmpeg carries.
func TestEveryImpossibleCellIsNamed(t *testing.T) {
	carried := map[string][]string{}
	for _, transport := range matrixTransports {
		for _, framing := range matrixFramings(transport) {
			for _, sender := range matrixSenders {
				if senderCannot(sender, cellShape{transport: transport, framing: framing}) == "" {
					row := addressTransport(transport, framing)
					carried[row] = append(carried[row], sender)
				}
			}
		}
	}
	want := map[string][]string{
		"udp":         {"ffmpeg", "gstreamer", "tsduck", bframeSender},
		"rtp":         {"ffmpeg", "gstreamer", "tsduck", bframeSender},
		"srt":         {"ffmpeg", "gstreamer", "tsduck", bframeSender},
		"ertmp":       {"ffmpeg", "gstreamer", bframeSender},
		"cmaf-ingest": {"ffmpeg", bframeSender},
	}
	pairs := 0
	for row, senders := range want {
		pairs += len(senders)
		if !slices.Equal(carried[row], senders) {
			t.Errorf("%s is carried by %v, want %v", row, carried[row], senders)
		}
	}
	if pairs != 17 {
		t.Fatalf("the grid has %d pairs, want 17", pairs)
	}
	if reason := senderCannot("ffmpeg", cellShape{transport: "udp", placesTimeline: true}); reason != "" {
		t.Fatalf("ffmpeg cannot place a timeline (%s), and the replay arms were written for it", reason)
	}
}

// TestAReplayCellRunsEverySenderThatCanSendAFile is the colour lane's rows of
// the grid (dev-366, dev-381): an HEVC capture replayed over UDP is carried by every
// sender on the axis and by tsfeed, whatever plain `make live` runs elsewhere;
// over eRTMP and CMAF-Ingest by ffmpeg alone, which is dev-273's two accepted
// limits; and every sender left out of a row is named with its reason.
func TestAReplayCellRunsEverySenderThatCanSendAFile(t *testing.T) {
	all, err := replaySenders("")
	if err != nil || !slices.Equal(all, []string{"ffmpeg", "gstreamer", "tsduck", bframeSender, tsfeedSender}) {
		t.Fatalf("an unset %s gave %v (%v), want every sender on the axis and tsfeed", sendersVar, all, err)
	}
	if narrowed, err := replaySenders("tsduck"); err != nil || !slices.Equal(narrowed, []string{"tsduck", tsfeedSender}) {
		t.Fatalf("got %v (%v), want the named sender and tsfeed", narrowed, err)
	}
	if _, err := replaySenders("obs"); err == nil {
		t.Fatal("an unknown sender was accepted for a replay cell")
	}
	for transport, carriers := range map[string][]string{
		"udp":         {"ffmpeg", "gstreamer", "tsduck", tsfeedSender},
		"ertmp":       {"ffmpeg"},
		"cmaf-ingest": {"ffmpeg"},
	} {
		replay := cellShape{transport: transport, framing: "ts", replaysCapture: true, hevc: true}
		for _, sender := range all {
			reason := senderCannot(sender, replay)
			if (reason == "") != slices.Contains(carriers, sender) {
				t.Errorf("%s on a %s replay cell: reason %q; the row is carried by %v", sender, transport, reason, carriers)
			}
		}
	}
}
