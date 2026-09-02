//go:build ignore

// gen.go writes the committed AAC-LC silence access units, and checks the
// committed ones against a fresh derivation.
//
//	go run gen.go            # rewrite silence/*.aac
//	go run gen.go -check     # fail if the committed frames are not what this file says
//
// It sits behind //go:build ignore for the reason internal/channel/gen.go and
// pkg/api/gen.go do: a tool that produces a package's assets must not be able to
// become an import of the package it feeds.
//
// Why a tool rather than a literal. GEN-3 named `assets.AACSilence48kStereo`
// from dash24_7, which is unpublished (risk R-1), so the frame is produced here
// instead. Six bytes are short enough to paste into a source file and long
// enough that nobody reading them afterwards could say what they mean — and a
// wrong silence frame is not a build failure, it is a channel that plays a burst
// of noise every 21 ms for the length of an outage. So the bytes are written by
// the syntax that defines them, field by field, and both the meaning and the
// derivation are reviewable.
//
// What silence is, in AAC. An AAC-LC frame reconstructs 1024 samples per channel
// by inverse-MDCT over its spectral coefficients and overlap-add with the
// previous frame's window. A frame that carries *no* spectral coefficients
// therefore reconstructs exactly zero — not approximately, not below an audible
// threshold, but the integer zero, for every sample and every channel, from the
// first frame after a decoder reset onwards. ISO/IEC 14496-3's
// individual_channel_stream reaches that state with one field: max_sfb = 0 in
// ics_info() empties section_data(), scale_factor_data() and spectral_data() at
// once, because all three loop to max_sfb. The three tool-presence flags are
// cleared beside it so that no pulse, TNS or gain-control payload can put
// anything back.
//
// That is the whole of the frame, which is why it is four bytes for mono and six
// for stereo — smaller than any encoder's idea of silence, and byte-for-byte
// deterministic in a way an encoder's output is not (AD-3, HA-4). The sampling
// rate is deliberately not part of it: a raw_data_block says nothing about the
// rate, so these same bytes are the 48 kHz silence frame TIME-2 asks for and
// would be the 44.1 kHz one too.
//
// internal/slate/aac_test.go reads the committed frames back and re-derives the
// same fields with an independent bit reader, so `make check` proves what the
// bytes mean without running this tool. The syntax argument was also checked
// against a decoder once, out of band, because an argument from a specification
// is worth one measurement: twenty of each frame wrapped in ADTS headers and
// decoded by ffmpeg 9.0.1 to s16le gave 40960 and 81920 bytes of PCM with not one
// non-zero byte in either. That is a datum, not a test — it needs ffmpeg, and no
// test here may.
package main

import (
	"bytes"
	"flag"
	"fmt"
	"os"
)

// The raw_data_block syntactic elements this file writes (ISO/IEC 14496-3,
// Table 4.71). ID_SCE is a single channel element, ID_CPE a channel pair, and
// ID_END terminates the block.
const (
	idSCE = 0x0
	idCPE = 0x1
	idEND = 0x7
)

// globalGain is the frame's scalefactor base. It is irrelevant to the output —
// there are no scalefactor bands for it to scale — and is written as 128 rather
// than 0 so that the committed bytes are recognisably a coded frame rather than
// a run of padding a tool might mistake for one.
const globalGain = 128

// frames are the committed assets: one per channel configuration internal/slate
// fills. Mono and stereo are the two the capture fixtures cover and the two
// GEN-3 names; a 5.1 layout would be a channel_configuration of 6 and a
// different element sequence (front CPE, front SCE, back CPE, LFE), which is a
// new entry here and a new case in aac.go, not a reinterpretation of these.
var frames = []struct {
	path     string
	channels int
}{
	{path: "silence/aac-lc-silence-1ch.aac", channels: 1},
	{path: "silence/aac-lc-silence-2ch.aac", channels: 2},
}

func main() {
	check := flag.Bool("check", false, "fail if the committed frames differ from a fresh derivation")
	flag.Parse()

	for _, frame := range frames {
		want := silence(frame.channels)

		if !*check {
			if err := os.WriteFile(frame.path, want, 0o644); err != nil {
				fail("writing %s: %v", frame.path, err)
			}
			fmt.Printf("%s: %d bytes, %d channel(s)\n", frame.path, len(want), frame.channels)
			continue
		}

		got, err := os.ReadFile(frame.path)
		if err != nil {
			fail("reading %s: %v", frame.path, err)
		}
		if !bytes.Equal(got, want) {
			fail("%s is %x and this file derives %x; run `go run gen.go`", frame.path, got, want)
		}
		fmt.Printf("%s: %d bytes, unchanged\n", frame.path, len(got))
	}
}

// silence writes one raw_data_block carrying no spectral data for the given
// channel count.
func silence(channels int) []byte {
	var w bits

	switch channels {
	case 1:
		w.write(idSCE, 3)
		w.write(0, 4) // element_instance_tag
		// A lone channel has no common window to share, so its
		// individual_channel_stream() carries the ics_info() itself.
		channelStream(&w, true)
	case 2:
		w.write(idCPE, 3)
		w.write(0, 4) // element_instance_tag
		w.write(1, 1) // common_window: one ics_info() for both channels
		icsInfo(&w)
		w.write(0, 2) // ms_mask_present: no mid/side, which needs no mask
		// Both channels read the shared ics_info() above, so each one is a
		// global_gain and the three tool flags and nothing else.
		channelStream(&w, false)
		channelStream(&w, false)
	default:
		fail("no silence frame is defined for %d channels", channels)
	}

	w.write(idEND, 3)
	return w.aligned()
}

// icsInfo writes ics_info() for a long window with no scalefactor bands. max_sfb
// = 0 is the field that makes the frame silent: section_data(),
// scale_factor_data() and spectral_data() all loop to it, so all three are
// empty and every spectral coefficient is zero.
func icsInfo(w *bits) {
	w.write(0, 1) // ics_reserved_bit
	w.write(0, 2) // window_sequence: ONLY_LONG_SEQUENCE
	w.write(0, 1) // window_shape: sine, which is what overlap-adds with zero to zero
	w.write(0, 6) // max_sfb
	w.write(0, 1) // predictor_data_present
}

// channelStream writes the part of individual_channel_stream() that survives an
// empty ics_info(): the gain nothing is scaled by, and the three flags that
// would otherwise let a payload put spectral content back. section_data(),
// scale_factor_data() and spectral_data() sit between them in the syntax and
// write nothing at max_sfb = 0, which is the point.
func channelStream(w *bits, ownWindow bool) {
	w.write(globalGain, 8)
	if ownWindow {
		icsInfo(w)
	}
	w.write(0, 1) // pulse_data_present
	w.write(0, 1) // tns_data_present
	w.write(0, 1) // gain_control_data_present
}

// bits is an MSB-first bit writer, which is the only order MPEG bitstreams have.
type bits struct {
	out  []byte
	acc  uint32
	held uint
}

// write appends the low n bits of v.
func (b *bits) write(v uint32, n uint) {
	b.acc = b.acc<<n | v&(1<<n-1)
	b.held += n
	for b.held >= 8 {
		b.held -= 8
		b.out = append(b.out, byte(b.acc>>b.held))
	}
}

// aligned finishes the block with byte_alignment()'s zero padding.
func (b *bits) aligned() []byte {
	if b.held > 0 {
		b.write(0, 8-b.held)
	}
	return b.out
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "gen: "+format+"\n", args...)
	os.Exit(1)
}
