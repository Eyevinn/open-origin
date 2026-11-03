package hls

import (
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A media playlist is a sliding window over *time*, not over a Configuration.
//
// Clipping it to the Configuration in force is what this file replaces, and the
// argument for clipping was half right, which is why it survived two phases.
// The right half: a Configuration that has produced nothing advertises nothing,
// and empty is honest. The wrong half is the shape: a brand-new Configuration
// has produced nothing yet, so for a moment the playlist renders as a valid,
// live, *empty* one — EXT-X-MAP and no segments — and hls.js escalates an empty
// level to networkError/levelEmptyError with fatal=true on a rendition with no
// alternate (24-manual-verification-dash-periods.md). Clipping throws away the
// tail of the previous Configuration that is still inside the window — the same
// bytes internal/dash keeps in the older Period, and the same bytes the origin
// happily serves.
//
// HLS has the tag for it. EXT-X-MAP applies to the segments that follow it until
// the next one, so two Configurations in one document is what that tag is for
// (an I-frames-only playlist also restates it after every discontinuity, a
// re-anchor's included: RFC 8216 §4.3.2.5, media.go);
// EXT-X-DISCONTINUITY says the media-time bookkeeping resets at the boundary; and
// EXT-X-DISCONTINUITY-SEQUENCE keeps a client's discontinuity count stable as the
// window slides past one.
//
// The chain itself — which Configuration owns which run of grid positions — is
// timing.ConfigChain, shared with internal/dash: one rule, so the two documents
// cannot disagree about where a Configuration ends. What stays here is playlist
// policy, and where the two documents differ they differ for a reason a reader
// can check:
//
//   - A Period is an element with a stable @start, so internal/dash keeps one
//     even when it owns no positions. A playlist has no such element: a
//     Configuration that lists nothing is simply not in the document.
//   - A Period carries no @startNumber here beyond its own handover, and an MPD
//     may leave a hole in an S run. A media playlist may not: EXT-X-MEDIA-SEQUENCE
//     numbers the first segment and every later one is the previous plus one, so
//     the listed positions have to be one contiguous run for a media sequence
//     number to go on meaning a grid position (PKG-6). Everything below that
//     shortens the document does so at one end or the other, never in the middle.

// configurations projects the chain of Configurations from the events, oldest
// first, ending on the one in force at the view instant. Every span's bound is
// filled in and nothing has been dropped for the window yet: the chain is what
// the discontinuity count is taken over, and a boundary a client already passed
// still counts after the Configuration it belonged to has left the document.
func configurations(in api.ManifestInput, lock api.TimingLock, now time.Time) []timing.ConfigSpan {
	spans := timing.ConfigChain(in, lock, now)
	if len(spans) == 0 {
		// api.TimingLockAt already refused a projection with no Configuration at
		// all, so an empty chain means every row the loop saw was one it could
		// not describe. The Configuration in force still has to be described,
		// and describing it from the lock is exactly what this renderer did
		// before there were spans — so the floor of this change is the behaviour
		// it replaces rather than a playlist with no Configuration in it, which
		// is one a player retries forever.
		return []timing.ConfigSpan{{
			ConfigID: lock.ConfigID,
			Grid:     in.Grid,
			Inits:    in.Inits,
			Handover: anchoredAt(in, lock.ConfigID, in.Grid),
			Bound:    timing.OpenBound,
			Current:  true,
		}}
	}
	return timing.FillHandovers(spans)
}

// listable is the suffix of the chain a playlist for one track may carry: as far
// back as every Configuration in it carries that track, and no further.
//
// A track set is not stable across a reconfiguration. A Configuration that never
// carried this rendition has no init to name and no bytes to point at, so its
// positions belong to nobody in this document — and every Configuration older
// than it goes with it, because the alternative is a hole in the middle of the
// playlist, and a hole is the one thing the media sequence numbering cannot
// express (see this file's opening comment). Dropping a prefix moves the first
// position the document lists and nothing else.
//
// It is not reachable from the multivariant playlist in this tree — the ladder is
// the Configuration in force, so a client only asks for a track that one carries
// — and where it is reachable it costs a joining client depth rather than
// correctness.
//
// The suffix also ends at the last segmentDuration change, and here the two
// documents differ (#533, decided 2026-09-30). A media sequence number is a grid
// position, so a playlist listing two grids numbers the newer run as the older
// one's continuation and renumbers it when the older run leaves, and a larger
// retired d breaches EXT-X-TARGETDURATION: both RFC 8216 §6.2.2 MUSTs. So a
// Configuration on another d than its successor's leaves the playlist at the
// handover, taking every older one with it, where an MPD keeps its Period for a
// window. The cost is a joining client's depth after a d change.
//
// Leaving the window is deliberately not a rule here, where internal/dash states
// it as one. A Configuration whose handover has left the window lists nothing,
// and mediaRuns drops a Configuration that lists nothing; an MPD cannot do the
// same, because a Period is an element with a @start that must not appear and
// disappear. One rule, two documents, and the difference is which of them has to
// keep an empty container. The d-change cut applies only when oneGrid is set.
func listable(chain []timing.ConfigSpan, track api.TrackID, oneGrid bool) []timing.ConfigSpan {
	first := 0
	for i, span := range chain {
		_, carried := span.Inits[track]
		regridded := oneGrid && i+1 < len(chain) &&
			timing.SegmentDuration(span.Grid) != timing.SegmentDuration(chain[i+1].Grid)
		if !carried || regridded {
			first = i + 1
		}
	}
	// No span left means no Configuration in the chain carries the track. A
	// live chain ends on the one in force, which carries it by construction
	// (soleTrack), but a programme's chain is cut at its To (overlapping), and
	// a rendition added after To has no bytes in it to list: the answer is
	// api.ErrNothingListed, never another Configuration's positions under an
	// init it never had (review-1520-r2 B1).
	return chain[first:]
}

// documentSpans is what a media playlist for track lists from: listable's
// suffix for a live window, and for a programme the suffix of the
// Configurations overlapping it that carry the track, every grid kept. An
// EVENT playlist never drops its head, so #533's reason (a numbering that
// moves as the older run leaves) does not reach it (decision, user
// 2026-11-02, #1501).
func documentSpans(in api.ManifestInput, chain []timing.ConfigSpan, track api.TrackID) []timing.ConfigSpan {
	return listable(overlapping(in, chain), track, in.Window.To.IsZero())
}

// overlapping is the chain a programme's playlist judges listable over: for a
// window with a To, the Configurations that take over at or after To are cut
// from its end, so a segmentDuration change after a programme ended does not
// take the programme with it (decision, user 2026-11-02, #1501). A live window
// keeps the whole chain. The oldest Configuration stays even when it too takes
// over after To: it then lists nothing, which is the answer.
func overlapping(in api.ManifestInput, chain []timing.ConfigSpan) []timing.ConfigSpan {
	if in.Window.To.IsZero() {
		return chain
	}
	for len(chain) > 1 {
		last := chain[len(chain)-1]
		if last.Handover < positionPast(last.Grid, in.Window.To) {
			break
		}
		chain = chain[:len(chain)-1]
	}
	return chain
}

// positionPast is the first position of grid that starts at or past to: a
// programme's positions are the ones below it, so one whose To is off the grid
// ends on the position holding To, listed and served trimmed at To (decision,
// user, 2026-11-02, #1577).
func positionPast(grid api.GridConfig, to time.Time) int64 {
	end := timing.SegmentAt(grid, to)
	if timing.InstantOfSegment(grid, end).Before(to) {
		end++
	}
	return end
}

// anchoredAt is timing.AnchoredAt with this renderer's floor: a Configuration
// with no ConfigurationOpened row to read an opening instant from lists from
// position zero.
func anchoredAt(in api.ManifestInput, configID api.ConfigID, grid api.GridConfig) int64 {
	position, _ := timing.AnchoredAt(in.Events, configID, grid)
	if position > 0 {
		return position
	}
	return 0
}
