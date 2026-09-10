//go:build ignore

// gen_dolby.go writes the committed AC-3 and E-AC-3 silence syncframes, and
// checks the committed ones against a fresh derivation.
//
//	go run gen_dolby.go            # rewrite silence/ac3-*.ac3 and silence/eac3-*.ec3
//	go run gen_dolby.go -check     # fail if the committed frames are not what ffmpeg derives
//
// It sits behind //go:build ignore for the reason gen.go beside it does: a tool
// that produces a package's assets must not be able to become an import of the
// package it feeds. Unlike gen.go it also needs ffmpeg, and that is the whole
// reason it is a second tool rather than two more rows in the first one.
// `make silence-check` is hermetic — the standard library and four bytes — which
// is why it runs inside `make check` on every machine and every runner; this
// derivation runs an encoder, so `make dolby-silence-check` belongs in the
// fixtures-check tier beside internal/channel's capture derivations, which are
// reproducible without being hermetic for exactly the same reason. The two
// tiers are not a ranking of how much the assets matter: they are a statement
// about what a machine has to have installed before the check can run at all.
//
// Why an encoder at all. The AAC silence frames beside these are written by the
// syntax that defines them — ISO/IEC 14496-3's max_sfb = 0 empties
// section_data(), scale_factor_data() and spectral_data() at once, so four bytes
// are provably the integer zero and no encoder is involved. AC-3 has no such
// field. An ATSC A/52 syncframe is a fixed-size container whose length is
// decided by frmsizecod before a single coefficient is coded, whose mantissas
// are bit-allocated from the exponents that precede them, and which therefore
// has no "carries nothing" state to write down: silence is 768 coded bytes, not
// an absent 768 bytes. So the bytes come from an encoder, and this tool's job is
// to pin exactly which encoder, which flags, and which frame of its output, so
// that the asset is reproducible rather than merely committed.
//
// What silence is, in AC-3, stated honestly. A frame coding an all-zero input
// allocates zero bits to every mantissa, and A/52 §7.3.4 says what a decoder
// does with a zero bit allocation: it substitutes a pseudo-random dither value,
// gated by the frame's own dithflag. So a conforming AC-3 decoder does not
// reproduce the integer zero the way an AAC decoder does for the frames next
// door — it reproduces the codec's dither floor, and two decoders of the same
// bytes disagree in the last bit. Measured once, out of band, on ffmpeg 9.0.1
// over twenty copies of each committed frame: the floating-point decoders peak
// at 8.4e-06 and 6.8e-06 of full scale, which is 0 or -1 in 16-bit — a
// -90.3 dBFS peak, and audibly nothing — while ffmpeg's fixed-point AC-3
// decoder (-c:a ac3_fixed) and macOS AudioToolbox (-c:a ac3_at, -c:a eac3_at)
// return 122880 and 365184 bytes of PCM with not one non-zero byte in either.
// That is the datum and not a test: it needs ffmpeg, and no test here may.
//
// Which frame to keep. An AC-3 encoder has a lookahead — the MDCT's 512-sample
// window hops 256 samples at a time — so the first frame out of it is the one a
// derivation should be most suspicious of. For a silent input it turns out not
// to matter: every one of the 63 syncframes in a two-second encode is
// byte-identical, at both layouts, on ffmpeg 9.0.1, and three separate runs of
// each command produced the same file. The tool skips the priming frame anyway
// and then requires every remaining frame to equal the one it keeps, so an
// ffmpeg that ever stops being uniform here fails the derivation rather than
// silently committing whichever frame happened to come out first.
//
// Why every field below is checked rather than just the byte count. A committed
// frame is only usable as filler for a live stream whose dac3 or dec3 record it
// matches across fscod, acmod, lfeon, bsid and the rate code, because those are
// what the shared init states (GEN-4) and because at a given fscod the rate code
// *is* the frame's byte length: a frame of the wrong length under the right init
// gives the muxer trun sizes the decoder does not expect. internal/slate's
// prepareDolby refuses anything it has no matching row for, so a derivation that
// quietly produced a different shape would not produce a wrong-sounding channel
// — it would produce a channel that stopped being fillable, which is a subtler
// thing to notice. Hence the assertion here, at derivation time.
//
// The two rows are the two shapes this tree exercises, read off
// internal/demux/testdata/capture-ac3.ts and capture-eac3.ts rather than chosen:
// 48 kHz stereo AC-3 at 192 kbps (768 bytes) and 48 kHz 5.1 E-AC-3 at 384 kbps
// (1536 bytes). A third shape is a row here, a frame beside it, and nothing
// else; it is not a change to prepareDolby.
package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
)

