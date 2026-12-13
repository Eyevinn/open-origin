package channel

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// GEN-4 is the join wave 1 left open: loss.go decides which tracks the generator
// feeds, internal/slate produces what fills them, and this file is the thing that
// puts the second producer's units into the same sink the ingest's go through.
//
// AD-1 in one sentence: a filled track's units are api.MediaUnits carrying the
// live Configuration's parameter sets and the grid's own timestamps, handed to
// the packager by the same deliver call an ingested unit reaches it by. Nothing
// below this file learns that filler exists — so "unbroken segment numbering, one
// byte-identical init, no EXT-X-GAP, no hole in the DASH timeline" is a property
// of where the switch was put rather than four features to build and four more
// conformance surfaces to hold down. A filler branch inside internal/packager was
// the alternative, and it doubles every one of them for nothing.
//
// # Where slate lands, and why it needs no anchor
//
// internal/slate lays frame k of segment N at N·stride + k·frameDuration, in the
// track's own timescale — grid time already. So the anchor those units travel
// under is the identity map: PTS 0 pinned to the grid's origin, in that track's
// timescale. That is not a shortcut around internal/timing. An anchor exists to
// map an encoder's arbitrary clock onto the grid (TIME-1, ADR-0002), and a
// producer that counts in grid time has no such clock to map; the identity is the
// honest statement of that, and it is the one internal/slate's own tests already
// place their units under.
//
// It is also why a fill never opens an Interval. An Interval is a run under one
// PTS-to-grid map, its boundary is a re-anchor, and slate is the absence of a map
// to break. The Interval that matters is the one *recovery* opens: real media
// comes back on the encoder's own clock, the anchoring stage classifies the jump
// as a break (ADR-0008), and reanchor opens the next Interval through exactly the
// TIME-8/DEMUX-10 path it opened one through before this file existed.
// availabilityStartTime cannot move across any of it, because the grid is the
// writer's and a fill never builds a writer.
//
// # The cadence, and why a slate channel is fresh
//
// Filling runs on the tick that already carries presence's silence clause and the
// packager's deadline backstop (AD-4) — twice per segment, on the injected clock,
// with no timer and no goroutine of its own. Each pass fills every position from
// where the track's media stopped up to the position the clock is in, so the
// position before the current one is completed within half a segment of its own
// end. That is what keeps segment_freshness_seconds under d for a track nothing
// is arriving on: a slate channel is fresh because it is producing, and the SLI
// says so rather than having to be excused.
//
// It runs *before* CheckDeadlines on that tick, which is the whole of the
// no-hole property. The backstop gives a position d of lateness plus ADR-0002's
// snap residual before it gives up on it, and the schema defaults the loss
// timeout to two segments — so the positions lost while GEN-7 was deciding are
// still writable when the decision lands, and the fill takes them rather than
// leaving the renderers a gap to advertise. The two numbers agree at the default
// without either file importing the other's, and fillFrom below is where the
// disagreement is bounded when an operator moves one of them.
//
// # Live wins the slot
//
// A position the ingest already produced is never generated for. That is the
// whole of "live is preferred": the decision is made once per grid position, at
// the moment the position would be filled, and a generated unit for a position
// media already reached is discarded there and then rather than queued behind it.
// It is reachable in ordinary operation and not only in theory — the hysteresis
// keeps a track filled for a window after its media returns, and every position
// inside that window is one both producers can serve.
//
// # And the slot the fill won stays won
//
// The other half, which the rig reaches on most recoveries (#79). The fill writes the
// position the clock is in, on the tick, and the returning feed's media for a
// position arrives after the clock entered it — later by ADR-0002's snap residual
// plus the pipeline, up to a whole d — so there is usually a position the fill got
// to first, but not always: a return that re-anchors on a boundary before the
// fill's tick owns that position, and none of its video comes back into a
// position the fill wrote (#913). Its media that presents ahead of the first
// IDR, an audio frame (#933), can still land in the fill's last position. Where
// the fill did get to a unit's position first, the position is the fill's:
// push drops the media the feed brings back for it (slateState.generated) and
// counts it on the sink edge, and the live run begins at the first position the
// fill did not reach. internal/store's filler.go states the rule the archive is
// built on: a position is never half filler. And from the feed's first returning
// unit the tick stops running ahead of it — fillTracks does not fill a track whose
// real run is in progress — so the boundary is one or two positions rather than
// the whole hysteresis window, with fillToMeet covering whatever the feed skips.
//
// # A fill outlives the Configuration it opened under
//
// The detector and the cursors below hang off the Sink and not off the
// generation, because an outage is not a Configuration. An encoder that dies and
// comes back in a new format interrupts a fill with a reconfiguration: the old
// Configuration closes at the boundary (its trailing position answered by
// gopPolicy, ADR-0008's 2026-11-18 note), the new one opens, and the same
// outage is still the reason the channel is on slate. A fill scoped to the
// generation would end there and re-open one tick later, which is two timeline
// spans, two state transitions and a visible re-init for a channel whose input
// never came back. What *is* scoped to the Configuration is the filler span's
// rows: FillerOpened carries a ConfigID, so the span is closed on the way out of
// the old generation and re-opened under the new one's identity.

