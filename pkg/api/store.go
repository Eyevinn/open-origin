package api

import (
	"context"
	"errors"
	"io"
)

// The store is the tier face: it decides where bytes live — keys, idempotency,
// monotonicity, the partial-readable hot tier, coalescing, write-through and
// eviction. It decides nothing about protocol shape; that is OutputWriter's
// half of the split (see output.go).
//
// Writes happen inside a fenced session because HA-3's obligation is a property
// of a leadership, not of a call. Stating it once, on the session, has three
// consequences worth keeping in view:
//
//   - Write calls name a bare TrackID. The channel and the configID live in the
//     scope, so the corpus sketch's TrackID/TrackRef asymmetry disappears —
//     TrackRef survives on the read side, where there is no session to carry
//     them.
//   - "A new Configuration means a new storage namespace" becomes a lifecycle
//     fact: a Configuration change ends one session and opens another under the
//     new configID, and monotonicity is enforced per session namespace.
//   - Standalone costs nothing. It passes Term 0; the HA profile passes the
//     lease's term. Same binary, same code path (HA-1).
//
// Rejected: a term argument on every write method (correct, but repeats a
// per-leadership constant on the per-chunk hot path) and carrying the term in a
// context.Context (invisible in the contract, so an external adapter author
// cannot see the obligation and a missing check fails silently).

// ErrStaleTerm reports that a write was refused because a newer term exists: the
// writer has been superseded and is fenced out.
//
// It is a sentinel because the supervisor's response is categorical rather than
// numeric — a stale term is a demotion, not a transient I/O failure, so the
// right answer is to stop writing, not to retry with backoff.
var ErrStaleTerm = errors.New("api: write refused, a newer term holds this scope")

// ErrUnwritable reports that a write was refused because the bytes contradict
// what the key already holds — a segment number that regressed within its
// namespace, or a rewrite of a completed segment with different bytes.
//
// It is a sentinel for the same reason ErrStaleTerm is, and it is a *different*
// sentinel because the two ask opposite things of the caller. A stale term is a
// statement about this writer: it has been superseded and must stop. An
// unwritable segment is a statement about one unit: the unit is wrong and the
// writer is fine. A packager that cannot tell them apart has only one response
// to both, and the honest response to a demotion — fail, and let the supervisor
// act — turns a single corrupt timestamp on a hostile input into a supervised
// channel restart (ING-12, NFR-3).
//
// An implementation of SegmentStore is expected to wrap this rather than return
// it bare, so the refusal still says which key and which numbers.
var ErrUnwritable = errors.New("api: write refused, these bytes contradict what the key already holds")

// Term is a leadership's monotonic fencing token: the number a leader receives
// with its lease and stamps on every write, so a partitioned ex-leader cannot
// corrupt what its successor has written.
//
// Term 0 means unfenced — the standalone profile, where ADR-0002's
// single-writer semantics come from there being one process rather than from a
// lease. The value exists at M0 with no election behind it precisely so that
// adding the election later is not a change to a frozen contract.
//
// Stability: frozen
//
// Designed against: HA-3 (every archive write carries the leader's term and the
// archive rejects stale-term writes), HA-2 (a Postgres lease produces this
// number by atomic CAS), HA-1 (standalone passes 0 and takes the same code
// path), ARC-1 (an external archive adapter enforces this without knowing how
// leadership was decided).
type Term uint64

// WriteScope is what one write session is scoped to: a channel, a Configuration,
// and a leadership term.
//
// Stability: frozen
//
// Designed against: HA-3 (the fencing term is stated once per session, not per
// call), ARC-1 (channel and configID are the leading elements of every storage
// key), MEDIA-4 (a Configuration change ends the session and opens a new
// namespace), ARC-3 (the timeline is appended under the same scope, so segments
// and events cannot disagree about which writer produced them).
type WriteScope struct {
	// Channel is the channel being written.
	Channel ChannelID

	// ConfigID is the Configuration whose namespace the writes land in.
	ConfigID ConfigID

	// Term is the writer's fencing term; 0 is standalone/unfenced.
	Term Term
}

