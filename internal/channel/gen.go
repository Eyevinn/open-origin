//go:build ignore

// gen.go derives the golden unit stream from the committed transport-stream
// capture, and checks the committed derivation against a fresh one.
//
//	go run gen.go            # rewrite testdata/units*.{fixture,golden}
//	go run gen.go -check     # fail if the committed files are not what the captures say
//
// It sits behind //go:build ignore for the reason pkg/api/gen.go does: a tool that
// produces a package's fixtures must not be able to become an import of the
// package it feeds. It also needs ffmpeg, which no test may.
//
// Why derive rather than invent. The units this produces are the input to the
// whole trunk — grid arithmetic, anchoring, packaging, the writer, the store, the
// timeline — so a hand-written stream would make every one of those tests a test
// against a stream whose only authority is that someone typed it. Deriving from a
// capture produced by the baseline command in docs/internal/ffmpeg-references.md buys a
// cross-phase check instead: this golden is the expectation the real demux must
// reproduce from the same capture, so "the demux is correct" and "the trunk is
// correct" are never judged by the same test.
//
// The capture itself is committed, and the command that made it is in
// docs/internal/ffmpeg-references.md. A test fixture derived from a command nobody else has
// is not reproducible.
//
// There are four captures. The second exists because of what the first one
// left uncovered. capture.ts is `-bf 0` — decode order is presentation order and
// every composition offset is zero — which was the right call for the fixture every
// trunk test runs first, and which also meant that for four phases *nothing* in this
// tree exercised picture reordering end to end. Three defects were found by
// something other than the suite because of it (timing.classify, timing.observeRate,
// and the packager's chunk boundary), the last of them by Apple's
// mediastreamvalidator. capture-bframes.ts is the same six seconds with `-bf 3
// -b_strategy 1`: adaptive B-frames, so the reorder depth varies within the clip
// rather than being one constant a fixture could accidentally satisfy. The third
// keeps the baseline video but uses mono AAC, so channel-count propagation is no
// longer tested only at the stereo value once hardcoded by the packager.
//
// capture-damaged.ts is the fourth and it is the only one that is not a fresh
// encode: it is capture.ts with three declared runs of video access units
// dropped by ffmpeg's noise bitstream filter, so the damage is a recorded
// command over a committed input rather than a mutation somebody typed into a
// test. It exists for GEN-8, whose whole subject is a segment whose media does
// not cover it, and the three runs are the three damage classes issue #8 names —
// a PTS gap inside a segment, a single dropped reference frame, and a truncated
// GOP that is also the trailing partial segment of ADR-0008's truncation
// boundary. One per grid position, because a capture that put two in one
// position would let a policy that handles only the first of them pass.
package main

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/gob"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/Eyevinn/mp4ff/aac"
	"github.com/Eyevinn/mp4ff/mp4"
)

// captures are the committed transport streams and the files each one derives.
// A capture joins the lane by being listed here and by having its command in
// docs/internal/ffmpeg-references.md; nothing else knows there are three.
var captures = []capture{
	{ts: "testdata/capture.ts", fixture: "testdata/units.fixture", golden: "testdata/units.golden"},
	{
		ts:      "testdata/capture-bframes.ts",
		fixture: "testdata/units-bframes.fixture",
		golden:  "testdata/units-bframes.golden",
	},
	{
		ts:      "testdata/capture-mono.ts",
		fixture: "testdata/units-mono.fixture",
		golden:  "testdata/units-mono.golden",
	},
	{
		ts:      "testdata/capture-damaged.ts",
		fixture: "testdata/units-damaged.fixture",
		golden:  "testdata/units-damaged.golden",
	},
}

// capture is one committed transport stream and the two files derived from it.
type capture struct {
	ts      string
	fixture string
	golden  string
}

const (
	// remuxFile is where the capture is stream-copied to so mp4ff can read its
	// access units. It is a working file and is never committed: the derivation is
	// TS in, units out, and an intermediate that lived in the tree would be a
	// third thing to keep in step.
	remuxFile = "testdata/remux.mp4"

	// adtsFile is the audio elementary stream, stream-copied out of the capture so
	// its first ADTS header can be read. Also a working file.
	adtsFile = "testdata/audio.aac"

	// sourceTimescale is the timescale the derived timestamps are stated in — the
	// 90 kHz clock every MPEG-2 TS timestamp is counted in, so the fixture says
	// what the transport said rather than what the intermediate container did.
	sourceTimescale = 90000

	// videoTrack and audioTrack are the names the fixture's tracks carry. They are
	// the names examples/single-track.cue declares, because a TrackID is a
	// storage-key component and a fixture that used different ones would exercise
	// paths the example never takes.
	videoTrack = "v720"
	audioTrack = "a-main"
)