// slateState is everything GEN-4 keeps between ticks.
type slateState struct {
	// fills is the open fill per track: where its slate resumes. Absent means
	// the track is on its ingest.
	fills map[api.TrackID]*slateFill

	// produced is the highest grid position the *ingest* reached for each
	// track. It is what live-wins is decided against, and it is deliberately
	// not presence's leading edge: that one advances on filled units too,
	// which would let slate hold a position against itself.
	produced map[api.TrackID]int64

	// generated is the highest grid position the *generator* wrote for each
	// track: produced's mirror, and what the other half of the boundary is
	// decided against. A position the fill wrote is the fill's, and media the
	// ingest brings back for it is dropped (see push). It outlives the fill
	// that wrote it, because the boundary it guards is reached after the fill
	// is released as often as before: the tick that released it did not write,
	// and the media for the position the clock is in has not arrived yet.
	generated map[api.TrackID]int64

	// fillable is the tracks the generator can fill under the open
	// Configuration, asked once when it opens. api.SlateGenerator.Supports is
	// answered from the codec and the parameter sets alone precisely so that
	// this is a per-Configuration question rather than a per-outage one, and an
	// AV1 ladder is then refused once instead of on every tick of the outage.
	//
	// "From the parameter sets alone" is load-bearing and not only an
	// optimisation: since M3 the answer for HEVC depends on bits *inside* the
	// parameter sets rather than on the codec — hi265 codes no P-skip against
	// an interlaced or transquant-bypass stream, and until v0.6.0 against a
	// weighted-prediction PPS (#111) — so two HEVC ladders from two encoders
	// get different answers, and each of them gets it once.
	fillable map[api.TrackID]bool

	// covered is the tracks the generator is standing in for, which is the
	// half of the detector's verdict channel_state is told about (see
	// covered). It is rewritten in place rather than allocated per tick, on
	// this file's ownership rule: the sink's consume loop is the only thing
	// that fills, and presence.fill reads it and keeps nothing.
	covered map[api.TrackID]bool

	// open is whether a filler span is recorded open on the timeline, and
	// through is the position after the last one any track filled — the
	// instant the FillerClosed that closes the span names. A FillerClosed
	// naming tracks, one leaving a span that stays open, names its own
	// (leaveFillerSpan).
	open    bool
	through int64

	// closedIn is the Configuration whose span last closed, at through: a
	// span of the same Configuration opened later is dated no lower
	// (openFillerSpan). closedAt is that through, kept once a later span
	// moves through on (spanMoves).
	closedIn api.ConfigID
	closedAt int64

	// from is the position the open span began at, which every track's
	// overlay clock counts from (#563): the same instant FillerOpened names
	// and a read regenerates the span from, so a late-starting track's live
	// slate and its regenerated slate are one picture. named is the tracks the
	// open span's rows have put on the generator (#566).
	from  int64
	named map[api.TrackID]bool

	// leaving is the named tracks whose ingest took them back while the
	// boundary their row names is still ahead of the clock (#1082). The row is
	// owed, not written: the log is ordered by instant, so a row dated ahead of
	// the clock sorts behind every row appended at the clock until the clock
	// gets there, and a loss inside that cell would put the opening it writes
	// ahead of the closing it follows. The value is whether the track is owed
	// a row of its own (true) or is the fill emptying, which the span's own
	// close covers (false). A track lost again before its row is written stays
	// in the span, as it would have inside the hysteresis window.
	leaving map[api.TrackID]bool

	// steps is each track's forward PDT step waiting for its media (noteStep),
	// and held the position the clock must reach before a span a step filled
	// may close: a sibling track's step can still fill the same positions
	// until their deadline (fillStep). The span's close clears it, so a span
	// opened later, under another d, is never held by it.
	steps map[api.TrackID]stepFill
	held  int64
}

// stepFill is the positions [from, to) a forward PDT step skipped on a track,
// to the position its media resumed at.
type stepFill struct{ from, to int64 }

// slateFill is one track's open fill.
type slateFill struct {
	// next is the grid position its slate resumes at.
	next int64
}

func newSlateState() slateState {
	return slateState{
		fills:     map[api.TrackID]*slateFill{},
		produced:  map[api.TrackID]int64{},
		generated: map[api.TrackID]int64{},
		fillable:  map[api.TrackID]bool{},
		covered:   map[api.TrackID]bool{},
		named:     map[api.TrackID]bool{},
		leaving:   map[api.TrackID]bool{},
		steps:     map[api.TrackID]stepFill{},
	}
}

// fillLost is GEN-7's evaluation and GEN-4's switchover, on the tick both share
// with presence and the deadline backstop (AD-4).
//
// The verdict's Dead is read and deliberately not acted on. loss.go already
// wrote the alarm the max-filler duration exists to arm, and the alarm is the
// whole of the response: a channel does not stop serving media because a
// threshold elapsed, so the state stays FILLER and the slate keeps going out.
// An unattended slate is better than dead air, which is why the schema defaults
// the bound to none at all.
func (s *Sink) fillLost(now time.Time) error {
	if s.detector == nil {
		return nil
	}
	verdict := s.detector.evaluate(now, s.presence.starving())

	// The state is told what the generator covers rather than what the detector
	// chose, which is #24 — see covered.
	//
	// Before the pass and not after it, which is the one ordering that works.
	// Every generated unit reaches presence.saw through deliver and clears the
	// starvation clauses the fill was declared on, so a track not yet flagged
	// filled would walk the channel through LIVE on its way to FILLER and write
	// that transition to the timeline. Nothing is lost by asking early: the
	// refusals are Supports', collected once when this Configuration opened, and
	// a generator whose Generate declines what its own Supports accepted has
	// already broken the seam's contract (api.SlateGenerator). fillOpen still
	// handles it, and the state follows one tick later on the fillable it
	// narrows there.
	s.presence.fill(s.covered(verdict))
	if err := s.fillTracks(verdict, now); err != nil {
		return err
	}
	return s.holdFillerSpan(now)
}

// holdFillerSpan opens the span for a covering the generator has written no
// position for yet (#279), so the timeline says FILLER when channel_state does.
//
// A feed that goes away and comes back inside the position its old run is still
// writing takes the state LIVE → FILLER → LIVE without the generator ever
// getting a position: the one the clock is in is the ingest's, and the returning
// feed is in the next one before the clock is. openFillerSpan was reached only
// from a generated position, so that outage wrote no span at all.
//
// The span opens on the boundary after the position the clock is in, which is
// where the fill takes over if it takes over at all: every position up to the
// clock is still the ingest's, or the pass just run would have filled it. A
// span's instants are grid boundaries (ARC-3), and one dated where the loss
// landed would put a position holding real media inside it, for a catch-up view
// to regenerate as slate and a harvest to elide. If the generator does fill a
// position later, the span is the one it would have opened there anyway; if the
// feed wins every position, it closes on the boundary it opened on and holds
// none.
func (s *Sink) holdFillerSpan(now time.Time) error {
	edge := timing.SegmentAt(s.current.grid.Config(), now)
	if s.slate.open || !s.awaitingFill(edge) {
		return nil
	}
	// The media can be ahead of the clock: a track whose ingest already wrote
	// the boundary after the clock's position has its first fill above it
	// (fillFrom). The span is held at the lowest position any awaiting track's
	// fill can start at, naming the tracks that start there, so no row names a
	// track from a position holding its real media (#692). A row naming no
	// track is read as naming every track, so none is written: nothing awaiting
	// means nothing to hold.
	at := max(edge+1, s.current.handover)
	start := int64(math.MaxInt64)
	for _, track := range s.awaitingTracks("", math.MaxInt64) {
		first := max(at, s.current.held[track])
		if produced, written := s.slate.produced[track]; written && produced >= first {
			first = produced + 1
		}
		start = min(start, first)
	}
	tracks := s.awaitingTracks("", start)
	if len(tracks) == 0 {
		return nil
	}
	if err := s.openFillerSpan(start, tracks); err != nil {
		return err
	}
	s.slate.through = start
	return nil
}

// awaitingFill is whether the generator stands in for a track, which is what
// channel_state reads as FILLER or DEGRADED, and nothing is arriving on it.
//
// fillable is asked again, not only covered, because a generator that refused
// on this pass has narrowed it since covered was computed. And a covered track
// whose media is flowing does not count: it is a hysteresis tail, not dead air.
// The outage it is the tail of already has its span, and the one place this
// arises without a fill is a Configuration the returning feed opened (a cold
// start's join, an encoder back in a new format) — whose positions are all the
// feed's, so a span there would be a second one for the same outage. Nor does
// the track of that feed that has not arrived yet (see joining).
func (s *Sink) awaitingFill(edge int64) bool {
	for track, covered := range s.slate.covered {
		if covered && s.slate.fillable[track] && !s.detector.flowing(track) && !s.joining(edge) {
			return true
		}
	}
	return false
}

