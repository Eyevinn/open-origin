package packager

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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
// and never from wall time, so two nodes cut the same chunks (HA-4). And a segment's
// tfdt is the decode time of the sample that opens it, which for a GOP-aligned video
// track is the grid presentation start d·N by construction (TIME-3) and for audio is
// the first frame at or after it (TIME-4) — see openSegment for why taking the real
// value rather than declaring d·N is what keeps tfdt(N+1) equal to tfdt(N) plus the
// durations between them.

// Reporter is the slice of monitoring the packager needs: that a segment reached
// the store, and when.
//
// It is declared here rather than imported from internal/monitor because
// internal/monitor reads the hub's channel snapshots and internal/hub builds this
// package's stages — importing it would close a cycle. Declaring the consumer's
// half of the interface is also what keeps the dependency honest: the packager
// needs one method, so it asks for one.
type Reporter interface {
	// SegmentProduced reports that a track's segment is complete in the store.
	SegmentProduced(track api.TrackID, seg int64, at time.Time)

	// SegmentRefused reports a segment the archive would not take because the
	// unit that opened it contradicts what the key already holds. It is the
	// counter that keeps dropping honest: without it a corrupt input degrades
	// silently, which is worse than the restart this replaced.
	SegmentRefused(track api.TrackID, seg int64, cause error)
}

// Options are the packager's dependencies.
type Options struct {
	// Writer is where segments land. The packager talks only to the writer: the
	// writer decides protocol shape and internal/store decides keys and tiers.
	Writer api.OutputWriter

	// Tracks is the Configuration's track set. The packager holds one fragmenter
	// per entry and nothing that spans them.
	Tracks []TrackSpec

	// Clock stamps the instant a segment completed, for the freshness SLI. It is
	// a Clock rather than a Scheduler because nothing here waits — the deadline
	// backstop that would need a Scheduler is not in this phase.
	Clock timing.Clock

	// Report receives the segment-production SLI. Nil means nothing is reported,
	// which is what a box-level golden test wants.
	Report Reporter
}

// Packager turns placed units into Conditioned CMAF and hands the bytes to the
// writer. It is one Configuration's worth of state: the generation that built it
// closes it, and a Configuration boundary builds a new one rather than teaching
// this one about two grids (ADR-0004).
type Packager struct {
	writer api.OutputWriter
	clk    timing.Clock
	report Reporter

	tracks map[api.TrackID]*fragmenter
	order  []api.TrackID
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

	p := &Packager{
		writer: o.Writer,
		clk:    o.Clock,
		report: o.Report,
		tracks: make(map[api.TrackID]*fragmenter, len(o.Tracks)),
	}
	for _, spec := range o.Tracks {
		if _, duplicate := p.tracks[spec.ID]; duplicate {
			return nil, fmt.Errorf("packager: track %s is declared twice", spec.ID)
		}
		p.tracks[spec.ID] = &fragmenter{
			spec: spec, packager: p, openSeg: noSegment, refusedSeg: noSegment,
		}
		p.order = append(p.order, spec.ID)
	}
	slices.Sort(p.order)
	return p, nil
}

// Tracks lists the Configuration's tracks in a stable order.
func (p *Packager) Tracks() []api.TrackID { return slices.Clone(p.order) }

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
	return track.push(gu)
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

// noSegment is the open-segment sentinel. It is not zero because segment 0 is a
// real grid position — the first two seconds of 1 January 1970.
const noSegment int64 = -1

// fragmenter is one track's segment and chunk state.
type fragmenter struct {
	spec     TrackSpec
	packager *Packager

	openSeg int64
	// refusedSeg is the segment the archive would not take. Units keep arriving
	// for it after the refusal — a segment is many units — and retrying the open
	// for each one would re-report a fact already reported and ask the store the
	// same question it has already answered.
	refusedSeg int64
	writer     api.SegmentWriter
	wroteStyp  bool
	tfdt       uint64
	sequence   uint32

	// chunk holds the samples of the fragment being accumulated. A fragment is
	// flushed when it reaches framesPerChunk samples, so one moof plus mdat is
	// one chunk and never one whole segment (PKG-2).
	chunk []mp4.FullSample

	// held is the sample whose duration is not yet known. A sample's duration is
	// the step to the next sample's decode time, so exactly one sample is always
	// outstanding — and holding it is what makes the durations exact instead of a
	// nominal rate applied to every frame.
	held    *mp4.FullSample
	heldSeg int64
	heldDTS int64
	holding bool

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

	// lastDuration is the most recent measured sample duration. It is the only
	// fallback this file has, and it is used in exactly two places where no
	// following timestamp exists to difference against: a Configuration's last
	// sample, and a repeated decode time that measures as zero.
	lastDuration int64
}

