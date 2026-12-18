package demux

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The cross-phase check. internal/channel's golden unit stream was derived offline
// from the committed transport-stream capture by an independent route — ffmpeg
// stream-copied the capture into a fragmented mp4 and mp4ff read the access units
// back out — and this test derives the same stream from the same capture through
// the demuxer this phase adds.
//
// That is the point of having two routes. If this test and the trunk's tests both
// ran on units this demuxer produced, "the demux is correct" and "the trunk is
// correct" would be one claim judged by one piece of code. Here the expectation
// comes from ffmpeg and mp4ff, so a payload that differs by one byte, a missing
// access unit, or a timestamp off by one tick fails a line.
//
// The capture and the golden are read from internal/channel/testdata rather than
// copied here. A second copy of a 1 MB fixture is a second thing to keep in step,
// and the whole value of this test is that there is exactly one expectation.
//
// assertCaptureMatchesGolden reads and compares the golden's bytes itself rather
// than calling internal/testgolden.Assert, and reports the first line that
// differs instead of a whole-file diff — this golden is 400-odd lines, so the
// first divergence is the one that says what went wrong, and everything after it
// is a consequence. This is the one sanctioned internal/testgolden bypass in the
// tree, made for that reporting shape rather than to avoid the package.

const (
	capturePath     = "../channel/testdata/capture.ts"
	goldenPath      = "../channel/testdata/units.golden"
	monoCapturePath = "../channel/testdata/capture-mono.ts"
	monoGoldenPath  = "../channel/testdata/units-mono.golden"

	// sourceTimescale is the 90 kHz clock the golden states its timestamps in,
	// which is the clock every MPEG-2 TS timestamp is counted in.
	sourceTimescale = 90000

	videoTrack = api.TrackID("v720")
	audioTrack = api.TrackID("a-main")
)

func TestTheDemuxReproducesThePhaseOneGoldenUnitStream(t *testing.T) {
	assertCaptureMatchesGolden(t, capturePath, goldenPath)
}

// Fixture claim: mono-aac.
func TestTheMonoCaptureKeepsOneChannelThroughThePipeline(t *testing.T) {
	units := assertCaptureMatchesGolden(t, monoCapturePath, monoGoldenPath)
	var audioSets *api.ParamSets
	for _, unit := range units {
		if unit.TrackID == audioTrack && unit.ParamSets != nil {
			audioSets = unit.ParamSets
			break
		}
	}
	if audioSets == nil || len(audioSets.Records) == 0 {
		t.Fatal("the mono capture produced no AAC AudioSpecificConfig")
	}
	config, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(audioSets.Records[0]))
	if err != nil {
		t.Fatalf("decoding the capture's AudioSpecificConfig: %v", err)
	}
	if got := config.ChannelConfiguration; got != 1 {
		t.Fatalf("the demuxed AudioSpecificConfig declares %d channels, want 1", got)
	}

	initBytes, err := packager.InitSegment(packager.TrackSpec{
		ID: audioTrack, Kind: paramsets.KindAudio, Timescale: timing.AudioTimescale, ParamSets: *audioSets,
	})
	if err != nil {
		t.Fatalf("packaging the mono init: %v", err)
	}
	parsed, err := mp4.DecodeFile(bytes.NewReader(initBytes))
	if err != nil {
		t.Fatalf("reading the packaged mono init: %v", err)
	}
	stsd := parsed.Init.Moov.Traks[0].Mdia.Minf.Stbl.Stsd
	if stsd.Mp4a == nil || stsd.Mp4a.Esds == nil {
		t.Fatal("the packaged mono init has no mp4a/esds description")
	}
	if got := stsd.Mp4a.ChannelCount; got != 1 {
		t.Errorf("the packaged mp4a declares %d channels, want 1", got)
	}
	esdsConfig, err := aac.DecodeAudioSpecificConfig(bytes.NewReader(stsd.Mp4a.Esds.DecConfigDescriptor.DecSpecificInfo.DecConfig))
	if err != nil {
		t.Fatalf("decoding the packaged esds AudioSpecificConfig: %v", err)
	}
	if got := esdsConfig.ChannelConfiguration; got != 1 {
		t.Errorf("the packaged esds declares %d channels, want 1", got)
	}
}

func assertCaptureMatchesGolden(t *testing.T, capture, golden string) []api.MediaUnit {
	t.Helper()
	units := demuxCapture(t, readCaptureAt(t, capture))

	got := renderGolden(t, capture, units)
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("reading %s: %v", golden, err)
	}

	if string(got) == string(want) {
		return units
	}

	// The golden is 400-odd lines, so the report is the first divergence rather
	// than a whole-file diff: the first line that differs is the one that says
	// what went wrong, and the rest are consequences of it.
	gotLines, wantLines := strings.Split(string(got), "\n"), strings.Split(string(want), "\n")
	for i := range max(len(gotLines), len(wantLines)) {
		gotLine, wantLine := lineAt(gotLines, i), lineAt(wantLines, i)
		if gotLine == wantLine {
			continue
		}
		t.Fatalf("the demuxed capture is not the golden unit stream.\nfirst difference at line %d of %d/%d\n"+
			" demux:  %s\n golden: %s",
			i+1, len(gotLines), len(wantLines), gotLine, wantLine)
	}
	return units
}

