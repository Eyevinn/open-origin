package ingest

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// testAACInit builds one audio track's CMAF header at a given mdhd timescale.
func testAACInit(t *testing.T, timescale uint32) *mp4.InitSegment {
	t.Helper()
	init := mp4.CreateEmptyInit()
	trak := init.AddEmptyTrack(timescale, "audio", "en")
	if err := trak.SetAACDescriptor(2, int(timescale)); err != nil {
		t.Fatalf("building a test mp4a descriptor: %v", err)
	}
	return init
}

// feed pushes one body through the box loop into a track, returning the units.
func feed(t *testing.T, track *cmafTrack, body []byte, arrival time.Time) []api.MediaUnit {
	t.Helper()
	var units []api.MediaUnit
	err := readIngestBoxes(bytes.NewReader(body), defaultFragmentBudget, nil,
		func(item ingestItem) error {
			if item.Init != nil {
				_, _, err := track.header(item.Init)
				return err
			}
			_, err := track.units(item.Fragment, arrival, &units)
			return err
		})
	if err != nil {
		t.Fatalf("feeding a track: %v", err)
	}
	return units
}

// The tfdt is the first unit's decode time verbatim, and the trun's durations
// are the rest — in the encoder's own timescale, which for a 90 kHz video
// track is the timescale this receiver delivers in, so nothing is converted at
// all.
func TestTheFirstUnitCarriesTheFragmentsTfdtVerbatimAndTheTrunGivesTheRest(t *testing.T) {
	track := &cmafTrack{id: "v1080"}
	arrival := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)

	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 1_234_567, testVideoSamples(3, 3600), 48)...)
	units := feed(t, track, body, arrival)

	if len(units) != 3 {
		t.Fatalf("got %d units, want 3", len(units))
	}
	if units[0].DTS != 1_234_567 {
		t.Errorf("the first unit's DTS is %d and the fragment's tfdt is 1234567", units[0].DTS)
	}
	for i, want := range []int64{1_234_567, 1_238_167, 1_241_767} {
		if units[i].DTS != want {
			t.Errorf("unit %d has DTS %d, want %d from the trun's durations", i, units[i].DTS, want)
		}
	}
	for i := range units {
		if units[i].TrackID != "v1080" {
			t.Errorf("unit %d carries track %q", i, units[i].TrackID)
		}
		if !units[i].ArrivalTS.Equal(arrival) {
			t.Errorf("unit %d carries arrival %v, want the injected clock's %v", i, units[i].ArrivalTS, arrival)
		}
	}
	if track.inexact {
		t.Error("a 90 kHz track was converted inexactly, and the conversion is the identity")
	}
}

// Every unit states its trun duration in the delivered timescale (dev-1266), as
// the step to the next unit's decode time — across a fragment boundary too,
// and at a rate 90 kHz cannot hold exactly (44.1 kHz), where a duration
// rescaled on its own would land a tick away from the next unit. The packager
// completes a position on that stated end, so it must be the next unit's DTS
// to the tick.
func TestEveryUnitStatesTheStepToTheNextUnitsDecodeTime(t *testing.T) {
	for _, timescale := range []uint32{48000, 44100} {
		t.Run(fmt.Sprint(timescale), func(t *testing.T) {
			track := &cmafTrack{id: "a-main"}
			body := encodeInit(t, testAACInit(t, timescale))
			frames := []mp4.Sample{{Dur: 1024}, {Dur: 1024}, {Dur: 1024}}
			body = append(body, testFragment(t, 1, 0, frames, 48)...)
			body = append(body, testFragment(t, 2, 3*1024, frames, 48)...)
			units := feed(t, track, body, time.Now())

			if len(units) != 6 {
				t.Fatalf("got %d units, want 6", len(units))
			}
			for i := range len(units) - 1 {
				if got, want := units[i].DTS+units[i].Duration, units[i+1].DTS; got != want {
					t.Errorf("unit %d decodes at %d for %d ticks, ending at %d, and the next unit "+
						"decodes at %d", i, units[i].DTS, units[i].Duration, got, want)
				}
			}
			if last := units[len(units)-1]; last.Duration <= 0 {
				t.Errorf("the last unit states no duration (%d), and its trun states 1024", last.Duration)
			}
		})
	}
}