// push is the whole segment and chunk state machine.
func (f *fragmenter) push(gu timing.GridUnit) error {
	if f.refusedSeg == gu.Segment {
		// Still inside the span the archive refused. Dropping the rest of it is
		// the decision already taken, not a new one.
		return nil
	}

	dts := f.gridDecodeTime(gu)

	if f.chunkTicks == 0 {
		f.chunkTicks = timing.TicksIn(gu.Grid.ChunkDuration(), f.spec.Timescale)
	}

	// The held sample's duration is now known: it is the step to this unit.
	if f.holding {
		open := f.openSeg
		if err := f.emitHeld(dts - f.heldDTS); err != nil {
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
		open := f.openSeg
		if err := f.closeSegment(); err != nil {
			if !archiveRefused(err) {
				return err
			}
			f.abandon(open, err)
			if f.refusedSeg == gu.Segment {
				return nil
			}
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
	}

	sample := mp4.FullSample{
		Sample: mp4.Sample{
			Flags:                 sampleFlags(gu.Unit),
			Size:                  uint32(len(gu.Unit.Payload)),
			CompositionTimeOffset: int32(f.compositionOffset(gu)),
		},
		Data: slices.Clone(gu.Unit.Payload),
	}
	f.held, f.heldSeg, f.heldDTS, f.holding = &sample, gu.Segment, dts, true
	return nil
}

// close flushes the outstanding sample on its nominal duration and completes the
// open segment.
func (f *fragmenter) close() error {
	if f.holding && f.held != nil {
		open := f.openSeg
		if err := f.emitHeld(0); err != nil {
			if !archiveRefused(err) {
				return err
			}
			f.abandon(open, err)
			return nil
		}
	}
	open := f.openSeg
	if err := f.closeSegment(); err != nil {
		if !archiveRefused(err) {
			return err
		}
		f.abandon(open, err)
	}
	return nil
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
	f.chunk, f.held, f.holding = nil, nil, false
	f.refusedSeg = seg

	if f.packager.report != nil {
		f.packager.report.SegmentRefused(f.spec.ID, seg, cause)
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
// A unit with no DTS of its own decodes when it presents, which is every audio frame
// and every video frame of a stream with no reordering.
func (f *fragmenter) gridDecodeTime(gu timing.GridUnit) int64 {
	dts := gu.Unit.DTS
	if dts == 0 {
		dts = gu.Unit.PTS
	}
	return gu.Anchor.GridTime(gu.Grid, dts, f.spec.Timescale)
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
func (f *fragmenter) compositionOffset(gu timing.GridUnit) int64 {
	if gu.Unit.DTS == 0 || gu.Unit.DTS == gu.Unit.PTS {
		return 0
	}
	return timing.Rescale(gu.Unit.PTS-gu.Unit.DTS, gu.Anchor.Timescale, f.spec.Timescale)
}

// emitHeld gives the held sample its duration and adds it to the open chunk. A
// non-positive duration means "measure it from nothing": a repeated decode time,
// or the last sample of a Configuration. Carrying the previous sample's duration
// is the only answer that neither invents a rate nor drops a frame.
func (f *fragmenter) emitHeld(duration int64) error {
	if duration <= 0 {
		duration = f.lastDuration
	}
	if duration <= 0 {
		duration = 1
	}
	f.lastDuration = duration
	if f.framesPer == 0 && f.chunkTicks > 0 {
		f.framesPer = f.chunkTicks / duration
		if f.framesPer < 1 {
			// A chunk target shorter than one sample is one sample: an empty chunk
			// is not a chunk.
			f.framesPer = 1
		}
	}

	sample := *f.held
	sample.Dur = uint32(duration)
	f.held, f.holding = nil, false

	if f.openSeg != f.heldSeg {
		// The held sample belongs to a segment that is no longer open, which can
		// only happen if push closed one out of order. Reporting it beats writing
		// the sample into the wrong segment.
		return fmt.Errorf("packager: track %s: sample of segment %d arrived while segment %d is open",
			f.spec.ID, f.heldSeg, f.openSeg)
	}

	sample.DecodeTime = f.tfdt + f.chunkDuration()
	f.chunk = append(f.chunk, sample)

	if f.framesPer > 0 && int64(len(f.chunk)) >= f.framesPer {
		return f.flushChunk()
	}
	return nil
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
// asks for — an IDR lands on every boundary, so the first sample's decode time *is*
// d·N and there is nothing to choose between. For audio the two do not meet: a 2 s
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
// (ADR-0002) — and with reordering a sample's decode time legitimately precedes its
// segment's start, which is what the composition offsets exist to express.
//
// The bound is one segment wide, not one sample duration. A first sample more than a
// frame past the boundary means the segment is missing its opening frames, and what
// to do about that is the missing-span decision rather than this function's to
// pre-empt — but a sample that presents outside the segment it was assigned to is an
// anchoring error, and failing by name beats shipping a segment whose tfdt says it
// belongs somewhere else (TIME-4).
func (f *fragmenter) openSegment(gu timing.GridUnit, firstDTS int64) error {
	seg := gu.Segment

	trackGrid, err := gu.Grid.Track(f.spec.Timescale)
	if err != nil {
		return fmt.Errorf("packager: placing segment %d of %s: %w", seg, f.spec.ID, err)
	}

	start := trackGrid.PresentationStart(seg)
	if pts := f.gridPresentationTime(gu); pts < start || pts >= start+trackGrid.SegmentDuration {
		return fmt.Errorf(
			"packager: track %s: segment %d's first sample presents at %d, outside [%d, %d) (TIME-4)",
			f.spec.ID, seg, pts, start, start+trackGrid.SegmentDuration)
	}

	writer, err := f.packager.writer.BeginSegment(f.spec.ID, seg)
	if err != nil {
		return fmt.Errorf("packager: opening segment %d of %s: %w", seg, f.spec.ID, err)
	}

	f.writer, f.openSeg, f.wroteStyp = writer, seg, false
	f.tfdt = uint64(firstDTS)
	f.chunk = nil
	return nil
}

// closeSegment flushes the tail chunk and completes the segment. Completing is
// idempotent in the store, so a close that races a Configuration teardown is safe
// to reach twice.
func (f *fragmenter) closeSegment() error {
	if f.writer == nil {
		f.openSeg = noSegment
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

	if f.packager.report != nil {
		f.packager.report.SegmentProduced(f.spec.ID, f.openSeg, f.packager.clk.Now())
	}

	f.writer, f.openSeg, f.wroteStyp = nil, noSegment, false
	f.chunk = nil
	return nil
}

// flushChunk encodes the accumulated samples as one moof plus mdat and appends
// them, which makes them readable at the live edge immediately (OUT-7, PKG-2).
func (f *fragmenter) flushChunk() error {
	if len(f.chunk) == 0 || f.writer == nil {
		return nil
	}

	f.sequence++
	fragment, err := mp4.CreateFragment(f.sequence, defaultTrackID)
	if err != nil {
		return fmt.Errorf("packager: creating a fragment for %s: %w", f.spec.ID, err)
	}
	for _, sample := range f.chunk {
		fragment.AddFullSample(sample)
	}

	var out bytes.Buffer
	if !f.wroteStyp {
		// styp opens the segment, once. A styp per chunk would make every chunk
		// look like a segment to a parser that resynchronizes on one.
		if err := mp4.CreateStyp().Encode(&out); err != nil {
			return fmt.Errorf("packager: encoding styp for %s: %w", f.spec.ID, err)
		}
		f.wroteStyp = true
	}
	if err := fragment.Encode(&out); err != nil {
		return fmt.Errorf("packager: encoding a fragment for %s: %w", f.spec.ID, err)
	}

	if err := f.writer.Append(out.Bytes()); err != nil {
		return fmt.Errorf("packager: appending a chunk of segment %d of %s: %w",
			f.openSeg, f.spec.ID, err)
	}

	f.tfdt += f.chunkDuration()
	f.chunk = nil
	return nil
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
