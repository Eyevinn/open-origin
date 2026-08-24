package timeline

import (
	"fmt"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The measured segment bitrate is this package's second checkpoint, and it is
// here for the same reason the packaged-through watermark is: it is a fact a
// manifest needs, it moves once per segment per track, and ADR-0004 fixes the
// log's budget at "a few rows per channel per day, never per-segment". A log
// with a high-frequency derived fact turns into a log plus a checkpoint, and
// this is the second instance of that shape rather than a new one.
//
// Why a manifest needs it at all took a conformance run to settle. A bitrate is
// not derivable from anything the stream declares — an AVC SPS carries none
// without VUI HRD parameters, an AudioSpecificConfig carries none at all, and
// the esds avgBitrate is a value the packager writes — so the manifests stated
// the operator's declaration and nothing else. That is right until the encoder
// disagrees with its own configuration: Apple's mediastreamvalidator measured a
// three-rendition ladder 10.58% above the BANDWIDTH it declared, and HLS defines
// BANDWIDTH as the peak the variant actually delivers. Deriving a bitrate is
// still impossible. Measuring one is not, because the packager weighs every
// segment it writes on the way past.
//
// It is published rather than derived, which is the whole of HA-4 here. A
// follower or a view service reads the leader's number instead of weighing the
// bytes it happens to hold, so two nodes rendering one instant state one
// bitrate. Deriving would break that in the direction nobody would notice: a
// node whose ring holds a quieter stretch of the same channel would advertise a
// lower peak for the same Configuration, and a client switching between the two
// would see the ladder move under it.
//
// Three properties, each enforced here rather than left to the caller:
//
//   - It is fenced exactly as an append is, so a demoted leader cannot move a
//     number its successor now owns (HA-3).
//   - The peak never regresses. That is a decision and not an artifact: a
//     multivariant playlist is fetched once by most clients and cached, so a
//     number that could fall later is a number nobody re-reads, while a number
//     that was ever too low is a stall. The cost — one spike inflating the
//     declaration for the Configuration's life — is bounded by the key below and
//     paid for by the average travelling beside it.
//   - It is keyed by Configuration, so a reconfiguration starts a fresh peak
//     rather than carrying a spike from a ladder that no longer exists.
//
// The average deliberately does not have the second property. It is a mean, so
// it moves in both directions by definition, and nothing depends on it being
// safe: AVERAGE-BANDWIDTH is advisory, and a renderer states it only where the
// peak beside it is already the ceiling.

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
	// Checked *and* adopted, exactly as OpenAppend and PublishPackaged do it:
	// there is one fence per channel and this is a fenced write on it.
	if highest := t.terms[scope.Channel]; scope.Term < highest {
		return fmt.Errorf(
			"timeline: channel %s is held at term %d, this writer has term %d: %w",
			scope.Channel, highest, scope.Term, api.ErrStaleTerm)
	}
	t.terms[scope.Channel] = scope.Term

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
