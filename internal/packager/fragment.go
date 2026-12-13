package packager

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	mathbits "math/bits"
	"slices"
	"time"

	"github.com/Eyevinn/mp4ff/bits"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// One fragmenter per track, and nothing synchronizing them. TIME-4 puts audio
// segment N at the first audio frame at or after the video segment start, with
// documented per-segment duration variance, so a shared closer would either hold
// video to audio's cadence or cut audio to video's. Per-track independence is also
// what makes degraded operation fall out for free: a dead rendition simply stops
// producing while its healthy neighbours keep completing.
//
// A segment closes on the next segment's first unit. That is the only closer in
// Phase 1 — the deadline backstop that completes a stalled track's segment and
// records the missing span arrives with the discontinuity work, and until then a
// track that stops receiving units leaves its last segment open rather than
// completing it short from a timer nobody armed.
//
// Two numbers are fixed here because getting them wrong is invisible until a
// conformance run. Chunk boundaries are a frame count derived from an exact ratio
// and never from wall time, so two nodes cut the same chunks (HA-4) — qualified by
// one rule, cutsCleanlyBefore, that a reordered stream needs and a non-reordered
// one never notices: the count says where a chunk *may* end and the rule says the
// chunk may not end in the middle of a reorder group, because a fragment is a
// presentation interval and two fragments of one segment may not overlap in it.
// And a segment's tfdt is the decode time of the sample that opens it, which for a
// GOP-aligned video track is the grid presentation start d·N by construction
// (TIME-3) and for audio is the first frame at or after it (TIME-4) — see
// openSegment for why taking the real value rather than declaring d·N is what
// keeps tfdt(N+1) equal to tfdt(N) plus the durations between them.
//
// Both of those were wrong in a way no golden in this tree could see for four
// phases, because every fixture here carried PTS == DTS. The `-bf 0` on the
// committed capture bought a fixture that tested one thing at a time and cost the
// conformance lane its only reordering; internal/channel/testdata/capture-bframes.ts
// is the answer, and TestAReorderedSegmentsFragmentsDoNotOverlapInPresentation is
// what it is for.

// Reporter is the slice of monitoring the packager needs: that a segment reached
// the store, and when.
//
// It is declared here rather than imported from internal/monitor because the
// consumer's half of the interface is what keeps the dependency honest: the
// packager needs three methods, so it asks for three, and internal/channel
// asserts the two interfaces agree where they are wired together.
type Reporter interface {
	// SegmentProduced reports that a track's segment is complete in the store.
	SegmentProduced(track api.TrackID, seg int64, at time.Time)

	// SegmentRefused reports a segment the archive would not take because the
	// unit that opened it contradicts what the key already holds. It is the
	// counter that keeps dropping honest: without it a corrupt input degrades
	// silently, which is worse than the restart this replaced.
	SegmentRefused(track api.TrackID, seg int64, cause error)

	// SegmentMissed reports that the deadline backstop completed a segment
	// short because nothing closed it the ordinary way.
	SegmentMissed(track api.TrackID, seg int64)

	// DroppedOn reports n units of a track this stage discarded, always on
	// StageEdge (#768).
	DroppedOn(edge string, track api.TrackID, n int)

	// OutputIdentityViolated reports a position that broke one of the output's
	// identities with no row recording why (identity.go, #1259).
	OutputIdentityViolated(track api.TrackID, identity string)
}

// StageEdge is the open_origin_dropped_units_total edge the packager counts the
// units it discards on (#658): the rest of a position GEN-8 cut short at a hole
// or at a re-anchored IDR, and the units of a position whose head was lost.
// Each is a decision taken with a timeline row or a policy beside it, and the
// counter is what says how much media the decision cost. Audio overlapping a
// sample already held (#264) is counted too (#765): only at a failover was that
// span presented once already; at a quick encoder restart the dropped frames are
// the restarted encoder's own first 0.2–0.7 s of audio, never presented.
// internal/monitor names it in its edge vocabulary from here, so the string is
// spelled once.
const StageEdge = "packager"

// MissingRecorder is where a span the deadline backstop caught lands on the
// timeline.
//
// It is not part of api.OutputWriter: the frozen writer interface decides
// protocol shape, and a missing span is a channel-level fact rather than one —
// exactly the split api.OutputWriter's own doc comment draws, and the same
// reason internal/output.Writer.PublishState exists beside it rather than on
// it. The concrete *output.Writer satisfies this structurally, the same way it
// satisfies packager.Reporter's neighbours elsewhere in this tree.
type MissingRecorder interface {
	RecordMissing(event api.SegmentsMissing) error
}

// ResolvedRecorder is where the backstop's ruling is published: the newest
// position of a track it ruled missing, as the resolved-through checkpoint
// (api.Timeline.PublishResolved, #1343; positions produced are the
// watermark's). It is asked of the MissingRecorder
// structurally, for MissingRecorder's own reason, and *output.Writer publishes
// it on an hls-program-date-time channel alone.
type ResolvedRecorder interface {
	RecordResolved(track api.TrackID, through int64)
}

// Options are the packager's dependencies.
type Options struct {
	// Writer is where segments land. The packager talks only to the writer: the
	// writer decides protocol shape and internal/store decides keys and tiers.
	Writer api.OutputWriter

	// Tracks is the Configuration's track set. The packager holds one fragmenter
	// per entry and nothing that spans them.
	Tracks []TrackSpec

	// Handover is, per track, the first grid position this run owes a ruling
	// on: the Configuration's handover (internal/channel's generation.handover),
	// or the position above the newest one a resumed namespace already holds for
	// the track. Both renderers list every track from the handover, so a track
	// whose first unit opens a later position owes a ruling on the ones it never
	// reached: that track's expected starts here, and the jump-over rule records
	// them missing (#859). A track with no entry, which is every track of a
	// box-level test or of internal/output's one-position regeneration, leaves
	// expected unset until its first completion.
	Handover map[api.TrackID]int64

	// Clock stamps the instant a segment completed, for the freshness SLI, and
	// is what CheckDeadlines compares an open segment's deadline against.
	Clock timing.Clock

	// Report receives the segment-production SLI. Nil means nothing is reported,
	// which is what a box-level golden test wants.
	Report Reporter

	// Missing records a span the deadline backstop completed short. Nil means
	// the backstop still fires and still completes what exists — CheckDeadlines
	// is the caller's to invoke at all — but nothing is appended to the
	// timeline, which is what a box-level test with no writer in the loop wants.
	Missing MissingRecorder

	// Concealed records a position completed short of its boundary (GEN-8).
	// Nil means the concealment still happens, and the units it discarded are
	// still counted through Report on StageEdge; only the timeline row is left
	// unwritten, which is what a box-level test with no writer in the loop
	// wants.
	Concealed ConcealRecorder

	// GOPPolicy is what a segment whose media stopped short of its boundary is
	// completed with (GEN-8). The zero value is PolicyShort, the answer a caller
	// that has said nothing wants; the schema's default is pad (#89), and a
	// declared channel states it.
	GOPPolicy Policy

	// Conceal supplies the frames PolicyPad and PolicySplice cover a shortfall
	// with. Nil makes every policy behave as PolicyShort: there is nowhere to
	// get a frame from, and a segment held back over that would be a position
	// lost to a *concealment* failure.
	Conceal Concealer

	// Logger is where the one thing this package has to say goes: a unit
	// arriving for a position at or below the one already open, which push
	// refuses rather than acting on (#121). It is not a Reporter method,
	// deliberately -- a counted surface would mean widening that interface, a
	// metric and a runbook row for a path that is unreachable except through a
	// defect upstream of here. If a silent drop ever needs alerting, the metric
	// can follow the log.
	//
	// Nil discards, which is what every box-level test wants. Nil and not
	// slog.Default(): nothing under internal/ calls slog.Default -- the node has
	// one logger and hands it down.
	Logger *slog.Logger

	// InheritedTimeline says the channel's anchor is the encoder's own tfdt
	// (`anchorSource: "cmaf-ingest-tfdt"`, timing.InheritTimeline), so a
	// position's opening IDR already decodes at d·N and what can put it off the
	// grid is its presentation time instead. See normOf.
	//
	// It is the channel's declaration rather than a fact read off the anchor
	// because a follower rebuilds its anchor from the published
	// api.TimingAnchor, which does not say which constructor made it, and two
	// nodes that normalised differently would not be byte-identical (HA-4).
	InheritedTimeline bool

	// Window is the channel's live window, which bounds how far behind one
	// CheckDeadlines call may find a track (DeadlineBackstop). Zero bounds
	// nothing, which is what a box-level test wants.
	Window time.Duration
}

// Packager turns placed units into Conditioned CMAF and hands the bytes to the
// writer. It is one Configuration's worth of state: the generation that built it
// closes it, and a Configuration boundary builds a new one rather than teaching
// this one about two grids (ADR-0004).
type Packager struct {
	writer    api.OutputWriter
	clk       timing.Clock
	report    Reporter
	missing   MissingRecorder
	concealed ConcealRecorder
	log       *slog.Logger

	tracks map[api.TrackID]*fragmenter
	order  []api.TrackID

	// derived is the I-frame sibling of each video track that has one, keyed by
	// the parent's name. It is a second index over tracks rather than a second
	// set of fragmenters: Push needs to reach a derived track from the unit that
	// names its parent, and the unit names nothing else.
	derived map[api.TrackID]*fragmenter

	policy    Policy
	conceal   Concealer
	inherited bool
	window    time.Duration
}

// New builds the packager for one Configuration.
func New(o Options) (*Packager, error) {
	if o.Writer == nil {
		return nil, errors.New("packager: a packager needs an output writer")
	}
	if o.Clock == nil {
		return nil, errors.New("packager: a packager needs a clock")
	}
	if len(o.Tracks) == 0 {
		return nil, errors.New("packager: a Configuration has at least one track")
	}
	if !validPolicy(o.GOPPolicy) {
		return nil, fmt.Errorf("packager: %q is not a GOP policy (short, pad or splice)", o.GOPPolicy)
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}

	p := &Packager{
		writer:    o.Writer,
		clk:       o.Clock,
		report:    o.Report,
		missing:   o.Missing,
		concealed: o.Concealed,
		log:       o.Logger,
		tracks:    make(map[api.TrackID]*fragmenter, len(o.Tracks)),
		policy:    o.GOPPolicy,
		conceal:   o.Conceal,
		inherited: o.InheritedTimeline,
		window:    o.Window,
	}
	for _, spec := range o.Tracks {
		if _, duplicate := p.tracks[spec.ID]; duplicate {
			return nil, fmt.Errorf("packager: track %s is declared twice", spec.ID)
		}
		inband, err := inbandParamSetNALs(spec)
		if err != nil {
			return nil, err
		}
		p.tracks[spec.ID] = &fragmenter{
			spec: spec, packager: p, openSeg: noSegment, refusedSeg: noSegment,
			expected: noSegment, missingFrom: noSegment, damagedSeg: noSegment,
			reorderedSeg: noSegment, inbandSets: inband, filledSeg: noSegment, handover: noSegment,
			chainSeg: noSegment,
		}
		if handover, stated := o.Handover[spec.ID]; stated {
			p.tracks[spec.ID].handover = handover
		}
		p.order = append(p.order, spec.ID)
	}
	for _, spec := range o.Tracks {
		if spec.DerivedFrom == "" {
			continue
		}
		parent, declared := p.tracks[spec.DerivedFrom]
		if !declared {
			// A derived track whose parent this packager does not carry is
			// packaged as itself, and there is one caller that wants exactly
			// that: internal/output regenerating a single filled position, which
			// builds a packager for one track and hands it one unit. The spec
			// still says what the track *is*, which is what gives its one sample
			// the position's duration; what it does not get is the fan-out
			// below, because there is nothing here to fan out from.
			continue
		}
		if parent.spec.DerivedFrom != "" {
			return nil, fmt.Errorf("packager: track %s is derived from %s, which is itself derived",
				spec.ID, spec.DerivedFrom)
		}
		if _, taken := p.derived[spec.DerivedFrom]; taken {
			return nil, fmt.Errorf("packager: track %s has more than one derived track", spec.DerivedFrom)
		}
		if p.derived == nil {
			p.derived = make(map[api.TrackID]*fragmenter, len(o.Tracks))
		}
		p.derived[spec.DerivedFrom] = p.tracks[spec.ID]
	}
	slices.Sort(p.order)
	return p, nil
}