// joining is whether the feed that opened this Configuration may still be
// reaching the sink a track at a time (#314): a real run is in progress on some
// track and the clock has not left the handover position. A track with nothing
// arriving on it then is the half of that feed still on its way, and not dead
// air.
//
// A muxer interleaves by decode time, so a reordered feed's first video leads
// its first audio by up to the reorder depth, and the commit that video makes to
// open the Configuration adds its own work on top. A tick inside that window
// found audio covered by the fill the Configuration inherited and read it as
// lost: it held a span on the handover that closed empty, or, with the clock
// already in the handover position, filled audio there and dropped the encoder's
// own audio for it as the fill's. Both are a second span for an outage the feed
// ended when it arrived.
//
// The handover bounds the wait, because it is the one position that is the
// feed's by construction. A feed that really came back without a track has it
// filled from the first tick past the handover, and fillFrom starts that fill at
// the handover, so the position is covered either way and only its producer
// waited.
func (s *Sink) joining(edge int64) bool {
	if edge > s.current.handover {
		return false
	}
	for _, track := range s.presentTracks() {
		if s.detector.flowing(track.id) {
			return true
		}
	}
	return false
}

// covered is the tracks the generator is actually standing in for: the detector
// reached for it and this Configuration's Supports accepted the target.
//
// It is the distinction #24 turns on. A decision to fill and a fill are
// different events — the first is evidence about the input, the second is a
// statement about the output — and channel_state names what is going out, so it
// is this and not verdict.Tracks that reaches presence. A ladder no generator
// supports produces nothing however certain loss.go is that it wants filling,
// and the state has to say so; see presence.go's fill.
//
// A channel with no generator at all needs no clause of its own: adoptFills
// clears fillable before it looks at the seam, so an absent generator is the
// same empty answer a refusing one gives.
func (s *Sink) covered(verdict fill) map[api.TrackID]bool {
	clear(s.slate.covered)
	for track := range verdict.Tracks {
		s.slate.covered[track] = verdict.Filled(track) && s.slate.fillable[track]
	}
	return s.slate.covered
}

// fillTracks sources every track the detector named from the generator, up to the
// position the clock has reached, and releases every track it did not.
func (s *Sink) fillTracks(verdict fill, now time.Time) error {
	if s.options.Slate == nil {
		return nil
	}

	// The rows the clock has reached are written before this pass can fill
	// above them (review r2 B2): the pass moves generated, and with it the
	// boundary leaveFillerSpan's check reads. An evaluation a cell or more
	// past the owed row, a loss taken before a stale tick, otherwise resumed
	// the track over the ingest's position at that boundary.
	if err := s.leaveFillerSpan(nil, now); err != nil {
		return err
	}

	grid := s.current.grid.Config()
	edge := timing.SegmentAt(grid, now)

	var due []trackSpec
	var back []api.TrackID
	for _, track := range s.presentTracks() {
		if !verdict.Filled(track.id) || !s.slate.fillable[track.id] {
			// Either the ingest has it back, or nothing here can stand in for
			// it. A track whose codec has no backend stays starved and stays
			// flagged missing, which is the honest picture and the one TRANS-2
			// answers with a subprocess later.
			if _, filling := s.slate.fills[track.id]; filling && !verdict.Filled(track.id) {
				back = append(back, track.id)
			}
			delete(s.slate.fills, track.id)
			continue
		}
		if s.detector.flowing(track.id) || s.joining(edge) {
			// Real media is arriving on this track and the detector has not
			// yet believed it — the hysteresis window. The fill stays open, so
			// a feed that dies again inside the window resumes it without a
			// second span, but the tick does not write: the media for the
			// position the clock is in is on its way, later than the clock by
			// ADR-0002's snap residual, and a fill that reached the position
			// first would own it (see push) and the returning feed would get
			// nothing to write into until the window closed. What the feed
			// skips is still covered, by fillToMeet, on the unit path (#79).
			//
			// Or it is a track of a feed that is joining, whose media for the
			// handover position is on its way behind a sibling's (see joining).
			continue
		}
		due = append(due, track)
	}

	// Lowest first position first, so the track whose fill starts earliest is
	// the one that opens the span (#603). Every row names only the track it
	// delivers, and a read dates a track's part of the span by its own row but
	// never below the span's start: a track whose ingest stopped a position
	// earlier than the declaration's first track, filled after it, would be
	// filled below the start a read regenerates from. Stable, so tracks that
	// start together keep the declaration's order and two nodes write the same
	// rows (HA-4).
	slices.SortStableFunc(due, func(a, b trackSpec) int {
		return cmp.Compare(s.fillStart(a.id, edge), s.fillStart(b.id, edge))
	})
	var failures []error
	for _, track := range due {
		if err := s.fillTrack(track, edge); err != nil {
			failures = append(failures, err)
		}
	}
	if err := errors.Join(failures...); err != nil {
		return err
	}

	return s.leaveFillerSpan(back, now)
}

// fillTrack generates and delivers one track's missing positions, one at a time.
//
// One at a time rather than one Generate call over the whole run, because the
// overlay clock is a function of the position: a span carries a single Elapsed,
// so filling three positions in one call would burn one second's digits onto
// three segments and make the span unregenerable position by position. The cost
// is nothing — internal/slate encodes each distinct frame once per Configuration
// and hands the same bytes back — and the ordinary case is one position anyway,
// because the tick runs twice per segment.
func (s *Sink) fillTrack(track trackSpec, edge int64) error {
	open, filling := s.slate.fills[track.id]
	if !filling {
		from := s.fillFrom(track.id, edge)
		open = &slateFill{next: from}
		s.slate.fills[track.id] = open
	}
	return s.fillOpen(track, open, edge)
}

// fillStart is the position a track's fill delivers from on this pass: where
// its open fill stands, or where fillFrom would start one.
func (s *Sink) fillStart(track api.TrackID, edge int64) int64 {
	if open, filling := s.slate.fills[track]; filling {
		return open.next
	}
	return s.fillFrom(track, edge)
}

// fillToMeet runs an open fill up to the position before returning media.
//
// It is the other half of the cadence, and it is not an optimisation. The tick
// fills up to wherever the clock is; a feed that comes back at a position past
// that leaves every position in between to nobody, because the packager cannot
// reopen a position once this unit has moved it past — the store's numbering is
// monotonic per track (ADR-0004) and going back is a refusal rather than a
// segment. So the fill runs up to meet the returning feed here, at the one
// instant the position it came back at is known, rather than at whatever
// position the next tick happens to be at.
//
// A track with no fill open is the ordinary case and does nothing, which is what
// keeps this off the cost of a healthy channel: one map lookup per unit.
func (s *Sink) fillToMeet(track api.TrackID, resumed int64) error {
	open, filling := s.slate.fills[track]
	if !filling || s.options.Slate == nil {
		return nil
	}
	for _, declared := range s.presentTracks() {
		if declared.id == track {
			return s.fillOpen(declared, open, resumed-1)
		}
	}
	return nil
}

