package timing

import "github.com/Eyevinn/open-origin/pkg/api"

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
// Verdict is Reconfigured the moment any held unit carries a paramset epoch,
// under out-of-band carriage: the sets are in the init, so any change to them
// is a change to the init, and that check runs before debounce even applies.
// Under inband carriage it does not, and the shortcut is gated on
// policy.InbandParamSets rather than removed — the sets are not in the init
// there, so an epoch is no longer definitive on its own and the run is judged
// on its timing like any other (PKG-1, ADR-0004, m3-contribution AD-8).
//
// Otherwise the run needs policy.Debounce units before it is judged at all:
// fewer than that and a lone anomaly cannot yet be told apart from the start
// of a real shift, and the honest answer is Undecided rather than a guess
// acted on early.
//
// Once there is enough evidence, the question is whether the held units'
// steps corroborate each other: a stream that genuinely kept going from a new
// baseline steps forward by one consistent amount, frame after frame, which is
// the one thing a corrupt timestamp essentially never reproduces on its own —
// a bitflip does not know what value to repeat. A run whose steps do not agree
// this way is Concealed: nothing about it is trusted, and — critically — it is
// not what a real discontinuity looks like, so no boundary is opened for it.
//
// Absorbed is that last answer with one thing added, and it is ADR-0008's
// fourth response. An inband run that carries an epoch and does not corroborate
// is not a distrusted run: its timing says no boundary, and the epoch it
// carries is a real fact the sink has still to act on by comparing
// init-defining fields. Concealed and Absorbed release identically — against
// the anchor in force, no boundary — and the difference is what is counted and
// what the log says, which is the difference between "nothing about this run is
// trusted" and "the stream restated its parameter sets and kept going".
func classify(held []api.MediaUnit, policy api.ClassificationPolicy, locked lockedRate) Verdict {
	if len(held) == 0 {
		return VerdictUndecided
	}
	epoch := carriesParamSets(held)
	if epoch && !policy.InbandParamSets {
		return VerdictReconfigured
	}

	debounce := policy.Debounce
	if debounce < 1 {
		debounce = 1
	}
	if len(held) < debounce {
		return VerdictUndecided
	}

	if !corroborated(held, locked.tolerance()) {
		if epoch {
			return VerdictAbsorbed
		}
		return VerdictConcealed
	}
	if _, settled := settledRate(held, locked); settled {
		return VerdictRerated
	}
	return VerdictReanchored
}

// lockedRate is the Configuration's own timing as classify needs it: the
// timescale inbound timestamps are counted in, and the frame rate the grid was
// built with.
//
// It is a third parameter and not a field on api.ClassificationPolicy, and it
// keeps classify the pure function its doc comment claims: the locked rate is
// *also* adopted with the Configuration — api.GridConfig carries FrameRate and
// rides on ConfigurationOpened — so a follower replaying the log has this as
// surely as it has the policy, and reaches the same verdict without recomputing
// a threshold of its own (HA-4).
//
// Its zero value is a caller with no Configuration open yet, and it restores
// this function's behaviour exactly as it was before the rate fit: a tolerance
// of zero is the exact-equality corroboration rule, and no locked rate means
// nothing for a settled one to differ from.
type lockedRate struct {
	// SourceTimescale is the clock held DTS values are counted in. Zero means
	// unknown, which is the zero value's whole meaning.
	sourceTimescale int64

	// rate is the grid's frame rate, exactly as api.GridConfig carries it.
	rate api.Rational
}

// tolerance is how far two steps of one run may sit apart and still be the same
// cadence: one timestamp quantum on this feed's clock, or zero when the clock
// is unknown.
func (l lockedRate) tolerance() int64 {
	if l.sourceTimescale <= 0 {
		return 0
	}
	return TicksIn(timestampQuantisation, l.sourceTimescale)
}

