package channel

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A permanent defect is a stream that cannot be packaged as configured, and this
// file is the whole list of them. Each one is discovered after the pipeline is up —
// there is nothing in a ChannelConfig that could have predicted it — and none of
// them can be helped by trying again.
//
// The sentinel is internal/hub's rather than this package's, because hub is what
// owns which errors are retryable, exactly as it does for api.ErrStaleTerm.
// internal/channel supplies the sentence, which is the part that matters: an
// operator reading "GOP 1.92s does not divide segmentDuration 2s" knows which of
// two numbers to change, and one reading "restart storm: 6 failures within 10m"
// does not.

// permanentDefect carries the operator-facing detail and answers to
// hub.ErrPermanentDefect.
//
// It is a small type rather than an fmt.Errorf wrap, which is the shape
// internal/store already uses for api.ErrUnwritable and for the same reason: the
// message reaches an operator verbatim as the channel's stated reason, and
// appending the sentinel's own phrasing would say "cannot be packaged as
// configured" in front of a sentence that already says which two things disagree.
type permanentDefect struct{ msg string }

func (e permanentDefect) Error() string { return e.msg }
func (e permanentDefect) Unwrap() error { return hub.ErrPermanentDefect }

// misalignedGOP is the encoder-contract defect: one track's IDR cadence and the
// configured d cannot both be right.
//
// The grid never bends to the GOP (TIME-1), so there are exactly two numbers here
// and one of them has to move. Which one is the operator's decision — re-encode at
// a cadence that divides d, or configure a d the cadence divides — and both of them
// are in the message.
//
// The track is named because a ladder is N encodes and the defect may be in one of
// them: "the GOP does not divide d" sends an operator to the channel's
// segmentDuration, which on a three-leg ladder with one wrong -g is the one number
// that is right.
func misalignedGOP(track api.TrackID, cause error) error {
	return permanentDefect{fmt.Sprintf("track %s: %s", track, cause.Error())}
}

// sapMissesForDefect is how many consecutive segments a video track has to open off
// a sync sample before the phase is called permanent.
//
// This constant is the line between the two halves of PKG-6's alignment contract,
// and it is here rather than beside the check because what it decides is a
// classification, not an arithmetic. Everything in this file is permanent because
// nothing about it can be helped by trying again, and misalignedSegmentStart earns
// that only under its own doc comment's word: it names a *misconfiguration*, an
// encoder told to place its IDRs somewhere the grid does not have a boundary. Such
// an encoder misses every boundary — it cannot do otherwise — so a run of them is
// exactly the evidence the classification claims to rest on.
//
// One segment is not that evidence, and reading it as if it were is what dev-58 was: a
// channel died forever, restarts_total 0, on a single sample that a foreign stream
// on a reused UDP port had disturbed. ADR-0012's mid-stream posture is to continue
// degraded rather than take a channel off air, and a lost IDR, a corrupt frame or a
// stray transport packet all reach this check looking exactly like a
// misconfiguration for one segment. None of them can hold for three.
//
// Three rather than two because two consecutive segments are still one disturbance:
// a burst that spans a segment boundary — the shape a foreign stream, a reorder
// window overflow, or a re-anchor produces — costs two segment starts and no more.
// Three is the first count that cannot be one event.
//
// The cost is bounded and small: the run is consecutive segments, so a genuinely
// misconfigured encoder is refused three segments — 6s at the default d — after the
// first one this check is able to judge, instead of one. That is inside the ten
// seconds startGraceSegments already spends deciding whether a declared track is
// coming at all, so a channel that cannot go on air still says so while the
// operator who started it is watching.
const sapMissesForDefect = 3

// misalignedSegmentStart is the PKG-6 phase defect: a video rendition whose random
// access points do not fall on the grid's boundaries — persistently, per
// sapMissesForDefect, which is the whole of what makes it belong in this file.
//
// The reason names the rendition and the segment, because the two numbers an
// operator needs are which encoder to look at and where to look in its output. It
// does not name a cadence, because the cadence is right — that is what makes this
// defect distinct from the one above, and stating a correct number as the fault
// would send the operator to change it.
func misalignedSegmentStart(track api.TrackID, segment int64) error {
	return permanentDefect{fmt.Sprintf(
		"track %s: segment %d does not begin on a random access point, so no client can switch into "+
			"this rendition; its IDRs hold their cadence but land between the grid's boundaries", track, segment)}
}

// misalignedTracks is the PKG-6 defect: the declared track set cannot carry segment
// numbers that mean one instant.
func misalignedTracks(cause error) error { return permanentDefect{cause.Error()} }