// derivedSeconds is how much silence is encoded before one frame is kept. Two
// seconds is 63 syncframes at either layout — long enough that "every frame is
// identical" is a claim about an encoder rather than about a handful of frames,
// and short enough that the derivation costs a fraction of a second.
const derivedSeconds = 2

// primingFrames is how many syncframes are dropped before one is kept. One
// frame is the encoder's MDCT lookahead; see the head comment for why the skip
// is belt and braces rather than load-bearing.
const primingFrames = 1

// ac3SamplesPerBlock and ac3SyncframeBlocks are A/52's own numbers. An AC-3
// syncframe is always six blocks; the E-AC-3 frames derived here declare six
// too, which is what makes both rows 1536 samples and lets one grid arithmetic
// serve them.
const (
	ac3SamplesPerBlock = 256
	ac3SyncframeBlocks = 6
)

// sampleRates is fscod's table (A/52 Table 5.1). Index 3 is reserved in AC-3 and
// selects fscod2's halved rates in E-AC-3, neither of which this tool derives.
var sampleRates = [...]int{48000, 44100, 32000}

// bitRates is bit_rate_code's table (A/52 Table 5.18), in kbit/s. The index is
// frmsizecod >> 1, which is also the dac3 record's own bit_rate_code field.
var bitRates = [...]int{
	32, 40, 48, 56, 64, 80, 96, 112, 128,
	160, 192, 224, 256, 320, 384, 448, 512, 576, 640,
}

// eac3Blocks is numblkscod's table: audio blocks per E-AC-3 syncframe.
var eac3Blocks = [...]int{1, 2, 3, 6}

// header is one syncframe read back, reduced to the fields the matrix matches on
// plus the length they imply.
type header struct {
	// eac3 says which syntax was read, because bsid alone decides that and the
	// two syntaxes state their rate in different fields.
	eac3 bool

	fscod, acmod, lfeon, bsid int

	// bitRateCode is dac3's own field, frmsizecod >> 1. AC-3 only.
	bitRateCode int

	// dataRate is dec3's own field, in kbit/s. E-AC-3 only.
	dataRate int

	// samples is the frame's coded duration in samples per channel.
	samples int

	// length is the whole syncframe including the sync word, which is also what
	// the mp4 sample carries (ETSI TS 102 366 Annex F).
	length int
}

// String renders a header the way the matrix in dolby.go and the refusal
// sentence there both name a row, so a failure here reads like the thing an
// operator would be told.
func (h header) String() string {
	rate := fmt.Sprintf("bit_rate_code %d (%d kbps)", h.bitRateCode, bitRates[h.bitRateCode])
	if h.eac3 {
		rate = fmt.Sprintf("data_rate %d kbps", h.dataRate)
	}
	return fmt.Sprintf("fscod %d (%d Hz), acmod %d, lfeon %d, bsid %d, %s, %d bytes, %d samples",
		h.fscod, sampleRates[h.fscod], h.acmod, h.lfeon, h.bsid, rate, h.length, h.samples)
}

// frames are the committed assets: one per Dolby shape internal/slate fills. The
// ffmpeg arguments are the whole derivation — anullsrc is the silence, the
// encoder and its bit rate decide the frame's length, and the channel layout
// decides acmod and lfeon — and want is what those arguments have to produce.
var frames = []struct {
	path string
	args []string
	want header
}{
	{
		path: "silence/ac3-silence-2.0-192k.ac3",
		args: []string{
			"-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=48000",
			"-c:a", "ac3", "-b:a", "192k", "-ac", "2", "-ar", "48000",
			"-t", strconv.Itoa(derivedSeconds), "-f", "ac3",
		},
		want: header{
			fscod: 0, acmod: 2, lfeon: 0, bsid: 8, bitRateCode: 10,
			samples: ac3SyncframeBlocks * ac3SamplesPerBlock, length: 768,
		},
	},
	{
		path: "silence/eac3-silence-5.1-384k.ec3",
		args: []string{
			"-f", "lavfi", "-i", "anullsrc=channel_layout=5.1:sample_rate=48000",
			"-c:a", "eac3", "-b:a", "384k", "-ac", "6", "-ar", "48000",
			"-t", strconv.Itoa(derivedSeconds), "-f", "eac3",
		},
		want: header{
			eac3:  true,
			fscod: 0, acmod: 7, lfeon: 1, bsid: 16, dataRate: 384,
			samples: ac3SyncframeBlocks * ac3SamplesPerBlock, length: 1536,
		},
	},
}