// TestAMidStreamJoinLocksOnTheRepeatedProgramInformation starts reading in the
// middle of the capture, which is what a receiver joining a multicast group does.
// The baseline feed repeats its PSI every hundred milliseconds precisely so this
// works, and the assertion is that it does: both declared tracks produce access
// units, and the first one produced carries its parameter sets.
func TestAMidStreamJoinLocksOnTheRepeatedProgramInformation(t *testing.T) {
	packets := readCaptureAt(t, capturePath)
	if len(packets) < 2000 {
		t.Fatalf("the capture has only %d packets; a mid-stream join needs more", len(packets))
	}

	// A third of the way in, and deliberately not on a PSI packet: the join has to
	// find the next PAT rather than start on one.
	joined := demuxCapture(t, packets[len(packets)/3:])
	if len(joined) == 0 {
		t.Fatal("a mid-stream join produced no access units at all")
	}

	firstOf := map[api.TrackID]api.MediaUnit{}
	for _, unit := range joined {
		if _, seen := firstOf[unit.TrackID]; !seen {
			firstOf[unit.TrackID] = unit
		}
	}
	for _, track := range []api.TrackID{videoTrack, audioTrack} {
		first, produced := firstOf[track]
		if !produced {
			t.Fatalf("track %s produced nothing after a mid-stream join", track)
		}
		if first.ParamSets == nil {
			t.Errorf("track %s's first unit after a mid-stream join carries no parameter sets, "+
				"so the Configuration would be undescribable", track)
		}
	}

	// And the join is a join, not a restart: it must produce fewer units than the
	// whole capture does, or it never actually skipped anything.
	if whole := demuxCapture(t, packets); len(joined) >= len(whole) {
		t.Errorf("a join a third of the way in produced %d units against %d for the whole capture",
			len(joined), len(whole))
	}
}

// demuxCapture feeds every packet and returns the access units in the order the
// golden states them: by decode time, with a name breaking a tie.
//
// The timestamps are restated relative to each track's own first decode time,
// because that is what the golden's derivation did — each elementary stream was
// remuxed on its own, so each one's timestamps were normalized to its own zero.
// The transport's absolute values are what the demuxer emits and what the anchoring
// stage consumes; normalizing here is the coordinate change between the two
// derivations and nothing more.
func demuxCapture(t *testing.T, packets [][]byte) []api.MediaUnit {
	t.Helper()

	session, err := New(Options{
		Input: "capture",
		Tracks: []TrackBinding{
			{ID: videoTrack, Kind: KindVideo},
			{ID: audioTrack, Kind: KindAudio},
		},
	})
	if err != nil {
		t.Fatalf("building the session: %v", err)
	}

	// The arrival instant is fixed. The golden derives its arrival offsets from
	// decode times, so a wall clock in this loop would be a second source of
	// truth for a number the fixture already fixes.
	arrival := time.Unix(0, 0).UTC()

	var units []api.MediaUnit
	for i, pkt := range packets {
		if err := session.Feed(pkt, arrival, &units); err != nil {
			t.Fatalf("feeding packet %d of %d: %v", i, len(packets), err)
		}
	}
	if err := session.Flush(&units); err != nil {
		t.Fatalf("flushing: %v", err)
	}
	return normalize(units)
}

func normalize(units []api.MediaUnit) []api.MediaUnit {
	base := map[api.TrackID]int64{}
	for _, unit := range units {
		if _, known := base[unit.TrackID]; !known {
			base[unit.TrackID] = unit.DTS
		}
	}
	out := make([]api.MediaUnit, 0, len(units))
	for _, unit := range units {
		unit.PTS -= base[unit.TrackID]
		unit.DTS -= base[unit.TrackID]
		out = append(out, unit)
	}
	slices.SortStableFunc(out, func(a, b api.MediaUnit) int {
		if a.DTS != b.DTS {
			return int(a.DTS - b.DTS)
		}
		return strings.Compare(string(a.TrackID), string(b.TrackID))
	})
	return out
}

// renderGolden writes the same text internal/channel's gen.go writes.
//
// The format is duplicated rather than shared, because sharing it would mean
// importing a //go:build ignore program or exporting a renderer from a package
// under test — and the duplication is what a reviewer diffing the two files can
// see. The digest is what makes the comparison worth anything: the payload bytes
// are compared without either file having to carry a megabyte of them.
func renderGolden(t *testing.T, capture string, units []api.MediaUnit) []byte {
	t.Helper()

	var out strings.Builder
	fmt.Fprintf(&out, "# derived from %s by gen.go — %d units, timestamps in %d Hz\n",
		filepath.Base(capture), len(units), sourceTimescale)
	out.WriteString("# n track pts dts arrival randomAccess paramsets payload\n")

	for i, unit := range units {
		sets := "-"
		if unit.ParamSets != nil {
			digests := make([]string, 0, len(unit.ParamSets.Records))
			for _, record := range unit.ParamSets.Records {
				digests = append(digests, fmt.Sprintf("%x", sha256.Sum256(record))[:12])
			}
			sets = string(unit.ParamSets.Codec) + ":" + strings.Join(digests, ",")
		}
		arrival := time.Duration(unit.DTS) * time.Second / sourceTimescale
		fmt.Fprintf(&out, "%4d %-8s %9d %9d %12s %-5t %s %6d %s\n",
			i, unit.TrackID, unit.PTS, unit.DTS, arrival, unit.RandomAccess,
			sets, len(unit.Payload), fmt.Sprintf("%x", sha256.Sum256(unit.Payload))[:16])
	}
	return []byte(out.String())
}

func readCaptureAt(t *testing.T, path string) [][]byte {
	t.Helper()

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v (it is committed; see docs/internal/ffmpeg-references.md)", path, err)
	}
	if len(raw)%PacketSize != 0 {
		t.Fatalf("%s is %d bytes, not a whole number of %d-byte packets", path, len(raw), PacketSize)
	}

	packets := make([][]byte, 0, len(raw)/PacketSize)
	for off := 0; off < len(raw); off += PacketSize {
		packets = append(packets, raw[off:off+PacketSize])
	}
	return packets
}

func lineAt(lines []string, i int) string {
	if i < len(lines) {
		return lines[i]
	}
	return "<past the end>"
}