func main() {
	check := flag.Bool("check", false, "verify the committed fixtures instead of rewriting them")
	flag.Parse()

	for _, c := range captures {
		if err := c.run(*check); err != nil {
			fmt.Fprintf(os.Stderr, "gen: %v\n", err)
			os.Exit(1)
		}
	}
}

// run derives one capture and either writes or verifies the two files it produces.
func (c capture) run(check bool) error {
	units, err := derive(c.ts)
	if err != nil {
		return err
	}

	fixture, err := encodeFixture(units)
	if err != nil {
		return err
	}
	golden := renderGolden(c.ts, units)

	if check {
		if err := verify(c.fixture, fixture); err != nil {
			return err
		}
		if err := verify(c.golden, golden); err != nil {
			return err
		}
		fmt.Printf("gen: %d units match the committed derivation of %s\n", len(units), c.ts)
		return nil
	}

	for path, body := range map[string][]byte{c.fixture: fixture, c.golden: golden} {
		if err := os.WriteFile(path, body, 0o644); err != nil {
			return fmt.Errorf("writing %s: %w", path, err)
		}
	}
	fmt.Printf("gen: wrote %d units to %s and %s\n", len(units), c.fixture, c.golden)
	return nil
}

// unit is one derived access unit. It mirrors api.MediaUnit minus the fields a
// fixture cannot state: the arrival instant is an offset, because the test that
// replays this chooses the wall clock it replays against.
type unit struct {
	Track string

	// PTS and DTS are the source's own, in sourceTimescale.
	PTS, DTS int64

	// ArrivalOffset is how long after the first unit this one arrived, derived
	// from its decode time so a replay is paced the way the transport was.
	ArrivalOffset time.Duration

	RandomAccess bool

	// Codec and ParamSets are set on the unit that opens a parameter-set epoch and
	// empty on every other one, which is exactly api.MediaUnit's rule.
	Codec     string
	ParamSets [][]byte

	// Payload is the access unit. AVC travels length-prefixed, the framing an
	// avcC with lengthSizeMinusOne=3 declares, because that is what the packager
	// writes into an mdat verbatim.
	Payload []byte
}

// derive stream-copies the capture into a fragmented mp4 and reads the access
// units out of it.
//
// The remux is a stream copy: no re-encode, so the bytes, the timestamps and the
// GOP structure are the capture's. What it buys is that mp4ff does the access-unit
// framing and the length-prefixing, which is the one piece of elementary-stream
// work this tool would otherwise have to duplicate — and duplicating it is the
// opposite of what the cross-phase check is for.
//
// Fragmented rather than progressive, because a fragment hands its samples over in
// one call with their absolute decode times already resolved. Walking stsc, stco
// and stsz to reconstruct the same thing is thirty lines of index arithmetic whose
// only purpose would be to be wrong once.
func derive(captureFile string) ([]unit, error) {
	if _, err := os.Stat(captureFile); err != nil {
		return nil, fmt.Errorf("the committed capture %s is missing: %w", captureFile, err)
	}

	var units []unit
	for _, stream := range []struct {
		selector string
		name     string
	}{
		{selector: "0:v:0", name: videoTrack},
		{selector: "0:a:0", name: audioTrack},
	} {
		streamUnits, err := deriveStream(captureFile, stream.selector, stream.name)
		if err != nil {
			return nil, err
		}
		units = append(units, streamUnits...)
	}

	if len(units) == 0 {
		return nil, fmt.Errorf("no access units were derived from %s", captureFile)
	}

	// Interleave by decode time, then by track name, so the fixture is one stream
	// in the order a transport would have delivered it and a tie is broken by a
	// name rather than by a map walk.
	slices.SortStableFunc(units, func(a, b unit) int {
		if a.DTS != b.DTS {
			return cmp.Compare(a.DTS, b.DTS)
		}
		return cmp.Compare(a.Track, b.Track)
	})

	// Each stream is remuxed on its own, so each one's timestamps are normalized to
	// its own zero and the A/V offset the transport carried is not preserved. For a
	// fixture that is the better starting point rather than a loss: both tracks
	// begin at the same instant, which is what a well-behaved encoder produces and
	// what PKG-6 requires of a ladder, so a test that finds them misaligned has
	// found a bug in the trunk rather than in the capture.
	base := units[0].DTS
	for i := range units {
		offset := units[i].DTS - base
		units[i].ArrivalOffset = time.Duration(offset) * time.Second / sourceTimescale
	}
	return units, nil
}

