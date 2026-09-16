//go:build ignore

// gencorpus.go writes the CMAF-Ingest fragment decoder's fuzz seed corpus: the
// four allocation shapes mp4ff v0.56.0 bounded, three of them wrapped in the
// CMAF header that would carry them onto this door and one in a fragment.
//
//	go run gencorpus.go            # rewrite testdata/fuzz/FuzzCMAFIngestFragment/*
//	go run gencorpus.go -check     # fail if the committed seeds are not what this derives
//
// It sits behind //go:build ignore for the reason internal/channel/gen.go does:
// a tool that produces a package's fixtures must not be able to become an
// import of the package it feeds. It needs ffmpeg for nothing — every byte it
// writes is derived here — but the HEVC records it wraps the malformed VPS
// beside were read off an x265 init segment once and are quoted below with the
// command that produced them.
//
// The three parameter-set shapes are found by a deterministic randomized search
// over short NAL units, each accepted only when the parser's own refusal names
// the bounded field, so a seed cannot silently stop reaching the clause it is
// there for. The sgpd/alst shape is constructed, because its underflow is a
// length relation and not a bit pattern.
//
// The seeds are therefore reproducible rather than opaque, which is this
// repository's rule about a committed asset nothing re-derives (the
// silence-check rationale in the Makefile).
package main

import (
	"bytes"
	"encoding/binary"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"
)

// The good records every wrapper needs beside the malformed one: what ffmpeg
// 9.0.1's dash muxer wrote for internal/channel/testdata/capture.ts.
const (
	goodSPS = "6764001facb402802dd808800000030080000019078c1950"
	goodPPS = "68ef3cb0"
)

func main() {
	check := flag.Bool("check", false, "compare the committed corpus with a fresh derivation")
	flag.Parse()

	out := filepath.Join("testdata", "fuzz", "FuzzCMAFIngestFragment")
	if flag.NArg() == 1 {
		out = flag.Arg(0)
	}
	verify = *check

	pps := search("malformed-pps", 7, []byte{0x68}, "num_slice_groups_minus1",
		func(b []byte) error { _, err := avc.ParsePPSNALUnit(b, nil); return err })
	sps := search("malformed-sps", 12, []byte{0x67}, "num_ref_frames_in_pic_order_cnt_cycle",
		func(b []byte) error { _, err := avc.ParseSPSNALUnit(b, true); return err })
	vps := search("malformed-vps", 33, []byte{0x40, 0x01}, "vps_num_hrd_parameters",
		func(b []byte) error { _, err := hevc.ParseVPSNALUnit(b); return err })

	write(out, "init-avcc-malformed-pps-7-bytes", avcInit(unhex(goodSPS), pps))
	write(out, "init-avcc-malformed-sps", avcInit(sps, unhex(goodPPS)))
	write(out, "init-hvcc-malformed-vps-33-bytes", hevcInit(vps))
	write(out, "fragment-traf-sgpd-alst-underflow-32-bytes", sgpdFragment())
	write(out, "fragment-traf-sgpd-alst-description-larger-than-the-box", sgpdOverrun())
	write(out, "fragment-sgpd-behind-a-child-that-declares-more-than-it-consumes", sgpdBehindAFatChild())
}

func search(name string, size int, header []byte, want string, parse func([]byte) error) []byte {
	r := rand.New(rand.NewSource(0x158))
	body := make([]byte, size-len(header))
	for tries := range 20_000_000 {
		r.Read(body)
		candidate := append(append([]byte{}, header...), body...)
		if err := parse(candidate); err != nil && strings.Contains(err.Error(), want) {
			fmt.Fprintf(os.Stderr, "%s: %d tries, %x — %v\n", name, tries, candidate, err)
			return candidate
		}
	}
	panic(name + ": not found")
}

// avcInit is a CMAF header whose avcC carries the given records verbatim.
//
// The avcC is built from the struct rather than through mp4.CreateAvcC, which
// parses the SPS and would refuse a malformed one — the point of the seed is
// that a header carrying it decodes and hands the record on.
func avcInit(sps, pps []byte) []byte {
	init := mp4.CreateEmptyInit()
	trak := init.AddEmptyTrack(90000, "video", "und")
	if err := trak.SetAVCDescriptor("avc1", [][]byte{unhex(goodSPS)}, [][]byte{unhex(goodPPS)}, true); err != nil {
		panic(err)
	}
	entry := init.Moov.Trak.Mdia.Minf.Stbl.Stsd.AvcX
	replace(entry, "avcC", &mp4.AvcCBox{DecConfRec: avc.DecConfRec{
		AVCProfileIndication: 0x64,
		ProfileCompatibility: 0x00,
		AVCLevelIndication:   0x1f,
		SPSnalus:             [][]byte{sps},
		PPSnalus:             [][]byte{pps},
		ChromaFormat:         1,
		NoTrailingInfo:       true,
	}})
	return encode(init)
}