// Push places one unit into its track's open segment, closing and opening
// segments as the grid position moves.
//
// A unit for an undeclared track is not an error here: the track set is a
// channel-level fact and reporting an unmapped PID is the demux's job (DEMUX-2),
// so the packager ignores what it was not told to package.
func (p *Packager) Push(gu timing.GridUnit) error {
	track, declared := p.tracks[gu.Unit.TrackID]
	if !declared {
		return nil
	}

	// Whether this unit opens a grid position *above* the one already open, asked
	// before the parent's push answers it — a derived track's whole segment is
	// that first sample and nothing after it (AD-3).
	//
	// Neither condition is belt and braces. A unit that opens a position and is
	// not a sync sample is a position whose head was lost (#70), which the parent
	// drops through loseHead, and an I-frame track must not be the one place in
	// the tree that publishes a picture that does not decode. And a unit *below*
	// the open position names one already settled, which push refuses rather than
	// acts on (#121) — forwarding it would have the sibling refuse it a second
	// time and say so in the log a second time.
	opens := gu.Segment > track.openSeg && gu.Unit.RandomAccess

	if err := track.push(gu); err != nil {
		return err
	}

	sibling, hasSibling := p.derived[gu.Unit.TrackID]
	if !hasSibling || !opens {
		return nil
	}

	// After the parent and never before it. The packaged-through watermark moves
	// on a segment's first Append (internal/output's segmentWriter), so a derived
	// segment written first would let the I-frame playlist list position n while
	// its parent's playlist does not — a player scrubbing to a keyframe whose
	// parent segment nothing has begun writing. The order here is the whole of
	// the guarantee, and TestTheIFrameTrackNeverRunsAheadOfItsParent is where it
	// is held rather than a comment.
	gu.Unit.TrackID = sibling.spec.ID
	return sibling.push(gu)
}

// MarkFilled says that the units about to be pushed for one track's position
// are the slate generator's (internal/channel's fill). Its only use is the
// duration of that position's last sample: see filledSeg.
func (p *Packager) MarkFilled(track api.TrackID, seg int64) {
	if fragmenter, declared := p.tracks[track]; declared {
		fragmenter.filledSeg = seg
	}
}

// OpenPosition reports the grid position this track is writing a segment for,
// and whether it is writing one at all.
//
// It is the packager's only account of what it has in flight, and it exists for
// the one caller that has to know: a channel asked to stop at its next boundary
// needs the position it would otherwise cut in half (internal/channel's
// boundaryStop). Nothing is opened, closed or advanced by asking — a track with
// nothing open answers false, which is the same answer it gives for a track this
// Configuration does not carry, because in both cases there is nothing here to
// finish.
func (p *Packager) OpenPosition(track api.TrackID) (int64, bool) {
	fragmenter, declared := p.tracks[track]
	if !declared || fragmenter.openSeg == noSegment {
		return 0, false
	}
	return fragmenter.openSeg, true
}

// OpenUnits reports, per track, how many pushed units the packager holds that
// it has not yet written to the archive: those in the chunk not yet flushed,
// and the sample held for a duration it has not yet been given. It is what a
// caller that abandons the Configuration rather than closing it drops (#2318);
// the open position's flushed chunks were already appended. Like
// OpenPosition, asking changes nothing. A slate frame is not a pushed
// unit's loss, so a filled position's frames are not in it, and a derived
// track carries nothing its parent does not, so it has no entry.
func (p *Packager) OpenUnits() map[api.TrackID]int {
	units := map[api.TrackID]int{}
	for _, id := range p.order {
		f := p.tracks[id]
		if f.spec.DerivedFrom != "" {
			continue
		}
		n := f.chunkUnits
		if f.holding && !f.heldFilled {
			n++
		}
		if n > 0 {
			units[id] = n
		}
	}
	return units
}

// Unruled reports the first grid position this track's deadline backstop has
// not yet ruled on: every position below it is closed, complete or recorded
// missing, and none at or above it is. It is the backstop's frontier as it
// stands, not as the clock says it could, which is the bound internal/channel's
// fill reaches back to (#2303). A track this Configuration does not carry, or
// one that has written nothing for the backstop to rule on yet, answers false.
// So does a track with a missing span open: its renderers already extend that
// span to the clock's frontier, past the ruling, and a position they listed as
// a gap is never written afterwards (#21).
func (p *Packager) Unruled(track api.TrackID) (int64, bool) {
	fragmenter, declared := p.tracks[track]
	if !declared || fragmenter.missingFrom != noSegment {
		return 0, false
	}
	next := fragmenter.nextUnresolved()
	return next, next != noSegment
}

