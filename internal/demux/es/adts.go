package es

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/Eyevinn/mp4ff/aac"

	"github.com/Eyevinn/fluxpackr/internal/demux/pes"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// adtsHeaderLen is the fixed part of an ADTS header; the CRC form adds two more.
const (
	adtsHeaderLen    = 7
	adtsHeaderCRCLen = 9
)

// samplesPerBlock is one AAC raw data block. An ADTS header may declare several
// blocks in one frame, which is why the per-frame sample count is derived rather
// than assumed to be 1024.
const samplesPerBlock = 1024

// mpegTSTimescale is the 90 kHz clock every MPEG-2 TS timestamp is counted in.
// The per-frame timestamp arithmetic below is exact integer arithmetic on it: at
// 48 kHz one 1024-sample frame is 1920 ticks with no remainder, and at a rate
// where it is not, truncating once per frame instead of accumulating a float is
// the difference between a drift a segment absorbs and one it does not.
const mpegTSTimescale = 90000

// samplingFrequencies is the ADTS sampling_frequency_index table. Index 13 and 14
// are reserved and 15 means "explicit", which ADTS cannot carry — all three are
// refused rather than guessed at.
var samplingFrequencies = [...]int{
	96000, 88200, 64000, 48000, 44100, 32000,
	24000, 22050, 16000, 12000, 11025, 8000, 7350,
}

// ADTS frames an AAC elementary stream carried as ADTS.
//
// The framer is in-house (reuse risk R-3). What mp4ff supplies and this uses is
// the AudioSpecificConfig encoder: the configuration an mp4 sample entry states
// once is exactly what an ADTS header states in every frame, so it is derived from
// the first header rather than read out of a container — which is also where the
// committed golden unit stream got it, and is why the two agree.
type ADTS struct {
	maxFrame int

	asc       []byte
	announced bool
}

// NewADTS returns an ADTS framer bounded by maxFrame bytes per frame.
func NewADTS(maxFrame int) *ADTS {
	if maxFrame <= 0 {
		maxFrame = defaultMaxNALU
	}
	return &ADTS{maxFrame: maxFrame}
}

// Parse frames one PES payload into the access units it carries.
//
// An audio PES packet holds several frames behind one timestamp, so every frame
// after the first gets a timestamp derived from the sample rate the header
// declared. Every audio frame is a random-access point, which is what makes the
// audio track's segment boundary a choice about which frame rather than about
// whether one is available (TIME-4).
func (p *ADTS) Parse(frame pes.Frame, out *[]api.MediaUnit) (*api.ParamSets, error) {
	if !frame.HasPTS {
		return nil, errors.New("es: an audio PES packet arrived with no presentation timestamp")
	}

	var (
		sets  *api.ParamSets
		index int
		off   int
	)
	for off < len(frame.Payload) {
		header, err := parseADTSHeader(frame.Payload[off:], p.maxFrame)
		if err != nil {
			return sets, fmt.Errorf("es: framing ADTS at byte %d of %d: %w", off, len(frame.Payload), err)
		}

		epoch, err := p.epoch(header)
		if err != nil {
			return sets, err
		}
		if epoch != nil {
			sets = epoch
		}

		step := int64(header.blocks) * samplesPerBlock * mpegTSTimescale / int64(header.sampleRate)
		unit := api.MediaUnit{
			Payload:      bytes.Clone(frame.Payload[off+header.length : off+header.frameLen]),
			PTS:          frame.PTS + int64(index)*step,
			RandomAccess: true,
		}
		unit.DTS = unit.PTS
		if epoch != nil {
			unit.ParamSets = epoch
		}
		*out = append(*out, unit)

		off += header.frameLen
		index++
	}
	return sets, nil
}

// epoch decides whether this header opens a new parameter-set epoch.
func (p *ADTS) epoch(header adtsHeader) (*api.ParamSets, error) {
	if header.objectType != int(aac.AAClc) {
		// HE-AAC and its SBR/PS signalling are out of the MVP, and packaging one
		// as if it were AAC-LC would produce an init segment a player trusts and
		// a decoder rejects.
		return nil, fmt.Errorf("es: AAC object type %d is not AAC-LC, which is the only one M1 packages",
			header.objectType)
	}

	config := aac.AudioSpecificConfig{
		ObjectType:           byte(header.objectType),
		ChannelConfiguration: byte(header.channels),
		SamplingFrequency:    header.sampleRate,
	}
	var encoded bytes.Buffer
	if err := config.Encode(&encoded); err != nil {
		return nil, fmt.Errorf("es: encoding the AudioSpecificConfig: %w", err)
	}

	asc := encoded.Bytes()
	if p.announced && bytes.Equal(asc, p.asc) {
		return nil, nil
	}
	p.asc, p.announced = asc, true
	return &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{asc}}, nil
}

// adtsHeader is one ADTS header, reduced to what framing and describing a track
// need.
type adtsHeader struct {
	// length is the header's own size — 7 bytes, or 9 with a CRC.
	length int

	// frameLen is the whole frame including the header, which is what the format
	// counts.
	frameLen int

	objectType int
	sampleRate int
	channels   int
	blocks     int
}

// parseADTSHeader reads one header and checks it against the bytes that arrived.
//
// The sync word alone is not enough: 0xFFF appears in coded audio often enough
// that a framer resynchronizing on it will find one inside a frame it lost track
// of. So every field that can be checked is — the layer bits, the sampling
// frequency index, the header length against the frame length, and the frame
// length against the payload — and a header that fails any of them is an error
// rather than a resynchronization point.
func parseADTSHeader(payload []byte, maxFrame int) (adtsHeader, error) {
	if len(payload) < adtsHeaderLen {
		return adtsHeader{}, fmt.Errorf("%d bytes is shorter than an ADTS header", len(payload))
	}
	if payload[0] != 0xFF || payload[1]&0xF0 != 0xF0 {
		return adtsHeader{}, errors.New("no ADTS sync word")
	}
	if payload[1]&0x06 != 0 {
		return adtsHeader{}, errors.New("the layer field is not zero, so this is not AAC")
	}

	header := adtsHeader{
		length:     adtsHeaderLen,
		objectType: int(payload[2]&0xC0>>6) + 1,
		channels:   int(payload[2]&0x01)<<2 | int(payload[3]&0xC0>>6),
		blocks:     int(payload[6]&0x03) + 1,
	}
	if payload[1]&0x01 == 0 {
		header.length = adtsHeaderCRCLen
	}

	frequencyIndex := int(payload[2] & 0x3C >> 2)
	if frequencyIndex >= len(samplingFrequencies) {
		return adtsHeader{}, fmt.Errorf("sampling frequency index %d is reserved", frequencyIndex)
	}
	header.sampleRate = samplingFrequencies[frequencyIndex]

	header.frameLen = int(payload[3]&0x03)<<11 | int(payload[4])<<3 | int(payload[5]&0xE0>>5)
	switch {
	case header.frameLen <= header.length:
		return adtsHeader{}, fmt.Errorf("a frame length of %d carries no payload after a %d-byte header",
			header.frameLen, header.length)
	case header.frameLen > maxFrame:
		return adtsHeader{}, fmt.Errorf("a frame length of %d exceeds the %d-byte bound", header.frameLen, maxFrame)
	case header.frameLen > len(payload):
		return adtsHeader{}, fmt.Errorf("a frame length of %d overruns the %d bytes that arrived",
			header.frameLen, len(payload))
	}
	return header, nil
}
