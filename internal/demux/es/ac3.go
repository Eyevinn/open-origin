package es

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The AC-3 family's framing constants, as ETSI TS 102 366 states them.
const (
	// ac3SamplesPerBlock is one audio block; an AC-3 syncframe always carries
	// six, an E-AC-3 syncframe declares one, two, three or six.
	ac3SamplesPerBlock = 256

	// ac3HeaderLen is how far into a syncframe the fields this framer reads can
	// reach: through AC-3's mix levels and lfeon at bit 58. Anything shorter
	// cannot be a syncframe header at all.
	ac3HeaderLen = 8

	// bsid decides the syntax, and it sits at the same bit offset in both: AC-3
	// is 8 and below (older encoders emit 6), E-AC-3 is 11 through 16. 9 and 10
	// are neither, and are refused rather than guessed at.
	maxAC3BSID      = 8
	minEAC3BSID     = 11
	maxEAC3BSID     = 16
	maxDec3DataRate = 1<<13 - 1
)

// errMalformedAC3 reports a syncframe this framer could not follow. One error
// rather than a field taxonomy, for the same reason errMalformedSPS is one: the
// caller's decision is the same for all of them.
var errMalformedAC3 = errors.New("es: the AC-3 syncframe does not parse")

// eac3Blocks is numblkscod's table: audio blocks per E-AC-3 syncframe.
var eac3Blocks = [...]int{1, 2, 3, 6}

// AC3 frames an AC-3 or E-AC-3 elementary stream of syncframes.
//
// The framer is in-house, like the ADTS one and for the same reason (reuse risk
// R-3): nothing published frames a TS-carried Dolby elementary stream. One
// framer covers both syntaxes because the transport does not promise which one
// arrives — DVB marks E-AC-3 with its own descriptor, ATSC with its own stream
// type, and a remux can mislabel either — so the bitstream's bsid decides, and
// the ParamSets it reports carry the codec the bytes actually are.
//
// What an mp4 states once about a Dolby track is a dac3 or dec3 box (ETSI TS
// 102 366 Annex F), derived from the first syncframe's bit stream information
// the same way the ADTS framer derives an AudioSpecificConfig from its first
// header. The record travels as the encoded box, which is the raw-bytes shape
// api.ParamSets requires and exactly what the packager's sample entry carries.
type AC3 struct {
	maxFrame int

	codec     api.CodecID
	record    []byte
	announced bool
}

// NewAC3 returns a syncframe framer bounded by maxFrame bytes per frame.
func NewAC3(maxFrame int) *AC3 {
	if maxFrame <= 0 {
		maxFrame = defaultMaxNALU
	}
	return &AC3{maxFrame: maxFrame}
}

// Parse frames one PES payload into the syncframes it carries.
//
// Like ADTS, an audio PES packet holds several frames behind one timestamp, so
// every frame after the first gets a timestamp derived from the block count and
// sample rate its own header declared. Unlike ADTS, the header is not stripped:
// an AC-3 or E-AC-3 sample in an mp4 is the complete syncframe, syncword
// included (ETSI TS 102 366 Annex F), so the payload is carried whole. Every
// syncframe is a random-access point, same as every AAC frame (TIME-4).
func (p *AC3) Parse(frame pes.Frame, out *[]api.MediaUnit) (*api.ParamSets, error) {
	if !frame.HasPTS {
		return nil, errors.New("es: an audio PES packet arrived with no presentation timestamp")
	}

	// Frame and build the whole PES in one pass against a local copy of the epoch
	// state, then commit it. A malformed tail must not leave units or a
	// parameter-set change behind for the caller to observe after Parse returns
	// an error.
	state := *p
	var (
		sets       *api.ParamSets
		units      []api.MediaUnit
		remainder  int64
		sampleRate int
	)
	pts := frame.PTS
	for off := 0; off < len(frame.Payload); {
		header, err := parseSyncframe(frame.Payload[off:], p.maxFrame)
		if err != nil {
			return nil, fmt.Errorf("es: framing AC-3 at byte %d of %d: %w", off, len(frame.Payload), err)
		}
		if sampleRate != 0 && header.sampleRate != sampleRate {
			return nil, fmt.Errorf("es: framing AC-3 at byte %d of %d: sample rate changed within one PES from %d Hz to %d Hz",
				off, len(frame.Payload), sampleRate, header.sampleRate)
		}
		sampleRate = header.sampleRate

		epoch := state.epoch(header)
		if epoch != nil {
			sets = epoch
		}

		unit := api.MediaUnit{
			Payload:      bytes.Clone(frame.Payload[off : off+header.frameLen]),
			PTS:          pts,
			RandomAccess: true,
		}
		unit.DTS = unit.PTS
		if epoch != nil {
			unit.ParamSets = epoch
		}
		units = append(units, unit)

		// Carry the division remainder across frames. At 44.1 kHz a six-block
		// frame is 3134 48/49 transport ticks, so truncating each frame would
		// accumulate nearly one tick of loss per syncframe.
		numerator := int64(header.blocks)*ac3SamplesPerBlock*mpegTSTimescale + remainder
		pts += numerator / int64(sampleRate)
		remainder = numerator % int64(sampleRate)
		off += header.frameLen
	}
	*p = state
	*out = append(*out, units...)
	return sets, nil
}

