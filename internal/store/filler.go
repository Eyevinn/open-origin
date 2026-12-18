package store

import "github.com/Eyevinn/open-origin/pkg/api"

// AD-6 in one sentence: the durable tiers hold real content only, so a position
// the channel generated rather than received is written to the ring and to
// nothing below it. A read of that position after it has left the ring
// regenerates the slate from the Configuration (ARC-3, and internal/output's
// filler.go is where that happens) instead of fetching bytes an archive was
// never asked to keep.
//
// # Why the refusal sits at the write-through and not at the append
//
// A filler position is a position like any other everywhere else: it is opened,
// appended to, completed, read back at the live edge, counted in the ring's
// fill, and evicted with its partition. The one thing it is not is durable. So
// the refusal is a single early return in CompleteSegment, at the exact call
// that hands a completed segment to the tier below, and nothing else in this
// package learns that filler exists. Refusing further up — at AppendChunk, or
// by not opening the segment at all — would take the live window away from the
// one span that most needs it, since the live window is the whole reason filler
// is materialised rather than left as a hole.
//
// # Why it is not a per-segment delete
//
// Eviction is coarse and time-partitioned (ARC-2): a partition rolls out of the
// window and takes everything in it. This adds nothing to that. A pack is a
// list of {seg, offset, length} entries and a reader looks a position up in it,
// so a partition whose filler positions were never handed down is a pack with
// fewer entries — not a pack with holes punched in it afterwards, and not a
// tier that has to be told to forget one segment. The distinction matters
// because "the archive does not hold this position" and "delete this position
// from the archive" are the same end state reached by two mechanisms, and only
// one of them is a verb an operator, a quota, or a bug can aim at a live
// position.
//
// # Why the mark is per position and arrives before the bytes
//
// The frozen api.SegmentWriteSession has no filler verb and must not grow one:
// which producer fed a position is a channel-level fact, the same kind as the
// state and filler-span rows internal/output already publishes outside the
// frozen writer interface. So the mark is a method on this package's concrete
// session, reached through a narrow interface the caller declares for itself
// (internal/output's fillerMarker), and it is placed before the position's
// first chunk because that is the only ordering the caller can guarantee: the
// packager decides when a placed unit becomes a store append, and by then there
// is nobody left who knows where the unit came from.
//
// A position is never half filler. internal/channel fills whole grid positions
// below the one live resumed at, so no segment carries both producers' bytes
// and no marked position is ever completed with live media in it.

// MarkFiller declares that a grid position carries generated slate rather than
// ingested media, so the durable tiers below the ring refuse it (AD-6, ARC-2).
//
// It is deliberately not an error return. A mark is a statement about a segment
// that does not exist yet, so there is nothing here that can fail and nothing a
// caller could do about it if there were: a mark for a position that never
// opens is dropped when a later position on the same track does, and a mark on
// a session that is closing is dropped with the session.
func (s *session) MarkFiller(track api.TrackID, seg int64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.closed {
		return
	}
	if s.filler == nil {
		s.filler = make(map[openKey]struct{})
	}
	s.filler[openKey{track: track, seg: seg}] = struct{}{}
}

// claimFiller moves a pending mark onto the segment that has just opened, and
// drops the marks the same track can no longer open.
//
// The pruning is what bounds the set. Numbering is monotonic per track within a
// namespace, so a mark below the position now opening is a position no chunk
// will ever arrive for — a fill the packager dropped at a reconfiguration, or
// one the ingest won back before its bytes were flushed. Without the prune the
// set would hold those for the life of the session, which is a Configuration's
// life; with it, the set is the size of the work in flight, exactly as the open
// set beside it is.
//
// The caller holds the store's lock, which is the order segmentForWrite already
// takes these two in.
func (s *session) claimFiller(track api.TrackID, seg int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	claimed := false
	for key := range s.filler {
		if key.track != track || key.seg > seg {
			continue
		}
		if key.seg == seg {
			claimed = true
		}
		delete(s.filler, key)
	}
	return claimed
}
