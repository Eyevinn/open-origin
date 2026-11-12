package channel

import (
	"bytes"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// #585 is #562 one layer up. internal/timing's
// TestARefusedRunHandsItsParameterSetsToTheLegsNextUnit pins that a refused
// run's parameter sets reach the leg's next placed unit. This file pins what that
// is for: the init the leg is packaged under once it is released.
//
// The sink reconfigures only on a unit that carries ParamSets (Sink.push), and
// an out-of-band door states an epoch once — eRTMP's sequence header once per
// publish, CMAF-Ingest's header once per session — with samples that carry no
// sets of their own. So the stage's output is the sink's only source of the
// epoch a leg's encoder restarted with, and a refusal that lost it leaves the
// leg's new pictures under the old encode's init.

// refusedRestartLeg is the leg whose encoder restarts alone.
const refusedRestartLeg api.TrackID = "v540"

// refusedRestartUnits is ladderTracks' ladder with refusedRestartLeg's encoder
// restarting alone at restartAt: its PTS returns to zero while its arrival
// carries on, and its first IDR states a changed SPS out of band, on the unit
// and in no sample. The siblings and the audio, one mux, keep counting until
// siblingsGone and then end, which is what lets the restarted leg break the
// anchor. The restarted leg runs on until frames.
//
// For one picture the restarted leg's unit arrives after its siblings' do, as
// its own mux's would: an out-of-band epoch is Reconfigured on its first held
// unit, so a restart that arrived first would be acted on before a sibling had
// spoken, and nothing would be refused.
func refusedRestartUnits(restartAt, siblingsGone, frames int, restarted *api.ParamSets) []api.MediaUnit {
	original := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf720SPS, reconfPPS}}
	arrival := func(ticks int64) time.Time { return sinkEpoch.Add(time.Duration(ticks) * time.Second / 90000) }
	slice := func(idr bool, frame int) []byte {
		header := byte(0x41)
		if idr {
			header = 0x65
		}
		return []byte{0x00, 0x00, 0x00, 0x02, header, byte(frame)}
	}

	var units []api.MediaUnit
	for _, leg := range coalesceVideoLegs {
		for frame := range frames {
			elapsed := int64(frame) * reconfVideoStep
			pts := elapsed
			if leg == refusedRestartLeg && frame >= restartAt {
				pts = int64(frame-restartAt) * reconfVideoStep
			} else if leg != refusedRestartLeg && frame >= siblingsGone {
				break
			}
			idr := (pts/reconfVideoStep)%reconfGOP == 0
			unit := api.MediaUnit{
				TrackID: leg, PTS: pts, DTS: pts, ArrivalTS: arrival(elapsed),
				RandomAccess: idr, Payload: slice(idr, frame),
			}
			switch {
			case frame == 0:
				unit.ParamSets = original
			case leg == refusedRestartLeg && frame == restartAt:
				unit.ParamSets = restarted
			}
			units = append(units, unit)
		}
	}
	for frame := 0; int64(frame)*reconfAudioStep < int64(siblingsGone)*reconfVideoStep; frame++ {
		elapsed := int64(frame) * reconfAudioStep
		unit := api.MediaUnit{
			TrackID: "a-main", PTS: elapsed, DTS: elapsed, ArrivalTS: arrival(elapsed),
			RandomAccess: true, Payload: []byte{0x21, byte(frame)},
		}
		if frame == 0 {
			unit.ParamSets = &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{reconfASC}}
		}
		units = append(units, unit)
	}

	sort.SliceStable(units, func(i, j int) bool {
		if !units[i].ArrivalTS.Equal(units[j].ArrivalTS) {
			return units[i].ArrivalTS.Before(units[j].ArrivalTS)
		}
		return units[i].TrackID != refusedRestartLeg && units[j].TrackID == refusedRestartLeg
	})
	return units
}

// countingRefusals counts the restarted leg's refused units and delegates every
// other method to a real Health reporter.
type countingRefusals struct {
	monitor.Reporter

	refused int
}

func (c *countingRefusals) UnitsUnanchorable(track api.TrackID, seg int64) {
	if track == refusedRestartLeg {
		c.refused++
	}
	c.Reporter.UnitsUnanchorable(track, seg)
}

