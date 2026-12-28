package inputclock

import (
	"log/slog"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The reasons a catch-up ends, as the line that tells of it names them (#2665,
// the user 2026-12-10).
const (
	catchUpCaughtUp    = "caught-up"          // every track fetched its listed edge
	catchUpOutrun      = "outrun"             // a track's fetch fell more than the window behind (D-2520-8)
	catchUpNeverJoined = "track-never-joined" // lossTimeout passed waiting for a configured track (D-2520-14)
	catchUpDisarmed    = "disarmed"           // the channel opened on something else before any track joined
)

// endedCatchUp tells log, nil for none, that the catch-up ended and why.
func endedCatchUp(log *slog.Logger, reason string) {
	if log != nil {
		log.Info("the resumed channel's catch-up ended", "reason", reason)
	}
}

// catchUpWait is the catch-up's wait for the configured tracks it has not seen
// join (D-2520-14). From the first join, each holds the clock where that join
// started, as if it had joined there too, so a late first read finds its
// positions not yet due. Once every track it caught reached its listed edge,
// one that has not joined within the channel's lossTimeout no longer holds the
// end or the clock, as the filler gives such a track up after it too.
type catchUpWait struct {
	tracks  []api.TrackID
	loss    time.Duration
	since   time.Time // when every caught track had reached its edge; zero before
	pending map[api.TrackID]pendingTrack
}

// pendingTrack is where a configured track that has not joined holds the
// clock: the first join's start, seen at that join's instant.
type pendingTrack struct{ edge, seen time.Time }

// hold makes every configured track but joining, and none caught, pending at
// the first join's start edge, seen at seen.
func (w *catchUpWait) hold(joining api.TrackID, caught func(api.TrackID) bool, edge, seen time.Time) {
	if w.pending == nil {
		w.pending = map[api.TrackID]pendingTrack{}
		for _, track := range w.tracks {
			if track != joining && !caught(track) {
				w.pending[track] = pendingTrack{edge: edge, seen: seen}
			}
		}
	}
	delete(w.pending, joining)
}

// done says whether the end may come at at, the caught tracks all at their
// edge: every configured track has joined. If one has not, the wait for it
// starts at the first such at, and the clock's next reading after loss ends
// the catch-up (expired).
func (w *catchUpWait) done(caught func(api.TrackID) bool, at time.Time) bool {
	missing := false
	for _, track := range w.tracks {
		missing = missing || !caught(track)
	}
	if missing && w.since.IsZero() {
		w.since = at
	}
	return !missing
}

// expired says whether the wait for a track that never joined is over at t.
func (w *catchUpWait) expired(t time.Time) bool {
	return !w.since.IsZero() && t.Sub(w.since) >= w.loss
}