// RandomAccess comes off the sample flags: the fragment's first sample is a
// sync sample and the rest are not.
func TestRandomAccessComesOffTheSampleFlags(t *testing.T) {
	track := &cmafTrack{id: "v1080"}
	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(4, 3600), 48)...)
	units := feed(t, track, body, time.Now())

	want := []bool{true, false, false, false}
	for i := range units {
		if units[i].RandomAccess != want[i] {
			t.Errorf("unit %d has RandomAccess %t, want %t", i, units[i].RandomAccess, want[i])
		}
	}
}

// The reason RandomAccess is "not marked non-sync" and not mp4ff's own
// Sample.IsSync: an encoder that leaves sample_depends_on unset still says a
// sample is a sync sample, and IsSync additionally demands depends_on == 2. A
// video track whose IDRs all read as non-sync is a channel that can never start
// a segment (PKG-6's checkSegmentStart), and every AAC frame is exactly this
// shape — flags zero, and a random-access point.
func TestASyncSampleWithNoDependencyFlagIsStillARandomAccessPoint(t *testing.T) {
	track := &cmafTrack{id: "a-main"}
	body := encodeInit(t, testAACInit(t, 48000))
	body = append(body, testFragment(t, 1, 0,
		[]mp4.Sample{{Flags: 0, Dur: 1024}, {Flags: 0, Dur: 1024}}, 200)...)
	units := feed(t, track, body, time.Now())

	for i := range units {
		if !units[i].RandomAccess {
			t.Errorf("unit %d is not a random-access point and its sample is not marked non-sync", i)
		}
		if (&mp4.Sample{Flags: 0}).IsSync() {
			t.Fatal("mp4ff's IsSync now accepts flags of zero, so this test proves nothing")
		}
	}
}

// The conversion the wire-learned-timescale decision rests on: 48 kHz audio in
// 1024-sample frames converts into 90 kHz without residue, 1024 ticks becoming
// 1920.
func TestA48kHzAudioTrackConvertsIntoTheDeliveredTimescaleExactly(t *testing.T) {
	track := &cmafTrack{id: "a-main"}
	body := encodeInit(t, testAACInit(t, 48000))

	samples := make([]mp4.Sample, 0, 4)
	for range 4 {
		samples = append(samples, mp4.Sample{Flags: syncSample, Dur: 1024})
	}
	body = append(body, testFragment(t, 1, 96000, samples, 200)...)
	units := feed(t, track, body, time.Now())

	if track.inexact {
		t.Error("48 kHz in 1024-sample frames converted inexactly, and 1024 × 90000/48000 = 1920")
	}
	for i, want := range []int64{180000, 181920, 183840, 185760} {
		if units[i].DTS != want {
			t.Errorf("unit %d has DTS %d, want %d", i, units[i].DTS, want)
		}
	}
	if track.timescale != 48000 {
		t.Errorf("the track recorded a timescale of %d, want the header's 48000", track.timescale)
	}
}

// A conversion that leaves a residue is recorded so it can be said once, and
// the sample is still delivered: the residue is the one an MPEG-2 transport
// stream has always imposed on this pipeline.
func TestAnInexactConversionIsRecordedAndTheSampleStillArrives(t *testing.T) {
	track := &cmafTrack{id: "a-main"}
	body := encodeInit(t, testAACInit(t, 44100))
	body = append(body, testFragment(t, 1, 1024,
		[]mp4.Sample{{Flags: syncSample, Dur: 1024}}, 200)...)
	units := feed(t, track, body, time.Now())

	if !track.inexact {
		t.Error("1024 ticks at 44100 into 90000 is not exact and was not recorded as inexact")
	}
	if len(units) != 1 {
		t.Fatalf("got %d units, want 1 delivered anyway", len(units))
	}
	if want := int64(1024 * 90000 / 44100); units[0].DTS != want {
		t.Errorf("DTS = %d, want %d", units[0].DTS, want)
	}
}