func main() {
	check := flag.Bool("check", false, "fail if the committed frames differ from a fresh derivation")
	flag.Parse()

	for _, frame := range frames {
		want, err := derive(frame.args, frame.want)
		if err != nil {
			fail("deriving %s: %v", frame.path, err)
		}

		if !*check {
			if err := os.WriteFile(frame.path, want, 0o644); err != nil {
				fail("writing %s: %v", frame.path, err)
			}
			fmt.Printf("%s: %s\n", frame.path, frame.want)
			continue
		}

		got, err := os.ReadFile(frame.path)
		if err != nil {
			fail("reading %s: %v", frame.path, err)
		}
		if !bytes.Equal(got, want) {
			fail("%s is %d bytes of %x… and this file derives %d bytes of %x…; run `make dolby-silence`",
				frame.path, len(got), got[:min(8, len(got))], len(want), want[:min(8, len(want))])
		}
		fmt.Printf("%s: %s, unchanged\n", frame.path, frame.want)
	}
}

// derive encodes silence with the given ffmpeg arguments and returns the one
// syncframe worth committing, having checked that the encoder produced the shape
// the row claims and that every frame after the priming one is the same bytes.
func derive(args []string, want header) ([]byte, error) {
	dir, err := os.MkdirTemp("", "dolby-silence")
	if err != nil {
		return nil, fmt.Errorf("a temporary directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()

	out := filepath.Join(dir, "silence")
	encode := exec.Command("ffmpeg", append(
		append([]string{"-hide_banner", "-loglevel", "error", "-y"}, args...), out)...)
	encode.Stderr = os.Stderr
	if err := encode.Run(); err != nil {
		return nil, fmt.Errorf("encoding silence: %w", err)
	}

	stream, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("reading the encode: %w", err)
	}

	// Walk the elementary stream frame by frame from its declared lengths rather
	// than by assuming the row's length and dividing: a stream whose frames are
	// not all the length the row claims has to be a failure with a frame number
	// in it, not a silently misaligned split.
	var kept []byte
	for off, index := 0, 0; off < len(stream); index++ {
		got, err := readSyncframe(stream[off:])
		if err != nil {
			return nil, fmt.Errorf("frame %d at byte %d: %w", index, off, err)
		}
		if got != want {
			return nil, fmt.Errorf("frame %d is %s;\n\tthe row says          %s", index, got, want)
		}
		frame := stream[off : off+got.length]

		switch {
		case index < primingFrames:
		case kept == nil:
			kept = bytes.Clone(frame)
		case !bytes.Equal(kept, frame):
			return nil, fmt.Errorf("frame %d differs from frame %d though both code the same silence;\n"+
				"\tthis encoder is no longer frame-uniform and the derivation cannot pick one frame for it",
				index, primingFrames)
		}
		off += got.length
	}
	if kept == nil {
		return nil, errors.New("the encode carried no frame after the priming one")
	}
	return kept, nil
}

// readSyncframe reads one AC-3 or E-AC-3 syncframe header.
//
// It is an independent reader rather than a call into internal/demux/es, and
// deliberately so: internal/slate/dolby_test.go reads these same committed bytes
// back through that framer, so the asset is described once here by the syntax
// and once there by the code that will meet it in production. Two readings that
// share an implementation would only prove the implementation agrees with
// itself.
func readSyncframe(payload []byte) (header, error) {
	if len(payload) < 8 {
		return header{}, fmt.Errorf("%d bytes is shorter than a syncframe header", len(payload))
	}
	if payload[0] != 0x0B || payload[1] != 0x77 {
		return header{}, errors.New("no AC-3 sync word")
	}

	// bsid sits at bits 40..44 in both syntaxes — the one deliberate overlap
	// between them, and the only way to know which header layout follows.
	if bsid := payload[5] >> 3; bsid <= 8 {
		return readAC3(payload)
	} else if bsid < 11 || bsid > 16 {
		return header{}, fmt.Errorf("bit stream identification %d is neither AC-3 nor E-AC-3", bsid)
	}
	return readEAC3(payload)
}

// readAC3 reads an AC-3 (bsid <= 8) bit stream information header.
func readAC3(payload []byte) (header, error) {
	r := &reader{buf: payload}
	r.read(16) // syncword
	r.read(16) // crc1
	fscod := r.read(2)
	frmsizecod := r.read(6)
	bsid := r.read(5)
	r.read(3) // bsmod
	acmod := r.read(3)
	// The mix levels sit between acmod and lfeon and exist only for the channel
	// orders that use them (A/52 §5.4.2), so lfeon is not at a fixed offset.
	if acmod&0x01 != 0 && acmod != 0x01 {
		r.read(2) // cmixlev
	}
	if acmod&0x04 != 0 {
		r.read(2) // surmixlev
	}
	if acmod == 0x02 {
		r.read(2) // dsurmod
	}
	lfeon := r.read(1)
	if r.over {
		return header{}, errors.New("the syncframe header is truncated")
	}
	if fscod >= len(sampleRates) {
		return header{}, fmt.Errorf("sample rate code %d is reserved", fscod)
	}
	if frmsizecod>>1 >= len(bitRates) {
		return header{}, fmt.Errorf("frame size code %d is reserved", frmsizecod)
	}

	// A/52 Table 5.18 as the arithmetic behind it: 1536 samples of the coded bit
	// rate, in 16-bit words. Only 44.1 kHz needs the table's real shape — the
	// division is inexact there, so frmsizecod's low bit selects the padded row,
	// which is also the one place where a dac3 record's bit_rate_code does not
	// pin the frame's byte length on its own.
	kbps := bitRates[frmsizecod>>1]
	words := 2 * kbps
	switch fscod {
	case 1:
		words = 320*kbps/147 + frmsizecod&1
	case 2:
		words = 3 * kbps
	}

	return header{
		fscod: fscod, acmod: acmod, lfeon: lfeon, bsid: bsid,
		bitRateCode: frmsizecod >> 1,
		samples:     ac3SyncframeBlocks * ac3SamplesPerBlock,
		length:      2 * words,
	}, nil
}

// readEAC3 reads an E-AC-3 (bsid 11..16) bit stream information header.
func readEAC3(payload []byte) (header, error) {
	r := &reader{buf: payload}
	r.read(16) // syncword
	strmtyp := r.read(2)
	substreamid := r.read(3)
	frmsiz := r.read(11)
	fscod := r.read(2)
	if fscod == 3 {
		return header{}, errors.New("the reduced sample rates a dec3 box cannot state are not derived here")
	}
	blocks := eac3Blocks[r.read(2)]
	acmod := r.read(3)
	lfeon := r.read(1)
	bsid := r.read(5)
	if r.over {
		return header{}, errors.New("the syncframe header is truncated")
	}
	if strmtyp != 0 || substreamid != 0 {
		return header{}, fmt.Errorf("stream type %d substream %d is not an independent first substream",
			strmtyp, substreamid)
	}

	length := 2 * (frmsiz + 1)

	// The data rate is not a header field the way AC-3's bit_rate_code is; it is
	// the arithmetic the frame states — bits per frame at frames per second —
	// which is also how a muxer fills dec3's 13-bit field, and so the number
	// internal/demux puts in the record this frame has to match.
	return header{
		eac3:  true,
		fscod: fscod, acmod: acmod, lfeon: lfeon, bsid: bsid,
		dataRate: length * 8 * sampleRates[fscod] / (blocks * ac3SamplesPerBlock) / 1000,
		samples:  blocks * ac3SamplesPerBlock,
		length:   length,
	}, nil
}

// reader is an MSB-first bit reader, which is the only order MPEG bitstreams
// have. It saturates rather than panicking on a short buffer, and says so in
// over, because a truncated frame is an input this tool meets and not a bug in
// it.
type reader struct {
	buf  []byte
	pos  int
	over bool
}

// read returns the next n bits.
func (r *reader) read(n int) int {
	value := 0
	for range n {
		if r.pos >= 8*len(r.buf) {
			r.over = true
			return 0
		}
		bit := r.buf[r.pos/8] >> (7 - r.pos%8) & 1
		value = value<<1 | int(bit)
		r.pos++
	}
	return value
}

func fail(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "gen_dolby: "+format+"\n", args...)
	os.Exit(1)
}
