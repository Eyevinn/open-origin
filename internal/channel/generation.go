package channel

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/Eyevinn/mp4ff/avc"
	"github.com/Eyevinn/mp4ff/hevc"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/packager"
	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/slate"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A generation is one ConfigID and everything scoped to it. Building it needs
// facts only the stream can supply — the frame rate, the anchor, and every
// declared track's parameter sets — so it is built lazily, on the first complete
// track set, and not at sink start.
//
// That is also what retires M0's placeholder. The null writer opened a
// Configuration with an empty grid on purpose, because "a plausible-looking
// 240000/2s would be a number nobody chose". A generation is never opened before
// the stream has said what it is, so it never has to choose one.
//
// The ConfigID itself is projected from the log rather than counted:
//
//	prior := api.TimingLockAt(timeline events for this channel, now)
//	  ErrNoTimingLock                → this channel has never run: ConfigID 1
//	  prior matches what we observed  → reuse prior.ConfigID
//	  otherwise                      → prior.ConfigID + 1
//
// Reusing a ConfigID across a restart is the point, not an optimization: ADR-0004
// says two runs of content that differ only by an outage between them share one
// Configuration, and the store's monotonic cursor is what keeps the resumed run
// from rewriting the outage's numbers.

// observation is what the stream revealed before the generation was opened: the
// grid the anchoring stage derived, the anchor it snapped, and each declared
// track's parameter-set epoch.
type observation struct {
	grid   timing.Grid
	anchor timing.Anchor
	drift  *int64 // anchor's api.IntervalOpened.Drift
	sets   map[api.TrackID]api.ParamSets
}

// complete reports whether every declared track has stated its parameter sets. A
// Configuration is {framerate, GOP, track set, codec, init} as observed from the
// stream, so a missing track's init is a Configuration that cannot be described.
func (o observation) complete(tracks []trackSpec) bool {
	if o.grid == (timing.Grid{}) {
		return false
	}
	for _, track := range tracks {
		if _, stated := o.sets[track.id]; !stated {
			return false
		}
	}
	return true
}

// generation is one Configuration's worth of state.
type generation struct {
	configID api.ConfigID
	grid     timing.Grid
	writer   *output.Writer
	packager *packager.Packager
	interval api.IntervalID

	// anchor is the open Interval's PTS-to-grid map as the anchoring stage
	// stated it. It is kept so that a unit arriving with a boundary can be asked
	// the one question that decides what the boundary was: did the anchor
	// actually move. A re-anchor and a reconfiguration both reach the sink as a
	// run whose timestamps left the old anchor, and a Configuration that was just
	// minted has already opened its first Interval on the new one — so without
	// this comparison a reconfiguration would record a second Interval with no
	// content in it.
	//
	// As the stage stated it, and not as the log recorded it, because those two
	// are no longer always the same value: a Configuration whose handover
	// collided with its predecessor's had the anchor it *published* pushed one or
	// more whole cells forward (timing.PushPast). The published pair describes the
	// same map, so nothing downstream can tell the difference — but comparing a
	// unit's own anchor against the pushed one would find them unequal on the very
	// first unit after the boundary and open the empty Interval this field exists
	// to prevent.
	anchor api.TimingAnchor

	// drift is the open Interval's drift as the log last recorded it: its
	// api.IntervalOpened.Drift, or the api.IntervalDriftMeasured a same-map
	// release wrote after it (recordDrift).
	drift *int64

	// handover is the grid position *this run's* numbering takes over at: the
	// position the anchor the stream established names, after ADR-0004's
	// push-forward.
	//
	// It is the write rule rather than the rendering one, and on a resumed
	// Configuration those are two different positions. What
	// internal/dash/period.go and internal/hls/configuration.go floor on is the
	// published anchor, which a restart reaches back to the oldest position the
	// volume already holds under this namespace (#119) — content this
	// Configuration produced, in an earlier process. What may be *written* is
	// bounded by this field: everything below it belongs either to the
	// Configuration that came before or to a run of this one that has already
	// committed its bytes, and push drops a unit that lands there rather than
	// writing it into a position somebody else's document advertises. The fill
	// reads it for the same reason — a cold-started channel fills from its own
	// handover (#23), never from a window it inherited and did not write.
	handover int64

	// held is, per track, the first position this run may write: the handover,
	// or the position above the newest one the namespace already holds for the
	// track (trackHandovers). A held position keeps the bytes it was served
	// with, so push drops a unit below it as it drops one below the handover
	// (OUT-8, #2271).
	held map[api.TrackID]int64

	// wrote is the tracks that have placed a unit under this Configuration, and
	// tracks is how many it has to hold before this Configuration is one a
	// successor must hand over *after* rather than replace.
	//
	// Every track, not the first one, because a Period is rendered for the whole
	// track set: internal/dash/period.go gives each one an AdaptationSet over the
	// Period's whole extent and internal/hls/media.go lists a closed
	// Configuration's run for every track from its handover, neither of them
	// asking which tracks actually produced there. A Configuration holding a
	// position it filled for one rendition and not for the others is therefore a
	// position advertised and 404ed on every other rendition — measured on a
	// ladder where the coalescing wait committed on one leg's new epoch while the
	// other two legs' units were still held, so the Configuration it minted
	// covered a grid position it never wrote v1080 into
	// ("reconfiguration cycle 2 availability incomplete: positions=2 rows=2
	// plain404=1", 17:19:26Z). Such a Configuration is exactly what
	// internal/dash/period.go's truncation is for, so it is left to it.
	wrote  map[api.TrackID]bool
	tracks int

	// derived is the I-frame track each declared track has, keyed by the track
	// the units arrive on — so only the video ones are in it (PKG-12).
	//
	// It exists for the fill, which has to mark both members of a filled
	// position rather than only the one the units name. Asking the track set
	// rather than spelling iframe.TrackFor(track) at the call site is not
	// tidiness: a mark for a track that never opens a segment is never pruned,
	// because the prune runs when that same track opens a later position, so
	// marking an audio track's non-existent sibling would grow a set by one
	// entry per filled position for the life of the Configuration.
	derived map[api.TrackID]api.TrackID

	// inband is, per AVC track, the parameter sets a decoder of this
	// Configuration's stream has in force in the latest position: the init's,
	// replaced by whatever sets a position's opening sample carried in band
	// (internal/demux leaves AVC sets in the sample where the encoder put them,
	// and a slate IDR carries its own). An absorbed epoch reaches no init and
	// no observed record, by design (reconfigureIfChanged), so this is the
	// only place that knows a declared channel's decoder is running on
	// libx264's SPS rather than the generator's — and a pad is coded against
	// the SPS the decoder has, or its slice headers do not parse (#371).
	// Scoped to the generation because a new init is a new starting point for
	// every decoder.
	inband map[api.TrackID]heardSets

	// thumbs is the image track's stage, nil on a Configuration with none
	// (thumbnail.go).
	thumbs *thumbnails
}

// heardSets is what inband holds for one track: the latest position a sample
// opened, and the sets in force from it on — no records until a sample carried
// any.
type heardSets struct {
	segment int64
	sets    api.ParamSets
}

// hear records the parameter sets an AVC sample carries in band when it opens a
// position, over the ones in force before it: a sample restating only its PPS
// keeps the SPS in force, which is how a decoder applies them.
//
// Only the opening sample, because a later one in the same position that
// carries sets is not one the packager writes. It is an encoder restarting into
// the cell its predecessor's tail is still open in, whose whole run there is
// dropped (#271), or the IDR after a hole, which is dropped with the rest of the
// position (ADR-0008). Both are exactly the cut a pad then covers, so recording
// their sets would code the pad against a picture's sets the stream never
// carried. The case this does not follow is an encoder changing its
// slice-shaping sets at an extra IDR inside a position without restarting,
// which none has been seen to do.
//
// HEVC needs no such record: internal/demux strips the sets out of every HEVC
// sample (es/hevc.go), so its decoder only ever has the init's.
func (g *generation) hear(placed timing.GridUnit, stated api.ParamSets) {
	track := placed.Unit.TrackID
	heard, opened := g.inband[track]
	if stated.Codec != api.CodecAVC || opened && placed.Segment <= heard.segment {
		return
	}
	heard.segment = placed.Segment
	if sps, pps := inbandAVC(placed.Unit.Payload); len(sps) > 0 || len(pps) > 0 {
		heldSPS, heldPPS, _ := paramsets.SplitAVC(g.inForce(track, stated).Records)
		if len(sps) == 0 {
			sps = heldSPS
		}
		if len(pps) == 0 {
			pps = heldPPS
		}
		heard.sets = api.ParamSets{Codec: api.CodecAVC, Records: slices.Concat(sps, pps)}
	}
	g.inband[track] = heard
}

// inForce is the parameter sets a decoder of this track has in force: the last
// ones a position opened on, or the init's.
func (g *generation) inForce(track api.TrackID, stated api.ParamSets) api.ParamSets {
	if heard := g.inband[track]; len(heard.sets.Records) > 0 {
		return heard.sets
	}
	return stated
}

// inbandAVC is the SPS and PPS NAL units a length-prefixed AVC sample carries
// ahead of its first slice, copied so that the record outlives the sample.
func inbandAVC(sample []byte) (sps, pps [][]byte) {
	for offset := 0; offset+4 <= len(sample); {
		size := int(binary.BigEndian.Uint32(sample[offset:]))
		offset += 4
		if size <= 0 || size > len(sample)-offset {
			return sps, pps
		}
		nalu := sample[offset : offset+size]
		offset += size
		switch naluType := avc.GetNaluType(nalu[0]); {
		case naluType == avc.NALU_SPS:
			sps = append(sps, bytes.Clone(nalu))
		case naluType == avc.NALU_PPS:
			pps = append(pps, bytes.Clone(nalu))
		case avc.IsVideoNaluType(naluType):
			return sps, pps
		}
	}
	return sps, pps
}

// unoccupied is the handover floor of a Configuration with nothing in front of
// it: no position at all. It is math.MinInt64 rather than 0 or -1 because grid
// position 0 is a real position — the grid counts from the Unix epoch (TIME-1),
// so 0 is 1970 and negative positions are 1969 — and a floor stated as "before
// the epoch" would still be a floor a channel could be pushed off.
const unoccupied = int64(math.MinInt64)