// CheckDeadlines completes, short, any track whose open segment has run past
// its deadline — the backstop that closes a segment nothing else closed.
//
// Ordinary closure is the next segment's first unit arriving; this is what
// closes one when that unit never does. Per-track independence is what makes
// degraded operation fall out for free here too: a stalled track's deadline
// fires for it alone, and a healthy track's own segment has already been
// closed the ordinary way — by the time this fires — so it is untouched. The
// caller decides when "now" is, on whatever cadence it schedules; this
// function makes no assumption about how often it is called beyond "at least
// once past the deadline it is checking against".
func (p *Packager) CheckDeadlines(now time.Time) error {
	var failures []error
	for _, id := range p.order {
		if err := p.tracks[id].checkDeadline(now); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// Close completes every open segment and releases the fragmenters.
//
// A segment that is still open when a Configuration ends is completed with the
// samples it has rather than abandoned: the bytes are already readable at the
// live edge (OUT-7), so withdrawing them would take back what a client may have
// fetched. Its last sample's duration is the previous sample's, which is the one
// place in this file where a duration is not a difference between two timestamps
// — there is no next timestamp to difference against.
func (p *Packager) Close() error {
	var failures []error
	for _, id := range p.order {
		if err := p.tracks[id].close(); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// reporter and recorder are where this track's health goes, and both are nil for
// a derived track.
//
// MON-11 is about the channel a client watches, and an I-frame track is not one:
// it carries no content its parent does not, a player that never scrubs never
// fetches it, and a sibling that stalled while the real tracks kept producing
// would decide readiness for a channel that is fine. So its segments raise no
// freshness row, no production counter, no refusal, no missed deadline and no
// SegmentsMissing span — and the playlist gets its EXT-X-GAP from the parent's
// spans instead, which is the same fact from the same rows rather than a second
// opinion about which positions exist (internal/hls's mediaRuns).
func (f *fragmenter) reporter() Reporter {
	if f.spec.DerivedFrom != "" {
		return nil
	}
	return f.packager.report
}

// discarded counts one unit this track dropped on StageEdge (#658), under its
// own track (#768). A derived track has no reporter, so the I-frame sibling
// never has a series of its own.
func (f *fragmenter) discarded() {
	if report := f.reporter(); report != nil {
		report.DroppedOn(StageEdge, f.spec.ID, 1)
	}
}

func (f *fragmenter) recorder() MissingRecorder {
	if f.spec.DerivedFrom != "" {
		return nil
	}
	return f.packager.missing
}

// noSegment is the open-segment sentinel. It is the smallest int64 rather than
// zero or -1 because a grid position is signed: segment 0 is the first two
// seconds of 1 January 1970, and a stream anchored before the epoch sits below
// it (the same reason as noNextUnit).
const noSegment int64 = math.MinInt64

// DeadlineBackstop bounds how many overdue positions one CheckDeadlines call
// resolves before giving up: the positions the channel's window holds,
// ceil(window / d) (user, 2026-12-10, #2677), 30 at the defaults. A poll that
// runs every fraction of a segment duration never sees more than a handful at
// once; a backlog past the window is a caller that stopped polling for longer
// than anything the channel still lists, and failing loudly, which restarts the
// channel, beats looping on a scheduler that is not calling back. It was 100000,
// about 55 hours at d = 2 s, with no source.
//
// Zero states no window, a box-level test's: the backstop then resolves every
// overdue position it finds. internal/ingest's wall-clock bound is derived from
// this one (ingest.CompositeOptions.DeadlineBackstop).
func DeadlineBackstop(window, d time.Duration) int64 {
	if window <= 0 || d <= 0 {
		return 0
	}
	return int64((window + d - 1) / d)
}

// fragmenter is one track's segment and chunk state.
type fragmenter struct {
	spec     TrackSpec
	packager *Packager

	// inbandSets is the Configuration's parameter sets, length-prefixed, to be
	// written in front of every sync sample this track emits. Empty under
	// out-of-band carriage, which is every track this build had before PKG-1's
	// choice became a channel's to make. Built once — see
	// inbandParamSetNALs for why that is the invariant and not a saving.
	inbandSets []byte

	openSeg int64
	// refusedSeg is the segment the archive would not take. Units keep arriving
	// for it after the refusal — a segment is many units — and retrying the open
	// for each one would re-report a fact already reported and ask the store the
	// same question it has already answered.
	refusedSeg int64
	writer     api.SegmentWriter
	wroteStyp  bool
	tfdt       uint64
	// prft is the open segment's producer reference, written once between its
	// styp and its first moof. See producerReference.
	prft *mp4.PrftBox

	// lead is how much later than the source says the open position's samples
	// are decoded: the span its opening sync sample decodes before d·N, so that
	// sample decodes at d·N and the tfdt is d·N (TIME-3). See leadOf.
	lead int64

	// norm is how much earlier than the source says the open position's
	// samples are presented: the opening sync sample's composition offset on an
	// inherited timeline, so that sample presents at d·N too. See normOf.
	norm int64

	// frag is which fragment of the open segment is being accumulated, counted
	// from zero and reset by openSegment. It is one half of the mfhd sequence
	// number; the grid position is the other half, and neither half is a count
	// of what this fragmenter has already written — see sequenceNumber.
	frag int64

	// chunk holds the samples of the fragment being accumulated. A fragment is
	// flushed when it reaches framesPerChunk samples, so one moof plus mdat is
	// one chunk and never one whole segment (PKG-2).
	chunk []mp4.FullSample

	// chunkEnd is the latest instant anything already in the chunk is still being
	// presented at — max(decode time + composition offset + duration) over its
	// samples. It is the whole state cutsCleanlyBefore needs, and it is a running
	// maximum rather than a scan because with reordering the last sample added is
	// routinely not the last one shown. Meaningless while chunk is empty.
	chunkEnd int64

	// chunkUnits is how many of chunk's samples are pushed units rather than
	// concealing or slate frames: what OpenUnits says abandoning the chunk
	// unwritten would drop (#2318).
	chunkUnits int

	// held is the sample whose duration is not yet known. A sample's duration is
	// the step to the next sample's decode time, so exactly one sample is always
	// outstanding — and holding it is what makes the durations exact instead of a
	// nominal rate applied to every frame.
	held    mp4.FullSample
	heldSeg int64
	heldDTS int64
	holding bool

	// filledSeg is the position MarkFilled last named, and heldFilled is
	// whether the held sample was pushed into it: a slate frame. A filled
	// position's last sample ends on the slate's own cadence, never on the step
	// to real media that follows it (#693). The step depends on the returning
	// feed's phase — a 2 s position holds 93.75 AAC frames — while a node that
	// regenerates the position packages it alone and can only end it on the
	// nominal frame, so a measured step made one URL two byte sequences. A real
	// sample's duration is measured as it always was.
	filledSeg  int64
	heldFilled bool

	// chunkTicks is the CMAF chunk target restated in this track's timescale, and
	// framesPer is that target as a sample count.
	//
	// The count is derived per track rather than from the video frame rate, because
	// a track's frame duration is its own: 500 ms is 12 frames of 25 fps video and
	// 23 frames of 1024-sample AAC, and using the video number for audio would cut
	// audio chunks at half the target for no reason. It is still exact rational
	// arithmetic on chunkDuration over frameDuration, and still never wall time, so
	// two nodes cut the same chunks (HA-4) — the frame duration is just measured
	// from the stream rather than read off the grid.
	chunkTicks int64
	framesPer  int64

	// segTicks is d in this track's timescale, and chunksPer is the most
	// fragments a position can hold: ceil(segTicks / (framesPer · frameDuration)),
	// derived from the same two numbers the cut itself uses and so exact rather
	// than nominal. Nominal would be wrong by a whole fragment wherever the chunk
	// target is not a whole number of frames — 500 ms at 25 fps floors to 12 of
	// the 12.5 it asks for, so a 2 s position holds five fragments and not four.
	//
	// chunksPer is the stride the mfhd sequence numbers of consecutive positions
	// are laid out on. See sequenceNumber.
	segTicks  int64
	chunksPer int64

	// frameDuration is this track's frame cadence, measured from the stream and
	// then locked for the Configuration. It is not the most recent step, and the
	// difference is load-bearing: a step *shorter* than a frame is two units
	// closer together than one frame decodes — an overlap at a seam — and letting
	// one redefine the cadence latches lostFrames permanently (#84). Every
	// nominal step after it is then twice the remembered duration, so every
	// position is truncated after a single sample and truncate's own emitHeld(0)
	// writes the contaminated value straight back. The track never recovers, and
	// because positions keep being produced and concealed no health signal reads
	// wrong: the audio simply stops being audio.
	//
	// Locking it is ADR-0008's rule rather than a new one — "small timestamp-step
	// fluctuations" are constant frame rate and "the locked rate holds", a step
	// that settles at a different rate is a new Configuration, and a new
	// Configuration is a new fragmenter. It is also the cadence framesPer and
	// chunksPer below are already frozen against, for the same reason they are:
	// a later sample measuring differently must not move a stride that segments
	// have already been numbered on.
	//
	// What that leaves is one narrow exposure, deliberately: the *first* measured
	// step of a Configuration is trusted, so an anomaly there locks a wrong
	// cadence. It is not a regression — before this was locked, a bad first step
	// latched on the very next one anyway — and it is the same trust framesPer
	// and chunksPer already place in the same sample. Estimating the cadence some
	// other way would put a second, differently-derived number beside the stride,
	// which is the arrangement this field exists to remove.
	frameDuration int64

	// stepSum and stepCount are the running mean of the measured steps that were
	// not holes: the cadence the stream actually keeps, which on a clock coarser
	// than the frame (whole milliseconds under 48 kHz AAC) is not the first step
	// frameDuration froze (#1737). Only conceal reads it: its head judgement, and
	// whether the clock is exact enough to end a spliced tail's run (#1820).
	stepSum, stepCount int64

	// configID and grid are the identity CheckDeadlines needs to compute a
	// deadline and to stamp a missing span: the ConfigID this track is writing
	// under, and the grid the open segment's boundaries are computed against.
	// They travel on every unit already (ADR-0002), so keeping the latest is
	// free and never stale by more than one push.
	configID api.ConfigID
	grid     timing.Grid

	// pushed is whether push has seen a unit of this track.
	pushed bool

	// expected is the next grid position CheckDeadlines has not yet resolved,
	// once openSeg itself is no longer it. A track that stops producing
	// entirely never has anything open — nothing arrives to open it — so
	// without this a dead track's deadline would fire exactly once, for
	// whatever segment happened to be open when it died, and never again:
	// every later position is simply never opened, so there would be nothing
	// left for openSeg-based logic to find overdue. expected is what lets
	// CheckDeadlines keep discovering that the *next* position, and the one
	// after it, are also overdue, for as long as the track stays dead.
	//
	// It is noSegment until the first segment this track ever completes, the
	// first position whose head it loses with nothing opened (loseHead), or its
	// first unit landing past the Configuration's handover (Options.Handover) —
	// before that there is nothing established to be overdue about, which is
	// TrackMissing's fact to report, not this one's.
	//
	// Both closeSegment and CheckDeadlines advance it, and needing both is the
	// point: a position is resolved either by being produced or by being judged
	// overdue, and a cursor only the judging half moves is one that goes on
	// judging positions the producing half has already put in the store.
	expected int64

	// handover is Options.Handover's entry for this track, and noSegment when
	// it has none.
	handover int64

	// damagedSeg is the segment the ingest has been cut off from, and it is the
	// truncation half of GEN-8. Units keep arriving for a position after the
	// hole that ended it — a segment is many units — and every one of them
	// references a picture the hole removed, so they are dropped rather than
	// written. Since #70 it also names a position whose head the hole took
	// (loseHead), where the same reading applies from the first unit. It is
	// noSegment on every position that is not currently damaged, which is all
	// of them on a healthy channel.
	damagedSeg int64

	// reorderedSeg is the position of the last unit push refused for arriving at
	// or below the open one, so a run of them says so once rather than once per
	// unit (#121). noSegment when nothing has been refused.
	reorderedSeg int64

	// segEnd is the latest instant anything already in the open *segment* is
	// still being presented at, and segSamples is how many samples it holds.
	// chunkEnd answers the same question for one chunk and is reset by every
	// flush; the shortfall GEN-8 measures is a property of the whole position,
	// so it needs the one that is not.
	segEnd     int64
	segSamples int64

	// segStart is the earliest instant anything in the open segment is
	// presented at. With segEnd it is what a shortfall is measured from: a
	// position that opened late is short at its head as well as its tail (#70).
	segStart int64

	// segTFDT and segAnchor are the open segment's tfdt and the anchor its
	// opener was placed on; chainSeg, chainEnd, chainShort and chainAnchor are
	// the last position completed, where its media ended, the shortfall its row
	// records, and its anchor, or chainSeg noSegment when there is none.
	// lastDur is the
	// duration of the last sample added, and enteredBy that of the last sample
	// before the open segment: the two steps that straddle its boundaries.
	// segReanchored says a unit of the open segment came on an anchor an
	// Interval opened on after its opener's, and lastAnchor is the anchor of
	// the last unit written, whatever its segment opened on. The output
	// identities' inputs (identity.go), and lastAnchor loseHead's (#1831).
	segTFDT       int64
	segAnchor     timing.Anchor
	segReanchored bool
	chainSeg      int64
	chainEnd      int64
	chainShort    int64
	chainAnchor   timing.Anchor
	lastDur       int64
	enteredBy     int64
	lastAnchor    timing.Anchor

	// concealed is the segment.concealed row conceal settled for the open
	// segment, held until the archive has accepted the completion — a row for
	// bytes the archive then refused would describe a position the origin serves
	// other bytes for (#70).
	concealed *api.SegmentConcealed

	// lastPayload is the final sample the open segment received — the picture
	// pad continues. It is the sample's bytes rather than a copy of them
	// because nothing here writes into a payload.
	lastPayload []byte

	// latestPayload is the sample the open segment presents last, and
	// latestStart is when it is shown. It is lastPayload on a stream that does
	// not reorder. On one that does, a tail cut mid-reorder decodes last a
	// B-frame that is shown before the P-frame it follows, and a pad's picture
	// order count has to continue the P-frame's (#340).
	latestPayload []byte
	latestStart   int64

	// encoded is the buffer every chunk of the track is encoded into (see
	// flushChunk). It grows to the largest chunk and is then reused.
	encoded []byte

	// missingFrom is the start of the currently open (unclosed) missing span,
	// or noSegment when the track is not currently missing anything. It stays
	// fixed while consecutive positions keep missing their deadlines, which is
	// what keeps a long outage one logical span rather than one row per
	// position (ADR-0004's "a few rows... never per-segment" budget) — see
	// CheckDeadlines for how it is re-recorded as it grows.
	missingFrom int64
}

// push is the whole segment and chunk state machine.
func (f *fragmenter) push(gu timing.GridUnit) error {
	if !f.pushed && f.handover != noSegment && f.handover < gu.Segment {
		// This track's first unit, past the handover: the positions between are
		// listed for it and hold nothing, so they are this track's to rule on
		// before the one this unit opens (#859). It is #719's rule for a lost
		// head, from the handover rather than the head.
		f.expected = f.handover
	}
	f.configID, f.grid, f.pushed = gu.ConfigID, gu.Grid, true

	if f.refusedSeg == gu.Segment {
		// Still inside the span the archive refused. Dropping the rest of it is
		// the decision already taken, not a new one.
		return nil
	}
	if f.damagedSeg == gu.Segment {
		// Still inside the position GEN-8 truncated — or, since #70, the one
		// whose head it lost — for the same reading: the decision was taken when
		// the hole was seen, and every unit after it references a picture that is
		// not in the segment. A sync sample arriving later in a lost-head position
		// is dropped with the rest; loseHead says why.
		f.discarded()
		return nil
	}

	if f.openSeg != noSegment && gu.Segment < f.openSeg {
		// A unit for a position at or below the one already open. The position
		// it names was settled -- completed, or ruled on by the backstop -- and
		// re-opening it walks the fragmenter's open position backwards, or, for
		// a non-sync unit, latches the lower position as damaged and closes the
		// in-flight one short. Neither is a second ruling anyone asked for.
		//
		// TIME-1's guard does not catch this: a unit whose own timestamps sit
		// inside its own position is well-formed, and what is wrong with it is
		// only visible against what this fragmenter has already done.
		//
		// Inert before the first position opens, because openSeg is noSegment
		// then, and once the backstop has concluded the open position, which
		// sets it to noSegment: the branch below answers for that.
		//
		// Each refused unit is counted on the packager edge, as the lost-head
		// branch above counts its own; the WARN stays once per position (#869).
		f.discarded()
		if f.reorderedSeg != gu.Segment {
			f.reorderedSeg = gu.Segment
			f.packager.log.Warn("packager: refusing a unit for a position already settled",
				"track", f.spec.ID, "position", gu.Segment, "open", f.openSeg)
		}
		return nil
	}
	if f.openSeg == noSegment && f.expected != noSegment && gu.Segment < f.expected {
		// A unit for a position this track has already resolved, with nothing
		// open: the backstop concluded it, or a completion did. The paced stage
		// holds units its clock has not reached, the clock stands still through
		// a silence, and the return's first arrival releases them past the
		// deadline the backstop has just concluded their position at (#818).
		// Reopened, the position's bytes differ from the ones the store holds
		// and it is refused (runbook A7): an audio unit, a sync sample, did
		// exactly that, where a video one lost its head and was dropped. So
		// each is dropped and counted here, beside the position's
		// segment.concealed row or missing span. Not on #52's re-arm path,
		// which waits only on a position nothing has resolved.
		f.discarded()
		return nil
	}

	// Every decode time is taken in the open position's own frame, the one its
	// opening sync sample decodes at d·N in, and a unit that opens a position
	// brings its own. The step to it is then measured in the position it opens,
	// so a lead that changes at a boundary — slate to a reordered feed, or an
	// encoder restarting with other settings — neither overlaps the positions
	// nor leaves a gap between them: a position's last sample ends where the
	// next one's first decodes.
	lead, norm := f.lead, f.norm
	if f.openSeg != gu.Segment {
		lead, norm = f.leadOf(gu), f.normOf(gu)
	}
	dts := f.gridDecodeTime(gu) + lead

	if f.chunkTicks == 0 {
		f.chunkTicks = timing.TicksIn(gu.Grid.ChunkDuration(), f.spec.Timescale)
	}

	if f.holding && dts <= f.heldDTS && f.spec.Kind == paramsets.KindAudio {
		// An audio unit decoding at or before the one already held: two maps of one
		// timeline meeting inside a position, the later one behind the earlier
		// (#264). A failover does this — the standby's audio is placed on a
		// per-track anchor until its video breaks the channel's, and the two
		// disagree by the snap — and emitHeld would give the held sample its
		// nominal duration across the overlap, so the position carries the same
		// span of media twice: 96 AAC frames in a 2 s position, measured live.
		// The overlap can be presented once, so the units inside it are dropped
		// and the timeline resumes on the first unit past the held one. At a
		// quick encoder restart the same seam drops the new run's first audio,
		// which nothing presented, so each is counted (#765).
		//
		// At the held one's time too: video and audio stepped back by a whole
		// AAC frame, to within the clock's quantum, land the stepped frame on its
		// predecessor's decode time, and kept at its nominal duration it held the
		// position one frame past its EXTINF (#1474). Dropped, the step costs a
		// step's worth of audio, as ADR-0008's #1156 correction states.
		//
		// Unit by unit for audio alone, because every audio unit is a sync
		// sample and dropping one costs that frame alone. Video is below.
		f.discarded()
		return nil
	}

	if f.holding && f.heldSeg == gu.Segment && dts <= f.heldDTS {
		// A video unit decoding before the one already held is the IDR of an
		// Interval that re-anchored into the open position (#271, and #253
		// before it): ADR-0002 snaps the new anchor down to the cell containing
		// the resumed IDR's arrival, and an encoder that comes back inside the
		// cell its predecessor's tail is still open in lands its first GOP
		// there. Appended, that GOP is written behind the old frames with
		// sequential durations: measured on SRT as 74 frames under
		// EXTINF:2.000, the new encoder's first 50 presented 0.96 s late and
		// the last 0.92 s of them again by the next position.
		//
		// A video unit decoding *at* the held one's time is the same IDR
		// (#323): the old run got no further into the position than its own
		// IDR, so the new IDR, pinned to the same d·N, decodes exactly where the
		// held one does. Appended, the new GOP lay one frame late behind the
		// old IDR — 51 samples, the last presented again by the next position,
		// measured on SRT with libx264 -bf 3. Two pictures cannot decode at one
		// instant; an audio frame repeating a decode time is dropped above.
		//
		// The cell is the closed Interval's — its chunks may already be out,
		// and they cannot be un-written — so the new media for it is what goes.
		// Not the IDR alone, which would leave every frame after it
		// referencing a picture the segment does not hold, but the rest of
		// the position, exactly as a hole inside one is answered: the old
		// frames end on their nominal duration, the policy covers the
		// shortfall, and the next position opens on the new GOP's own IDR.
		return f.truncate(gu.Segment)
	}

	if f.holding && f.heldSeg == gu.Segment && f.lostFrames(dts-f.heldDTS) {
		// A hole inside a position: the classifier's conceal-in-segment case
		// (ADR-0008), which reaches this package as a decode timeline that
		// steps over frames that never arrived. The media ends here and the
		// policy covers the rest — see gop.go.
		//
		// The drops are counted on the packager edge and the position's
		// segment.concealed row is INFO, so this WARN is what puts the hole in
		// the log: once per position, since truncate settles the rest of it
		// (#2267). A derived track counts nothing, and its source track warns.
		if f.spec.DerivedFrom == "" {
			f.packager.log.Warn("packager: a hole inside a position; its media ends at the hole",
				"track", f.spec.ID, "position", gu.Segment, "step_ticks", dts-f.heldDTS, "frame_ticks", f.frameDuration)
		}
		return f.truncate(gu.Segment)
	}

	// A unit that would open a position and is not a sync sample is a position
	// whose head was lost (#70) — see loseHead, which answers for it once the
	// position before it is closed below.
	lostHead := f.openSeg != gu.Segment && !gu.Unit.RandomAccess

	// The held sample's duration is now known: it is the step to this unit — and
	// this unit's presentation time is what decides whether the open chunk can be
	// cut before it (see emitHeld). Unless the step crosses a hole: then it spans
	// frames that never arrived, and the held sample keeps its nominal duration
	// for truncate's reason — measured, it would stretch one frame across the
	// hole and over the boundary into the next position.
	//
	// A lost head is one such hole, and the other is an input that simply stops
	// inside a position (#86). The truncation above only sees a hole whose next
	// unit lands in the *same* position, and that is not where an input dies:
	// the next unit it ever gets is the first of a later position — the filler's
	// slate, or the resumed encoder's IDR — so the step is judged here too, by
	// the same measured cadence. Left measured, one picture covered the rest of
	// the position, conceal found no tail to be short of, no row was written,
	// and HLS listed a full EXTINF over a position holding three frames of
	// fifty, which Apple's validator reads as a frame rate that changed with no
	// discontinuity tag to fence it.
	if f.holding {
		open := f.openSeg
		step, next := dts-f.heldDTS, f.gridPresentationTime(gu)-norm
		if lostHead || f.lostFrames(step) || f.heldFilled && gu.Segment != f.filledSeg {
			step, next = 0, noNextUnit
		}
		if err := f.emitHeld(step, next); err != nil {
			if !archiveRefused(err) {
				return err
			}
			f.abandon(open, err)
			if f.refusedSeg == gu.Segment {
				// This unit belongs to the span just abandoned. Falling through
				// would re-open the segment the archive has already refused and
				// refuse it a second time on the next chunk.
				return nil
			}
		}
	}

	if f.openSeg != gu.Segment {
		open, next := f.openSeg, dts
		if lostHead {
			next = noNextUnit
		}
		if err := f.closeSegment(next); err != nil {
			if !archiveRefused(err) {
				return err
			}
			f.abandon(open, err)
			if f.refusedSeg == gu.Segment {
				return nil
			}
		}
		if lostHead {
			return f.loseHead(gu)
		}
		// A position opening above ones nobody ruled on rules them first. The
		// packaged-through watermark moves on this position's first chunk
		// (internal/output's Append), and from that instant every renderer
		// lists the positions below it; a position listed with nothing said
		// about it that then gains EXT-X-GAP is Apple's `gap mode not match
		// previous playlist`, and a client told to skip a position is never
		// told to come back for it. Before #27 the span opened when this
		// position *completed* — a whole poll later when a fill wrote one
		// position on a tick — or at the backstop's deadline, whichever came
		// first, and a client refreshing between the two read the position
		// both ways. The row is written first so no document can list a
		// position whose fate is undecided.
		//
		// Recorded once, as the span's opening row. The span is left open on
		// purpose: these bytes can still be refused, and a closing row here
		// would end the span at a position that is itself missing —
		// closeSegment closes it once this position has actually completed,
		// and until then the renderers extend the open span no further than
		// the backstop's grace (timing.MissingSegments). A completion that
		// jumps the cursor forward leaves the positions it jumped over judged
		// by nobody otherwise: expected only ever moves forward, so the
		// backstop would never look at them again. Measured live before the
		// row existed at all as fourteen consecutive filled audio positions
		// behind an EXT-X-GAP (#21), and before it moved here as one position
		// un-marked for one poll and marked the next (#27).
		if err := f.ruleSkipped(gu.Segment); err != nil {
			return err
		}
		if err := f.openSegment(gu, dts); err != nil {
			if !archiveRefused(err) {
				return err
			}
			// This unit has no segment it could live in, so it goes with the one
			// that was refused rather than being held for a segment that will
			// never open.
			f.abandon(gu.Segment, err)
			return nil
		}
		f.lead, f.norm = lead, norm
	}

	// Under inband carriage the parameter sets ride in front of every sync
	// sample's own NAL units, and in front of no other sample: avc3/hev1 say a
	// decoder can find the sets in the band, and the place it can start from is
	// an IDR (PKG-1, m3-contribution AD-8). One prepend per IDR rather than one
	// per frame — a set restated on a non-sync sample would cost the whole GOP's
	// worth of bytes for a decoder that cannot start there anyway, and
	// startsWithSAP is the property that makes the sync sample the right one.
	//
	// Empty under out-of-band carriage, so this is the one expression the two
	// carriages share, and the sample below holds the unit's own payload.
	data := gu.Unit.Payload
	if len(f.inbandSets) > 0 && gu.Unit.RandomAccess {
		data = slices.Concat(f.inbandSets, gu.Unit.Payload)
	}
	sample := mp4.FullSample{
		Sample: mp4.Sample{
			Flags:                 sampleFlags(gu.Unit),
			Size:                  uint32(len(data)),
			CompositionTimeOffset: int32(f.compositionOffset(gu) - lead - norm),
		},
		// The payload itself, not a copy: a sent payload is read-only
		// (api.MediaUnit.Payload), and it becomes one of the mdat's data parts
		// as it is (flushChunk).
		Data: data,
	}
	f.held, f.heldSeg, f.heldDTS, f.holding = sample, gu.Segment, dts, true
	f.heldFilled = gu.Segment == f.filledSeg
	f.segReanchored = f.segReanchored || gu.Anchor != f.segAnchor && gu.OnInterval
	f.lastAnchor = gu.Anchor
	return f.completeAtStatedEnd(gu)
}

// completeAtStatedEnd completes the open position on the held sample when the
// source stated that sample's duration and it ends where the next position
// begins, instead of holding it for the next position's first unit (#1266).
//
// The deadline is d·(N+1) plus timing.DeadlineGraceSegments·d, counted from
// the position's end. A source that delivers whole segments — a puller of an
// HLS origin, an encoder POSTing one fragment per segment — sends the next
// position's first unit a whole segment after this position's last, so a
// position that waited for it had only d past its end, not 2·d: a pull of
// SVT's 3.2 s segments missed 47–60 % of its positions with every one of them
// produced (#1245). Completed here, a whole-segment fragment arriving up to
// 2·d after its end is in time, which is the bound the renderers, the fill and
// the door's warning already state.
//
// On an inherited timeline alone, because that is where the position is the
// source's own arithmetic: the door refuses a video fragment off d·N, so the
// stated end is exactly where the next position decodes. The bytes are the
// ones the next unit would have given: the stated duration is the step to it.
func (f *fragmenter) completeAtStatedEnd(gu timing.GridUnit) error {
	if !f.packager.inherited || gu.Unit.Duration <= 0 {
		return nil
	}
	trackGrid, err := gu.Grid.Track(f.spec.Timescale)
	if err != nil {
		return nil
	}
	next := gu
	next.Unit.DTS += gu.Unit.Duration
	duration := f.gridDecodeTime(next) - f.gridDecodeTime(gu)
	if f.heldDTS+duration < trackGrid.PresentationStart(f.heldSeg+1) {
		return nil
	}
	open := f.openSeg
	if err := f.emitHeld(duration, noNextUnit); err != nil {
		if !archiveRefused(err) {
			return err
		}
		f.abandon(open, err)
		return nil
	}
	if err := f.closeSegment(noNextUnit); err != nil {
		if !archiveRefused(err) {
			return err
		}
		f.abandon(open, err)
	}
	return nil
}

// close flushes the outstanding sample on its nominal duration and completes the
// open segment.
func (f *fragmenter) close() error {
	if f.holding {
		open := f.openSeg
		if err := f.emitHeld(0, noNextUnit); err != nil {
			if !archiveRefused(err) {
				return err
			}
			f.abandon(open, err)
			return f.closeMissingSpan()
		}
	}
	open := f.openSeg
	if err := f.closeSegment(noNextUnit); err != nil {
		if !archiveRefused(err) {
			return err
		}
		f.abandon(open, err)
	}
	return f.closeMissingSpan()
}

// closeMissingSpan settles every position this Configuration is leaving
// unruled, which is more than the ones CheckDeadlines got to.
//
// The grace exists so that a *late* segment is not called missing. A
// Configuration that is ending has no late segments left — nothing more will
// ever be written under its numbering — so at this instant the grace protects
// nothing and the honest extent runs all the way to the position the
// Configuration is ending at, not to the last one the backstop had reached.
//
// The difference is two positions and it is not theoretical. A deadline fires
// at d·(N+1) plus grace plus ADR-0002's snap residual, which is three positions
// after N begins, so a Configuration that ends mid-outage — the ordinary
// reconfiguration, where the encoder is killed and restarted at another size —
// leaves exactly the last two positions of its own run judged by nobody. Both
// renderers then advertise them: internal/dash's SegmentTimeline positively
// asserts them in an S run, and internal/hls lists them bare, which on a
// rendition with no alternate is the 404 hls.js escalates to a fatal error.
// Before Periods and Configurations accumulated in a document those two
// positions were simply below the next Configuration's floor and nobody saw
// them; a document that spans the boundary is what makes them reachable.
//
// A span already open is amended, which is the second row that makes it closed
// with an exact extent. A Configuration that ends with nothing open but with
// positions its last completion never reached opens one here and records it
// once — a single row, which every renderer reads as a span still open and
// extends to its own bound for that Configuration, and for a Configuration that
// has ended that bound is the handover. Both roads state the same fact; a
// Configuration that ended with nothing outstanding at all records nothing. The
// obligation that single row creates belongs to whoever resumes this ConfigID
// over a surviving log rather than to this function: such a process must amend
// any span left open here at its own handover, or the renderers will extend it
// over the positions it goes on to produce. It is discharged in
// internal/channel's unsettled, which states the outage the restart itself is as
// a closed span and so closes this one at its own From (#123).
func (f *fragmenter) closeMissingSpan() error {
	now := f.packager.clk.Now()
	through := f.endingAt(now)
	if f.missingFrom == noSegment {
		if f.expected == noSegment || through <= f.expected {
			return nil
		}
		f.missingFrom = f.expected
	}
	if through < f.expected {
		// The backstop got further than the clock says the Configuration
		// reached, which a scripted clock in a test can produce and a slow
		// close can too. The extent never shrinks: a position already recorded
		// missing stays recorded.
		through = f.expected
	}
	err := f.recordMissingSpan(through, now)
	f.missingFrom = noSegment
	return err
}

// endingAt is the first grid position this Configuration does not own: the one
// the instant it ends falls in.
//
// It is the closing instant's own cell rather than the one before it because
// the cell the Configuration ends in belongs to whatever takes over — ADR-0002
// snaps the successor's anchor down to a grid boundary, so a reconfiguration's
// new Interval opens in this very cell and writes it under its own ConfigID.
// A track that had that cell open has already had it completed short by the
// caller, which advances expected past it, so nothing here marks a position the
// store holds.
//
// A process that resumes this same ConfigID is not that successor — it opens
// after a supervisor's backoff or a reconcile's stop and start, and its own
// media begins wherever it begins — so the cell excluded here, and every cell up
// to its handover, is its to rule (internal/channel's unsettled, #124).
//
// Nor does a minted successor always open in this cell: on a coarser grid #611
// pushes it past this Configuration's last complete position, and after any gap
// it anchors cells later. The end of what this Configuration leaves unruled is
// that successor's handover, which nothing here can know, so the successor
// records it on this Configuration's namespace when it opens (internal/channel's
// retiredTail, #721).
//
// A fragmenter that has never seen a unit has no grid to ask, and returns
// noSegment — which is below any expected and so settles nothing, the same
// answer as a Configuration with nothing outstanding.
func (f *fragmenter) endingAt(now time.Time) int64 {
	grid := f.grid.Config()
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		return noSegment
	}
	return f.grid.Segment(f.grid.TicksSince(now, grid.Timescale))
}

// checkDeadline completes this track's open segment short if its deadline has
// passed, and reports the miss.
//
// The deadline is d·(N+1) since the grid's origin — the instant the next segment
// would ordinarily have opened at — plus ADR-0002's snap residual, plus grace. A
// track with nothing open has nothing to check: either it is between segments
// (the ordinary state) or it never started, which is TrackMissing's fact to
// report, not this one's.
//
// **The snap residual is not slack, and leaving it out made grace a coin flip.**
// ADR-0002 pins an anchor to the grid boundary *containing* the anchoring IDR's
// arrival, snapping down by however far into that cell the IDR happened to land.
// Every unit of the Interval inherits that offset, uniformly and for the
// Interval's whole life: a unit whose grid position is d·N arrives at wall clock
// d·N plus the residual plus whatever the pipeline costs. So a deadline measured
// from the grid alone gives a track only `grace − residual` of room for real
// lateness, and the residual is a uniform draw over [0, d) taken once, at start,
// from wherever an encoder's IDR fell. Half of all channels got less than half
// the grace they were configured with, and a channel that drew 1.8 s of a 2 s
// residual had 200 ms.
//
// What that looks like when it fires is not a stalled track being caught. It is
// a healthy one being guillotined: every position completed short at its
// deadline, every real chunk that follows refused as bytes differing from a key
// the store already holds, and every position reported missed — so the media
// playlist marks EXT-X-GAP on the whole window while the origin serves 200 for
// every one of them. Measured live: 120 of 120 audio positions marked,
// `segments_missed_deadline_total` at 392 and 351 on the two tracks, `health: ok`,
// `lifecycle: running`, and hls.js unable to start the channel at all. It
// reproduced on an unchanged binary and unchanged config, because the draw is a
// fresh one at every channel start.
//
// internal/timing's anomalous already states this argument for its own margin —
// "the extra segment is not slack" — and reached it the same way, from a live
// run. This is the second consumer of the grid to have needed it; the first one
// to need it and not have it silently marked good media bad.
//
// The bound is d rather than the residual itself, because the residual is the
// anchor's and this function has the grid. Using d is exact where it matters:
// a residual is by construction less than one d, so d covers the worst draw, and
// what it costs is that a genuinely dead track's span opens one position later
// than it used to. That is not a correctness cost — internal/hls trims the
// unaccounted head of the window against the packaged-through watermark rather
// than advertising it — it is one segment of marking latency, which is the
// cheaper side of a trade whose other side is an unplayable channel.
func (f *fragmenter) checkDeadline(now time.Time) error {
	trackGrid, err := f.grid.Track(f.spec.Timescale)
	if err != nil {
		// The grid this track's units carried cannot express this track's own
		// timescale — a fact push would already have failed loudly on, so
		// there is nothing new to report here.
		return nil
	}
	segment := time.Duration(trackGrid.SegmentDuration) * time.Second / time.Duration(trackGrid.Timescale)
	// One segment of lateness — generous enough that a healthy track, which
	// closes on its next segment's first unit, never meets its deadline — plus
	// ADR-0002's snap residual, bounded by the one number this function has.
	// Nothing configures the lateness half: nobody ever set it, and a knob
	// that is always at its default is one more thing to wire wrong. It is
	// stated in internal/timing because the renderers and the fill derive their
	// own frontiers from it (timing.DeadlineGraceSegments).
	grace := time.Duration(timing.DeadlineGraceSegments) * segment

	// resolvedThrough is the last position this call itself judged overdue, or
	// noSegment if it found nothing to do. One call may resolve several
	// positions at once — a poll that was delayed, or a grace shorter than the
	// poll interval.
	//
	// None of that growth is appended here, on purpose: SegmentsMissing is a
	// timeline row, not a live gauge, and a row per position is exactly the
	// per-segment cost ADR-0004 forbids ("a few rows per channel per day,
	// never per-segment") — a track dead for an hour at d=2s would otherwise
	// be 1800 rows. Two consumers were being served by one emission before
	// this: the renderers, which need the *current* extent on every request,
	// and the timeline, which wants the exception recorded rather than
	// restated. The split is that opened records the span once, closed (see
	// openSegment and close) amends it once with the true final extent when
	// the track recovers or the Configuration ends, and nothing is appended
	// in between — internal/hls and internal/dash both extend a still-open
	// span (exactly one recorded row for its From) out to their own window's
	// live edge themselves, which is free: it is the same computation they
	// already do for every other segment.
	resolvedThrough := int64(noSegment)
	spanOpenedThisCall := false

	backstop := DeadlineBackstop(f.packager.window, segment)
	for iterations := int64(0); ; iterations++ {
		if backstop > 0 && iterations > backstop {
			return fmt.Errorf(
				"packager: track %s: the deadline backstop did not catch up to %s in %d checks",
				f.spec.ID, now.Format(time.RFC3339), backstop)
		}

		target := f.nextUnresolved()
		if target == noSegment {
			break
		}
		deadline := f.grid.InstantOf(trackGrid.PresentationStart(target+1), trackGrid.Timescale).Add(grace)
		if now.Before(deadline) {
			break
		}

		produced, err := f.completeOverdue(target)
		if err != nil {
			return err
		}
		if report := f.reporter(); report != nil {
			report.SegmentMissed(f.spec.ID, target)
		}
		f.expected = target + 1
		if produced {
			// The deadline was missed — the SLI above says so — but the media
			// that did arrive in this position is in the store and the origin
			// serves it. Recording it missing would put an EXT-X-GAP over bytes
			// a client can fetch, which is the shape closeSegment's own comment
			// records as fatal to hls.js, and it was reachable from here on any
			// track whose media stopped mid-position (#21). A span that was
			// already open has just been closed by the completion, at this
			// position, which is the honest extent.
			continue
		}
		if f.missingFrom == noSegment {
			f.missingFrom = target
			spanOpenedThisCall = true
		}
		resolvedThrough = target
	}

	if resolvedThrough == noSegment {
		return nil
	}
	// A span this call opened is recorded once. One that was already open
	// before this call and grew further is silent on the log: its From is
	// unchanged, so nothing needs re-stating, and the extent is in f.expected,
	// which the next open/close record (or the renderers' own live-edge
	// extension) will read.
	if spanOpenedThisCall {
		if err := f.recordMissingSpan(resolvedThrough+1, now); err != nil {
			return err
		}
	}
	// After the row, so a renderer that reads the ruling finds the span it
	// extends. On an hls-program-date-time channel this checkpoint is the
	// extent: its renderers extend an open span to it rather than to a
	// frontier on their own clock, which runs ahead of this one (#1343).
	if recorder, ok := f.recorder().(ResolvedRecorder); ok {
		recorder.RecordResolved(f.spec.ID, resolvedThrough)
	}
	return nil
}

// ruleSkipped opens a missing span over the positions between expected and the
// one about to open, which nobody ruled on: push's jump-over rule, and loseHead's
// under splice, which opens its position itself (#859).
func (f *fragmenter) ruleSkipped(opening int64) error {
	if f.missingFrom != noSegment || f.expected == noSegment || f.expected >= opening {
		return nil
	}
	f.missingFrom = f.expected
	return f.recordMissingSpan(opening, f.packager.clk.Now())
}

// nextUnresolved is the one grid position CheckDeadlines has not yet decided
// about: whatever is currently open, or — once nothing is, because a track
// that stops producing never has anything open again — the next position
// expected after the last one this track resolved. noSegment means there is
// nothing established for this track to be overdue about yet.
func (f *fragmenter) nextUnresolved() int64 {
	if f.openSeg != noSegment {
		return f.openSeg
	}
	return f.expected
}

// completeOverdue does whatever the store needs for one overdue position:
// completes it short if it was open with samples in it, or does nothing at
// all if nothing was ever produced for it — a position that never opened
// stays absent, which is $Number$'s own mechanism for a missing segment
// (ADR-0012), and there is no reason to write an empty one just to have
// written something.
//
// It reports whether the position ends up as bytes a client can fetch, which is
// what decides whether the caller may call it missing. An abandoned segment is
// not one of those: the archive refused it, so nothing serves it and it is a
// missing position like any other.
func (f *fragmenter) completeOverdue(target int64) (bool, error) {
	if target != f.openSeg {
		return false, nil
	}
	if f.holding {
		if err := f.emitHeld(0, noNextUnit); err != nil {
			if !archiveRefused(err) {
				return false, err
			}
			f.abandon(target, err)
			return false, nil
		}
	}
	if err := f.closeSegment(noNextUnit); err != nil {
		if !archiveRefused(err) {
			return false, err
		}
		f.abandon(target, err)
		return false, nil
	}
	// A position loseHead opened for splice and the generator then declined is
	// released unpublished with nothing in it (closeSegment), so nothing serves
	// it either (#719). A completed one keeps its sample count until the next
	// openSegment.
	return f.segSamples > 0, nil
}

// recordMissingSpan re-records the currently open missing span with its
// latest extent. Every call after the first for one span carries the same
// From and a larger To, which is what a renderer unioning every recorded
// range for a track already treats correctly with no change of its own: the
// latest row's range is always a superset of the ones before it.
func (f *fragmenter) recordMissingSpan(to int64, now time.Time) error {
	recorder := f.recorder()
	if recorder == nil {
		return nil
	}
	return recorder.RecordMissing(api.SegmentsMissing{
		ConfigID: f.configID,
		Track:    f.spec.ID,
		From:     f.missingFrom,
		To:       to,
		Detected: now,
	})
}

// archiveRefused reports whether the error is the archive rejecting these bytes
// rather than rejecting this writer.
//
// By identity through errors.Is, the way internal/hub already reads
// api.ErrStaleTerm — the two sentinels are the whole of the write path's
// categorical vocabulary, and they mean opposite things here: a demotion is the
// end of this writer, and an unwritable segment is the end of one segment.
func archiveRefused(err error) bool {
	return errors.Is(err, api.ErrUnwritable)
}

// abandon drops the segment in flight after the archive refused its bytes.
//
// Everything accumulated for it goes: the chunk that could not be appended, and
// the sample held for a duration it will never get. Leaving openSeg closed is what
// makes the next unit try to open its own segment, so a track recovers the moment
// it produces a segment number the archive will take — the corrupt span is lost
// and nothing after it is.
func (f *fragmenter) abandon(seg int64, cause error) {
	f.writer, f.openSeg, f.wroteStyp = nil, noSegment, false
	f.resetChunk()
	f.held, f.holding = mp4.FullSample{}, false
	f.segEnd, f.segStart, f.segSamples, f.lastPayload, f.latestPayload, f.concealed = 0, 0, 0, nil, nil, nil
	f.refusedSeg, f.damagedSeg, f.chainSeg = seg, noSegment, noSegment

	if report := f.reporter(); report != nil {
		report.SegmentRefused(f.spec.ID, seg, cause)
	}
}

// gridDecodeTime is the unit's decode timestamp on the grid, in the track's own
// timescale. It is a grid position rather than the source's own count because that
// is what a tfdt is: the segment's place on the presentation timeline, not an offset
// into whatever the encoder happened to start counting from (TIME-3, TIME-8).
//
// Sample durations are differences between two of these, and the anchor's offset
// cancels in a difference — so measuring durations here rather than in source time
// changes nothing about them while making the absolute value usable.
//
// api.MediaUnit.DTS is always populated: a PES header with no DTS flag makes it the
// PTS (internal/demux/pes), an audio frame is its own decode time
// (internal/demux/es/adts), so "a unit with no DTS decodes when it presents" is the
// producer's rule and not this function's. It used to be enforced here as well, by
// reading DTS == 0 as "unset" — which is a sentinel collision, because zero is a
// perfectly ordinary decode time. On a reordered stream anchored at zero it does
// real damage: the first unit is given its *presentation* time as its decode time,
// two frames ahead of where it decodes, and the second unit's genuine decode time
// then measures as a negative duration. That is not theoretical — it is what the
// reordered fixture produced the first time it was packaged, and it produced a
// segment with one fragment of fifty samples, each one tick long.
func (f *fragmenter) gridDecodeTime(gu timing.GridUnit) int64 {
	return gu.Anchor.GridTime(gu.Grid, gu.Unit.DTS, f.spec.Timescale)
}

// gridPresentationTime is the unit's presentation timestamp on the grid. It is what
// decides which segment a unit belongs to, so it is also what the segment's bound is
// checked against.
func (f *fragmenter) gridPresentationTime(gu timing.GridUnit) int64 {
	return gu.Anchor.GridTime(gu.Grid, gu.Unit.PTS, f.spec.Timescale)
}

// compositionOffset is PTS minus DTS in the track's timescale — the signed v1
// composition offset that lands a reordered picture at its presentation time
// (TIME-3).
//
// The equality shortcut is arithmetic, not a sentinel: PTS == DTS rescales to zero
// anyway, and saying so costs nothing and reads better than a rescale of zero. It
// used to be `DTS == 0 || DTS == PTS`, which was a sentinel, and the two halves
// disagreed with gridDecodeTime's reading of the same sentinel in the one case
// where it mattered — see gridDecodeTime.
func (f *fragmenter) compositionOffset(gu timing.GridUnit) int64 {
	if gu.Unit.DTS == gu.Unit.PTS {
		return 0
	}
	return timing.Rescale(gu.Unit.PTS-gu.Unit.DTS, gu.Anchor.Timescale, f.spec.Timescale)
}

// leadOf is the lead of the position a unit opens: how far before d·N the sync
// sample that opens it decodes. The position's decode times are laid that much
// later, so the sample decodes at d·N, the tfdt is d·N, and the reordered
// pictures after it carry signed trun v1 composition offsets (TIME-3).
//
// On an arrival anchor that is the IDR's own PTS − DTS, because SnapToGrid pins
// the IDR's presentation time to d·N: two frames for libx264 at -bf 3, none for
// a zero-latency encoder. On an inherited timeline it is none, because
// InheritTimeline pins the fragment's decode time to d·N and those decode times
// are the encoder's, verbatim; what an IDR offset leaves there is normOf's. It
// is measured on every position rather than assumed from the SPS, and a reading
// outside [0, d) is not a lead: it is what a sample that does not reorder
// measures, or audio's first frame after d·N (TIME-4), or a unit that is not a
// sync sample and so opens nothing (loseHead).
func (f *fragmenter) leadOf(gu timing.GridUnit) int64 {
	if !gu.Unit.RandomAccess {
		return 0
	}
	trackGrid, err := gu.Grid.Track(f.spec.Timescale)
	if err != nil {
		return 0
	}
	lead := trackGrid.PresentationStart(gu.Segment) - f.gridDecodeTime(gu)
	if lead < 0 && f.shifted(gu, lead) {
		// An IDR the stage placed up to half a frame late (the cut rule, epic
		// #1254 decision 10): its position is laid that much earlier, so it
		// still decodes at d·N and normOf moves its presentation there too.
		return lead
	}
	if lead < 0 || lead >= trackGrid.SegmentDuration {
		return 0
	}
	return lead
}

// shifted reports whether ticks, an offset from d·N measured on a unit that
// opens a video position on an arrival anchor, is one the cut rule moves the
// position by: at most half a frame, either way (timing.Grid.WithinHalfFrame).
// The stage places such an IDR in the position whose boundary it is nearest,
// and an inherited timeline's positions are the encoder's, never moved.
func (f *fragmenter) shifted(gu timing.GridUnit, ticks int64) bool {
	return f.spec.Kind == paramsets.KindVideo && !f.packager.inherited &&
		gu.Grid.WithinHalfFrame(ticks, f.spec.Timescale)
}

// normOf is the other half of landing a position's first picture at d·N, for
// the anchor leadOf leaves nothing to do on: on an inherited timeline the sync
// sample that opens a position decodes at d·N already, so what can keep it off
// the grid is its own composition offset. An encoder that reorders with a
// positive IDR offset — a GPAC-style writer, whose constant edit list the door
// does not carry — presents its GOP over [d·N + o, d·(N+1) + o). Every sample's
// offset in the position is written o smaller, so the IDR presents at d·N with
// offset 0, the pictures reordered around it carry signed trun v1 offsets, and
// the position presents over exactly [d·N, d·(N+1)), which is what the manifest
// states and what a slate position beside it presents over. Decode times are the
// encoder's, verbatim.
//
// It is the user decision of 2026-09-24 on #317, and it is TIME-3 read the way
// #304 read it for every other anchor: tfdt = d·N and the first picture at d·N.
// Kept verbatim instead, every such position read as a head lost by o — a
// SegmentConcealed row, an EXTINF short by o, a manifest o early — and a slate
// seam overlapped or gapped by o.
//
// Video alone moves, and that is what the edit list it stands in for does: a
// writer that gives its IDR offset o carries an elst of o on its video track
// and none on audio, so this is its own A/V sync. An encoder with no elst meant
// its first picture o later against its audio, and is shown o earlier.
//
// Measured per position, as leadOf is, so an offset that changes at a boundary
// neither overlaps two positions' presentation nor opens a gap between them.
// Off an inherited timeline it is the cut rule's offset of an IDR up to half a
// frame off d·N (shifted), and zero otherwise. A reading outside [0, d) is not one:
// audio and a non-reordering encoder measure zero, and a unit that is not a sync
// sample opens nothing (loseHead).
func (f *fragmenter) normOf(gu timing.GridUnit) int64 {
	if !gu.Unit.RandomAccess {
		return 0
	}
	trackGrid, err := gu.Grid.Track(f.spec.Timescale)
	if err != nil {
		return 0
	}
	if !f.packager.inherited {
		// On an arrival anchor, an IDR the stage placed up to half a frame off
		// d·N, early or late (the cut rule, epic #1254 decision 10): the
		// position presents that much later or earlier, so its first picture
		// is at d·N and its timestamps are the source's (TIME-3).
		if off := f.gridPresentationTime(gu) - trackGrid.PresentationStart(gu.Segment); f.shifted(gu, off) {
			return off
		}
		return 0
	}
	norm := f.compositionOffset(gu)
	if norm < 0 || norm >= trackGrid.SegmentDuration {
		return 0
	}
	return norm
}

// noNextUnit is the nextPresentation a caller passes when no unit follows the
// held sample: the Configuration is ending, or the deadline backstop is
// completing a segment nothing else will close. It is the smallest int64 rather
// than a sentinel like -1 because a grid presentation time is signed and a
// stream anchored before the epoch may legitimately be negative.
const noNextUnit int64 = math.MinInt64

// emitHeld gives the held sample its duration and adds it to the open chunk. A
// non-positive duration means "measure it from nothing": a repeated decode time,
// or the last sample of a Configuration. Carrying the previous sample's duration
// is the only answer that neither invents a rate nor drops a frame.
//
// nextPresentation is the grid presentation time of the unit that follows this
// one in decode order, or noNextUnit when nothing does. It is a parameter rather
// than something read back off the chunk because the cut has to be decided
// against the sample that would open the *next* chunk, and that sample is not in
// this fragmenter's hands yet — it is the unit push is placing.
func (f *fragmenter) emitHeld(duration int64, nextPresentation int64) error {
	if f.spec.DerivedFrom != "" && f.segTicks > 0 {
		// A derived track's position holds one sample, so the sample lasts the
		// position: the span to the next I-frame is d, and that is what an
		// I-frames-only playlist's EXTINF states. It is taken from the grid
		// rather than from the step to the next unit because the step is only
		// d on a healthy channel — a skipped position, a lost head or a
		// Configuration ending all hand this function something else, and a
		// derived segment whose sample was a frame long would advertise d and
		// deliver a fiftieth of it.
		duration = f.segTicks
	}

	// Whether the step was measured at all, kept before the fallbacks overwrite
	// it. Only a measured step may establish the cadence and the stride below: a
	// unit whose duration was carried or invented describes no rate, and locking
	// one to the invented 1 would make every nominal step twice the remembered
	// duration — the same silence #84 is, reached through the other door.
	measured := duration > 0

	if duration <= 0 {
		duration = f.frameDuration
	}
	if duration <= 0 {
		duration = f.declaredFrame(f.held.Data)
	}
	if duration <= 0 {
		// A guard, not a rung: every codec this package wraps declares a
		// frame, and every grid a rate.
		duration = 1
	}
	// An unmeasured duration ends the position's media: every caller closes the
	// position next. A tail cut mid-reorder decodes short of where it presents
	// (#327). Cut after I, P4, B2 it decodes to three frames and presents to
	// five; cut before a GOP's last B-frames it presents to the boundary and
	// decodes one to three frames short of it. The lost pictures' slots are held
	// on screen by the pictures before them, so the lag is decode time alone:
	// the held sample decodes that much longer, the tail ends decoding where it
	// ends presenting, and a policy's run starts on both timelines at once. The
	// position then decodes to the boundary, where the next IDR decodes (TIME-3).
	// Zero wherever nothing reorders.
	lag, presented := int64(0), int64(0)
	if !measured {
		dts := int64(f.tfdt + f.chunkDuration())
		presented = dts + int64(f.held.CompositionTimeOffset) + duration
		if f.segSamples > 0 {
			presented = max(presented, f.segEnd)
		}
		lag = max(presented-dts-duration, 0)
	}
	if measured && !f.lostFrames(duration) {
		f.stepSum += duration
		f.stepCount++
	}
	if measured && f.frameDuration == 0 {
		// The first measurement is the cadence, and it stays the cadence. It is
		// deliberately the same instant framesPer is frozen at, so that the
		// classifier and the chunk stride are held to one number measured from one
		// sample rather than two that can drift apart. The sample itself still
		// carries its own measured duration — what is locked is the reference, not
		// the timeline.
		f.frameDuration = duration
	}
	if measured && f.framesPer == 0 && f.chunkTicks > 0 {
		f.framesPer = f.chunkTicks / duration
		if f.framesPer < 1 {
			// A chunk target shorter than one sample is one sample: an empty chunk
			// is not a chunk.
			f.framesPer = 1
		}
		// The fragment count a position holds follows from the frame count a
		// fragment holds, so it is frozen here rather than recomputed per
		// position: a later sample measuring a different duration would move the
		// stride under sequence numbers already written.
		chunk := f.framesPer * duration
		f.chunksPer = (f.segTicks + chunk - 1) / chunk
	}

	sample := f.held
	sample.Dur = uint32(duration + lag)
	f.held, f.holding = mp4.FullSample{}, false

	if f.openSeg != f.heldSeg {
		// The held sample belongs to a segment that is no longer open, which can
		// only happen if push closed one out of order. Reporting it beats writing
		// the sample into the wrong segment.
		return fmt.Errorf("packager: track %s: sample of segment %d arrived while segment %d is open",
			f.spec.ID, f.heldSeg, f.openSeg)
	}

	if !f.heldFilled {
		f.chunkUnits++
	}
	err := f.addSample(sample, nextPresentation)
	if lag > 0 {
		// addSample read the lag as screen time; GEN-8 measures a shortfall
		// from where the tail actually stops presenting.
		f.segEnd = presented
	}
	return err
}

// declaredFrame is one frame of this track, in its timescale, as the track
// declares it rather than as the stream measured it: what a sample lasts when
// nothing measured the track's cadence yet, which was one tick (#2678). Audio's
// is its codec's frame: AAC-LC's 1024 samples (ISO/IEC 14496-3), and 256 per
// audio block for the Dolby pair, six to an AC-3 syncframe and numblkscod's
// count, read from payload, to an E-AC-3 one (ETSI TS 102 366 E.1.2.2).
// Video's is the grid's rate and not the SPS's, which this tree never reads
// (internal/channel's describesTheSameInit). 0 when neither says.
func (f *fragmenter) declaredFrame(payload []byte) int64 {
	switch f.spec.Kind {
	case paramsets.KindVideo:
		rate := f.grid.Config().FrameRate
		if rate.Num > 0 && rate.Den > 0 {
			return f.spec.Timescale * rate.Den / rate.Num
		}
	case paramsets.KindAudio:
		_, sampleRate, _, err := paramsets.AudioCodecString(f.spec.ParamSets)
		if err != nil || sampleRate <= 0 {
			return 0
		}
		samples := int64(0)
		switch f.spec.ParamSets.Codec {
		case api.CodecAAC:
			samples = 1024
		case api.CodecAC3:
			samples = 6 * 256
		case api.CodecEAC3:
			if len(payload) > 4 {
				blocks := [...]int64{1, 2, 3, 6}[payload[4]>>4&3]
				if payload[4]>>6 == 3 { // fscod 3 is a reduced rate, always six blocks
					blocks = 6
				}
				samples = blocks * 256
			}
		}
		return samples * f.spec.Timescale / int64(sampleRate)
	}
	return 0
}

// addSample places a finished sample in the open chunk, and is the only way one
// ever enters: the held sample once its duration is known, and a concealing
// frame once the policy has supplied one (gop.go). Besides the chunk it keeps
// the two running maxima the boundary rules read — chunkEnd, which decides
// where a chunk may be cut, and segEnd, which is what GEN-8 measures a
// shortfall against — and the payload a pad would continue.
func (f *fragmenter) addSample(sample mp4.FullSample, nextPresentation int64) error {
	sample.DecodeTime = f.tfdt + f.chunkDuration()
	end := int64(sample.DecodeTime) + int64(sample.CompositionTimeOffset) + int64(sample.Dur)
	if len(f.chunk) == 0 || end > f.chunkEnd {
		f.chunkEnd = end
	}
	if f.segSamples == 0 || end > f.segEnd {
		f.segEnd = end
	}
	start := int64(sample.DecodeTime) + int64(sample.CompositionTimeOffset)
	if f.segSamples == 0 || start < f.segStart {
		f.segStart = start
	}
	if f.segSamples == 0 || start > f.latestStart {
		f.latestStart, f.latestPayload = start, sample.Data
	}
	f.chunk = append(f.chunk, sample)
	f.lastDur = int64(sample.Dur)
	f.segSamples++
	f.lastPayload = sample.Data

	if f.framesPer > 0 && int64(len(f.chunk)) >= f.framesPer && f.cutsCleanlyBefore(nextPresentation) {
		return f.flushChunk()
	}
	return nil
}

// cutsCleanlyBefore reports whether the open chunk can be cut before a sample
// that presents at nextPresentation — that is, whether everything already in the
// chunk has finished presenting by then.
//
// This is the frame-count target's one qualifier, and it exists because a chunk
// is a presentation interval and a frame count is a decode-order quantity. With
// picture reordering the two disagree: sample 12 in decode order can present
// before sample 11 does, so cutting on the count alone puts two fragments in one
// segment whose presentation ranges *overlap*. Nothing about that is visible in
// a tfdt, a duration or a frame count — every one of those stays exact — which is
// why it survived four phases of goldens over a `-bf 0` capture.
//
// What found it was Apple's mediastreamvalidator, which measures a segment's
// presentation duration as the sum of its fragments' presentation spans and
// derives a frame rate from it. Overlapping fragments make that sum larger than
// the segment, so 50 frames in two seconds measured as 21.6 to 25 fps depending
// on where the reorder groups happened to fall — a "framerate change without
// discontinuity tag" on half the segments of a live run, errorStatusCode -50041,
// MUST fix. The frame rate never changed; the arithmetic over overlapping
// fragments did.
//
// Two shapes were rejected. Cutting on presentation time rather than on a frame
// count would make the boundary depend on which samples happened to arrive,
// which is exactly the wall-clock dependence HA-4 forbids — two nodes must cut
// the same chunks. Normalising each fragment's composition offsets so that its
// tfdt is its own earliest presentation time would move decode times fragment by
// fragment, and the tfdt was never the defect here: GPAC's chunked output
// (`cdur=0.5`) has the same overlap in milder form. The chunk boundary was, so
// this is one place where being right costs a little more than the oracle
// spends. (What a *segment's* tfdt is, is openSegment's: d·N, TIME-3.)
//
// The cost is that a chunk can run past its frame target — never past its
// segment, because closeSegment flushes whatever is left — by however deep the
// encoder's reordering is. That is a frame or two at the reorder depths a
// contribution feed uses, and it is paid only by streams that reorder: with
// PTS == DTS the condition is true at every sample and the chunking is
// bit-identical to what it was.
func (f *fragmenter) cutsCleanlyBefore(nextPresentation int64) bool {
	if nextPresentation == noNextUnit {
		return true
	}
	return nextPresentation >= f.chunkEnd
}

// chunkDuration is the accumulated duration of the samples already in the chunk,
// which is what the next sample's decode time is offset by within the fragment.
func (f *fragmenter) chunkDuration() uint64 {
	var total uint64
	for _, sample := range f.chunk {
		total += uint64(sample.Dur)
	}
	return total
}

// openSegment begins segment N: the writer opens it, and the fragment's tfdt is the
// decode time of the sample that opens it.
//
// For video that is the grid presentation start d·N exactly, which is what TIME-3
// asks for — an IDR lands on every boundary, and a reordered position's decode
// times are laid its lead later (leadOf), so the IDR decodes where it presents and
// the first sample's decode time *is* d·N. For audio the two do not meet: a 2 s
// segment at 48 kHz is 93.75 AAC frames, and samples are assigned to segments by
// their own time, so segment N's first frame decodes up to one frame — 1023 ticks,
// 21 ms — after d·N. Declaring d·N flat would make the manifest's segment start and
// the media's disagree by that much, every segment, and it is not a drift that
// accumulates (94/94/94/93 frames is exactly 8 s over four segments) but it is
// exactly the relation DASH-IF cross-checks: tfdt(N+1) must equal tfdt(N) plus the
// sample durations between them. Taking the real decode time makes that identity
// hold by construction.
//
// The bound is checked on the presentation time and not on the decode time, because
// presentation time is what assigned the unit to this segment in the first place
// (TIME-1: segment N covers presentation time [d·N, d·(N+1))) — and with reordering
// a sample's decode time legitimately differs from its presentation time, which is
// what the composition offsets exist to express.
//
// The bound is one segment wide, not one sample duration. A first sample more than a
// frame past the boundary means the segment is missing its opening frames, and what
// to do about that is the missing-span decision rather than this function's to
// pre-empt — but a sample that presents outside the segment it was assigned to is an
// anchoring error, and failing by name beats shipping a segment whose tfdt says it
// belongs somewhere else (TIME-1).
//
// That deferral had exactly one measured instance, and it turned out not to be this
// function's to answer after all. At an encoder restart the first AAC frame of the
// resumed stream leads the IDR ADR-0002 snaps the anchor from, so it mapped into the
// grid cell *below* the new Interval — a cell the outage had already emptied — and
// this function opened it and wrote 21 ms of media into a two-second position. What
// a player saw was a 420-byte segment carrying one sample, advertised as
// #EXTINF:2.000 and unmarked, on the old side of EXT-X-DISCONTINUITY; hls.js fetched
// it once and never requested that rendition again, permanently, in four runs of
// four. The bytes were legal and correctly numbered and the playlist was faithful to
// the grid: the placement was the defect, and internal/timing's place now drops a
// unit that maps before the instant its own Interval opened.
//
// The other road to it — a track that loses the head of a cell to datagram loss and
// opens its segment late by however much it lost — was measured next, by #70: a
// 500 ms flap took every boundary IDR, each position opened at .48 on a P-frame with
// eleven undecodable frames ahead of the slate's IDR, and both players stalled on the
// hole at every boundary. It, too, is not this function's to answer: push never
// reaches here with a non-sync video unit for a new position, because a lost head is
// damage from the position's start and loseHead (gop.go) takes it — nothing is
// opened on it, or under splice the segment is opened *here* with firstDTS at d·N
// and the generator covers the whole of it. What this function still sees late is
// audio's sub-frame offset, inside the bound above.
func (f *fragmenter) openSegment(gu timing.GridUnit, firstDTS int64) error {
	seg := gu.Segment

	trackGrid, err := gu.Grid.Track(f.spec.Timescale)
	if err != nil {
		return fmt.Errorf("packager: placing segment %d of %s: %w", seg, f.spec.ID, err)
	}

	start := trackGrid.PresentationStart(seg)
	if pts := f.gridPresentationTime(gu) - f.normOf(gu); pts < start || pts >= start+trackGrid.SegmentDuration {
		return fmt.Errorf(
			"packager: track %s: segment %d's first sample presents at %d, outside [%d, %d) (TIME-1)",
			f.spec.ID, seg, pts, start, start+trackGrid.SegmentDuration)
	}

	writer, err := f.packager.writer.BeginSegment(f.spec.ID, seg)
	if err != nil {
		return fmt.Errorf("packager: opening segment %d of %s: %w", seg, f.spec.ID, err)
	}

	f.writer, f.openSeg, f.wroteStyp = writer, seg, false
	f.segTicks = trackGrid.SegmentDuration
	f.frag = 0
	f.tfdt = uint64(firstDTS)
	f.segTFDT, f.segAnchor, f.enteredBy, f.segReanchored = firstDTS, gu.Anchor, f.lastDur, false
	f.prft = producerReference(gu.Grid.Config().AvailabilityStart, f.tfdt, uint64(trackGrid.Timescale))
	f.resetChunk()
	f.segEnd, f.segStart, f.segSamples, f.lastPayload, f.latestPayload, f.concealed = 0, 0, 0, nil, nil, nil
	f.damagedSeg = noSegment

	// An open missing span is deliberately *not* closed here. A unit reaching
	// this point is the track attempting again, which is not the same fact as
	// the track producing again: these bytes can still be refused, and a
	// refusal after a close would have closed the span at a position that is
	// itself missing. See closeSegment, which closes the span once a segment
	// has actually completed.
	return nil
}

// closeSegment flushes the tail chunk and completes the segment. Completing is
// idempotent in the store, so a close that races a Configuration teardown is safe
// to reach twice. next is the decode time the next position opens at, when the
// unit opening it is what closes this one, and noNextUnit otherwise (conceal).
func (f *fragmenter) closeSegment(next int64) error {
	if f.writer == nil {
		f.openSeg = noSegment
		return nil
	}

	// GEN-8's decision point: whatever the policy covers a shortfall with is
	// added before the tail chunk is flushed, so a concealed position leaves
	// this function as one segment rather than as a segment and an afterthought.
	if err := f.conceal(next); err != nil {
		return err
	}
	if f.segSamples == 0 {
		// Nothing was ever laid in this position: a lost head the generator then
		// declined to cover (#70). The writer's BeginSegment created nothing in
		// the store and completing nothing is ErrNotFound, so the position is
		// released unpublished, and expected is left where it is so the backstop
		// or the next completion judges it missing like any position that never
		// opened.
		f.writer, f.openSeg, f.wroteStyp = nil, noSegment, false
		return nil
	}
	if len(f.chunk) > 0 {
		if err := f.flushChunk(); err != nil {
			return err
		}
	}
	if err := f.writer.Complete(); err != nil {
		return fmt.Errorf("packager: completing segment %d of %s: %w", f.openSeg, f.spec.ID, err)
	}
	f.checkCompleted()
	if err := f.recordConcealed(); err != nil {
		return err
	}

	if report := f.reporter(); report != nil {
		report.SegmentProduced(f.spec.ID, f.openSeg, f.packager.clk.Now())
	}

	// A completed segment is the only honest close for a missing span: it is
	// the first position since the outage that a client can actually fetch.
	// The recorded extent is [missingFrom, openSeg) — every position up to but
	// not including this one — which is also the one place the true extent can
	// exceed whatever CheckDeadlines last resolved, if a poll was slow to catch
	// up before the track recovered. Nothing renders past a closed span's own
	// recorded To once this lands (see internal/hls and internal/dash's
	// live-edge extension, which only applies while a span's From has no
	// second, closing row yet).
	//
	// Closing on the attempt instead of on the completion is the defect a live
	// encoder restart found: a segment that begins and is then refused closed
	// the span at its own number, leaving itself and every later position until
	// real recovery listed, absent and unmarked — which is fatal to hls.js when
	// there is no other rendition to switch to.
	//
	// The positions a completion jumped over were recorded as a span when this
	// position opened (see push), so what is left here is the closing row —
	// the second of the two, which amends the span with its final extent
	// (timing.MissingSegments). Both rows are needed: a span with one row is
	// read by every renderer as still growing, and a span that opened and
	// closed in one breath stated once would have both documents extending it
	// over the very positions this completion wrote.
	if f.missingFrom != noSegment && f.openSeg > f.missingFrom {
		if err := f.recordMissingSpan(f.openSeg, f.packager.clk.Now()); err != nil {
			return err
		}
		f.missingFrom = noSegment
	}

	// A completed segment resolves its own position, so the backstop must never
	// judge it again. expected is otherwise advanced only inside CheckDeadlines,
	// which means one firing — a genuine outage, or a poll that lands in the
	// instant between one segment closing and the next opening — pins it there
	// while the live edge walks away. Every later poll then finds a position
	// whose deadline passed long ago, marks it missing, and advances by one:
	// a latch, not a transient, and one that marks segments the store holds
	// complete and the origin serves 200. Measured live on a healthy channel:
	// 82 spans in five minutes, each exactly one position wide and each exactly
	// two positions behind the live edge, over an audio track whose every marked
	// position returned a full segment.
	//
	// Only forward: a completion resolves its own position and must not
	// un-resolve a later one the backstop has already judged, which is what
	// keeps closeMissingSpan's final extent honest.
	if f.openSeg+1 > f.expected {
		f.expected = f.openSeg + 1
	}

	f.writer, f.openSeg, f.wroteStyp = nil, noSegment, false
	f.resetChunk()
	// The segment-level maxima are deliberately not cleared here: openSegment
	// clears them and is the only way a sample ever reaches a segment, so a
	// second clear on this path is one a reader has to reason about twice and
	// no test can ever see.
	return nil
}

// flushChunk encodes the accumulated samples as one moof plus mdat and appends
// them, which makes them readable at the live edge immediately (OUT-7, PKG-2).
func (f *fragmenter) flushChunk() error {
	if len(f.chunk) == 0 || f.writer == nil {
		return nil
	}

	fragment, err := mp4.CreateFragment(f.sequenceNumber(), defaultTrackID)
	if err != nil {
		return fmt.Errorf("packager: creating a fragment for %s: %w", f.spec.ID, err)
	}
	// The payloads become the mdat's data parts as they are rather than being
	// copied into it. The chunk holds them until the fragment is encoded below.
	fragment.AddFullSamples(f.chunk)

	var styp *mp4.StypBox
	if !f.wroteStyp {
		// styp opens the segment, once. A styp per chunk would make every chunk
		// look like a segment to a parser that resynchronizes on one.
		//
		// It is written before the rest of the segment exists, so its brands are
		// derived from the first fragment. That is the whole segment's answer:
		// every fragment is built the same way, so the DASH Simple format (msdh)
		// holds for all of them or none, and cmfr depends only on the first
		// sample. A position always opens on a sync sample (loseHead), which is
		// what makes it a CMAF segment starting with a CMAF fragment and chunk.
		// lmsg is never set, since a live track has no last segment.
		first := mp4.MediaSegment{Fragments: []*mp4.Fragment{fragment}}
		styp = first.GenerateStyp(mp4.StypOptions{CMAF: true})
	}

	// The chunk is encoded in one pass into a buffer sized for it first. A
	// writer does not keep what it is appended (api.SegmentWriter.Append), so
	// the same buffer serves every chunk of the track.
	size := fragment.Size()
	if styp != nil {
		size += styp.Size() + f.prft.Size()
	}
	f.encoded = slices.Grow(f.encoded[:0], int(size))[:size]
	sw := bits.NewFixedSliceWriterFromSlice(f.encoded)
	if styp != nil {
		if err := styp.EncodeSW(sw); err != nil {
			return fmt.Errorf("packager: encoding styp for %s: %w", f.spec.ID, err)
		}
		if err := f.prft.EncodeSW(sw); err != nil {
			return fmt.Errorf("packager: encoding prft for %s: %w", f.spec.ID, err)
		}
		f.wroteStyp = true
	}
	if err := fragment.EncodeSW(sw); err != nil {
		return fmt.Errorf("packager: encoding a fragment for %s: %w", f.spec.ID, err)
	}
	if err := sw.AccError(); err != nil {
		return fmt.Errorf("packager: encoding a fragment for %s: %w", f.spec.ID, err)
	}

	if err := f.writer.Append(sw.Bytes()); err != nil {
		return fmt.Errorf("packager: appending a chunk of segment %d of %s: %w",
			f.openSeg, f.spec.ID, err)
	}

	f.tfdt += f.chunkDuration()
	f.frag++
	f.resetChunk()
	return nil
}

// producerReference is the prft a segment opening at tfdt carries: version 1 (a
// 64-bit media_time, as tfdt is), flags 0, the fragment's own track, media_time
// tfdt, and NTP availabilityStartTime + tfdt. Both halves are the grid's, so two
// nodes cutting the same position write the same box, and nothing here reads a
// clock: a prft stamped from Now would differ between them by however far their
// clocks and schedules do.
//
// The NTP timestamp is summed in integers rather than through mp4.NewNTP64's
// float64, which at today's epoch resolves about a quarter of a microsecond: the
// whole seconds add exactly, and the two sub-second parts, availabilityStartTime's
// nanoseconds and tfdt's remainder of a second, are put over their common
// denominator before the one floor to 2^-32 s.
func producerReference(ast time.Time, tfdt, timescale uint64) *mp4.PrftBox {
	const nanosPerSecond = uint64(time.Second)
	seconds := uint64(ast.Unix()) + mp4.NTPEpochOffset + tfdt/timescale
	sub := uint64(ast.Nanosecond())*timescale + tfdt%timescale*nanosPerSecond
	hi, lo := mathbits.Mul64(sub, 1<<32)
	fraction, _ := mathbits.Div64(hi, lo, nanosPerSecond*timescale)
	ntp := mp4.NTP64((seconds+fraction>>32)<<32 | fraction&math.MaxUint32)
	return mp4.CreatePrftBox(1, 0, defaultTrackID, ntp, tfdt)
}

// resetChunk empties the open chunk and keeps its storage for the next one. The
// samples are cleared first, so that a slot nothing reads does not keep the
// payload it referenced alive.
func (f *fragmenter) resetChunk() {
	clear(f.chunk)
	f.chunk, f.chunkEnd, f.chunkUnits = f.chunk[:0], 0, 0
}

// sequenceNumber is the mfhd sequence_number of the fragment about to be
// written: a function of where its segment sits on the wall-clock grid and of
// which fragment of that segment it is, and of nothing else.
//
// A running counter — what this was — makes the field a function of how many
// fragments this fragmenter has already emitted, so two nodes producing the same
// position emit different bytes and byte-identity fails at the CMAF wrapper
// however exactly the media path agrees (PKG-15, HA-8). It is the same fact
// ARC-3 needs from the other side: a position regenerated from the timeline over
// an empty store is the position that was served live, and "except for four
// bytes per fragment" is not a regeneration invariant, it is a caveat on one.
//
// Laying the numbers out on a stride of chunksPer per position gives the same
// position the same numbers on any node, at any uptime, after any restart, while
// leaving them increasing across the track the way ISO/IEC 14496-12 asks a
// fragment sequence number to be. The stride is what makes those two properties
// one thing rather than a trade: chunksPer bounds the fragments a position can
// hold, so a position's numbers never reach the next position's.
//
// # The stride is a prediction, and the modulo is what happens when it is wrong
//
// chunksPer is frozen from the first sample duration this track measured (see
// emitHeld), because a stride that moved would move the numbering under fragments
// already written. So it is a claim about the future: this position holds at most
// framesPer·chunksPer samples. At the default grid that is 60 against a nominal
// 50 — twenty per cent of headroom, which no jitter reaches and which a genuine
// frame-rate change would blow through. Such a change is supposed to be
// unreachable from here, because the rate is in the SPS VUI and a new parameter
// set opens a new Configuration with a new fragmenter; "supposed to be" is the
// part this line does not rely on.
//
// The index is therefore reduced into the position's own block rather than
// trusted to stay inside it. Both outcomes are wrong and they are not equally
// wrong: a number repeated inside one segment is a defect a client meets while
// reading one fragment run, and a number that reached into the next position is
// two *different* segments claiming the same fragment — which is the collision
// the whole layout exists to make impossible, and the one an assembler has no way
// to see. Containing it costs one operator and no headroom, so the layout keeps
// the property it advertises even where the prediction under it does not hold.
//
// It is deliberately not an error. Refusing the fragment would take a channel off
// air over a metadata field nothing in the segment depends on, which is the trade
// ADR-0012 answers in the other direction everywhere else in this tree.
//
// The field is 32 bits and a grid position is a wall-clock one — 2 s positions
// counted from 1970 are past 8·10^8 already — so the layout rolls over, and it
// is the position that is reduced rather than the product. That is what keeps the
// numbers inside one segment increasing: reducing the product instead would put
// the rollover wherever the multiplication happened to land, which is between two
// chunks of one segment once per period.
func (f *fragmenter) sequenceNumber() uint32 {
	stride := f.chunksPer
	if stride < 1 {
		// No fragment has been measured yet, which is a position holding its
		// whole media in one fragment. One per position is the honest stride.
		stride = 1
	}
	positions := int64(math.MaxUint32) / stride
	// Grid positions are signed: a stream anchored before the availability start
	// legitimately sits below zero, and Go's % keeps that sign.
	position := ((f.openSeg % positions) + positions) % positions
	return uint32(position*stride+f.frag%stride) + 1
}

// defaultTrackID is the mp4 track ID every init segment's single trak carries.
// One track per init is what makes the two protocols share segment URLs: a
// multi-track fragment would tie a rendition's bytes to the ladder it shipped in
// (PKG-3).
const defaultTrackID uint32 = 1

// sampleFlags marks a unit as a sync sample or not, which is what a player's seek
// and a segment's startsWithSAP both read.
func sampleFlags(u api.MediaUnit) uint32 {
	if u.RandomAccess {
		return mp4.SyncSampleFlags
	}
	return mp4.NonSyncSampleFlags
}
