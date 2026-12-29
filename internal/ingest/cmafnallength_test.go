package ingest

import (
	"bytes"
	"encoding/binary"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// A CMAF header whose avcC or hvcC declares 2-byte NAL unit lengths is refused
// at the door by name, and nothing it carries reaches the branch (dev-408).
//
// Every sample this door accepts is passed through verbatim under the
// packager's 4-byte declaration, so admitting such a header would serve every
// sample mis-framed. mp4ff v0.56.0 refuses the record while decoding, which is
// why the header is built by encoding a 4-byte one and patching the single
// byte: mp4ff cannot write the header this test needs. Until dev-408 the refusal
// was mp4ff's, counted as fragment-malformed; the door now reads the byte
// itself and names the size and what the encoder must change.
//
// The control arm posts the same header unpatched and requires a 200, so the
// patched arms are refused for the byte and not for anything else about the
// header.
func TestACMAFHeaderWithAShortNALLengthIsRefusedByName(t *testing.T) {
	for _, each := range []struct {
		box    string
		offset int
		init   func(t *testing.T) *mp4.InitSegment
	}{
		{"avcC", 4, func(t *testing.T) *mp4.InitSegment { return testAVCInit(t, 90000) }},
		{"hvcC", 21, testHEVCInit},
	} {
		t.Run(each.box+" unpatched", func(t *testing.T) {
			door, refusals, clock, _ := nalLengthDoor(t)
			testBranch(t, door, clock, "/live/ch1", "v1080")
			if got := post(t, door, "/live/ch1/v1080", encodeInit(t, each.init(t)), nil).StatusCode; got != 200 {
				t.Fatalf("a 4-byte %s header was answered %d, want 200: %v", each.box, got, refusals.byWho)
			}
		})

		t.Run(each.box+" lengthSizeMinusOne 1", func(t *testing.T) {
			door, refusals, clock, lines := nalLengthDoor(t)
			_, session := testBranch(t, door, clock, "/live/ch1", "v1080")
			header := withNALLengthSize(t, encodeInit(t, each.init(t)), each.box, each.offset, 1)

			response := post(t, door, "/live/ch1/v1080", header, nil)
			if response.StatusCode != 415 {
				t.Errorf("a 2-byte %s header was answered %d, want 415", each.box, response.StatusCode)
			}
			if got := refusals.count(TransportCMAFIngest, RefusedInitUnpackageable); got != 1 {
				t.Errorf("%s = %d, want exactly 1 (counted: %v)", RefusedInitUnpackageable, got, refusals.byWho)
			}
			if got := refusals.count(TransportCMAFIngest, RefusedFragmentMalformed); got != 0 {
				t.Errorf("%s = %d, want 0: a conformant header is not a malformed one",
					RefusedFragmentMalformed, got)
			}
			// The line names the record, the size it declares, and the fix.
			for _, want := range []string{
				"reason=" + RefusedInitUnpackageable,
				"the CMAF header's " + each.box + " declares 2-byte NAL unit lengths (lengthSizeMinusOne 1)",
				"the header is conformant",
				"accepts 4-byte NAL unit lengths only",
				"configure the encoder to write 4-byte lengths (lengthSizeMinusOne 3)",
			} {
				if !strings.Contains(lines.String(), want) {
					t.Errorf("the refusal's log line does not say %q:\n%s", want, lines.String())
				}
			}

			// Nothing reached the branch: the track has no header, so its
			// next fragment is the no-init refusal.
			fragment := testFragment(t, 1, 0, testVideoSamples(1, 3600), 64)
			if got := post(t, door, "/live/ch1/v1080", fragment, nil).StatusCode; got != 412 {
				t.Errorf("a fragment after the refused header was answered %d, want 412", got)
			}
			select {
			case unit := <-session.units:
				t.Fatalf("a unit reached the branch on track %s from a 2-byte %s header",
					unit.TrackID, each.box)
			default:
			}
		})
	}
}

// nalLengthDoor is testDoor with its log kept, because the detail an operator
// acts on is only in the log line.
func nalLengthDoor(t *testing.T) (*CMAFIngestDoor, *recordingRefusals, *timing.ScriptedClock, *bytes.Buffer) {
	t.Helper()
	var lines bytes.Buffer
	refusals := &recordingRefusals{}
	clock := timing.NewScriptedClock(time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC))
	door, err := NewCMAFIngestDoor(CMAFIngestOptions{
		Auth:   CMAFIngestAuth{Mode: CMAFIngestAuthNone},
		Clock:  clock,
		Report: refusals,
		Logger: slog.New(slog.NewTextHandler(&lines, nil)),
	})
	if err != nil {
		t.Fatalf("building the door: %v", err)
	}
	t.Cleanup(func() { _ = door.Close() })
	return door, refusals, clock, &lines
}