func TestTheConversionIsExactWhenTheTimescalesAgree(t *testing.T) {
	for _, each := range []struct {
		value, from, to int64
		want            int64
		exact           bool
	}{
		{value: 1_234_567, from: 90000, to: 90000, want: 1_234_567, exact: true},
		{value: 1024, from: 48000, to: 90000, want: 1920, exact: true},
		{value: 512, from: 12800, to: 90000, want: 3600, exact: true},
		{value: 1024, from: 44100, to: 90000, want: 2089, exact: false},
		{value: 1001, from: 24000, to: 90000, want: 3753, exact: false},
	} {
		got, exact := rescaleTicks(each.value, each.from, each.to)
		if got != each.want || exact != each.exact {
			t.Errorf("rescaleTicks(%d, %d, %d) = (%d, %t), want (%d, %t)",
				each.value, each.from, each.to, got, exact, each.want, each.exact)
		}
	}
}

// TestTheConversionNeverWrapsAtTheBound is dev-555's arithmetic: at maxIngestTicks
// a conversion into 90 kHz from a small timescale needs more than an int64, and
// quotient × to wrapped it negative. Each result is either the true value —
// checked against big.Int, with its residue — or, where the true value does not
// fit, math.MaxInt64 and inexact, which the caller's bound refuses.
func TestTheConversionNeverWrapsAtTheBound(t *testing.T) {
	for _, from := range []int64{25, 439, 440, 1000, 12800, 90000, 10_000_000} {
		got, exact := rescaleTicks(maxIngestTicks, from, deliveredTimescale)
		want, residue := new(big.Int).QuoRem(
			new(big.Int).Mul(big.NewInt(maxIngestTicks), big.NewInt(deliveredTimescale)),
			big.NewInt(from), new(big.Int))
		switch {
		case got < 0:
			t.Errorf("rescaleTicks(2^52, %d, 90000) = %d, wrapped negative", from, got)
		case !want.IsInt64():
			if got != math.MaxInt64 || exact {
				t.Errorf("rescaleTicks(2^52, %d, 90000) = (%d, %t); the true value %s does not "+
					"fit an int64, want (MaxInt64, false)", from, got, exact, want)
			}
		case got != want.Int64() || exact != (residue.Sign() == 0):
			t.Errorf("rescaleTicks(2^52, %d, 90000) = (%d, %t), want (%s, %t)",
				from, got, exact, want, residue.Sign() == 0)
		}
	}
}

// TestATfdtPastTheBoundOnceConvertedIsRefusedAndDeliversNothing is dev-555 at the
// session: on an arrival-anchored channel nothing but the bound reads the tfdt,
// so a 25 Hz track's tfdt just under 2^52 — inside the bound in its own ticks,
// 3600 times past it in 90 kHz — reached the stage as a negative DTS. It is
// refused by name, and a wall-clock tfdt at the same timescale is still taken.
func TestATfdtPastTheBoundOnceConvertedIsRefusedAndDeliversNothing(t *testing.T) {
	arrival := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	session := videoSession(CompositeOptions{})
	body := encodeInit(t, testAVCInit(t, 25))
	body = append(body, testFragment(t, 1, uint64(maxIngestTicks-1), testVideoSamples(2, 1), 48)...)
	if accepted, reason := deliverBody(t, session, body, arrival); accepted != 1 ||
		reason != RefusedFragmentMalformed {
		t.Errorf("a header and a 25 Hz fragment at tfdt 2^52-1: %d taken, refused %q; want the "+
			"header only and %q", accepted, reason, RefusedFragmentMalformed)
	}
	select {
	case unit := <-session.units:
		t.Fatalf("the refused fragment delivered a unit with DTS %d", unit.DTS)
	default:
	}

	wallclock := arrival.Unix() * 25
	if accepted, reason := deliverBody(t, session,
		testFragment(t, 2, uint64(wallclock), testVideoSamples(2, 1), 48), arrival); accepted != 1 {
		t.Fatalf("a wall-clock tfdt at 25 Hz was refused %q", reason)
	}
	if unit := <-session.units; unit.DTS != arrival.Unix()*deliveredTimescale {
		t.Errorf("the wall-clock unit has DTS %d, want %d", unit.DTS, arrival.Unix()*deliveredTimescale)
	}
}