// noteStep keeps a forward PDT step an hls-pull input told (#1249): the k
// positions its media skipped are the filler's, as ADR-0015 behaviour 1 says
// (the user's decision of 2026-10-23 on #1249), and fillStep fills them when
// the track's media lands at the stepped position. A backward step, a step that
// is not a whole number of d (a tfdt reset under a continuous PDT), and a missing PDT fill
// nothing: every other missing position keeps the packager's gap path, unless
// a silence past the loss timeout skipped it (fillSilence).
func (s *Sink) noteStep(fact ingest.PDTFact) {
	d := s.segmentDuration()
	if fact.Missing || fact.Step <= 0 || fact.Step%d != 0 {
		return
	}
	s.slate.steps[fact.Track] = stepFill{from: fact.Position - int64(fact.Step/d), to: fact.Position}
}

// fillStep fills the positions a forward PDT step skipped on track, as its
// first unit at the stepped position is pushed: fillToMeet's run, from the
// step's first skipped position. The bounds a fill keeps hold (fillFrom, and
// fillOpen's live-wins), so a position the ingest already wrote stays its own:
// an audio segment that ended inside the first skipped position leaves that
// position concealed, since a position is never half filler, and the positions
// wholly inside the step are filled. A track already filling needs nothing,
// since its fill meets the media anyway, and a unit that lands past the stepped
// position means the step's media never came, which leaves the gap path.
//
// The track leaves the span as fillTracks releases one whose ingest is back,
// and the span is held open until the clock passes the deadline of the last
// skipped position, so a sibling track whose step arrives a load later joins
// this span rather than opening one above its end (openFillerSpan's #1082
// rule), which would name none of its filled positions.
func (s *Sink) fillStep(track api.TrackID, at int64) error {
	step, stepped := s.slate.steps[track]
	if !stepped || at < step.to {
		return nil
	}
	delete(s.slate.steps, track)
	if _, filling := s.slate.fills[track]; filling || at != step.to || s.options.Slate == nil || s.detector == nil {
		return nil
	}
	return s.fillSkipped(track, step.from, at)
}

// fillSilence fills the positions a silence skipped on track, as its first
// unit past them is pushed: fillStep's run, for a silence the loss timeout
// judged rather than a step an input told (#2230). A loss is otherwise judged
// only on the tick, so a track silent for the loss timeout that resumes between
// two ticks is never judged down, no fill is open for fillToMeet to run, and the
// whole positions it skipped were the packager's gap. It is judged as a tick at
// the later of the detector's edge and the unit's stamp would judge it, before
// saw moves the track's last real unit: presence gates it, and the debounce
// does not. A silence inside the debounce of the track's last transition is
// filled whether or not a tick saw it down there and Decide held it off
// (#2270, #2300, lapsed).
func (s *Sink) fillSilence(track api.TrackID, at int64, stamp time.Time) error {
	if _, filling := s.slate.fills[track]; filling || s.options.Slate == nil || s.detector == nil {
		return nil
	}
	produced, ok := s.slate.produced[track]
	if wrote, generated := s.slate.generated[track]; generated {
		produced = max(produced, wrote)
	}
	if !ok || at <= produced+1 || !s.detector.lapsed(track, stamp, s.presence.starving()[track]) {
		return nil
	}
	return s.fillSkipped(track, produced+1, at)
}

// fillSkipped runs a fill over positions skipped to at-1, which track's media
// skipped, and closes it again: fillStep's and fillSilence's shared body.
func (s *Sink) fillSkipped(track api.TrackID, skipped, at int64) error {
	edge := timing.SegmentAt(s.current.grid.Config(), s.frontierAt(s.options.Clock.Now()))
	open := &slateFill{next: max(skipped, s.fillFrom(track, edge))}
	from := open.next
	// A sibling's fill can have opened the span above the first skipped
	// position: an audio track whose media straddles that position fills from
	// the next one (#1344). fillFrom's floor (#603) would then leave this
	// track's first skipped position to the backstop, a gap, where the step
	// promised filler. The floor guards the overlay clock a filled video
	// position carries, and audio's slate carries none, so while no video track
	// is filled in the span the span starts at this track's first filled
	// position instead: its row is dated below the opening one, and every read
	// sorts it first.
	floor := s.slate.from
	lowered := s.slate.open && skipped < floor && s.spanMoves(skipped)
	if lowered {
		s.slate.from = skipped
		from = max(skipped, s.fillFrom(track, edge))
		open.next, s.slate.from = from, min(floor, from)
	}
	s.slate.fills[track] = open
	err := s.fillToMeet(track, at)
	delete(s.slate.fills, track)
	if wrote, ok := s.slate.generated[track]; ok && wrote >= from && s.slate.open {
		s.slate.leaving[track] = len(s.slate.fills) > 0
		s.slate.held = max(s.slate.held, at+timing.DeadlineGraceSegments)
	} else if lowered {
		// Nothing delivered, so no row moved the span's start.
		s.slate.from = floor
	}
	return err
}

// spanMoves is whether the open span's start can move down to position to: the
// span this Configuration last closed ends at or below it, since a row below
// that end sorts ahead of its close (#1082), and no video track is filled in
// the open span or named by it, whose positions carry the overlay clock counted
// from the start (elapsed).
func (s *Sink) spanMoves(to int64) bool {
	if s.slate.closedIn == s.current.configID && to < s.slate.closedAt {
		return false
	}
	for _, track := range s.presentTracks() {
		at, wrote := s.slate.generated[track.id]
		if track.kind == paramsets.KindVideo && (s.slate.named[track.id] || wrote && at >= s.slate.from) {
			return false
		}
	}
	return true
}

// fillOpen is the loop both entries share: generate and deliver every position
// from where this track's slate stands to edge.
func (s *Sink) fillOpen(track trackSpec, open *slateFill, edge int64) error {
	if !s.slate.fillable[track.id] {
		return nil
	}

	target, ok := s.slateTarget(track)
	if !ok {
		return nil
	}
	grid := s.current.grid
	anchor := timing.Anchor{
		PTS:       0,
		Timescale: target.Timescale,
		At:        grid.Config().AvailabilityStart,
	}

	for ; open.next <= edge; open.next++ {
		if open.next <= s.slate.produced[track.id] {
			// The ingest already reached this position. Live wins it, and the
			// slate for it is discarded here rather than queued behind media
			// that is already published.
			continue
		}

		units, err := s.options.Slate.Generate(target, api.SlateSpan{
			FirstSegment: open.next,
			Segments:     1,
			Elapsed:      s.elapsed(open.next),
		})
		if err != nil {
			// Categorical, per api.ErrUnsupportedCodec's contract: nothing
			// behind the seam can fill this track under this Configuration, so
			// asking again every tick of the outage would be the same refusal
			// at the cadence of the poll. The track stays starved and stays
			// flagged missing, which is what an operator reads.
			//
			// Reaching here at all means Generate declined what Supports
			// accepted, which the seam says it will not do. So the state was
			// told this track was covered and is wrong until the next tick
			// reads the fillable narrowed here — half a segment, on a generator
			// that already broke its own contract, and the alternative is
			// telling presence twice a tick on every healthy channel to catch
			// it (see fillLost).
			s.slate.fillable[track.id] = false
			delete(s.slate.fills, track.id)
			return nil
		}
		if err := s.deliverFilled(units, grid, anchor, open.next); err != nil {
			return err
		}
	}
	return nil
}

