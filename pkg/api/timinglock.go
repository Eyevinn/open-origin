package api

import (
	"errors"
	"fmt"
	"time"
)

// HA-4 requires the leader to publish the Timing lock and followers to adopt it
// verbatim. But the lock's contents are already the timeline's contents — the
// Configuration's grid parameters, the track inits the audio mapping derives
// from, and each Interval's anchor. So there is no lock seam: publishing is
// appending, and adopting is replaying.
//
// A separate lock channel would have its own ordering relative to the event log,
// and any disagreement between the two would break byte-identity with nothing to
// arbitrate. As one append, "the grid changed" and "the lock changed" cannot be
// observed out of order — and a follower's adoption path becomes the same code
// as a view service's read path.
//
// The honest cost: the lock is derived, so it is not something a node can hand
// over as a unit. An operator endpoint that shows the current lock has to run
// the projection. That is a debugging affordance, not a correctness property.

// ErrNoTimingLock reports that no Configuration was open at the requested
// instant, so there is no lock to adopt. It is a sentinel because the caller's
// response is categorical: a follower waits for the leader's first
// ConfigurationOpened rather than guessing a grid.
var ErrNoTimingLock = errors.New("api: no configuration is open at that instant")

// TimingLock is the complete set of deterministic timing parameters a node must
// use to produce byte-identical output: the Configuration's grid, the inits and
// classification policy adopted with it, and the open Interval's anchor.
//
// The audio-frame-to-segment mapping CONTEXT.md names as part of the lock is not
// a field: it is derived from the grid's segment duration and the audio track's
// parameter sets, both of which are here. Carrying the derivation as well as its
// inputs would create a second source of truth that could disagree with the
// first.
//
// Stability: frozen
//
// Designed against: HA-4 (the leader publishes and followers adopt verbatim,
// with no independent estimation), TIME-1 (the grid the lock fixes), TIME-8 (the
// per-Interval anchor), TIME-2 (the audio mapping derived from grid plus
// parameter sets), ING-14 (a CMAF-Ingest channel inherits its lock from the
// encoder rather than establishing one), ARC-4 (a view service runs the same
// projection a follower does).
type TimingLock struct {
	// ConfigID is the Configuration in force.
	ConfigID ConfigID

	// Grid is its wall-clock grid.
	Grid GridConfig

	// Tracks and Inits are the track set and their init segments, which the
	// audio mapping and every rendition description derive from.
	Tracks []TrackID
	Inits  []InitRef

	// Classification is ADR-0008's threshold set, adopted with the grid so two
	// nodes classify a discontinuity identically.
	Classification ClassificationPolicy

	// ReferenceVideo is the Configuration's declared reference video, adopted
	// from its row, and empty for one that declared none: the first video track
	// the channel declares (ConfigurationOpened.ReferenceVideo).
	ReferenceVideo TrackID

	// IntervalID is the Interval open at the projected instant, and 0 when none
	// is — during a filler span, where output is a deterministic function of the
	// Configuration alone and needs no anchor.
	IntervalID IntervalID

	// Anchor is that Interval's PTS-to-grid map, zero when IntervalID is.
	Anchor TimingAnchor

	// At is the instant the lock was projected for.
	At time.Time
}

// HasInterval reports whether an Interval was open at the projected instant,
// which is what distinguishes "anchored to live content" from "inside a filler
// span" without a caller having to know that interval IDs start at 1.
func (l TimingLock) HasInterval() bool { return l.IntervalID != 0 }

// DerivedJudgeFrames is ClassificationPolicy.JudgeFrames as the project derives
// it: one frame after a keyframe whose offset moved, the least that tells a jump
// from jitter (epic #1254, decision 13). internal/channel opens every
// Configuration with it, and TimingLockAt adopts it for a Configuration logged
// before the field existed (decision 25 on #1257).
const DerivedJudgeFrames = 1

// TimingLockAt projects the lock from a timeline at an instant. It is pure: same
// events, same instant, same lock — which is what lets a follower's adoption and
// a view service's read be golden-tested with no cluster and no clock.
//
// Events after at are ignored rather than rejected, so a caller may pass the
// whole log; events at exactly at are included, because an Interval that opens
// at an instant is open at that instant.
func TimingLockAt(events []TimelineEvent, at time.Time) (TimingLock, error) {
	lock := TimingLock{At: at}
	configured := false

	for _, event := range eventsBefore(events, at) {
		switch typed := event.(type) {
		case ConfigurationOpened:
			// A new Configuration replaces the lock wholesale: a new grid, a new
			// namespace, and no Interval until one opens under it.
			lock = TimingLock{
				At:             at,
				ConfigID:       typed.ConfigID,
				Grid:           typed.Grid,
				Tracks:         typed.Tracks,
				Inits:          typed.Inits,
				Classification: typed.Classification,
				ReferenceVideo: typed.ReferenceVideo,
			}
			// A Configuration logged before JudgeFrames existed carries 0, which
			// the stage refuses. Such a node judged no frame at all (there was no
			// cut rule), so 0 restates nothing; an upgrade adopts the derived
			// default, one frame, by choice rather than refusing a timeline
			// already on disk (decision 25 on #1257).
			if lock.Classification.JudgeFrames == 0 {
				lock.Classification.JudgeFrames = DerivedJudgeFrames
			}
			configured = true

		case IntervalOpened:
			if typed.ConfigID != lock.ConfigID {
				return TimingLock{}, fmt.Errorf(
					"api: interval %d opens under configuration %d, but %d is in force at %s",
					typed.IntervalID, typed.ConfigID, lock.ConfigID, at.UTC().Format(time.RFC3339))
			}
			lock.IntervalID = typed.IntervalID
			lock.Anchor = typed.Anchor

		case IntervalClosed:
			// Closing the open Interval leaves the Configuration in force with no
			// anchor — the state a filler span runs in.
			if typed.IntervalID == lock.IntervalID {
				lock.IntervalID = 0
				lock.Anchor = TimingAnchor{}
			}
		}
	}

	if !configured {
		return TimingLock{}, ErrNoTimingLock
	}
	return lock, nil
}