// open projects the log, compares it against what the stream revealed, and builds
// the generation: a ConfigID, a writer over a fenced session pair, and a packager
// over that writer.
func (s *Sink) open(ctx context.Context, observed observation) (*generation, error) {
	next, err := s.nextConfigID(observed)
	if err != nil {
		return nil, err
	}
	configID := next.configID

	// Where this Configuration's numbering takes over, which is not always where
	// its anchor snapped to. ADR-0002 snaps down to the grid boundary containing
	// an arrival, so a Configuration minted less than one d after the one before
	// it — two ffmpeg restarts inside one 2 s cell, which chunkDuration=500ms
	// makes reachable because a position is advertisable long before its segment
	// closes — would otherwise hand over at the position its predecessor is
	// already rendered at, and internal/dash/period.go would correctly truncate
	// that predecessor to nothing and drop a Period it had already published. So
	// the handover is pushed past it, the map is left exactly where it was, and a
	// Configuration that produced content keeps every position it produced it in
	// (ADR-0004's push-forward, see timing.PushPast).
	stated := observed.anchor.Published(observed.grid)
	published := timing.PushPast(stated, observed.grid.Config(), s.handoverFloor(next.occupied))

	specs, inits, err := s.describeTracks(observed)
	if err != nil {
		return nil, err
	}
	// The image track is an init and not a spec: the packager never sees it,
	// and neither ConfigurationOpened.Tracks nor MON-11 lists it (PKG-12).
	imageInit, thumbs := s.thumbnailInit(observed)
	if thumbs != nil {
		inits = append(inits, imageInit)
	}

	// PKG-6, before a single byte is written. A track set whose timescales put
	// segment N at two different instants cannot be switched between, and the
	// arithmetic that says so is a function of the grid and the declaration —
	// both known here, neither improved by waiting.
	if err := checkTrackAlignment(observed.grid, specs); err != nil {
		return nil, err
	}

	// Where this run's own numbering begins, which on a resume is not where the
	// Configuration's does. The window the volume already holds under this
	// namespace is this Configuration's own content, so the anchor it announces
	// reaches back to the oldest position of it — see resumedWindow — while
	// everything that writes stays bounded by `live`, the first position this
	// process can produce. After the alignment check rather than before it,
	// because this reads a footer per track off the volume and a Configuration
	// that cannot be packaged is not going to spend them.
	live := timing.SegmentAt(observed.grid.Config(), published.At)
	resumed, adoptedFrom := s.resumedWindow(next, observed.grid.Config(), live, specs, imageInit.Ref.Track)
	announced := timing.PullBackTo(published, observed.grid.Config(), adoptedFrom)

	// And what the run before this one left unruled, on the one branch that has
	// a run before it on a log that outlived it (#123, #124). It is stated in the
	// same rows as the inherited window because it is the same kind of fact — a
	// closed missing span the writer records with the opening events — and the
	// two are never both non-empty: one reads a volume the log did not survive
	// on, the other reads the log.
	resumed.Holes = append(resumed.Holes, s.unsettled(next, live, specs)...)

	// And what the Configuration this one takes over from left unruled below
	// this one's handover, on its own namespace (#721). Stated here because this
	// is the moment the handover is known, with the opening rows, so no document
	// ever lists the successor without it.
	resumed.Holes = append(resumed.Holes, s.retiredTail(next, observed.grid.Config(), live)...)

	opened := s.options.Clock.Now()

	// GEN-7's machine, built once for the sink rather than once per generation.
	// It is seeded at the opening instant so that a channel nothing ever arrives
	// on fills on the loss timeout after it opened rather than on the loss
	// timeout after the epoch, and it is *not* rebuilt by a reconfiguration: an
	// outage that a format change interrupts is one outage, and rebuilding here
	// would end the fill and re-open it a tick later (see fill.go).
	if s.detector == nil {
		s.detector = newLossDetector(s.options.Filler, s.options.Report, s.channelLog(),
			s.options.Tracks, s.frontierAt(opened))
	}

	// The presence tracker is built before the writer because the writer needs the
	// state it derives: a Configuration that opened without a declared track is
	// degraded from its first row, and a log that said LIVE and then DEGRADED at
	// one instant would record a transition that never happened. A fill already in
	// force is the same kind of opening condition, and it arrives the same way.
	//
	// The opening instant is the same one the detector is seeded at, and for the
	// same reason one identity down: a tracker whose silence clock started at the
	// epoch would never start it at all, because the clock is per track and a
	// track that produces nothing here has no arrival to start it from.
	presence := newPresence(s.options.Report, s.options.Tracks, s.absent, s.detector.filled(),
		s.frontierAt(opened), s.options.SegmentGranular, s.segmentDuration(), s.options.SourceSegment)
	presence.ownClauses = s.options.Frontier != nil

	programmes, err := s.recordedProgrammes()
	if err != nil {
		return nil, err
	}
	replayed := s.journalledProgrammes(programmes)

	// Before the writer, which seeds this Configuration's watermarks: after it,
	// a log that outlived its process would read as one this process published,
	// and the raise off the volume would never be taken (packagedThrough).
	building := s.killedBuilding(next, specNames(specs))
	handovers := s.trackHandovers(next, live, specs, building)
	for track, at := range building {
		// Below live, unsettled's span from the newest pack already covers it.
		if at >= live {
			resumed.Holes = append(resumed.Holes, output.Hole{Track: track, From: at, To: at + 1})
		}
	}

	writer, err := output.NewWriter(ctx, output.WriterOptions{
		Channel:        s.options.Channel,
		ConfigID:       configID,
		Store:          s.options.Store,
		Timeline:       s.options.Timeline,
		Checkpoints:    s.options.Timeline,
		Clock:          s.options.Clock,
		Grid:           observed.grid.Config(),
		ChunkDuration:  observed.grid.ChunkDuration(),
		ReferenceVideo: s.options.ReferenceVideo,
		Tracks:         declaredNames(specs),
		Inits:          inits,
		Classification: s.options.Classification,
		Anchor:         announced,
		Drift:          observed.drift,
		Resumed:        resumed,
		PeriodPolicy:   s.options.PeriodPolicy,
		// The renderers list what the backstop ruled, on the anchor whose
		// positions are ruled on the origin's live edge (#1343).
		Resolved:   s.frontier != nil,
		State:      presence.State(),
		Interval:   next.interval,
		Schedule:   s.options.Schedule,
		Programmes: programmes,
		Replayed:   replayed,
		Journal:    s.journalProgramme,
		Logger:     s.channelLog(),
	})
	if err != nil {
		return nil, err
	}

	// The volume's own copy of what just opened, for the next process to read
	// (#116). After the writer rather than before it, because a record naming a
	// Configuration that failed to open would send the next restart to resume a
	// namespace nothing was ever written into; and from the writer rather than
	// rebuilt here, so the bytes on disk are the row the log holds. It never
	// fails the open — see recordConfiguration.
	s.recordConfiguration(writer.Configuration())

	media, err := packager.New(packager.Options{
		Writer:   writer,
		Tracks:   specs,
		Handover: handovers,
		Clock:    s.options.Clock,
		// Through the tracker rather than straight to the node's reporter. The
		// packager's deadline backstop is what decides that a track stopped
		// producing when no neighbour is producing either — the case the
		// leading-edge comparison cannot see — and routing its verdict through
		// one tee is what keeps channel_state and the SegmentsMissing rows from
		// disagreeing about when that happened. Everything else forwards
		// unchanged.
		Report:  stallWatch{report: s.options.Report, to: presence},
		Missing: writer,
		// GEN-8, and the reason it is passed here rather than decided here: the
		// policy is one channel-document value, and where it is *applied* is
		// segment completion, which only the packager sees (AD-7). The sink is
		// the concealer because the frames come from the same generator the
		// switchover uses — see fill.go's Conceal.
		GOPPolicy: packager.Policy(s.options.Filler.GOPPolicy),
		Conceal:   s,
		Concealed: writer,
		Logger:    s.channelLog(),
		// The channel's declaration and not the anchor's, so a follower that
		// rebuilt its anchor from the timeline normalises identically (#317).
		InheritedTimeline: s.options.InheritedTimeline,
		// What bounds the deadline backstop's catch-up (#2677): the window the
		// stage was built with, the one its CMAF-Ingest door derives its
		// wall-clock bound from (stages.go).
		Window: s.options.Window,
	})
	if err != nil {
		// The writer already holds the channel's fence and has announced a
		// Configuration; leaving it open behind a failed packager would advertise
		// a Configuration nothing writes into.
		_ = writer.Close()
		return nil, err
	}

	if s.options.Report != nil && s.options.AnchorSource != "" {
		// ADR-0002's flag, reported once a generation exists rather than at sink
		// start: before the grid is pinned there is no anchor to describe, and a
		// series claiming a channel's numbering is reproducible before any
		// numbering has happened would be a claim about nothing.
		// The declared word and what this build is running on, which is the
		// pair the series exists to compare (m3-contribution AD-6).
		// InheritedTimeline is the same boolean the anchoring stage's bypass is
		// switched by, so the value is what the stage does and not a second
		// reading of the document. In this build the pair cannot disagree.
		// Both are translated from the one declared word (stages.go's
		// inheritedTimeline), and a stage on the bypass has no arrival anchor
		// to fall back to: it anchors on a fragment's own tfdt over d, or it
		// holds, never snapping, until the channel fails. So a declared
		// cmaf-ingest-tfdt channel always reads 0 here and A25 cannot fire
		// (docs/runbook.md section 8). The test that pins this is
		// TestADeclaredTfdtAnchorIsNeverAnArrivalSoItsGaugeReadsZero.
		s.options.Report.Anchored(s.options.AnchorSource, s.options.InheritedTimeline)
	}

	thumbs.start(ctx, writer, thumbnailStart(resumed, imageInit.Ref.Track, adoptedFrom))

	// The generation exists, so the tracker may speak. Reporting from its
	// constructor would have left a metric claiming a channel is live behind a
	// writer or a packager that then failed to build.
	presence.announce()
	s.presence, s.published = presence, presence.State()

	generation := &generation{
		configID: configID,
		grid:     observed.grid,
		writer:   writer,
		packager: media,
		interval: max(firstInterval, next.interval),
		anchor:   stated,
		drift:    observed.drift,
		handover: live,
		held:     handovers,
		wrote:    make(map[api.TrackID]bool, len(specs)),
		// The declared tracks, not every spec: a derived track is packaged from
		// its parent's units inside packager.Push and never reaches deliver, so
		// counting it here would make the claim below unreachable and leave every
		// Configuration's handover floor where the log projected it.
		tracks:  len(declaredNames(specs)),
		derived: derivedTracks(specs),
		inband:  map[api.TrackID]heardSets{},
		thumbs:  thumbs,
	}

	// Which of this Configuration's tracks the generator can stand in for, asked
	// once here rather than once per outage. It reads s.current, so it runs after
	// the caller has installed the generation — see openWithHeld and
	// commitReconfigure, which are the two callers and both do.
	return generation, nil
}

// timescaleOn is the media timescale a declared track counts its samples in: the
// one the operator stated, or TIME-2's derivation from the kind — the
// Configuration's own for video, 48000 for audio.
//
// It is a method rather than a line inside describeTrack because the slate seam
// needs the same number for the same track (api.SlateTarget.Timescale), and two
// derivations of it would be two chances to lay a generated frame on a grid the
// live media is not on.
func (t trackSpec) timescaleOn(grid timing.Grid) int64 {
	if t.timescale != 0 {
		return t.timescale
	}
	if t.kind == paramsets.KindVideo {
		return grid.Config().Timescale
	}
	return timing.AudioTimescale
}

// nextConfigID is the projection. It runs over the channel's own events, because a
// node runs many channels into one log and another channel's Configuration says
// nothing about this one's.
//
// The second result is the handover the Configuration about to open has to clear:
// the position the Configuration in force took its own numbering over at, or,
// when the one about to open *is* that Configuration resumed, the newest
// position its run settled (#923). Both
// answers come out of the same projection because they are the same question
// asked twice — "what is already in front of us" — and reading them apart would
// be two passes over one log that could disagree about which row is the prior
// one.
//
// Every ConfigID it *mints* is then raised above what the spill directory shows
// this channel has already spent (aboveSpilled). The projection is correct given
// its input, and in the standalone profile its input is not: internal/timeline's
// log lives in the process, so a restarted node reads an empty log, concludes the
// channel has never run, and answers 1 — whatever the operator edited in between.
// The directory names under segdir are the record that survived, and reading them
// is what keeps one namespace from holding two formats.
//
// A *resumption* is the one answer the floor is not applied to, and that is the
// whole of the difference between this being a fix and being a second defect. The
// same Configuration continuing is not minting anything: the packs under its
// namespace are its own, written by this same declaration on this same grid, and
// raising it above them would move a channel nobody edited to a new namespace on
// every restart — which is exactly the property synthesise's doc comment names as
// stable across restarts, and losing it would strand a whole window of media per
// restart under a number no manifest ever mentions again.
//
// **That exemption did not reach the profile the floor exists for, and for a
// while nobody noticed.** A resumption is decided by matching the observation
// against a `prior`, and a `prior` comes from the projection — so in the
// standalone profile, where the log dies with the process, there was never one to
// match against and every restart took the mint path. The stranding the paragraph
// above prices as the cost of getting this wrong was therefore the *ordinary*
// outcome of a restart with segdir, measured at a whole window per restart
// (#116). What makes the exemption reachable is the volume answering the question
// the log cannot: internal/store keeps the latest ConfigurationOpened beside the
// namespaces, api.TimingLockAt turns that one row back into a `prior`, and
// matching it is matching the same evidence the in-process projection would have
// offered.
//
// The floor the record is judged against is max(highest namespace, the record's
// own ConfigID), which is at least as high as the directory names alone. A run
// that opened a Configuration and spilled nothing under it leaves no directory,
// so the names alone would let a later mint reuse a number that has already been
// announced to a client; the record remembers it. A resumption needs the record
// to *be* that floor — anything lower describes a namespace the volume has
// already moved past — and mints floor+1 otherwise, which is what every restart
// did before the record existed.
func (s *Sink) nextConfigID(observed observation) (opening, error) {
	events, err := s.options.Timeline.QueryChannel(s.options.Channel, time.Time{}, time.Time{})
	if err != nil {
		return opening{occupied: unoccupied}, fmt.Errorf(
			"channel: projecting %s's timeline: %w", s.options.Channel, err)
	}

	prior, err := api.TimingLockAt(events, s.options.Clock.Now())
	if errors.Is(err, api.ErrNoTimingLock) {
		// The channel has never run, as far as this log knows. ConfigID 1 rather
		// than 0: a configID appears in storage keys, where a leading zero reads
		// as "unset" to the first person who greps for one. In the standalone
		// profile this is also the answer a restarted node gets for a channel that
		// has run for a week, which is why the floor below is consulted here at
		// all.
		minted, resumed, floorErr := s.resumedOrMintedAboveSpilled(observed)
		return opening{configID: minted, occupied: unoccupied, resumed: resumed}, floorErr
	}
	if err != nil {
		return opening{occupied: unoccupied}, fmt.Errorf(
			"channel: projecting %s's timeline: %w", s.options.Channel, err)
	}

	if s.matches(prior, observed) {
		// A resumption, not a handover: the same Configuration continuing after an
		// outage keeps the position it took over at the first time it opened —
		// internal/dash/period.go says so in as many words, "the first row wins,
		// because the handover is when the numbering took over and a resumption is
		// not a handover" — so no earlier Configuration is in front of it to clear.
		//
		// Its own predecessor's last settled position is, though (#923). A restart
		// under a running encoder brings the feed back inside one d, and its first
		// IDR can snap into the cell the predecessor's stop just padded and
		// completed. The store's monotonic cursor did not keep the resumed run out
		// of it: it refuses the replay (ErrConflict), which reaches the operator
		// as an A7 refusal on a healthy channel. So this run's first writable
		// position is floored past the newest one any track settled, and its media
		// below that is dropped and counted on the sink edge as below a handover,
		// #611's drop. The Interval's anchor moves; the first row still wins.
		//
		// It is not a *resumption from the volume* either, which is the other
		// question #119 asks and the reason this answer is not `resumed`. The log
		// this projection ran over survived, so the window under this namespace is
		// already described by rows the renderers read — the first
		// ConfigurationOpened wins and the earliest Interval states the handover
		// — and seeding a second copy of it off the packs would state twice what
		// is stated once. Rebuilding is for the profile where the log did not
		// survive, which is the standalone one below.
		//
		// The rows the log survived with are carried out with the answer, because
		// they are the only account of what the run before this one left unruled
		// and this is the one branch that has to settle it — see unsettled
		// (#123, #124).
		//
		// And its Interval is a new one, numbered past every Interval the log
		// already holds for this Configuration (#1076): an IntervalID is
		// monotonic within a Configuration (CONTEXT.md, "Interval"), and the run
		// before this one used them. Whether a client sees a boundary there is the
		// renderers' question, answered by whether the anchor moved the map
		// (timing.SameMap), not by the number.
		return opening{configID: prior.ConfigID, occupied: s.settledThrough(prior.ConfigID),
			continuing: events, interval: lastInterval(events, prior.ConfigID) + 1}, nil
	}
	minted, floorErr := s.aboveSpilled(prior.ConfigID + 1)
	if floorErr != nil {
		return opening{occupied: unoccupied}, floorErr
	}
	return opening{configID: minted, occupied: priorHandover(events, prior, observed.grid.Config()),
		retiring: prior, retiringLog: events}, nil
}

// opening is what the projection decided about the Configuration that is about
// to open: which ConfigID it is, what is in front of it, and whether this run is
// resuming a namespace the volume already holds media under.
//
// The third answer is the one #119 added, and it is a different question from
// "is this ConfigID the one that was in force". A restart over a surviving log
// reuses a ConfigID whose window is already described by rows; a restart in the
// standalone profile reuses one whose window is described by nothing at all,
// and that is the case the rebuild is for.
type opening struct {
	configID api.ConfigID

	// interval is the Interval this run opens the Configuration with, and it is
	// set on the same one branch as continuing. Zero everywhere else, which
	// opens the Configuration's first.
	interval api.IntervalID

	// occupied is the handover the Configuration about to open has to clear: the
	// position the Configuration in force took its own numbering over at, or
	// the newest position it settled when the one about to open *is* that
	// Configuration resumed (settledThrough).
	occupied int64

	// resumed reports that this Configuration was matched against the volume's
	// own record (#116) rather than against a log — so whatever is under its
	// namespace on the volume is its own content, and nothing in this process
	// knows what that is until it asks (#119).
	resumed bool

	// continuing is the log this Configuration was already in force on, and it
	// is set on exactly one branch: the same ConfigID resumed over a surviving
	// log. Everywhere else it is nil, because a minted Configuration has no
	// predecessor of its own to settle for and a volume resume reads its window
	// off the packs instead (resumedWindow).
	continuing []api.TimelineEvent

	// retiring is the Configuration a mint takes over from, set on exactly the
	// branch where the log holds a Configuration in force and this one is not it
	// (retiredTail, #721); its ConfigID is zero everywhere else, which no
	// Configuration has. retiringLog is the log that projection read, which
	// says where the predecessor was being filled.
	retiring    api.TimingLock
	retiringLog []api.TimelineEvent
}