// deliverFilled places one position's generated units and hands them to the same
// packager an ingested unit reaches.
func (s *Sink) deliverFilled(units []api.MediaUnit, grid timing.Grid,
	anchor timing.Anchor, segment int64) error {

	if segment < s.current.handover {
		// Below this Configuration's handover, which its predecessor owns and
		// has very likely already published. push drops an ingested unit here
		// for the reason spelt out there, and a generated one has no better
		// claim on a position this Configuration does not own.
		return nil
	}

	// Joining an open span names only the track being delivered, never the
	// others awaiting fill: a read dates a track's part of the span by the row
	// that first names it, and another track's own fill can start below this
	// position (fillFrom), where a row naming it here would leave its first
	// filled positions outside its part for a read to regenerate (#603). Each is
	// named by its own first delivery instead.
	//
	// The row opening the span names, beside the track being delivered, the
	// other tracks awaiting fill whose fill starts here too. Within this pass
	// the lowest-starting track is filled first, so every other track starts at
	// or above this position (fillTracks), and on a later pass none starts
	// below the span's start (fillFrom). One whose ingest already wrote this
	// position starts above it, and is named by its own first delivery (#692).
	tracks := []api.TrackID{units[0].TrackID}
	if !s.slate.open {
		tracks = s.awaitingTracks(units[0].TrackID, segment)
	}
	if err := s.openFillerSpan(segment, tracks); err != nil {
		return err
	}
	// Before the first byte reaches the store, because by the time the packager
	// turns a placed unit into an append there is nobody left who knows which
	// producer it came from. The durable tiers refuse what this marks (AD-6):
	// the archive holds real content only and a read regenerates this position
	// from the Configuration (ARC-2, ARC-3).
	s.current.writer.MarkFiller(units[0].TrackID, segment)
	// And the packager, so this position's last sample ends on the slate's
	// cadence rather than on the step to whatever follows it (#693).
	s.current.packager.MarkFilled(units[0].TrackID, segment)
	// And the I-frame sibling, where the filled track has one: the packager
	// writes it from these same units (AD-3), so its position is filled for
	// exactly the same reason, and marking only the parent would leave a
	// generated segment looking like real content to the durable tiers — the one
	// thing ARC-2 says the archive never holds.
	//
	// Asked of the Configuration rather than spelt from the track's name,
	// because a mark is pruned when the *same* track opens a later position: a
	// name no track ever opens a segment under would accumulate one unprunable
	// entry per filled position for the life of the Configuration, which on a
	// long outage is a leak the audio leg of every fill contributes to.
	if sibling, has := s.current.derived[units[0].TrackID]; has {
		s.current.writer.MarkFiller(sibling, segment)
	}
	for _, unit := range units {
		err := s.deliver(timing.GridUnit{
			Unit:    unit,
			Grid:    grid,
			Anchor:  anchor,
			Segment: segment,
			// No Boundary, and no GOP. A generated run breaks no anchor, so
			// there is nothing for reanchor to open an Interval about; and its
			// IDR cadence is the grid's by construction, so there is no
			// measured cadence for checkGOP to judge d against.
		}, s.options.Clock.Now())
		if err != nil {
			return err
		}
	}

	if segment+1 > s.slate.through {
		s.slate.through = segment + 1
	}
	if at, written := s.slate.generated[units[0].TrackID]; !written || segment > at {
		s.slate.generated[units[0].TrackID] = segment
	}
	if s.options.Report != nil {
		s.options.Report.SegmentFilled(units[0].TrackID, segment)
	}
	return nil
}

// fillFrom is the position a track's slate takes over at: the one after the last
// the ingest produced, so the filled run abuts the live one and neither protocol
// has a gap to advertise.
//
// Bounded below by the deadline backstop's own grace, which is the only span a
// fill is ever responsible for: a position older than that has already been
// judged by the backstop and recorded as a missing span (PKG-5), and writing
// into it would put bytes behind an EXT-X-GAP a client was told to skip and make
// the renderers take the mark back when the span closes (#21). An outage longer
// than the grace therefore leaves the positions the backstop reached first as
// the hole they were recorded to be, rather than filling them behind their own
// marker — and every position above it is filled, whatever the loss timeout,
// which is fillBacklog's subject.
//
// The grace counted from the edge is the backstop's frontier as the clock says
// it could stand, and the position after the track's last one can be above
// where it does stand. It is when the loss timeout comes due on the tick that
// position's deadline falls on: the fill runs first on that tick (sink.go), so
// nothing has ruled on the position yet. A feed anchored late lands there: its
// arrivals lag the grid by up to ADR-0002's snap residual, the loss timeout
// runs from the last arrival and the deadline from the grid, and the edge has
// moved past the position by the time the fill comes due. Nobody else writes
// that position, so the fill takes it while the backstop has not ruled
// (unruled), and leaves it to the backstop once it has (#2303).
//
// Except at a handover the ingest never reached, which is the one place the
// argument above inverts. A Configuration that has produced nothing has had
// nothing judged — the backstop has no position established to be overdue about
// — while both documents advertise its run from its handover, floored by the
// watermark it seeded there. So the positions between that handover and the
// live edge are advertised and are nobody's to write but this one's, and a fill
// starting above them is a cold-started channel serving 404 for its own first
// position (#23).
func (s *Sink) fillFrom(track api.TrackID, edge int64) int64 {
	at, produced := s.slate.produced[track]
	from := edge
	if produced && at+1 < from {
		from = at + 1
	}
	if oldest := edge - s.fillBacklog(); from < oldest && !s.unruled(track, from) {
		from = oldest
	}
	if handover := s.current.handover; from > handover && (!produced || at < handover) {
		from = handover
	}
	// And never below the track's held mark: a restart's earlier process packaged
	// and served those positions, and a URL keeps its bytes (OUT-8), so the
	// slate leaves them to the pack as push leaves them for media (#2271, #2682).
	if held := s.current.held[track]; from < held {
		from = held
	}
	// And never below an open span's start (#603). A read counts every track's
	// overlay clock from the first row the log holds, sorted by From, so a row
	// dated below the start moves it for every track already filled, and a
	// track found lost on a later pass than the one that opened the span can
	// reach that far back. Those positions stay the backstop's, a gap; within one
	// pass the track that starts lowest opens the span instead (fillTracks).
	if s.slate.open && from < s.slate.from {
		from = s.slate.from
	}
	// And never at or below a position the generator already wrote for the
	// track in this Configuration (#1082): in the open span, or in the span
	// that last closed. The ingest can come back behind the fill, its media for
	// those positions live-wins drops, and a loss before it climbs past them
	// reached back into them, so the generator wrote the position a second
	// time. The row a new span opens by is kept off the closed span's end by
	// openFillerSpan.
	if at, wrote := s.slate.generated[track]; wrote && from <= at && s.spanHolds(at) {
		from = at + 1
	}
	return from
}