// The parameter sets ride on the one unit that opens the epoch, and the records
// are the CMAF header's own — which is what the packager builds an init segment
// from.
func TestTheParameterSetsRideOnTheFirstUnitAfterAHeader(t *testing.T) {
	track := &cmafTrack{id: "v1080"}
	body := encodeInit(t, testAVCInit(t, 90000))
	body = append(body, testFragment(t, 1, 0, testVideoSamples(2, 3600), 48)...)
	body = append(body, testFragment(t, 2, 7200, testVideoSamples(2, 3600), 48)...)
	units := feed(t, track, body, time.Now())

	if units[0].ParamSets == nil {
		t.Fatal("the first unit after a CMAF header carries no parameter sets")
	}
	if units[0].ParamSets.Codec != api.CodecAVC {
		t.Errorf("codec = %q, want %q", units[0].ParamSets.Codec, api.CodecAVC)
	}
	want := [][]byte{decodeHex(t, testCaptureSPS), decodeHex(t, testCapturePPS)}
	if len(units[0].ParamSets.Records) != 2 {
		t.Fatalf("got %d records, want an SPS and a PPS", len(units[0].ParamSets.Records))
	}
	for i := range want {
		if !bytes.Equal(units[0].ParamSets.Records[i], want[i]) {
			t.Errorf("record %d is not the one the avcC carried", i)
		}
	}
	for i := 1; i < len(units); i++ {
		if units[i].ParamSets != nil {
			t.Errorf("unit %d also carries parameter sets, and only the one that opens the epoch may", i)
		}
	}
}

// A retransmitted header is absorbed and does not open an epoch, which is what
// §6.2 item 6 and §3's CMAFstream definition together require; a header whose
// sets differ does open one.
func TestARetransmittedHeaderIsAbsorbedAndAChangedOneOpensAnEpoch(t *testing.T) {
	track := &cmafTrack{id: "v1080"}
	init := testAVCInit(t, 90000)

	opened, _, err := track.header(init)
	if err != nil || !opened {
		t.Fatalf("the first header: opened = %t, err = %v", opened, err)
	}
	opened, _, err = track.header(testAVCInit(t, 90000))
	if err != nil {
		t.Fatalf("a retransmitted header: %v", err)
	}
	if opened {
		t.Error("an identical retransmitted CMAF header opened a parameter-set epoch")
	}

	// A different SPS is a different epoch.
	changed := mp4.CreateEmptyInit()
	trak := changed.AddEmptyTrack(90000, "video", "und")
	other := decodeHex(t, testCaptureSPS)
	other[len(other)-1] ^= 0x01
	if err := trak.SetAVCDescriptor("avc1",
		[][]byte{other}, [][]byte{decodeHex(t, testCapturePPS)}, true); err != nil {
		t.Fatalf("building a changed descriptor: %v", err)
	}
	opened, _, err = track.header(changed)
	if err != nil {
		t.Fatalf("a changed header: %v", err)
	}
	if !opened {
		t.Error("a CMAF header with different parameter sets did not open an epoch")
	}
}

// A mid-stream timescale change is refused by name rather than followed.
func TestAMidStreamTimescaleChangeIsRefusedByName(t *testing.T) {
	track := &cmafTrack{id: "v1080"}
	if _, _, err := track.header(testAVCInit(t, 90000)); err != nil {
		t.Fatalf("the first header: %v", err)
	}
	_, _, err := track.header(testAVCInit(t, 12800))

	var refused *errIngestRefused
	if !errors.As(err, &refused) || refused.reason != RefusedTimescaleChanged {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedTimescaleChanged)
	}
	if track.timescale != 90000 {
		t.Errorf("the refused header changed the track's timescale to %d", track.timescale)
	}
}

// A timescale of zero is "unknown" and not "default" (timescale.go), so it is
// refused rather than reaching the stage as one.
func TestAHeaderWithNoUsableTimescaleIsRefused(t *testing.T) {
	init := mp4.CreateEmptyInit()
	trak := init.AddEmptyTrack(90000, "video", "und")
	if err := trak.SetAVCDescriptor("avc1",
		[][]byte{decodeHex(t, testCaptureSPS)}, [][]byte{decodeHex(t, testCapturePPS)}, true); err != nil {
		t.Fatalf("building a descriptor: %v", err)
	}
	trak.Mdia.Mdhd.Timescale = 0

	_, _, err := (&cmafTrack{id: "v1080"}).header(init)
	var refused *errIngestRefused
	if !errors.As(err, &refused) || refused.reason != RefusedTimescaleUnusable {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedTimescaleUnusable)
	}
}