// spilledConfigIDs is the half of a store that can say which ConfigIDs a
// previous run of a channel already spent. internal/store's RAM tier implements
// it over the local disk tier beneath it, and answers zero when there is none.
//
// It is declared here rather than added to api.SegmentStore because it is not a
// question about a segment: it asks how a store is *composed*, and the answer is
// a property of the volume rather than of the frozen delivery surface
// (pkg/api/store.go). A store that cannot answer simply does not implement it,
// which is a stronger statement than a method returning a number it invented —
// and it keeps every test in this package that drives the sink over a bare
// store.Memory saying exactly what it said before.
type spilledConfigIDs interface {
	// HighestConfigID is the largest ConfigID this channel already has a
	// namespace for on the durable tier, or zero for a channel that has none.
	HighestConfigID(channel api.ChannelID) (api.ConfigID, error)

	// ConfigurationRecord is the Configuration the previous run of this channel
	// last opened, and whether the tier has one at all. It is what the directory
	// names cannot say: a namespace number is not a declaration, and
	// "unchanged" is a comparison over a grid, a track set and every track's
	// parameter sets.
	//
	// The bool and the error answer two different questions. The bool is "may
	// this run resume", and it is false for every failure: a missing record, one
	// that does not decode, and a volume that will not answer are all "mint
	// above", which is what every restart did before the record existed. The
	// error is "is there something here somebody should look at", and it
	// separates a first start — no record, no error — from a file that is on the
	// volume and will go on failing at every start until it is deleted.
	ConfigurationRecord(channel api.ChannelID) (api.ConfigurationOpened, bool, error)

	// CommittedPositions is every grid position one of this Configuration's
	// tracks already has in a committed pack on the durable tier, ascending.
	//
	// It is what makes a resumed window advertisable rather than merely
	// fetchable (#119). #39 refused to rebuild the window from disk because a
	// *depth* cannot say "this much, but only for the positions the sweep
	// found"; a list of positions is that statement, and it is read off the
	// packs' own indexes rather than derived from anything.
	CommittedPositions(track api.TrackRef) ([]int64, error)

	// RecordConfiguration persists the Configuration this run has just opened,
	// replacing whatever the channel's previous one left. It describes the
	// highest namespace on the volume, which is the only one a restart may
	// resume into.
	RecordConfiguration(channel api.ChannelID, opened api.ConfigurationOpened) error
}

// aboveSpilled raises a freshly minted ConfigID above every one this channel's
// spill directory shows it has already used.
//
// **The guard is exactly as durable as the hazard, and that is the shape of the
// whole thing.** Without segdir there is no directory to read — and without
// segdir no bytes survive the restart either, so there is nothing to collide
// with. With a durable timeline behind it (HA-1) the projection is right on its
// own and this raises nothing, because the log already counted past the floor.
// The mechanism exists precisely where the problem does, and nowhere else.
//
// **It raises, and it does not resume.** Everything it is handed is already a
// mint, so nothing here decides whether a restart is the same Configuration
// continuing: that is resumedOrMintedAboveSpilled's question, asked of the
// volume's own record of the last Configuration opened, and this function is the
// floor that answer is measured against. Reading the exemption into this
// function is what left the standalone profile with no reachable resumption at
// all, which cost a window of media per restart until #116.
//
// A store that cannot answer leaves the minted number alone. A store that
// answers with an error fails the open, which is deliberately not the posture
// internal/store's startup sweep takes toward a bad volume ("a disk problem costs
// depth, never liveness"): a sweep that cannot read a corner of segdir loses
// depth, while a floor that cannot be read loses the *invariant* — this run would
// mint into a namespace it cannot see the contents of, which is the collision
// this function exists to close. The projection's own failure is handled the same
// way one line up, for the same reason: both are inputs to one number that has to
// be right.
func (s *Sink) aboveSpilled(minted api.ConfigID) (api.ConfigID, error) {
	durable, ok := s.options.Store.(spilledConfigIDs)
	if !ok {
		return minted, nil
	}

	highest, err := durable.HighestConfigID(s.options.Channel)
	if err != nil {
		return 0, fmt.Errorf("channel: reading the ConfigIDs %s has already spilled under: %w",
			s.options.Channel, err)
	}
	if highest >= minted {
		// Strictly above, never equal: the packs under `highest` were written by
		// a run whose declaration this one cannot see, so the only safe reading
		// of that namespace is "occupied".
		return highest + 1, nil
	}
	return minted, nil
}

// resumedOrMintedAboveSpilled answers for a channel the log has never heard of,
// which in the standalone profile is every restart of a channel that has run for
// a week.
//
// The two durable records on the volume answer two different halves of the
// question and neither is sufficient alone. The **directory names** say which
// numbers this channel has already spent; they say nothing about what wrote
// them. The **resumption record** — the latest ConfigurationOpened, kept beside
// the namespaces by internal/store — is the declaration itself, which is the
// thing `matches` compares, and it describes exactly one namespace: the highest.
//
// The arithmetic is one call, and it is worth reading slowly. aboveSpilled(n)
// answers max(highest, n-1)+1, so passing the record's own ConfigID plus one
// yields max(highest, record.ConfigID)+1 — the mint, raised above *both*
// records. Taking the record's number into the floor rather than only the
// directory names is strictly safer than the volume alone: a run that opened a
// Configuration and spilled nothing under it left no directory, and a later mint
// off the names alone would hand a client-visible number out twice.
//
// The resumption is then the one case where that mint was not raised past the
// record at all — which is the same statement as "the record names the highest
// namespace on the volume" — and where the declaration it describes is the one
// the stream just revealed. Everything else mints, which is what every restart
// with segdir did before the record existed: a missing record, a corrupt one, a
// record describing a namespace the volume has since moved past, and an edited
// declaration all arrive at the same answer by the same road.
func (s *Sink) resumedOrMintedAboveSpilled(observed observation) (api.ConfigID, bool, error) {
	record, found := s.resumptionRecord()

	minted, err := s.aboveSpilled(record.ConfigID + 1)
	if err != nil {
		return 0, false, err
	}

	// ConfigID 0 reads as "unset" in a storage key and internal/output refuses to
	// open one, so a record carrying it is a record this run must not resume —
	// stated rather than assumed, because it is the one value where the
	// arithmetic above would otherwise agree with itself over nothing.
	if found && record.ConfigID != 0 && minted == record.ConfigID+1 &&
		s.matchesRecord(record, observed) {
		return record.ConfigID, true, nil
	}
	return minted, false, nil
}

// resumedWindow is the window this run inherited: the positions the volume
// already holds under the namespace a restart has just resumed, in the shape
// the writer states them — a watermark per track and a closed missing span per
// hole — together with the position the Configuration's numbering therefore
// reaches back to.
//
// **It fires on a resume and nowhere else.** A mint's namespace is empty by
// construction, and a resumption decided against a surviving log already has
// its window described by rows (see nextConfigID). This is the standalone
// profile's case and only that: the log died with the process, the packs did
// not, and #116 put them under the live ConfigID where a client holding a URL
// can fetch them and no document mentions them.
//
// **Strictly below the position this run begins at.** A position the volume
// holds at or above the live edge is not inherited — it is one this run is
// about to produce itself, and advertising it as already-produced would put a
// watermark over bytes nothing has written this run. It is not reachable from a
// node whose clock is monotonic across the restart (grid positions are wall
// clock), and the filter is what keeps a clock that went backwards costing one
// restart's depth rather than a manifest that over-promises.
//
// **A track that committed less than its neighbours gets a gap, not a shorter
// window.** The adopted low is the lowest position any track holds, so a leg
// whose own packs start higher — or which has nothing on the volume at all —
// carries a SegmentsMissing span from there up to where its own media begins.
// That is the per-track shape both renderers already project, and it is the same
// rule the packager's "wrote on every track" claim states from the other end: a
// position one rendition has and another does not is a gap on the one that does
// not, never a position nobody may list.
//
// A store that cannot answer, or a volume that will not read, costs the
// rebuild and nothing else — the window this run advertises then begins where
// this run does, which is what every restart did before #119. That is
// resumptionRecord's posture and internal/store's: a disk problem costs depth,
// never liveness.
//
// **An image track inherits its watermark and one hole** (#481). It holds one
// position in 3k, a sheet's last tile, so a hole per run between them would
// mark every other position missing. The newest sheet below live is its
// watermark, and the stage never rewrites it, since it writes sheets from above
// it (thumbnailStart). The hole is everything below the newest sheet key the
// volume lacks over inherited media (heldSheetsFrom), which the renderers start
// the track's run above.
func (s *Sink) resumedWindow(next opening, grid api.GridConfig, live int64,
	specs []packager.TrackSpec, image api.TrackID) (output.Resumption, int64) {

	durable, ok := s.options.Store.(spilledConfigIDs)
	if !next.resumed || !ok {
		return output.Resumption{}, live
	}

	held := make(map[api.TrackID][]int64, len(specs))
	adoptedFrom := live
	for _, spec := range specs {
		positions, err := durable.CommittedPositions(api.TrackRef{
			Channel: s.options.Channel, ConfigID: next.configID, Track: spec.ID,
		})
		if err != nil {
			if log := s.channelLog(); log != nil {
				log.Warn("the positions this Configuration already holds on the volume could not be "+
					"read, so its window is advertised from where this process starts rather than "+
					"from where its media does; the previous run's segments stay on disk and stay "+
					"fetchable by anyone holding a URL",
					"configID", uint64(next.configID), "track", string(spec.ID), "error", err)
			}
			return output.Resumption{}, live
		}
		inherited := positions
		for len(inherited) > 0 && inherited[len(inherited)-1] >= live {
			inherited = inherited[:len(inherited)-1]
		}
		if len(inherited) == 0 {
			continue
		}
		held[spec.ID] = inherited
		if inherited[0] < adoptedFrom {
			adoptedFrom = inherited[0]
		}
	}
	if len(held) == 0 {
		return output.Resumption{}, live
	}
	resumed := inheritedWindow(specNames(specs), held, adoptedFrom, live)
	if image != "" {
		// A volume that will not read the image track's positions costs its
		// listed sheets until the next one is written, and nothing more.
		sheets, _ := durable.CommittedPositions(api.TrackRef{
			Channel: s.options.Channel, ConfigID: next.configID, Track: image,
		})
		newest := int64(-1)
		for i := len(sheets) - 1; i >= 0; i-- {
			if sheets[i] < live {
				newest = sheets[i]
				resumed.PackagedThrough[image] = newest
				break
			}
		}
		parent, _ := iframe.ParentOf(image)
		if floor := heldSheetsFrom(grid, sheets, held[parent], newest, adoptedFrom, live); floor > adoptedFrom {
			resumed.Holes = append(resumed.Holes, output.Hole{Track: image, From: adoptedFrom, To: floor})
		}
	}
	return resumed, adoptedFrom
}

// heldSheetsFrom is the lowest position from which a renderer may list a
// resumed image track: above the newest sheet key in [from, live) the volume
// does not hold and nobody will write. A key with the tile track's inherited
// media under it was the previous run's to write, and a sheet written blank
// there now would show a picture that is wrong rather than absent; so would
// one below the newest held sheet, which the stage never goes back to. A key
// with no media under it above that sheet, the restart's downtime, is a gap
// the stage writes blank (thumbnailStart, V5), so it does not move the floor
// (#481, review-995 B2 and B3). The span below the floor is the resume's one
// hole on the image track, which the renderers spend as a floor, since a sheet
// run is never broken (timing.HeldFrom).
func heldSheetsFrom(grid api.GridConfig, sheets, media []int64, newest, from, live int64) int64 {
	floor := from
	if first, last, ok := timing.SheetsIn(grid, timing.SegmentRun{First: from, Last: live - 1}); ok {
		for sheet := first; sheet <= last; sheet++ {
			key := timing.SheetPosition(grid, sheet)
			if _, under := slices.BinarySearch(media, key); !slices.Contains(sheets, key) && (under || key < newest) {
				floor = key + 1
			}
		}
	}
	return floor
}

// thumbnailStart is the first position a Configuration's thumbnail stage
// writes sheets from: the window the Configuration adopted, raised above both
// the image track's hole and its newest inherited sheet; live itself on a
// Configuration that inherited nothing, whose adopted window starts there.
// Every sheet between there and live is one heldSheetsFrom left listed with
// no media under it, which the stage writes blank (review-995 B3).
func thumbnailStart(resumed output.Resumption, image api.TrackID, from int64) int64 {
	if newest, inherited := resumed.PackagedThrough[image]; inherited {
		from = max(from, newest+1)
	}
	for _, hole := range resumed.Holes {
		if hole.Track == image {
			from = max(from, hole.To)
		}
	}
	return from
}

// inheritedWindow turns "these are the positions each track has on the volume"
// into what the writer states: a watermark per track that has any, and a hole
// per run of positions the window does not cover.
//
// It is separate from the reading above because it is the whole of the
// arithmetic and none of the I/O, and because the cases it has to get right are
// cases a volume produces rarely and a table produces at will: a hole in the
// middle of what one track committed, a rendition whose own packs start higher
// than the window does, a rendition with nothing on the volume at all, and the
// outage at the top that is always there.
//
// Every hole is half-open [From, To) and every one of them is closed by
// construction — the extent is known the instant it is computed, because it came
// off a volume nothing is still writing to.
func inheritedWindow(tracks []api.TrackID, held map[api.TrackID][]int64, from, live int64) output.Resumption {
	resumed := output.Resumption{PackagedThrough: make(map[api.TrackID]int64, len(held))}
	for _, track := range tracks {
		positions := held[track]
		if len(positions) == 0 {
			// Nothing of this track's own on the volume, under a window that is
			// listed for every rendition at once: the whole of it is a gap here.
			// That is the per-track reading of the packager's "wrote on every
			// track" rule — a position one rendition has and another does not is
			// a gap on the one that does not, never a position nobody may list.
			resumed.Holes = append(resumed.Holes, output.Hole{Track: track, From: from, To: live})
			continue
		}
		resumed.PackagedThrough[track] = positions[len(positions)-1]
		at := from
		for _, position := range positions {
			if position > at {
				resumed.Holes = append(resumed.Holes, output.Hole{Track: track, From: at, To: position})
			}
			at = position + 1
		}
		// The outage the restart itself is: from the last position the volume
		// holds up to the first this run will produce. It is a hole like any
		// other, and it is the one that is always there — except where the
		// previous run's last position is this run's first minus one, which a
		// graceful stop that sealed its open packs (#57) makes the ordinary
		// outcome of a rolling deploy.
		if at < live {
			resumed.Holes = append(resumed.Holes, output.Hole{Track: track, From: at, To: live})
		}
	}
	return resumed
}

