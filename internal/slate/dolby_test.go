package slate

import (
	"bytes"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/demux/es"
	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The Dolby backend's tests are held to the AAC backend's standard next door and
// answer one question it does not have. AAC's honesty rule is a channel count:
// a silence frame of the right count is decodable silence for any AAC-LC stream,
// so prepareAAC has one thing to check. A dac3 or dec3 record carries fscod,
// acmod, lfeon, bsid and a rate, all of it stated once in the init the live
// media and the fill share — so the interesting claims here are that the
// committed bytes really are the shape the matrix says they are, and that a
// record one field away from a committed row is refused rather than filled.
//
// The first claim is the one that makes the committed blobs honest, and it is
// deliberately made without ffmpeg: `make check` runs it on any machine, and
// `make dolby-silence-check` — which does need ffmpeg — is a different and
// weaker statement, that the encoder still produces these bytes.

// dolbyShape is the expected reading of one committed frame: the matrix row it
// stands for, restated as literals so that the assertions below are pinned to
// the captures rather than to the matrix they are checking.
//
// Every number here was read off internal/demux/testdata/capture-ac3.ts and
// capture-eac3.ts (see internal/demux/codeccapture_test.go for the encode
// commands and ffprobe's independent reading of the same two files). That is
// what makes this a test rather than a tautology: a matrix row edited to match a
// frame somebody replaced would still have to disagree with these literals.
var dolbyShapes = []struct {
	asset string
	codec api.CodecID

	fscod, acmod, lfeon, bsid byte
	bitRateCode               byte
	dataRate                  uint16

	sampleRate int
	channels   int

	// length is the whole syncframe, sync word included, which is what an mp4
	// sample carries; samples is its coded duration per channel.
	length  int
	samples int64
}{
	{
		asset: "ac3-silence-2.0-192k.ac3", codec: api.CodecAC3,
		fscod: 0, acmod: 2, lfeon: 0, bsid: 8, bitRateCode: 10,
		sampleRate: 48000, channels: 2, length: 768, samples: 1536,
	},
	{
		asset: "eac3-silence-5.1-384k.ec3", codec: api.CodecEAC3,
		fscod: 0, acmod: 7, lfeon: 1, bsid: 16, dataRate: 384,
		sampleRate: 48000, channels: 6, length: 1536, samples: 1536,
	},
}

// TestTheCommittedDolbySilenceIsWhatTheMatrixClaims is the criterion that makes
// the two binary assets reviewable: their bytes are read back through
// internal/demux/es's framer — the same code that will meet a live syncframe on
// the way in — and every field the fill matches on is compared against a literal
// taken from the capture.
//
// Reading them back through the framer rather than through gen_dolby.go's own
// reader is the point. The tool asserts what ffmpeg produced, in the syntax's
// terms, and needs ffmpeg to say it. This says the same thing in production's
// terms and needs nothing installed, so a committed frame that stopped agreeing
// with the code that consumes it fails `make check` on every machine.
func TestTheCommittedDolbySilenceIsWhatTheMatrixClaims(t *testing.T) {
	if len(dolbyMatrix) != len(dolbyShapes) {
		t.Fatalf("the matrix holds %d rows and this test states %d shapes; "+
			"a committed frame nothing here reads back is a blob again", len(dolbyMatrix), len(dolbyShapes))
	}

	for i, want := range dolbyShapes {
		t.Run(want.asset, func(t *testing.T) {
			row := dolbyMatrix[i]
			if row.asset != want.asset || row.codec != want.codec {
				t.Fatalf("matrix row %d is %s/%s, want %s/%s", i, row.asset, row.codec,
					want.asset, want.codec)
			}
			if row.samplesPerFrame != want.samples {
				t.Errorf("the matrix says %s carries %d samples, want %d",
					row.asset, row.samplesPerFrame, want.samples)
			}
			if len(row.frame) != want.length {
				t.Fatalf("the committed %s is %d bytes, want %d — at a given fscod the rate code "+
					"is the frame's length, so a different length is a different row",
					row.asset, len(row.frame), want.length)
			}

			// Two copies through the framer: one proves the syncframe is
			// complete and self-describing, and the step between them proves
			// the coded duration the grid arithmetic runs on.
			sets, units := frameDolby(t, bytes.Repeat(row.frame, 2), 2)
			if sets.Codec != want.codec {
				t.Fatalf("the framer reads %s as %s, want %s", row.asset, sets.Codec, want.codec)
			}
			for j, unit := range units {
				if len(unit.Payload) != want.length {
					t.Fatalf("frame %d is %d bytes, want the whole %d-byte syncframe",
						j, len(unit.Payload), want.length)
				}
				if !unit.RandomAccess {
					t.Errorf("frame %d is not a random-access point, but every syncframe is", j)
				}
			}
			// 1536 samples at 48 kHz is 2880 ticks of the demux's 90 kHz clock,
			// exactly — the same step internal/demux asserts over the captures.
			wantStep := want.samples * timing.MPEG2TSTimescale / int64(want.sampleRate)
			if step := units[1].PTS - units[0].PTS; step != wantStep {
				t.Errorf("the step between two %s frames is %d ticks, want %d — the frame does not "+
					"carry the %d samples the grid arithmetic assumes", row.asset, step, wantStep, want.samples)
			}

			record, err := paramsets.DolbyOf(sets)
			if err != nil {
				t.Fatalf("reading the record the framer derived: %v", err)
			}
			got := struct {
				fscod, acmod, lfeon, bsid byte
				bitRateCode               byte
				dataRate                  uint16
				sampleRate, channels      int
			}{
				record.FSCod, record.ACMod, record.LFEOn, record.BSID,
				record.BitRateCode, record.DataRate, record.SampleRate, record.Channels,
			}
			if got.fscod != want.fscod || got.acmod != want.acmod || got.lfeon != want.lfeon ||
				got.bsid != want.bsid || got.bitRateCode != want.bitRateCode ||
				got.dataRate != want.dataRate || got.sampleRate != want.sampleRate ||
				got.channels != want.channels {
				t.Errorf("%s reads back as %+v,\n\twant fscod %d acmod %d lfeon %d bsid %d "+
					"bit_rate_code %d data_rate %d, %d Hz, %d channels",
					row.asset, got, want.fscod, want.acmod, want.lfeon, want.bsid,
					want.bitRateCode, want.dataRate, want.sampleRate, want.channels)
			}

			// And the row the fill would pick for that record is this row, which
			// is the link between "the bytes are this shape" and "this shape is
			// what gets handed out".
			matched, known := matchDolby(sets.Codec, record)
			if !known {
				t.Fatalf("the matrix does not match the record its own frame derives")
			}
			if matched.asset != row.asset {
				t.Errorf("the record %s derives matches row %s", row.asset, matched.asset)
			}
		})
	}
}

// TestAFilledDolbyTrackBuildsTheLiveInit is GEN-4 for the Dolby legs: the dac3
// or dec3 box travels through the generator untouched, so the init a filled span
// produces is the one the live media produced, byte for byte, and a player
// crossing live→filler→live is never handed a second one.
func TestAFilledDolbyTrackBuildsTheLiveInit(t *testing.T) {
	forEachDolbyRow(t, func(t *testing.T, row dolbyRow, target api.SlateTarget) {
		spec := packager.TrackSpec{
			ID: target.Track, Kind: paramsets.KindAudio,
			Timescale: target.Timescale, ParamSets: target.ParamSets,
		}
		live, err := packager.InitSegment(spec)
		if err != nil {
			t.Fatalf("building the live init: %v", err)
		}

		units := fillDolby(t, target, api.SlateSpan{
			FirstSegment: 900, Segments: 1, Elapsed: 12 * time.Second,
		})
		if units[0].ParamSets == nil {
			t.Fatal("the unit that opens the span carries no parameter sets, " +
				"so nothing downstream can build an init from it")
		}

		spec.ParamSets = *units[0].ParamSets
		filler, err := packager.InitSegment(spec)
		if err != nil {
			t.Fatalf("building the filler init: %v", err)
		}
		if !bytes.Equal(live, filler) {
			t.Errorf("the init built from a filled %s span is %d bytes and the live one is %d; "+
				"a player crossing live to filler would be handed a second init (GEN-4)",
				row.codec, len(filler), len(live))
		}
	})
}

// TestAFilledDolbySegmentIsIndistinguishableFromALiveOne is the assertion that
// matters most, and it is made on boxes rather than on arithmetic: a filled
// segment and a live one at the same number carry the same tfdt and the same
// number of samples.
//
// Both sides go through the real internal/packager and the live side arrives the
// way live audio does — a 90 kHz source PTS mapped through an Interval anchor —
// so the two are not two readings of one formula. 96000 audio ticks is 62.5
// Dolby frames, so a segment holds 62 or 63 of them depending on where the span
// starts, and a generator on its own lattice would show up here as a tfdt off by
// 1536 and a sample count off by one.
//
// Fixture claim: dolby-fill.
func TestAFilledDolbySegmentIsIndistinguishableFromALiveOne(t *testing.T) {
	const (
		firstSegment = 812345
		// Two segments is the shortest span that covers both members of the
		// 63/62 pattern, plus a third whose first unit closes the second.
		compared = 2
	)

	forEachDolbyRow(t, func(t *testing.T, row dolbyRow, target api.SlateTarget) {
		units := fillDolby(t, target, api.SlateSpan{
			FirstSegment: firstSegment, Segments: compared + 1, Elapsed: 30 * time.Second,
		})

		filled := packageAudio(t, target, fillerUnits(t, target, units))
		live := packageAudio(t, target,
			liveDolbyUnits(t, target, row.samplesPerFrame, firstSegment, compared+1))

		for i := range int64(compared) {
			seg := int64(firstSegment) + i
			got, ok := filled[seg]
			if !ok {
				t.Fatalf("the filled span produced no segment %d", seg)
			}
			want, ok := live[seg]
			if !ok {
				t.Fatalf("the live span produced no segment %d", seg)
			}
			if got != want {
				t.Errorf("filled %s segment %d is %+v and the live one is %+v;\n"+
					"  a filled segment and a live one at the same number must carry the same "+
					"sample count and the same tfdt (TIME-4)", row.codec, seg, got, want)
			}
		}

		// And the counts are the documented ones rather than merely equal to
		// each other, so a change that moved both sides together still fails.
		counts := make([]int, 0, compared)
		for i := range int64(compared) {
			counts = append(counts, filled[int64(firstSegment)+i].samples)
		}
		if want := []int{62, 63}; !slices.Equal(counts, want) {
			t.Errorf("the filled segments hold %v frames, want %v — 96000 ticks is 62.5 frames, "+
				"and which segments hold 63 is a function of where the span starts", counts, want)
		}
	})
}

// TestTheFilledDolbySamplesAreTheCommittedSyncframe reads the media back out of
// a packaged segment — so what is judged is what a player would fetch, not what
// the generator returned — and frames every sample as a syncframe again.
//
// Judging the bytes by re-framing them rather than by comparing them to the
// embedded asset is the same choice aac_test.go makes for the same reason: a
// comparison would only say the generator handed out the file it embeds, and
// what has to be true is that each sample is a complete syncframe describing the
// track the shared init describes. What no test here can say is that the frame
// decodes to zeroes — that needs a decoder, and gen_dolby.go's head comment
// carries the out-of-band measurement instead.
func TestTheFilledDolbySamplesAreTheCommittedSyncframe(t *testing.T) {
	forEachDolbyRow(t, func(t *testing.T, row dolbyRow, target api.SlateTarget) {
		units := fillDolby(t, target, api.SlateSpan{
			FirstSegment: 1000, Segments: 2, Elapsed: time.Minute,
		})

		written := newAudioWriter()
		pushAudio(t, target, fillerUnits(t, target, units), written)

		body, complete := written.segment(1000)
		if !complete {
			t.Fatal("the first filled segment was never completed")
		}
		parsed, err := mp4.DecodeFile(bytes.NewReader(body))
		if err != nil {
			t.Fatalf("parsing the filled segment: %v", err)
		}

		samples := 0
		for _, fragment := range parsed.Segments[0].Fragments {
			full, err := fragment.GetFullSamples(nil)
			if err != nil {
				t.Fatalf("reading the fragment's samples: %v", err)
			}
			for _, sample := range full {
				samples++
				sets, framed := frameDolby(t, sample.Data, 1)
				if len(framed[0].Payload) != len(sample.Data) {
					t.Fatalf("sample %d is %d bytes and frames as a %d-byte syncframe, "+
						"so the sample is not one whole frame",
						samples, len(sample.Data), len(framed[0].Payload))
				}
				if !bytes.Equal(sets.Records[0], target.ParamSets.Records[0]) {
					t.Fatalf("sample %d derives a record the live init does not state; "+
						"the fill and the live media would need two inits (GEN-4)", samples)
				}
			}
		}
		if samples == 0 {
			t.Fatal("the filled segment carries no samples at all")
		}
	})
}

// TestADolbySpanIsOneSilenceFrame is the O(1) claim, and the determinism claim
// beside it (AD-3): a filler span's buffers are one frame's whatever the span's
// length, and two backends asked the same question hand out the same bytes.
//
// Pointer identity rather than an allocation count, for the reason the video
// test states: a generator that copied the frame per unit would keep an
// allocation counter flat and still be handing out ten minutes of copies.
func TestADolbySpanIsOneSilenceFrame(t *testing.T) {
	forEachDolbyRow(t, func(t *testing.T, _ dolbyRow, target api.SlateTarget) {
		// Thirty segments is a minute of dead air on a two-second grid, and
		// three hundred is ten minutes.
		for _, segments := range []int64{1, 30, 300} {
			units := fillDolby(t, target, api.SlateSpan{
				FirstSegment: 4, Segments: segments, Elapsed: 90 * time.Second,
			})
			seen := map[*byte]bool{}
			for _, unit := range units {
				seen[&unit.Payload[0]] = true
			}
			if len(seen) != 1 {
				t.Errorf("a %d-segment span holds %d distinct frame buffers, want 1 — "+
					"the span's cost is growing with its length", segments, len(seen))
			}
		}

		span := api.SlateSpan{FirstSegment: 812345, Segments: 2, Elapsed: 3 * time.Hour}
		first := fillDolby(t, target, span)
		second := fillDolby(t, target, span)
		if len(first) != len(second) {
			t.Fatalf("two backends produced %d and %d units for the same span", len(first), len(second))
		}
		for i := range first {
			if first[i].PTS != second[i].PTS || !bytes.Equal(first[i].Payload, second[i].Payload) {
				t.Fatalf("unit %d differs between two backends asked the same question", i)
			}
		}
	})
}

// TestEveryFilledDolbyFrameLandsInTheSegmentItWasAskedFor is the half of the
// mapping the parity comparison cannot see: parity holds because the frames sit
// on the grid's own lattice, so it stays green even if the span's *edges* are
// wrong and the caller is handed a frame belonging to the segment before the one
// it asked to fill — a position live media may already have completed.
func TestEveryFilledDolbyFrameLandsInTheSegmentItWasAskedFor(t *testing.T) {
	const first = 812345

	forEachDolbyRow(t, func(t *testing.T, _ dolbyRow, target api.SlateTarget) {
		duration, err := timing.TrackSegmentDuration(target.Grid, target.Timescale)
		if err != nil {
			t.Fatalf("the audio segment duration: %v", err)
		}

		both := fillDolby(t, target, api.SlateSpan{FirstSegment: first, Segments: 2})
		filled := map[int64]int{}
		for i, unit := range both {
			seg := unit.PTS / duration
			if seg < first || seg >= first+2 {
				t.Fatalf("unit %d presents at %d, which is segment %d — outside the span [%d, %d) it was asked for",
					i, unit.PTS, seg, first, first+2)
			}
			filled[seg]++
		}
		if len(filled) != 2 {
			t.Errorf("a two-segment span filled %d segments: %v", len(filled), filled)
		}

		// Segment by segment is how the sink asks (GEN-7 decides per evaluation
		// tick), so the two ways of asking have to agree frame for frame.
		var apart []api.MediaUnit
		for seg := range int64(2) {
			apart = append(apart, fillDolby(t, target,
				api.SlateSpan{FirstSegment: first + seg, Segments: 1})...)
		}
		if len(apart) != len(both) {
			t.Fatalf("filling two segments one at a time produced %d frames and filling both at once produced %d",
				len(apart), len(both))
		}
		for i := range both {
			if apart[i].PTS != both[i].PTS {
				t.Fatalf("frame %d presents at %d one at a time and at %d together",
					i, apart[i].PTS, both[i].PTS)
			}
		}
	})
}

// TestADolbyTrackSlateCannotFillIsRefusedByName is the honesty rule itself, and
// it is the longest test in this file on purpose. Each of these is a real stream
// somewhere, and every one of them is a stream a looser match would have said
// yes to — handing a decoder a fragment of the wrong byte length, or a set of
// channels the shared init does not describe.
//
// The refusal is checked for three things, not one: that it is categorically
// api.ErrUnsupportedCodec, that it states the live record's own values, and that
// it names what is committed — because an operator reading it has to be able to
// tell "one field away from a frame we hold" from "a layout nothing here has
// ever covered", and that is the difference between adding a row and rethinking
// the channel.
func TestADolbyTrackSlateCannotFillIsRefusedByName(t *testing.T) {
	cases := map[string]struct {
		sets      api.ParamSets
		timescale int64
		duration  int64
		says      []string
	}{
		"no record at all": {
			sets: api.ParamSets{Codec: api.CodecAC3},
			says: []string{"ac3", "dac3 or dec3 record"},
		},
		"a record that does not decode": {
			sets: api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{{0xff}}},
			says: []string{"ac3"},
		},
		"a dac3 record on an eac3 track": {
			sets: api.ParamSets{Codec: api.CodecEAC3, Records: [][]byte{dac3(t, 0, 2, 0, 8, 10)}},
			says: []string{"eac3", "dac3"},
		},
		"mono AC-3, which is a different element set in the frame": {
			sets: api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{dac3(t, 0, 1, 0, 8, 10)}},
			says: []string{"acmod 1", "ac3-silence-2.0-192k.ac3"},
		},
		"stereo AC-3 at 384 kbps, which is a 1536-byte syncframe": {
			sets: api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{dac3(t, 0, 2, 0, 8, 14)}},
			says: []string{"bit_rate_code 14", "ac3-silence-2.0-192k.ac3"},
		},
		"stereo AC-3 at 44.1 kHz": {
			sets: api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{dac3(t, 1, 2, 0, 8, 10)}},
			says: []string{"fscod 1 (44100 Hz)", "ac3-silence-2.0-192k.ac3"},
		},
		"AC-3 from an older encoder, which is a different bsid": {
			sets: api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{dac3(t, 0, 2, 0, 6, 10)}},
			says: []string{"bsid 6", "ac3-silence-2.0-192k.ac3"},
		},
		"stereo E-AC-3, which no committed frame covers": {
			sets: api.ParamSets{Codec: api.CodecEAC3, Records: [][]byte{dec3(t, 0, 2, 0, 16, 192)}},
			says: []string{"acmod 2", "data_rate 192 kbps", "eac3-silence-5.1-384k.ec3"},
		},
		"5.1 E-AC-3 at 448 kbps": {
			sets: api.ParamSets{Codec: api.CodecEAC3, Records: [][]byte{dec3(t, 0, 7, 1, 16, 448)}},
			says: []string{"data_rate 448 kbps", "eac3-silence-5.1-384k.ec3"},
		},
		// lfeon is the one field the two cases above leave equal to a committed
		// row, and it is a channel: the 5.1 frame under a 5.0 init is six
		// channels where the init describes five (probe C5 of the M3 close-out
		// audit). The AC-3 row is the same field on the other record.
		"5.0 E-AC-3 at 384 kbps, which carries no LFE channel": {
			sets: api.ParamSets{Codec: api.CodecEAC3, Records: [][]byte{dec3(t, 0, 7, 0, 16, 384)}},
			says: []string{"lfeon 0", "eac3-silence-5.1-384k.ec3"},
		},
		"2.1 AC-3 at 192 kbps, which carries an LFE channel": {
			sets: api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{dac3(t, 0, 2, 1, 8, 10)}},
			says: []string{"lfeon 1", "ac3-silence-2.0-192k.ac3"},
		},
		"a timescale that is not the sampling rate": {
			timescale: timing.VideoTimescale,
			says:      []string{"ac3", "48000 Hz", "240000"},
		},
		"a segment that is not a whole number of audio ticks": {
			duration: 480001,
			says:     []string{"ac3"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			target := dolbyTarget(t, dolbyMatrix[0])
			if tc.sets.Codec != "" {
				target.ParamSets = tc.sets
			}
			if tc.timescale != 0 {
				target.Timescale = tc.timescale
			}
			if tc.duration != 0 {
				target.Grid.SegmentDuration = tc.duration
			}

			backend, err := prepareDolby(target)
			if backend != nil {
				t.Errorf("a backend was prepared alongside the refusal")
			}
			if !errors.Is(err, api.ErrUnsupportedCodec) {
				t.Fatalf("error = %v, want it to match api.ErrUnsupportedCodec", err)
			}
			for _, phrase := range tc.says {
				if !strings.Contains(err.Error(), phrase) {
					t.Errorf("error = %q,\n\twant it to say %q", err, phrase)
				}
			}
		})
	}
}

