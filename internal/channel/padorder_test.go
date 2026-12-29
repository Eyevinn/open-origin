package channel

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/Eyevinn/hi264/pkg/encode"
	h265 "github.com/Eyevinn/hi265/pkg/encode"
	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAPadAfterAReorderedTailOrdersAfterIt is dev-340: pad's picture order count
// after a tail cut mid-reorder, for both codecs, on the seven cuts of dev-339's
// TestAReorderedTruncatedTailDecodesToTheBoundary.
//
// The GOP is libx264 -bf 3 with B-pyramid, I0 P4 B2 B1 B3 … P45 P49 B47 B46 B48.
// Cut after I, P4, B2, the picture decoded last is B2 and the one shown last is
// P4. A pad continuing B2's count ordered its first frame before P4 and gave its
// second P4's own count. The container presents every pad frame after the tail,
// so the decoder's output order disagreed with it. On a real -bf 3 encode ffmpeg
// output that pad frame before P4, and for HEVC it dropped the frame as
// "Duplicate POC in a sequence".
//
// So every pad frame's count must be above every picture in the tail, rising,
// and never repeated. For AVC, frame_num must still continue the picture decoded
// last, because frame_num counts in decode order. A cut with no shortfall is
// asked for one frame, which is what a drift pad adds (padOne).
//
// The tail's pictures are P-skip slices numbered as the encoder numbers them.
// The slice header is all pad reads from a sample.
func TestAPadAfterAReorderedTailOrdersAfterIt(t *testing.T) {
	t.Parallel()
	const frames = 50
	order := []int{0}
	for g := 0; g+4 < frames-5; g += 4 {
		order = append(order, g+4, g+2, g+1, g+3)
	}
	order = append(order, frames-5, frames-1, frames-3, frames-4, frames-2)

	shapes := []struct {
		name string
		kept int
	}{
		{"after I alone", 1},
		{"after I, P4", 2},
		{"after I, P4, B2 (dev-340)", 3},
		{"after a whole mini-GOP", 5},
		{"all but the last B-frame", 49},
		{"all but the last two B-frames", 48},
		{"all but the last three B-frames", 47},
	}

	codecs := []struct {
		name  string
		sets  func(t *testing.T) api.ParamSets
		codec picturesOf
	}{
		{"AVC", bframeAVCSets, avcPictures},
		{"HEVC", synthesisedHEVCSets, hevcPictures},
	}
	for _, codec := range codecs {
		t.Run(codec.name, func(t *testing.T) {
			sets := codec.sets(t)
			code, read := codec.codec(t, sets)
			for _, shape := range shapes {
				t.Run(shape.name, func(t *testing.T) {
					shown := order[:shape.kept]
					tail := make([][]byte, len(shown))
					latest := 0
					for k, s := range shown {
						tail[k] = code(k, s)
						if s > shown[latest] {
							latest = k
						}
					}
					count := max(frames-(shown[latest]+1), 1)

					sink := NewSink(SinkOptions{SegmentDuration: sinkSegment})
					sink.observed.sets["v720"] = sets
					units := sink.padded(packager.Concealment{
						Track:  "v720",
						From:   int64(shown[latest]+1) * 9600,
						To:     int64(shown[latest]+1+count) * 9600,
						Last:   tail[len(tail)-1],
						Latest: tail[latest],
						Step:   9600,
						Policy: packager.PolicyPad,
					})
					if len(units) != count {
						t.Fatalf("pad after %d pictures returned %d frames, want %d", shape.kept, len(units), count)
					}

					// Every picture here is a reference, so each derives its
					// count's high bits from the one decoded before it.
					var derive pocDeriver
					tailMax := -1 << 31
					for _, sample := range tail {
						tailMax = max(tailMax, derive.next(read(sample)))
					}
					previous := tailMax
					lastFrameNum := read(tail[len(tail)-1]).frameNum
					for i, unit := range units {
						picture := read(unit.Payload)
						poc := derive.next(picture)
						switch {
						case poc <= tailMax:
							t.Errorf("pad frame %d after %d pictures has POC %d, not above the tail's highest, %d",
								i, shape.kept, poc, tailMax)
						case poc <= previous:
							t.Errorf("pad frame %d after %d pictures has POC %d, not above the pad frame before it, %d",
								i, shape.kept, poc, previous)
						}
						previous = poc
						if picture.maxFrameNum == 0 {
							continue // HEVC has no frame_num.
						}
						if want := (lastFrameNum + uint32(i+1)) % picture.maxFrameNum; picture.frameNum != want {
							t.Errorf("pad frame %d after %d pictures has frame_num %d, want %d, continuing "+
								"the picture decoded last", i, shape.kept, picture.frameNum, want)
						}
					}
				})
			}
		})
	}
}