// unsettled is what the run before this one left for this one to settle: the
// spans a process that resumes the same ConfigID over a surviving log has to
// state before it writes a byte (#123, #124).
//
// **It is the same statement inheritedWindow ends on**, made from the other
// evidence. A volume resume reads its predecessor's reach off the packs; a
// resume over a surviving log reads it off the log's own watermark, which is
// the position that run last *completed* in the store. Either way the fact is
// "the outage the restart itself is", [what the predecessor reached + 1, where
// this run takes over), and either way it is recorded as a closed span — two
// identical rows, the shape adoptedHoles writes and timing.MissingSegments
// reads at its exact extent.
//
// **Two defects, one span, because they are two halves of one cell range.**
//
//   - A Configuration torn down having entered a cell its last completion never
//     reached records ONE api.SegmentsMissing row (internal/packager's
//     closeMissingSpan), and one row is a span still open: every renderer
//     extends it to min(liveEdge+1, frontier) for a Configuration that is
//     Current. Nothing in the resuming process amended it — resumedWindow
//     returns early on a log that survived — so every position this run went on
//     to produce rendered EXT-X-GAP while the store held the media, for as long
//     as the Configuration stayed in force (#123). The span this function
//     records shares that row's From, so the log ends up carrying it three
//     times: the predecessor's opening row and this closed span's pair. Closed
//     is "more than one row" rather than "exactly two"
//     (timing.MissingSegments), and the extent every renderer then projects is
//     the widest row's — this one's, which stops at this run's handover.
//   - The cell the predecessor *ended* in is excluded from its own span on
//     purpose: endingAt gives it to whatever takes over, because a
//     reconfiguration's successor opens its Interval in that very cell. A
//     same-ConfigID resumer is not a successor — it opens after a supervise
//     backoff or a StopAtOnce/Start, its own media begins where it begins — so
//     that cell, and every cell up to this run's handover, was owned by nobody:
//     not written, not ruled missing, listed bare inside a Current
//     Configuration, which is the 404 hls.js escalates to a fatal error (#124).
//     The span this function records covers them, whether or not a row was left
//     open above them.
//
// **The watermark is the floor, and that is the conservative direction.** It is
// the newest position the predecessor completed in the store, so From is strictly
// above every position that has bytes, and the one failure mode that matters —
// EXT-X-GAP over media the origin serves 200 for (#21) — is out of reach by
// construction. What it costs is the reverse: a position whose bytes were
// appended but never completed (a hard teardown mid-segment) is inside the span
// and marked missing, which is the same verdict the predecessor's own deadline
// backstop would have reached about a segment it never closed. A timeline that
// cannot answer for its watermarks costs only the cells nobody ruled — a span
// left open is still closed, because the rows themselves say where it began —
// and that is exactly today's behaviour.
//
// An open span whose From sits above the watermark — which nothing in
// internal/packager produces, because a span opens at expected and expected is
// the last completed position plus one — is closed at its own From as well, so
// the amendment does not depend on that arithmetic staying true.
func (s *Sink) unsettled(next opening, live int64, specs []packager.TrackSpec) []output.Hole {
	if len(next.continuing) == 0 || s.predecessorRuns() {
		return nil
	}

	watermarks := s.packagedThrough(next.configID, specNames(specs))

	var holes []output.Hole
	for _, spec := range specs {
		rows, unkept := map[int64]int{}, map[int64]bool{}
		for _, event := range next.continuing {
			missing, isMissing := event.(api.SegmentsMissing)
			if isMissing && missing.ConfigID == next.configID && missing.Track == spec.ID {
				rows[missing.From]++
				unkept[missing.From] = unkept[missing.From] || missing.Unkept
			}
		}

		from := make([]int64, 0, len(rows)+1)
		if reached, known := watermarks[spec.ID]; known && reached+1 < live {
			from = append(from, reached+1)
		}
		for at, recorded := range rows {
			// One row is a span still open. Anything else the predecessor
			// already closed at an extent of its own, and a closed span is read
			// at exactly that extent. An unkept span is written closed, so a
			// lone row of one is a refused second append and closed too, at
			// its own extent, as timing.MissingSegments reads it (#2664).
			if recorded == 1 && !unkept[at] && at < live && !slices.Contains(from, at) {
				from = append(from, at)
			}
		}
		// Ascending, because the log's order has to be a function of the rows
		// rather than of a map walk: a follower replays what it is given (HA-4).
		slices.Sort(from)
		for _, at := range from {
			holes = append(holes, output.Hole{Track: spec.ID, From: at, To: live})
		}
	}
	return holes
}

// trackHandovers is, per track, the first position this run owes a ruling on
// (packager.Options.Handover, #859): the handover, or the position above the
// newest one this namespace already holds for the track, whichever is higher.
//
// A mint's namespace is empty, so that is the handover. A resume's is not, and
// a process that resumes inside the cell its predecessor's teardown completed
// short hands over at a position the store holds: a track whose first unit
// lands a cell later, ruled missing from the handover, would put EXT-X-GAP over
// media the origin serves (#21). The newest position held is read where
// unsettled and resumedWindow read it: the log's watermarks over a surviving
// log, the volume's packs on a standalone resume. A position a killed
// predecessor was building (killedBuilding) is held as well: it was listed, and
// its bytes are lost.
func (s *Sink) trackHandovers(next opening, live int64, specs []packager.TrackSpec,
	building map[api.TrackID]int64) map[api.TrackID]int64 {
	from := make(map[api.TrackID]int64, len(specs))
	for _, spec := range specs {
		from[spec.ID] = live
	}
	raise := func(track api.TrackID, held int64) {
		if at, declared := from[track]; declared && held+1 > at {
			from[track] = held + 1
		}
	}
	if len(next.continuing) > 0 {
		for track, through := range s.packagedThrough(next.configID, specNames(specs)) {
			raise(track, through)
		}
	}
	for track, at := range building {
		raise(track, at)
	}
	if durable, ok := s.options.Store.(spilledConfigIDs); ok && next.resumed {
		for _, spec := range specs {
			positions, err := durable.CommittedPositions(api.TrackRef{
				Channel: s.options.Channel, ConfigID: next.configID, Track: spec.ID,
			})
			if err == nil && len(positions) > 0 {
				raise(spec.ID, slices.Max(positions))
			}
		}
	}
	return from
}

// killedBuilding is, per track, the position a killed predecessor of the same
// ConfigID was building: the one above the newest in a committed pack. It is
// empty unless the log survived a process that never closed its newest Interval
// (writer.Close), so a SIGKILL, and this process holds no checkpoint for it.
//
// The watermark advances on a segment's first chunk (output's segmentWriter),
// while the pack takes the segment only on completion, so that position was
// listed and may have been served, and the volume has no byte of it. A crash
// loses it (OUT-8): it is marked missing and never packaged again, since only a
// position never served is packaged (#2271, #2293). A kill before its first
// chunk loses a position nobody was served, which OUT-8 allows.
//
// A volume resume has no log to read it off, and the sign is on the volume
// instead: a footerless pack the startup sweep recovered (killedOnVolume).
func (s *Sink) killedBuilding(next opening, tracks []api.TrackID) map[api.TrackID]int64 {
	if s.predecessorRuns() {
		return nil
	}
	if next.resumed {
		return s.killedOnVolume(next.configID, tracks)
	}
	if len(next.continuing) == 0 {
		return nil
	}
	newest := lastInterval(next.continuing, next.configID)
	for _, event := range next.continuing {
		if row, ok := event.(api.IntervalClosed); ok && row.ConfigID == next.configID && row.IntervalID == newest {
			return nil
		}
	}
	if published, ok := s.options.Timeline.(packagedWatermarks); !ok ||
		len(published.PackagedThrough(s.options.Channel, next.configID)) > 0 {
		return nil
	}
	building := s.packagedThrough(next.configID, tracks)
	for track := range building {
		building[track]++
	}
	return building
}

// unfinishedPacks is the durable tier's per-track account of the footerless
// packs its startup sweep recovered (store.Spill.Unfinished, #2296).
type unfinishedPacks interface {
	Unfinished(track api.TrackRef) bool
}

// killedOnVolume is killedBuilding on a resume with no surviving log: per
// track whose pack the sweep found footerless, the position above the newest
// that pack holds once recovered. A pack takes a segment only on completion,
// so that position was being built, was listed, and has no byte on the volume.
//
// The volume is blind until the run's first segment completes, since only then
// is a pack open: a kill before that leaves no footerless pack, so the run's
// first position is not held, and it may have been listed and partly served.
// That is narrower than killedBuilding's limit over a log (before a position's
// first chunk, when nobody was served), and base packaged it again too.
//
// The sign is also broader than a kill: a SIGTERM whose channels stopped in
// time but whose seal hit its deadline (serve's sealOpenPacks) leaves
// footerless packs as well, and the position above the newest is then held
// though the stopped run never listed it. The log tells the two apart by
// IntervalClosed; the volume cannot. It costs one never-served position per
// track, only with no log and a restart within that position's cell.
func (s *Sink) killedOnVolume(configID api.ConfigID, tracks []api.TrackID) map[api.TrackID]int64 {
	durable, positioned := s.options.Store.(spilledConfigIDs)
	signs, signed := s.options.Store.(unfinishedPacks)
	if !positioned || !signed {
		return nil
	}
	building := make(map[api.TrackID]int64)
	for _, track := range tracks {
		ref := api.TrackRef{Channel: s.options.Channel, ConfigID: configID, Track: track}
		if !signs.Unfinished(ref) {
			continue
		}
		if positions, err := durable.CommittedPositions(ref); err == nil && len(positions) > 0 {
			building[track] = slices.Max(positions) + 1
		}
	}
	return building
}

// retiredTail is what the Configuration a mint takes over from left unruled
// below the mint's handover: per track, the positions from the one after its
// last completion up to the bound both renderers put on it, recorded as a closed
// api.SegmentsMissing span on *its* namespace (#721).
//
// **Nobody else can state it.** The predecessor's own close records missing up
// to internal/packager's endingAt, the cell its close fell in, and leaves that
// cell to whatever takes over, on ADR-0002's premise that a successor opens in
// it. Often it does not: on a coarser grid #611 pushes the successor past the
// predecessor's last complete position, so a 2 s → 4 s reload takes over at the
// next 4 s boundary, and any successor that anchors after a gap (an encoder
// slow to return, a restart onto an edited declaration) takes over cells later.
// The renderers bound a retired span by the successor's handover
// (timing.FillBounds) and list every position below it, so every cell between
// the close and the handover was listed, not written and not missing: a 404 for
// as long as the Period stayed in the window. The end of that run is the
// successor's handover, and the successor is the one who knows it.
//
// **From is the watermark plus one, not endingAt.** The watermark is the newest
// position the predecessor completed in the store, its drained partial last cell
// included, so From is strictly above every position that has bytes (#21's
// direction, unsettled's argument). Where the predecessor's close already
// recorded [watermark+1, endingAt) as one row, a span still open, this pair shares
// its From and closes it at the handover; where it recorded nothing, this is the
// whole tail. The closing cell is therefore in the span exactly when the
// successor did not open in it: BoundOn rounds a takeover inside that cell down
// to the cell itself, and the span is empty.
//
// A timeline that cannot answer for watermarks records nothing, and so does a
// track it has none for, which is unsettled's posture: the cells stay as they
// were rather than a run being guessed missing over bytes it may hold. The
// second case is not reachable from this tree's writer, which seeds every track
// it opens at the position before its anchor (output.Writer's seedPackaged)
// before the Configuration is announced.
//
// **A fill still running keeps its cells.** A predecessor torn down while it
// was being filled — a reconfiguration inside an outage, which carries the fill
// on rather than closing it — has a filler span with no closing row, and the
// origin regenerates slate for every position that span covers (internal/
// output's filledPosition). Those cells are the fill's content, not a hole, so
// no span is recorded over them: recording one would mark EXT-X-GAP where the
// origin serves slate, and filledPosition would then refuse them too. A span
// the predecessor closed covers only its own extent. output.FilledRuns is the
// reading, shared with filledPosition so the two cannot disagree.
//
// What it cannot see is a predecessor still writing when the successor opens:
// a reapply whose stop overran its drain deadline returns while the old Drain
// runs on (#771), and a cell that Drain completes after this was recorded is
// marked missing over bytes the store holds, until it leaves the window. The
// watermark itself does not lag the store: a completion publishes it right
// after the store accepts the bytes, and in standalone the only refusal is a
// closed timeline.
//
// Derived tracks are skipped: an I-frame track records no rows of its own, and
// its playlist reads its parent's (#663). Tracks are walked in the
// predecessor's Inits order, which its row sorted by name, so the rows are a
// function of the log (HA-4).
func (s *Sink) retiredTail(next opening, grid api.GridConfig, handover int64) []output.Hole {
	if next.retiring.ConfigID == 0 {
		return nil
	}
	prior := next.retiring
	bound := timing.BoundOn(prior.Grid, grid, handover)
	tracks := make([]api.TrackID, 0, len(prior.Inits))
	for _, init := range prior.Inits {
		tracks = append(tracks, init.Track)
	}
	watermarks := s.packagedThrough(prior.ConfigID, tracks)

	var holes []output.Hole
	for _, init := range prior.Inits {
		// Neither derived kind is a hole of its own: an I-frame track's filled
		// positions are its parent's, and a thumbnail track's sheets are stored,
		// never regenerated (ADR-0010).
		switch _, kind := iframe.ParentOf(init.Track); kind {
		case iframe.KindIFrame, iframe.KindThumbnail:
			continue
		case iframe.KindNone:
		}
		reached, known := watermarks[init.Track]
		if !known {
			continue
		}
		from := reached + 1
		for _, run := range output.FilledRuns(next.retiringLog, prior.ConfigID, init.Track) {
			// The run's cells are those whose start falls in [From, To): from
			// the first cell starting at or after From to the first starting at
			// or after To, or to the bound for a run still open.
			first, last := firstCellAtOrAfter(prior.Grid, run.From), bound
			if !run.To.IsZero() {
				last = min(bound, firstCellAtOrAfter(prior.Grid, run.To))
			}
			if first > from {
				holes = appendHole(holes, prior.ConfigID, init.Track, from, min(first, bound))
			}
			from = max(from, last)
		}
		holes = appendHole(holes, prior.ConfigID, init.Track, from, bound)
	}
	return holes
}

// appendHole appends [from, to) when it holds anything.
func appendHole(holes []output.Hole, configID api.ConfigID, track api.TrackID, from, to int64) []output.Hole {
	if from >= to {
		return holes
	}
	return append(holes, output.Hole{ConfigID: configID, Track: track, From: from, To: to})
}

// firstCellAtOrAfter is the first position of grid that starts at or after an
// instant.
func firstCellAtOrAfter(grid api.GridConfig, at time.Time) int64 {
	cell := timing.SegmentAt(grid, at)
	if timing.InstantOfSegment(grid, cell).Before(at) {
		return cell + 1
	}
	return cell
}

