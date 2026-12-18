package es

import (
	"bytes"
	"errors"
	"fmt"

	"github.com/Eyevinn/mp4ff/aac"

	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// adtsHeaderLen is the fixed part of an ADTS header; the CRC form adds two more.
const (
	adtsHeaderLen    = 7
	adtsHeaderCRCLen = 9

	// maxAACSampleEntryRate is the largest integer sample rate M1's ISO audio
	// sample entry can carry. ADTS can signal 88.2 and 96 kHz, but accepting
	// either would defer the refusal until a reconfiguration reaches the
	// packager, turning hostile input into a channel restart (ING-12).
	maxAACSampleEntryRate = 1<<16 - 1

	// minAACChannelConfiguration and maxAACChannelConfiguration bound the
	// three-bit channel_configuration to the layouts this node carries end to
	// end, which is mono and stereo.
	//
	// The ceiling is the slate's rather than the packager's. describeAAC copies
	// whatever count the AudioSpecificConfig declares into the mp4a sample entry,
	// so 3 through 7 — 7 being 7.1 — would be described faithfully and would play,
	// and that is exactly what makes admitting one dangerous: internal/slate
	// commits one silence frame per channel configuration and has committed 1 and
	// 2 (GEN-3), so such a track runs until the first outage and then has no
	// filler. The refusal has to be taken here or not at all.
	//
	// The floor is 0, which is not a count. It defers the layout to a
	// program_config_element inside the raw data block, so the header declares
	// nothing about it, encodeAudioSpecificConfig copies the nothing, and the
	// sample entry and the playlist's CHANNELS both describe a zero-channel track.
	minAACChannelConfiguration = 1
	maxAACChannelConfiguration = 2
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

	// Frame and build the whole PES in one pass against local epoch state, then
	// commit it. A malformed tail must not leave units or a parameter-set change
	// behind for the caller to observe after Parse returns an error.
	announced := p.announced
	asc := bytes.Clone(p.asc)
	var (
		sets              *api.ParamSets
		units             []api.MediaUnit
		cumulativeSamples int64
		sampleRate        int
	)
	for off := 0; off < len(frame.Payload); {
		header, err := parseADTSHeader(frame.Payload[off:], p.maxFrame)
		if err != nil {
			return nil, fmt.Errorf("es: framing ADTS at byte %d of %d: %w", off, len(frame.Payload), err)
		}
		if err := validateADTSForM1(header); err != nil {
			return nil, err
		}
		if sampleRate != 0 && header.sampleRate != sampleRate {
			return nil, fmt.Errorf("es: an ADTS PES changes sample rate from %d to %d Hz",
				sampleRate, header.sampleRate)
		}
		sampleRate = header.sampleRate

		encoded, err := encodeAudioSpecificConfig(header)
		if err != nil {
			return nil, err
		}
		var epoch *api.ParamSets
		if !announced || !bytes.Equal(encoded, asc) {
			asc, announced = encoded, true
			epoch = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{encoded}}
			sets = epoch
		}

		unit := api.MediaUnit{
			Payload:      bytes.Clone(frame.Payload[off+header.length : off+header.frameLen]),
			PTS:          frame.PTS + cumulativeSamples*mpegTSTimescale/int64(header.sampleRate),
			RandomAccess: true,
		}
		unit.DTS = unit.PTS
		if epoch != nil {
			unit.ParamSets = epoch
		}
		units = append(units, unit)
		cumulativeSamples += int64(header.blocks) * samplesPerBlock
		off += header.frameLen
	}
	p.asc, p.announced = asc, announced
	*out = append(*out, units...)
	return sets, nil
}

func validateADTSForM1(header adtsHeader) error {
	if header.objectType != int(aac.AAClc) {
		// An ADTS header states object types 1 to 4 only, so this refuses 1, 3
		// and 4 (Main, SSR, LTP). HE-AAC is never seen here: ADTS cannot state
		// SBR or PS, so its header says LC and it is packaged as LC (mp4a.40.2)
		// at its core rate, half the output rate (docs/user-guide.md).
		return fmt.Errorf("es: AAC object type %d is not AAC-LC, which is the only one M1 packages",
			header.objectType)
	}
	if header.sampleRate > maxAACSampleEntryRate {
		return fmt.Errorf("es: an AAC sampling frequency of %d Hz does not fit M1's mp4a sample entry",
			header.sampleRate)
	}
	if header.channels < minAACChannelConfiguration || header.channels > maxAACChannelConfiguration {
		// Nothing bounded this field, so a corrupted header reading as six
		// channels was copied into the AudioSpecificConfig, differed from the
		// announced one, and opened an epoch — a Configuration for a 5.1 track
		// nobody fed and the slate cannot fill. The consequence arrived later and
		// somewhere else, as a WARN about a missing silence frame (#148, ING-12).
		return fmt.Errorf("es: an AAC channel_configuration of %d is neither mono nor stereo, which are the only two M1 packages and the only two its slate can fill",
			header.channels)
	}
	return nil
}

func encodeAudioSpecificConfig(header adtsHeader) ([]byte, error) {
	config := aac.AudioSpecificConfig{
		ObjectType:           byte(header.objectType),
		ChannelConfiguration: byte(header.channels),
		SamplingFrequency:    header.sampleRate,
	}
	var encoded bytes.Buffer
	if err := config.Encode(&encoded); err != nil {
		return nil, fmt.Errorf("es: encoding the AudioSpecificConfig: %w", err)
	}
	return encoded.Bytes(), nil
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

	// aac.FrequencyTable is the ADTS sampling_frequency_index table. Index 13 and
	// 14 are reserved and 15 means "explicit", which ADTS cannot carry — the table
	// holds none of the three, so all are refused rather than guessed at.
	frequencyIndex := payload[2] & 0x3C >> 2
	rate, ok := aac.FrequencyTable[frequencyIndex]
	if !ok {
		return adtsHeader{}, fmt.Errorf("sampling frequency index %d is reserved", frequencyIndex)
	}
	header.sampleRate = rate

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
