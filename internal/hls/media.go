package hls

import (
	"fmt"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A media playlist is the one place the two protocols genuinely differ in kind
// rather than in spelling. DASH's $Number$ mode hands a client arithmetic — a
// start number, a duration and an availabilityStartTime — and lets it derive every
// segment URL itself, which is why an MPD is nearly static and a missing segment
// is simply a 404. HLS has no template: the playlist enumerates, so this renderer
// has to compute the same set of numbers a DASH client would have computed, and
// state them.
//
// It computes them from the grid and the view instant, never from the store. That
// is not an optimization, it is ARC-3: a playlist is a pure function of
// api.ManifestInput, so a view-role node with no channels running renders the same
// bytes as the node that produced the segments. The store's opinion about which
// segments exist would be a second source of truth, and it is the one that cannot
// be replayed from a log.
//
// A segment the packager never produced would otherwise be listed and 404, which
// is DASH's mechanism (ADR-0012) but not a safe one for HLS: a playlist entry that
// 404s tells a client nothing, so both reference players observed retrying the
// same dead segment forever rather than considering another rendition — see
// 12-manual-verification-players.md. EXT-X-GAP is the fix: a segment inside a
// api.SegmentsMissing span is still listed, with the duration the grid says it
// should have had, but flagged so a client skips it and is free to switch away
// from the rendition carrying it.
//
// A discontinuity is the second thing this file states from the events rather
// than computes from the grid: every Interval beyond a Configuration's first is
// a re-anchor (TIME-8), every Configuration after the first takes over from one,
// and EXT-X-DISCONTINUITY plus EXT-X-DISCONTINUITY-SEQUENCE are how a playlist
// tells a client its media-time bookkeeping resets there.
//
// The window this file projects is a window over time and may span more than one
// Configuration — see configuration.go for why, and for the rule it shares with
// internal/dash's Periods.

// instantLayout is how this package renders an instant in an error message. The
// tags themselves use the library's RFC 3339 layout, which is what EXT-X-PROGRAM-
// DATE-TIME requires.
const instantLayout = time.RFC3339

// mediaPlaylistVersion is the protocol version every media playlist this package
// renders requires. EXT-X-MAP in a playlist that is not I-frames-only is version 6,
// and every rendition here has a CMAF init, so there is no lower case.
//
// The multivariant playlist declares at least this much even though its own tags
// need far less: a client that cannot parse a rendition cannot play the ladder that
// points at it, so a ladder claiming a lower bar than the documents it names is a
// claim no client can act on. The media renderer derives its own version from its
// contents rather than from this constant, and a test holds the two equal — so the
// constant cannot quietly fall behind the tags.
const mediaPlaylistVersion uint8 = 6

// renderMedia renders one track's sliding live window.
func renderMedia(in api.ManifestInput) ([]byte, string, error) {
	lock, err := project(in)
	if err != nil {
		return nil, "", err
	}

	ref, err := soleTrack(in, lock)
	if err != nil {
		return nil, "", err
	}

	chain := configurations(in, lock, viewInstant(in))
	runs, seq := mediaRuns(in, listable(chain, ref.Track), ref.Track)

	count := uint(0)
	for _, run := range runs {
		count += run.listed.count()
	}

	// The window size is what the window holds, so the library's sliding-window
	// path always runs and the playlist is a live one even when it is momentarily
	// empty — a channel whose oldest Configuration opened this second has no
	// complete segment yet, and that is a playlist a client reloads rather than
	// an error.
	playlist, err := m3u8.NewMediaPlaylist(max(count, 1), max(count, 1))
	if err != nil {
		return nil, "", fmt.Errorf("hls: sizing %s's playlist to %d segments: %w", ref.Track, count, err)
	}

	// EXT-X-MEDIA-SEQUENCE is the grid position of the first segment listed, and
	// it stays the grid position for every later segment because the run this
	// document lists is contiguous: HLS numbers each segment as the previous plus
	// one, so contiguity is what makes a media sequence number mean the same
	// wall-clock instant on every rendition (PKG-6) — and it holds across a
	// Configuration boundary because a Configuration's positions stop exactly
	// where its successor's begin (see configuration.go). It has to be set before
	// the first append: the library numbers appended segments from it.
	playlist.SeqNo = uint64(seq)

	// TARGETDURATION comes from d rather than from the segments in this window, and
	// the difference matters twice. The tag MUST NOT change over a playlist's
	// lifetime, and an audio window whose segments happened to be a frame short
	// would otherwise declare a different figure from the next window. And a client
	// derives its reload interval from it, so a value that moved would move the
	// polling cadence of every player at once.
	playlist.SetTargetDuration(targetDuration(in.Grid))

	// The document's own EXT-X-MAP is the init of whichever Configuration owns
	// the first segment listed, and each Configuration after it states its own on
	// its first segment. An init is immutable *within* a Configuration, which is
	// what the configID in its path guarantees (ADR-0004) — so a boundary is a new
	// path, and EXT-X-MAP is the tag that says an init changes mid-playlist: it
	// applies to the segments following it until the next one.
	//
	// With nothing listed at all there is no first segment to take it from, and
	// the Configuration in force is the answer: it is the one a client that
	// reloads into a populated playlist will be reading.
	head := ref
	headConfig := lock.ConfigID
	if len(runs) > 0 {
		head, headConfig = runs[0].init, runs[0].span.configID
	}
	playlist.SetDefaultMap(initURI(headConfig, head), 0, 0)

	breaks := discontinuities(in, chain)
	playlist.DiscontinuitySeq = discontinuitySeq(breaks, seq)

	dated := false
	for _, run := range runs {
		extinf := float64(run.span.grid.SegmentDuration) / float64(run.span.grid.Timescale)
		for seg := run.listed.first; seg <= run.listed.last; seg++ {
			if err := playlist.Append(segmentURI(run.span.configID, ref.Track, seg), extinf, ""); err != nil {
				return nil, "", fmt.Errorf("hls: listing segment %d of %s: %w", seg, ref.Track, err)
			}

			// A discontinuity is stated on the segment that begins the
			// re-anchored Interval, or the Configuration that takes over —
			// before the gap tag, because a client reads the tags in document
			// order and the two are independent facts about the same segment.
			if breaks.has(seg) {
				if err := playlist.SetDiscontinuity(); err != nil {
					return nil, "", fmt.Errorf("hls: marking segment %d of %s discontinuous: %w",
						seg, ref.Track, err)
				}
			}

			// EXT-X-GAP: the packager's deadline backstop completed this span
			// short or not at all, and the bytes at this number 404. Stated
			// rather than simply omitted, because omitting it is what left both
			// reference players retrying a dead rendition forever
			// (12-manual-verification-players.md) — a client that is told to
			// skip a gap is free to consider another variant instead.
			if run.gaps.has(seg) {
				if err := playlist.SetGap(); err != nil {
					return nil, "", fmt.Errorf("hls: marking segment %d of %s a gap: %w", seg, ref.Track, err)
				}
			}

			if seg == run.listed.first {
				// The library writes a segment's EXT-X-MAP only where it differs
				// from the one in force, so restating the first Configuration's
				// on its own first segment costs no tag and the boundary
				// produces exactly one.
				if err := playlist.SetMap(initURI(run.span.configID, run.init), 0, 0); err != nil {
					return nil, "", fmt.Errorf("hls: naming the init for segment %d of %s: %w",
						seg, ref.Track, err)
				}
			}

			if dated {
				continue
			}
			dated = true
			// EXT-X-PROGRAM-DATE-TIME on the first segment and nowhere else.
			// Every later segment's date is the previous one plus its EXTINF,
			// and on a wall-clock grid that derivation is exact — so repeating
			// the tag would restate a fact the client already has.
			if err := playlist.SetProgramDateTime(instantOf(run.span.grid, seg)); err != nil {
				return nil, "", fmt.Errorf("hls: dating segment %d of %s: %w", seg, ref.Track, err)
			}
		}
	}

	playlist.SetVersion(minVersion(playlist))
	return []byte(playlist.String()), contentType, nil
}

// mediaRun is one Configuration's contribution to the playlist: the positions it
// lists, which of them are gaps, and the init the segments under it are parsed
// with.
type mediaRun struct {
	span   configSpan
	init   api.InitRef
	listed span
	gaps   segments
}

// mediaRuns is the whole document's segment list, Configuration by
// Configuration, plus the media sequence number it starts at.
//
// The live window is two bounds. The upper one is the newest *complete*
// segment: segment N covers [d·N, d·(N+1)), so at the view instant the segment
// containing it is still being written — the origin will serve it, growing, to a
// client that asks (OUT-7), but listing it with a full EXTINF would tell a
// player a duration the bytes do not have yet. That is the same instant DASH
// makes a segment available at, so the two protocols advertise one live edge.
// The lower one is the window the caller asked for, which knows nothing about
// when the channel started; without a floor a channel two segments old would
// advertise a minute of positions nothing ever wrote.
//
// Each Configuration's run is those two bounds narrowed to that Configuration:
// below by its handover, which is the first position it can have produced, and
// above by the position its successor takes over at. A closed Configuration is bounded by nothing else, and that is
// the strongest bound there is rather than a gap in the evidence — nothing
// beyond the handover belongs to it at all, and everything below the handover it
// did not produce has been recorded missing, because a Configuration that ends
// has no late segments left for the grace to protect (internal/packager's
// closeMissingSpan). The per-track evidence in api.ManifestInput describes the
// Configuration the projection landed on and nobody else, so it is spent on that
// one alone.
//
// The retention floor is spent only when the Configuration in force is also the
// oldest one actually listed, and that is not the same rule as the watermark's
// beside it.
// A floor raises the bottom of a run; applied to the newest of two runs it would
// leave a hole in the middle of the document, and a media playlist has no way to
// express one — the media sequence number of every segment after the hole would
// stop being its grid position. Applying it to the document as a whole is worse:
// a Configuration that started ten seconds ago reports a floor ten seconds back,
// which is its own handover, so a document-wide floor would drop the previous
// Configuration entirely and undo this change at every boundary. That is the same
// clamp internal/dash's timeShiftBufferDepth makes and for the same reason. What
// it costs is the case where a node has genuinely let go of the live
// Configuration's own early positions within one window of its birth — a spill
// volume that filled — where those positions are listed and 404 until the older
// Configuration leaves the window.
//
// The sequence number is the first position listed. With nothing listed at all
// it is where the live Configuration's window would have begun, which is what a
// client polling an empty playlist reads and what it will see the first real
// segment numbered from.
func mediaRuns(in api.ManifestInput, spans []configSpan, track api.TrackID) ([]mediaRun, int64) {
	edge := viewInstant(in)
	if !in.Window.To.IsZero() && in.Window.To.Before(edge) {
		edge = in.Window.To
	}

	runs := make([]mediaRun, 0, len(spans))
	empty := int64(0)
	for _, config := range spans {
		listed := span{first: 0, last: segmentAt(config.grid, edge) - 1}
		if !in.Window.From.IsZero() {
			listed.first = segmentAt(config.grid, in.Window.From)
		}
		if config.handover > listed.first {
			listed.first = config.handover
		}
		if listed.first < 0 {
			// No grid position precedes the grid's own origin.
			listed.first = 0
		}
		if config.bounded() && config.bound-1 < listed.last {
			listed.last = config.bound - 1
		}

		// The gaps are computed against the predictive edge and the run is then
		// trimmed against them, in that order: a position is listed when it is
		// known produced *or* known missing, and trimming needs to know which of
		// the two a position at the top is. A span still open extends to this
		// Configuration's own edge, which for a closed one is its handover.
		gaps := missingSegments(in, config.configID, track, listed.last)
		if config.current {
			if len(runs) == 0 {
				listed.first = retainedFrom(in, track, listed)
			}
			listed.last = packagedThrough(in, track, listed, gaps)
		}
		if config.current {
			empty = listed.first
		}
		if listed.count() == 0 {
			// A Configuration whose positions have all left the window lists
			// nothing, and a Configuration that lists nothing is not in a
			// playlist — which is how this document stays bounded. It is the
			// same rule internal/dash's inWindow states as a step, arriving
			// here as a consequence: an MPD has to keep the Period element,
			// because a Period@start that appeared and disappeared would be an
			// illegal update, and a playlist has no element to keep.
			continue
		}
		runs = append(runs, mediaRun{
			span: config, init: config.inits[track], listed: listed, gaps: gaps,
		})
	}
	if len(runs) > 0 {
		return runs, runs[0].listed.first
	}
	return nil, empty
}

// segments is a set of grid positions rendered as a lookup rather than a walk,
// since the loop above tests membership once per listed segment.
type segments map[int64]bool

func (s segments) has(seg int64) bool { return s[seg] }

// missingSegments is every grid position a api.SegmentsMissing span for this
// track and Configuration covers, extended to liveEdge for a span still open.
//
// internal/packager only ever appends two rows for one outage — one when the
// span opens, one amending it with the true extent when the track recovers or
// the Configuration ends (ADR-0004's row budget: a few per channel per day,
// never per-segment) — so a span with exactly one recorded row is, by
// construction, one that has not closed yet. Its own recorded To is therefore
// a lower bound rather than the current truth, and extending it to this
// document's own live edge is free: it is the same computation this function's
// caller already does for every other segment in the window. A span with a
// second row has closed, and its own recorded To is exact — extending past it
// would relabel real, healthy segments a track produced after recovering.
//
// It still reads the events and nothing else, which is ARC-3's whole point: a
// media playlist for a dead rendition renders identically whether the request
// reaches a live channel or a stateless view with nothing running — liveEdge
// is derived from Window and NowMS exactly as the rest of this file's segment
// numbering is, never from a clock or the store.
func missingSegments(in api.ManifestInput, configID api.ConfigID, track api.TrackID, liveEdge int64) segments {
	type span struct {
		to   int64
		rows int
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
		if missing.To > s.to {
			s.to = missing.To
		}
	}

	out := segments{}
	for from, s := range byFrom {
		to := s.to
		if s.rows == 1 && liveEdge+1 > to {
			to = liveEdge + 1
		}
		for seg := from; seg < to; seg++ {
			out[seg] = true
		}
	}
	return out
}

// discontinuities is the grid position of every point in the presentation at
// which a client's media-time bookkeeping resets. There are two kinds and they
// are one set, because a client counts them without caring which it is looking
// at:
//
//   - Every Interval beyond a Configuration's first, each of which is a
//     re-anchor (TIME-8). A Configuration's opening Interval is not one of
//     these, and nothing else ends an Interval — a key rotation is contiguous.
//   - Every Configuration in the chain but the oldest, at the position its
//     numbering takes over. A new Configuration means a new init and a fresh
//     media timeline, which is exactly what EXT-X-DISCONTINUITY announces.
//
// It is taken over the whole chain rather than over the Configurations this
// document happens to list, because EXT-X-DISCONTINUITY-SEQUENCE counts the
// boundaries a client has already passed. Reading only the Configuration in
// force — which is what this did before a playlist could span two — made the
// sequence go *backwards* at every reconfiguration: the previous
// Configuration's re-anchors simply stopped being counted. A media sequence
// going backwards is a client's worst case, and a discontinuity sequence going
// backwards is the same statement about the other counter.
func discontinuities(in api.ManifestInput, chain []configSpan) segments {
	grids := make(map[api.ConfigID]api.GridConfig, len(chain))
	out := segments{}
	for i, config := range chain {
		grids[config.configID] = config.grid
		if i > 0 {
			out[config.handover] = true
		}
	}
	for _, event := range in.Events {
		opened, ok := event.(api.IntervalOpened)
		if !ok || opened.IntervalID <= 1 {
			continue
		}
		grid, described := grids[opened.ConfigID]
		if !described {
			// A Configuration the chain does not carry is one that has not
			// opened at the view instant, or one above the projection's lock. It
			// has no positions in this document and no boundary a client has
			// passed.
			continue
		}
		out[segmentAt(grid, opened.Anchor.At)] = true
	}
	return out
}

// discontinuitySeq is how many discontinuities happened before the window's
// first listed segment — EXT-X-DISCONTINUITY-SEQUENCE, which lets a client that
// joins mid-window still count discontinuities correctly from a playlist that
// no longer lists the segments where the earlier ones landed.
//
// Strictly before, which is what keeps it consistent as the window slides onto a
// boundary and then past it. A segment's own discontinuity sequence number is
// this value plus the number of EXT-X-DISCONTINUITY tags preceding its URI, so
// while the boundary segment is listed it carries its own tag and this stays
// where it was; the instant that segment leaves the window the tag goes with it
// and this takes it over. The number a client computes for any one segment never
// moves.
func discontinuitySeq(breaks segments, first int64) uint64 {
	var seq uint64
	for seg := range breaks {
		if seg < first {
			seq++
		}
	}
	return seq
}

// soleTrack is the one track a media playlist describes.
//
// The track selector is a narrowed Inits and nothing else: api.ManifestInput has
// no track field, and a media playlist for one rendition genuinely is a function
// of {grid, that track's init, events, window}. Refusing anything but exactly one
// is what keeps that narrowing an invariant rather than a convention — a whole
// ladder handed to this renderer would otherwise silently become whichever
// rendition the map iterated first.
func soleTrack(in api.ManifestInput, lock api.TimingLock) (api.InitRef, error) {
	if len(in.Inits) != 1 {
		return api.InitRef{}, fmt.Errorf(
			"hls: a media playlist describes one track, but configuration %d was rendered with %d",
			lock.ConfigID, len(in.Inits))
	}
	for _, ref := range in.Inits {
		return ref, nil
	}
	return api.InitRef{}, fmt.Errorf("hls: configuration %d has no track to render", lock.ConfigID)
}

// span is the inclusive run of grid positions a playlist lists.
type span struct{ first, last int64 }

// count is how many segments the run holds; zero when it is empty.
func (s span) count() uint {
	if s.last < s.first {
		return 0
	}
	return uint(s.last - s.first + 1)
}

// packagedThrough is a run's upper bound corrected by evidence: the newest
// position this track's packaging has reached, or — above that — the newest one a
// recorded missing span accounts for.
//
// mediaRuns' own bound is predictive. It says a position is listed once its
// nominal end has passed, which is true of a healthy track and is exactly what an
// outage falsifies: the packager cannot call a position missing until d·(N+1) plus
// a grace has elapsed, or a merely late segment would be marked, so between those
// two instants the predictive bound advertises a position nothing wrote. A client at the
// live edge fetches the moment the playlist advertises, so it lands there whenever
// it refreshes into it, and a bare 404 on a rendition with no alternate is fatal to
// hls.js — onErrorOut escalates an unresolved penalty-box action unless the detail
// is FRAG_GAP, which is the exemption EXT-X-GAP buys and silence does not
// (17-manual-verification-players-phase-4.md).
//
// So the top of the window is walked down while a position is neither known
// reached nor known missing, and the two evidence sources are read in that order
// because they answer different questions: api.ManifestInput.PackagedThrough says
// the bytes are there or arriving, and a api.SegmentsMissing span says they are not
// and the client should skip them. Trimming a marked position would be the regression this
// change must not make — EXT-X-GAP is what lets a client leave a dead rendition
// (Phase 3's item 3), so an outage still lists its whole marked run and only the
// unaccounted head comes off.
//
// A track with no entry has nobody claiming anything about it, and the bound is
// left predictive: that is a golden test, an adapter compiled before the field
// existed, and a view service with no checkpoint. In healthy operation nothing is
// withheld and no latency is spent, because the watermark counts the segment
// currently being written and so is always at or past the newest position this
// bound would list — see api.ManifestInput.PackagedThrough for why counting only
// completed segments would have cost a position for as long as ADR-0002's snap
// residual, in every cell.
func packagedThrough(in api.ManifestInput, track api.TrackID, listed span, gaps segments) int64 {
	watermark, claimed := in.PackagedThrough[track]
	if !claimed {
		return listed.last
	}
	last := listed.last
	for last >= listed.first && last > watermark && !gaps.has(last) {
		last--
	}
	return last
}

// retainedFrom is a run's lower bound corrected by evidence, exactly as
// packagedThrough corrects its upper one — the same shape at the other end of
// the window, and deliberately the same shape, because the two failures are one
// failure. A position above the watermark is one nothing has begun writing; a
// position below the floor is one whose bytes this node has let go. Both are
// bare 404s inside an advertised window, which is what hls.js escalates to a
// fatal error on a rendition with no alternate.
//
// mediaRuns' own lower bound is what the operator asked for — the view instant
// less the configured window — and that is a request rather than a fact once
// segments live somewhere other than RAM. A spill volume that fills refuses the
// pack it had open, and the positions in it stop being fetchable as soon as the
// hot tail passes them while the window goes on naming them (measured: 30 of 59
// advertised positions returning 404, in steady state, with every signal green).
//
// It raises and never lowers. A node that happens to hold more than the operator
// asked for still advertises what was asked for: the floor narrows a window, it
// does not widen one, and a manifest offering extra depth would be answering a
// question nobody put.
//
// Unlike the trim at the top, a marked gap does not stop it. EXT-X-GAP exists so
// a client can skip a position and consider another variant, which needs the
// position to be inside the playlist — and a position below the floor is not
// inside anything, it is behind the start of the document. Listing a gap there
// would state a duration for a segment no client will ever reach.
//
// A track with no entry leaves the bound where the operator put it: a golden
// test, an adapter compiled before the field existed, and a view service with no
// local tier all get exactly today's playlist.
func retainedFrom(in api.ManifestInput, track api.TrackID, listed span) int64 {
	floor, claimed := in.RetainedFrom[track]
	if !claimed || floor <= listed.first {
		return listed.first
	}
	return floor
}

// segmentAt is the grid position of an instant: floor((t - availabilityStart) / d),
// the same arithmetic ADR-0002 fixes and the packager applies.
func segmentAt(grid api.GridConfig, at time.Time) int64 {
	return floorDiv(timing.TicksIn(at.Sub(grid.AvailabilityStart), grid.Timescale), grid.SegmentDuration)
}

// instantOf inverts segmentAt: the wall-clock instant segment N starts at.
//
// The whole seconds are scaled separately from the remainder because the obvious
// one-line form overflows an int64 for any instant within decades of now — the
// same split internal/timing makes, and for the same reason.
func instantOf(grid api.GridConfig, seg int64) time.Time {
	ticks := seg * grid.SegmentDuration
	seconds := floorDiv(ticks, grid.Timescale)
	remainder := ticks - seconds*grid.Timescale
	return grid.AvailabilityStart.
		Add(time.Duration(seconds) * time.Second).
		Add(time.Duration(remainder) * time.Second / time.Duration(grid.Timescale))
}

// targetDuration is d rounded to the nearest second, which is what
// EXT-X-TARGETDURATION means from protocol version 6 onwards. It is never zero: a
// playlist declaring a target of nothing is one a client polls without pause.
func targetDuration(grid api.GridConfig) uint {
	d := time.Duration(grid.SegmentDuration) * time.Second / time.Duration(grid.Timescale)
	if rounded := (d + time.Second/2) / time.Second; rounded > 1 {
		return uint(rounded)
	}
	return 1
}

// segmentURI and initURI mirror the storage key one-to-one:
// channel/{configID}/{track}/{number} (ARC-1). A URL, a store key and a grid
// position are therefore the same identifier all the way to the player, and a CDN
// caches each segment once however the two protocols are mixed — which is what
// makes "one packaging, several protocols" a property of the bytes rather than a
// claim in a document.
//
// The paths are relative to the playlist's own directory, which is the channel's
// hls/ prefix, so they climb one level exactly as internal/dash's do from dash/.
func segmentURI(configID api.ConfigID, track api.TrackID, seg int64) string {
	return fmt.Sprintf("../%d/%s/%d.m4s", configID, track, seg)
}

func initURI(configID api.ConfigID, ref api.InitRef) string {
	return fmt.Sprintf("../%d/%s/init-%d.mp4", configID, ref.Track, ref.Version)
}

// viewInstant is the instant the caller asked to be described. It is a parameter
// and never a clock reading, which is the whole of NFR-5's separation as it
// reaches this package.
func viewInstant(in api.ManifestInput) time.Time { return time.UnixMilli(in.NowMS).UTC() }

// floorDiv is integer division that rounds towards negative infinity. Go's /
// truncates towards zero, which would put an instant one tick before the grid
// origin into segment 0 alongside the tick after it.
func floorDiv(a, b int64) int64 {
	quotient := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		quotient--
	}
	return quotient
}