// packagedWatermarks is the half of a timeline that can say how far each track
// of a Configuration already got: the checkpoint internal/output publishes on
// every completion, read back.
//
// It is an optional interface here for spilledConfigIDs' reason — api.Timeline
// is frozen and states only the write half, and a log that cannot answer should
// cost one span rather than the channel. internal/timeline's InProcess
// implements it, and internal/output already depends on the same method by name
// (output.ChannelTimeline) to render a window at all.
type packagedWatermarks interface {
	// PackagedThrough is one Configuration's per-track watermarks: the newest
	// grid position each track has completed in the store. A track with no
	// entry is one nobody is claiming anything about.
	PackagedThrough(channel api.ChannelID, configID api.ConfigID) map[api.TrackID]int64
}

// resumptionRecord reads the volume's record of the last Configuration this
// channel opened, and answers "there is none" for every way it could fail.
//
// A store that cannot answer, a volume with no record, a record this binary
// cannot decode and a disk that will not be read are one answer here, because
// they cost the same thing: one resumption. That is the opposite of
// aboveSpilled's posture toward the same volume, deliberately — a floor that
// cannot be read loses the invariant, while a record that cannot be read only
// loses depth, and internal/store's startup sweep settles that trade the same
// way ("a disk problem costs depth, never liveness").
//
// **Every failure that has a reason is said out loud, and a first start has
// none.** A volume with no record is silent, because that is what a node that
// has never spilled for this channel looks like and a warning there would fire
// on every fresh deployment. A record that is on the volume and does not decode,
// or a disk that refused the read, is warned about at every start — which is the
// point, because the symptom is a new namespace every restart and it recurs
// until somebody deletes the file. The store names the path in the error so the
// line says which one.
func (s *Sink) resumptionRecord() (api.ConfigurationOpened, bool) {
	durable, ok := s.options.Store.(spilledConfigIDs)
	if !ok {
		return api.ConfigurationOpened{}, false
	}

	record, found, err := durable.ConfigurationRecord(s.options.Channel)
	if err != nil {
		if log := s.channelLog(); log != nil {
			log.Warn("the resumption record beside segdir could not be used, so this Configuration "+
				"is minted above the namespaces on the volume rather than resumed; the previous "+
				"run's media stays on disk and nothing published will reference it, and this will "+
				"repeat at every start until the file named below is removed or rewritten",
				"error", err)
		}
		return api.ConfigurationOpened{}, false
	}
	return record, found
}

// matchesRecord asks the record the question the log would have been asked.
//
// api.TimingLockAt over that single row is the whole of the translation: it is
// the same projection nextConfigID runs over a real log, so the comparison below
// is `matches` itself rather than a second rule written for disk. A record the
// projection refuses — one stamped after this node's clock, which is a restart
// on a machine whose clock went backwards — is no answer, and no answer means
// mint.
func (s *Sink) matchesRecord(record api.ConfigurationOpened, observed observation) bool {
	prior, err := api.TimingLockAt([]api.TimelineEvent{record}, s.options.Clock.Now())
	if err != nil {
		return false
	}
	return s.matches(prior, observed)
}

// recordConfiguration puts the Configuration that has just opened on the volume,
// so the next process can tell this declaration continuing from one it has no
// history of.
//
// **A failure here is logged and never fails the open**, which is the opposite
// posture from aboveSpilled's read of the same volume and is the same argument
// read in the other direction. A floor that cannot be established loses the
// invariant — this run would mint into a namespace it cannot see the contents of
// — while a record that cannot be written costs the *next* restart one
// resumption. Refusing to open a channel over it would turn a disk condition
// into lost liveness, which is the one trade internal/store's own startup sweep
// refuses outright.
//
// The event comes from the writer rather than being rebuilt here on purpose: the
// bytes on the volume are then api.MarshalEvent of exactly the row the log
// holds, sorted track set and sorted init refs included, so the record and the
// log cannot drift into two different ideas of what this Configuration is.
func (s *Sink) recordConfiguration(opened api.ConfigurationOpened) {
	durable, ok := s.options.Store.(spilledConfigIDs)
	if !ok {
		return
	}

	if err := durable.RecordConfiguration(s.options.Channel, opened); err != nil {
		if log := s.channelLog(); log != nil {
			log.Warn("the resumption record beside segdir could not be written; this channel opened "+
				"normally, and the next restart will mint a new namespace instead of resuming this "+
				"one",
				"configID", uint64(opened.ConfigID), "error", err)
		}
	}
}

// handoverFloor is the position the Configuration about to open has to take its
// numbering over strictly after: the handover of the newest Configuration that
// both took one over and wrote a unit there on every track it describes, or —
// before this sink has written anything at all — the one the log projects for
// the Configuration in force, which is the same question asked of a run that
// ended before this process started.
//
// "wrote on every track" is the whole of the second half, and it is what keeps
// the push from reserving a position nobody will fill. A Configuration is
// rendered as one Period over one track set, so the position it holds is held
// for every rendition at once — and a Configuration that never wrote it, or
// wrote it on one leg of a ladder and not the others, holds a position that
// 404s on the rest. Both shapes were measured on the live ladder rather than
// reasoned about:
//
//   - Nothing at all: three epochs inside the cell that opened at 17:10:00 left
//     a closed Configuration owning exactly one position with no bytes in it,
//     and internal/hls/media.go lists a closed Configuration's run from its
//     handover with no watermark to stop it, so that position was advertised and
//     404ed. Each such Configuration also pushed the live edge one further
//     segment into the future.
//   - One leg only: the coalescing wait (see pendingReconfigure) committed on
//     v720's new epoch while v1080's and v540's units were still held, so the
//     Configuration it minted covered a position it never wrote v1080 into —
//     "reconfiguration cycle 2 availability incomplete: positions=2 rows=2
//     plain404=1" (17:19:26Z).
//
// internal/dash/period.go's truncation is exactly right about both: a
// Configuration that owns no position anybody can fetch is dropped from the
// document. So a Configuration that did not describe every track at its handover
// passes its own floor on unchanged and the next one takes the position it could
// not hold.
//
// # And every position the generator won (#231)
//
// The third kind of claim, and the one the two above cannot express, because it
// is not made at a handover at all. "The slot the fill won stays won" (fill.go):
// a position the generator wrote is the fill's, push drops the media the feed
// brings back for it, and the live run begins at the first position the fill did
// not reach. Those bytes are in the *filling* Configuration's namespace — so a
// successor whose handover lands at or below them claims a position it will
// never write, because the very rule that made the position the fill's is what
// drops its own units there.
//
// It is the cold-start join that reaches it, on every transport: a channel on
// declared slate fills the cell the joining encoder's first unit arrives in, the
// reconfiguration's floor is that cell minus one (commitReconfigure), and the
// new Configuration therefore takes over at a position whose media is under the
// old one. Measured as 54–56 s of a playlist entry answering 404 — the whole
// time-shift window, since it left by rolling out rather than by arriving (#231,
// over CMAF-Ingest, eRTMP and UDP alike).
//
// Every track's reach and not the fill's newest, because a handover is one
// position for the whole channel: a floor that cleared the video leg's filled
// cell and not the audio leg's would move the boundary onto a position one
// rendition holds under the old namespace and the other under the new.
//
// All three are positions on the grid the Configuration opens on. projected is
// restated onto it by priorHandover. s.occupied and the fill's reach are this
// Sink's own, and a Sink's stage keeps one segmentDuration, timescale and origin
// for its life (a rate change regrids only the frame rate), so they count the
// same cells; a segmentDuration change is a restart, which is a new Sink (#559).
func (s *Sink) handoverFloor(projected int64) int64 {
	floor := projected
	if s.occupied != unoccupied {
		floor = s.occupied
	}
	for _, filled := range s.slate.generated {
		if floor == unoccupied || filled > floor {
			floor = filled
		}
	}
	return floor
}

// priorHandover is the grid position the Configuration in force took its
// numbering over at: the position its *earliest* Interval anchored to. The
// reading is timing.AnchoredAt, shared with both renderers, so a write rule
// derived from one reading and a document derived from another cannot happen.
//
// It answers unoccupied for a Configuration with no Interval on the log at all.
// internal/output's writer appends ConfigurationOpened and the opening Interval's
// row in one call, so that is not reachable from this tree — but a log a view
// service or an external adapter handed back is not this writer's, and "I cannot
// see where the predecessor began" has exactly one safe answer: leave the
// anchor where the stream put it. The renderers already treat such a
// Configuration as beginning at the instant it was opened, which is within one
// position of the same number.
//
// The answer is a position on grid, the grid the successor opens on, and not on
// the predecessor's. A segmentDuration change mints a Configuration on a grid
// whose positions count the same instants in different cells, so the position
// AnchoredAt reads off prior.Grid is restated through timing.OccupiedOn — the
// inverse of the BoundOn both renderers bound the predecessor with — before
// timing.PushPast compares it with the successor's own. Unrestated, a 2 s
// handover read as a 4 s position anchored the successor in 2083 (#559).
//
// # And, on a coarser grid, past its last complete position (#611)
//
// The first position is enough on the same grid or a finer one: a run that
// starts after its predecessor stopped arrives in a cell that begins at or after
// the end of every cell the predecessor completed. On a coarser grid it does
// not. The predecessor completed 2 s position 11:00:04–06, a restart less than
// 2 s later arrived at 11:00:07 in the 4 s cell 11:00:04–08, and the successor
// took over there: BoundOn then bounded the old Period below a position its MPD
// had listed, and the new Period began before the end of content a client may
// already have played. A new Sink has nothing of its own to raise the floor
// with, since its s.occupied starts unset, so the position comes off the log.
//
// It is the last cell that ended by the instant the predecessor's newest
// Interval closed. A stop closes the Interval when it ends, after the drain
// completed the cell it was writing; that cell is cut short, its nominal end is
// after the stop, and so it is not complete and is not counted. The store's
// watermark is not this: it names that drained partial cell too, and pushing
// past it on a 2 s → 6 s restart dropped five seconds of the successor's own
// media. A predecessor whose Interval never closed has no such row and keeps the
// first-position floor, which is #611 again. In standalone a reapply whose stop
// overruns its drain deadline returns while the old Drain still runs
// (internal/hub's stopChannel logs "did not finish draining"). #771 keeps the
// cut channel on the hub's leftover list, so Hub.Stop and Forget wait for it,
// and the successor waits for it too, for up to one more drain deadline
// (internal/hub's leftoverEndOrBound, #971). So the row can still land late
// only after a stop that runs past both deadlines: the successor then opens
// beside the old writer, and every standalone writer holds term 0, so the old
// row is not fenced and is appended after the successor has read the log. A
// probe on the 2 s → 4 s restart at 7 s (#955), before the wait, saw no row at
// the successor's open, its Period start at 11:00:04 where the predecessor had
// listed through 11:00:06, and the row appended once the old Drain ended. A panic inside the packager's
// close no longer skips the writer's close, which closeGeneration defers. A
// durable log (Milestone HA) adds a crash, and HA restates the floor from
// evidence that survives one, such as the predecessor's published
// packaged-through watermark (#724).
//
// Only on a coarser grid, which is the case the user decided on 2026-10-02.
// On a finer grid or the same one a quick restart loses only the old run's
// partial last cell, whose nominal end the restart came before, so no position
// the MPD listed leaves it; pushing past that cell would move the loss onto the
// successor's own media instead.
func priorHandover(events []api.TimelineEvent, prior api.TimingLock, grid api.GridConfig) int64 {
	position, found := timing.AnchoredAt(events, prior.ConfigID, prior.Grid)
	if !found {
		return unoccupied
	}
	if gridDuration(grid) > gridDuration(prior.Grid) {
		if closed, ended := lastClosed(events, prior.ConfigID); ended {
			position = max(position, timing.SegmentAt(prior.Grid, closed)-1)
		}
	}
	return timing.OccupiedOn(grid, prior.Grid, position)
}

// lastClosed is the newest instant an Interval of one Configuration closed at.
func lastClosed(events []api.TimelineEvent, configID api.ConfigID) (time.Time, bool) {
	var closed time.Time
	found := false
	for _, event := range events {
		if row, ok := event.(api.IntervalClosed); ok && row.ConfigID == configID {
			if !found || row.Closed.After(closed) {
				closed, found = row.Closed, true
			}
		}
	}
	return closed, found
}

// settledThrough is the newest position any track of one Configuration has
// completed in the store, read off the log's watermarks, or unoccupied where the
// timeline cannot answer. Every track's and not one's, for handoverFloor's
// reason: a handover is one position for the whole channel (#923).
//
// It reads this process's checkpoints and never the volume (packagedThrough):
// it floors the handover, and a handover floored past what a previous process
// left would drop the whole cell a returning feed brings back on every track,
// which an hls-pull channel does on every restart, since it rejoins its origin
// at a position its PDT says the previous run already packaged. A node without
// the database never dropped that, and the per-track raise trackHandovers reads
// off the volume is what keeps EXT-X-GAP off the media it holds (#21, #2269).
func (s *Sink) settledThrough(configID api.ConfigID) int64 {
	settled := unoccupied
	if published, ok := s.options.Timeline.(packagedWatermarks); ok {
		for _, through := range published.PackagedThrough(s.options.Channel, configID) {
			settled = max(settled, through)
		}
	}
	return settled
}

// catchUpFrom is where a resumed channel catches up from (#2520, D-2520-2): one
// position for the whole channel, the lowest track's newest position held plus
// one, so no track opens the generation above another's watermark and leaves it
// a span (unsettled). Asked at the stage build, ahead of the first unit
// nextConfigID decides on, so it checks only what the declaration states of a
// resumption: the grid's d, the reference video and the track set. None for a
// taker, whose predecessor runs at the build (it joins at its live edge,
// ADR-0017), for a channel the log and the volume know nothing of, and where a
// track holds nothing.
func (s *Sink) catchUpFrom() (int64, bool) {
	if s.options.Timeline == nil || s.predecessorRuns() {
		return 0, false
	}
	now := s.options.Clock.Now()
	events, err := s.options.Timeline.QueryChannel(s.options.Channel, time.Time{}, time.Time{})
	if err != nil {
		return 0, false
	}
	prior, err := api.TimingLockAt(events, now)
	if record, found := s.resumptionRecord(); errors.Is(err, api.ErrNoTimingLock) && found {
		prior, err = api.TimingLockAt([]api.TimelineEvent{record}, now)
	}
	tracks := trackNames(s.options.Tracks)
	if err != nil || prior.ReferenceVideo != s.options.ReferenceVideo ||
		time.Duration(prior.Grid.SegmentDuration)*time.Second !=
			s.options.SegmentDuration*time.Duration(prior.Grid.Timescale) ||
		!slices.Equal(slices.Sorted(slices.Values(prior.Tracks)), slices.Sorted(slices.Values(tracks))) {
		return 0, false
	}
	watermarks := s.packagedThrough(prior.ConfigID, tracks)
	from, ok := int64(0), false
	for _, track := range tracks {
		through, held := watermarks[track]
		if !held {
			return 0, false
		}
		if !ok || through+1 < from {
			from, ok = through+1, true
		}
	}
	return from, ok
}