// epoch decides whether this header opens a new parameter-set epoch. A change
// of syntax — an E-AC-3 frame on a PID that carried AC-3 — is a codec change,
// which the record catches too: a dac3 and a dec3 never encode equal.
func (p *AC3) epoch(header syncframe) *api.ParamSets {
	if p.announced && p.codec == header.codec && bytes.Equal(header.record, p.record) {
		return nil
	}
	p.codec, p.record, p.announced = header.codec, header.record, true
	return &api.ParamSets{Codec: header.codec, Records: [][]byte{header.record}}
}

// syncframe is one parsed syncframe header, reduced to what framing and
// describing a track need.
type syncframe struct {
	// frameLen is the whole syncframe including the syncword, which is also
	// what the sample carries.
	frameLen int

	sampleRate int
	blocks     int
	codec      api.CodecID

	// record is the encoded dac3 or dec3 box this header derives — the
	// out-of-band description the init segment states once.
	record []byte
}

// parseSyncframe reads one syncframe header and checks it against the bytes
// that arrived.
//
// Like the ADTS framer, the sync word alone is not trusted: 0x0B77 appears in
// coded audio, so every field that can be checked is — the bsid against the two
// syntaxes it selects between, the sample rate code against its table, and the
// frame length against both the bound and the payload — and a header failing
// any of them is an error rather than a resynchronization point (ING-12).
func parseSyncframe(payload []byte, maxFrame int) (syncframe, error) {
	if len(payload) < ac3HeaderLen {
		return syncframe{}, fmt.Errorf("%d bytes is shorter than a syncframe header", len(payload))
	}
	if payload[0] != 0x0B || payload[1] != 0x77 {
		return syncframe{}, errors.New("no AC-3 sync word")
	}

	// bsid sits at bits 40..44 in both syntaxes — the one deliberate overlap
	// between them, and the only way to know which header layout follows.
	switch bsid := payload[5] >> 3; {
	case bsid <= maxAC3BSID:
		return parseAC3(payload, maxFrame)
	case bsid >= minEAC3BSID && bsid <= maxEAC3BSID:
		return parseEAC3(payload, maxFrame)
	default:
		return syncframe{}, fmt.Errorf("bit stream identification %d is neither AC-3 (0..%d) nor E-AC-3 (%d..%d)",
			bsid, maxAC3BSID, minEAC3BSID, maxEAC3BSID)
	}
}

// parseAC3 reads an AC-3 (bsid <= 8) bit stream information header.
func parseAC3(payload []byte, maxFrame int) (syncframe, error) {
	r := bits.NewReader(bytes.NewReader(payload))
	r.Read(16) // syncword
	r.Read(16) // crc1
	fscod := r.Read(2)
	frmsizecod := r.Read(6)
	bsid := r.Read(5)
	bsmod := r.Read(3)
	acmod := r.Read(3)
	// The mix levels sit between acmod and lfeon and exist only for the channel
	// orders that use them (ETSI TS 102 366 §4.4.2), so lfeon cannot be read at
	// a fixed offset.
	if acmod&0x01 != 0 && acmod != 0x01 {
		r.Read(2) // cmixlev
	}
	if acmod&0x04 != 0 {
		r.Read(2) // surmixlev
	}
	if acmod == 0x02 {
		r.Read(2) // dsurmod
	}
	lfeon := r.Read(1)
	if err := r.AccError(); err != nil {
		return syncframe{}, fmt.Errorf("%w: %w", errMalformedAC3, err)
	}

	if int(fscod) >= len(mp4.AC3SampleRates) {
		return syncframe{}, fmt.Errorf("sample rate code %d is reserved", fscod)
	}
	if int(frmsizecod)>>1 >= len(mp4.AC3BitrateCodesKbps) {
		return syncframe{}, fmt.Errorf("frame size code %d is reserved", frmsizecod)
	}

	frame := syncframe{
		sampleRate: mp4.AC3SampleRates[fscod],
		blocks:     6, // an AC-3 syncframe is always six blocks of 256 samples
		codec:      api.CodecAC3,
		frameLen:   2 * ac3FrameWords(fscod, frmsizecod),
	}
	if err := checkFrameLen(frame.frameLen, len(payload), maxFrame); err != nil {
		return syncframe{}, err
	}

	record, err := encodeBox(&mp4.Dac3Box{
		FSCod: byte(fscod), BSID: byte(bsid), BSMod: byte(bsmod),
		ACMod: byte(acmod), LFEOn: byte(lfeon), BitRateCode: byte(frmsizecod >> 1),
	})
	if err != nil {
		return syncframe{}, err
	}
	frame.record = record
	return frame, nil
}

