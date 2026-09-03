package packager

import (
	"fmt"
	"slices"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// GEN-8 is one rule and three answers to it, and this file is both.
//
// The rule: a segment's media must cover the segment. Everything the classifier
// calls "conceal in-segment" (ADR-0008) reaches this package as the same fact —
// a missing reference frame, a partial GOP and a PTS gap all arrive as a decode
// timeline that stops, or steps, inside a position — and every one of them makes
// the frames that follow it reference a picture that is not there. So the media
// stops where the damage is, which is ADR-0008's "never run to the grid boundary
// with a concealed tail", and what covers the rest of the position is the
// operator's choice: nothing (short), the picture already on screen (pad), or
// the generator's slate (splice).
//
// **The decision is taken at segment completion and nowhere else.** That is
// AD-7 as a line of code rather than as a principle: this file never asks
// internal/channel's loss detector anything, is never asked anything by it, and
// runs on a channel whose input is live. The two features look alike from far
// away and share no state at all — GEN-7 decides that a *track* has stopped,
// over seconds, on a clock; GEN-8 decides that a *segment* fell short, at the
// instant it closes, on the arithmetic below.
//
// Deterministic in the HA-4 sense, which is the reason the decision is not taken
// on arrival. Two nodes fed the same units see the same shortfall at the same
// position, because the shortfall is a comparison between two numbers both of
// which are functions of the grid and the stream — never of when a poll ran, and
// never of how much of the segment happened to have been written already.
//
// What this file does *not* do is invent a frame. pad and splice both come from
// the Concealer seam, whose one implementation is internal/channel's — the same
// api.SlateGenerator the switchover uses, reached through the same Configuration
// and the same track target. A slate path inside this package would be the second
// filler path AD-1 exists to prevent, and it would have to be conformance-tested
// twice.

// Policy is what the packager does with a segment whose media stopped before the
// segment did. It is internal/config's filler.gopPolicy, in the vocabulary of the
// package that acts on it.
type Policy string

// The three GEN-8 answers. The zero value is PolicyShort because that is the
// schema's default and for its reason: it is the only one of the three that
// publishes nothing the encoder did not send.
const (
	// PolicyShort publishes what decodes and lets the position be under its
	// nominal duration.
	PolicyShort Policy = "short"

	// PolicyPad holds the last decodable picture on screen to the boundary.
	PolicyPad Policy = "pad"

	// PolicySplice fills the remainder from the slate generator.
	PolicySplice Policy = "splice"
)

// validPolicy reports whether p is one of the three, treating the zero value as
// the default. A policy this package does not know is a configuration that would
// silently behave as `short`, which is the failure mode the loader's own
// enumeration exists to prevent — so it is refused here too rather than trusted
// to have been refused there.
func validPolicy(p Policy) bool {
	switch p {
	case "", PolicyShort, PolicyPad, PolicySplice:
		return true
	}
	return false
}

// Concealment is one shortfall: which position fell short, by how much, and what
// the last thing that decoded was.
//
// The span is in the track's own timescale and is stated as grid times rather
// than as a count of frames, because what has to be covered is an interval of
// the presentation timeline and the covering frames' cadence is the generator's
// to know (TIME-2 keeps audio on 48000 while the grid counts in 240000).
type Concealment struct {
	// Track and Segment name the position.
	Track   api.TrackID
	Segment int64

	// Timescale is the track's own, which From and To are counted in.
	Timescale int64

	// From is the first instant of the position nothing covers, and To is the
	// position's end: the span to fill is [From, To).
	From, To int64

	// Last is the payload of the final sample the position did receive — the
	// picture pad continues. It is nil only when the shortfall covers the whole
	// position, which is a position with nothing to continue.
	Last []byte

	// Step is that sample's duration: the cadence the covering frames continue
	// at. It is measured from the stream rather than derived from the grid, for
	// the reason the chunk target is (see fragmenter.framesPer) — a track's
	// frame duration is its own, and 1024-sample AAC has no frame rate the grid
	// could state.
	Step int64

	// Policy is what the operator asked for. It travels with the request so
	// that one seam serves all three answers: the implementation dispatches on
	// it, and this package never holds two of them.
	Policy Policy
}

// Concealer supplies the frames that cover a shortfall.
//
// It is declared here, as a consumer's interface, for the reason Reporter above
// it is: the packager needs one method, so it asks for one, and the dependency
// runs the other way — internal/channel implements this over the
// api.SlateGenerator it already holds, and this package learns nothing about
// slate, hi264 or a filler span.
//
// It returns units rather than being handed them, and that is what keeps the
// call safe from where it is made: concealment happens inside closeSegment, so
// an implementation that pushed units back into this packager would re-enter a
// fragmenter mid-close. A pure function of the request cannot.
//
// Returning no units is a legal answer and means "publish it short" — a codec
// with no backend, a Configuration whose parameter sets are not stated yet, a
// generator that refuses. The alternative would be a segment abandoned because
// the *concealment* failed, which trades a short segment for no segment at all.
type Concealer interface {
	Conceal(request Concealment) ([]api.MediaUnit, error)
}

// ConcealRecorder is where a concealed position lands on the timeline, and it is
// the whole of GEN-8's "visible rather than silent" clause.
//
// It is a second narrow consumer's interface beside MissingRecorder rather than
// a method on either of them, for MissingRecorder's own reason: this package
// asks for the one method it needs, the dependency runs the other way, and
// nothing here learns what a timeline is. The concrete *output.Writer satisfies
// both structurally.
type ConcealRecorder interface {
	RecordConcealed(event api.SegmentConcealed) error
}

// lostFrames reports whether a decode-time step is a hole rather than jitter.
//
// One whole frame is the boundary, and it is the boundary ADR-0008 draws:
// "small timestamp-step fluctuations" are constant frame rate with drift
// absorbed (TIME-5), and a step that has room for a frame that never arrived is
// a frame that never arrived. The comparison is against the last measured
// duration rather than against a nominal rate, so a track whose frame duration
// this fragmenter has not measured yet — the first step of a segment run — is
// never judged: there is nothing to be twice as long as.
func (f *fragmenter) lostFrames(step int64) bool {
	return f.lastDuration > 0 && step >= 2*f.lastDuration
}

// truncate ends the open segment's media at the last sample that decodes.
//
// Everything the ingest still has for this position is dropped from here, which
// is the part that makes "no corrupt segment is ever published" true rather than
// hoped for: the frames after a hole reference a picture the hole took away, and
// publishing them is publishing pictures that do not decode. Dropping them costs
// the rest of one position and is bounded by that — the next position opens on
// its own first unit, with its own number, through the ordinary path.
//
// The held sample keeps its *nominal* duration rather than the measured step.
// Measuring it would stretch one frame across the hole, which is the concealed
// tail ADR-0008 forbids and which no policy asked for.
func (f *fragmenter) truncate(seg int64) error {
	f.damagedSeg = seg
	open := f.openSeg
	if err := f.emitHeld(0, noNextUnit); err != nil {
		if !archiveRefused(err) {
			return err
		}
		f.abandon(open, err)
	}
	return nil
}

// conceal applies the policy to the open segment, immediately before it is
// completed. It is the whole of the decision point.
//
// The shortfall is measured in presentation time and not in decode time, because
// a segment is a presentation interval: a reordered stream's tfdt is below its
// own first presentation instant by the leading composition offset, so a decode
// reading would call every healthy B-frame segment short by the reorder depth.
// segEnd is the running maximum the same arithmetic already keeps per chunk.
func (f *fragmenter) conceal() error {
	if f.segSamples == 0 {
		// Nothing decodable ever reached this position, so there is nothing to
		// continue and nothing to be short of. It is completed empty rather than
		// filled — an invented position is not a position — and the backstop
		// records it as a missing span the way it records any other.
		return nil
	}

	trackGrid, err := f.grid.Track(f.spec.Timescale)
	if err != nil {
		// The grid cannot express this track's timescale, which push already
		// failed loudly on. There is no boundary to measure against.
		return nil
	}
	end := trackGrid.PresentationStart(f.openSeg) + trackGrid.SegmentDuration
	if f.segEnd >= end {
		return nil
	}

	// Short is the default and the fallback both. A channel with no concealer
	// configured publishes what decodes, which is the answer that invents
	// nothing — so it is the policy this position was *answered* with, whatever
	// the operator configured, and it is that answer the row below states.
	policy := f.packager.policy
	if policy == "" || f.packager.conceal == nil {
		policy = PolicyShort
	}
	if err := f.recordConcealed(policy, end-f.segEnd); err != nil {
		return err
	}
	if policy == PolicyShort {
		return nil
	}

	units, err := f.packager.conceal.Conceal(Concealment{
		Track:     f.spec.ID,
		Segment:   f.openSeg,
		Timescale: f.spec.Timescale,
		From:      f.segEnd,
		To:        end,
		Last:      f.lastPayload,
		Step:      f.lastDuration,
		Policy:    policy,
	})
	if err != nil {
		return fmt.Errorf("packager: concealing segment %d of %s: %w", f.openSeg, f.spec.ID, err)
	}

	// The run is laid from the shortfall rather than from the units' own
	// timestamps. A sample's decode time in a fragment is implicit — tfdt plus
	// the durations before it — so what a concealing unit says about where it
	// sits cannot be honoured anyway, and taking the *steps* between them
	// instead makes the run abut the real media exactly however the generator
	// chose to number its own segment.
	at := f.segEnd
	for i, unit := range units {
		if at >= end {
			break
		}
		step := f.lastDuration
		if i+1 < len(units) && units[i+1].DTS > unit.DTS {
			step = units[i+1].DTS - unit.DTS
		}
		if step <= 0 {
			step = 1
		}
		sample := mp4.FullSample{
			Sample: mp4.Sample{
				Flags: sampleFlags(unit),
				Size:  uint32(len(unit.Payload)),
				Dur:   uint32(step),
			},
			Data: slices.Clone(unit.Payload),
		}
		if err := f.addSample(sample, noNextUnit); err != nil {
			return err
		}
		at += step
	}
	return nil
}

// recordConcealed puts one concealed position on the timeline: the row that
// makes GEN-8's choice visible instead of leaving it to a counter.
//
// It is appended before the concealing frames are asked for rather than after
// they land, because what the row states is the shortfall the arithmetic
// measured and the answer that was applied to it — both of which are settled
// here. A generator that then hands back fewer frames than the span needed has
// published short, which is what the seam's own contract says returning nothing
// means, and the row already says the media stopped this far short.
//
// The shortfall crosses into wall-clock time here and not on the wire, because
// this is the one place that holds both the tick count and the timescale it is
// counted in.
func (f *fragmenter) recordConcealed(policy Policy, shortfall int64) error {
	if f.packager.concealed == nil || f.spec.Timescale <= 0 {
		return nil
	}
	return f.packager.concealed.RecordConcealed(api.SegmentConcealed{
		ConfigID:  f.configID,
		Track:     f.spec.ID,
		Position:  f.openSeg,
		Policy:    api.ConcealPolicy(policy),
		Shortfall: time.Duration(shortfall) * time.Second / time.Duration(f.spec.Timescale),
		Concealed: f.packager.clk.Now(),
	})
}
