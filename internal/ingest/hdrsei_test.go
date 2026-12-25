package ingest

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/codecs"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/demux/es"
	"github.com/Eyevinn/open-origin/internal/demux/pes"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// #381: an HDR10 encoder over eRTMP or CMAF-Ingest describes its mastering
// display and content light level in SEI inside the access units, and each door
// has to lift that SEI into the epoch the way the transport stream path does.
// Before the fix, both doors' epochs held the parameter sets alone, and the
// init a player loaded had no mdcv or clli (measured through the colour lane's
// eRTMP and CMAF-Ingest arms).
//
// Each door is fed what ffmpeg -c copy sends it for capture-hevc-hdr10.ts,
// built from the capture's own access units, and what it delivers is held to
// what internal/demux/es opens for the same access units: the same epochs, on
// the same units, record for record. That is "exactly as the TS path does" as
// one comparison. It covers the parameter sets, x265's two SEI records after
// them in the demuxer's order, one epoch where the stream has one, and a second
// where the stream changes its content light level.

// hdrCapturePath is x265's HDR10 capture: PQ, 9/16/9, and SEI 137 and 144 on
// every IRAP, which is units 0, 50 and 100.
const hdrCapturePath = "../demux/testdata/capture-hevc-hdr10.ts"

// hdrCapture demuxes the capture through the transport stream path and returns
// its video access units and its VPS, SPS and PPS. The samples hold what an
// hvc1 sample holds: every NAL unit but the parameter sets.
func hdrCapture(t *testing.T) (units []api.MediaUnit, vps, sps, pps []byte) {
	t.Helper()
	body, err := os.ReadFile(hdrCapturePath)
	if err != nil {
		t.Fatal(err)
	}
	session, err := demux.New(demux.Options{
		Input: "hdr10", Tracks: []demux.TrackBinding{{ID: videoTrack, Kind: demux.KindVideo}},
	})
	if err != nil {
		t.Fatal(err)
	}
	for offset := 0; offset+188 <= len(body); offset += 188 {
		if err := session.Feed(body[offset:offset+188], epoch, &units); err != nil {
			t.Fatalf("demuxing the capture at byte %d: %v", offset, err)
		}
	}
	if err := session.Flush(&units); err != nil {
		t.Fatal(err)
	}
	if len(units) != 150 || units[0].ParamSets == nil {
		t.Fatalf("the capture demuxed into %d units, want ffprobe's 150 with an epoch on the first", len(units))
	}
	// The guard that this capture is still the one the claim is about.
	if hdr, err := paramsets.HDRMetadata(*units[0].ParamSets); err != nil || hdr == nil ||
		hdr.Mastering == nil || hdr.LightLevel == nil || hdr.LightLevel.MaxCLL != 1000 {
		t.Fatalf("the transport stream path's epoch for the capture carries HDR %+v (%v), "+
			"want x265's master-display and max-cll=1000,400", hdr, err)
	}
	vpss, spss, ppss, err := paramsets.SplitHEVC(units[0].ParamSets.Records)
	if err != nil || len(vpss) != 1 || len(spss) != 1 || len(ppss) != 1 {
		t.Fatalf("the capture's epoch splits into %d/%d/%d sets (%v), want one of each", len(vpss), len(spss), len(ppss), err)
	}
	for i := range units {
		units[i].ParamSets = nil
	}
	return units, vpss[0], spss[0], ppss[0]
}

// hdrFeed is one stream a door is fed, and how many epochs the transport
// stream path opens for it, which guards the comparison against a feed that no
// longer is the stream its case is about.
type hdrFeed struct {
	units  []api.MediaUnit
	epochs int
}

// hdrFeeds is what each door is fed: the capture as x265 wrote it, and the same
// capture with its content light level raised from the third IRAP on, which is
// a stream that changes its HDR metadata mid-flight.
func hdrFeeds(t *testing.T, units []api.MediaUnit) map[string]hdrFeed {
	t.Helper()
	raised := slices.Clone(units)
	for i := 100; i < len(raised); i++ {
		var payload []byte
		for _, nalu := range splitSample(t, raised[i].Payload) {
			if _, light := paramsets.HDRSEIIn(api.CodecHEVC, nalu); light != nil {
				// payload type 144, size 4, MaxCLL 1000 → 1001.
				nalu = bytes.Replace(nalu, []byte{0x90, 0x04, 0x03, 0xE8}, []byte{0x90, 0x04, 0x03, 0xE9}, 1)
				if _, light := paramsets.HDRSEIIn(api.CodecHEVC, nalu); light == nil {
					t.Fatalf("the raised content light level SEI no longer reads: %x", nalu)
				}
			}
			payload = binary.BigEndian.AppendUint32(payload, uint32(len(nalu)))
			payload = append(payload, nalu...)
		}
		raised[i].Payload = payload
	}
	return map[string]hdrFeed{
		"as x265 wrote it":                        {units: units, epochs: 1},
		"with its light level raised at unit 100": {units: raised, epochs: 2},
	}
}

