package timing

import (
	"math"
	"slices"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// This file is the Configuration-chain projection both manifest renderers walk:
// which Configuration owns which run of grid positions at a view instant, and
// the evidence corrections both documents apply to a listed run. It lives here
// because it is timeline arithmetic over the event log, which is this package's
// charter — protocol policy (a Period's stable @start, a playlist's contiguous
// numbering, S runs versus EXT-X-GAP) stays in internal/dash and internal/hls.
// The two renderers sharing one projection is what keeps them from disagreeing
// about where a Configuration ends.

// OpenBound is the bound of the Configuration no later one follows: the live
// one, which a document leaves open rather than closing at the view instant.
const OpenBound = int64(math.MaxInt64)

// DeadlineGraceSegments is the lateness the packager's deadline backstop allows
// a position before it gives up on it, counted in whole grid positions (PKG-5):
// one segment of lateness plus ADR-0002's snap residual, which is the one number
// the backstop has to bound the residual by.
//
// It lives here because three files have to agree about it and disagreeing is
// exactly how an EXT-X-GAP comes to be advertised over bytes the origin serves.
// internal/packager waits it out before recording a position missing;
// MissingSegments below extends a still-open span no further than it, because
// beyond it the backstop cannot yet have judged anything; and internal/channel's
// fill refuses to write below it, because at or under it the backstop already
// has. The three meet exactly at this number and never overlap.
//
// They meet only if they count it from one instant. On every channel that
// instant is the wall clock but on an hls-program-date-time one, where it is
// the origin's live edge (internal/ingest's Frontier, #1342): the packager is
// handed it by its caller, and the fill reads it beside the backstop on the
// same tick. MissingSegments below still counts from its view instant, which a
// renderer on that clock has to be handed instead (#1343).
//
// A push channel's instant is the wall clock less the age of the oldest
// datagram still waiting in an input's socket queue, and the wall clock once
// nothing waits (internal/ingest's Arrivals, #2265). Its renderers are not
// handed it, by the user's decision of 2026-11-21, so a push channel's
// documents do not change. That is a limit: while a reader is paused with a
// missing span already open, MissingSegments extends the span on the view
// instant, up to the pause ahead of what the backstop has ruled, and media or a
// fill landing in that reach takes the mark back as #21's did.
const DeadlineGraceSegments = int64(2)

// ConfigSpan is one Configuration's place in a rendered document: the run of
// grid positions its numbering owns, described against its own grid and inits.
type ConfigSpan struct {
	ConfigID api.ConfigID
	Grid     api.GridConfig
	Inits    map[api.TrackID]api.InitRef

	// Handover is the grid position this Configuration's numbering takes over
	// at — its earliest Interval's anchor — which is both where its content
	// starts and where the Configuration before it stops.
	Handover int64

	// Bound is the position the next Configuration takes over at, or OpenBound
	// when there is none. It is a handover and not an end: the live
	// Configuration runs to the live edge.
	Bound int64

	// Current reports whether this is the Configuration api.TimingLockAt landed
	// on. The per-track facts in api.ManifestInput keyed by track alone —
	// PackagedThrough, RetainedFrom, the measured bitrates — describe that
	// Configuration alone, so a span for an earlier one renders from the log
	// rather than from evidence about somebody else. The one fact keyed by
	// Configuration, RetainedFromByConfig, is each span's own (RetentionFloor).
	Current bool
}

// Bounded reports whether a later Configuration takes over from this one.
func (c ConfigSpan) Bounded() bool { return c.Bound != OpenBound }

// PassedBy reports whether the window starting at from has wholly passed this
// span: a bounded span whose bound is at or before from's segment. A zero from
// passes nothing. It is the one place the window-drop rule is written.
func (c ConfigSpan) PassedBy(from time.Time) bool {
	return !from.IsZero() && c.Bounded() && c.Bound <= SegmentAt(c.Grid, from)
}

// ConfigChain projects the chain of Configurations from the events, oldest
// first, ending on the one in force at the view instant. Bounds are not filled
// in (FillHandovers does that) and there is no fallback: an empty chain means
// every row the loop saw was one it could not describe, and each renderer
// states its own floor for that.
//
// Everything it needs is already in api.ManifestInput. Each ConfigurationOpened
// row carries its own Grid and Inits, and the origin queries the whole log
// rather than the window, so a second Configuration's grid and inits are on
// hand without a field being added above the renderers. The Configuration in
// force is described by the input rather than by its row, because the input's
// Inits may be narrowed to a single track — that narrowing is the whole of the
// track selector.
//
// Two rows may open one ConfigID: a channel restarting on a stream that matches
// the Configuration it left resumes it rather than minting a new one. The first
// row wins, because the handover is when the numbering took over and a
// resumption is not a handover.
func ConfigChain(in api.ManifestInput, lock api.TimingLock, now time.Time) []ConfigSpan {
	var spans []ConfigSpan
	seen := map[api.ConfigID]bool{}
	for _, event := range in.Events {
		opened, ok := event.(api.ConfigurationOpened)
		if !ok || opened.Opened.After(now) || opened.ConfigID > lock.ConfigID || seen[opened.ConfigID] {
			continue
		}
		seen[opened.ConfigID] = true
		span := ConfigSpan{
			ConfigID: opened.ConfigID,
			Grid:     opened.Grid,
			Inits:    InitsByTrack(opened.Inits),
			Bound:    OpenBound,
			Current:  opened.ConfigID == lock.ConfigID,
		}
		if span.Current {
			span.Grid, span.Inits = in.Grid, in.Inits
		}
		if span.Grid.Timescale <= 0 || span.Grid.SegmentDuration <= 0 {
			// A row that states no grid states no arithmetic either. Every
			// Configuration of a channel shares an availability start and a
			// timescale (TIME-1), but not a d: a segmentDuration change mints a
			// Configuration on a live node, and its row carries the new grid
			// (#498). Every row this tree's writer appends states its grid, so
			// the projection's own is only the floor for a log that does not,
			// rather than a reason to refuse the document.
			span.Grid = in.Grid
		}
		span.Handover = HandoverOf(in, opened.ConfigID, span.Grid, opened.Opened)
		spans = append(spans, span)
	}
	return spans
}

// FillBounds fills each span's bound from the takeover position of the next
// span kept, walking backwards so that kept spans have strictly increasing
// takeovers and each bound is the takeover of the one that actually follows.
//
// A Configuration can own nothing because ADR-0002 snaps an anchor *down* to a
// grid boundary: where two Configurations overlap the later one wins, so the
// earlier one is truncated — and truncated to nothing it is dropped. Backwards
// rather than forwards because a forward walk would leave the span before a
// dropped one bounded at a takeover no longer in the chain, claiming its
// neighbour's positions.
//
// A bound is a position on the span's own grid, not on its successor's (#533):
// both documents compare it with positions of the span it bounds. The takeover
// is restated through the instant it names (BoundOn), so a Configuration that
// changed segmentDuration is judged on the grid its own row recorded (#498).
//
// It is generic because internal/dash's Periods take over at start rather than
// Handover — same rule, different field — and the drop rule is the invariant
// that must exist exactly once.
func FillBounds[S any](
	spans []S, takeover func(S) int64, grid func(S) api.GridConfig, bounded func(S, int64) S,
) []S {
	kept := make([]S, 0, len(spans))
	next, nextGrid := OpenBound, api.GridConfig{}
	for i := len(spans) - 1; i >= 0; i-- {
		span := spans[i]
		bound := OpenBound
		if next != OpenBound {
			bound = BoundOn(grid(span), nextGrid, next)
			if takeover(span) >= bound {
				continue
			}
		}
		kept = append(kept, bounded(span, bound))
		next, nextGrid = takeover(span), grid(span)
	}
	slices.Reverse(kept)
	return kept
}

func FillHandovers(spans []ConfigSpan) []ConfigSpan {
	return FillBounds(spans,
		func(s ConfigSpan) int64 { return s.Handover },
		func(s ConfigSpan) api.GridConfig { return s.Grid },
		func(s ConfigSpan, bound int64) ConfigSpan { s.Bound = bound; return s })
}

// ListedSpan is a Configuration as a document lists it: its ConfigSpan, the
// position its Period starts at — its handover, or the grid origin for the
// oldest Configuration in the log — and whether that start is a takeover from
// an earlier Configuration.
type ListedSpan struct {
	ConfigSpan
	Start    int64
	Takeover bool
}

// Listed is the run of Configurations a document over this input lists at now,
// oldest first: ConfigChain, less every retired Configuration that left no
// inits to describe, each bounded by the start of the one that follows it, less
// every one the window has wholly passed.
//
// It is one rule for two readers, so they cannot disagree about it.
// internal/dash renders its Periods from it, and internal/output reads a
// retention floor for exactly these Configurations (#723): a retired row with
// no inits is not a Period, so the one before it is bounded by the next one
// that is, later than the chain alone would say, and a floor the origin skipped
// on the chain's bound was a floor the document then listed past.
//
// The oldest Configuration in the log takes over at the grid origin rather than
// at its own first content: there is no earlier numbering for it to hand over
// from, so it owns the grid from the epoch. It is the oldest in the *log* and
// not the oldest listed: a Period's @start must not move between two updates of
// a dynamic MPD.
//
// A Configuration with no inits is dropped because an AdaptationSet is what a
// Period is made of: a Period with no track to describe is not a shorter
// document but an invalid one. Bounds come from each kept span's start, by
// FillBounds' backwards walk, because a forward one would leave the span before
// a dropped one bounded at a start no longer in the document. A span leaves when
// its bound is no longer in the window, because every position it owns is below
// that one; the live span has no bound, so a channel with nothing listed still
// has one, and a document with no window keeps every span.
func Listed(in api.ManifestInput, lock api.TimingLock, now time.Time) []ListedSpan {
	chain := ConfigChain(in, lock, now)
	listed := make([]ListedSpan, 0, len(chain))
	for i, span := range chain {
		if !span.Current && len(span.Inits) == 0 {
			continue
		}
		start := span.Handover
		if i == 0 {
			start = 0
		}
		listed = append(listed, ListedSpan{ConfigSpan: span, Start: start, Takeover: i > 0})
	}
	listed = FillBounds(listed,
		func(s ListedSpan) int64 { return s.Start },
		func(s ListedSpan) api.GridConfig { return s.Grid },
		func(s ListedSpan, bound int64) ListedSpan { s.Bound = bound; return s })
	return slices.DeleteFunc(listed, func(s ListedSpan) bool { return s.PassedBy(in.Window.From) })
}

// BoundOn is a successor's takeover, a position on the successor's grid,
// restated as a bound on grid: the first position of grid that does not end at
// or before the instant the successor takes over. The grids share an origin and
// a timescale (TIME-1), so it is exact tick arithmetic, the translation
// internal/store's sweepStaleLocked makes; a pair that does not share them is
// translated through the wall-clock instant instead.
//
// It rounds down. A takeover off grid's boundaries falls inside one of grid's
// positions, and that position runs past the instant the successor took over
// and so past the instant the span's writer handed over. It is the same cell
// internal/packager's endingAt gives to whatever takes over, and on one grid it
// is the successor's own first position. The cost is that the part of that
// position before the takeover, less than one of grid's d, is listed by
// neither Configuration.
func BoundOn(grid, successor api.GridConfig, takeover int64) int64 {
	switch {
	case grid.SegmentDuration <= 0 || grid.Timescale <= 0 ||
		successor.SegmentDuration <= 0 || successor.Timescale <= 0:
		return takeover
	case grid.Timescale == successor.Timescale && grid.AvailabilityStart.Equal(successor.AvailabilityStart):
		return floorDiv(takeover*successor.SegmentDuration, grid.SegmentDuration)
	}
	return SegmentAt(grid, InstantOfSegment(successor, takeover))
}

// OccupiedOn is BoundOn read from the other side: occupied, a position a
// predecessor holds on its own grid prior, restated as the last position on grid
// a successor must not take over at. A successor on grid that takes over
// strictly after it is one BoundOn bounds the predecessor above occupied, so
// both renderers keep the predecessor's position; one that takes over at it or
// below would have the predecessor truncated through occupied.
//
// It is what timing.PushPast is handed when the predecessor's grid is not the
// successor's (#559). Positions count from the shared origin, so a raw position
// off a 2 s grid is about twice the same instant's position on a 4 s grid: read
// as a position on the 4 s grid it is decades ahead, and the push anchored a
// restarted channel in 2083. It rounds up where BoundOn rounds down: the
// position of grid that holds the end of occupied is the predecessor's still,
// unless it begins exactly there. On one grid it is occupied.
func OccupiedOn(grid, prior api.GridConfig, occupied int64) int64 {
	first := BoundOn(grid, prior, occupied+1)
	if BoundOn(prior, grid, first) > occupied {
		return first - 1
	}
	return first
}

// AnchoredAt is the one reading of where a Configuration's numbering takes
// over: the grid position its earliest Interval anchored to. Earliest and not
// latest, because a later Interval is a re-anchor inside the Configuration and
// a re-anchor moves no boundary. It reports false for a Configuration with no
// Interval on the log at all, and each caller states its own floor for that —
// the write side leaves the predecessor's claim alone, the renderers fall back
// to the instant the Configuration was opened at. One reading, shared by the
// write rule (internal/channel) and both documents (internal/dash,
// internal/hls), because a write rule derived from one reading and a document
// derived from another would be two answers to one question.
func AnchoredAt(events []api.TimelineEvent, configID api.ConfigID, grid api.GridConfig) (int64, bool) {
	for _, event := range events {
		interval, ok := event.(api.IntervalOpened)
		if !ok || interval.ConfigID != configID {
			continue
		}
		return SegmentAt(grid, interval.Anchor.At), true
	}
	return 0, false
}

// HandoverOf is the grid position a Configuration's numbering takes over at.
// It reads the events rather than the lock — a re-anchored Configuration's
// earliest Interval may be well before the one open now, and its segments are
// still in the window. A Configuration with no Interval falls back to the
// instant it was opened at; that fallback is not reachable from this tree's
// writer, which appends ConfigurationOpened and the Interval's row in one call.
func HandoverOf(in api.ManifestInput, configID api.ConfigID, grid api.GridConfig, opened time.Time) int64 {
	position, found := AnchoredAt(in.Events, configID, grid)
	if !found {
		position = SegmentAt(grid, opened)
	}
	if position > 0 {
		return position
	}
	return 0
}

// InitsByTrack indexes a Configuration's inits the way a renderer addresses
// them.
func InitsByTrack(inits []api.InitRef) map[api.TrackID]api.InitRef {
	byTrack := make(map[api.TrackID]api.InitRef, len(inits))
	for _, ref := range inits {
		byTrack[ref.Track] = ref
	}
	return byTrack
}

// SegmentRun is the inclusive run of grid positions a document lists.
type SegmentRun struct{ First, Last int64 }

// Count is how many segments the run holds; zero when it is empty.
func (r SegmentRun) Count() uint {
	if r.Last < r.First {
		return 0
	}
	return uint(r.Last - r.First + 1)
}

// SegmentDuration is d as a wall-clock duration: the one segment length every
// document derives its update cadence and target duration from.
func SegmentDuration(grid api.GridConfig) time.Duration {
	return time.Duration(grid.SegmentDuration) * time.Second / time.Duration(grid.Timescale)
}

// TargetDuration is d rounded to the nearest second, and never less than one:
// what EXT-X-TARGETDURATION means from protocol version 6 onwards, and so the
// unit RFC 8216 §6.2.2's three-target-duration bound on a live playlist is
// counted in. It is here rather than in internal/hls because the loader refuses
// a window shorter than that bound (#523) and must reach the same number from
// a document without depending on a renderer. It is never zero: a playlist
// declaring a target of nothing is one a client polls without pause.
func TargetDuration(d time.Duration) time.Duration {
	if rounded := (d + time.Second/2) / time.Second; rounded > 1 {
		return rounded * time.Second
	}
	return time.Second
}

// MissingSegments is the grid positions an api.SegmentsMissing span for this
// track and Configuration covers inside run, the run the caller lists — its
// First already raised by the window, the handover and any floor, its Last the
// edge — with a span still open extended to run.Last, read from the events and
// nothing else, which is what lets a document render identically whether the
// request reaches a live channel or a stateless view with nothing running
// (ARC-3).
//
// It enumerates nothing outside run, and that is a bound and not a
// convenience. A span's extent is a fact of the log and may be a restart's
// whole outage — a predecessor's tail runs to its successor's handover however
// late that came (#721) — and walking it all would cost every render one entry
// per position of the outage. One bound, the caller's, so the positions marked
// and the positions listed cannot come from two readings of the window. A
// caller asking about one position asks IsMissing, which walks nothing.
//
// internal/packager appends two rows for one outage — one when the span opens,
// one amending it with the true extent when the track recovers or the
// Configuration ends (closeMissingSpan) — and a resuming internal/channel run
// appends two more with the same From (unsettled). A span recorded under
// exactly one row has not closed yet, and its own To is a lower bound rather
// than the current truth. A span with a second row has closed, and its recorded
// extent is exact: extending past it would relabel real segments produced after
// recovery. A Configuration that ends with nothing open but positions its last
// completion never reached, an encoder restarted at another size, leaves
// exactly one row (closeMissingSpan amends an open span to two), and that span
// stays open: it is the caller's run, ending at the handover, that bounds it.
// An unkept span (api.SegmentsMissing.Unkept) is closed by construction, its
// two rows one value, so a From holding an unkept row is not extended here, nor
// adopted as an open span by a run resuming the Configuration
// (internal/channel's unsettled): a lone row, its second append refused by a
// closed log or a moved term or dropped by a hold gone Dropped, is read at its
// own extent (#2664). Other rows under the same From close it at their widest.
//
// The extension stops at the backstop's own frontier — DeadlineGraceSegments
// behind the view instant — and not at the live edge, because it is an estimate
// of what the backstop has resolved and the backstop cannot have resolved
// anything newer. Extending past it advertised a gap over the positions a fill
// was about to write and then took the mark back when the span closed, which is
// Apple's `gap mode not match previous playlist` (#21). A closed Configuration
// is unaffected: its own bound is far below the frontier, so the min keeps the
// two positions closeMissingSpan exists to state.
//
// Where the packager publishes what it ruled (api.ManifestInput.ResolvedThrough,
// an hls-program-date-time channel's), the extension is that ruling and not an
// estimate of it. That anchor's backstop rules on the origin's live edge, which
// runs behind the view instant by a lag that varies, so the estimate on the view
// instant ran ahead of it by that lag and took marks back as #21 did (#1343).
//
// grid is the Configuration's own, the grid its rows and run count on, and
// the frontier is taken on it too (#539). On the live grid it is a number on
// another d after a segmentDuration change: a retired span left open would stop
// short of its bound at a d increase and list its outage as segments that 404.
func MissingSegments(
	in api.ManifestInput, configID api.ConfigID, grid api.GridConfig, track api.TrackID, run SegmentRun,
) map[int64]bool {
	out := map[int64]bool{}
	for _, span := range missingSpans(in, configID, grid, track, run.Last) {
		for seg := max(span[0], run.First); seg < span[1]; seg++ {
			out[seg] = true
		}
	}
	return out
}

// IsMissing is MissingSegments asked about one position: whether a span covers
// seg, with the same extension of a span still open, at the cost of the rows
// rather than of the positions they span.
func IsMissing(
	in api.ManifestInput, configID api.ConfigID, grid api.GridConfig, track api.TrackID, liveEdge, seg int64,
) bool {
	for _, span := range missingSpans(in, configID, grid, track, liveEdge) {
		if span[0] <= seg && seg < span[1] {
			return true
		}
	}
	return false
}

// missingSpans is each recorded span's extent, [from, to), with a span still
// open extended as MissingSegments describes and every extent ending at
// liveEdge at the latest.
func missingSpans(
	in api.ManifestInput, configID api.ConfigID, grid api.GridConfig, track api.TrackID, liveEdge int64,
) [][2]int64 {
	type span struct {
		to     int64
		rows   int
		unkept bool
	}
	byFrom := map[int64]*span{}
	for _, event := range in.Events {
		missing, ok := event.(api.SegmentsMissing)
		if !ok || missing.ConfigID != configID || missing.Track != track {
			continue
		}
		s, tracked := byFrom[missing.From]
		if !tracked {
			s = &span{}
			byFrom[missing.From] = s
		}
		s.rows++
		s.unkept = s.unkept || missing.Unkept
		if missing.To > s.to {
			s.to = missing.To
		}
	}

	frontier := SegmentAt(grid, time.UnixMilli(in.NowMS).UTC()) - DeadlineGraceSegments
	if ruled, published := in.ResolvedThrough[configID][track]; published {
		frontier = ruled + 1
	}
	out := make([][2]int64, 0, len(byFrom))
	for from, s := range byFrom {
		to := s.to
		if reach := min(liveEdge+1, frontier); s.rows == 1 && !s.unkept && reach > to {
			to = reach
		}
		out = append(out, [2]int64{from, min(to, liveEdge+1)})
	}
	return out
}

// Shortfalls is every grid position an api.SegmentConcealed row for this track
// and Configuration completed under the short policy, with how far short of the
// grid's duration the row says the real media stopped — read from the events
// and nothing else, for MissingSegments' reason (ARC-3). It is what lets a
// document state the duration a segment actually has (#70): EXTINF is the
// segment's duration, and a position holding a quarter second advertised at
// its nominal 2 s is a player buffering a quarter second and starving.
//
// Only short contributes. A padded or spliced position has its tail covered
// (GEN-8), since one whose generator returned nothing for it is recorded short
// (#1412); a head it opened late on stays uncovered, and the row's one number
// cannot say how much of the shortfall was which, so the document advertises
// nominal and is over by that head.
// Where two rows name one position the later by At is the answer the packager
// stood by, whatever policy the earlier one named.
//
// It lives here rather than in internal/hls because it is the same arithmetic
// over the same log either renderer would do: HLS spends it on EXTINF, and a
// DASH SegmentTimeline would spend it on @d if one is ever rendered — the
// $Number$ template internal/dash writes has no per-segment duration and stays
// nominal, which is legal for a short segment.
func Shortfalls(in api.ManifestInput, configID api.ConfigID, track api.TrackID) map[int64]time.Duration {
	latest := map[int64]api.SegmentConcealed{}
	for _, event := range in.Events {
		concealed, ok := event.(api.SegmentConcealed)
		if !ok || concealed.ConfigID != configID || concealed.Track != track {
			continue
		}
		if held, seen := latest[concealed.Position]; !seen || !concealed.Concealed.Before(held.Concealed) {
			latest[concealed.Position] = concealed
		}
	}

	out := map[int64]time.Duration{}
	for position, concealed := range latest {
		if concealed.Policy == api.ConcealShort && concealed.Shortfall > 0 {
			out[position] = concealed.Shortfall
		}
	}
	return out
}

// PackagedThrough is a run's upper bound corrected by evidence: the newest
// position this track's packaging has reached, or — above that — the newest one
// a recorded missing span accounts for.
//
// The run's own bound is predictive: a position is listed once its nominal end
// has passed. The packager's marking is reactive and cannot fire until d·(N+1)
// plus a grace, so between those instants a document would claim a segment
// nothing began. The top of the run is walked down while a position is neither
// known reached nor covered by a recorded missing span; stopping at a covered
// position keeps the break that makes an outage visible at all. A track with no
// entry leaves the bound predictive — a golden test, an adapter compiled before
// the field existed, and a view service with no checkpoint.
func PackagedThrough(in api.ManifestInput, track api.TrackID, listed SegmentRun, gaps map[int64]bool) int64 {
	watermark, claimed := in.PackagedThrough[track]
	if !claimed {
		return listed.Last
	}
	last := listed.Last
	for last >= listed.First && last > watermark && !gaps[last] {
		last--
	}
	return last
}

// RetainedFrom is a run's lower bound corrected by evidence, exactly as
// PackagedThrough corrects its upper one: a position below the floor is one
// whose bytes this node has let go, and both ends are bare 404s inside an
// advertised window otherwise. It raises and never lowers — the floor narrows
// the window an operator configured, it does not widen one. A track with no
// entry leaves the bound where the caller put it.
//
// The floor is the span's own Configuration's (#723): a namespace's floor is a
// position on its own grid about its own bytes, so a retired span reads its
// entry in RetainedFromByConfig and only the span in force falls back to
// RetainedFrom, which describes that Configuration alone.
func RetainedFrom(in api.ManifestInput, span ConfigSpan, track api.TrackID, listed SegmentRun) int64 {
	floor, claimed := RetentionFloor(in, span, track)
	if !claimed || floor <= listed.First {
		return listed.First
	}
	return floor
}

// RetentionFloor is a span's own floor for one track, and whether anybody is
// claiming one: its entry in RetainedFromByConfig, or for the span in force its
// entry in RetainedFrom.
func RetentionFloor(in api.ManifestInput, span ConfigSpan, track api.TrackID) (int64, bool) {
	floor, claimed := in.RetainedFromByConfig[span.ConfigID][track]
	if !claimed && span.Current {
		floor, claimed = in.RetainedFrom[track]
	}
	return floor, claimed
}

// HeldFrom is run's first position raised past every api.SegmentsMissing span
// of this track and Configuration inside it: the floor of a run that is listed
// unbroken, as a thumbnail track's sheets are, and so can spend a span only by
// starting above it. A resume states one below the sheets the image track holds
// (#481, review-995 B2), and nothing else records a span on an image track.
// Read from the events, for MissingSegments' reason (ARC-3).
func HeldFrom(in api.ManifestInput, span ConfigSpan, track api.TrackID, run SegmentRun) int64 {
	first := run.First
	for _, missing := range missingSpans(in, span.ConfigID, span.Grid, track, run.Last) {
		if missing[0] <= run.Last && missing[1] > first {
			first = missing[1]
		}
	}
	return first
}

// NominalVideoBandwidth is the fallback @bandwidth/BANDWIDTH for an undeclared,
// unmeasured video track: a rough bits-per-pixel-per-second figure, rounded to
// the nearest 100 kbit/s. Derived from the paramsets and the grid so it is
// identical on every node, and rounded hard enough that nobody mistakes it for
// a measurement.
func NominalVideoBandwidth(width, height int, rate api.Rational) int {
	pixels := int64(width) * int64(height)
	if pixels <= 0 || rate.Num <= 0 || rate.Den <= 0 {
		return 1_000_000
	}

	// One twentieth of a bit per pixel per frame: about 1.2 Mbit/s for 720p25,
	// which is the right order of magnitude for the ladders this packages.
	bits := pixels * rate.Num / (rate.Den * 20)
	rounded := (bits + 50_000) / 100_000 * 100_000
	if rounded < 200_000 {
		return 200_000
	}
	return int(rounded)
}

// NominalAudioBandwidth is 64 kbit/s a channel, which is what a broadcast AAC
// ladder is built on. channels is never below 1: paramsets refuses an AAC
// channel_configuration of 0, and mp4ff's AC-3 and E-AC-3 ChannelInfo names at
// least one speaker for every acmod.
func NominalAudioBandwidth(channels int) int {
	return channels * 64_000
}

// ThumbnailCadence is k, the grid positions one thumbnail tile stands for:
// max(1, round(10 s / d)) (epic #477 O2, decided 2026-09-30). 2 s gives 5,
// 3.2 s gives 3 and 6 s gives 2. A tile is a position's first picture (PKG-6),
// so the cadence is a whole number of positions, and rounding keeps it about
// 10 s on every legal grid.
func ThumbnailCadence(grid api.GridConfig) int64 {
	if grid.Timescale <= 0 || grid.SegmentDuration <= 0 {
		return 1
	}
	const target = 10 // seconds
	return max(1, (target*grid.Timescale+grid.SegmentDuration/2)/grid.SegmentDuration)
}

// SheetTiles is how many tiles one thumbnail sheet holds, left to right (3x1,
// epic #477 PRD F1, decided 2026-09-30). internal/preview composes by it.
const SheetTiles = 3

// SheetSpan is 3k, the grid positions one thumbnail sheet stands for: SheetTiles
// tiles, one every k (ThumbnailCadence).
func SheetSpan(grid api.GridConfig) int64 {
	return SheetTiles * ThumbnailCadence(grid)
}

// SheetPosition is the grid position sheet s of a thumbnail track is stored
// under: its last tile's, s·3k + 2k for k positions a tile (ThumbnailCadence).
// The URL and $Number$ name the sheet; the store, the writer's watermark (O7),
// its partitions and its retention floor count in grid positions like every
// other track's (#481, V1). The stage writes by it and the origin reads by it;
// SheetsIn is the same key read the other way.
func SheetPosition(grid api.GridConfig, sheet int64) int64 {
	k := ThumbnailCadence(grid)
	return (sheet*SheetTiles + SheetTiles - 1) * k
}

// SheetsIn is the sheets whose SheetPosition is inside run, first to last, and
// false when there is none: what a renderer lists for a run of grid positions,
// so the newest sheet it lists is never past the track's watermark.
func SheetsIn(grid api.GridConfig, run SegmentRun) (first, last int64, ok bool) {
	span, lastTile := SheetSpan(grid), SheetPosition(grid, 0)
	if run.Last < lastTile {
		return 0, 0, false
	}
	last = (run.Last - lastTile) / span
	if run.First > lastTile {
		first = (run.First - lastTile + span - 1) / span
	}
	return first, last, first <= last
}

// SheetFrom is the first sheet whose SheetPosition is at or past position.
func SheetFrom(grid api.GridConfig, position int64) int64 {
	first, _, _ := SheetsIn(grid, SegmentRun{First: position, Last: math.MaxInt64})
	return first
}

// ImageBandwidth is the @bandwidth and BANDWIDTH of a thumbnail track whose one
// object, a width x height sheet, stands for sheet grid positions. Both
// renderers call it, so DASH and HLS cannot disagree about one track (#483,
// #484).
//
// A measured peak is the writer's: one object's bits over d, because it weighs
// every track's object as a segment. A sheet lasts sheet·d, so the peak is
// divided by sheet, rounded up so the figure never sits under the bytes. With
// nothing measured it is NominalVideoBandwidth's own rule at one picture per
// sheet·d, which adds no constant: the rule's 200 kbit/s floor is what it gives
// at any scrub-bar size, which is no ABR choice, since nothing switches on an
// image track's bitrate. A caller passes a zero peak for a Configuration no
// longer in force, as bandwidthOf states a declaration alone there.
func ImageBandwidth(peak int, grid api.GridConfig, sheet int64, width, height int) int {
	if peak > 0 && sheet > 0 {
		return int((int64(peak) + sheet - 1) / sheet)
	}
	return NominalVideoBandwidth(width, height, api.Rational{Num: grid.Timescale, Den: sheet * grid.SegmentDuration})
}