// A fragment before its track's CMAF header is §5.3 item 5c's condition, and it
// earns that clause's 412.
func TestAFragmentBeforeItsHeaderIsRefusedAsAMissingInitialisation(t *testing.T) {
	track := &cmafTrack{id: "v1080"}
	var units []api.MediaUnit
	err := readIngestBoxes(
		bytes.NewReader(testFragment(t, 1, 0, testVideoSamples(1, 3600), 48)),
		defaultFragmentBudget, nil,
		func(item ingestItem) error {
			_, err := track.units(item.Fragment, time.Now(), &units)
			return err
		})

	var refused *errIngestRefused
	if !errors.As(err, &refused) || refused.reason != RefusedNoInit {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedNoInit)
	}
	if status := ingestRefusalStatus(refused.reason); status != 412 {
		t.Errorf("status = %d, want 412 (§5.3 item 5c)", status)
	}
}

// A codec this build does not package is §5.3 item 5b's condition, and it earns
// that clause's 415 rather than being packaged into something a player would
// reject.
func TestAHeaderForACodecThisBuildDoesNotPackageIsRefused(t *testing.T) {
	init := mp4.CreateEmptyInit()
	init.AddEmptyTrack(90000, "video", "und")

	_, _, err := (&cmafTrack{id: "v1080"}).header(init)
	var refused *errIngestRefused
	if !errors.As(err, &refused) || refused.reason != RefusedUnsupportedCodec {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedUnsupportedCodec)
	}
	if status := ingestRefusalStatus(refused.reason); status != 415 {
		t.Errorf("status = %d, want 415 (§5.3 item 5b)", status)
	}
}

// labl of §6.3 item 12: the group label is the name, the per-language ones are
// not, and a header with several labels and no group label yields none rather
// than the first.
func TestTheGroupLablIsTheTracksLabel(t *testing.T) {
	label := func(labls ...*mp4.LablBox) string {
		init := testAVCInit(t, 90000)
		udta := &mp4.UdtaBox{}
		for _, labl := range labls {
			udta.AddChild(labl)
		}
		init.Moov.Traks[0].AddChild(udta)

		track := &cmafTrack{id: "v1080"}
		if _, got, err := track.header(init); err != nil {
			t.Fatalf("reading a header with labels: %v", err)
		} else {
			return got
		}
		return ""
	}

	if got := label(); got != "" {
		t.Errorf("a header with no labl reported %q", got)
	}
	if got := label(&mp4.LablBox{LabelID: 1, Language: "en-US", Label: "Main camera"}); got != "Main camera" {
		t.Errorf("a single labl reported %q, want the label", got)
	}
	group := &mp4.LablBox{
		Flags: mp4.LablIsGroupLabelFlag, LabelID: 7, Language: "en-US", Label: "Main camera",
	}
	perLanguage := &mp4.LablBox{LabelID: 7, Language: "sv-SE", Label: "Huvudkamera"}
	if got := label(perLanguage, group); got != "Main camera" {
		t.Errorf("a group label beside a per-language one reported %q, want the group label", got)
	}
	if got := label(perLanguage,
		&mp4.LablBox{LabelID: 7, Language: "en-US", Label: "Main camera"}); got != "" {
		t.Errorf("two per-language labels and no group label reported %q, want none", got)
	}
}

// A CMAF header with two tracks does not say which track the POST is for.
func TestAHeaderWithTwoTracksIsRefused(t *testing.T) {
	init := testAVCInit(t, 90000)
	second := init.AddEmptyTrack(48000, "audio", "en")
	if err := second.SetAACDescriptor(2, 48000); err != nil {
		t.Fatalf("building a second track: %v", err)
	}

	_, _, err := (&cmafTrack{id: "v1080"}).header(init)
	var refused *errIngestRefused
	if !errors.As(err, &refused) || refused.reason != RefusedFragmentMalformed {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedFragmentMalformed)
	}
}