// unanchorableStream is the defect the anchoring stage discovers: media is
// arriving and none of it can start an interval.
//
// ADR-0002 anchors an interval on a video GOP-start IDR, so a feed carrying no
// video at all supplies nothing that could place it on the grid, however much of
// it arrives. The stage bounds how long it will hold such a stream and then gives
// up (ING-12), and this is the sentence that gives up *by name*.
//
// It is a permanent defect rather than a retry because the same chain rebuilt
// against the same feed would hold the same units and reach the same bound. What
// makes it worth a defect of its own is where it is reached from: a channel that
// declared its format is already on air on slate when this happens, so without a
// stated reason it goes off air looking exactly like a channel somebody stopped
// (dev-75). The stage's own words carry the cause; this adds the one thing the stage
// cannot know, which is that a channel was serving when it happened.
//
// The stage gives up the same way when the stream did state a grid and this
// channel refused it: d is not a whole number of the stream's frames, or of a
// track's ticks (dev-744), or it starts a position at no whole nanosecond (dev-1239).
// "No video" would then be false — the stream named its rate — and would send the
// operator to the encoder rather than to the document, so that cause says
// segmentDuration instead. The sentence names no refusal, since ErrSegmentMisfit
// does not say which one it was and a d refused for one is often whole in the
// others; the cause after it names the one and the duration to type.
//
// "No video" is said only when no video unit was held (timing.ErrHeldBeforeVideo);
// a hold with video in it is video that states no grid (dev-2528). And on a pulled
// input no video held is not a defect but the one case here that trying again
// helps: its followers deliver each track a segment at a time in the order their
// fetches complete, so its audio can fill the hold before its first video arrives,
// and a new join is a new order. That cause is returned as a plain error for the
// hub's restart path to retry (dev-2528).
func unanchorableStream(cause error, pulled bool) error {
	switch {
	case errors.Is(cause, timing.ErrSegmentMisfit):
		return permanentDefect{fmt.Sprintf(
			"the channel's segmentDuration does not fit the stream, so no grid is built "+
				"and nothing can be packaged: %s", cause.Error())}
	case !errors.Is(cause, timing.ErrHeldBeforeVideo):
		return permanentDefect{fmt.Sprintf(
			"the feed's video states no grid, so no interval can be anchored and nothing further "+
				"can be packaged: %s", cause.Error())}
	case pulled:
		return fmt.Errorf("the pulled feed's audio filled the anchoring stage's hold before its first video "+
			"arrived, which is the order its fetches completed in and not the feed's, so the channel joins its "+
			"origin again: %w", cause)
	}
	return permanentDefect{fmt.Sprintf(
		"the feed carries no video, so no interval can be anchored and nothing further "+
			"can be packaged: %s", cause.Error())}
}

// absentInputs is the startPolicy defect: a declared track whose input never
// arrived, under strict.
//
// strict is the default because of what the alternative hides. At channel start the
// likeliest cause of a silent input is a configuration error — a wrong port, a group
// with no route, a typo in an interface name — and a channel that went on air with a
// thinner ladder would be serving a manifest that omits a rendition nobody knows is
// missing. Mid-stream the reasoning inverts, and ADR-0012 makes continuing degraded
// the rule there rather than a policy: an input that has produced media and stopped
// is an outage, and taking the healthy renditions off air over it would be the wrong
// blast radius.
//
// Every absent track is named, not just the first. An operator who mistyped one
// digit of a base port has three wrong addresses, and reporting them one restart at
// a time would be three edits.
func absentInputs(absent []trackSpec, after time.Duration) error {
	sorted := slices.Clone(absent)
	slices.SortFunc(sorted, func(a, b trackSpec) int { return strings.Compare(string(a.id), string(b.id)) })

	reasons := make([]string, 0, len(sorted))
	for _, track := range sorted {
		// The input name as well as the address: the address is what is wrong and
		// the input name is the configuration path the operator edits to fix it,
		// channels.<channel>.inputs.<input>.address.
		//
		// A paired track was waited on at every leg that declares it, so each
		// is named, the active first: it is the leg an operator looks at first
		// (dev-2754). A standby is said to have given nothing in time rather than
		// nothing at all, because that is all the deadline knows: a standby
		// that delivered is switched to a lossTimeout after its first unit, and
		// a track counts only once its parameter sets reach the sink, at the
		// next IDR; either can fall past the grace.
		reason := fmt.Sprintf("track %s on input %s: no input at %s after %s",
			track.id, track.input, track.address, after)
		if len(track.standbys) > 0 {
			standbys := make([]string, 0, len(track.standbys))
			for _, standby := range track.standbys {
				standbys = append(standbys, fmt.Sprintf("standby input %s at %s", standby.input, standby.address))
			}
			reason += ", nor in time from " + strings.Join(standbys, " or ")
		}
		reasons = append(reasons, reason)
	}
	return permanentDefect{strings.Join(reasons, "; ")}
}

// undeclarableFormat and unsynthesisableTrack are the two GEN-5 defects: a
// declared format this build cannot open a Configuration on.
//
// They are permanent for the reason every other defect here is. Both reasons are
// a disagreement between the channel document and what this build can code —
// a frame rate the grid cannot express, a coded size hi264 refuses, a channel
// count no committed silence frame covers — and none of them is helped by
// waiting for media that the declaration says need not come.
//
// The track is named for the reason absentInputs names one: a declaration is
// per rendition, and "the declared format cannot be synthesised" sends an
// operator to a frame rate that is right.
func undeclarableFormat(cause error) error { return permanentDefect{cause.Error()} }

func unsynthesisableTrack(track api.TrackID, cause error) error {
	return permanentDefect{fmt.Sprintf(
		"track %s: the declared format cannot be synthesised, so this channel cannot go on air "+
			"before its first ingest: %s", track, cause)}
}

// checkTrackAlignment is the PKG-6 check run against what the stream revealed,
// before a generation opens.
//
// Only this one can be judged there: it is a function of the grid and the declared
// timescales, both of which are known the moment the grid is. The GOP cadence needs
// two random-access points, so it arrives one GOP later and is checked on the unit
// that carries it.
func checkTrackAlignment(grid timing.Grid, specs []packager.TrackSpec) error {
	timescales := make(map[api.TrackID]int64, len(specs))
	for _, spec := range specs {
		timescales[spec.ID] = spec.Timescale
	}
	if err := timing.SegmentInstantsAgree(grid, timescales); err != nil {
		return misalignedTracks(err)
	}
	return nil
}