// hevcInit is a CMAF header whose hvcC carries the given VPS verbatim.
func hevcInit(vps []byte) []byte {
	init := mp4.CreateEmptyInit()
	trak := init.AddEmptyTrack(90000, "video", "und")
	// A real hvcC needs a parseable SPS, so one is built the ordinary way and
	// its VPS array is then replaced.
	// Real records, read off an x265 init segment with mp4ff on 2026-09-15:
	//   ffmpeg -f lavfi -i testsrc2=size=320x180:rate=25:duration=1 \
	//     -c:v libx265 -tag:v hvc1 -f mp4 -movflags +frag_keyframe+empty_moov hevc.mp4
	hvcVPS := unhex("40010c01ffff01600000030090000003000003003c959809")
	hvcSPS := unhex("42010101600000030090000003000003003ca00a080b9f796566924caf016808000003000800000300c840")
	hvcPPS := unhex("4401c172b46240")
	if err := trak.SetHEVCDescriptor("hvc1",
		[][]byte{hvcVPS}, [][]byte{hvcSPS}, [][]byte{hvcPPS}, nil, true); err != nil {
		panic(err)
	}
	entry := init.Moov.Trak.Mdia.Minf.Stbl.Stsd.HvcX
	record := entry.HvcC.DecConfRec
	for i := range record.NaluArrays {
		if record.NaluArrays[i].NaluType() == hevc.NALU_VPS {
			record.NaluArrays[i] = hevc.NewNaluArray(true, hevc.NALU_VPS, [][]byte{vps})
		}
	}
	replace(entry, "hvcC", &mp4.HvcCBox{DecConfRec: record})
	return encode(init)
}

// sgpdFragment is a fragment whose traf carries the malformed sgpd: version 1
// with DefaultLength 0, one entry whose description_length is 4 and whose
// roll_count is 0xffff, so the mandatory part is far larger than the
// description — the subtraction that used to underflow into a multi-gigabyte
// remaining count.
func sgpdFragment() []byte {
	payload := []byte{0x01, 0x00, 0x00, 0x00, 'a', 'l', 's', 't'}
	payload = binary.BigEndian.AppendUint32(payload, 0)
	payload = binary.BigEndian.AppendUint32(payload, 1)
	payload = binary.BigEndian.AppendUint32(payload, 4)
	payload = append(payload, 0xff, 0xff, 0x00, 0x00)
	sgpd := box("sgpd", payload)
	if len(sgpd) != 32 {
		panic("the sgpd is " + strconv.Itoa(len(sgpd)) + " bytes, want 32")
	}
	if _, err := mp4.DecodeBox(0, bytes.NewReader(sgpd)); err == nil {
		panic("the malformed sgpd decoded without error")
	} else {
		fmt.Fprintf(os.Stderr, "sgpd/alst: %v\n", err)
	}

	fragment, err := mp4.CreateFragment(1, 1)
	if err != nil {
		panic(err)
	}
	fragment.AddFullSample(mp4.FullSample{
		Sample:     mp4.Sample{Flags: 0x02000000, Dur: 3600, Size: 4},
		DecodeTime: 0,
		Data:       []byte{1, 2, 3, 4},
	})
	var whole bytes.Buffer
	if err := fragment.Encode(&whole); err != nil {
		panic(err)
	}
	// Spliced in after the traf's trun rather than through AddChild, so the
	// bytes are exactly a traf carrying an sgpd no encoder would send.
	body := whole.Bytes()
	at := bytes.Index(body, []byte("trun"))
	if at < 0 {
		panic("the fragment has no trun")
	}
	trunSize := int(binary.BigEndian.Uint32(body[at-4:]))
	end := at - 4 + trunSize
	spliced := append(append(append([]byte{}, body[:end]...), sgpd...), body[end:]...)
	grow(spliced, at-4, len(sgpd)) // the traf
	grow(spliced, 0, len(sgpd))    // the moof
	return spliced
}