// splitSample is the test's own reading of a four-byte length-prefixed sample,
// kept apart from the door's so that a fault in one cannot hide in the other.
func splitSample(t *testing.T, sample []byte) [][]byte {
	t.Helper()
	var nalus [][]byte
	for len(sample) > 0 {
		if len(sample) < 4 || int(binary.BigEndian.Uint32(sample)) > len(sample)-4 {
			t.Fatalf("a demuxed sample is not length-prefixed: %x", sample)
		}
		size := int(binary.BigEndian.Uint32(sample))
		nalus = append(nalus, sample[4:4+size])
		sample = sample[4+size:]
	}
	return nalus
}

// withSets is an access unit as a transport stream carries it: an IRAP restates
// the VPS, SPS and PPS in band, which ffmpeg's FLV muxer also does.
func withSets(t *testing.T, unit api.MediaUnit, vps, sps, pps []byte) [][]byte {
	t.Helper()
	nalus := splitSample(t, unit.Payload)
	if unit.RandomAccess {
		nalus = append([][]byte{vps, sps, pps}, nalus...)
	}
	return nalus
}

// openedEpoch is one unit that carries an epoch, and the epoch.
type openedEpoch struct {
	unit int
	sets *api.ParamSets
}

// String is what a failure prints: where, how many records, and the HDR half.
func (e openedEpoch) String() string {
	hdr, err := paramsets.HDRMetadata(*e.sets)
	switch {
	case err != nil:
		return fmt.Sprintf("unit %d: %d records, HDR unreadable (%v)", e.unit, len(e.sets.Records), err)
	case hdr == nil:
		return fmt.Sprintf("unit %d: %d records, no HDR", e.unit, len(e.sets.Records))
	case hdr.LightLevel == nil:
		return fmt.Sprintf("unit %d: %d records, mdcv only", e.unit, len(e.sets.Records))
	}
	return fmt.Sprintf("unit %d: %d records, mdcv %t, max-cll %d", e.unit, len(e.sets.Records),
		hdr.Mastering != nil, hdr.LightLevel.MaxCLL)
}

// openedEpochs lists the units that carry an epoch.
func openedEpochs(units []api.MediaUnit) []openedEpoch {
	var opened []openedEpoch
	for i, unit := range units {
		if unit.ParamSets != nil {
			opened = append(opened, openedEpoch{unit: i, sets: unit.ParamSets})
		}
	}
	return opened
}

// transportStreamEpochs is what internal/demux/es opens for the same access
// units, each framed as the transport stream would frame it.
func transportStreamEpochs(t *testing.T, units []api.MediaUnit, vps, sps, pps []byte) []openedEpoch {
	t.Helper()
	parser := es.NewHEVC(1 << 20)
	var parsed []api.MediaUnit
	for _, unit := range units {
		var annexB []byte
		for _, nalu := range withSets(t, unit, vps, sps, pps) {
			annexB = append(append(annexB, 0, 0, 0, 1), nalu...)
		}
		frame := pes.Frame{HasPTS: true, PTS: unit.PTS, DTS: unit.DTS, Payload: annexB}
		if _, err := parser.Parse(frame, &parsed); err != nil {
			t.Fatalf("the transport stream path refused the capture's access unit: %v", err)
		}
	}
	return openedEpochs(parsed)
}

// assertTheTransportStreamsEpochs is the claim both doors are held to.
func assertTheTransportStreamsEpochs(t *testing.T, door string, got []api.MediaUnit, want []openedEpoch, epochs int) {
	t.Helper()
	if len(want) != epochs {
		t.Fatalf("the transport stream path opened %d epochs for this feed, want %d: %v", len(want), epochs, want)
	}
	opened := openedEpochs(got)
	if !slices.EqualFunc(opened, want, func(a, b openedEpoch) bool {
		return a.unit == b.unit && sameParamSets(a.sets, b.sets)
	}) {
		t.Fatalf("%s opened %v, and the transport stream path %v for the same access units. An epoch "+
			"without the HDR records is an init with no mdcv or clli, and an epoch the stream did not "+
			"change is a Configuration boundary a player pays a discontinuity for", door, opened, want)
	}
	if hdr, err := paramsets.HDRMetadata(*got[0].ParamSets); err != nil || hdr == nil ||
		hdr.Mastering == nil || hdr.LightLevel == nil {
		t.Fatalf("%s's first epoch carries HDR %+v (%v)", door, hdr, err)
	}
}

