package dash

import (
	"fmt"
	"math"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The $Number$ mode is the grid-native one, which is why it is the canonical
// document rather than one of two options. Segment N covers [d·N, d·(N+1)) since
// the grid's origin (TIME-1), so a client derives both the number and the
// availability of every segment from availabilityStartTime and d: the MPD is
// nearly static, and a missing segment is simply absent — the client 404s and
// falls back, which is ADR-0012's DASH mechanism and needs no manifest support at
// all.
//
// Everything here is a pure function of api.ManifestInput. There is no clock, no
// store and no channel state, which is what makes the live tail and a catch-up
// window over the same Interval byte-identical by construction (ARC-3, OUT-6) and
// what lets the whole document be a golden.

// contentType is what OUT-1 requires an MPD to be served as.
const contentType = "application/dash+xml"

// liveProfile is the DASH-IF live profile every dynamic $Number$ MPD claims.
const liveProfile = "urn:mpeg:dash:profile:isoff-live:2011"

// announcedUpdateDivisor is what d is shortened to around a takeover, a
// Configuration's handover or, under periodPolicy "interval", a re-anchor's
// Period: a quarter of it, so a client reloads four times inside the segment
// the boundary lands in.
//
// A quarter and not a half, because the document a client has to have before it
// can fetch across the boundary is the one that first carries the new Period,
// and at a half the worst case is still most of a segment late. A quarter and
// not less because the cadence is also what a CDN's origin sees: every viewer
// of the channel reloads on it, and the shortening is paid for by every one of
// them at once.
const announcedUpdateDivisor = 4

// adoptionRefreshes is how far either side of a takeover the shortened cadence
// holds, counted in *refreshes* and not in seconds: at the nominal cadence one
// refresh is one grid position, so the bound scales with d on its own and a
// channel on a 6 s grid announces over 6 s rather than over a constant somebody
// chose for a 2 s one.
//
// Two either side, which is the two refreshes that can still announce a
// handover before it lands and the two that carry it afterwards — enough for a
// client that missed one reload to have had another, and short enough that the
// shortened cadence is a few refreshes of a channel's life rather than a
// standing cost (m3-contribution AD-8).
const adoptionRefreshes = int64(2)

// Registration happens at init because api.RenderManifest is a dispatcher in a
// package that may not import this one. A build that does not link internal/dash
// simply does not answer for DASH.
func init() {
	api.RegisterRenderer(api.ProtocolDASH, renderNumber)
}

// renderNumber renders the canonical $Number$ MPD.
func renderNumber(in api.ManifestInput) ([]byte, string, error) {
	now := time.UnixMilli(in.NowMS).UTC()

	lock, err := api.TimingLockAt(in.Events, now)
	if err != nil {
		return nil, "", fmt.Errorf("dash: projecting the timeline at %s: %w", now.Format(time.RFC3339), err)
	}
	if in.Grid.Timescale <= 0 || in.Grid.SegmentDuration <= 0 {
		return nil, "", fmt.Errorf("dash: configuration %d has no grid to render against", lock.ConfigID)
	}

	spans := periods(in, lock, now)
	// Served exactly when the SegmentTimeline document lists a Period (#338);
	// see listedPeriods.
	if _, err := listedPeriods(in, lock, spans, now); err != nil {
		return nil, "", err
	}
	document := newDocument(in, fmt.Sprintf("cfg-%d", documentConfig(lock, in, spans)), "manifest.mpd", now, spans)
	sheets := numberedSheets(in, now)
	if err := renderPeriods(document, in, spans, segmentTemplate, sheets); err != nil {
		return nil, "", err
	}
	if closed(in, spans, now) {
		static(document, in, spans, now, false)
	}

	body, err := document.WriteToString("  ", true)
	if err != nil {
		return nil, "", fmt.Errorf("dash: encoding the MPD for configuration %d: %w", lock.ConfigID, err)
	}
	return []byte(body), contentType, nil
}

// newDocument is the dynamic MPD's preamble, shared by both modes so the two
// documents cannot disagree about the arithmetic every Period hangs off:
// availabilityStartTime, the update cadence, the buffer depth and the UTC
// timing source. The SegmentTimeline document then adjusts two of them for
// its own addressing: coverThePresentationDelay and refreshTwiceASegment.
// self is the document's own name under its channel's dash/ route.
func newDocument(in api.ManifestInput, id, self string, now time.Time, spans []periodSpan) *mpd.MPD {
	segment := timing.SegmentDuration(in.Grid)

	document := mpd.NewMPD(mpd.DYNAMIC_TYPE)
	document.Profiles = mpd.ListOfProfilesType(liveProfile)
	document.Id = id
	document.AvailabilityStartTime = mpd.DateTime(instant(availabilityStart(in, spans)))
	document.PublishTime = mpd.DateTime(instant(now))
	document.MinimumUpdatePeriod = mpd.Ptr(mpd.Duration(updatePeriod(spans, now, segment)))
	document.MinBufferTime = mpd.Ptr(mpd.Duration(segment))
	document.TimeShiftBufferDepth = mpd.Ptr(mpd.Duration(timeShiftBufferDepth(in, spans, now)))
	// 2·d plus api.ManifestInput.PresentationDelay: a channel's written
	// presentationDelay less 2·d, or on an hls-program-date-time channel T
	// (ADR-0015's 2026-10-31 amendment), zero otherwise.
	document.SuggestedPresentationDelay = mpd.Ptr(mpd.Duration(2*segment + in.PresentationDelay))
	document.UTCTimings = []*mpd.DescriptorType{
		// A client that anchors on its own clock computes a different live edge
		// from the same MPD, which on a wall-clock grid is the difference between
		// a 404 and a segment. Both sources are the node's own time, so a player
		// reaches no other host for it (#2626).
		//
		// First a HEAD of this document, relative so it resolves against the
		// URL the player fetched it from, which reads net/http's Date header:
		// asked afresh on every sync. dash.js re-asks its last source after a
		// segment 404, and a direct value re-read then is the instant of the
		// manifest it last synced on, up to 600 s old, which would step its
		// clock back by as much.
		mpd.NewDescriptor("urn:mpeg:dash:utc:http-head:2014", self, ""),
		// Then the view instant itself, for a player that cannot read Date
		// (cross-origin, unexposed). To the second, as publishTime is: finer,
		// two refreshes inside one second would be two documents
		// (TestTwoRefreshesInsideOneSecondAreOneDocument). A player sits
		// behind the node by the dropped fraction plus the time from render
		// to its parse, so it asks for the live edge no earlier.
		mpd.NewDescriptor("urn:mpeg:dash:utc:direct:2014", instant(now), ""),
	}
	return document
}

// documentConfig is the Configuration a document's MPD@id names: the one in
// force, or on a programme's document the one covering From, which no later
// update changes, so the id survives the switch to static (ISO/IEC 23009-1
// §5.4: MPD@id is the same in an MPD and its update).
func documentConfig(lock api.TimingLock, in api.ManifestInput, spans []periodSpan) api.ConfigID {
	if in.Window.To.IsZero() {
		return lock.ConfigID
	}
	return spans[0].ConfigID
}

// availabilityStart is the instant a document's Periods count from: the grid's
// origin, or on a programme's document (Window.To set) the start of From's
// position, so a player's timeline runs from zero and the start-over document
// already states the one static it turns into, as a Period's @start may not
// move between updates (internal/timing/projection.go). programmePeriods has
// raised the first Period to From's position, so it starts at 0 and its
// @startNumber and @presentationTimeOffset are From's (segmentTemplate). It is
// every programme's, whatever Window.RebaseToZero says: a static MPD's
// timeline runs from 0, and its start-over document must already say so.
func availabilityStart(in api.ManifestInput, spans []periodSpan) time.Time {
	if in.Window.To.IsZero() {
		return in.Grid.AvailabilityStart
	}
	return timing.InstantOfSegment(spans[0].Grid, spans[0].start)
}

// static turns a closed programme's document static (ISO/IEC 23009-1 §5.3.1.2):
// @mediaPresentationDuration is the programme's listed run, from the start of
// From's position to To, or to a retired span's bound where that comes first
// (programmeEnd). It is To − From on an on-grid From; an off-grid From keeps
// the position holding it (decision, user, 2026-11-02, #1577). The update,
// buffer-depth, delay and clock fields a client only reads on a dynamic
// document go. availabilityStartTime stays: it is the start-over document's,
// which the static one replaces at the same URL.
//
// Until To + 2·d the document stays dynamic (#1525). 2·d is the longest
// @minimumUpdatePeriod either document states, d (newDocument;
// refreshTwiceASegment halves timeline.mpd's), for a player to refresh once
// onto the end, plus d to ask for the last position before the refresh that
// returns static (lead decision 2026-11-02, #1525). It counts from To, the
// first instant the last position can be packaged: a packaging lag past To
// shortens it by as much.
//
// In that span only timeline.mpd (signalEnd) states the end (DASH-IF IOP 4.3
// §4.6.4). manifest.mpd states none until it is static (decision, user,
// 2026-11-03, #1587): a closed programme's last positions are listed once
// reached, not complete (timing.PackagedThrough), so a player may still be
// fetching them when the first document stating the end arrives. dash.js
// 5.2.1 then counts a $Number$ track complete with its last position not yet
// appended (BufferController._checkIfBufferingCompleted, maximumIndex − 1) and
// may then never fire `ended`: a race, 3 of 21 behind-the-edge start-overs. On a dynamic SegmentTimeline dash.js does not act on the end,
// so timeline.mpd keeps it.
func static(document *mpd.MPD, in api.ManifestInput, spans []periodSpan, now time.Time, signalEnd bool) {
	dynamic := now.Before(in.Window.To.Add(2 * timing.SegmentDuration(in.Grid)))
	if dynamic && !signalEnd {
		return
	}
	last := spans[len(spans)-1]
	end := timing.InstantOfSegment(last.Grid, programmeEnd(in, last))
	if end.After(in.Window.To) {
		end = in.Window.To
	}
	document.MediaPresentationDuration = mpd.Ptr(mpd.Duration(end.Sub(availabilityStart(in, spans))))
	if dynamic {
		return
	}
	document.Type = mpd.Ptr(mpd.STATIC_TYPE)
	document.MinimumUpdatePeriod, document.TimeShiftBufferDepth = nil, nil
	document.SuggestedPresentationDelay, document.UTCTimings = nil, nil
}

// updatePeriod is the cadence the document tells a client to re-fetch at: d,
// shortened around a takeover (a Configuration's handover, or a re-anchor's
// Period under periodPolicy "interval") so a client discovers the Period it
// is about to have to switch to inside the segment the boundary lands in rather
// than a segment later.
//
// "Around" is a count of refreshes and not a duration (m3-contribution AD-8):
// the bound is adoptionRefreshes grid positions either side of a takeover, which
// at the nominal cadence is that many refreshes and needs no second constant to
// follow d. Both sides are reachable — ADR-0002 snaps an anchor down, so a feed
// arriving at the wall clock hands over at or below the view position, while a
// feed running ahead of it hands over above one and the announcement is genuinely
// in advance.
//
// It is a pure function of the projected Periods and the view instant, which is
// what makes two nodes serving one channel announce one number (HA-4). Only
// @minimumUpdatePeriod moves: @minBufferTime is a client's buffering target and
// @suggestedPresentationDelay is where the live edge is, and a shortened cadence
// with both of those unmoved is what makes the announcement a re-fetch rather
// than a latency change for every player at once.
func updatePeriod(spans []periodSpan, now time.Time, segment time.Duration) time.Duration {
	for _, span := range spans {
		if !span.takeover {
			continue
		}
		distance := timing.SegmentAt(span.Grid, now) - span.start
		if distance >= -adoptionRefreshes && distance <= adoptionRefreshes {
			return segment / announcedUpdateDivisor
		}
	}
	return segment
}

// renderPeriods renders one Period per Configuration, in the order their
// numbering took over, and no Period@duration: the extent of a closed Period is
// the start of the one after it, which is the DASH default and the only
// statement of the two that cannot disagree with the other. Stating both would
// also make the oldest Period announce the ~56 years between the epoch and now
// as a duration, which is arithmetically true and reads as a defect.
//
// Only the addressing each Representation carries tells the two modes apart,
// and it arrives as buildTemplate, and for a thumbnail track's sheets as sheets
// (thumbnail.go). The image AdaptationSet follows the media ones, so a channel
// without thumbnails renders as it did.
func renderPeriods(
	document *mpd.MPD, in api.ManifestInput, spans []periodSpan, buildTemplate segmentTemplateBuilder,
	sheets sheetAddressing,
) error {
	for _, span := range spans {
		period := mpd.NewPeriod()
		period.Id = fmt.Sprintf("cfg-%d", span.ConfigID)
		if span.interval != 0 {
			period.Id = fmt.Sprintf("cfg-%d-i%d", span.ConfigID, span.interval)
		}
		origin := span.Grid.AvailabilityStart
		if !in.Window.To.IsZero() {
			origin = availabilityStart(in, spans)
		}
		period.Start = mpd.Ptr(mpd.Duration(timing.InstantOfSegment(span.Grid, span.start).Sub(origin)))

		for _, group := range adaptationSets(span.Inits) {
			set, err := renderAdaptationSet(in, span, group, buildTemplate)
			if err != nil {
				return err
			}
			period.AdaptationSets = append(period.AdaptationSets, set)
		}
		set, err := renderThumbnailSet(in, span, sheets)
		if err != nil {
			return err
		}
		if set != nil {
			period.AdaptationSets = append(period.AdaptationSets, set)
		}
		document.Periods = append(document.Periods, period)
	}
	return nil
}

// timeShiftBufferDepth is how far back the manifest says a client may seek: the
// window the caller asked for, narrowed to what this document can stand behind,
// and floored at one segment so a depth of zero can never be advertised.
//
// Two floors narrow it, and they answer two different questions. The
// Configuration's handover answers "how far back has anything been produced at
// all", which is a fact the timeline states per Configuration. The retention
// floor answers "how far back can the bytes still be fetched", which is a fact
// the local tiers state per track. The deeper of the two wins, because a depth
// has to be true of both.
//
// @timeShiftBufferDepth is an MPD-level attribute, so unlike the per-track
// bounds the two renderers apply to their segment runs it has no
// per-Representation floor to spend. It is clamped by the *worst* — the highest
// — floor across the tracks in this document, because a depth is a promise about
// every Representation at once: a client that seeks to the back of the buffer
// expects every rendition it might switch to to have bytes there, and a depth
// sized by the luckiest track would strand it on the others. Averaging or taking
// the median would be a depth that is true of no Representation in particular.
//
// A track with no entry contributes nothing rather than a zero. Zero is a real
// grid position and the floor is one, so folding an absent claim in as one would
// make "nobody is claiming" the loosest possible claim instead of no claim at
// all — the same distinction api.ManifestInput.PackagedThrough draws for the
// other end of the window.
//
// It is also clamped by the oldest Period's *handover* — the position that
// Period's Configuration took its numbering over at, which is where its content
// begins — and not by its @start, which for the oldest Configuration in the log
// is the grid origin decades before anything was written. That clamp is the one
// #39 closes, and it is the same bound internal/hls's mediaRuns and this
// package's own timelineWindow already put on their segment runs; stating it
// here too is what makes an MPD's depth and a playlist's enumeration describe
// one window rather than two.
//
// The clamp is deliberately *not* read off the store, and that is what keeps it
// right through #119's change rather than in spite of it. RetainedFrom is what
// the node can still serve — after a restart with `segdir` that includes a
// previous process's spilled packs, which is why a direct URL into them works
// — and it is not a statement about which positions a document may list:
// @timeShiftBufferDepth has no way to say "this much, but only here", so a depth
// taken off the store would promise seekable range over the holes a restart left
// as well as over the media it kept.
//
// What changed is where the answer comes from, not the answer. A restart that
// *resumes* its namespace now reaches its Configuration's numbering back to the
// oldest position the volume holds and records every hole as a closed
// api.SegmentsMissing span (#119), so the handover clamp below follows it down
// on its own and the depth is the window both documents actually list — the
// timeline says "this much, and here are the positions that are not there",
// which is the sentence a depth could not say. A restart that *mints* —
// changed grid, track set or init, or no resumable record on the volume — inherits nothing, its
// handover is where this process began, and the clamp shortens the advertised
// window on both protocols exactly as it did before. One rule, two outcomes,
// and both read off the log this renderer already projects from.
//
// A node that has *not* restarted pays nothing for it: its handover is where the
// channel started, which is below any window it has been running longer than,
// and the clamp is free. Where it does bite besides a mint is the first
// window of a channel's life, where it is the same correction — a channel six
// seconds old advertised a minute of depth over six seconds of content, and its
// media playlist listed three segments.
//
// Which bound binds decides the arithmetic, and each rule is both stable and
// covering on its own (#722):
//
//   - **The window binds** — the oldest Period's first listed position is the
//     one the window's bottom falls in — and the depth is the window itself.
//     It is constant, so every refresh agrees, and the first listed position
//     ends after the window's bottom, so it is inside. A programme's is the
//     exception: its bottom is a fixed From, its document lists From's position
//     from its start, and the depth runs from that start, so the first listed
//     position is inside a client's now − depth too (D-2549-1, #2549).
//   - **A grid boundary binds** — the oldest Period's handover, or its
//     retention floor — and the depth runs from the start of that first listed
//     position (timelineWindow's First, raised here to the floor, which
//     timelineWindow does not read), truncated to whole positions of the
//     oldest Period's own grid. Measured from a fixed instant it would grow by a
//     millisecond every millisecond; truncated it moves once a position, like
//     everything else here (publishTime is written to the second, and the
//     positions a client may seek to are d apart). Truncating moves the edge up
//     by less than one of those positions, so the edge stays at or after the
//     first listed position's start and before its end: that position is inside
//     and the one before it is not.
//
// Both halves were once wrong. Truncated on the live d, a d increase moved the
// edge by up to one live d, more than a whole retired position. Measured from
// the window's bottom snapped to the grid and then truncated, a window that is
// not a whole number of positions (61 s at 2 s) made the depth flip between two
// values inside one position. The one-position minimum is the oldest Period's d
// too, so the depth is the window or a whole number of the positions it
// describes, and the live d does not enter it.
//
// The retention floor is the oldest Period's own, whichever Configuration that is
// (api.ManifestInput.RetainedFromByConfig, #723), and never the floor of the one
// in force applied to an older Period: a floor of ~the reconfiguration instant is
// exactly what a fresh Configuration reports, so that would collapse the
// advertised depth to one segment at every reconfiguration, on a document that
// goes on listing a full window. Applying the retired Period's own floor is what
// keeps the depth off the positions its namespace has let go. A Period whose own
// floor has passed its bound holds nothing at all, and the depth is then the next
// Period's. The handover clamp is read from the log, about the very Period it
// bounds, as before.
func timeShiftBufferDepth(in api.ManifestInput, spans []periodSpan, now time.Time) time.Duration {
	oldest := spans[0]
	for _, span := range spans {
		if span.held {
			oldest = span
			break
		}
	}
	quantum := timing.SegmentDuration(oldest.Grid)
	if in.Window.From.IsZero() {
		return quantum
	}
	// The view instant and not To is the top of it: a programme still airing is
	// seekable back to From (decision, user 2026-10-30, #1502), and a closed
	// one is static and states no depth at all.
	first := timelineWindow(in, oldest, now).First
	if floor, claimed := worstRetainedFrom(in, oldest); claimed && floor > first {
		first = floor
	}
	if from := timing.SegmentAt(oldest.Grid, in.Window.From); first <= from {
		// A programme's document lists From's whole position, from its start
		// (the first S@t, the PTO), and a client's window begins at now − depth,
		// so the depth counts from that start, not from From (D-2549-1, #2549).
		if !in.Window.To.IsZero() {
			return max(now.Sub(timing.InstantOfSegment(oldest.Grid, from)), quantum)
		}
		return max(now.Sub(in.Window.From), quantum)
	}
	return max(now.Sub(timing.InstantOfSegment(oldest.Grid, first)).Truncate(quantum), quantum)
}

// heldFrom is the index of the oldest Period its own namespace still holds
// anything of: a Period whose retention floor has passed its bound has let go of
// its whole run, and the next one is then the oldest with anything in it. The
// Period in force always holds, because it has no bound.
func heldFrom(in api.ManifestInput, spans []periodSpan) int {
	for i, span := range spans {
		if floor, claimed := worstRetainedFrom(in, span); !span.Bounded() || !claimed || floor < span.Bound {
			return i
		}
	}
	return len(spans) - 1
}

// worstRetainedFrom is the highest retention floor among the tracks this
// document describes in one Period, on that Period's own namespace (#723), and
// it reads the Period's Inits rather than the whole map: a per-track media
// playlist narrows Inits to one rendition and a full MPD carries the ladder, so
// a floor for a track that is not in this document is a floor about somebody
// else's manifest. timing.RetentionFloor says which floor is a span's own.
func worstRetainedFrom(in api.ManifestInput, span periodSpan) (int64, bool) {
	var (
		worst   int64
		claimed bool
	)
	for track := range span.Inits {
		floor, known := timing.RetentionFloor(in, span.ConfigSpan, track)
		if !known {
			continue
		}
		if !claimed || floor > worst {
			worst, claimed = floor, true
		}
	}
	return worst, claimed
}

// segmentTemplate is the $Number$ template, per Representation.
//
// The paths are relative to the manifest's own directory and mirror the storage
// key one-to-one: channel/{configID}/{track}/$Number$ (ARC-1). A URL, a store key
// and a grid position are therefore the same identifier all the way to the
// player, and a CDN caches each segment once however the protocols are mixed.
//
// @startNumber is the Period's own start — the grid position its Configuration's
// numbering took over at — and @presentationTimeOffset is that same position
// restated in the template's timescale. The three attributes are one statement
// written three times, and the client-visible consequence is that $Number$ stays
// the grid position: DASH resolves segment k to periodStart + (k − startNumber)·d,
// which with periodStart = startNumber·d is k·d, the instant the grid already
// puts it at. @presentationTimeOffset carries the same equality into the media
// timeline, where a tfdt of k·D has to land at k·d rather than at a Period's own
// offset — so a client's presentation timeline runs continuously across a
// Configuration boundary instead of restarting at it.
//
// The oldest Configuration in the log takes over at position 0, so the whole of
// this collapses to the shape it had before there were Periods: start PT0S,
// startNumber 0, no @presentationTimeOffset. That is not a compatibility branch
// but the same arithmetic with nothing in front of it, and it is why a
// single-Configuration channel's document is unchanged to the byte.
//
// Raising @startNumber *without* moving Period@start would be the defect the old
// comment here warned about — it would re-index every segment in the document
// and put a whole window's worth of URLs on the wrong bytes. The two move
// together or not at all, which is why they are derived from one field.
//
// How far back a client may seek is still @timeShiftBufferDepth and nothing
// else, which is where the retention floor is spent.
//
// @timescale is the track's own media timescale, not the grid's, and @duration is d
// restated in it through timing.TrackSegmentDuration — the same function the
// packager derives a segment's tfdt from.
//
// Declaring the grid's 240000 for every track would also be arithmetically right in
// this mode: 480000/240000 and 96000/48000 are both two seconds, and every
// Representation's boundaries would still be the same instants. It is wrong for what
// comes next. SegmentTimeline's S@t is a presentation time in @timescale units, and
// the value that lands there is a tfdt, which is counted in the track's media
// timescale — so a declared timescale that is not the media one makes every S@t a
// conversion, exact only when the two happen to divide. Declaring the media
// timescale now means the manifest and the boxes cannot disagree later, in the one
// mode where the disagreement would be silent.
//
// For audio the media timescale is timing.AudioTimescale whatever the sample rate:
// the packager writes every audio track's mdhd in 48000, a 44.1 kHz track included.
// Declaring the sample rate here instead once made both documents answer 500 at
// d = 2.002 s, where a segment is 88288.2 ticks of 44100 and a whole 96096 of
// 48000 (#660).
func segmentTemplate(
	span periodSpan, trackTimescale int64, ref api.InitRef,
) (*mpd.SegmentTemplateType, error) {
	duration, err := timing.TrackSegmentDuration(span.Grid, trackTimescale)
	if err != nil {
		return nil, err
	}
	if span.start < 0 || span.start > math.MaxUint32 {
		// @startNumber is an xs:unsignedInt, so the spec itself caps the
		// handover a $Number$ document can state. On an epoch-anchored grid the
		// position is the age of the epoch over d, and only a second
		// Configuration reaches it, since the first hands over at zero. 2³² of
		// them is about 0.42 s of d against the epoch's age in 2026, 0.5 s in
		// 2038 and 1 s in 2106 — so the loader refuses a segmentDuration below
		// 1 s (#567) and this is the floor under that refusal. Refusing by name
		// beats emitting a wrapped number, which would address a client at
		// bytes 4294967296 positions away.
		return nil, fmt.Errorf(
			"dash: configuration %d hands over at grid position %d, which @startNumber cannot state in 32 bits",
			span.ConfigID, span.start)
	}

	template := mpd.NewSegmentTemplate()
	template.Initialization = fmt.Sprintf("../%d/%s/init-%d.mp4", span.ConfigID, ref.Track, ref.Version)
	template.Media = fmt.Sprintf("../%d/%s/$Number$.m4s", span.ConfigID, ref.Track)
	template.StartNumber = mpd.Ptr(uint32(span.start))
	template.Timescale = mpd.Ptr(uint32(trackTimescale))
	template.Duration = mpd.Ptr(uint32(duration))
	if span.start > 0 {
		// Zero is the attribute's default, so the Period that takes over at the
		// grid origin states nothing: an attribute written to say what its
		// absence already says is one more thing to keep consistent.
		template.PresentationTimeOffset = mpd.Ptr(uint64(span.start) * uint64(duration))
	}
	return template, nil
}

// instant renders a time the one way this package ever renders one: UTC,
// second-resolution, so two nodes' manifests are comparable byte for byte.
func instant(t time.Time) string { return t.UTC().Format(time.RFC3339) }