// sgpdOverrun is the **fifth** allocation shape, and it is the one mp4ff
// v0.56.0 did *not* fix — found by FuzzCMAFIngestFragment against this
// receiver, not read out of a changelog.
//
// `DecodeSgpdSR` reads a per-entry `description_length` as a uint32 and never
// bounds it against the box it came out of, and `DecodeAlstSampleGroupEntry`
// then sizes two slices from `(description_length - mandatory) / 4`. So one
// `alst` entry declaring a description of nearly 2^32 bytes allocates about
// 4 GB out of a box of forty.
//
// The v0.56.0 `alst` fix is why this is easy to miss: it stopped the
// *underflow* when the mandatory part is larger than the description (which is
// the shape the sibling seed above carries) and left the case where the
// description is larger than the box.
func sgpdOverrun() []byte {
	payload := []byte{0x01, 0x00, 0x00, 0x00, 'a', 'l', 's', 't'}
	payload = binary.BigEndian.AppendUint32(payload, 0)          // default_length
	payload = binary.BigEndian.AppendUint32(payload, 1)          // entry_count
	payload = binary.BigEndian.AppendUint32(payload, 0xfffffff0) // description_length
	payload = append(payload, 0x00, 0x01, 0x00, 0x00)            // roll_count, first_output_sample
	// Two containers deep, which is where a real one would be and which is what
	// makes a scan that only looked at the top level miss it.
	return box("moof", box("traf", box("sgpd", payload)))
}

// sgpdBehindAFatChild is the shape that defeated a tree-walking scan, and it is
// a seed because the lesson is structural rather than about one box.
//
// A box that declares far more than its decoder consumes — a 117-byte `mfhd`
// whose decoder reads eight — hides everything in the difference from a walk
// that steps over declared sizes, while leaving it perfectly visible to mp4ff,
// whose container decode continues from what the child actually consumed. The
// two walks cannot be made to agree, which is why this receiver searches the
// bytes instead.
func sgpdBehindAFatChild() []byte {
	payload := []byte{0x01, 0x00, 0x00, 0x00, 'a', 'l', 's', 't'}
	payload = binary.BigEndian.AppendUint32(payload, 0)
	payload = binary.BigEndian.AppendUint32(payload, 1)
	payload = binary.BigEndian.AppendUint32(payload, 0xfffffff0)
	payload = append(payload, 0x00, 0x01, 0x00, 0x00)
	mfhd := box("mfhd", append([]byte{0, 0, 0, 0, 0, 0, 0, 1}, box("sgpd", payload)...))
	return box("moof", mfhd)
}

// grow adds n to the size field of the box whose header starts at from, walking
// out from an inner box to its parents.
func grow(body []byte, from, n int) {
	for at := 0; at < from; {
		size := int(binary.BigEndian.Uint32(body[at:]))
		if at+size > from {
			binary.BigEndian.PutUint32(body[at:], uint32(size+n))
			at += 8
			continue
		}
		at += size
	}
}

func replace(entry *mp4.VisualSampleEntryBox, name string, with mp4.Box) {
	for i := range entry.Children {
		if entry.Children[i].Type() == name {
			entry.Children[i] = with
		}
	}
	switch typed := with.(type) {
	case *mp4.AvcCBox:
		entry.AvcC = typed
	case *mp4.HvcCBox:
		entry.HvcC = typed
	}
}

func encode(init *mp4.InitSegment) []byte {
	var out bytes.Buffer
	if err := init.Encode(&out); err != nil {
		panic(err)
	}
	return out.Bytes()
}

func box(name string, payload []byte) []byte {
	out := binary.BigEndian.AppendUint32(nil, uint32(8+len(payload)))
	out = append(out, name...)
	return append(out, payload...)
}

func unhex(s string) []byte {
	out := make([]byte, len(s)/2)
	for i := range out {
		v, err := strconv.ParseUint(s[2*i:2*i+2], 16, 8)
		if err != nil {
			panic(err)
		}
		out[i] = byte(v)
	}
	return out
}

// verify makes write compare rather than rewrite.
var verify bool

func write(dir, name string, body []byte) {
	var quoted strings.Builder
	for _, b := range body {
		switch {
		case b == '"' || b == '\\':
			quoted.WriteByte('\\')
			quoted.WriteByte(b)
		case b >= 0x20 && b < 0x7f:
			quoted.WriteByte(b)
		default:
			fmt.Fprintf(&quoted, "\\x%02x", b)
		}
	}
	path := filepath.Join(dir, name)
	contents := "go test fuzz v1\n[]byte(\"" + quoted.String() + "\")\n"
	if verify {
		committed, err := os.ReadFile(path)
		if err != nil {
			panic(err)
		}
		if string(committed) != contents {
			fmt.Fprintf(os.Stderr, "%s is not what this derives\n", path)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stderr, "%s matches (%d bytes of seed)\n", path, len(body))
		return
	}
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		panic(err)
	}
	fmt.Fprintf(os.Stderr, "wrote %s (%d bytes)\n", path, len(body))
}
