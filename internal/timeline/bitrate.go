package timeline

import (
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The measured segment bitrate is this package's second checkpoint, beside the
// packaged-through watermark: a fact a manifest needs that moves once per
// segment per track, which ADR-0004's per-day row budget keeps out of the log.
// A bitrate is not derivable from anything the stream declares, and the
// operator's declaration is wrong the moment the encoder disagrees with its own
// configuration (HLS defines BANDWIDTH as the delivered peak) — so the packager
// measures it, and every reader adopts the published number rather than
// weighing the bytes it happens to hold (HA-4).
//
// Three properties, each enforced here rather than left to the caller: it is
// fenced exactly as an append is (HA-3); the peak never regresses — a cached
// multivariant playlist is never re-read, and a number that was ever too low is
// a stall; and it is keyed by Configuration, so a reconfiguration starts a
// fresh peak. The average deliberately moves both ways: AVERAGE-BANDWIDTH is
// advisory, a mean by definition, and stated only where the peak beside it is
// already the ceiling.

// trackBitrate is one track's two measured numbers. They are stored together and
// published together, because a peak below the average beside it is a manifest
// that contradicts itself, and two verbs is how a caller arranges that.
type trackBitrate struct {
	// peak is the largest bit rate any one segment of this track has delivered,
	// in bits per second.
	peak int

	// average is the mean over every segment measured so far, in bits per second.
	average int
}

// PublishBitrate records what a track's segments have weighed: peak is the
// largest single segment's bit rate and average is the mean over all of them,
// both in bits per second, both computed by the writer that wrote the bytes.
//
// The fold lives in the caller rather than here, and that is the split worth
// stating. The writer is where the bytes are and where a segment's duration is
// known; this side is the carrier, so it keeps two numbers per track and applies
// exactly one rule of its own — the peak may not go down. Asking the caller for
// a per-segment observation and folding it here would put the average's
// arithmetic on the far side of the seam from the durations it divides by.
//
// A zero or negative figure is ignored rather than stored: nothing has been
// measured, and a renderer distinguishes that from a measurement. A peak lower
// than the one on record is not an error and not a write — a restated number is
// ordinary — while the average is simply the newest one, because a mean is not
// monotonic and pretending it were would freeze it at whatever the noisiest
// stretch produced. Only a stale term is refused, the way an append is.
func (t *InProcess) PublishBitrate(scope api.WriteScope, track api.TrackID, peak, average int) error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return ErrClosed
	}
	if err := t.fence(scope); err != nil {
		return err
	}

	key := packagedKey{channel: scope.Channel, configID: scope.ConfigID, track: track}
	current := t.bitrates[key]
	if peak > current.peak {
		current.peak = peak
	}
	if average > 0 {
		current.average = average
	}
	if current.peak <= 0 {
		return nil
	}
	t.bitrates[key] = current
	return nil
}

// MeasuredBitrate is one Configuration's measured bitrates, in the shape
// api.ManifestInput takes them: the per-track peak and the per-track average.
//
// Both maps come from one call because they are one fact read two ways, and a
// caller that could fetch them separately could fetch them a segment apart —
// which is the one combination that produces a playlist stating an
// AVERAGE-BANDWIDTH above its own BANDWIDTH.
//
// A track with no entry is absent from both maps rather than present as a zero,
// for the reason PackagedThrough states: absence means nobody is claiming, and a
// renderer falls back to the operator's declaration for it. A track that has
// been measured is in the peak map and is in the average map only if an average
// has been computed for it, because a variant states AVERAGE-BANDWIDTH only when
// every track it is assembled from has one.
//
// The maps are fresh per call. The renderers hold no lock and this is read on
// every manifest request, so handing out the live state would put a data race on
// the delivery path — the same reason Records clones.
func (t *InProcess) MeasuredBitrate(
	channel api.ChannelID, configID api.ConfigID,
) (peak, average map[api.TrackID]int) {
	t.mu.Lock()
	defer t.mu.Unlock()

	for key, measured := range t.bitrates {
		if key.channel != channel || key.configID != configID {
			continue
		}
		if measured.peak > 0 {
			if peak == nil {
				peak = make(map[api.TrackID]int)
			}
			peak[key.track] = measured.peak
		}
		if measured.average > 0 {
			if average == nil {
				average = make(map[api.TrackID]int)
			}
			average[key.track] = measured.average
		}
	}
	return peak, average
}