// TestAnAVCPadHoldsThePictureShownLast is dev-342: which picture an AVC pad frame
// copies after a tail cut mid-reorder, and the frame_num it carries, on the seven
// cuts above.
//
// A P_Skip copies RefPicList0[0], and the default list is ordered by frame_num.
// After I, P4, B2 that is B2, the reference decoded last, so the pad held a
// picture two frames older than P4 on screen for the rest of the position. And a
// tail that ends on a non-reference B-frame ends on PrevRefFrameNum + 1, which pad
// then stepped past: a frame_num gap in an SPS that allows none.
//
// The tail is numbered as libx264 numbers a -bf 3 pyramid: I, every P and each
// mini-GOP's middle B are references, frame_num steps after each reference, and a
// non-reference B carries PrevRefFrameNum + 1. A non-reference stand-in is the
// P_Skip with nal_ref_idc cleared. Only the fields in front of
// dec_ref_pic_marking are read from it, which is the one field nal_ref_idc
// governs. The decoded picture buffer is modelled as 8.2.4 and 8.2.5.3 build it
// for this stream: short-term references only, the sliding window, list 0 in
// descending PicNum, and the slice's own list-0 modification.
func TestAnAVCPadHoldsThePictureShownLast(t *testing.T) {
	t.Parallel()
	const frames = 50
	type coded struct {
		shown     int
		reference bool
	}
	gop := []coded{{0, true}}
	for g := 0; g+4 < frames-5; g += 4 {
		gop = append(gop, coded{g + 4, true}, coded{g + 2, true}, coded{g + 1, false}, coded{g + 3, false})
	}
	gop = append(gop, coded{frames - 5, true}, coded{frames - 1, true}, coded{frames - 3, true},
		coded{frames - 4, false}, coded{frames - 2, false})

	sets := bframeAVCSets(t)
	spsRecords, ppsRecords, err := paramsets.SplitAVC(sets.Records)
	if err != nil {
		t.Fatalf("splitting the AVC sets: %v", err)
	}
	sps, err := avc.ParseSPSNALUnit(spsRecords[0], true)
	if err != nil {
		t.Fatalf("parsing the SPS: %v", err)
	}
	pps, err := avc.ParsePPSNALUnit(ppsRecords[0], map[uint32]*avc.SPS{sps.ParameterID: sps})
	if err != nil {
		t.Fatalf("parsing the PPS: %v", err)
	}
	spsMap, ppsMap := map[uint32]*avc.SPS{sps.ParameterID: sps}, map[uint32]*avc.PPS{pps.PicParameterSetID: pps}
	maxFrameNum := uint32(1) << (sps.Log2MaxFrameNumMinus4 + 4)
	maxPocLsb := 1 << (sps.Log2MaxPicOrderCntLsbMinus4 + 4)

	for _, shape := range []struct {
		name string
		kept int
	}{
		{"after I alone", 1},
		{"after I, P4", 2},
		{"after I, P4, B2 (dev-342)", 3},
		{"after a whole mini-GOP", 5},
		{"all but the last B-frame", 49},
		{"all but the last two B-frames", 48},
		{"all but the last three B-frames", 47},
	} {
		t.Run(shape.name, func(t *testing.T) {
			// The tail as decoded, and the decoded picture buffer it leaves.
			type held struct {
				frameNum uint32
				shows    int
			}
			var (
				dpb      []held
				prevRef  uint32
				derive   pocDeriver
				tailMax  = -1 << 31
				tail     = make([][]byte, shape.kept)
				latest   = 0
				refsSeen = uint32(0)
			)
			keep := func(added held) {
				dpb = append(dpb, added)
				if len(dpb) <= int(sps.NumRefFrames) {
					return
				}
				oldest := 0
				for i := range dpb {
					if wrapped(dpb[i].frameNum, added.frameNum, maxFrameNum) <
						wrapped(dpb[oldest].frameNum, added.frameNum, maxFrameNum) {
						oldest = i
					}
				}
				dpb = append(dpb[:oldest], dpb[oldest+1:]...)
			}
			for k, tailPicture := range gop[:shape.kept] {
				frameNum := refsSeen % maxFrameNum
				slice, err := encode.EncodePSkipSlice(sps, pps, frameNum, uint32(2*tailPicture.shown), 0)
				if err != nil {
					t.Fatalf("coding tail picture %d: %v", k, err)
				}
				tail[k] = avc.ConvertByteStreamToNaluSample(slice)
				// A POC's high bits follow the previous reference's (8.2.1.1),
				// so a non-reference picture derives from a copy.
				from := &derive
				if !tailPicture.reference {
					scratch := derive
					from = &scratch
				}
				poc := from.next(picture{pocLsb: 2 * tailPicture.shown % maxPocLsb, maxPocLsb: maxPocLsb})
				if tailPicture.reference {
					refsSeen++
					prevRef = frameNum
					keep(held{frameNum, tailPicture.shown})
				} else {
					tail[k][4] &^= 0x60 // nal_ref_idc 0
				}
				tailMax = max(tailMax, poc)
				if tailPicture.shown > gop[latest].shown {
					latest = k
				}
			}
			if !gop[latest].reference {
				t.Fatalf("the tail's picture shown last is not a reference; the model is wrong")
			}
			count := max(frames-(gop[latest].shown+1), 1)

			sink := NewSink(SinkOptions{SegmentDuration: sinkSegment})
			sink.observed.sets["v720"] = sets
			units := sink.padded(packager.Concealment{
				Track:  "v720",
				From:   int64(gop[latest].shown+1) * 9600,
				To:     int64(gop[latest].shown+1+count) * 9600,
				Last:   tail[len(tail)-1],
				Latest: tail[latest],
				Step:   9600,
				Policy: packager.PolicyPad,
			})
			if len(units) != count {
				t.Fatalf("pad after %d pictures returned %d frames, want %d", shape.kept, len(units), count)
			}

			previous := tailMax
			for i, unit := range units {
				nalu := onlyNALU(t, unit.Payload)
				header, err := avc.ParseSliceHeader(nalu, spsMap, ppsMap)
				if err != nil {
					t.Fatalf("reading pad frame %d: %v", i, err)
				}
				if nalu[0]&0x60 == 0 {
					t.Fatalf("pad frame %d is not a reference, so the next one cannot copy it", i)
				}
				if want := (prevRef + 1) % maxFrameNum; header.FrameNum != want {
					t.Errorf("pad frame %d after %d pictures has frame_num %d, want PrevRefFrameNum + 1 = %d",
						i, shape.kept, header.FrameNum, want)
				}

				// RefPicList0 in descending PicNum, then the slice's
				// modification (8.2.4.3.1): a PicNum below the prediction.
				list := slices.Clone(dpb)
				slices.SortFunc(list, func(a, b held) int {
					return wrapped(b.frameNum, header.FrameNum, maxFrameNum) -
						wrapped(a.frameNum, header.FrameNum, maxFrameNum)
				})
				if header.RefPicListModificationL0Flag {
					named := int(header.FrameNum) - int(header.AbsDiffPicNumMinus1+1)
					if named < 0 {
						named += int(maxFrameNum)
					}
					if named > int(header.FrameNum) {
						named -= int(maxFrameNum)
					}
					found := slices.IndexFunc(list, func(h held) bool {
						return wrapped(h.frameNum, header.FrameNum, maxFrameNum) == named
					})
					if found < 0 {
						t.Fatalf("pad frame %d names PicNum %d, which is not in the decoded picture buffer", i, named)
					}
					list = append([]held{list[found]}, append(list[:found:found], list[found+1:]...)...)
				}
				if copied := list[0].shows; copied != gop[latest].shown {
					t.Errorf("pad frame %d after %d pictures copies the picture shown at %d, want %d, "+
						"the one shown last", i, shape.kept, copied, gop[latest].shown)
				}

				poc := derive.next(picture{pocLsb: int(header.PicOrderCntLsb), maxPocLsb: maxPocLsb})
				if poc <= previous {
					t.Errorf("pad frame %d after %d pictures has POC %d, not above %d", i, shape.kept, poc, previous)
				}
				previous = poc
				prevRef = header.FrameNum
				keep(held{header.FrameNum, list[0].shows})
				if t.Failed() {
					return // every later frame copies this one
				}
			}
		})
	}
}

