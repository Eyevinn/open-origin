package timing

import (
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// TestTheAnchoringTrackFollowsTheLegThatIsPlacing is #655. A two-leg ladder
// rides one encoder clock from two inputs, and the leg that anchored the
// channel is lost 200 s in while the other runs on — #349's shape, a channel
// left DEGRADED on its remaining legs. Frame-rate detection (observeRate)
// reads the anchoring track only, and that track was set once, so it read a
// lost leg for the rest of the channel's life. The anchoring track now follows
// the leg that is placing; with both legs up it stays where it is.
func TestTheAnchoringTrackFollowsTheLegThatIsPlacing(t *testing.T) {
	const frames = 25 * 400
	for _, c := range []struct {
		lost time.Duration
		want api.TrackID
	}{{0, "v720"}, {200 * time.Second, "v1080"}} {
		v720 := skewedVideoUnits(frames, 0)
		v1080 := skewedVideoUnits(frames, 0)
		var units []api.MediaUnit
		for i := range v720 {
			v1080[i].TrackID = "v1080"
			v1080[i].ArrivalTS = v1080[i].ArrivalTS.Add(time.Millisecond)
			if c.lost == 0 || v720[i].ArrivalTS.Sub(stageEpoch) < c.lost {
				units = append(units, v720[i])
			}
			units = append(units, v1080[i])
		}
		slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })
		options := videoOnly()
		options.Tracks["v1080"] = Track{Timescale: VideoTimescale, Video: true}
		options.PaceToArrival = true
		if got, _ := anchoringTrackTrades(t, units, options); got != c.want {
			t.Errorf("anchoring leg lost at %v (0 = never): the anchoring track is %q, want %q", c.lost, got, c.want)
		}
	}
}

// anchoringTrackTrades forwards units through a stage and reads its anchoring
// track at the end, and how many times it changed hands on the way.
func anchoringTrackTrades(t *testing.T, units []api.MediaUnit, options StageOptions) (api.TrackID, int) {
	t.Helper()
	s, err := newStage(options)
	if err != nil {
		t.Fatalf("newStage: %v", err)
	}
	out := make(chan GridUnit)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range out {
		}
	}()
	traded, track := 0, api.TrackID("")
	for _, unit := range units {
		if !s.forward(t.Context(), unit, out) {
			t.Fatal("the stage stopped")
		}
		if s.anchorTrack != track {
			if track != "" {
				traded++
			}
			track = s.anchorTrack
		}
	}
	close(out)
	<-done
	return track, traded
}

// TestTwoLegsStampedPerFragmentDoNotTradeTheClock is #655's review. A leg whose
// receiver stamps whole fragments is silent between them for up to a
// fragment, and with fragments a whole segment long and a little jitter, that
// silence passed the one-segment line followClock first used for a lost leg:
// two co-clocked legs, both delivering, traded the anchoring track 145 times
// in an hour. Both deliver throughout here, so it stays where it is.
func TestTwoLegsStampedPerFragmentDoNotTradeTheClock(t *testing.T) {
	const frames = 25 * 3600
	options := videoOnly()
	options.Tracks["v1080"] = Track{Timescale: VideoTimescale, Video: true}
	options.PaceToArrival = true
	v720 := stampedPerFragment(skewedVideoUnits(frames, 0), 50, 50*time.Millisecond, 1)
	v1080 := stampedPerFragment(skewedVideoUnits(frames, 0), 50, 50*time.Millisecond, 2)
	for i := range v1080 {
		v1080[i].TrackID = "v1080"
	}
	units := append(v720, v1080...)
	slices.SortStableFunc(units, func(a, b api.MediaUnit) int { return a.ArrivalTS.Compare(b.ArrivalTS) })

	if _, traded := anchoringTrackTrades(t, units, options); traded != 0 {
		t.Errorf("two legs delivering throughout traded the anchoring track %d times in an hour, want none", traded)
	}
}

// stampedPerFragment stamps every unit of each run of frag units with one
// arrival, the instant its last unit arrived plus a jitter drawn up to jitter
// — a receiver that delivers whole fragments, as internal/ingest's
// CMAF-Ingest door does.
func stampedPerFragment(units []api.MediaUnit, frag int, jitter time.Duration, seed uint64) []api.MediaUnit {
	rng := rand.New(rand.NewPCG(seed, 7))
	for i := 0; i < len(units); i += frag {
		end := min(i+frag, len(units))
		at := units[end-1].ArrivalTS.Add(time.Duration(rng.Int64N(int64(jitter) + 1)))
		for k := i; k < end; k++ {
			units[k].ArrivalTS = at
		}
	}
	return units
}
