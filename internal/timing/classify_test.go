package timing

import (
	"fmt"
	"strings"
	"testing"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// classify has no fMP4 in the loop and no clock, so ADR-0008's whole decision
// table is a golden over plain fixtures: feed a held run and a policy, assert
// the verdict.

var classifyPolicy = api.ClassificationPolicy{DriftTolerance: 0, Debounce: 3}

// inbandPolicy is classifyPolicy with PKG-1's other carriage, and it is the
// only difference between the rows it appears in and the rows above them: the
// parameter sets are not in the init, so an epoch stops being definitive on its
// own (m3-contribution AD-8).
var inbandPolicy = api.ClassificationPolicy{DriftTolerance: 0, Debounce: 3, InbandParamSets: true}

func TestTheClassifyDecisionTableIsAGolden(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		held   []api.MediaUnit
		policy api.ClassificationPolicy
		// locked is the Configuration's own timing, and its zero value — no
		// source timescale, no rate — is every row this table carried before
		// the rate fit existed. That is what keeps those rows byte-identical:
		// a tolerance of zero is the exact-equality corroboration rule, and no
		// locked rate means nothing for a settled one to differ from.
		locked lockedRate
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
		{
			// The rows the rate fit adds, all four with a Configuration open, so
			// every row above stays exactly what it was.
			//
			// A millisecond-quantised feed at the locked rate: the steps are 33,
			// 34, 33 and no two are equal, which is why exact corroboration
			// concealed every real break on an Enhanced RTMP input. Within one
			// tick of each other, they are one cadence — the locked one — so
			// this is the re-anchor it always should have been.
			name:   "a quantised run at the locked rate corroborates and reanchors",
			held:   []api.MediaUnit{unit(0), unit(33), unit(67), unit(100)},
			policy: classifyPolicy,
			locked: lockedRate{sourceTimescale: 1000, rate: api.Rational{Num: 30000, Den: 1001}},
		},
		{
			// The same feed stepping 20 ms: 50 fps, a member of the broadcast
			// set, and thirteen milliseconds from the locked rate's own step.
			// The frame rate belongs to the Configuration (TIME-1), so this
			// opens one instead of re-anchoring into a grid that no longer
			// describes the stream.
			name:   "a quantised run that settled at another broadcast rate re-rates",
			held:   []api.MediaUnit{unit(0), unit(20), unit(40), unit(60)},
			policy: classifyPolicy,
			locked: lockedRate{sourceTimescale: 1000, rate: api.Rational{Num: 30000, Den: 1001}},
		},
		{
			// 90000/2500 is 36 fps, which no broadcast feed carries. A
			// Configuration carries a rate and a grid derived from it, so a run
			// whose cadence fits nothing has no Configuration to open: it
			// re-anchors, which is this table's answer before the fit and the
			// safe one.
			name:   "a run at a rate outside the broadcast set reanchors rather than re-rating",
			held:   []api.MediaUnit{unit(0), unit(2500), unit(5000), unit(7500)},
			policy: classifyPolicy,
			locked: lockedRate{sourceTimescale: 90000, rate: api.Rational{Num: 25, Den: 1}},
		},
		{
			// The rows the carriage adds, all four with policy.InbandParamSets
			// set, so every row above stays exactly what it was — every channel
			// that says nothing about carriage is out-of-band and reaches none of
			// these four.
			//
			// The first pair is the whole change. Out-of-band, a held run carrying
			// an epoch is reconfigure the instant it is seen, whatever its timing
			// says and before debounce applies — that is the row three above.
			// Inband, the sets are not in the init, so the epoch decides nothing
			// here: this run's steps disagree, so its timing says no boundary, and
			// the epoch it carries makes that Absorbed rather than Concealed.
			name:   "an inband epoch on a run whose steps disagree is absorbed",
			held:   []api.MediaUnit{unit(1000), unitWithParamSets(1600), unit(1900)},
			policy: inbandPolicy,
		},
		{
			// Still undecided below debounce, which is the half that makes the
			// gate a gate rather than a second shortcut: an inband epoch does not
			// short-circuit to anything, so a run too short to judge is judged
			// later rather than absorbed early.
			name:   "an inband epoch below debounce is still undecided",
			held:   []api.MediaUnit{unitWithParamSets(1000)},
			policy: inbandPolicy,
		},
		{
			// And an inband epoch inside a run that *does* corroborate a shift is
			// the shift, not an absorption. Absorbing this would lose a real
			// discontinuity because the unit that carried it happened to restate a
			// parameter set — the one way the fourth response could do harm.
			name:   "an inband epoch inside a corroborated shift still reanchors",
			held:   []api.MediaUnit{unit(1000), unitWithParamSets(1600), unit(2200)},
			policy: inbandPolicy,
		},
		{
			// An inband run carrying no epoch is untouched by the carriage: the
			// gate reads the epoch and the carriage together or neither.
			name:   "an inband run with no epoch is concealed exactly as out-of-band",
			held:   []api.MediaUnit{unit(1000), unit(1600), unit(1900)},
			policy: inbandPolicy,
		},
		{
			// And the tolerance is not slack: a run swinging seventeen
			// milliseconds is not a constant frame rate at any quantisation,
			// and it is concealed with a Configuration open exactly as it is
			// without one.
			name:   "the fit tolerance does not rescue a run whose steps swing",
			held:   []api.MediaUnit{unit(0), unit(33), unit(83), unit(116)},
			policy: classifyPolicy,
			locked: lockedRate{sourceTimescale: 1000, rate: api.Rational{Num: 30000, Den: 1001}},
		},
	}

	var out strings.Builder
	out.WriteString("# case                                                          verdict\n")
	for _, tc := range cases {
		verdict := classify(tc.held, tc.policy, tc.locked)
		fmt.Fprintf(&out, "%-60s %s\n", tc.name, verdict)
	}
	testgolden.Assert(t, "classify-table", []byte(out.String()))
}