// unruled is whether the deadline backstop has yet to rule on a track's
// position: whether it is at or above the packager's frontier for that track,
// with no missing span open on it. Such a position carries no missing row, and
// no open span's renderers extend over it, so no document can have marked it a
// gap (#21); the fill writing it is the ordinary closure of the position before
// it (#2303).
func (s *Sink) unruled(track api.TrackID, at int64) bool {
	next, ruling := s.current.packager.Unruled(track)
	return ruling && at >= next
}

// spanHolds is whether a position is inside the open span or, with none open,
// below the end of the span this Configuration last closed: a position the
// generated mark can name for this Configuration, and not another one's.
func (s *Sink) spanHolds(at int64) bool {
	if s.slate.open {
		return at >= s.slate.from
	}
	return s.slate.closedIn == s.current.configID && at < s.slate.through
}

// fillBacklog is how far back a fill reaches, in whole grid positions: the
// backstop's grace, which is where the positions it has already ruled on begin.
// Never negative: a channel with no clock-driven timeout fills from the position
// it is in.
//
// The loss timeout bounded it as well, on the reading that the span a fill
// repairs is the span the channel spent deciding. It is not. A track can be
// further behind the live edge than the timeout when the fill opens, and what
// puts it there is the re-anchor rather than the outage: the anchor is pinned to
// the first video IDR after the break (ADR-0002), so every audio unit that
// arrived between the break and that IDR maps below the new anchor and is
// dropped by internal/timing's Interval guard — audio needs no random-access
// point and resumes at once, while the anchor waits up to a GOP for one. Video's
// first position always holds the anchoring IDR; audio's holds whatever arrived
// after it, which on a leg that goes away again is nothing.
//
// Measured on the twenty-cycle failover lane at a one-segment loss timeout: on
// every one of the twenty switch-backs a-main was three positions behind the
// live edge when the fill opened and the timeout let it reach only one, so the
// fill began one position above the track's own watermark. The audio fragmenter
// then opened a position above its cursor and recorded the position it jumped as
// a SegmentsMissing span (internal/packager's push), which is the EXT-X-GAP an
// operator saw once per failover (#176). Nothing else was ever going to write
// that position — the media for it does not exist — so the hole belonged to the
// shorter bound and not to the outage.
//
// The remaining bound is the backstop's frontier, which is where fillFrom's own
// argument already put it: at or under it the backstop has ruled, above it
// nothing has. A channel on the schema's default timeout — two segments, the
// same number — is unchanged; only one configured to fail over faster than the
// default stops losing a position it could have filled.
func (s *Sink) fillBacklog() int64 {
	if s.options.Filler.LossTimeout <= 0 || s.segmentDuration() <= 0 {
		return 0
	}
	return timing.DeadlineGraceSegments
}

// elapsed is what the overlay clock reads at a position: the wall-clock span
// between the position the filler span began at and this one, taken off the grid
// rather than off any clock (AD-3).
//
// The span's start and not the track's own fill start, for every track (#563).
// A read regenerates a position from FillerOpened's From (internal/output's
// filler.go), and a track whose fill started a position or more after the span
// opened — one input of several going after another (#349) — would otherwise
// burn a different clock into the same URL live than on read, which ARC-3's
// byte identity rules out. It is also what an operator reads off the overlay:
// how long the channel has been on slate. The clock is a function of two grid
// positions and nothing else, which is what makes two nodes filling one
// position produce the same bytes (HA-4).
//
// A span not yet open is opened at this position by the delivery that follows,
// so it reads zero. No track is filled under the span's start (fillFrom,
// fillTracks), because no read could regenerate it.
func (s *Sink) elapsed(at int64) time.Duration {
	if !s.slate.open || at <= s.slate.from {
		return 0
	}
	grid := s.current.grid.Config()
	return timing.InstantOfSegment(grid, at).Sub(timing.InstantOfSegment(grid, s.slate.from))
}

// awaitingTracks is the tracks the row opening a span at position at names (a
// join row names only the track it delivers, see deliverFilled): track, the one
// about to be filled, and every other track the generator stands in for with
// nothing arriving on it — awaitingFill's set. A track still flowing in its
// hysteresis tail is not dead air and is left out, so a read does not
// regenerate its positions as slate. So is a track whose ingest already wrote
// at: its fill starts above it (fillFrom), and naming it here would put a
// position holding its real media inside its part of the span, for a read that
// misses the store to regenerate as slate (#692). It joins by its own row at
// its first filled position instead. Sorted, so two nodes write the same row
// (HA-4). With at = math.MaxInt64 it is every track awaiting fill, wherever its
// ingest stands.
func (s *Sink) awaitingTracks(track api.TrackID, at int64) []api.TrackID {
	var tracks []api.TrackID
	if track != "" {
		tracks = append(tracks, track)
	}
	for id, covered := range s.slate.covered {
		if !covered || id == track || !s.slate.fillable[id] || s.detector.flowing(id) {
			continue
		}
		if produced, written := s.slate.produced[id]; written && produced >= at {
			continue
		}
		if at < s.current.held[id] {
			// Below its held mark, which a restart's earlier process served: its
			// fill starts at the mark (fillFrom), and joins there by its own row
			// (OUT-8, #2682).
			continue
		}
		tracks = append(tracks, id)
	}
	slices.Sort(tracks)
	return tracks
}

// slateTarget is one track's Configuration as api.SlateTarget states it: the
// live parameter sets, the grid, and the timescale the track counts in.
//
// The parameter sets are the live records themselves and not a copy of a
// description of them, which is the whole of the shared-init property: the units
// that come back carry these, the packager builds no second init from them
// because it already holds one built from the same bytes, and a player crossing
// live→filler→live is never handed a second init to load.
func (s *Sink) slateTarget(track trackSpec) (api.SlateTarget, bool) {
	sets, stated := s.observed.sets[track.id]
	if !stated {
		return api.SlateTarget{}, false
	}
	return api.SlateTarget{
		Track:     track.id,
		Timescale: track.timescaleOn(s.current.grid),
		Grid:      s.current.grid.Config(),
		ParamSets: sets,
	}, true
}