// wrapped is a reference's FrameNumWrap as the picture numbered current sees it
// (8.2.4.1), which is its PicNum for a frame.
func wrapped(frameNum, current, maxFrameNum uint32) int {
	if frameNum > current {
		return int(frameNum) - int(maxFrameNum)
	}
	return int(frameNum)
}

// picture is what pad reads from, and writes into, a slice header.
type picture struct {
	pocLsb, maxPocLsb     int
	frameNum, maxFrameNum uint32
}

// picturesOf returns a coder for a tail picture (decode index k, shown at frame
// s) and a reader for any sample's slice header, over one codec's sets.
type picturesOf func(t *testing.T, sets api.ParamSets) (code func(k, s int) []byte, read func(sample []byte) picture)

func avcPictures(t *testing.T, sets api.ParamSets) (func(k, s int) []byte, func([]byte) picture) {
	t.Helper()
	spsRecords, ppsRecords, err := paramsets.SplitAVC(sets.Records)
	if err != nil {
		t.Fatalf("splitting the AVC sets: %v", err)
	}
	sps, err := avc.ParseSPSNALUnit(spsRecords[0], true)
	if err != nil {
		t.Fatalf("parsing the SPS: %v", err)
	}
	pps, err := avc.ParsePPSNALUnit(ppsRecords[0], map[uint32]*avc.SPS{sps.ParameterID: sps})
	if err != nil {
		t.Fatalf("parsing the PPS: %v", err)
	}
	maxFrameNum := uint32(1) << (sps.Log2MaxFrameNumMinus4 + 4)
	code := func(k, s int) []byte {
		// frame_num in decode order, pic_order_cnt_lsb in output order at
		// libx264's stride of two per frame.
		slice, err := encode.EncodePSkipSlice(sps, pps, uint32(k)%maxFrameNum, uint32(2*s), 0)
		if err != nil {
			t.Fatalf("coding tail picture %d: %v", k, err)
		}
		return avc.ConvertByteStreamToNaluSample(slice)
	}
	read := func(sample []byte) picture {
		header, err := avc.ParseSliceHeader(onlyNALU(t, sample),
			map[uint32]*avc.SPS{sps.ParameterID: sps}, map[uint32]*avc.PPS{pps.PicParameterSetID: pps})
		if err != nil {
			t.Fatalf("reading a slice header: %v", err)
		}
		return picture{
			pocLsb:    int(header.PicOrderCntLsb),
			maxPocLsb: 1 << (sps.Log2MaxPicOrderCntLsbMinus4 + 4),
			frameNum:  header.FrameNum, maxFrameNum: maxFrameNum,
		}
	}
	return code, read
}