// packagedThrough is one Configuration's per-track watermarks, read off the
// log's checkpoint, or, where this process has published none for it, off the
// volume: the newest position each of tracks holds in a committed pack.
//
// That second answer is for a log that outlived the process that published its
// checkpoints (HA-1, #2259). The rows survive a restart and the checkpoints do
// not (internal/timeline's charter), and three readers here ask how far each
// track got: the restart's outage (unsettled), each track's first ruling
// (trackHandovers) and a retired Configuration's tail (retiredTail). The
// handover floor (settledThrough) does not ask the volume, for the reason it
// gives. The packs
// are the account of it that survived, and a stricter one than the watermark: a
// partition the previous run still had open and the startup sweep dropped is
// not in it, so it is marked missing rather than listed over positions that
// 404. A Configuration this process opened always has a checkpoint, since its
// writer seeds one, so an in-process restart reads exactly what it did.
func (s *Sink) packagedThrough(configID api.ConfigID, tracks []api.TrackID) map[api.TrackID]int64 {
	published, ok := s.options.Timeline.(packagedWatermarks)
	if !ok {
		return nil
	}
	if through := published.PackagedThrough(s.options.Channel, configID); len(through) > 0 {
		return through
	}
	durable, ok := s.options.Store.(spilledConfigIDs)
	if !ok {
		return nil
	}
	through := make(map[api.TrackID]int64, len(tracks))
	for _, track := range tracks {
		positions, err := durable.CommittedPositions(api.TrackRef{
			Channel: s.options.Channel, ConfigID: configID, Track: track,
		})
		if err == nil && len(positions) > 0 {
			through[track] = positions[len(positions)-1]
		}
	}
	return through
}

// gridDuration is a grid's d as a duration.
func gridDuration(grid api.GridConfig) time.Duration {
	if grid.Timescale <= 0 {
		return 0
	}
	return time.Duration(grid.SegmentDuration) * time.Second / time.Duration(grid.Timescale)
}

// matches asks whether what the stream revealed is the Configuration the log
// already holds. A Configuration is its grid, its track set and its inits, so
// those are what is compared — and nothing else, because a restart that changed
// nothing must not mint a namespace.
//
// "its inits" is the clause this task loosened, and it is the more consequential
// of describesTheSameInit's two call sites. A restart that re-emitted its
// parameter sets with one byte different used to mint a namespace and strand the
// whole window the previous Configuration had spilled; it now resumes, because
// an init is its fields and not the bytes those fields were read out of. The
// direction is deliberate — more restarts resume — but it changes which configID
// a restart lands on, so the resume path (#116, #119) is asserted under both
// carriages rather than left to follow.
func (s *Sink) matches(prior api.TimingLock, observed observation) bool {
	if prior.Grid != observed.grid.Config() {
		return false
	}

	// The declared reference is part of the identity (#1664): it decides which
	// track's IDR opens an Interval, so a run under another one would place the
	// same media differently in the namespace it resumes. An old row and a
	// channel that declares none both carry empty, and still match.
	if prior.ReferenceVideo != s.options.ReferenceVideo {
		return false
	}

	priorTracks := slices.Clone(prior.Tracks)
	slices.Sort(priorTracks)
	observedTracks := trackNames(s.presentTracks())
	slices.Sort(observedTracks)
	if !slices.Equal(priorTracks, observedTracks) {
		return false
	}

	for _, ref := range prior.Inits {
		// A derived track is compared against its parent's observation, because
		// that is what it was built from: an I-frame track carries the rendition's
		// own parameter sets under another key (AD-3), and nothing in the stream
		// ever describes it. Reading its own name out of observed.sets finds
		// nothing, which is a Configuration that changed — so a restart that
		// changed nothing would mint a namespace and strand the whole window the
		// previous one spilled. A thumbnail track's init carries its parent's
		// parameter sets too (#477), so it is compared the same way.
		track := ref.Track
		switch parent, kind := iframe.ParentOf(track); kind {
		case iframe.KindIFrame, iframe.KindThumbnail:
			track = parent
		case iframe.KindNone:
		}
		stated, known := observed.sets[track]
		// sameSliceShape as well, because this is also where a Configuration
		// reconfigureIfChanged adopted for its slice shape alone takes its
		// ConfigID (#373): resuming the one it left would store the encoder's
		// init over the declared one. No sample is at hand here, so a resume
		// requires the shape whatever the carriage.
		if !known || !describesTheSameInit(ref.ParamSets, stated) || !sameSliceShape(ref.ParamSets, stated) {
			return false
		}
	}
	return true
}

// describeTracks turns the declaration plus the observation into the packager's
// track specs and the init bytes the writer stores.
func (s *Sink) describeTracks(observed observation) ([]packager.TrackSpec, []output.Init, error) {
	present := s.presentTracks()
	specs := make([]packager.TrackSpec, 0, len(present))
	inits := make([]output.Init, 0, len(present))

	ordered := slices.Clone(present)
	slices.SortFunc(ordered, func(a, b trackSpec) int { return cmp.Compare(a.id, b.id) })

	for _, track := range ordered {
		sets, stated := observed.sets[track.id]
		if !stated {
			return nil, nil, fmt.Errorf("channel: track %s stated no parameter sets", track.id)
		}
		spec, init, err := s.describeTrack(track.id, sets, observed.grid)
		if err != nil {
			return nil, nil, err
		}
		specs = append(specs, spec)
		inits = append(inits, init)

		if spec.Kind != paramsets.KindVideo {
			continue
		}
		// PKG-12's second mechanism, and the whole of what it costs to declare
		// (AD-3): one more track per video rendition, with the parent's codec,
		// the parent's timescale and therefore the parent's init bytes under its
		// own key. Nothing here says it carries one sample per position — that is
		// packager.Push's answer, from the same units — and nothing here has to,
		// because a derived track is an ordinary track everywhere except in which
		// samples reach it.
		derived, derivedInit, err := s.describeTrack(iframe.TrackFor(track.id), sets, observed.grid)
		if err != nil {
			return nil, nil, err
		}
		derived.DerivedFrom = track.id
		// The operator declared a bitrate for the rendition, not for its I-frame
		// sibling, and the sibling's is neither that number nor a fraction of it
		// anyone measured. Left undeclared, internal/hls states a nominal until
		// the first segment weighs one — which is exactly what a declaration is
		// for and exactly what nobody has here.
		derivedInit.Ref.Bandwidth = 0
		// LANGUAGE likewise: an I-frame track carries pictures, and the tag it is
		// named by has no attribute for one.
		derivedInit.Ref.Language = ""
		specs = append(specs, derived)
		inits = append(inits, derivedInit)
	}
	return specs, inits, nil
}

// describeTrack proves that one observed epoch can be represented by the
// selected CMAF sample entry and returns the exact spec/init pair a generation
// uses. Reconfiguration calls this before closing the valid generation, so an
// unpackageable hostile epoch can be quarantined without becoming a channel
// failure.
func (s *Sink) describeTrack(id api.TrackID, sets api.ParamSets, grid timing.Grid) (packager.TrackSpec, output.Init, error) {
	// An I-frame track is declared by the packager rather than by the operator, so
	// the declaration it borrows is its parent's: the same timescale, the same
	// bandwidth and language fields (which the caller then clears), and the same
	// refusal if the parent is not declared either. A thumbnail track has no
	// sample entry to prove: its init is thumbnailInit's, with no bytes (#481).
	lookup := id
	switch parent, kind := iframe.ParentOf(id); kind {
	case iframe.KindIFrame:
		lookup = parent
	case iframe.KindThumbnail:
		return packager.TrackSpec{}, output.Init{}, fmt.Errorf("channel: %s is an image track, which has no sample entry", id)
	case iframe.KindNone:
	}

	var track trackSpec
	found := false
	for _, declared := range s.options.Tracks {
		if declared.id == lookup {
			track, found = declared, true
			break
		}
	}
	if !found {
		return packager.TrackSpec{}, output.Init{}, fmt.Errorf("channel: track %s is not declared", id)
	}

	spec := packager.TrackSpec{
		ID: id, Kind: track.kind, Timescale: track.timescaleOn(grid), ParamSets: sets,
		// Read off the policy and not off the channel document, and that is the
		// point rather than a detour: the policy is what this Configuration
		// published, so the init a follower builds for the same Configuration
		// is built from the same carriage even if the follower's own document
		// were edited underneath it (HA-4, PKG-1).
		InbandParamSets: s.options.Classification.InbandParamSets,
	}
	data, err := packager.InitSegment(spec)
	if err != nil {
		return packager.TrackSpec{}, output.Init{}, err
	}
	return spec, output.Init{
		Ref: api.InitRef{
			Track: id, Version: firstInitVersion, ParamSets: sets,
			Bandwidth: track.bandwidth, Language: track.language,
		},
		Data: data,
	}, nil
}

// close tears the generation down: the packager completes what it has, then the
// writer records the Configuration ending and releases both sessions. The order
// matters — a writer closed first would have no session for the segments the
// packager is still completing.
//
// The writer closes whatever the packager does, a panic included: its close is
// what appends IntervalClosed, and a Configuration with no such row leaves its
// successor nothing to read #611's floor off (#724). The panic goes on
// unwinding afterwards, to the hub's recover, exactly as before.
func (g *generation) close() (err error) {
	if g == nil {
		return nil
	}
	defer func() { err = errors.Join(err, g.writer.Close()) }()
	g.thumbs.close()
	return g.packager.Close()
}

// abandon tears the generation down the way a SIGKILL would have: the packager
// completes nothing and the writer records nothing (output.Writer.Abandon), so
// the position being built reaches no pack and the Interval stays open. It is
// the close of a graceful stop the drain deadline cut short (#2318): that
// position is a gap, never served half-built (#2315), and the next process
// holds it as killedBuilding does a SIGKILL's.
func (g *generation) abandon() error {
	if g == nil {
		return nil
	}
	g.thumbs.close()
	return g.writer.Abandon()
}

// closeForReconfigure tears the generation down the way a Configuration
// boundary does: the packager completes its trailing segments exactly as close
// does, so the channel's gopPolicy answers each one's missing tail (concealed
// to the grid boundary under pad and splice, short under short; ADR-0008's
// 2026-11-18 note), but the writer records the ending as ADR-0004's
// reconfiguration rather than as the channel stopping — see
// output.Writer.CloseForReconfigure.
func (g *generation) closeForReconfigure() (err error) {
	if g == nil {
		return nil
	}
	defer func() { err = errors.Join(err, g.writer.CloseForReconfigure()) }()
	g.thumbs.close()
	return g.packager.Close()
}

// firstInitVersion is the version every Configuration's first init is stored
// under. Versions move within a Configuration only in ways that do not need a new
// one (TIME-6), and M1 never moves one.
const firstInitVersion = 1

// firstInterval is the Interval a Configuration opens with; 0 means "none open".
const firstInterval api.IntervalID = 1

// lastInterval is the highest IntervalID the log holds for a Configuration, or
// 0 when it holds none.
func lastInterval(events []api.TimelineEvent, configID api.ConfigID) api.IntervalID {
	var last api.IntervalID
	for _, event := range events {
		if opened, ok := event.(api.IntervalOpened); ok && opened.ConfigID == configID {
			last = max(last, opened.IntervalID)
		}
	}
	return last
}

// leftAnchor is the map this channel's log last published, for the anchoring
// stage to keep when the feed continues it (timing.StageOptions.Adopt, OUT-8,
// #2260): the newest Interval of the Configuration in force, still open after a
// crash or closed by the stop before this run (writer.Close). Zero when the log
// holds no Configuration, or one opened under another reference video, which
// matches would not resume. It runs at every Sink build, so a supervised
// restart, a reapply and a DELETE+PUT offer the map as a process restart does.
func (s *Sink) leftAnchor() timing.Adoptable {
	events, err := s.options.Timeline.QueryChannel(s.options.Channel, time.Time{}, time.Time{})
	if err != nil {
		// Defensive, and no test reaches it: the in-process log never fails a
		// query, and a log that did would fail Sink.open's read (nextConfigID).
		if log := s.channelLog(); log != nil {
			log.Warn("the channel's log could not be read for the anchor it left, so this run "+
				"derives its anchor afresh", "error", err)
		}
		return timing.Adoptable{}
	}
	prior, err := api.TimingLockAt(events, s.options.Clock.Now())
	if err != nil || prior.ReferenceVideo != s.options.ReferenceVideo {
		return timing.Adoptable{}
	}
	left := timing.Adoptable{Grid: prior.Grid}
	var interval api.IntervalID
	measured := map[api.IntervalID]int64{}
	for _, event := range events {
		switch event := event.(type) {
		case api.IntervalOpened:
			if event.ConfigID == prior.ConfigID {
				left.Anchor, left.Drift, interval = event.Anchor, event.Drift, event.IntervalID
			}
		case api.IntervalDriftMeasured:
			if event.ConfigID == prior.ConfigID {
				measured[event.IntervalID] = event.Drift
			}
		}
	}
	// The drift the Interval's gaps were last judged from, so a restart is
	// judged as a live gap would have been (#2260).
	if drift, ok := measured[interval]; ok {
		left.Drift = &drift
	}
	// Read when the first IDR is adopted: a takeover only while the running node still runs (#2333).
	left.Takeover = s.predecessorRuns
	// And a catch-up while a resumed arrival-time channel still fetches what its
	// origin listed while the node was down (#2520): its media arrives late.
	left.CatchUp = s.options.Arrivals.CatchingUp
	return left
}

// sameParamSets compares two epochs by codec and raw records.
//
// It is what describesTheSameInit fell back to before this task, and it is kept
// for one caller: the byte comparison is the only one that can be answered for
// records no reader in this tree can parse, and "unreadable and identical" has
// to mean the same as "readable and identical" or a Configuration would open
// for a re-sent SEI blob nobody can describe.
func sameParamSets(a, b api.ParamSets) bool {
	return a.Codec == b.Codec && slices.EqualFunc(a.Records, b.Records, bytes.Equal)
}

