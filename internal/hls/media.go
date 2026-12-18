package hls

import (
	"fmt"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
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

// mediaPlaylistVersion is the protocol version every media playlist declares at
// least. EXT-X-MAP in a playlist that is not I-frames-only is version 6, and
// every rendition here has a CMAF init.
//
// The I-frame playlist (PKG-12) declares it too, though its tags alone need
// only 5 — EXT-X-MAP in an I-frames-only playlist is a version-5 pair — because
// EXT-X-TARGETDURATION means something different below 6 (#607). From version 6
// on it is the longest segment rounded to the nearest second, which is what
// targetDuration states; in version 5 and earlier it is the longest segment
// with no rounding (draft-pantos-hls-rfc8216bis since -11), so at d = 2.002s an
// I-frame playlist declaring 5 would state a target of 2 over EXTINFs of 2.002,
// which is invalid there. One version, so one rounding rule, for every media
// playlist.
//
// The multivariant playlist declares at least this much even though its own tags
// need far less: a client that cannot parse a rendition cannot play the ladder that
// points at it, so a ladder claiming a lower bar than the documents it names is a
// claim no client can act on. The media renderer derives its own version from its
// contents and floors it here, and a test holds the two equal — so the constant
// cannot quietly fall behind the tags.
const mediaPlaylistVersion uint8 = 6

// renderMedia renders one track's sliding live window, or a programme's closed
// one (closed).
func renderMedia(in api.ManifestInput) ([]byte, string, error) {
	lock, err := project(in)
	if err != nil {
		return nil, "", err
	}

	ref, err := soleTrack(in, lock)
	if err != nil {
		return nil, "", err
	}

	// A thumbnail track's playlist lists sheets, not segments (image.go).
	switch _, kind := iframe.ParentOf(ref.Track); kind {
	case iframe.KindThumbnail:
		return renderImage(in, lock, ref)
	case iframe.KindNone, iframe.KindIFrame:
	}

	parent := parentOf(ref.Track)
	chain := configurations(in, lock, viewInstant(in))
	programme := !in.Window.To.IsZero()
	runs, seq := mediaRuns(in, documentSpans(in, chain, ref.Track), ref.Track, parent)
	if len(runs) == 0 {
		return nil, "", fmt.Errorf("hls: %s has no segment to list yet: %w", ref.Track, api.ErrNothingListed)
	}

	// A live window's runs are on the grid in force (listable's one-grid
	// rule), so every figure below is stated on in.Grid. A programme keeps
	// every grid its [From, To) spans (decision, user 2026-11-02, #1501), so
	// each run's boundaries are stated on its own grid and the target is the
	// largest d listed. If d rises while a programme airs, the target rises
	// with it once: the user's accepted deviation from RFC 8216 §6.2.1.
	gridOf := func(run mediaRun) api.GridConfig {
		if programme {
			return run.span.Grid
		}
		return in.Grid
	}
	breaksOn := func(run mediaRun) map[int64]bool {
		on := in
		on.Grid = gridOf(run)
		return discontinuities(on, chain)
	}

	count := uint(0)
	for _, run := range runs {
		count += run.listed.Count()
	}

	// The window size is what the window holds, so the library's sliding-window
	// path always runs and the playlist is a live one.
	//
	// It is never empty. A channel whose oldest Configuration opened this second
	// has no complete segment yet, and a live playlist with EXT-X-MAP and no
	// segment is one players do not reload: Safari's native engine fails it with
	// MEDIA_ERR_DECODE and hls.js 1.5.20 raises levelEmptyError, fatal once it
	// lasts ~1.5 s (#338). So that instant is api.ErrNothingListed, on which the
	// origin holds the request until there is a segment to list, and answers 404
	// past its bound (internal/output's holdManifest).
	playlist, err := m3u8.NewMediaPlaylist(count, count)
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
	// the first append: the library numbers appended segments from it. A
	// programme across a d change is the one exception: its numbering counts on
	// through the handover (decision, user 2026-11-02, #1501), so past it a
	// media sequence number is not the grid position, alike on every rendition.
	playlist.SeqNo = uint64(seq)

	// TARGETDURATION comes from d rather than from the segments in this window, and
	// the difference matters twice. The tag MUST NOT change over a playlist's
	// lifetime, and an audio window whose segments happened to be a frame short
	// would otherwise declare a different figure from the next window. And a client
	// derives its reload interval from it, so a value that moved would move the
	// polling cadence of every player at once.
	//
	// d is per Configuration, so this holds only while d does. An operator edit
	// of segmentDuration that moves the rounded figure changes the tag at the
	// handover, in either direction, beside EXT-X-MEDIA-SEQUENCE's jump: that is
	// the documented limit of #538, and the user guide's section 5 says to make the
	// change in a maintenance window.
	target := uint(0)
	for _, run := range runs {
		target = max(target, targetDuration(gridOf(run)))
	}
	playlist.SetTargetDuration(target)

	// The document's own EXT-X-MAP is the init of whichever Configuration owns
	// the first segment listed, and each Configuration after it states its own on
	// its first segment. An init is immutable *within* a Configuration, which is
	// what the configID in its path guarantees (ADR-0004) — so a boundary is a new
	// path, and EXT-X-MAP is the tag that says an init changes mid-playlist: it
	// applies to the segments following it until the next one. An I-frames-only
	// playlist takes one more rule from RFC 8216 §4.3.2.5: there the tag is also
	// supplied on the first segment after each EXT-X-DISCONTINUITY, because none
	// of those segments begins with its init (internal/iframe) — so a re-anchor,
	// which keeps the Configuration and its init, restates it (#1025).
	inForce := initURI(runs[0].span.ConfigID, runs[0].init)
	playlist.SetDefaultMap(inForce, 0, 0)
	iframesOnly := parent != ref.Track

	playlist.DiscontinuitySeq = discontinuitySeq(breaksOn(runs[0]), seq)

	for i, run := range runs {
		breaks := breaksOn(run)
		// A run on another grid than the one before it may not begin where
		// that one ended, so it is dated as the first segment is.
		dated := i > 0 && timing.SegmentDuration(gridOf(run)) == timing.SegmentDuration(gridOf(runs[i-1]))
		nominal := float64(run.span.Grid.SegmentDuration) / float64(run.span.Grid.Timescale)
		initPath := initURI(run.span.ConfigID, run.init)
		for seg := run.listed.First; seg <= run.listed.Last; seg++ {
			// EXTINF is the segment's duration (RFC 8216 §4.3.2.1), and for a
			// position the packager completed short under GEN-8's short policy
			// that is less than the grid says: a quarter second advertised as
			// 2.000 is a player buffering the quarter second and starving
			// (#70). The row on the timeline carries the shortfall, so the
			// figure is stated from there — never from the bytes (ARC-3). Pad
			// and splice stay nominal: the tail is covered, since one whose
			// generator returned nothing for it is recorded short (#1412),
			// and a head the position opened late on is not told apart from
			// the tail by the row, so a padded or spliced position that opened
			// late is listed at nominal and is short by its head. A shortfall
			// the size of the position is a position holding nothing, which
			// the backstop records missing rather than the row conceals, so
			// the grid's figure stands over it.
			extinf := nominal
			if short := run.short[seg].Seconds(); short > 0 && short < nominal {
				extinf = nominal - short
			}
			// A programme's position holding an off-grid To is served trimmed
			// at To (#1577), so it is listed for what it presents.
			if to := in.Window.To; !to.IsZero() && timing.InstantOfSegment(run.span.Grid, seg+1).After(to) {
				extinf = min(extinf, to.Sub(timing.InstantOfSegment(run.span.Grid, seg)).Seconds())
			}
			if err := playlist.Append(segmentURI(run.span.ConfigID, ref.Track, seg), extinf, ""); err != nil {
				return nil, "", fmt.Errorf("hls: listing segment %d of %s: %w", seg, ref.Track, err)
			}

			// A discontinuity is stated on the segment that begins the
			// re-anchored Interval, or the Configuration that takes over —
			// before the gap tag, because a client reads the tags in document
			// order and the two are independent facts about the same segment.
			if breaks[seg] {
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
			if run.gaps[seg] {
				if err := playlist.SetGap(); err != nil {
					return nil, "", fmt.Errorf("hls: marking segment %d of %s a gap: %w", seg, ref.Track, err)
				}
			}

			if seg == run.listed.First {
				// The library writes a segment's EXT-X-MAP only where it differs
				// from the one in force, so restating the first Configuration's
				// on its own first segment costs no tag and the boundary
				// produces exactly one.
				if err := playlist.SetMap(initPath, 0, 0); err != nil {
					return nil, "", fmt.Errorf("hls: naming the init for segment %d of %s: %w",
						seg, ref.Track, err)
				}
			}
			if iframesOnly && breaks[seg] && initPath == inForce {
				// The I-frames-only restatement after a discontinuity. The
				// library drops a MAP equal to the one in force, so it goes in
				// as the tag's own text. A Configuration's first segment past
				// the document's first needs none: its init is a new path, which
				// the library writes itself.
				if err := playlist.SetCustomSegmentTag(rawTag{name: "#EXT-X-MAP:",
					text: `#EXT-X-MAP:URI="` + initPath + `"`}); err != nil {
					return nil, "", fmt.Errorf("hls: restating the init for segment %d of %s: %w",
						seg, ref.Track, err)
				}
			}
			inForce = initPath

			if dated {
				continue
			}
			dated = true
			// EXT-X-PROGRAM-DATE-TIME on the first segment, and on a
			// programme's first segment after a d change. Every later segment's
			// date is the previous one plus its EXTINF, and on one wall-clock
			// grid that derivation is exact — so repeating the tag would restate
			// a fact the client already has.
			if err := playlist.SetProgramDateTime(timing.InstantOfSegment(run.span.Grid, seg)); err != nil {
				return nil, "", fmt.Errorf("hls: dating segment %d of %s: %w", seg, ref.Track, err)
			}
		}
	}

	if iframesOnly {
		// EXT-X-I-FRAMES-ONLY: every segment this playlist lists holds one
		// sample, and that sample is an IDR (PKG-6), so a client may fetch any
		// one of them on its own and decode a picture — which is the whole of
		// what scrubbing needs.
		playlist.SetIframeOnly()
	}

	// A programme's playlist is an EVENT playlist, the start-over one, and it
	// closes by appending EXT-X-ENDLIST once it has ended and is wholly
	// accounted for: RFC 8216 §6.2.1 lets a server add ENDLIST between reloads
	// and no other tag, so it is never retyped VOD (decision, user 2026-11-02,
	// #1501). RebaseToZero changes nothing here: a playlist carries no
	// presentation offset, and EXT-X-PROGRAM-DATE-TIME stays as the one
	// wall-clock link the viewer has (decision, user 2026-10-30, #1501).
	if !in.Window.To.IsZero() {
		playlist.MediaType = m3u8.EVENT
		if closed(in, runs, chain, ref.Track) {
			playlist.Close()
		}
	}

	// The version the tags need, floored at the one whose EXT-X-TARGETDURATION
	// rounding targetDuration states: an I-frame playlist's tags alone need
	// only 5 (mediaPlaylistVersion, #607).
	playlist.SetVersion(max(minVersion(playlist), mediaPlaylistVersion))
	return []byte(playlist.String()), contentType, nil
}

// closed reports whether runs are a whole programme: the window's To is at or
// before the view instant, and the run listed last reaches the last position
// below To, packaged or ruled missing. Until it does the document stays the
// open start-over playlist, because a playlist carrying ENDLIST is not
// reloaded and one closed in the packaging lag after To would stay a segment short for the
// player that got it (lead decision 2026-11-02, #1501). The newest run is the
// only one PackagedThrough trims, and one it trimmed to nothing is not listed,
// so a run listed last that stops short of To, whichever Configuration it is,
// is that same "not yet".
//
// A retired run listed last is listed to its bound, with no watermark of its
// own, so it counts as packaged only once the in-force watermark (track's) is
// at or past the in-force handover: a retired writer stops at the handover, so
// the new grid's first position packaged is the first fact that the old run
// is finished (lead decision 2026-11-02 on #1502, review-1520-r3 B2). An
// unclaimed watermark keeps PackagedThrough's meaning: nobody is claiming.
func closed(in api.ManifestInput, runs []mediaRun, chain []timing.ConfigSpan, track api.TrackID) bool {
	if in.Window.To.IsZero() || in.Window.To.After(viewInstant(in)) {
		return false
	}
	last := runs[len(runs)-1]
	if last.listed.Last != timing.PositionPast(last.span.Grid, in.Window.To)-1 {
		return false
	}
	watermark, claimed := in.PackagedThrough[track]
	return last.span.Current || !claimed || watermark >= chain[len(chain)-1].Handover
}

// parentOf is the track whose rows judge track's positions: its own, or for a
// derived track its parent's. A derived track states the exceptions recorded
// against its parent, never its own: it produces no SegmentsMissing spans and
// no concealment rows at all (internal/packager's fragmenter.recorder), because
// a position it holds nothing for is one its parent held nothing for, and the
// two documents disagreeing about which positions exist is a player scrubbing
// into a gap the video playlist says is fine.
//
// A thumbnail track is answered by its own name, which records no exceptions:
// its image playlist states no gaps (renderImage).
func parentOf(track api.TrackID) api.TrackID {
	switch declared, kind := iframe.ParentOf(track); kind {
	case iframe.KindIFrame:
		return declared
	case iframe.KindNone, iframe.KindThumbnail:
	}
	return track
}

// lists reports whether track's media playlist lists a segment at the view
// instant, which is whether renderMedia has a document to give for it.
func lists(in api.ManifestInput, lock api.TimingLock, track api.TrackID) bool {
	chain := configurations(in, lock, viewInstant(in))
	runs, _ := mediaRuns(in, documentSpans(in, chain, track), track, parentOf(track))
	return len(runs) > 0
}

// mediaRun is one Configuration's contribution to the playlist: the positions it
// lists, which of them are gaps, which were completed short and by how much, and
// the init the segments under it are parsed with.
type mediaRun struct {
	span   timing.ConfigSpan
	init   api.InitRef
	listed timing.SegmentRun
	gaps   map[int64]bool
	short  map[int64]time.Duration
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
// closeMissingSpan) — up to the cell it closed in, and from its last completion
// to the handover by the successor that opened there (internal/channel's
// retiredTail, #721). The per-track evidence keyed by track alone — the
// watermark, RetainedFrom — describes the Configuration the projection landed on
// and nobody else, so it is spent on that one alone; the floors keyed by
// Configuration are each span's own, spent as the next paragraph says.
//
// The retention floor is a different rule from the watermark beside it: each
// Configuration's own floor (api.ManifestInput.RetainedFromByConfig, #723) is
// spent on the oldest run actually listed, whichever Configuration that is, and
// on no other. A floor raises the bottom of a run; applied to the newest of two
// runs it would leave a hole in the middle of the document, and a media playlist
// has no way to express one — the media sequence number of every segment after
// the hole would stop being its grid position. A floor that empties the oldest
// run makes the next one the oldest listed, and that one's own floor is then
// spent. Applying one floor to the document as a whole is worse: a Configuration
// that started ten seconds ago reports a floor ten seconds back, which is its own
// handover, so a document-wide floor would drop the retired Configuration
// entirely and undo this change at every boundary. That is the same rule
// internal/dash's timeShiftBufferDepth follows and for the same reason. What it
// costs is the case where a node has genuinely let go of a newer Configuration's
// own early positions while an older one is still listed — a spill volume that
// filled within one window of a reconfiguration — where those positions are
// listed and 404 until the older Configuration leaves the window.
//
// The sequence number is the first position listed. With nothing listed at all
// there is no playlist to number (#338): mediaRuns returns no run, and
// renderMedia answers api.ErrNothingListed.
//
// track and judged are the same name for every track an operator declared, and
// differ for a derived one: what this document lists, is numbered from and is
// bounded by is the derived track's own — its inits, its watermark, its retention
// floor — while which of those positions are gaps and which were completed short
// is read off the track whose rows record it. See renderMedia for why there is
// only one set of rows to read.
func mediaRuns(
	in api.ManifestInput, spans []timing.ConfigSpan, track, judged api.TrackID,
) ([]mediaRun, int64) {
	edge := viewInstant(in)
	runs := make([]mediaRun, 0, len(spans))
	for _, config := range spans {
		listed := timing.SegmentRun{First: 0, Last: timing.SegmentAt(config.Grid, edge) - 1}
		if !in.Window.To.IsZero() {
			listed.Last = min(listed.Last, timing.PositionPast(config.Grid, in.Window.To)-1)
		}
		if !in.Window.From.IsZero() {
			listed.First = timing.SegmentAt(config.Grid, in.Window.From)
		}
		if config.Handover > listed.First {
			listed.First = config.Handover
		}
		if listed.First < 0 {
			// No grid position precedes the grid's own origin.
			listed.First = 0
		}
		if config.Bounded() && config.Bound-1 < listed.Last {
			listed.Last = config.Bound - 1
		}

		if len(runs) == 0 {
			listed.First = timing.RetainedFrom(in, config, track, listed)
		}

		// The gaps are computed against the predictive edge and the run is then
		// trimmed against them, in that order: a position is listed when it is
		// known produced *or* known missing, and trimming needs to know which of
		// the two a position at the top is. A span still open extends to this
		// Configuration's own edge, which for a closed one is its handover.
		gaps := timing.MissingSegments(in, config.ConfigID, config.Grid, judged, listed)
		if config.Current {
			listed.Last = timing.PackagedThrough(in, track, listed, gaps)
		}
		if listed.Count() == 0 {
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
			span: config, init: config.Inits[track], listed: listed, gaps: gaps,
			short: timing.Shortfalls(in, config.ConfigID, judged),
		})
	}
	if len(runs) > 0 {
		return runs, runs[0].listed.First
	}
	return nil, 0
}

// discontinuities is the grid position of every point in the presentation at
// which a client's media-time bookkeeping resets. There are two kinds and they
// are one set, because a client counts them without caring which it is looking
// at:
//
//   - Every Interval beyond a Configuration's first whose anchor moved the map
//     of the Interval before it, which is a re-anchor (TIME-8). A
//     Configuration's opening Interval is not one of these, and nothing else
//     ends an Interval — a key rotation is contiguous. An in-process resume
//     opens a new Interval (#1076), and is one of these only when the feed did
//     not run on through the restart on the same map (timing.SameMap): a resume
//     that kept the map is no break in the timeline, as a mid-run return on its
//     old anchor is none.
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
//
// Each boundary is a position on its own Configuration's grid, and it is
// restated on the grid of the positions it is compared with, which listable
// holds to the one the document is in force on (#533). A re-anchor on a retired
// grid compared as a raw number with the live grid's first position would be
// counted, or not, by the ratio of the two d's rather than by the instant it
// happened at.
func discontinuities(in api.ManifestInput, chain []timing.ConfigSpan) map[int64]bool {
	grids := make(map[api.ConfigID]api.GridConfig, len(chain))
	out := map[int64]bool{}
	for i, config := range chain {
		grids[config.ConfigID] = config.Grid
		if i > 0 {
			out[timing.BoundOn(in.Grid, config.Grid, config.Handover)] = true
		}
	}
	previous := map[api.ConfigID]api.TimingAnchor{}
	for _, event := range in.Events {
		opened, ok := event.(api.IntervalOpened)
		if !ok {
			continue
		}
		before, later := previous[opened.ConfigID]
		previous[opened.ConfigID] = opened.Anchor
		grid, described := grids[opened.ConfigID]
		if opened.IntervalID <= 1 || (later && described && timing.SameMap(before, opened.Anchor, grid.Timescale)) {
			continue
		}
		if !described {
			// A Configuration the chain does not carry is one that has not
			// opened at the view instant, or one above the projection's lock. It
			// has no positions in this document and no boundary a client has
			// passed.
			continue
		}
		out[timing.BoundOn(in.Grid, grid, timing.SegmentAt(grid, opened.Anchor.At))] = true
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
func discontinuitySeq(breaks map[int64]bool, first int64) uint64 {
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

// targetDuration is EXT-X-TARGETDURATION in whole seconds. The rounding is
// timing.TargetDuration's, shared with the loader's window bound (#523).
func targetDuration(grid api.GridConfig) uint {
	return uint(timing.TargetDuration(timing.SegmentDuration(grid)) / time.Second)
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