// TestARefusedLegIsPackagedUnderItsRestartedEncodesInit is #585: a ladder leg
// whose encoder restarted alone with a changed SPS, stated out of band, is
// refused (ADR-0012) while its siblings agree with the anchor, and released when
// their feed ends. The init its new timeline is packaged under is the restarted
// SPS's, in the log and in the stored bytes, and the leg writes segments under
// it.
//
// The release is the leg breaking the anchor, which it can do only on its own
// IDR once no sibling has agreed with the anchor since its held run began. The
// first refused run fills the evidence buffer (defaultMaxSuspect, 256 frames)
// and is refused well after the siblings end, and the leg's next IDR after that
// is frame 400. The feed runs on past it for long enough that the
// reconfiguration the epoch opens leaves the position it opened in, which is
// what commits it (pendingReconfigure.ready). A feed that ended at frame 400
// had its last run flushed unbroken at the close and left the reconfiguration
// uncommitted. The anchor break and the new epoch land on the same IDR, so they
// are one boundary, the reconfiguration, and no re-anchor is counted for it
// (TestARestartWithNewSettingsIsOneBoundaryAndNotTwo).
func TestARefusedLegIsPackagedUnderItsRestartedEncodesInit(t *testing.T) {
	t.Parallel()
	const (
		restartAt    = 100
		siblingsGone = 160
		frames       = 600
	)
	restarted := &api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{reconf1080SPS, reconfPPS}}

	segments, events := store.NewMemory(store.Options{}), newTimeline(t)
	options := sinkOptions(segments, events, sinkEpoch)
	options.Tracks = ladderTracks()
	report := &countingRefusals{Reporter: monitor.NewHealth(timing.NewScriptedClock(sinkEpoch)).Channel("ch-a")}
	options.Report = report
	sink := NewSink(options)

	in := make(chan api.MediaUnit)
	go func() {
		defer close(in)
		for _, unit := range refusedRestartUnits(restartAt, siblingsGone, frames, restarted) {
			in <- unit
		}
	}()
	if err := sink.Drain(t.Context(), in, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}
	run := trunkRun{sink: sink, segments: segments, events: events}

	if report.refused == 0 {
		t.Fatal("the restarted leg's run was never refused, so this test asserts nothing about refuse")
	}

	opened := configurationOpenedRows(t, run)
	if len(opened) == 0 {
		t.Fatal("the log holds no ConfigurationOpened row")
	}
	if ref, found := initFor(opened[0], refusedRestartLeg); !found || len(ref.ParamSets.Records) == 0 ||
		!bytes.Equal(ref.ParamSets.Records[0], reconf720SPS) {
		t.Fatalf("Configuration %d's %s init does not carry the original SPS, so the fixture is not the case",
			opened[0].ConfigID, refusedRestartLeg)
	}

	last := opened[len(opened)-1]
	ref, found := initFor(last, refusedRestartLeg)
	if !found || len(ref.ParamSets.Records) == 0 || !bytes.Equal(ref.ParamSets.Records[0], reconf1080SPS) {
		var stated []byte
		if found && len(ref.ParamSets.Records) > 0 {
			stated = ref.ParamSets.Records[0]
		}
		t.Fatalf("after its release the restarted leg is packaged under Configuration %d, whose %s init "+
			"states SPS % x, want the restart's % x: the refused run dropped the epoch its encoder "+
			"restarted with (%d Configurations opened)", last.ConfigID, refusedRestartLeg, stated,
			reconf1080SPS, len(opened))
	}

	track := api.TrackRef{Channel: "ch-a", ConfigID: last.ConfigID, Track: refusedRestartLeg}
	init, err := segments.ReadInit(track, ref.Version)
	if err != nil {
		t.Fatalf("reading Configuration %d's %s init: %v", last.ConfigID, refusedRestartLeg, err)
	}
	if got := initAVCSets(t, init); !slices.EqualFunc(got, restarted.Records, bytes.Equal) {
		t.Errorf("Configuration %d's stored %s init carries sets % x, want the restart's % x",
			last.ConfigID, refusedRestartLeg, got, restarted.Records)
	}
	if len(segments.SegmentNumbers(track)) == 0 {
		t.Errorf("the restarted leg wrote no segment under Configuration %d", last.ConfigID)
	}
}
