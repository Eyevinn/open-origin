package slate

import (
	_ "embed"
	"fmt"
	"strings"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The committed silence syncframes, one per Dolby shape this package fills.
// They are embedded rather than encoded at init because the bytes are the asset
// — an AC-3 frame has no empty state to write down, so unlike the AAC frames
// beside them these came out of an encoder — and gen_dolby.go is what derives
// them; see its head comment for which encoder, which flags, which frame of the
// output, and what a decoder actually reproduces from them.
//
//go:embed silence/ac3-silence-2.0-192k.ac3
var silenceAC3Stereo []byte

//go:embed silence/eac3-silence-5.1-384k.ec3
var silenceEAC3FiveOne []byte

// dolbyRow is one committed frame and the exact live record it may fill.
//
// Every field above frame is a match condition, and that is the difference
// between this backend and the AAC one next door. prepareAAC says yes to any
// AAC-LC track whose channel count it has a frame for, and it is right to: an
// AAC-LC silence frame of the right channel count is decodable silence for that
// stream, full stop, because a raw_data_block says nothing about the rate and
// nothing about the bit rate. A dac3 or dec3 record says a great deal more, all
// of it stated once in the init both the live media and the fill decode under
// (GEN-4). A frame whose bit_rate_code differs from the live stream's is a
// different number of bytes at the same fscod, so the muxer writes trun sizes
// the decoder was not told to expect; a frame whose acmod or lfeon differs
// carries a different set of channels than the init describes. So this backend
// says yes only on an exact match and refuses everything else by name, and the
// refusal is the feature rather than a gap to be closed by relaxing the match.
type dolbyRow struct {
	// asset is the committed file's name, which is also how the refusal names
	// the row an operator would have to add.
	asset string

	codec api.CodecID

	// The specification's own field names and spellings, because they are the
	// specification's own fields (ATSC A/52; ETSI TS 102 366 Annex F for the
	// boxes that carry them).
	fscod byte
	acmod byte
	lfeon byte
	bsid  byte

	// bitRateCode is dac3's field and is matched for AC-3 only; dataRate is
	// dec3's and is matched for E-AC-3 only. They are not two spellings of one
	// number: the first is an index into A/52 Table 5.18, the second is a
	// kilobit-per-second figure, and 10 and 192 both describe this matrix's
	// AC-3 row.
	bitRateCode byte
	dataRate    uint16

	// samplesPerFrame is the frame's coded duration, and it is a property of
	// the committed bytes rather than of the codec. An AC-3 syncframe is always
	// six 256-sample blocks, but an E-AC-3 one declares one, two, three or six
	// and its dec3 record does not say which — so the number the grid
	// arithmetic runs on has to come from the frame this package hands out, not
	// from the record it matched.
	samplesPerFrame int64

	frame []byte
}

// dolbyMatrix is every shape this package can fill. Both rows are read off the
// captures in internal/demux/testdata rather than chosen — 48 kHz stereo AC-3 at
// 192 kbps and 48 kHz 5.1 E-AC-3 at 384 kbps are what capture-ac3.ts and
// capture-eac3.ts carry — because a committed frame for a shape nothing in the
// tree exercises is a blob whose correctness nobody would notice losing.
//
// A third shape is a row here and a row in gen_dolby.go's frames table, and
// nothing else: no change to the match, the grid arithmetic or the dispatch.
var dolbyMatrix = []dolbyRow{
	{
		asset: "ac3-silence-2.0-192k.ac3", codec: api.CodecAC3,
		fscod: 0, acmod: 2, lfeon: 0, bsid: 8, bitRateCode: 10,
		samplesPerFrame: 1536, frame: silenceAC3Stereo,
	},
	{
		asset: "eac3-silence-5.1-384k.ec3", codec: api.CodecEAC3,
		fscod: 0, acmod: 7, lfeon: 1, bsid: 16, dataRate: 384,
		samplesPerFrame: 1536, frame: silenceEAC3FiveOne,
	},
}

// FrameSamples is how many samples one frame of the silence this package fills
// an audio codec with presents: AAC-LC's samplesPerFrame, or the committed
// Dolby frame's. False for a codec it has no silence for.
func FrameSamples(codec api.CodecID) (int64, bool) {
	if codec == api.CodecAAC {
		return samplesPerFrame, true
	}
	for _, row := range dolbyMatrix {
		if row.codec == codec {
			return row.samplesPerFrame, true
		}
	}
	return 0, false
}

// matches reports whether a live record is the one this row's frame was derived
// for. The rate is compared on whichever field the syntax actually states, which
// is the whole reason dolbyRow carries both.
func (r dolbyRow) matches(codec api.CodecID, record paramsets.DolbyRecord) bool {
	if r.codec != codec ||
		r.fscod != record.FSCod || r.acmod != record.ACMod ||
		r.lfeon != record.LFEOn || r.bsid != record.BSID {
		return false
	}
	if codec == api.CodecAC3 {
		return r.bitRateCode == record.BitRateCode
	}
	return r.dataRate == record.DataRate
}

// dolbyBackend is one Configuration's prepared Dolby silence: the frame that
// fills it, the frame's own coded duration, and the grid it is laid on.
//
// Like the AAC backend there is no cache and no mutex, and for the same reason:
// the bytes were decided when the asset was committed rather than when the span
// opened, so a span of any length is one frame's bytes handed out repeatedly.
// It is a type of its own rather than aacBackend with the frame length
// parameterised, because the two differ in more than that number — AAC's 1024 is
// a constant of the codec and the frame is chosen by a channel count, this one's
// 1536 is a property of the committed bytes and the frame is chosen by a
// five-field match — and a shared type would have to carry both selections to
// save one loop.
type dolbyBackend struct {
	frame           []byte
	samplesPerFrame int64

	// grid is the wall-clock grid restated in the track's own timescale, and it
	// is the packager's own type holding the packager's own segment duration,
	// for the reason aacBackend states: TIME-4's mapping must be one function,
	// because a filled segment and a live one at the same number are compared
	// byte for byte downstream.
	grid timing.TrackGrid
}

// prepareDolby reads the live dac3 or dec3 record, matches it against the
// committed matrix, and works out the grid the silence sits on. Like the AAC
// half it costs a decode and some arithmetic and never an encode.
//
// Every refusal wraps api.ErrUnsupportedCodec and names the codec, so a caller
// has one categorical test for "nothing here can fill this track" and still
// reads a sentence saying which part of the target was the problem — and for the
// no-such-row case, which row would have to exist.
func prepareDolby(target api.SlateTarget) (*dolbyBackend, error) {
	codec := target.ParamSets.Codec

	record, err := paramsets.DolbyOf(target.ParamSets)
	if err != nil {
		return nil, fmt.Errorf("slate: reading the %s track's record: %w: %w",
			codec, err, api.ErrUnsupportedCodec)
	}

	row, known := matchDolby(codec, record)
	if !known {
		return nil, fmt.Errorf("slate: no %s silence frame is committed for %s; %s. "+
			"A stream of this shape is a row in internal/slate/gen_dolby.go's frames table "+
			"and a committed frame beside it, not a looser match here — a frame of the wrong "+
			"length or the wrong channel set under the live init is a fragment the decoder "+
			"was not told to expect: %w",
			codec, describeDolby(codec, record), committedDolbyRows(codec), api.ErrUnsupportedCodec)
	}

	// The track's timescale is its sampling rate for Dolby as for AAC — TIME-2's
	// 48000 for a 48 kHz stream — and the sample lattice below is counted in it.
	// A target where the two disagree would put every frame at a position
	// derived from one clock and interpreted under another.
	if int64(record.SampleRate) != target.Timescale {
		return nil, fmt.Errorf("slate: a %s track at %d Hz cannot be counted in a timescale of %d: %w",
			codec, record.SampleRate, target.Timescale, api.ErrUnsupportedCodec)
	}

	duration, err := timing.TrackSegmentDuration(target.Grid, target.Timescale)
	if err != nil {
		return nil, fmt.Errorf("slate: the %s track's grid: %w: %w", codec, err, api.ErrUnsupportedCodec)
	}
	if duration < row.samplesPerFrame {
		// Below one frame a segment can hold none at all, and a span of empty
		// segments is not a fill. It is unreachable from any configured grid —
		// d has a floor of a second — and refusing it by name is cheaper than
		// leaving the loop below to discover it.
		return nil, fmt.Errorf("slate: a segment of %d ticks is shorter than one %d-sample %s frame: %w",
			duration, row.samplesPerFrame, codec, api.ErrUnsupportedCodec)
	}

	return &dolbyBackend{
		frame:           row.frame,
		samplesPerFrame: row.samplesPerFrame,
		grid:            timing.TrackGrid{Timescale: target.Timescale, SegmentDuration: duration},
	}, nil
}

// matchDolby finds the committed row a live record may be filled from.
func matchDolby(codec api.CodecID, record paramsets.DolbyRecord) (dolbyRow, bool) {
	for _, row := range dolbyMatrix {
		if row.matches(codec, record) {
			return row, true
		}
	}
	return dolbyRow{}, false
}

// describeDolby states a live record the way the matrix states a row, so the two
// halves of a refusal can be read against each other rather than compared by
// eye against a specification.
//
// The bit rate is named by its own field rather than converted to kilobits,
// deliberately: the match is on the code, and a sentence that said "192 kbps"
// for both an AC-3 bit_rate_code of 10 and an E-AC-3 data_rate of 192 would
// invite exactly the comparison this backend refuses to make.
func describeDolby(codec api.CodecID, record paramsets.DolbyRecord) string {
	rate := fmt.Sprintf("bit_rate_code %d", record.BitRateCode)
	if codec != api.CodecAC3 {
		rate = fmt.Sprintf("data_rate %d kbps", record.DataRate)
	}
	return fmt.Sprintf("fscod %d (%d Hz), acmod %d, lfeon %d (%d channels), bsid %d, %s",
		record.FSCod, record.SampleRate, record.ACMod, record.LFEOn, record.Channels,
		record.BSID, rate)
}

// committedDolbyRows names what this package does hold for a codec, which is the
// other half of a useful refusal: an operator reading it can see whether the
// live stream is one field away from a committed frame or a layout nothing here
// has ever covered.
func committedDolbyRows(codec api.CodecID) string {
	var named []string
	for _, row := range dolbyMatrix {
		if row.codec != codec {
			continue
		}
		rate := fmt.Sprintf("bit_rate_code %d", row.bitRateCode)
		if codec != api.CodecAC3 {
			rate = fmt.Sprintf("data_rate %d kbps", row.dataRate)
		}
		named = append(named, fmt.Sprintf("%s (fscod %d, acmod %d, lfeon %d, bsid %d, %s)",
			row.asset, row.fscod, row.acmod, row.lfeon, row.bsid, rate))
	}
	if len(named) == 0 {
		return fmt.Sprintf("no %s frame is committed at all", codec)
	}
	return "the committed " + string(codec) + " rows are " + strings.Join(named, " and ")
}

// units lays silence frames on the span's grid positions.
func (b *dolbyBackend) units(target api.SlateTarget, span api.SlateSpan) ([]api.MediaUnit, error) {
	first := b.firstFrame(span.FirstSegment)
	past := b.firstFrame(span.FirstSegment + span.Segments)

	units := make([]api.MediaUnit, 0, past-first)
	for frame := first; frame < past; frame++ {
		presentation := frame * b.samplesPerFrame
		units = append(units, api.MediaUnit{
			TrackID: target.Track,
			Payload: b.frame,
			// A Dolby syncframe decodes from itself, so decode order is
			// presentation order and every frame is a random-access point — the
			// same fact internal/demux stamps on a live one (TIME-4). The
			// payload is the whole syncframe, sync word included, because that
			// is what an mp4 sample carries (ETSI TS 102 366 Annex F) and what
			// the framer over there produces.
			PTS:          presentation,
			DTS:          presentation,
			RandomAccess: true,
		})
	}

	// The sets ride on the unit that opens the span, exactly as the other two
	// backends do it, so the init a filled Dolby track builds is the live one:
	// the dec3 or dac3 box travels through untouched and the player crossing
	// live→filler→live is never handed a second init (GEN-4).
	sets := target.ParamSets
	units[0].ParamSets = &sets
	return units, nil
}

// firstFrame is TIME-4's rule solved for the frame rather than for the segment:
// the first frame index whose presentation time is at or after segment seg's
// grid start. It is aacBackend's arithmetic at this backend's frame length, and
// the reasoning behind it — why ceil, why phase 0, and why a generator must not
// try to guess a live encoder's sub-frame offset — is written out once over
// there rather than restated here.
func (b *dolbyBackend) firstFrame(seg int64) int64 {
	return ceilDiv(b.grid.PresentationStart(seg), b.samplesPerFrame)
}