// TestAnERTMPPublishLiftsItsHDRSEIIntoTheEpochsItOpens drives the door the way
// ffmpeg's FLV muxer does for the capture: an Enhanced RTMP sequence header
// whose hvcC holds the VPS, SPS and PPS and nothing else, then the access units
// with the parameter sets repeated in band on every IRAP beside x265's SEI.
//
// The epoch bind mints off the sequence header exists before any access unit
// does. What this pins is that the SEI joins it before it is stamped, so the
// branch delivers one epoch where the stream has one. Neither the sequence
// header the rewindable connection replays, nor the sets restated on each IRAP,
// nor the sequence header re-announced at unit 60 opens a second one without
// the HDR records. And a light level that changes opens a second epoch on the
// IRAP that carries it, as it does on a transport stream.
func TestAnERTMPPublishLiftsItsHDRSEIIntoTheEpochsItOpens(t *testing.T) {
	units, vps, sps, pps := hdrCapture(t)
	for name, feed := range hdrFeeds(t, units) {
		t.Run(name, func(t *testing.T) {
			rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
				{ID: videoTrack, Kind: demux.KindVideo},
			})
			go func() { _ = publishHDRCapture(t, rig.listener.Addr(), feed.units, vps, sps, pps, nil, false) }()

			open, err := rig.open(t.Context())
			if err != nil {
				t.Fatalf("awaiting the publish: %v", err)
			}
			defer func() { _ = open.close() }()

			// Through the IRAP at 100 and a few units past it; the publish
			// ends with the capture, so the last units are not waited for.
			got := drainERTMP(t, open, 110)[:110]
			assertTheTransportStreamsEpochs(t, "the eRTMP door", got,
				transportStreamEpochs(t, feed.units[:110], vps, sps, pps), feed.epochs)
		})
	}
}

// publishHDRCapture publishes access units as hvc1, in milliseconds from the
// first one's decode time. A non-nil switched is the SPS restated in band from
// unit 60 on, and the one the sequence header re-announced there carries; with
// inBandOnly there is no re-announcement, which is how ffmpeg's RTMP muxer
// sends a change (developer-guide §6, "A feeder must be able to produce the
// change the lane names").
func publishHDRCapture(t *testing.T, addr net.Addr, units []api.MediaUnit, vps, sps, pps, switched []byte,
	inBandOnly bool) error {
	t.Helper()
	target, err := url.Parse("rtmp://" + addr.String() + "/live#the-key")
	if err != nil {
		return err
	}
	client := &gortmplib.Client{URL: target, Publish: true}
	ctx, cancel := context.WithTimeout(context.Background(), testsupport.WaitCap(t))
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		return err
	}
	defer client.Close()

	track := &gortmplib.Track{Codec: &codecs.H265{VPS: vps, SPS: sps, PPS: pps}}
	writer := &gortmplib.Writer{Conn: client, Tracks: []*gortmplib.Track{track}}
	if err := writer.Initialize(); err != nil {
		return err
	}
	base := units[0].DTS
	at := func(ticks int64) time.Duration { return time.Duration(ticks-base) * time.Second / 90000 }
	for i, unit := range units {
		if i == 60 {
			// The same sequence header again, as an encoder sends on a
			// reconnect or a bitrate step: a second Writer over the same
			// connection is one more VideoExSequenceStart (ertmpfloor_test.go).
			if switched != nil {
				sps = switched
			}
			if !inBandOnly {
				track = &gortmplib.Track{Codec: &codecs.H265{VPS: vps, SPS: sps, PPS: pps}}
				writer = &gortmplib.Writer{Conn: announceOnly{client}, Tracks: []*gortmplib.Track{track}}
				if err := writer.Initialize(); err != nil {
					return err
				}
			}
		}
		if err := writer.WriteH265(track, at(unit.PTS), at(unit.DTS), withSets(t, unit, vps, sps, pps)); err != nil {
			return err
		}
	}
	return nil
}