// TestDebounceExpiryIsWhenTheVerdictCanFirstBeReanchored: undecided for every
// prefix shorter than policy.Debounce, and reanchored the instant the run
// reaches it with agreeing steps — never earlier, however convincing a shorter
// prefix looks.
func TestDebounceExpiryIsWhenTheVerdictCanFirstBeReanchored(t *testing.T) {
	t.Parallel()
	policy := api.ClassificationPolicy{Debounce: 4}
	full := []api.MediaUnit{unit(1000), unit(1600), unit(2200), unit(2800), unit(3400)}

	for length := 0; length < policy.Debounce; length++ {
		if got := classify(full[:length], policy, lockedRate{}); got != VerdictUndecided {
			t.Errorf("classify(%d units, debounce %d) = %s, want undecided",
				length, policy.Debounce, got)
		}
	}
	if got := classify(full[:policy.Debounce], policy, lockedRate{}); got != VerdictReanchored {
		t.Errorf("classify(%d units, debounce %d) = %s, want reanchored at expiry",
			policy.Debounce, policy.Debounce, got)
	}
}

// TestAParamsetEpochShortCircuitsDebounce: under out-of-band carriage the sets
// are in the init, so a change to them is decided the moment it is seen — even
// a debounce that would never otherwise expire (Debounce larger than the run)
// must not hold it back.
func TestAParamsetEpochShortCircuitsDebounce(t *testing.T) {
	t.Parallel()
	policy := api.ClassificationPolicy{Debounce: 100}
	held := []api.MediaUnit{unitWithParamSets(1000)}

	if got := classify(held, policy, lockedRate{}); got != VerdictReconfigured {
		t.Errorf("classify with a paramset epoch and unmet debounce = %s, want reconfigure", got)
	}
}

// TestTheCarriageDecidesWhetherAnEpochIsDefinitive is the gate, both ways, on
// one held run. It is the whole of what this task changed in classify: the same
// units and the same evidence reach two different verdicts because of one bool
// the Configuration published (PKG-1, m3-contribution AD-8).
//
// Out-of-band is asserted first and it is the default: the sets are in the
// init, so the epoch is the boundary and nothing about the run's timing can
// change that.
func TestTheCarriageDecidesWhetherAnEpochIsDefinitive(t *testing.T) {
	t.Parallel()
	// Steps that disagree, so the timing on its own says no boundary. The only
	// difference between the two calls is the carriage.
	held := []api.MediaUnit{unit(1000), unitWithParamSets(1600), unit(1900)}

	if got := classify(held, classifyPolicy, lockedRate{}); got != VerdictReconfigured {
		t.Errorf("an out-of-band epoch = %s, want reconfigure; the sets are in the init, "+
			"so a change to them is a change to the init", got)
	}
	if got := classify(held, inbandPolicy, lockedRate{}); got != VerdictAbsorbed {
		t.Errorf("an inband epoch on an uncorroborated run = %s, want absorb; the sets are not "+
			"in the init, so what the epoch costs is the sink's to decide", got)
	}

	// The clause that keeps the fourth response from losing a discontinuity: an
	// inband epoch inside a run that does corroborate a shift is the shift.
	shifting := []api.MediaUnit{unit(1000), unitWithParamSets(1600), unit(2200)}
	if got := classify(shifting, inbandPolicy, lockedRate{}); got != VerdictReanchored {
		t.Errorf("an inband epoch inside a corroborated shift = %s, want re-anchor; absorbing it "+
			"would lose a real break because the unit carrying it restated a parameter set", got)
	}

	// And the gate reads the epoch and the carriage together: an inband run
	// with no epoch is what it always was.
	plain := []api.MediaUnit{unit(1000), unit(1600), unit(1900)}
	if got := classify(plain, inbandPolicy, lockedRate{}); got != VerdictConcealed {
		t.Errorf("an inband run with no epoch = %s, want concealed", got)
	}
}

// TestEveryVerdictRendersItsOwnWord is the vocabulary MON-12 asks for, as a
// closed set: a verdict added without a String arm renders as "unknown" and
// reaches a golden as one, which is the shape of a silent label.
func TestEveryVerdictRendersItsOwnWord(t *testing.T) {
	t.Parallel()
	seen := map[string]Verdict{}
	for _, verdict := range []Verdict{
		VerdictUndecided, VerdictConcealed, VerdictReanchored,
		VerdictReconfigured, VerdictRerated, VerdictAbsorbed,
	} {
		word := verdict.String()
		if word == "unknown" {
			t.Errorf("verdict %d renders as %q; add its arm to String", verdict, word)
		}
		if other, taken := seen[word]; taken {
			t.Errorf("verdicts %d and %d both render as %q", other, verdict, word)
		}
		seen[word] = verdict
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
