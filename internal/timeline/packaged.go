package timeline

import (
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The packaged-through watermark closes the window between predictive listing
// (a renderer advertises position N once d·(N+1) has passed) and the packager's
// reactive deadline backstop — the stretch where an advertised position is a
// bare 404 that hls.js escalates to a fatal error. The evidence has to move
// once per segment per track (~43,200 rows/day at the default d), which
// ADR-0004's per-day log budget cannot carry, so the shape is a log plus a
// checkpoint: one bounded, monotonic integer per {channel, Configuration,
// track}.
//
// Three properties, each enforced here rather than left to the caller: fenced
// exactly as an append is (HA-3); never regressing — going backwards would
// retract positions a client already fetched, at the cost that an
// archive-refused segment stays listed until the deadline marks it; and keyed
// by Configuration, because segment numbers live in a {configID, track}
// namespace (ADR-0004). Published rather than derived, so two nodes rendering
// one instant cannot disagree about which positions exist (HA-4).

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
	return t.advance(t.produced, scope, track, through)
}

// PublishResolved advances a track's resolved-through checkpoint to through, the
// newest grid position the packager's backstop has ruled missing (dev-1343).
// It is the watermark's twin, with the watermark's rules: fenced, never
// regressing, keyed by Configuration.
func (t *InProcess) PublishResolved(scope api.WriteScope, track api.TrackID, through int64) error {
	return t.advance(t.resolved, scope, track, through)
}

// advance is both checkpoints' write: fenced as an append is, and a lower or
// equal position is no write.
func (t *InProcess) advance(into map[packagedKey]int64, scope api.WriteScope, track api.TrackID, through int64) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return ErrClosed
	}
	if err := t.fence(scope); err != nil {
		return err
	}

	key := packagedKey{channel: scope.Channel, configID: scope.ConfigID, track: track}
	if current, known := into[key]; known && through <= current {
		return nil
	}
	into[key] = through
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
	return t.checkpoint(t.produced, channel, configID)
}

// ResolvedThrough is one Configuration's resolved-through checkpoints, absent
// per track as PackagedThrough's are: nil on every channel but an
// hls-program-date-time one.
func (t *InProcess) ResolvedThrough(channel api.ChannelID, configID api.ConfigID) map[api.TrackID]int64 {
	return t.checkpoint(t.resolved, channel, configID)
}

// checkpoint is both checkpoints' read.
func (t *InProcess) checkpoint(from map[packagedKey]int64, channel api.ChannelID, configID api.ConfigID) map[api.TrackID]int64 {
	t.mu.Lock()
	defer t.mu.Unlock()

	var out map[api.TrackID]int64
	for key, through := range from {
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