// TestTheGeneratorDispatchesDolby is the dispatch arm, checked through the
// public surface rather than through prepareDolby: Supports answers by preparing
// a backend, and Generate hands back frames the cache then serves.
func TestTheGeneratorDispatchesDolby(t *testing.T) {
	forEachDolbyRow(t, func(t *testing.T, row dolbyRow, target api.SlateTarget) {
		generator := New(Options{})
		if !generator.Supports(target) {
			t.Fatalf("a %s track of a shape this package holds a frame for is not supported", row.codec)
		}
		units, err := generator.Generate(target, api.SlateSpan{FirstSegment: 77, Segments: 1})
		if err != nil {
			t.Fatalf("generating %s silence: %v", row.codec, err)
		}
		if len(units) == 0 {
			t.Fatal("the dispatch produced no units")
		}
		for _, unit := range units {
			if unit.TrackID != target.Track {
				t.Fatalf("a unit for track %s came out of a %s fill", unit.TrackID, row.codec)
			}
			if !bytes.Equal(unit.Payload, row.frame) {
				t.Fatal("a unit carries something other than the committed silence frame")
			}
		}
	})
}

// forEachDolbyRow runs a subtest per committed frame, against the live target a
// stream of that shape would present.
func forEachDolbyRow(t *testing.T, run func(*testing.T, dolbyRow, api.SlateTarget)) {
	t.Helper()

	for _, row := range dolbyMatrix {
		t.Run(string(row.codec), func(t *testing.T) {
			run(t, row, dolbyTarget(t, row))
		})
	}
}