// ac3FrameWords is ATSC A/52's frame-size table as the arithmetic behind it:
// 1536 samples of the coded bitrate, in 16-bit words. Only 44.1 kHz needs the
// table's real shape — the division is inexact there, so the code's low bit
// selects the padded row.
func ac3FrameWords(fscod, frmsizecod uint) int {
	kbps := int(mp4.AC3BitrateCodesKbps[frmsizecod>>1])
	switch fscod {
	case 0: // 48 kHz
		return 2 * kbps
	case 1: // 44.1 kHz
		return 320*kbps/147 + int(frmsizecod&1)
	default: // 32 kHz
		return 3 * kbps
	}
}

// parseEAC3 reads an E-AC-3 (bsid 11..16) bit stream information header.
func parseEAC3(payload []byte, maxFrame int) (syncframe, error) {
	r := bits.NewReader(bytes.NewReader(payload))
	r.Read(16) // syncword
	strmtyp := r.Read(2)
	substreamid := r.Read(3)
	frmsiz := r.Read(11)
	fscod := r.Read(2)
	blocks, fscod2 := 0, uint(0)
	if fscod == 3 {
		fscod2 = r.Read(2)
		blocks = 6
	} else {
		blocks = eac3Blocks[r.Read(2)]
	}
	acmod := r.Read(3)
	lfeon := r.Read(1)
	bsid := r.Read(5)
	if err := r.AccError(); err != nil {
		return syncframe{}, fmt.Errorf("%w: %w", errMalformedAC3, err)
	}

	// M1 packages one independent substream per track. A dependent substream
	// (strmtyp 1) extends the channel layout of the frame before it, and an
	// additional program (substreamid > 0) is a second mix — both are real
	// E-AC-3 and neither is approximable by dropping frames, so both are
	// refused by name rather than half-carried.
	switch strmtyp {
	case 1:
		return syncframe{}, errors.New("E-AC-3 dependent substreams are not packaged in M1")
	case 3:
		return syncframe{}, errors.New("stream type 3 is reserved")
	}
	if substreamid != 0 {
		return syncframe{}, fmt.Errorf("E-AC-3 substream %d is a second program, which M1 does not package",
			substreamid)
	}
	if fscod == 3 {
		if fscod2 == 3 {
			return syncframe{}, errors.New("sample rate code 3 with fscod2 3 is reserved")
		}
		// The halved rates (24/22.05/16 kHz) exist and a dec3 box cannot state
		// them — its 2-bit rate code has no room — so they are refused by name
		// rather than described as something else.
		return syncframe{}, fmt.Errorf("the reduced sample rate %d Hz is not packaged in M1",
			mp4.AC3SampleRates[fscod2]/2)
	}

	frame := syncframe{
		sampleRate: mp4.AC3SampleRates[fscod],
		blocks:     blocks,
		codec:      api.CodecEAC3,
		frameLen:   2 * (int(frmsiz) + 1),
	}
	if err := checkFrameLen(frame.frameLen, len(payload), maxFrame); err != nil {
		return syncframe{}, err
	}

	// The data rate is not a header field the way AC-3's bitrate code is; it is
	// the arithmetic the frame states — bits per frame at frames per second —
	// which is also how a muxer fills dec3's 13-bit field.
	dataRate := frame.frameLen * 8 * frame.sampleRate / (blocks * ac3SamplesPerBlock) / 1000
	if dataRate > maxDec3DataRate {
		return syncframe{}, fmt.Errorf("a data rate of %d kbps does not fit a dec3 box", dataRate)
	}

	record, err := encodeBox(&mp4.Dec3Box{
		DataRate: uint16(dataRate),
		EC3Subs: []mp4.EC3Sub{{
			FSCod: byte(fscod), BSID: byte(bsid),
			ACMod: byte(acmod), LFEOn: byte(lfeon),
		}},
	})
	if err != nil {
		return syncframe{}, err
	}
	frame.record = record
	return frame, nil
}

// checkFrameLen is the framer's whole allocation posture: a declared length is
// checked against the header it needs, the configured bound, and the bytes
// that actually arrived, in that order, before a single byte of it is kept.
func checkFrameLen(frameLen, arrived, maxFrame int) error {
	switch {
	case frameLen <= ac3HeaderLen:
		return fmt.Errorf("a frame length of %d carries no payload after its header", frameLen)
	case frameLen > maxFrame:
		return fmt.Errorf("a frame length of %d exceeds the %d-byte bound", frameLen, maxFrame)
	case frameLen > arrived:
		return fmt.Errorf("a frame length of %d overruns the %d bytes that arrived", frameLen, arrived)
	default:
		return nil
	}
}

// encodeBox serializes one mp4 box, which is the record shape the packager
// decodes back. The whole box rather than its payload, so the record says what
// it is.
func encodeBox(box mp4.Box) ([]byte, error) {
	var out bytes.Buffer
	if err := box.Encode(&out); err != nil {
		return nil, fmt.Errorf("es: encoding the %s record: %w", box.Type(), err)
	}
	return out.Bytes(), nil
}