// TestACMAFIngestTrackLiftsItsHDRSEIIntoTheEpochsItOpens is the same claim over
// the other door, in the shape ffmpeg's dash muxer posts: an hvc1 CMAF header
// holding the three parameter sets and no mdcv or clli, then one fragment per
// sample, whose IRAP samples carry the SEI and no parameter set.
//
// The header is resent before unit 60, because §6.2 item 6 has a source resend
// its header after any error. A header is compared on its parameter sets alone,
// so the resend opens nothing, and in particular no epoch without the HDR
// records.
func TestACMAFIngestTrackLiftsItsHDRSEIIntoTheEpochsItOpens(t *testing.T) {
	units, vps, sps, pps := hdrCapture(t)
	for name, each := range hdrFeeds(t, units) {
		feedUnits := each.units
		t.Run(name, func(t *testing.T) {
			got := feed(t, &cmafTrack{id: videoTrack}, cmafHDRBody(t, feedUnits, vps, sps, pps, nil), epoch)
			if len(got) != len(feedUnits) {
				t.Fatalf("the track delivered %d units of %d", len(got), len(feedUnits))
			}
			assertTheTransportStreamsEpochs(t, "the CMAF-Ingest door", got,
				transportStreamEpochs(t, feedUnits, vps, sps, pps), each.epochs)
		})
	}
}

// cmafHDRBody is what ffmpeg's dash muxer posts for units: an hvc1 header
// holding the three sets, one fragment per sample, and the header again before
// unit 60 — holding switched in place of sps when switched is non-nil.
func cmafHDRBody(t *testing.T, units []api.MediaUnit, vps, sps, pps, switched []byte) []byte {
	t.Helper()
	header := func(sps []byte) []byte {
		init := mp4.CreateEmptyInit()
		trak := init.AddEmptyTrack(90000, "video", "und")
		if err := trak.SetHEVCDescriptor("hvc1", [][]byte{vps}, [][]byte{sps}, [][]byte{pps}, nil, true); err != nil {
			t.Fatalf("building the hvc1 header: %v", err)
		}
		return encodeInit(t, init)
	}
	body := header(sps)
	base := units[0].DTS
	for i, unit := range units {
		if i == 60 {
			if switched != nil {
				sps = switched
			}
			body = append(body, header(sps)...)
		}
		fragment, err := mp4.CreateFragment(uint32(i+1), 1)
		if err != nil {
			t.Fatal(err)
		}
		flags := nonSyncSample
		if unit.RandomAccess {
			flags = syncSample
		}
		fragment.AddFullSample(mp4.FullSample{
			Sample: mp4.Sample{
				Flags: flags, Dur: 3600, Size: uint32(len(unit.Payload)),
				CompositionTimeOffset: int32(unit.PTS - unit.DTS),
			},
			DecodeTime: uint64(unit.DTS - base),
			Data:       unit.Payload,
		})
		var out bytes.Buffer
		if err := fragment.Encode(&out); err != nil {
			t.Fatal(err)
		}
		body = append(body, out.Bytes()...)
	}
	return body
}

// #557: an encoder that switches its transfer mid-publish. The capture runs as
// x265 wrote it to unit 60; there the door is handed a new decoder
// configuration whose SPS is the capture's own with its colour description
// rewritten, and from there on the access units carry no SEI 137 or 144 —
// which is what an HDR10 encoder switched to SDR sends. The user's decision of
// 2026-10-01: the carried records end when the new SPS names neither PQ nor
// HLG, and carry forward when it names either.
var hdrSwitches = []struct {
	name                        string
	primaries, transfer, matrix byte
	carried                     bool
}{
	{"to SDR, transfer 1", 1, 1, 1, false},
	{"to PQ at P3 primaries, transfer 16", 12, 16, 9, true},
	{"to HLG, transfer 18", 9, 18, 9, true},
}

// recolouredSPS is the capture's SPS with the colour description at bit 253 —
// colour_primaries, transfer_characteristics and matrix_coeffs, back to back —
// rewritten and nothing else (internal/demux/es's recolour, which says how the
// offset was found). The transfer is re-read here as the fixture guard.
func recolouredSPS(t *testing.T, vps, sps, pps []byte, primaries, transfer, matrix byte) []byte {
	t.Helper()
	out := slices.Clone(sps)
	colour := uint32(primaries)<<16 | uint32(transfer)<<8 | uint32(matrix)
	for i := range 24 {
		bit, pos := byte(colour>>(23-i))&1, 253+i
		out[pos/8] = out[pos/8]&^(0x80>>(pos%8)) | bit<<(7-pos%8)
	}
	got, err := paramsets.VideoColour(api.ParamSets{Codec: api.CodecHEVC, Records: [][]byte{vps, out, pps}})
	if err != nil || got.Transfer != uint16(transfer) || got.Primaries != uint16(primaries) {
		t.Fatalf("the recoloured SPS reads as %+v (%v), want %d/%d/%d", got, err, primaries, transfer, matrix)
	}
	return out
}