// adoptFills is what a generation opening does about a fill: it asks the
// generator which of this Configuration's tracks it can stand in for, and it is
// where a reconfiguration that interrupted an outage re-acquires the answer for
// the format it just adopted.
func (s *Sink) adoptFills() {
	clear(s.slate.fillable)
	if s.options.Slate == nil {
		return
	}

	// #179's per-Configuration line — "this channel's grid can hold no filler",
	// said here because a grid that is not a whole number of frames refuses
	// every video track whatever its codec — is gone, and #189 is why. A
	// Configuration's grid is a timing.Grid, and since #189 no timing.Grid
	// exists whose segment is not a whole number of frames: NewGrid refuses to
	// return one, naming the segmentDuration to type instead. So the line could
	// only ever have been said about a grid that cannot reach here, and a
	// warning that cannot fire is one no test can keep honest.
	for _, track := range s.presentTracks() {
		sets, stated := s.observed.sets[track.id]
		if !stated {
			continue
		}
		s.slate.fillable[track.id] = s.options.Slate.Supports(api.SlateTarget{
			Track:     track.id,
			Timescale: track.timescaleOn(s.current.grid),
			Grid:      s.current.grid.Config(),
			ParamSets: sets,
		})
	}
}

// openFillerSpan records the span beginning, once, at the first position the
// generator actually filled, or where holdFillerSpan expects it to, naming the
// tracks it fills.
//
// At the position and not at the tick that decided it: FillerOpened's instant is
// a grid boundary, so a view service replaying the log knows which positions to
// regenerate rather than which millisecond a poll ran at (ARC-3).
//
// On an open span it records a track joining it — partial loss becoming whole
// loss — as a further row naming only the tracks no row has named yet, at the
// position they joined at (#566). The span's start does not move: the reader
// adds those tracks to the span the first row opened, and the overlay clock
// keeps counting from it (elapsed).
func (s *Sink) openFillerSpan(segment int64, tracks []api.TrackID) error {
	if !s.slate.open {
		clear(s.slate.named)
	}
	joined := slices.DeleteFunc(tracks, func(track api.TrackID) bool { return s.slate.named[track] })
	if s.slate.open && len(joined) == 0 {
		return nil
	}
	// A new span opens no lower than the end of the one this Configuration
	// last closed (#1082). The log is ordered by instant, so a row dated
	// below that end sorts ahead of the row closing it, and every reader of
	// the log in order (output.FilledRuns, the monitor page) takes it as a
	// join of the closed span, ended there, and reads the new fill as the
	// ingest's. A track whose own part ended below it, its ingest lagging, has
	// those positions filled all the same, so none is a gap; a read cannot
	// regenerate them, the one thing a row there would have bought.
	if !s.slate.open && s.slate.closedIn == s.current.configID && segment < s.slate.through {
		segment = s.slate.through
	}
	err := s.current.writer.PublishFiller(true, timing.InstantOfSegment(s.current.grid.Config(), segment), joined...)
	if err != nil {
		return err
	}
	if !s.slate.open {
		s.slate.open, s.slate.from = true, segment
	}
	for _, track := range joined {
		s.slate.named[track] = true
	}
	return nil
}

// leaveFillerSpan records tracks whose ingest came back while the span stays
// open for the others (#664): one FillerClosed per track, naming it, at the
// boundary after the last position the generator wrote for it in this span, or
// at the span's start when it wrote none there (#692).
//
// Without it a read took the track as filled from its row to the span's end,
// and every store miss on its real positions in between (a refused or corrupt
// pack, a RAM-only node past its ring) was regenerated as slate, cacheable for
// an hour, over live picture. A track no row of this span named has no part to
// end. One the opening row named may never have delivered (its ingest returned
// first, or the span was held open before any fill, holdFillerSpan), and its
// part then ends where it began, at the span's start: none of its positions
// was the generator's (#692). The track is taken off named, so a second loss
// inside the same span rejoins it by a row of its own (openFillerSpan), and a
// read starts its part again there.
//
// A track whose return empties the fill is the span closing, which
// closeFillerSpan records for every track at once.
//
// Each row is written on the first tick the clock has reached the boundary it
// names, and not before (#1082): the fill writes the position the clock is in,
// so that boundary is up to a position ahead of the clock, and a row stamped
// there sorts behind everything appended at the clock until the clock gets
// there. A loss inside that cell would open a span, or rejoin one, at or below
// the clock, ahead of the row it follows, and every reader of the log in order
// (output.FilledRuns, the monitor page) would read the new fill's positions as
// the ingest's. Until its row is written the track is still in the span
// (leaving), so a loss in that window resumes its part, and so does a loss
// before the span's own close: no row has said otherwise. The boundary each
// row names is the same one it named when written at once.
func (s *Sink) leaveFillerSpan(back []api.TrackID, now time.Time) error {
	if !s.slate.open || s.current == nil {
		return nil
	}
	emptied := len(s.slate.fills) == 0
	for _, track := range back {
		if s.slate.named[track] {
			s.slate.leaving[track] = !emptied
		}
	}
	for track, owed := range s.slate.leaving {
		if _, filling := s.slate.fills[track]; filling {
			// Lost again before its row: its part of the span goes on, unless
			// the ingest already wrote at or above the row's boundary, where
			// the part must end for that media to read as the ingest's. It
			// then leaves on its own row, which the clock reaching the
			// boundary writes before the resumed fill delivers above it.
			if at, produced := s.slate.produced[track]; !produced || at < s.leftAt(track) {
				delete(s.slate.leaving, track)
			} else {
				s.slate.leaving[track] = true
			}
		} else if !owed && !emptied {
			// The close the fill emptying owed is called off by another track
			// lost again, so the tracks it covered leave on rows of their own.
			s.slate.leaving[track] = true
		}
	}
	grid := s.current.grid.Config()
	if err := s.writeLeaving(timing.SegmentAt(grid, now)); err != nil {
		return err
	}
	if emptied && !timing.InstantOfSegment(grid, max(s.slate.through, s.slate.held)).After(now) {
		return s.closeFillerSpan()
	}
	return nil
}

// writeLeaving writes the leaving rows owed at or below a boundary, in the
// declaration's order, which is the order the tick would have written them in.
func (s *Sink) writeLeaving(upTo int64) error {
	for _, track := range s.options.Tracks {
		if !s.slate.leaving[track.id] {
			continue
		}
		to := s.leftAt(track.id)
		if to > upTo {
			continue
		}
		delete(s.slate.leaving, track.id)
		delete(s.slate.named, track.id)
		err := s.current.writer.PublishFiller(false,
			timing.InstantOfSegment(s.current.grid.Config(), to), track.id)
		if err != nil {
			return err
		}
	}
	return nil
}

// leftAt is the boundary a track's leaving row names: the position after the
// last the generator wrote for it in this span, or the span's start when it
// wrote none. generated outlives the fill, so a position below the start is
// another span's.
func (s *Sink) leftAt(track api.TrackID) int64 {
	to := s.slate.from
	if at, generated := s.slate.generated[track]; generated && at+1 > to {
		to = at + 1
	}
	return to
}