// dolbyTarget is the audio leg of the Configuration liveTarget describes, with
// the parameter sets a live stream of this row's shape would have announced.
//
// The record comes from framing the committed frame rather than from a literal,
// because that is exactly how a live one arrives: internal/demux derives the
// dac3 or dec3 box from the first syncframe it sees. A frame this package can
// fill is by definition one whose own record it matches, so the shortest true
// statement of "a live stream of this shape" is the frame itself, read the way
// the demux reads one.
func dolbyTarget(t *testing.T, row dolbyRow) api.SlateTarget {
	t.Helper()

	sets, _ := frameDolby(t, row.frame, 1)
	video := liveTarget()
	return api.SlateTarget{
		Track:     "a-main",
		Timescale: timing.AudioTimescale,
		Grid:      video.Grid,
		ParamSets: sets,
	}
}

// frameDolby runs bytes through internal/demux/es's syncframe framer and returns
// the epoch it announced and the units it produced.
func frameDolby(t *testing.T, payload []byte, want int) (api.ParamSets, []api.MediaUnit) {
	t.Helper()

	var units []api.MediaUnit
	sets, err := es.NewAC3(1<<20).Parse(pes.Frame{HasPTS: true, Payload: payload}, &units)
	if err != nil {
		t.Fatalf("framing %d bytes as syncframes: %v", len(payload), err)
	}
	if sets == nil {
		t.Fatal("the framer announced no parameter-set epoch")
	}
	if len(units) != want {
		t.Fatalf("%d bytes framed into %d syncframes, want %d", len(payload), len(units), want)
	}
	return *sets, units
}

