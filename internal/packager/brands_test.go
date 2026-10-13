package packager

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"
)

// The ftyp and styp brands are derived from the boxes (init.go, flushChunk)
// rather than stated, so the goldens hold whatever the derivation said. These
// tests hold the derivation to the specifications instead. mp4ff's CheckBrands
// reads an init and the segments packaged against it as one file — the boxes of
// the whole file count, because the ftyp of an init also covers the segments
// that follow it — and reports a brand the content contradicts, or one a spec
// recommends that is missing, from ISO/IEC 14496-12 Annex E, ISO/IEC 23000-19
// (CMAF) and ISO/IEC 23009-1 (DASH).

// TestTheBrandsAreWhatTheSpecsGiveThisTrack states the brands of the AVC and AAC
// fixtures, so that a reader sees them without decoding a golden. The ftyp is a
// CMAF header (cmfc) whose boxes need iso6 — tfdt, trun version 1 and styp are
// iso6 features. The styp is a CMAF segment starting with a CMAF fragment and
// chunk (cmfs, cmff, cmfl) and a sync sample (cmfr), in the DASH Simple format
// (msdh). The major brand is repeated among the compatible ones, as
// ISO/IEC 14496-12 Section 5.2 recommends.
func TestTheBrandsAreWhatTheSpecsGiveThisTrack(t *testing.T) {
	written := packageFixture(t)
	for _, spec := range []TrackSpec{videoSpec(), audioSpec()} {
		file := packagedFile(t, spec, written)

		ftyp := file.Init.Ftyp
		if got, want := ftyp.MajorBrand(), mp4.BrandCmfc; got != want {
			t.Errorf("%s: the ftyp's major brand is %s, want %s", spec.ID, got, want)
		}
		if got, want := ftyp.CompatibleBrands(), []string{mp4.BrandCmfc, mp4.BrandIso6}; !slices.Equal(got, want) {
			t.Errorf("%s: the ftyp's compatible brands are %v, want %v", spec.ID, got, want)
		}

		want := []string{mp4.BrandCmfs, mp4.BrandCmff, mp4.BrandCmfl, mp4.BrandCmfr, mp4.BrandMsdh}
		for nr, segment := range file.Segments {
			if segment.Styp == nil {
				t.Fatalf("%s: segment %d has no styp", spec.ID, nr+1)
			}
			if got := segment.Styp.MajorBrand(); got != mp4.BrandCmfs {
				t.Errorf("%s: segment %d's styp has major brand %s, want %s", spec.ID, nr+1, got, mp4.BrandCmfs)
			}
			if got := segment.Styp.CompatibleBrands(); !slices.Equal(got, want) {
				t.Errorf("%s: segment %d's styp has compatible brands %v, want %v", spec.ID, nr+1, got, want)
			}
		}
	}
}

// TestNoPackagedFileContradictsItsBrands runs CheckBrands over every fixture
// shape this package has goldens for: plain and reordered media, the three
// concealment policies, the HEVC and Dolby inits, the inits of both carriages,
// and the HEVC and E-AC-3 filler. A warning fails it as much as an error does —
// a warning is a spec recommendation, and following the specs is what the
// derivation is for.
func TestNoPackagedFileContradictsItsBrands(t *testing.T) {
	files := map[string]*mp4.File{}

	plain := packageFixture(t)
	reordered, _ := packageBFrameFixture(t)
	for _, spec := range []TrackSpec{videoSpec(), audioSpec()} {
		files["plain "+string(spec.ID)] = packagedFile(t, spec, plain)
		files["reordered "+string(spec.ID)] = packagedFile(t, spec, reordered)
	}
	for _, policy := range []Policy{PolicyShort, PolicyPad, PolicySplice} {
		damaged, _ := packageDamaged(t, policy)
		files[string(policy)+" v720"] = packagedFile(t, videoSpec(), damaged)
	}
	inits := carriageSpecs()
	for name, spec := range map[string]TrackSpec{
		"hevc init": hevcSpec(), "ac3 init": ac3Spec(t), "eac3 init": eac3Spec(t),
	} {
		inits[name] = spec
	}
	for name, spec := range inits {
		files[name] = decodePackaged(t, name, mustInitBytes(t, spec))
	}
	// The filler segments are read from their goldens, which their own tests
	// hold byte for byte to what the packager writes.
	for name, pair := range map[string][2]string{
		"hevc filler": {"TestAnHEVCFillerSegmentIsAGolden/hevc-filler-init", "TestAnHEVCFillerSegmentIsAGolden/hevc-filler-segment"},
		"eac3 filler": {"TestTheHEVCAndDolbyInitSegmentsAreGoldens/eac3-init", "TestAnEAC3FillerSegmentIsAGolden/eac3-filler-segment"},
	} {
		var data []byte
		for _, golden := range pair {
			body, err := os.ReadFile(filepath.Join("testdata", golden+".golden"))
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			data = append(data, body...)
		}
		files[name] = decodePackaged(t, name, data)
	}

	for name, file := range files {
		for _, issue := range file.CheckBrands() {
			t.Errorf("%s: %s", name, issue)
		}
	}
}

// packagedFile is a track's init followed by every segment the writer completed
// for it, decoded as the one file a player that fetched them in order would read.
func packagedFile(t *testing.T, spec TrackSpec, written *recordingWriter) *mp4.File {
	t.Helper()

	data := mustInitBytes(t, spec)
	completed := written.completed(spec.ID)
	if len(completed) == 0 {
		t.Fatalf("%s: the fixture completed no segment", spec.ID)
	}
	for _, seg := range completed {
		body, _ := written.segment(spec.ID, seg)
		data = append(data, body...)
	}
	file := decodePackaged(t, string(spec.ID), data)
	if got, want := len(file.Segments), len(completed); got != want {
		t.Fatalf("%s: decoded %d segments from %d written", spec.ID, got, want)
	}
	return file
}

func decodePackaged(t *testing.T, name string, data []byte) *mp4.File {
	t.Helper()
	file, err := mp4.DecodeFile(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("%s: decoding what was packaged: %v", name, err)
	}
	return file
}
