package paramsets

import (
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The edges of the bounds paramsets.go states as constants, each held from both
// sides with the value written out: a test that took its case from the constant
// would agree with a constant that had moved.

// packASC writes an AudioSpecificConfig (ISO/IEC 14496-3 1.6.2.1): the object
// type, the sampling frequency index with its explicit 24-bit value behind the
// escape index 15, and the channel configuration.
func packASC(objectType, frequencyIndex, explicitFrequency, channelConfiguration uint) []byte {
	var (
		out   []byte
		acc   uint64
		nbits int
	)
	put := func(value uint, width int) {
		acc = acc<<width | uint64(value)
		nbits += width
	}
	put(objectType, 5)
	put(frequencyIndex, 4)
	if frequencyIndex == 15 {
		put(explicitFrequency, 24)
	}
	put(channelConfiguration, 4)
	for ; nbits%8 != 0; nbits++ {
		acc <<= 1
	}
	for shift := nbits - 8; shift >= 0; shift -= 8 {
		out = append(out, byte(acc>>shift))
	}
	return out
}

// TestAnAACSampleEntryTakesAnIntegerRateOfSixteenBitsAndNoMore: the mp4a sample
// entry's samplerate is 16.16 fixed point (ISO/IEC 14496-12 §12.2.3.2), so 65 535
// Hz is the largest integer rate it can state. The one refusal beside this is
// 1 MHz, which any bound up to 999 999 passes; the 96 kHz entry is the one a
// doubled bound lets through.
func TestAnAACSampleEntryTakesAnIntegerRateOfSixteenBitsAndNoMore(t *testing.T) {
	for _, c := range []struct {
		name   string
		asc    []byte
		refuse bool
	}{
		{"96 kHz, frequency index 0", packASC(2, 0, 0, 2), true},
		{"65 536 Hz, by the escape index", packASC(2, 15, 65536, 2), true},
		{"65 535 Hz, by the escape index", packASC(2, 15, 65535, 2), false},
		{"48 kHz, frequency index 3", packASC(2, 3, 0, 2), false},
	} {
		_, _, _, err := AudioCodecString(api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{c.asc}})
		switch {
		case c.refuse && (err == nil || !strings.Contains(err.Error(), "does not fit")):
			t.Errorf("%s: AudioCodecString returned %v, want a refusal saying it does not fit", c.name, errString(err))
		case !c.refuse && err != nil:
			t.Errorf("%s was refused: %v", c.name, err)
		}
	}
}

// TestAnAACChannelConfigurationOfThreeIsRefused is the channel bound's upper
// edge: this build packages mono and stereo, the two channel sets internal/slate
// has silence for. Configuration 6 is the one other refusal, which any bound up
// to 5 passes; 3 is the first past stereo.
func TestAnAACChannelConfigurationOfThreeIsRefused(t *testing.T) {
	for _, c := range []struct {
		channels uint
		refuse   bool
	}{{1, false}, {2, false}, {3, true}, {4, true}} {
		_, _, got, err := AudioCodecString(api.ParamSets{
			Codec: api.CodecAAC, Records: [][]byte{packASC(2, 3, 0, c.channels)}})
		switch {
		case c.refuse && (err == nil || !strings.Contains(err.Error(), "neither mono nor stereo")):
			t.Errorf("channel configuration %d: AudioCodecString returned %v, want it refused as neither mono nor stereo",
				c.channels, errString(err))
		case !c.refuse && (err != nil || got != int(c.channels)):
			t.Errorf("channel configuration %d: read %d channels, error %v", c.channels, got, errString(err))
		}
	}
}

// TestAnHRDCpbCountIsBoundedAtThirtyOneAndNotBefore: ISO/IEC 14496-10 E.2.2 puts
// cpb_cnt_minus1 in [0, 31]. The refusals beside it are 1000 and 2^24, which any
// bound from 32 up to 999 passes, and the accepted counts are at most 1. A count
// above one is cut after its second entry by craftHRDSPS: the walk reads the
// count first, and the bits behind it need not exist.
func TestAnHRDCpbCountIsBoundedAtThirtyOneAndNotBefore(t *testing.T) {
	hrd := func(count uint) *avcHRD {
		return &avcHRD{cpbCntMinus1: count, bitRateValueMinus1: 1, cpbSizeValueMinus1: 1}
	}
	if err := refuseUnboundedHRD(craftHRDSPS(1, hrd(31), nil)); err != nil {
		t.Errorf("a cpb_cnt_minus1 of 31 was refused: %v", err)
	}
	err := refuseUnboundedHRD(craftHRDSPS(1, hrd(32), nil))
	if err == nil || !strings.Contains(err.Error(), "cpb_cnt_minus1 = 32") {
		t.Errorf("a cpb_cnt_minus1 of 32 returned %v, want it refused by name", errString(err))
	}
}