// describesTheSameInit is the one comparison both places that decide
// Configuration identity use, and it compares **init-defining fields** rather
// than raw bytes (m3-contribution AD-8, TIME-6, ADR-0004).
//
// The two callers are reconfigureIfChanged, where an arriving epoch either
// reconfigures the channel or does not, and Sink.matches, where a restarting
// channel either resumes its Configuration or mints a namespace. They were two
// readings of one question and are now one function, because a rule that
// loosens in one of them and not the other is a restart that lands on a
// different configID from the one a running channel would have stayed on.
//
// Why the bytes were the wrong comparison. Every parameter-set change was a
// Configuration: `a.Codec == b.Codec && slices.EqualFunc(a.Records, b.Records,
// bytes.Equal)`, and nothing weaker. An encoder that re-emits SPS/PPS on a
// bitrate adjustment — which every OBS-class contribution publisher does —
// therefore cost a configID namespace, an init, a DASH Period, an
// EXT-X-DISCONTINUITY and a player re-initialisation per adjustment, for a
// change no decoder would have noticed.
//
// Why struct equality and not a field-by-field comparison. initFields is
// comparable and this function is `==` on it, so a field cannot be present in
// the struct and absent from the comparison — the whole "someone added a field
// and forgot to compare it" failure mode is removed by construction rather than
// guarded by a test. What a test still has to hold is the other half: that each
// field is *read* off the records at all, which is what a fixture pair per
// field asserts.
//
// What is **not** in the struct, and where it is compared instead:
//
//   - The frame rate, which is init-defining and is read from the **grid**
//     rather than from the SPS. "The frame rate the patch was trying to state
//     was never read from there" (docs/internal/archive/m3-codecs-hdr-verification.md):
//     an SPS's num_units_in_tick/time_scale pair is optional, frequently wrong,
//     and behind a VUI flag nothing in this tree consults. Both callers already
//     compare the grid ahead of this function — Sink.matches on its first line,
//     and a rate change reaches reconfigureForRate rather than this path,
//     guarded on the placed unit's grid differing from the open Configuration's
//     — and api.GridConfig carries FrameRate, so the comparison exists and is
//     not here.
//
//   - The records themselves. Under inband carriage that is the point: the
//     samples carry the Configuration's sets and an absorbed change alters no
//     byte the player reads. Under out-of-band carriage the init holds the
//     records verbatim, so a change absorbed here leaves the avcC describing
//     the stream in every field a decoder configures from while holding the
//     previous encoder's bytes. That is deliberate and it is the direction
//     TIME-6 asks for, but it is the sharp edge of this change and it is stated
//     rather than discovered.
//
// A read that fails is not an absorption. Records this tree cannot parse fall
// back to sameParamSets, so "unreadable" means "identical only if byte-equal" —
// never "identical because nothing could be compared", which is the shape of
// every defect the m3-codecs-hdr verification found.
func describesTheSameInit(a, b api.ParamSets) bool {
	if a.Codec != b.Codec {
		return false
	}
	first, firstErr := initFieldsOf(a)
	second, secondErr := initFieldsOf(b)
	if firstErr != nil || secondErr != nil {
		return sameParamSets(a, b)
	}
	return first == second
}

// absorbs is reconfigureIfChanged's question: can the epoch the unit states
// join the Configuration whose track stated current, with no boundary?
//
// Describing the same init is not enough on its own (#373). An absorbed epoch
// reaches no init, by design, so a decoder parses the encoder's slices against
// whatever sets it has in force. When the sample opening the epoch carries the
// encoder's own SPS and PPS in band, as a transport stream's IDR does, those are
// the sets in force and any slice shape decodes: #371's declared channel over
// UDP. When it does not, as over eRTMP (the sets ride in the FLV sequence
// header) or CMAF-Ingest with avc1 (they ride in the avcC), the decoder keeps
// the init's sets, and an epoch that shapes its slices differently decodes
// against an SPS it was not coded for: measured on a declared 640x360 channel
// joined by libx264 -preset ultrafast, 10 of 10 positions decoded 2-4 of their
// 50 frames (measured for #373).
//
// So such an epoch is absorbed only if it shapes its slices the way the
// Configuration's own sets do (sameSliceShape), and otherwise it is adopted:
// one Configuration boundary, and an init that holds the encoder's sets. The
// carriage policy is not the question: under inband carriage the packager
// prepends the Configuration's sets, not the encoder's, so an avc3 channel fed
// over eRTMP broke identically. What decides it is the sample.
func absorbs(current, incoming api.ParamSets, sample []byte) bool {
	if !describesTheSameInit(current, incoming) {
		return false
	}
	return carriesItsOwnSets(incoming, sample) || sameSliceShape(current, incoming)
}

// carriesItsOwnSets is whether an AVC sample carries an SPS and a PPS in band
// ahead of its first slice. It is not asked of HEVC (#377). Over a transport
// stream an HEVC sample never carries them, because internal/demux strips the
// sets out of every one (es/hevc.go), so the exception would never apply there,
// and that is the carriage AVC keeps it for: every declared AVC channel's
// transport-stream join would otherwise be a boundary. Over eRTMP an encoder
// that repeats its headers does leave them in its IRAP samples (libx265
// repeat-headers=1, measured), and such a restart is adopted anyway: one
// boundary it did not need, against a rule with a second reader of samples.
func carriesItsOwnSets(sets api.ParamSets, sample []byte) bool {
	if sets.Codec != api.CodecAVC {
		return false
	}
	sps, pps := inbandAVC(sample)
	return len(sps) > 0 && len(pps) > 0
}

// sameSliceShape is whether two epochs' sets code the same slices: every SPS
// field a slice header or a decoded picture depends on beyond what initFields
// already compares, and the PPS whole, since nothing in a PPS is anything else.
// What it leaves out is the VUI, which is where a bitrate-only change lands
// (bit_rate_value_minus1 in the HRD parameters), so that change stays absorbed
// under any carriage: the #161 pair differs there alone.
//
// HEVC is hevcSliceShapeOf's reading, for the same reason (#377).
//
// Records no reader can parse fall back to the byte comparison, for
// describesTheSameInit's reason.
func sameSliceShape(a, b api.ParamSets) bool {
	if a.Codec != b.Codec {
		return true
	}
	var first, second any
	var firstErr, secondErr error
	switch a.Codec {
	case api.CodecAVC:
		first, firstErr = sliceShapeOf(a)
		second, secondErr = sliceShapeOf(b)
	case api.CodecHEVC:
		first, firstErr = hevcSliceShapeOf(a)
		second, secondErr = hevcSliceShapeOf(b)
	default:
		return true
	}
	if firstErr != nil || secondErr != nil {
		return sameParamSets(a, b)
	}
	return first == second
}

// sliceShape is sameSliceShape's comparable reading of one AVC epoch. The two
// list-valued SPS fields are rendered to strings so that the struct stays
// comparable, for initFields' reason.
type sliceShape struct {
	spsID                     uint32
	separateColourPlane       bool
	transformBypass           bool
	scalingMatrix             string
	log2MaxFrameNumMinus4     uint
	picOrderCntType           uint
	log2MaxPicOrderCntLsbM4   uint
	deltaPicOrderAlwaysZero   bool
	offsetForNonRefPic        uint
	offsetForTopToBottomField uint
	picOrderCntCycle          string
	numRefFrames              uint
	gapsInFrameNumAllowed     bool
	frameMbsOnly              bool
	mbAdaptiveFrameField      bool
	direct8x8Inference        bool
	pps                       string
}

func sliceShapeOf(sets api.ParamSets) (sliceShape, error) {
	sps, pps, err := paramsets.SplitAVC(sets.Records)
	if err != nil {
		return sliceShape{}, err
	}
	if len(sps) == 0 || len(pps) == 0 {
		return sliceShape{}, fmt.Errorf("channel: an AVC epoch with %d SPS and %d PPS", len(sps), len(pps))
	}
	parsed, err := avc.ParseSPSNALUnit(sps[0], false)
	if err != nil {
		return sliceShape{}, err
	}
	return sliceShape{
		spsID:                     parsed.ParameterID,
		separateColourPlane:       parsed.SeparateColourPlaneFlag,
		transformBypass:           parsed.QPPrimeYZeroTransformBypassFlag,
		scalingMatrix:             fmt.Sprint(parsed.SeqScalingMatrixPresentFlag, parsed.SeqScalingLists),
		log2MaxFrameNumMinus4:     parsed.Log2MaxFrameNumMinus4,
		picOrderCntType:           parsed.PicOrderCntType,
		log2MaxPicOrderCntLsbM4:   parsed.Log2MaxPicOrderCntLsbMinus4,
		deltaPicOrderAlwaysZero:   parsed.DeltaPicOrderAlwaysZeroFlag,
		offsetForNonRefPic:        parsed.OffsetForNonRefPic,
		offsetForTopToBottomField: parsed.OffsetForTopToBottomField,
		picOrderCntCycle:          fmt.Sprint(parsed.RefFramesInPicOrderCntCycle),
		numRefFrames:              parsed.NumRefFrames,
		gapsInFrameNumAllowed:     parsed.GapsInFrameNumValueAllowedFlag,
		frameMbsOnly:              parsed.FrameMbsOnlyFlag,
		mbAdaptiveFrameField:      parsed.MbAdaptiveFrameFieldFlag,
		direct8x8Inference:        parsed.Direct8x8InferenceFlag,
		pps:                       string(bytes.Join(pps, nil)),
	}, nil
}

// hevcSliceShape is sameSliceShape's comparable reading of one HEVC epoch
// (#377), and HEVC needs it more than AVC does: internal/demux strips the VPS,
// SPS and PPS out of every HEVC sample on every transport (es/hevc.go), so an
// absorbed HEVC epoch is always decoded against the Configuration's sets.
// Measured with libx265 restarted mid-channel with one option changed, which
// leaves the codec string, size, sampling and colour alone: sao=1,
// log2-max-poc-lsb=4 and slices=2 broke every position after the restart with
// ffmpeg errors on UDP, SRT, eRTMP and CMAF-Ingest alike, and ctu=64 decoded
// every frame to the wrong picture with no error at all
// (measured for #377).
//
// The SPS fields are the ones a slice segment header (ISO/IEC 23008-2 7.3.6.1)
// or the slice data under it (7.3.8) is parsed or reconstructed with, beyond
// what initFields already holds (profile, tier, level, cropped size, sampling):
//
//   - spsID, which the PPS names;
//   - separate_colour_plane_flag: colour_plane_id in the slice header;
//   - the coded size and the two coding block sizes: PicSizeInCtbsY, which
//     sizes slice_segment_address, and the coding quadtree itself;
//   - the transform block sizes and depths: the transform tree;
//   - log2_max_pic_order_cnt_lsb_minus4: slice_pic_order_cnt_lsb's width;
//   - the sub-layer ordering info: the DPB a decoder sizes and bumps from;
//   - the scaling list flags, and the SPS bytes whole when it carries list
//     data, because mp4ff reads past the lists without keeping them;
//   - amp_enabled_flag: part_mode's binarization;
//   - sample_adaptive_offset_enabled_flag: slice_sao_luma_flag and
//     slice_sao_chroma_flag, and sao() in every CTU;
//   - the PCM fields: pcm_flag and the width of every PCM sample;
//   - the short-term RPSs: short_term_ref_pic_set_idx's width, and the sets a
//     slice's own RPS is predicted from;
//   - the long-term reference fields: the slice header's long-term block;
//   - sps_temporal_mvp_enabled_flag: slice_temporal_mvp_enabled_flag;
//   - strong_intra_smoothing_enabled_flag: intra reconstruction;
//   - the range, multilayer, 3D and SCC extensions: residual coding flags.
//
// It leaves out the VPS, which no slice reads; the conformance window, which
// crops the output and codes nothing; and the VUI, where a bitrate-only change
// lands (the HRD parameters) and which initFields reads for colour. The PPS is
// compared whole, as AVC's is: every field in it is read by the slice segment
// header or by the slice data, and nothing in it is a bitrate.
type hevcSliceShape struct {
	spsID                   byte
	separateColourPlane     bool
	codedWidth, codedHeight uint32
	codingBlocks            [2]byte
	transformBlocks         [4]byte
	log2MaxPicOrderCntLsbM4 byte
	subLayerOrdering        string
	scalingList             string
	amp                     bool
	sampleAdaptiveOffset    bool
	pcm                     string
	shortTermRefPicSets     string
	longTermRefPics         string
	temporalMVP             bool
	strongIntraSmoothing    bool
	extensions              string
	pps                     string
}

func hevcSliceShapeOf(sets api.ParamSets) (hevcSliceShape, error) {
	_, sps, pps, err := paramsets.SplitHEVC(sets.Records)
	if err != nil {
		return hevcSliceShape{}, err
	}
	parsed, err := hevc.ParseSPSNALUnit(sps[0])
	if err != nil {
		return hevcSliceShape{}, err
	}
	scalingList := fmt.Sprint(parsed.ScalingListEnabledFlag, parsed.ScalingListDataPresentFlag)
	if parsed.ScalingListDataPresentFlag {
		scalingList += string(sps[0])
	}
	return hevcSliceShape{
		spsID:               parsed.SpsID,
		separateColourPlane: parsed.SeparateColourPlaneFlag,
		codedWidth:          parsed.PicWidthInLumaSamples,
		codedHeight:         parsed.PicHeightInLumaSamples,
		codingBlocks:        [2]byte{parsed.Log2MinLumaCodingBlockSizeMinus3, parsed.Log2DiffMaxMinLumaCodingBlockSize},
		transformBlocks: [4]byte{parsed.Log2MinLumaTransformBlockSizeMinus2, parsed.Log2DiffMaxMinLumaTransformBlockSize,
			parsed.MaxTransformHierarchyDepthInter, parsed.MaxTransformHierarchyDepthIntra},
		log2MaxPicOrderCntLsbM4: parsed.Log2MaxPicOrderCntLsbMinus4,
		subLayerOrdering:        fmt.Sprint(parsed.SubLayeringOrderingInfos),
		scalingList:             scalingList,
		amp:                     parsed.AmpEnabledFlag,
		sampleAdaptiveOffset:    parsed.SampleAdaptiveOffsetEnabledFlag,
		pcm: fmt.Sprint(parsed.PCMEnabledFlag, parsed.PcmSampleBitDepthLumaMinus1, parsed.PcmSampleBitDepthChromaMinus1,
			parsed.Log2MinPcmLumaCodingBlockSize, parsed.Log2DiffMaxMinPcmLumaCodingBlockSize, parsed.PcmLoopFilterDisabledFlag),
		shortTermRefPicSets:  fmt.Sprint(parsed.NumShortTermRefPicSets, parsed.ShortTermRefPicSets),
		longTermRefPics:      fmt.Sprint(parsed.LongTermRefPicsPresentFlag, parsed.NumLongTermRefPics, parsed.LongTermRefPicSets),
		temporalMVP:          parsed.SpsTemporalMvpEnabledFlag,
		strongIntraSmoothing: parsed.StrongIntraSmoothingEnabledFlag,
		// fmt renders a pointer to a struct as &{…}, its fields and not its address.
		extensions: fmt.Sprintf("%+v %+v %+v %+v", parsed.RangeExtension, parsed.MultilayerExtension,
			parsed.D3Extension, parsed.SccExtension),
		pps: string(bytes.Join(pps, nil)),
	}, nil
}