// A CMAF header missing any box on the way to the two things this receiver
// reads is a named refusal and not a nil dereference.
//
// Found by FuzzCMAFIngestFragment in three and a half minutes, on an input whose
// whole moov is the letter "0" repeated inside valid box headers: a trak with no
// tkhd panicked the trex lookup. A malformed header is the ordinary case on a
// door reachable from the internet (ING-12), so it is refused by name.
func TestAHeaderMissingABoxThisReceiverReadsIsRefusedRatherThanPanicking(t *testing.T) {
	for _, each := range []struct {
		name   string
		broken func(*mp4.InitSegment)
	}{
		{name: "no tkhd", broken: func(i *mp4.InitSegment) { i.Moov.Traks[0].Tkhd = nil }},
		{name: "no mdia", broken: func(i *mp4.InitSegment) { i.Moov.Traks[0].Mdia = nil }},
		{name: "no mdhd", broken: func(i *mp4.InitSegment) { i.Moov.Traks[0].Mdia.Mdhd = nil }},
		{name: "no minf", broken: func(i *mp4.InitSegment) { i.Moov.Traks[0].Mdia.Minf = nil }},
		{name: "no stbl", broken: func(i *mp4.InitSegment) { i.Moov.Traks[0].Mdia.Minf.Stbl = nil }},
		{name: "no stsd", broken: func(i *mp4.InitSegment) { i.Moov.Traks[0].Mdia.Minf.Stbl.Stsd = nil }},
		{name: "no moov", broken: func(i *mp4.InitSegment) { i.Moov = nil }},
	} {
		t.Run(each.name, func(t *testing.T) {
			init := testAVCInit(t, 90000)
			each.broken(init)

			_, _, err := (&cmafTrack{id: "v1080"}).header(init)
			var refused *errIngestRefused
			if !errors.As(err, &refused) || refused.reason != RefusedFragmentMalformed {
				t.Fatalf("err = %v, want a %s refusal", err, RefusedFragmentMalformed)
			}
		})
	}
}

// A fragment with a tfdt and no tfhd is the same class one box down: mp4ff's
// GetFullSamples reads traf.Tfhd without checking it.
func TestAFragmentWithNoTfhdIsRefusedRatherThanPanicking(t *testing.T) {
	track := &cmafTrack{id: "v1080"}
	if _, _, err := track.header(testAVCInit(t, 90000)); err != nil {
		t.Fatalf("the header: %v", err)
	}

	fragment := mp4.NewFragment()
	moof := &mp4.MoofBox{}
	traf := &mp4.TrafBox{}
	if err := traf.AddChild(mp4.CreateTfdt(0)); err != nil {
		t.Fatal(err)
	}
	if err := moof.AddChild(traf); err != nil {
		t.Fatal(err)
	}
	fragment.AddChild(moof)
	fragment.AddChild(&mp4.MdatBox{})

	var units []api.MediaUnit
	_, err := track.units(fragment, time.Now(), &units)
	var refused *errIngestRefused
	if !errors.As(err, &refused) || refused.reason != RefusedFragmentMalformed {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedFragmentMalformed)
	}
}

// A fragment declaring more samples than a CMAF fragment can hold is refused
// before mp4ff is asked for them.
//
// This is the bound the *byte* budget cannot express, and the fuzz target is
// what found the gap: a moof inside the 1 MiB metadata bound can declare a
// quarter of a million samples, because mp4ff validates the count against the
// box size and four bytes of trun entry buy one. Each of those becomes an
// api.MediaUnit, so the cost of a fragment is not proportional to the bytes it
// occupies — 11 fuzz workers reached 3.9 GiB and one was killed.
func TestAFragmentDeclaringMoreSamplesThanAFragmentHoldsIsRefused(t *testing.T) {
	track := &cmafTrack{id: "v1080"}
	if _, _, err := track.header(testAVCInit(t, 90000)); err != nil {
		t.Fatalf("the header: %v", err)
	}

	// The cheapest way to declare many samples: duration only, four bytes each.
	body := testFragment(t, 1, 0, testVideoSamples(fragmentSamples(0)+1, 3600), 1)
	var refused *errIngestRefused
	err := readIngestBoxes(bytes.NewReader(body), defaultFragmentBudget, nil,
		func(item ingestItem) error {
			var units []api.MediaUnit
			_, err := track.units(item.Fragment, time.Now(), &units)
			if len(units) != 0 {
				t.Errorf("a refused fragment produced %d units", len(units))
			}
			return err
		})
	if !errors.As(err, &refused) || refused.reason != RefusedTooManySamples {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedTooManySamples)
	}

	// And a fragment at the bound is accepted, so the bound is a bound and not
	// a ceiling nothing real reaches from below.
	ok := testFragment(t, 2, 0, testVideoSamples(fragmentSamples(0), 3600), 1)
	var units []api.MediaUnit
	if err := readIngestBoxes(bytes.NewReader(ok), defaultFragmentBudget, nil,
		func(item ingestItem) error {
			_, err := track.units(item.Fragment, time.Now(), &units)
			return err
		}); err != nil {
		t.Fatalf("a fragment at the bound: %v", err)
	}
	if len(units) != fragmentSamples(0) {
		t.Errorf("got %d units, want %d", len(units), fragmentSamples(0))
	}
}