// SegmentStore is the tiered segment seam: a RAM ring always, a local spill
// directory when configured, and a write-through archive adapter behind the same
// interface. Reads resolve across the tiers, so a caller addresses a segment
// rather than a tier.
//
// Stability: frozen
//
// Designed against: ARC-1 (one tiered seam — ring, spill, write-through archive
// adapter, reads resolving across them), OUT-7 (single-writer/many-reader per
// segment, partial-segment visibility, monotonically growing byte ranges, never
// torn), OUT-2 (the segment store the delivery path reads), ARC-2 (coarse
// time-partitioned eviction and harvest-by-copy over ranges), HA-3 (writes are
// fenced), OUT-8 (numbering is recomputable from epoch and config, so a restart
// loses bytes rather than addresses).
type SegmentStore interface {
	// OpenWrite begins a fenced write session. It fails with ErrStaleTerm if the
	// scope's term is already superseded.
	OpenWrite(ctx context.Context, scope WriteScope) (SegmentWriteSession, error)

	// Read returns a reader over one segment and the number of bytes available
	// now. For a segment still being appended to, that length grows: a reader
	// that reads past it blocks until the writer appends more or completes the
	// segment, which is what makes chunked transfer of an in-progress segment
	// possible without polling (OUT-3, OUT-7).
	Read(track TrackRef, seg int64) (io.ReaderAt, int64, error)

	// ReadRange iterates the segments in [from, to) — the harvest and catch-up
	// read path.
	ReadRange(track TrackRef, from, to int64) (SegmentIter, error)
}

// SegmentWriteSession is one writer's session over one {channel, configID}
// namespace. Every call re-checks the session's term, so a leader that loses its
// lease mid-segment is fenced at its next chunk rather than at its next session.
//
// Segment numbers are strictly monotonic within the session's namespace, per
// track: a number that regresses is a bug in the caller's grid arithmetic, and
// accepting it would let two Configurations' bytes share one key. Rewriting a
// completed segment with identical bytes is accepted, because the archive is
// idempotent by construction — same key plus deterministic bytes — and a retry
// after a partial failure must not need a repair path.
//
// Stability: frozen
//
// Designed against: OUT-4 (WriteInit, chunk-append, segment-complete signal,
// segment removal), OUT-3 (chunked transfer needs chunk granularity on the write
// side), OUT-7 (partial-readable hot tier), ARC-1 (idempotent, monotonic keys
// under channel/{configID}/{track}/$Number$), ARC-2 (removal is the eviction
// verb; there is no refcount), HA-3 (every write is fenced), PKG-7 (several
// tracks are written through one session because they share one grid).
type SegmentWriteSession interface {
	// PutInit stores a track's init segment under a version. Re-putting the same
	// version with identical bytes succeeds; with different bytes it fails,
	// because a changed init is a new version and, usually, a new Configuration.
	PutInit(track TrackID, version int, data []byte) error

	// AppendChunk appends to a segment, which becomes readable as it grows
	// (OUT-7). The first chunk for a segment number opens it.
	AppendChunk(track TrackID, seg int64, chunk []byte) error

	// CompleteSegment says the segment is whole: the tier coalesces the chunks
	// and writes through to the durable tiers.
	CompleteSegment(track TrackID, seg int64) error

	// RemoveSegment drops a segment. It is the eviction verb, not a
	// user-facing delete: eviction is coarse and time-partitioned (ARC-2).
	RemoveSegment(track TrackID, seg int64) error

	// Close ends the session. Segments still open are abandoned, and readers
	// waiting on them are released with an error rather than left hanging.
	Close() error
}

// SegmentIter walks a range of segments in ascending order. It is an iterator
// rather than a slice because a harvest may cover a window larger than memory,
// and because the lower tiers open each segment lazily.
//
// Stability: frozen
//
// Segments absent from the range — evicted, or never written — are skipped
// rather than reported: eviction is coarse and time-partitioned (ARC-2), so a
// harvest that cares compares the numbers it received against the range it
// asked for, which it can do because the grid position is the number.
//
// Designed against: ARC-2 (harvest-by-copy reads whole time-partitioned ranges
// out of the archive), ARC-1 (a range read resolves across tiers), OUT-8 (the
// numbering is recomputable, so a caller knows what it asked for).
type SegmentIter interface {
	// Next advances to the next segment, reporting false at the end of the range
	// or on error.
	Next() bool

	// Segment reports the current segment: its grid number, a reader over it,
	// and its length. It is valid only after Next returned true.
	Segment() (number int64, r io.ReaderAt, size int64)

	// Err reports why iteration stopped, or nil if the range was exhausted.
	Err() error

	// Close releases the iterator.
	Close() error
}