// initFields is everything about a track's parameter sets that reaches its init
// segment, in this repository's own types so the struct is comparable.
//
// Each field names the box or the box field it decides, because that is the
// membership rule: a value belongs here when two epochs differing in it produce
// two different init segments, and nowhere else.
type initFields struct {
	// codec and codecString are the sample entry and the RFC 6381 codecs value
	// — for video the profile, constraint and level bytes an SPS declares, for
	// audio the object type and its profile. They decide the entry a player
	// selects a decoder by.
	codec       api.CodecID
	codecString string

	// width and height are the visual sample entry's, and the MPD's @width and
	// @height and the HLS RESOLUTION attribute beside them. Already bounded by
	// paramsets.boundedDimensions on the way out of that package.
	width  int
	height int

	// sampling is chroma_format_idc and the two bit depths, which reach the
	// decoder configuration record and decide what a decoder allocates for.
	// Read nowhere in this tree before this task — see paramsets.VideoSampling.
	sampling paramsets.Sampling

	// samplingRate and channels are the audio sample entry's two numbers, out
	// of the AudioSpecificConfig or the dac3/dec3 record. Getting the channel
	// count from the wrong place once silenced a mono channel, which is why
	// they are read through AudioCodecString rather than assumed.
	samplingRate int
	channels     int

	// colour is the colr box: three CICP code points, the sample range, and
	// whether the bitstream stated any of it. Read through
	// paramsets.VideoColour, which is the one AVC reader that passes
	// parseVUIBeyondAspectRatio true — the readers behind codecString and the
	// dimensions pass false and report every field past the aspect ratio as
	// absent rather than as an error (#104). A comparison built on those two
	// alone would call two SPSs with different colour descriptions identical,
	// and every test in this tree would pass, because no committed capture
	// except capture-hevc-hdr10.ts describes its colour.
	colour paramsets.Colour

	// mastering and lightLevel are the mdcv and clli boxes, present only when
	// the bitstream carried the SEI messages behind them (DEMUX-13, PKG-13).
	// The presence flags are separate fields because neither box is ever
	// zero-filled: a mastering display claim of no primaries is not silence,
	// and a display that trusted it would tone map a picture that needed none.
	mastering     paramsets.MasteringDisplay
	hasMastering  bool
	lightLevel    paramsets.ContentLightLevel
	hasLightLevel bool
}

// initFieldsOf reads one epoch's init-defining fields, dispatching on the kind
// the codec implies exactly as internal/packager's InitSegment does — an audio
// epoch has no dimensions and a video epoch has no channel count, and asking
// either reader for the other's fields would be an error rather than a zero.
func initFieldsOf(sets api.ParamSets) (initFields, error) {
	fields := initFields{codec: sets.Codec}

	if paramsets.KindOf(sets) == paramsets.KindAudio {
		codec, rate, channels, err := paramsets.AudioCodecString(sets)
		if err != nil {
			return initFields{}, err
		}
		fields.codecString, fields.samplingRate, fields.channels = codec, rate, channels
		return fields, nil
	}

	codec, err := paramsets.VideoCodecString(sets)
	if err != nil {
		return initFields{}, err
	}
	width, height, err := paramsets.VideoDimensions(sets)
	if err != nil {
		return initFields{}, err
	}
	sampling, err := paramsets.VideoSampling(sets)
	if err != nil {
		return initFields{}, err
	}
	colour, err := paramsets.VideoColour(sets)
	if err != nil {
		return initFields{}, err
	}
	hdr, err := paramsets.HDRMetadata(sets)
	if err != nil {
		return initFields{}, err
	}

	fields.codecString = codec
	fields.width, fields.height = width, height
	fields.sampling = sampling
	fields.colour = colour
	if hdr != nil && hdr.Mastering != nil {
		fields.mastering, fields.hasMastering = *hdr.Mastering, true
	}
	if hdr != nil && hdr.LightLevel != nil {
		fields.lightLevel, fields.hasLightLevel = *hdr.LightLevel, true
	}
	return fields, nil
}

// specNames and trackNames list a track set's names. Two small functions rather
// than one generic one: the two slices are different types for a reason, and a
// constraint that unified them would be longer than both bodies.
func specNames(specs []packager.TrackSpec) []api.TrackID {
	ids := make([]api.TrackID, 0, len(specs))
	for _, spec := range specs {
		ids = append(ids, spec.ID)
	}
	return ids
}

// declaredNames is specNames without the derived tracks — what
// api.ConfigurationOpened.Tracks states.
//
// The field is the operator's track set: the monitor renders its length as "N
// tracks" and a resume compares it against what the declaration still says
// (sameConfiguration), so an I-frame sibling in it would inflate the first and
// force a reconfiguration on every restart through the second. The inits are
// where a derived track is announced, and the inits are what every renderer and
// the origin's track narrowing read.
func derivedTracks(specs []packager.TrackSpec) map[api.TrackID]api.TrackID {
	var out map[api.TrackID]api.TrackID
	for _, spec := range specs {
		if spec.DerivedFrom == "" {
			continue
		}
		if out == nil {
			out = make(map[api.TrackID]api.TrackID, len(specs))
		}
		out[spec.DerivedFrom] = spec.ID
	}
	return out
}

func declaredNames(specs []packager.TrackSpec) []api.TrackID {
	ids := make([]api.TrackID, 0, len(specs))
	for _, spec := range specs {
		if spec.DerivedFrom != "" {
			continue
		}
		ids = append(ids, spec.ID)
	}
	return ids
}

func trackNames(tracks []trackSpec) []api.TrackID {
	ids := make([]api.TrackID, 0, len(tracks))
	for _, track := range tracks {
		ids = append(ids, track.id)
	}
	return ids
}

// GEN-5 is the other way a generation opens: not from what the stream said,
// because nothing has said anything, but from what the operator declared.
//
// A channel configured and not yet fed should be on air. Everything a
// Configuration is made of — the grid, the track set, each track's parameter
// sets — is derivable from a channel document that states its format, so a
// declaring channel opens one, adopts the fill decision that is already true of
// it, and serves slate through the same packager, store and manifest views live
// media would have reached. Nothing downstream learns that its Configuration was
// declared rather than discovered.
//
// # Why this does not repeal the start deadline
//
// README's Quickstart argues the contract this sits beside: a node started
// before media arrives fails the channel by name "rather than going on air with
// a ladder nobody knows is thin". That reasoning is untouched, and the
// distinction it turns on is now in the document. A channel that declared its
// frame rate, each rendition's coded size and each audio track's channel count
// has said what ladder it would be serving; a channel that declared none of it
// has not, and reaches decideAbsent exactly as before. internal/config refuses
// half a declaration by name, so those are the only two kinds of channel there
// are.
//
// # Adoption, both ways, through the paths that already exist
//
// When media arrives it meets push, which compares the epoch it carries against
// what this observation describes — the same byte comparison every other unit
// gets. Sets that match are not a change, so no boundary is minted, the init is
// the one already stored, and the fill ends on GEN-7's hysteresis as it would
// after any outage. Sets that differ are a reconfiguration: a new ConfigID, a
// new init, a ConfigurationOpened row, on the path ADR-0008 already owns. There
// is no third case and no code here for either of them, which is the point.
//
// The test that decides between them is the parameter sets and not the grid,
// because the sets are what an init is built from. A stream whose records are
// byte-identical to the synthesised ones and whose frame rate is not the
// declared one would keep the declared grid — it is unreachable in practice,
// since these records are hi264's or hi265's and no encoder writes them, and it
// is the one place where "matching" is narrower than "the same format".
//
// Unreachable for video, and it is worth saying which video. #77 measured x264
// against a synthesised AVC Configuration and got a boundary, because slate is
// coded Baseline and x264 defaults to High. #107 measured x265 against a
// synthesised HEVC one and got the same answer for more reasons: hi265 writes a
// VUI, a fixed Level 3.0 and a 16-sample coding tree block where x265 writes
// its own colour description, a computed level and 64. Audio is the half that
// can match, and does.

// synthesise builds the Configuration a declaring channel opens on, from the
// declaration and the grid instant alone.
//
// Both inputs are stable, which is what GEN-5 means by stable across restarts:
// the records are a pure function of the declared format (internal/slate), the
// grid's origin is the epoch (TIME-1), and the only thing the instant decides is
// where the numbering takes over. So a restart projects the same ConfigID out of
// the log and stores the same init under it rather than minting a namespace
// every time the process comes up.
func (s *Sink) synthesise(at time.Time) (observation, error) {
	grid, err := timing.NewGrid(api.GridConfig{
		SegmentDuration:   s.gridDuration(),
		Timescale:         timing.VideoTimescale,
		FrameRate:         s.options.FrameRate,
		AvailabilityStart: timing.Epoch(),
	}, s.options.ChunkDuration)
	if err != nil {
		return observation{}, undeclarableFormat(err)
	}

	// The identity map, pinned at the boundary the channel is starting in. An
	// anchor exists to carry an encoder's arbitrary clock onto the grid
	// (ADR-0002), and there is no encoder here: slate counts in grid time, so
	// PTS and grid position are the same number and the anchor says exactly
	// that. It is pinned at the current boundary rather than at the epoch
	// because the anchor is also where this Configuration's numbering takes
	// over, and a Configuration that took its numbering over in 1970 would
	// render a Period fifty-five years long.
	position := timing.SegmentAt(grid.Config(), at)
	observed := observation{
		grid: grid,
		anchor: timing.Anchor{
			PTS:       grid.PresentationStart(position),
			Timescale: timing.VideoTimescale,
			At:        timing.InstantOfSegment(grid.Config(), position),
		},
		sets: make(map[api.TrackID]api.ParamSets, len(s.options.Tracks)),
	}

	for _, track := range s.options.Tracks {
		sets, err := synthesiseTrack(track, grid)
		if err != nil {
			return observation{}, unsynthesisableTrack(track.id, err)
		}
		observed.sets[track.id] = sets
	}
	return observed, nil
}

// synthesiseTrack is the per-track derivation, dispatched on the kind and then
// on the codec the operator declared, rather than on anything read off a stream
// there is none of. internal/config refuses a declared codec this build cannot
// code slate for, so the arms here are the ones the document can reach.
//
// The video default is AVC and it is a default rather than a fallback. The codec
// is an optional field everywhere else in the schema — an expectation to alarm
// on and not a value to use — and a video track that declares a size and no
// codec is every cold-start channel written before GEN-2's hi265 existed. Those
// channels keep the Configuration they have always opened on, which is what
// makes this change invisible to them: a new codec arm may not move the records
// of a channel that did not ask for it, because the records are the ConfigID
// (ADR-0004) and a node coming up after an upgrade would otherwise mint a new
// Configuration and hand every player a new init.
//
// An audio track's codec is not consulted at all, because AAC is the only one
// internal/config admits and reading a field with one legal value would suggest
// otherwise. When a second audio backend lands this becomes a switch as well.
func synthesiseTrack(track trackSpec, grid timing.Grid) (api.ParamSets, error) {
	if track.kind == paramsets.KindAudio {
		return slate.SynthesiseAAC(int(track.timescaleOn(grid)), track.channels)
	}
	if track.codec == hevcCodec {
		return slate.SynthesiseHEVC(track.width, track.height, grid.Config().FrameRate)
	}
	return slate.SynthesiseAVC(track.width, track.height, grid.Config().FrameRate)
}

// hevcCodec is the schema's spelling of the one declared video codec that is not
// the default above. It is a constant so a typo reads as a compile error rather
// than as a channel quietly synthesising AVC under an `hvc1` expectation.
const hevcCodec = "hevc"

// programmeJournal is the durable tier's journal of a channel's Programme rows
// (store.Spill's, forwarded by store.Memory), which a chain with no disk under
// it answers with nothing.
type programmeJournal interface {
	RecordProgramme(api.ChannelID, api.ProgrammeEntry) error
	Programmes(api.ChannelID, time.Time) ([]api.ProgrammeEntry, error)
}

// journalledProgrammes reads back what the channel recorded before this process,
// less what the log already holds, for the writer to replay: in the standalone
// profile the log dies with the process, and the volume's journal is what is
// left of a restart's Programmes (user, 2026-11-04). The floor is the channel's
// window, so the journal also sheds what has left it. A journal that does not
// read whole is logged and costs the lines that did not decode, never the open.
func (s *Sink) journalledProgrammes(logged []api.ProgrammeID) []api.ProgrammeEntry {
	journal, ok := s.options.Store.(programmeJournal)
	if !ok || s.options.Schedule == nil {
		return nil
	}
	window := s.options.Window
	if s.options.LiveWindow != nil {
		if live := s.options.LiveWindow(s.options.Channel); live > 0 {
			window = live
		}
	}
	entries, err := journal.Programmes(s.options.Channel, s.options.Clock.Now().Add(-window))
	if err != nil {
		if log := s.channelLog(); log != nil {
			log.Warn("the programme journal beside segdir did not read whole; the programmes in it that "+
				"decoded are listed again and the rest are not", "error", err)
		}
	}
	held := make(map[api.ProgrammeID]bool, len(logged))
	for _, id := range logged {
		held[id] = true
	}
	var replay []api.ProgrammeEntry
	for _, entry := range entries {
		if !held[entry.ProgrammeID] {
			replay = append(replay, entry)
		}
	}
	return replay
}

// journalProgramme keeps a Programme row the writer has just recorded on the
// volume, for the next process to replay. It runs under the writer's lock, once
// a Programme, and a failure is logged and costs the next restart that
// Programme, never this segment: recordConfiguration's posture.
func (s *Sink) journalProgramme(entry api.ProgrammeEntry) {
	journal, ok := s.options.Store.(programmeJournal)
	if !ok {
		return
	}
	if err := journal.RecordProgramme(s.options.Channel, entry); err != nil {
		if log := s.channelLog(); log != nil {
			log.Warn("the programme could not be kept beside segdir; it is on the timeline, and a restart "+
				"will not list it again", "programme", string(entry.ProgrammeID), "error", err)
		}
	}
}

// recordedProgrammes reads back the Programmes the channel's log already
// holds a row for, which the generation's writer then skips (#1293): a
// Configuration change, a channel restart or a new term opening inside a
// Programme adds no second row for it. In the standalone profile a node
// restart reads back nothing, since the log dies with the process.
func (s *Sink) recordedProgrammes() ([]api.ProgrammeID, error) {
	if s.options.Schedule == nil {
		return nil, nil
	}
	events, err := s.options.Timeline.QueryChannel(s.options.Channel, time.Time{}, time.Time{})
	if err != nil {
		return nil, fmt.Errorf("channel: reading %s's Programmes back: %w", s.options.Channel, err)
	}
	var ids []api.ProgrammeID
	for _, event := range events {
		if programme, ok := event.(api.ProgrammeEntry); ok {
			ids = append(ids, programme.ProgrammeID)
		}
	}
	return ids, nil
}

// predecessorRuns is whether the process before this one is still running, the
// running node of a takeover (#2264): nothing it left is unsettled or killed,
// since it still writes and seals it.
func (s *Sink) predecessorRuns() bool {
	return s.options.PredecessorRuns != nil && s.options.PredecessorRuns()
}