func hevcPictures(t *testing.T, sets api.ParamSets) (func(k, s int) []byte, func([]byte) picture) {
	t.Helper()
	_, spsRecords, ppsRecords, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		t.Fatalf("splitting the HEVC sets: %v", err)
	}
	sps, err := hevc.ParseSPSNALUnit(spsRecords[0])
	if err != nil {
		t.Fatalf("parsing the SPS: %v", err)
	}
	pps, err := hevc.ParsePPSNALUnit(ppsRecords[0], map[uint32]*hevc.SPS{uint32(sps.SpsID): sps})
	if err != nil {
		t.Fatalf("parsing the PPS: %v", err)
	}
	code := func(k, s int) []byte {
		slice, err := h265.EncodePSkipSliceFromSPSPPS(sps, pps, s)
		if err != nil {
			t.Fatalf("coding tail picture %d: %v", k, err)
		}
		return avc.ConvertByteStreamToNaluSample(slice)
	}
	read := func(sample []byte) picture {
		header, err := hevc.ParseSliceHeader(onlyNALU(t, sample),
			map[uint32]*hevc.SPS{uint32(sps.SpsID): sps}, map[uint32]*hevc.PPS{pps.PicParameterSetID: pps})
		if err != nil {
			t.Fatalf("reading a slice header: %v", err)
		}
		return picture{pocLsb: int(header.PicOrderCntLsb), maxPocLsb: 1 << (sps.Log2MaxPicOrderCntLsbMinus4 + 4)}
	}
	return code, read
}

