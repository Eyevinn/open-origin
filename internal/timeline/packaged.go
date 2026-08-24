package timeline

import (
	"fmt"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The packaged-through watermark is this package's one piece of state that is not
// the log, and the reason is a rate the log cannot carry.
//
// A renderer decides what to list from the grid and the view instant, so listing
// is predictive: position N is advertised once d·(N+1) has passed. The packager's
// deadline backstop is reactive: it cannot call N missing until that instant plus
// a grace, or a merely late segment would be marked. Between the two, a position
// is advertised, absent and silent — a bare 404, which hls.js escalates to a fatal
// error on a rendition with no alternate. Closing that window takes positive
// evidence that a position was begun, and evidence more than one d stale would
// withhold segments that do exist, so the fact has to move once per segment per
// track. At the default d that is 43,200 rows a day per track, and ADR-0004 fixes
// the log's budget at "a few rows per channel per day, never per-segment".
//
// So the shape is a log plus a checkpoint, which is what a log with a
// high-frequency derived fact always turns into. The log keeps every property its
// charter claims — append-only, fenced, replayable — and the watermark rides
// beside it as a bounded, monotonic integer per {channel, Configuration, track}.
// The bound is what makes it affordable: one entry per track for as long as the
// Configuration lives, no matter how many segments pass through it.
//
// Three properties make it safe to render from, and each is enforced here rather
// than left to the caller:
//
//   - It is fenced exactly as an append is, so a demoted leader cannot move a
//     watermark its successor now owns (HA-3).
//   - It never regresses. A watermark that went backwards would retract positions
//     a client has already fetched and listed, which is a worse statement than the
//     predictive one it replaces. The cost is that a segment refused by the archive
//     stays inside it — one position listed bare until the deadline marks it, which
//     is the isolated-refusal gap the write side has to close.
//   - It is keyed by Configuration. Segment numbers live in a {configID, track}
//     namespace (ADR-0004), so a Configuration boundary starts a fresh watermark
//     rather than carrying a number from a grid that no longer applies.
//
// It is published rather than derived, which is what keeps HA-4: a follower reads
// the leader's number instead of forming its own opinion from bytes it can see,
// so two nodes rendering one instant cannot disagree about which positions exist.

// packagedKey is a watermark's identity: one Configuration's one track. It is not
// keyed by Interval — a re-anchor keeps the Configuration's grid and its
// numbering, so a watermark survives one (TIME-8).
type packagedKey struct {
	channel  api.ChannelID
	configID api.ConfigID
	track    api.TrackID
}

// PublishPackaged advances a track's packaged-through watermark to through, which
// is the newest grid position the caller has completed in the store.
//
// It is the writer's to call, on the completion rather than on the attempt — the
// same distinction 7101994 drew for closing a missing span, and for the same
// reason: a segment that begins and is then refused was attempted, not produced,
// and a watermark that counted the attempt would advertise the position it failed
// at.
//
// A lower or equal position is not an error and not a write: callers are allowed
// to restate what they know, and out-of-order completion across tracks is
// ordinary. Only a stale term is refused, and it is refused the way an append is.
func (t *InProcess) PublishPackaged(scope api.WriteScope, track api.TrackID, through int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return ErrClosed
	}
	// The fence is checked *and* adopted, exactly as OpenAppend does it, because
	// there is one fence per channel and this is a fenced write on it. Checking
	// without adopting would make the watermark fenced only where an append
	// session had already raised the term — true of every composition in this
	// tree today, and a silent hole the moment one publishes before it appends.
	if highest := t.terms[scope.Channel]; scope.Term < highest {
		return fmt.Errorf(
			"timeline: channel %s is held at term %d, this writer has term %d: %w",
			scope.Channel, highest, scope.Term, api.ErrStaleTerm)
	}
	t.terms[scope.Channel] = scope.Term

	key := packagedKey{channel: scope.Channel, configID: scope.ConfigID, track: track}
	if current, known := t.produced[key]; known && through <= current {
		return nil
	}
	t.produced[key] = through
	return nil
}

// PackagedThrough is one Configuration's watermarks, in the shape
// api.ManifestInput takes them.
//
// A track with no entry is absent from the map rather than present as a zero,
// because zero is a real grid position — the first two seconds of 1 January 1970
// — and a renderer distinguishes "nobody is claiming anything about this track"
// from "this track has produced position 0". The first falls back to the
// predictive edge; the second would list nothing at all.
//
// It is a fresh map per call. The renderers hold no lock and this one is read on
// every manifest request, so handing out the live map would put a data race on
// the delivery path — the same reason Records clones.
func (t *InProcess) PackagedThrough(channel api.ChannelID, configID api.ConfigID) map[api.TrackID]int64 {
	t.mu.Lock()
	defer t.mu.Unlock()

	var out map[api.TrackID]int64
	for key, through := range t.produced {
		if key.channel != channel || key.configID != configID {
			continue
		}
		if out == nil {
			out = make(map[api.TrackID]int64)
		}
		out[key.track] = through
	}
	return out
}
