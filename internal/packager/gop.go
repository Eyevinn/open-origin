package packager

import (
	"fmt"
	"slices"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/internal/timing"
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

// The three GEN-8 answers. The zero value is PolicyShort because it is the only
// one of the three that publishes nothing the encoder did not send — the answer
// a caller that has said nothing wants. The schema's default is pad (#89): a
// declared channel arrives here with its policy stated.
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

	// Latest is the payload of the sample the position presents last. It is
	// Last unless the stream reorders: a tail cut after I, P4, B2 decodes B2
	// last and shows P4 last. Pad continues Last's frame numbering and Latest's
	// picture order count, so every pad frame orders after the whole tail
	// (#340).
	Latest []byte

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
// a frame that never arrived. The comparison is against the cadence measured
// from the stream rather than against a nominal rate, so a track whose frame
// duration this fragmenter has not measured yet — the first step of a segment
// run — is never judged: there is nothing to be twice as long as.
//
// What it is emphatically not compared against is the *previous step*. That
// reading made a lone short step redefine the frame, and every nominal step
// after it a hole — see frameDuration, which is locked for exactly this.
//
// It answers for both places a hole can be seen from, and the difference is only
// where the step lands: inside the open position, where the media is truncated
// and the units that follow it dropped, and across the boundary into a later
// one, where there is nothing left to drop and what the answer buys is the held
// sample keeping its nominal duration rather than the whole step (#86).
func (f *fragmenter) lostFrames(step int64) bool {
	return f.frameDuration > 0 && step >= 2*f.frameDuration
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
// tail ADR-0008 forbids and which no policy asked for. A tail cut mid-reorder
// adds the decode time its own pictures already present over (#327, emitHeld),
// which puts nothing new on screen.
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

// loseHead answers for a position whose head was lost: a unit that would open a
// segment and is not a sync sample (#70).
//
// Every video position starts on a sync sample — the anchor is an IDR, the
// sink's checkSegmentStart judges the boundary units, and the demux derives
// RandomAccess from the bitstream (an IDR for AVC, an IRAP for HEVC) — so a
// non-sync unit that would open one means the position's head, its IDR
// included, fell to datagram loss, and every unit from here to the next sync
// sample references a picture that is not there. The sink lets a join or a
// resumption through mid-GOP on purpose (ADR-0012: degraded rather than fatal),
// and this is where degraded is decided. Audio never arrives here: every audio
// unit is a sync sample, so the rule is video-only in effect with no kind check.
//
// Measured before this existed (#70, a 500 ms flap): the position opened on its
// first surviving P-frame at .48, eleven undecodable frames were published ahead
// of the slate's IDR, every boundary carried a 0.52 s hole, the shortfall was
// recorded as 1.08 s over a position with nothing decodable in it, and hls.js
// and dash.js both stalled.
//
// The whole position is dropped, a later sync sample included. Opening late on
// one is the shape #70 measured as the stall — a hole at the boundary no HLS
// tag can state and hls.js's maxBufferHole will not cross — and a decision taken
// at the first unit is the same on every node (HA-4). What covers the position
// is then the policy's, from the position's start:
//
//   - splice: the whole position from the generator. The segment is opened here
//     with its tfdt at d·N and nothing covered, so conceal measures a shortfall
//     of the whole position and lays the run from its start — one segment and one
//     row, whose shortfall is d.
//   - short, and pad, which has no picture *from this position* to hold: nothing
//     decodable, so nothing is opened. The position is judged missing by whichever
//     comes first — the next completion's jump-over rule or the deadline backstop
//     (closeSegment, completeOverdue) — which is EXT-X-GAP and a 404 (PKG-5)
//     rather than a corrupt segment: GEN-8's own rule for a position with nothing
//     decodable.
func (f *fragmenter) loseHead(gu timing.GridUnit) error {
	f.damagedSeg = gu.Segment
	if f.packager.policy != PolicySplice || f.packager.conceal == nil {
		return nil
	}

	trackGrid, err := gu.Grid.Track(f.spec.Timescale)
	if err != nil {
		return fmt.Errorf("packager: placing segment %d of %s: %w", gu.Segment, f.spec.ID, err)
	}
	start := trackGrid.PresentationStart(gu.Segment)
	if err := f.openSegment(gu, start); err != nil {
		if !archiveRefused(err) {
			return err
		}
		f.abandon(gu.Segment, err)
		return nil
	}
	// openSegment clears the damage; this position is damaged from its start,
	// and its covered-through instant is that start.
	f.segEnd, f.segStart, f.damagedSeg = start, start, gu.Segment
	return nil
}

// conceal applies the policy to the open segment, immediately before it is
// completed. It is the whole of the decision point.
//
// The shortfall is measured in presentation time and not in decode time, because
// a segment is a presentation interval: in a reordered stream the last sample to
// decode is not the last one shown, so a decode reading would misjudge where a
// truncated B-frame segment's media actually stops.
// segEnd is the running maximum the same arithmetic already keeps per chunk.
func (f *fragmenter) conceal() error {
	if f.segSamples == 0 && f.damagedSeg != f.openSeg {
		// Nothing decodable ever reached this position, so there is nothing to
		// continue and nothing to be short of. It is released unpublished rather
		// than filled — an invented position is not a position — and the backstop
		// records it as a missing span the way it records any other (see
		// closeSegment). A position loseHead opened is the exception: it holds
		// nothing *because* its head was lost, its segEnd is its own start, and
		// the shortfall below is the whole of it.
		return nil
	}

	trackGrid, err := f.grid.Track(f.spec.Timescale)
	if err != nil {
		// The grid cannot express this track's timescale, which push already
		// failed loudly on. There is no boundary to measure against.
		return nil
	}
	start := trackGrid.PresentationStart(f.openSeg)
	end := start + trackGrid.SegmentDuration

	// Two shortfalls, one row. The tail is where the media stopped before the
	// boundary, and it is what the policy covers. The head is where the media
	// began after the boundary — a position whose opening frames were lost
	// opens late, which every audio unit can do since every one is a sync
	// sample — and no policy covers it, but the row states it: #70 read a row
	// saying 0.72 s was missing over a segment holding 0.47 s, because only the
	// tail had been counted. The head is judged the way lostFrames judges a
	// step, against the measured frame duration, so audio's ordinary first
	// frame a few ticks past d·N is not a head.
	tail := max(end-f.segEnd, 0)
	head := int64(0)
	if f.segSamples > 0 && f.frameDuration > 0 && f.segStart-start >= f.frameDuration {
		head = f.segStart - start
	}
	if head == 0 && tail == 0 {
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
	f.stageConcealed(policy, head+tail)
	if policy == PolicyShort || tail == 0 {
		return nil
	}

	units, err := f.packager.conceal.Conceal(Concealment{
		Track:     f.spec.ID,
		Segment:   f.openSeg,
		Timescale: f.spec.Timescale,
		From:      f.segEnd,
		To:        end,
		Last:      f.lastPayload,
		Latest:    f.latestPayload,
		Step:      f.frameDuration,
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
		step := f.frameDuration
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

// padOne adds one frame of continuation to the open position: TIME-5's
// slow-clock drift correction, applied in content rather than by bending the
// grid (TIME-1 forbids the grid moving, and ADR-0008's answer to a clock that
// is merely slow is "drift is absorbed (drop/pad)" and no boundary).
//
// It is gop.go's policy and not a second writer path. The frame comes from the
// same Concealer that covers a GEN-8 shortfall, continuing f.lastPayload at the
// cadence measured from the stream, and it enters through addSample like every
// other sample — so the two running maxima the boundary rules read, chunkEnd
// and segEnd, move by exactly one frame duration and nothing else in this file
// learns that a pad happened.
//
// PolicyPad whatever the channel's GOP policy is, and that is deliberate rather
// than an oversight: the GOP policy answers "what completes a position whose
// media stopped short of its boundary", and this is not that question. A drift
// pad holds the last picture for one frame so the position reaches its boundary
// with the media its encoder's clock owes it, on a channel that asked for
// `short` as readily as on one that asked for `pad`.
//
// A no-op where there is nothing to continue — no concealer configured, no
// sample in the open position yet, no measured cadence, or a generator that
// declines — which is conceal's own fallback rather than a new rule. The
// correction is then simply not applied; the counter the stage moved says one
// was owed, which is the same relationship fluxpackr_segments_filled_total has
// with a generator that refuses.
func (f *fragmenter) padOne() error {
	if f.packager.conceal == nil || f.lastPayload == nil || f.frameDuration <= 0 {
		return nil
	}

	units, err := f.packager.conceal.Conceal(Concealment{
		Track:     f.spec.ID,
		Segment:   f.openSeg,
		Timescale: f.spec.Timescale,
		From:      f.segEnd,
		To:        f.segEnd + f.frameDuration,
		Last:      f.lastPayload,
		Latest:    f.latestPayload,
		Step:      f.frameDuration,
		Policy:    PolicyPad,
	})
	if err != nil {
		return fmt.Errorf("packager: padding position %d of %s for clock drift: %w",
			f.openSeg, f.spec.ID, err)
	}
	if len(units) == 0 {
		return nil
	}

	return f.addSample(mp4.FullSample{
		Sample: mp4.Sample{
			Flags: sampleFlags(units[0]),
			Size:  uint32(len(units[0].Payload)),
			Dur:   uint32(f.frameDuration),
		},
		Data: slices.Clone(units[0].Payload),
	}, noNextUnit)
}

// stageConcealed settles the row for the open position: the shortfall the
// arithmetic measured and the answer that was applied to it, both of which are
// decided here and not when the frames land. A generator that then hands back
// fewer frames than the span needed has published short, which is what the
// seam's own contract says returning nothing means, and the row already says
// the media stopped this far short.
//
// Settled here, appended by recordConcealed once the archive has accepted the
// completion. The two are apart because the row now renders — internal/hls
// reads it for EXTINF (#70) — and a row for a completion the archive refuses
// would state a duration for bytes the origin never serves: a real flicker
// completing short behind a position the fill had already published was
// exactly that, and the playlist advertised 0.6 s over two seconds of slate.
//
// The shortfall crosses into wall-clock time here and not on the wire, because
// this is the one place that holds both the tick count and the timescale it is
// counted in.
func (f *fragmenter) stageConcealed(policy Policy, shortfall int64) {
	if f.packager.concealed == nil || f.spec.Timescale <= 0 {
		return
	}
	if f.spec.DerivedFrom != "" {
		// A derived track states no row of its own, for the reason its playlist
		// reads its parent's (internal/hls's mediaRuns): the EXTINF an
		// I-frames-only playlist carries is the span to the next I-frame, which
		// is the *parent's* position duration, so a row here would be one nobody
		// reads standing beside the one everybody does. Unreachable in practice
		// — one sample lasting the whole position is short of neither end — and
		// stated rather than relied on, because "unreachable" is a claim about
		// arithmetic that a later change to that arithmetic would quietly break.
		return
	}
	f.concealed = &api.SegmentConcealed{
		ConfigID:  f.configID,
		Track:     f.spec.ID,
		Position:  f.openSeg,
		Policy:    api.ConcealPolicy(policy),
		Shortfall: time.Duration(shortfall) * time.Second / time.Duration(f.spec.Timescale),
	}
}

// recordConcealed appends the staged row, if any, for a completion the archive
// accepted. abandon drops the row with the segment.
func (f *fragmenter) recordConcealed() error {
	row := f.concealed
	f.concealed = nil
	if row == nil {
		return nil
	}
	row.Concealed = f.packager.clk.Now()
	return f.packager.concealed.RecordConcealed(*row)
}