// fillDolby prepares a backend and fills a span with it.
//
// It goes through prepareDolby rather than through Generator.Generate so that
// what is under test is the backend rather than the cache in front of it;
// TestTheGeneratorDispatchesDolby covers the dispatch itself.
func fillDolby(t *testing.T, target api.SlateTarget, span api.SlateSpan) []api.MediaUnit {
	t.Helper()

	backend, err := prepareDolby(target)
	if err != nil {
		t.Fatalf("preparing the %s backend: %v", target.ParamSets.Codec, err)
	}
	units, err := backend.units(target, span)
	if err != nil {
		t.Fatalf("filling %d segments from %d: %v", span.Segments, span.FirstSegment, err)
	}
	return units
}

// liveDolbyUnits is what an ingested 48 kHz Dolby track looks like over a span:
// syncframes on the source's own 90 kHz clock, mapped onto the grid by an
// Interval anchor, which is the path internal/timing puts a real unit through.
//
// The payload is a byte pattern rather than a coded frame, exactly as
// liveUnits's is. What the comparison judges is where the samples land and how
// many there are, and a real encoder's bytes would only make the fixture look
// more real without making it say more.
func liveDolbyUnits(t *testing.T, target api.SlateTarget, samplesPerFrame, firstSegment, segments int64) []timing.GridUnit {
	t.Helper()

	grid := testGrid(t, target)
	track, err := grid.Track(target.Timescale)
	if err != nil {
		t.Fatalf("the track's grid: %v", err)
	}

	// The anchor pins the source clock's zero to the grid's origin, which is
	// what an Interval opened at the epoch does.
	anchor := timing.Anchor{PTS: 0, Timescale: timing.MPEG2TSTimescale, At: timing.Epoch()}
	step := samplesPerFrame * timing.MPEG2TSTimescale / timing.AudioTimescale

	first := ceilDiv(track.PresentationStart(firstSegment), samplesPerFrame)
	past := ceilDiv(track.PresentationStart(firstSegment+segments), samplesPerFrame)

	placed := make([]timing.GridUnit, 0, past-first)
	for frame := first; frame < past; frame++ {
		pts := frame * step
		placed = append(placed, timing.GridUnit{
			Unit: api.MediaUnit{
				TrackID:      target.Track,
				Payload:      bytes.Repeat([]byte{0xa5}, 768),
				PTS:          pts,
				DTS:          pts,
				ArrivalTS:    grid.InstantOf(frame*samplesPerFrame, target.Timescale),
				RandomAccess: true,
			},
			Grid:    grid,
			Anchor:  anchor,
			Segment: track.Segment(anchor.GridTime(grid, pts, target.Timescale)),
		})
	}
	return placed
}