// deriveStream stream-copies one elementary stream into a single-track fragmented
// mp4 and reads its access units back.
//
// One track per remux, deliberately. A multi-track fragmented mp4 puts several
// traf boxes in one moof, and reading them apart is index work this tool has no
// reason to do — two ffmpeg passes cost a second and remove the whole class of
// mistake.
func deriveStream(captureFile, selector, name string) ([]unit, error) {
	remux := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-i", captureFile,
		"-map", selector, "-c", "copy",
		// ADTS carries its configuration in every frame's header and an mp4 sample
		// entry carries it once; the filter moves it, without touching a byte of
		// the coded audio.
		"-bsf:a", "aac_adtstoasc",
		"-movflags", "frag_every_frame+empty_moov+default_base_moof",
		"-f", "mp4", remuxFile)
	remux.Stderr = os.Stderr
	if err := remux.Run(); err != nil {
		return nil, fmt.Errorf("remuxing %s of %s: %w", selector, captureFile, err)
	}
	defer func() { _ = os.Remove(remuxFile) }()

	file, err := os.Open(remuxFile)
	if err != nil {
		return nil, fmt.Errorf("opening the remux: %w", err)
	}
	defer func() { _ = file.Close() }()

	parsed, err := mp4.DecodeFile(file)
	if err != nil {
		return nil, fmt.Errorf("decoding the remux: %w", err)
	}
	if parsed.Init == nil || len(parsed.Init.Moov.Traks) != 1 {
		return nil, fmt.Errorf("the remux of %s is not one fragmented track", selector)
	}

	trak := parsed.Init.Moov.Traks[0]
	described, err := describeTrack(captureFile, parsed.Init, trak, name)
	if err != nil {
		return nil, err
	}

	var units []unit
	for _, segment := range parsed.Segments {
		for _, fragment := range segment.Fragments {
			samples, sampleErr := fragment.GetFullSamples(described.trex)
			if sampleErr != nil {
				return nil, fmt.Errorf("reading %s's samples: %w", name, sampleErr)
			}
			for _, sample := range samples {
				units = append(units, unit{
					Track: name,
					PTS: rescale(int64(sample.DecodeTime)+int64(sample.CompositionTimeOffset),
						described.timescale),
					DTS: rescale(int64(sample.DecodeTime), described.timescale),
					// Every audio frame is a random-access point; a video frame is
					// one when the bitstream says so.
					RandomAccess: sample.IsSync() || name == audioTrack,
					Payload:      bytes.Clone(sample.Data),
				})
			}
		}
	}
	if len(units) == 0 {
		return nil, fmt.Errorf("no access units were derived for %s", name)
	}

	// The parameter sets ride on the first unit of the track, which is
	// api.MediaUnit's rule: non-nil exactly on the unit that opens the epoch.
	units[0].Codec, units[0].ParamSets = described.codec, described.sets
	return units, nil
}

// audioSpecificConfig derives the AAC AudioSpecificConfig from the capture's own
// ADTS headers.
//
// It is read off the elementary stream rather than out of the remux because the
// remux does not carry it: an mp4 sample entry states the configuration once, in
// an esds, and ffmpeg's stream copy from TS writes that descriptor without one.
// The ADTS header in the transport stream is where the configuration actually is,
// which makes reading it from there the derivation rather than the workaround —
// and it is the same place the real demux will read it from (DEMUX-3).
func audioSpecificConfig(captureFile string) ([]byte, error) {
	extract := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error", "-y",
		"-i", captureFile, "-map", "0:a:0", "-c", "copy", "-t", "0.5", "-f", "adts", adtsFile)
	extract.Stderr = os.Stderr
	if err := extract.Run(); err != nil {
		return nil, fmt.Errorf("extracting the audio elementary stream: %w", err)
	}
	defer func() { _ = os.Remove(adtsFile) }()

	stream, err := os.Open(adtsFile)
	if err != nil {
		return nil, fmt.Errorf("opening the audio elementary stream: %w", err)
	}
	defer func() { _ = stream.Close() }()

	header, _, err := aac.DecodeADTSHeader(stream)
	if err != nil {
		return nil, fmt.Errorf("decoding the first ADTS header: %w", err)
	}
	if header.ObjectType != aac.AAClc {
		return nil, fmt.Errorf("the capture's audio is object type %d, not AAC-LC; HE-AAC is out of the MVP",
			header.ObjectType)
	}

	config := aac.AudioSpecificConfig{
		ObjectType:           header.ObjectType,
		ChannelConfiguration: header.ChannelConfig,
		SamplingFrequency:    int(header.Frequency()),
	}
	var out bytes.Buffer
	if err := config.Encode(&out); err != nil {
		return nil, fmt.Errorf("encoding the AudioSpecificConfig: %w", err)
	}
	return out.Bytes(), nil
}

