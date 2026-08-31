package timing

import "github.com/Eyevinn/fluxpackr/pkg/api"

// classify is ADR-0008's whole decision table, as a pure function: the same
// held run and the same adopted policy always yield the same verdict, which is
// what lets a follower replaying the log reach the identical conclusion
// without recomputing a threshold of its own (HA-4) — the reason
// ClassificationPolicy rides on ConfigurationOpened rather than living in each
// node's local configuration.
//
// It is deliberately not the whole of ADR-0008's evidence buffer. What decides
// whether a unit is anomalous enough to open a held run at all is
// policy.DriftTolerance measured against the *old* anchor's prediction — a
// fact the stage that placed the unit has and this function does not, by
// signature. classify answers the second question only: given a run already
// judged worth holding, does it hang together as one real, continuing shift,
// or does it not. That is decidable from the held units and policy.Debounce
// alone, which is why the signature carries nothing else.
//
// Verdict is Reconfigured the moment any held unit carries a paramset epoch —
// M1 never absorbs an inband change, so that check runs before debounce even
// applies. Otherwise the run needs policy.Debounce units before it is judged
// at all: fewer than that and a lone anomaly cannot yet be told apart from the
// start of a real shift, and the honest answer is Undecided rather than a
// guess acted on early.
//
// Once there is enough evidence, the question is whether the held units'
// steps corroborate each other: a stream that genuinely kept going from a new
// baseline steps forward by one consistent amount, frame after frame, which is
// the one thing a corrupt timestamp essentially never reproduces on its own —
// a bitflip does not know what value to repeat. A run whose steps do not agree
// this way is Concealed: nothing about it is trusted, and — critically — it is
// not what a real discontinuity looks like, so no boundary is opened for it.
func classify(held []api.MediaUnit, policy api.ClassificationPolicy) Verdict {
	if len(held) == 0 {
		return VerdictUndecided
	}
	if carriesParamSets(held) {
		return VerdictReconfigured
	}

	debounce := policy.Debounce
	if debounce < 1 {
		debounce = 1
	}
	if len(held) < debounce {
		return VerdictUndecided
	}

	if corroborated(held) {
		return VerdictReanchored
	}
	return VerdictConcealed
}

// Verdict is classify's decision for one held run. ADR-0008's inband-absorbed
// response joins the vocabulary with the avc3/hev1 carriage that can produce
// it; M1's sample entries carry parameter sets out of band.
type Verdict int

const (
	// VerdictUndecided says the held run is not yet long enough to judge.
	VerdictUndecided Verdict = iota

	// VerdictConcealed says the run does not corroborate a real shift: the
	// grid does not move and no boundary is opened for it (ADR-0008).
	VerdictConcealed

	// VerdictReanchored says the run corroborates a sustained shift: a new
	// Interval opens under the same Configuration, anchored from the run's
	// first unit (TIME-8).
	VerdictReanchored

	// VerdictReconfigured says the run carries a paramset epoch: a new
	// Configuration, decided the moment it is seen rather than debounced.
	VerdictReconfigured
)

// String renders the verdict the way a golden fixture reads it.
func (v Verdict) String() string {
	switch v {
	case VerdictUndecided:
		return "undecided"
	case VerdictConcealed:
		return "concealed"
	case VerdictReanchored:
		return "re-anchor"
	case VerdictReconfigured:
		return "reconfigure"
	default:
		return "unknown"
	}
}

// carriesParamSets reports whether any held unit opens a new parameter-set
// epoch. It is checked before debounce for the same reason a paramset change
// is never absorbed inband in M1: the epoch is definitive the instant it is
// seen, not after N frames agree about it.
func carriesParamSets(held []api.MediaUnit) bool {
	for _, unit := range held {
		if unit.ParamSets != nil {
			return true
		}
	}
	return false
}

// corroborated reports whether every consecutive pair in the held run steps
// forward by the same positive amount.
//
// A single held unit corroborates nothing — there is no second step to agree
// with it — which is what keeps a lone anomaly from ever reaching Reanchored
// on its own: it can only be judged once policy.Debounce has grown the run
// past one unit, and by then a corrupt timestamp that did not repeat itself
// has already broken the agreement this function is looking for.
//
// The step is measured on *decode* timestamps, and that is not
// interchangeable with presentation timestamps here. PTS is presentation
// order while units arrive in decode order, so on any stream with B-frames
// the PTS steps swing above and below the frame duration and no two
// consecutive ones need agree — a run of perfectly healthy AVC then reads as
// uncorroborated, and a real encoder restart is concealed instead of
// re-anchored. DTS is the clock that is monotonic and evenly spaced by
// construction: one frame duration per frame, whatever the reordering.
//
// This was found by running it. Every fixture in this tree, including the
// committed capture, carries PTS == DTS — the capture's encoder emits no
// B-frames — so no test could distinguish the two, and the live channel
// refused seven segments and never re-anchored. internal/demux guarantees the
// field is populated: pes sets DTS to PTS when the header carries no DTS, and
// the ADTS framer does the same, so this is never reading a zero.
func corroborated(held []api.MediaUnit) bool {
	if len(held) < 2 {
		return false
	}
	step := held[1].DTS - held[0].DTS
	if step <= 0 {
		return false
	}
	for i := 2; i < len(held); i++ {
		if held[i].DTS-held[i-1].DTS != step {
			return false
		}
	}
	return true
}