// dac3 and dec3 encode one Dolby record for the refusal table, so that a case
// reads as the stream it stands for rather than as a hex literal nobody can
// check. They build the box mp4ff would decode, which is what internal/demux
// puts on the wire (ETSI TS 102 366 Annex F) — the same construction the framer
// performs from a real syncframe's bit stream information.
func dac3(t *testing.T, fscod, acmod, lfeon, bsid, bitRateCode byte) []byte {
	t.Helper()

	var out bytes.Buffer
	box := mp4.Dac3Box{FSCod: fscod, BSID: bsid, ACMod: acmod, LFEOn: lfeon, BitRateCode: bitRateCode}
	if err := box.Encode(&out); err != nil {
		t.Fatalf("encoding a dac3 record: %v", err)
	}
	return out.Bytes()
}

func dec3(t *testing.T, fscod, acmod, lfeon, bsid byte, dataRate uint16) []byte {
	t.Helper()

	var out bytes.Buffer
	box := mp4.Dec3Box{
		DataRate: dataRate,
		EC3Subs:  []mp4.EC3Sub{{FSCod: fscod, BSID: bsid, ACMod: acmod, LFEOn: lfeon}},
	}
	if err := box.Encode(&out); err != nil {
		t.Fatalf("encoding a dec3 record: %v", err)
	}
	return out.Bytes()
}