// testHEVCInit is an hvc1 CMAF header over a real Main-profile capture's
// parameter sets (ertmpTestHEVCVPS's).
func testHEVCInit(t *testing.T) *mp4.InitSegment {
	t.Helper()
	init := mp4.CreateEmptyInit()
	trak := init.AddEmptyTrack(90000, "video", "und")
	if err := trak.SetHEVCDescriptor("hvc1", [][]byte{ertmpTestHEVCVPS}, [][]byte{ertmpTestHEVCSPS},
		[][]byte{ertmpTestHEVCPPS}, nil, true); err != nil {
		t.Fatalf("building a test hvc1 descriptor: %v", err)
	}
	return init
}

// withNALLengthSize patches lengthSizeMinusOne in the one avcC or hvcC of an
// encoded CMAF header. It insists on exactly one such box and on the 4-byte
// value mp4ff wrote, so a fixture that changed shape fails here rather than
// patching the wrong byte.
func withNALLengthSize(t *testing.T, header []byte, box string, offset int, minusOne byte) []byte {
	t.Helper()
	if n := bytes.Count(header, []byte(box)); n != 1 {
		t.Fatalf("the header carries %d %s boxes, want 1", n, box)
	}
	at := bytes.Index(header, []byte(box)) + len(box) + offset
	if header[at]&0x03 != 3 {
		t.Fatalf("the %s's length-size byte is %#x, want lengthSizeMinusOne 3", box, header[at])
	}
	patched := bytes.Clone(header)
	patched[at] = patched[at]&^0x03 | minusOne
	return patched
}

// The fourcc alone is not a record: a conformant 4-byte header that carries the
// bytes "avcC" or "hvcC" somewhere other than its sample entry — here a free box
// in the moov, each fourcc with a plausible size in front of it, a
// configurationVersion of 1 after it and a length-size byte of 2 where a record
// keeps one — is admitted (dev-408). A false refusal of a conformant encoder is an
// outage, so the door reads the byte only in a sample entry's own child.
func TestANALLengthFourCCOutsideTheSampleEntryIsNotReadAsARecord(t *testing.T) {
	for name, init := range map[string]func(t *testing.T) *mp4.InitSegment{
		"avc1": func(t *testing.T) *mp4.InitSegment { return testAVCInit(t, 90000) },
		"hvc1": testHEVCInit,
	} {
		t.Run(name, func(t *testing.T) {
			door, refusals, clock, lines := nalLengthDoor(t)
			testBranch(t, door, clock, "/live/ch1", "v1080")
			header := withMoovChild(t, encodeInit(t, init(t)), decoyFreeBox())
			if got := post(t, door, "/live/ch1/v1080", header, nil).StatusCode; got != 200 {
				t.Errorf("a 4-byte %s header carrying the fourccs in a free box was answered %d, "+
					"want 200 (counted: %v)\n%s", name, got, refusals.byWho, lines.String())
			}
		})
	}
}

// decoyFreeBox is a free box whose payload is text followed by two things that
// look like an avcC and an hvcC declaring 2-byte NAL unit lengths: a 30-byte
// size, the fourcc, a configurationVersion of 1, and 0xFD (low bits 01) at every
// byte after it, which covers byte 4 of an avcC and byte 21 of an hvcC.
func decoyFreeBox() []byte {
	var payload []byte
	payload = append(payload, "encoder note: "...)
	for _, fourcc := range []string{"avcC", "hvcC"} {
		payload = append(payload, 0, 0, 0, 30)
		payload = append(payload, fourcc...)
		payload = append(payload, 1)
		payload = append(payload, bytes.Repeat([]byte{0xFD}, 21)...)
	}
	box := []byte{0, 0, 0, byte(8 + len(payload)), 'f', 'r', 'e', 'e'}
	return append(box, payload...)
}

// withMoovChild appends a box to the moov of an encoded CMAF header and grows
// the moov's size to match.
func withMoovChild(t *testing.T, header, box []byte) []byte {
	t.Helper()
	for at := 0; at+8 <= len(header); {
		size := int(binary.BigEndian.Uint32(header[at:]))
		if size < 8 || at+size > len(header) {
			break
		}
		if string(header[at+4:at+8]) == "moov" {
			out := append(bytes.Clone(header[:at+size]), box...)
			binary.BigEndian.PutUint32(out[at:], uint32(size+len(box)))
			return append(out, header[at+size:]...)
		}
		at += size
	}
	t.Fatal("the header carries no top-level moov")
	return nil
}