// track is what the init says about one of the remux's tracks.
type track struct {
	name      string
	codec     string
	timescale int64
	sets      [][]byte
	trex      *mp4.TrexBox
}

// describeTrack reads what the init says about one track: its timescale and the
// parameter sets its sample entry was built from.
func describeTrack(captureFile string, init *mp4.InitSegment, trak *mp4.TrakBox, name string) (track, error) {
	id := trak.Tkhd.TrackID
	stsd := trak.Mdia.Minf.Stbl.Stsd

	described := track{
		name:      name,
		timescale: int64(trak.Mdia.Mdhd.Timescale),
		trex:      trexFor(init, id),
	}
	if described.trex == nil {
		return track{}, fmt.Errorf("the init has no trex for track %d", id)
	}

	switch {
	case stsd.AvcX != nil:
		described.codec = "avc"
		record := stsd.AvcX.AvcC.DecConfRec
		described.sets = append(described.sets, record.SPSnalus...)
		described.sets = append(described.sets, record.PPSnalus...)
		if len(described.sets) < 2 {
			return track{}, fmt.Errorf("track %d's avcC carries %d parameter sets, want an SPS and a PPS",
				id, len(described.sets))
		}
	case stsd.Mp4a != nil:
		described.codec = "aac"
		asc, err := audioSpecificConfig(captureFile)
		if err != nil {
			return track{}, fmt.Errorf("track %d: %w", id, err)
		}
		described.sets = [][]byte{asc}
	default:
		return track{}, fmt.Errorf("track %d is neither AVC nor AAC", id)
	}
	return described, nil
}

func trexFor(init *mp4.InitSegment, trackID uint32) *mp4.TrexBox {
	if init.Moov.Mvex == nil {
		return nil
	}
	for _, trex := range init.Moov.Mvex.Trexs {
		if trex.TrackID == trackID {
			return trex
		}
	}
	return nil
}

// rescale restates a timestamp in the source's 90 kHz clock.
func rescale(ticks, from int64) int64 {
	if from == sourceTimescale {
		return ticks
	}
	return ticks * sourceTimescale / from
}

// encodeFixture writes the replay input as one gob stream of the units, in the
// order they arrive. gob matches fields by name, so the committed readers state
// the same record shape and a format change is a decode error naming the field
// rather than a garbled parse.
func encodeFixture(units []unit) ([]byte, error) {
	var out bytes.Buffer
	if err := gob.NewEncoder(&out).Encode(units); err != nil {
		return nil, fmt.Errorf("encoding the unit fixture: %w", err)
	}
	return out.Bytes(), nil
}

// renderGolden writes the reviewable half: one line per unit, with the payload as
// a digest rather than as bytes.
//
// The digest is what makes this file the cross-phase expectation. A reviewer reads
// the timestamps and the flags; the real demux, when it lands, has to produce the
// same digests from the same capture, and a payload that differs by one byte fails
// the same line a missing unit does.
func renderGolden(captureFile string, units []unit) []byte {
	var out strings.Builder

	fmt.Fprintf(&out, "# derived from %s by gen.go — %d units, timestamps in %d Hz\n",
		filepath.Base(captureFile), len(units), sourceTimescale)
	out.WriteString("# n track pts dts arrival randomAccess paramsets payload\n")

	for i, u := range units {
		sets := "-"
		if len(u.ParamSets) > 0 {
			digests := make([]string, 0, len(u.ParamSets))
			for _, record := range u.ParamSets {
				digest := sha256.Sum256(record)
				digests = append(digests, hex.EncodeToString(digest[:])[:12])
			}
			sets = u.Codec + ":" + strings.Join(digests, ",")
		}
		payload := sha256.Sum256(u.Payload)
		fmt.Fprintf(&out, "%4d %-8s %9d %9d %12s %-5t %s %6d %s\n",
			i, u.Track, u.PTS, u.DTS, u.ArrivalOffset, u.RandomAccess,
			sets, len(u.Payload), hex.EncodeToString(payload[:])[:16])
	}
	return []byte(out.String())
}

func verify(path string, want []byte) error {
	got, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading %s: %w (run `go run gen.go` in internal/channel)", path, err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("%s is stale: the capture derives %d bytes, the committed file has %d",
			path, len(want), len(got))
	}
	return nil
}