// withoutHDRSEI is units with every NAL unit that carries SEI 137 or 144
// dropped from unit from on.
func withoutHDRSEI(t *testing.T, units []api.MediaUnit, from int) []api.MediaUnit {
	t.Helper()
	out := slices.Clone(units)
	for i := from; i < len(out); i++ {
		var payload []byte
		for _, nalu := range splitSample(t, out[i].Payload) {
			if mastering, light := paramsets.HDRSEIIn(api.CodecHEVC, nalu); mastering != nil || light != nil {
				continue
			}
			payload = binary.BigEndian.AppendUint32(payload, uint32(len(nalu)))
			payload = append(payload, nalu...)
		}
		out[i].Payload = payload
	}
	return out
}

// assertTheSwitch is the claim both doors are held to: one HDR10 epoch at unit
// 0, then one more at unit at on the switched SPS, holding the HDR records
// exactly when the switch is to PQ or HLG.
func assertTheSwitch(t *testing.T, door string, got []api.MediaUnit, at int, switched []byte, carried bool) {
	t.Helper()
	opened := openedEpochs(got)
	if len(opened) != 2 || opened[0].unit != 0 || opened[1].unit != at {
		t.Fatalf("%s opened %v, want the HDR10 epoch at unit 0 and the switched one at unit %d", door, opened, at)
	}
	_, sps, _, err := paramsets.SplitHEVC(opened[1].sets.Records)
	if err != nil || len(sps) != 1 || !bytes.Equal(sps[0], switched) {
		t.Fatalf("%s's epoch at unit %d is not on the switched SPS (%v)", door, at, err)
	}
	hdr, err := paramsets.HDRMetadata(*opened[1].sets)
	if err != nil {
		t.Fatalf("%s's switched epoch's HDR records do not read: %v", door, err)
	}
	if has := hdr != nil && hdr.Mastering != nil && hdr.LightLevel != nil; has != carried {
		t.Errorf("%s's switched epoch is %v, want the mdcv and clli carried = %t; an SDR init that "+
			"keeps them is tone-mapped as HDR10 by a display that honours them", door, opened[1], carried)
	}
}

// TestAnERTMPPublishThatLeavesHDRWithdrawsTheHDRRecords drives the
// switch through the door's two ways of hearing of a new SPS: a mid-publish
// VideoExSequenceStart at unit 60 (onSequenceStart), and the in-band sets on
// the next IRAP, unit 100, with no re-announcement (onVideo), which is the one
// ffmpeg's RTMP muxer gives.
func TestAnERTMPPublishThatLeavesHDRWithdrawsTheHDRRecords(t *testing.T) {
	units, vps, sps, pps := hdrCapture(t)
	stripped := withoutHDRSEI(t, units, 60)
	for _, carriage := range []struct {
		name       string
		inBandOnly bool
		at         int
	}{
		{"by a sequence header", false, 60},
		{"in band only", true, 100},
	} {
		for _, each := range hdrSwitches {
			t.Run(carriage.name+"/"+each.name, func(t *testing.T) {
				switched := recolouredSPS(t, vps, sps, pps, each.primaries, each.transfer, each.matrix)
				rig := newERTMPRig(t, "live", "the-key", "refuse", []demux.TrackBinding{
					{ID: videoTrack, Kind: demux.KindVideo},
				})
				go func() {
					_ = publishHDRCapture(t, rig.listener.Addr(), stripped, vps, sps, pps, switched, carriage.inBandOnly)
				}()

				open, err := rig.open(t.Context())
				if err != nil {
					t.Fatalf("awaiting the publish: %v", err)
				}
				defer func() { _ = open.close() }()
				assertTheSwitch(t, "the eRTMP door", drainERTMP(t, open, 110)[:110], carriage.at, switched, each.carried)
			})
		}
	}
}

// TestACMAFHeaderThatLeavesHDRWithdrawsTheHDRRecords is the same switch over
// the other door, by a second CMAF header before unit 60. Before the fix a new
// header reset the track's sets and not its HDR records (cmafTrack.header).
func TestACMAFHeaderThatLeavesHDRWithdrawsTheHDRRecords(t *testing.T) {
	units, vps, sps, pps := hdrCapture(t)
	stripped := withoutHDRSEI(t, units, 60)
	for _, each := range hdrSwitches {
		t.Run(each.name, func(t *testing.T) {
			switched := recolouredSPS(t, vps, sps, pps, each.primaries, each.transfer, each.matrix)
			got := feed(t, &cmafTrack{id: videoTrack}, cmafHDRBody(t, stripped, vps, sps, pps, switched), epoch)
			assertTheSwitch(t, "the CMAF-Ingest door", got, 60, switched, each.carried)
		})
	}
}