// closeFillerSpan records the span ending, at the boundary after the last
// position it filled, after any leaving row still owed.
//
// From a stop or a reconfiguration the rows are written at once, so they can
// be dated up to a position ahead of the clock: the one exception to the rule
// that a row is dated at or behind it (#1078, #1082).
//
// It is called from three places and they are one fact: the ingest took every
// track back (once the clock reaches that boundary, leaveFillerSpan), a
// reconfiguration is about to mint a Configuration this span cannot belong to,
// or the channel is stopping. A span left open by any of them would be a span a
// replay reads as still running.
func (s *Sink) closeFillerSpan() error {
	if !s.slate.open || s.current == nil {
		return nil
	}
	err := s.writeLeaving(math.MaxInt64)
	clear(s.slate.leaving)
	s.slate.open, s.slate.closedIn, s.slate.held = false, s.current.configID, 0
	s.slate.closedAt = s.slate.through
	return errors.Join(err, s.current.writer.PublishFiller(false,
		timing.InstantOfSegment(s.current.grid.Config(), s.slate.through)))
}

// # GEN-8's remainder comes from here too, and that is the whole of AD-7
//
// The packager decides *that* a position fell short and *where*; what covers the
// rest of it is answered below, from the same generator, the same Configuration
// and the same api.SlateTarget the switchover above fills a lost track from. The
// two are otherwise unrelated and deliberately share no state: Conceal never
// reads the detector, never opens a filler span, and runs on a channel whose
// input is live and whose tracks are all present. A slate path inside
// internal/packager was the alternative and is the second filler path AD-1
// exists to prevent.
//
// It is a pull rather than a push, which is what keeps it safe from where it is
// called: the packager asks while it is closing a segment, so an answer that
// delivered units back through the sink would re-enter the fragmenter mid-close.
// Everything here is a read of the Configuration plus a pure Generate.
//
// A concealed position is *not* marked filler. MarkFiller is what makes the
// durable tiers refuse a position so a read regenerates it (AD-6, ARC-2), and a
// position that holds real media up to the damage cannot be regenerated from the
// Configuration — only its tail could. So the segment is stored whole, the way
// every other segment carrying real content is.

// Conceal implements packager.Concealer: the frames that cover the remainder of
// a segment whose media stopped short of it (GEN-8).
//
// Every refusal is a nil slice rather than an error, which is the seam's own
// contract: "nothing here can cover this" means the position is published short,
// and short is the policy that invents nothing. Returning an error instead would
// lose a position that holds real media because the *concealment* failed.
func (s *Sink) Conceal(request packager.Concealment) ([]api.MediaUnit, error) {
	if s.current == nil {
		return nil, nil
	}
	switch request.Policy {
	case packager.PolicyPad:
		return s.padded(request), nil
	case packager.PolicySplice:
		return s.spliced(request), nil
	}
	return nil, nil
}

// spliced is the slate the generator would have filled this position with, laid
// from its own segment start.
//
// The whole segment's run is returned and the packager takes the head of it that
// fits. That is not a rounding convenience: the run opens on an IDR, and a
// remainder that started at the P_Skip whose position it happens to occupy would
// reference a picture the damaged segment never carried — a spliced tail that
// does not decode is exactly what this policy exists to avoid.
//
// Elapsed is zero because nothing is elapsing: GEN-8 is one damaged position on
// a live channel, not an outage being counted (AD-7). The overlay therefore
// reads at its start value for every splice, which is also what makes two nodes
// splicing the same position produce the same bytes (HA-4).
func (s *Sink) spliced(request packager.Concealment) []api.MediaUnit {
	if s.options.Slate == nil || !s.slate.fillable[request.Track] {
		return nil
	}
	target, described := s.concealTarget(request.Track)
	if !described {
		return nil
	}
	units, err := s.options.Slate.Generate(target, api.SlateSpan{
		FirstSegment: request.Segment,
		Segments:     1,
	})
	if err != nil {
		return nil
	}
	return units
}

// padded is the last decodable picture held on screen to the boundary.
//
// The codecs need different things and none of them is a repeat of the sample's
// bytes. A coded video frame repeated verbatim would be the same *coded* picture
// again — a second I or P frame carrying the encoder's own numbering, which is a
// duplicate the decoder is entitled to reject — so what is coded instead is a run
// of skipped frames continuing the real stream's counter (internal/slate's
// RepeatAVC and RepeatHEVC, and the reason each takes the last sample rather
// than a count). An AAC frame is independently decodable and carries no counter,
// so the last one repeated is the honest "the same sound again" and needs no
// encoder at all.
//
// The frames are coded against the parameter sets the decoder has in force,
// which on AVC are the last ones the stream carried in band rather than the
// Configuration's own: an absorbed epoch changes the first and not the second
// (#371).
func (s *Sink) padded(request packager.Concealment) []api.MediaUnit {
	if len(request.Last) == 0 || request.Step <= 0 {
		return nil
	}
	sets, stated := s.observed.sets[request.Track]
	if !stated {
		return nil
	}
	if s.current != nil {
		sets = s.current.inForce(request.Track, sets)
	}
	count := int((request.To - request.From + request.Step - 1) / request.Step)
	if count <= 0 {
		return nil
	}

	var payloads [][]byte
	switch sets.Codec {
	case api.CodecAVC:
		repeats, err := slate.RepeatAVC(sets, request.Last, request.Latest, count)
		if err != nil {
			// Categorical, per api.ErrUnsupportedCodec: an SPS this build
			// cannot code a P_Skip against, or a last sample whose slice
			// header cannot be read. Publishing the position short beats
			// publishing a frame whose numbering is a guess.
			return nil
		}
		payloads = repeats
	case api.CodecHEVC:
		// The HEVC arm of the same statement. What it continues is a picture
		// order count rather than a frame_num, which is internal/slate's
		// business; what is here is only that the codec chooses the coder.
		repeats, err := slate.RepeatHEVC(sets, request.Latest, count)
		if err != nil {
			return nil
		}
		payloads = repeats
	case api.CodecAAC:
		payloads = make([][]byte, count)
		for i := range payloads {
			payloads[i] = request.Last
		}
	default:
		return nil
	}

	units := make([]api.MediaUnit, 0, len(payloads))
	at := request.From
	for _, payload := range payloads {
		units = append(units, api.MediaUnit{
			TrackID: request.Track,
			Payload: payload,
			// A repeated frame decodes when it is shown and is never
			// reordered, so the two times are one number.
			PTS: at,
			DTS: at,
		})
		at += request.Step
	}
	return units
}

// concealTarget is slateTarget for a track named rather than held: the packager
// asks about a TrackID, and the spec that answers is this Configuration's.
func (s *Sink) concealTarget(track api.TrackID) (api.SlateTarget, bool) {
	for _, declared := range s.presentTracks() {
		if declared.id == track {
			return s.slateTarget(declared)
		}
	}
	return api.SlateTarget{}, false
}
