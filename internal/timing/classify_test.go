package timing

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// classify has no fMP4 in the loop and no clock, so ADR-0008's whole decision
// table is a golden over plain fixtures: feed a held run and a policy, assert
// the verdict.

var classifyPolicy = api.ClassificationPolicy{DriftTolerance: 0, Debounce: 3}

func TestTheClassifyDecisionTableIsAGolden(t *testing.T) {
	cases := []struct {
		name   string
		held   []api.MediaUnit
		policy api.ClassificationPolicy
	}{
		{
			name:   "empty",
			held:   nil,
			policy: classifyPolicy,
		},
		{
			name:   "one anomalous unit, below debounce",
			held:   []api.MediaUnit{unit(1000)},
			policy: classifyPolicy,
		},
		{
			// The case the outline names explicitly: a lone anomaly — one unit
			// that does not repeat itself — never reaches a boundary. It stays
			// Undecided until debounce, then resolves Concealed rather than
			// being acted on early.
			name:   "a lone anomaly is concealed, never boundary-ed",
			held:   []api.MediaUnit{unit(1000), unit(1), unit(50), unit(9)},
			policy: classifyPolicy,
		},
		{
			name:   "steps agree for exactly debounce units: reanchored",
			held:   []api.MediaUnit{unit(1000), unit(1600), unit(2200)},
			policy: classifyPolicy,
		},
		{
			name:   "steps agree for one unit short of debounce: undecided",
			held:   []api.MediaUnit{unit(1000), unit(1600)},
			policy: classifyPolicy,
		},
		{
			name:   "steps disagree throughout: concealed",
			held:   []api.MediaUnit{unit(1000), unit(1600), unit(1900)},
			policy: classifyPolicy,
		},
		{
			name:   "a non-positive step never corroborates",
			held:   []api.MediaUnit{unit(1000), unit(1000), unit(1000)},
			policy: classifyPolicy,
		},
		{
			name:   "a paramset epoch is reconfigure at once, even alone",
			held:   []api.MediaUnit{unitWithParamSets(1000)},
			policy: classifyPolicy,
		},
		{
			name:   "a paramset epoch is reconfigure even before debounce is met",
			held:   []api.MediaUnit{unit(1000), unitWithParamSets(1600)},
			policy: classifyPolicy,
		},
		{
			name:   "debounce of zero behaves as one",
			held:   []api.MediaUnit{unit(1000)},
			policy: api.ClassificationPolicy{Debounce: 0},
		},
		{
			name:   "a longer debounce still needs every one of its units to agree",
			held:   []api.MediaUnit{unit(1000), unit(1600), unit(2200), unit(2800), unit(3400)},
			policy: api.ClassificationPolicy{Debounce: 5},
		},
		{
			// The case that has to be here, because every other fixture in this
			// tree carries PTS == DTS and therefore cannot express it. Real AVC
			// arrives in decode order with reordered presentation timestamps, so
			// the PTS steps swing above and below the frame duration and no two
			// consecutive ones need agree. Corroborating on PTS reads this run —
			// a perfectly healthy 25 fps stream that genuinely restarted — as
			// uncorroborated and conceals a real encoder restart. The DTS steps
			// are exactly one frame duration apart, which is what decode order
			// means.
			name:   "a B-frame run corroborates on decode order, not presentation order",
			held:   bFrameRun(3),
			policy: classifyPolicy,
		},
	}

	var out strings.Builder
	out.WriteString("# case                                                          verdict\n")
	for _, tc := range cases {
		verdict := classify(tc.held, tc.policy)
		fmt.Fprintf(&out, "%-60s %s\n", tc.name, verdict)
	}
	testgolden.Assert(t, "classify-table", []byte(out.String()))
}

// TestDebounceExpiryIsWhenTheVerdictCanFirstBeReanchored: undecided for every
// prefix shorter than policy.Debounce, and reanchored the instant the run
// reaches it with agreeing steps — never earlier, however convincing a shorter
// prefix looks.
func TestDebounceExpiryIsWhenTheVerdictCanFirstBeReanchored(t *testing.T) {
	policy := api.ClassificationPolicy{Debounce: 4}
	full := []api.MediaUnit{unit(1000), unit(1600), unit(2200), unit(2800), unit(3400)}

	for length := 0; length < policy.Debounce; length++ {
		if got := classify(full[:length], policy); got != VerdictUndecided {
			t.Errorf("classify(%d units, debounce %d) = %s, want undecided",
				length, policy.Debounce, got)
		}
	}
	if got := classify(full[:policy.Debounce], policy); got != VerdictReanchored {
		t.Errorf("classify(%d units, debounce %d) = %s, want reanchored at expiry",
			policy.Debounce, policy.Debounce, got)
	}
}

// TestAParamsetEpochShortCircuitsDebounce: M1 never absorbs an inband change,
// so it is decided the moment it is seen — even a debounce that would never
// otherwise expire (Debounce larger than the run) must not hold it back.
func TestAParamsetEpochShortCircuitsDebounce(t *testing.T) {
	policy := api.ClassificationPolicy{Debounce: 100}
	held := []api.MediaUnit{unitWithParamSets(1000)}

	if got := classify(held, policy); got != VerdictReconfigured {
		t.Errorf("classify with a paramset epoch and unmet debounce = %s, want reconfigure", got)
	}
}

func TestAParamsetChangeIsNeverAbsorbedInband(t *testing.T) {
	if got := classify([]api.MediaUnit{unitWithParamSets(1000)}, classifyPolicy); got != VerdictReconfigured {
		t.Errorf("M1 paramset change = %s, want reconfigure", got)
	}
}

// unit is a minimal held unit at the given PTS, on one track — classify does
// not read TrackID, so every fixture in this file uses one.
func unit(pts int64) api.MediaUnit {
	return api.MediaUnit{TrackID: "v720", PTS: pts, DTS: pts}
}

// bFrameRun is n units of reordered AVC: DTS advances by one frame duration each
// time, and PTS follows the IBBP pattern libx264 emits by default — the shape the
// live encoder was measured producing (126000/133200, 129600/140400,
// 133200/136800, …), where the presentation stamp runs ahead of decode by up to
// two frames and back again.
func bFrameRun(n int) []api.MediaUnit {
	const step = 3600 // 25 fps on a 90 kHz clock

	// The presentation offset, in frames, of each unit in decode order. It repeats,
	// which is what makes the PTS steps cycle rather than settle.
	offsets := []int64{2, 4, 1, 3}

	units := make([]api.MediaUnit, 0, n)
	for i := range n {
		dts := int64(i) * step
		unit := unit(dts + offsets[i%len(offsets)]*step)
		unit.DTS = dts
		units = append(units, unit)
	}
	return units
}

func unitWithParamSets(pts int64) api.MediaUnit {
	u := unit(pts)
	sets := api.ParamSets{Codec: api.CodecAVC, Records: [][]byte{{0x67}}}
	u.ParamSets = &sets
	return u
}