// testAACInitWithConfig builds an audio CMAF header carrying an exact
// AudioSpecificConfig, replacing the one SetAACDescriptor derives.
//
// Both the field and the child are swapped: the sample entry keeps its decoder
// configuration in Esds *and* in Children, and encoding walks the children, so
// replacing one of the two would write the descriptor this test is trying to
// avoid.
func testAACInitWithConfig(t *testing.T, timescale uint32, config []byte) *mp4.InitSegment {
	t.Helper()
	init := testAACInit(t, timescale)
	entry := init.Moov.Trak.Mdia.Minf.Stbl.Stsd.Mp4a
	replacement := mp4.CreateEsdsBox(config)
	for i := range entry.Children {
		if entry.Children[i].Type() == "esds" {
			entry.Children[i] = replacement
		}
	}
	entry.Esds = replacement
	return init
}

// aacConfigWithNoChannelConfiguration is the two-byte AudioSpecificConfig that
// declares AAC-LC at 48 kHz with **channel_configuration 0**.
//
// Zero is legal per ISO/IEC 14496-3 — the layout is then carried in a
// program_config_element in the payload — and it is the shape internal/paramsets
// bounds (dev-177's boundedAACConfig) because this build packages mono and stereo
// only. The same bytes are FuzzParamSets' `aac-asc-with-no-channel-configuration`
// seed.
var aacConfigWithNoChannelConfiguration = []byte{0x11, 0x80}

// An init the packager cannot describe is refused while reading the header,
// rather than accepted into a channel that then quarantines the track.
//
// Before this, readInitSegment never asked internal/paramsets anything: the
// epoch reached internal/channel, failed in describeTrack → InitSegment →
// describeAudio, and the sink's answer was s.unpackageable — the track's units
// dropped **silently**, with no counter and no log at that site. The channel ran
// without its audio and nothing said why (dev-178).
func TestAnInitThePackagerCannotDescribeIsRefusedWhileReadingTheHeader(t *testing.T) {
	_, _, err := (&cmafTrack{id: "a-main"}).header(
		testAACInitWithConfig(t, 48000, aacConfigWithNoChannelConfiguration))

	var refused *errIngestRefused
	if !errors.As(err, &refused) || refused.reason != RefusedInitUnpackageable {
		t.Fatalf("err = %v, want a %s refusal", err, RefusedInitUnpackageable)
	}
	// The refusal names what the packager objected to, so an operator can act
	// on it rather than being told only that the init was refused.
	if !strings.Contains(refused.detail, "channel") {
		t.Errorf("the refusal does not carry the reader's own words: %s", refused.detail)
	}
	if status := ingestRefusalStatus(refused.reason); status != 415 {
		t.Errorf("status = %d, want 415 (§5.3 item 5b, an unsupported media type)", status)
	}

	// The control: a conforming header of each codec still passes, so the new
	// gate is a gate and not a wall.
	for name, init := range map[string]*mp4.InitSegment{
		"AAC stereo at 48 kHz": testAACInit(t, 48000),
		"AVC":                  testAVCInit(t, 90000),
	} {
		if _, _, err := (&cmafTrack{id: "t"}).header(init); err != nil {
			t.Errorf("a conforming %s header was refused: %v", name, err)
		}
	}
}