// settledRate reports whether a corroborated run has settled at a *different*
// rate from the one in force, and which one.
//
// It is the difference between ADR-0008's two continuing answers. A run that
// corroborates at the rate already locked is a stream that kept going from a
// new baseline: a re-anchor, same Configuration, the answer TIME-8 has always
// given. A run that corroborates at another rate is a frame-rate change, and
// the frame rate belongs to the Configuration (TIME-1, ADR-0004) — so it opens
// one rather than re-anchoring into a grid that no longer describes it.
//
// Two conditions, in this order, and the order is the safety.
//
// The run's mean step has to differ from the locked rate's exact step by more
// than one timestamp quantum. Without this a millisecond-quantised feed
// re-rates on every held run it ever produces, because its steps are never the
// locked rate's exact step and never will be.
//
// And the new rate has to be *nameable*: a member of the broadcast set, fitted
// by the same function observeRate fits with. A Configuration carries a rate
// and a grid derived from it, so a run whose cadence fits nothing has no
// Configuration to open — it re-anchors, which is today's answer and the safe
// one. This is also why a small rate change cannot be decided on a short run:
// separating 30 from 30000/1001 needs the steps maxRateSteps is derived from,
// and a Debounce of three does not have them.
func settledRate(held []api.MediaUnit, locked lockedRate) (api.Rational, bool) {
	if locked.sourceTimescale <= 0 || locked.rate.Num <= 0 || locked.rate.Den <= 0 || len(held) < 2 {
		return api.Rational{}, false
	}

	steps := int64(len(held) - 1)
	span := held[len(held)-1].DTS - held[0].DTS
	if span <= 0 {
		return api.Rational{}, false
	}
	minStep, maxStep := span, int64(0)
	for i := 1; i < len(held); i++ {
		step := held[i].DTS - held[i-1].DTS
		minStep, maxStep = min(minStep, step), max(maxStep, step)
	}

	// Still the locked rate? |span/steps - T·Den/Num| <= tolerance, cleared of
	// denominators: |span·Num - T·Den·steps| <= tolerance·steps·Num.
	off := span*locked.rate.Num - locked.sourceTimescale*locked.rate.Den*steps
	if off < 0 {
		off = -off
	}
	if off <= locked.tolerance()*steps*locked.rate.Num {
		return api.Rational{}, false
	}

	fitted, fits := fitBroadcastRate(locked.sourceTimescale, span, int(steps), minStep, maxStep)
	if !fits || fitted == locked.rate {
		return api.Rational{}, false
	}
	return fitted, true
}

// Verdict is classify's decision for one held run. ADR-0008's inband-absorbed
// response has joined the vocabulary with the avc3/hev1 carriage that produces
// it (VerdictAbsorbed); an out-of-band channel, which is the default, still
// cannot reach it.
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

	// VerdictRerated says the run corroborates a sustained shift *and* settled
	// at a different frame rate: a new Configuration, because the frame rate
	// belongs to the Configuration (TIME-1, ADR-0004) and the grid the open one
	// was built with no longer describes the stream. It is distinct from
	// VerdictReanchored, which is the same evidence at the same rate, and from
	// VerdictReconfigured, which is an epoch the encoder restated — a rate
	// change carries no epoch, which is why GridUnit needed a discriminator of
	// its own (see stage.go's Reconfigures).
	VerdictRerated

	// VerdictAbsorbed says the run carries a paramset epoch that is not by
	// itself a boundary: the channel's carriage is inband, so the sets are not
	// in the init and the run's own timing did not corroborate a shift. No
	// boundary opens and the run is released against the anchor in force,
	// exactly as Concealed is — what the epoch costs is then the sink's to
	// decide by comparing init-defining fields (ADR-0008's fourth response,
	// PKG-1, m3-contribution AD-8).
	//
	// It is deliberately *not* what an inband epoch inside a corroborated shift
	// produces. Such a run reaches Reanchored or Rerated on its timing, and the
	// sink still sees the epoch: absorbing a genuine timeline break because the
	// unit that carried it happened to restate a parameter set would be the one
	// way this response could lose a real discontinuity.
	VerdictAbsorbed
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
	case VerdictRerated:
		return "re-rate"
	case VerdictAbsorbed:
		return "absorb"
	default:
		return "unknown"
	}
}

// carriesParamSets reports whether any held unit opens a new parameter-set
// epoch.
//
// Under out-of-band carriage its answer is checked before debounce, because
// there the epoch is definitive the instant it is seen rather than after N
// frames agree about it: the sets are in the init and a change to them is a
// change to the init. Under inband carriage the same answer is read later and
// means less — it separates Absorbed from Concealed rather than deciding a
// boundary — which is why the gate is at the call site and this function still
// answers one question.
func carriesParamSets(held []api.MediaUnit) bool {
	for _, unit := range held {
		if unit.ParamSets != nil {
			return true
		}
	}
	return false
}

// corroborated reports whether every consecutive pair in the held run steps
// forward by the same positive amount, to within tolerance.
//
// The tolerance is one timestamp quantum of the feed's own clock and is zero
// for a clock this stage cannot name, which is the exact-equality rule this
// function had before the rate fit. It is not slack. Exact equality demanded
// that a stream state its own cadence exactly, and a millisecond-quantised feed
// structurally cannot: at any ×1001 rate its steps are 33 and 34 ms, so no held
// run on an Enhanced RTMP input ever corroborated, every real break on one
// classified as Concealed, and the grid did not move for an encoder restart. A
// consequence of quantisation the PRD's Story 5 does not mention, and the
// second place the fit tolerance has to reach.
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
func corroborated(held []api.MediaUnit, tolerance int64) bool {
	if len(held) < 2 {
		return false
	}
	step := held[1].DTS - held[0].DTS
	if step <= 0 {
		return false
	}
	for i := 2; i < len(held); i++ {
		if off := held[i].DTS - held[i-1].DTS - step; off < -tolerance || off > tolerance {
			return false
		}
	}
	return true
}