// pocDeriver is the decoder's derivation of a picture order count from its
// coded low bits (H.264 8.2.1.1, H.265 8.3.1): the high bits follow the
// previous reference picture's, stepping by one wrap when the low bits move by
// half the range or more.
type pocDeriver struct {
	started  bool
	msb, lsb int
}

func (d *pocDeriver) next(p picture) int {
	lsb, maxLsb := p.pocLsb, p.maxPocLsb
	switch {
	case !d.started:
		d.started = true
	case lsb < d.lsb && d.lsb-lsb >= maxLsb/2:
		d.msb += maxLsb
	case lsb > d.lsb && lsb-d.lsb > maxLsb/2:
		d.msb -= maxLsb
	}
	d.lsb = lsb
	return d.msb + lsb
}

func onlyNALU(t *testing.T, sample []byte) []byte {
	t.Helper()
	if len(sample) < 4 || int(binary.BigEndian.Uint32(sample)) != len(sample)-4 {
		t.Fatalf("a %d-byte sample is not one length-prefixed NAL unit", len(sample))
	}
	return sample[4:]
}

// bframeAVCSets are libx264's -bf 3 sets from the B-frame capture, because
// hi264's own declare a four-bit pic_order_cnt_lsb, which a pyramid's jump of
// eight cannot be read across.
func bframeAVCSets(t *testing.T) api.ParamSets {
	t.Helper()
	for _, unit := range readFixtureFile(t, "testdata/units-bframes.fixture") {
		if unit.paramSets != nil && unit.paramSets.Codec == api.CodecAVC {
			return *unit.paramSets
		}
	}
	t.Fatal("the B-frame capture states no AVC parameter sets")
	return api.ParamSets{}
}

func synthesisedHEVCSets(t *testing.T) api.ParamSets {
	t.Helper()
	sets, err := slate.SynthesiseHEVC(1280, 720, api.Rational{Num: 25, Den: 1})
	if err != nil {
		t.Fatalf("synthesising HEVC sets: %v", err)
	}
	return sets
}
