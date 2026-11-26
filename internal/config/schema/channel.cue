// ADR-0011's channel layer: the operator-authored, control-plane description of
// a channel, and the templates channels are built from.
//
// The naming guard is normative here. This is a *ChannelConfig* — never
// "configuration" unqualified, never "profile", never "settings". A
// "Configuration" is the media-plane packaging identity of ADR-0004 (configID),
// derived from the stream at runtime, and it has no representation in this
// package at all.
package schema

import "time"

#ChannelConfig: {
	// template names a #ChannelTemplate this channel is built from. The
	// template's fields are applied underneath the channel's own — the same
	// leaf-wise precedence the built-in/file/flag chain uses, one layer lower —
	// so a channel overrides exactly the fields it restates.
	//
	// Unresolved template names are a validation error rather than an empty
	// layer: a typo that silently produced a default-configured channel is the
	// failure mode ADR-0011's transactional apply exists to prevent.
	template?: string

	// heartbeatInterval is how often the channel's source reports that it is
	// alive. At M0 the null source has nothing else to report, so this is the
	// cadence /api/streams' heartbeat_age_ms and the per-channel Prometheus
	// gauge move at.
	//
	// The default lives here rather than in defaults.cue, for the same reason
	// #Postgres.leaseTTL's does: the built-in layer is a data document, and a
	// data document cannot carry a default for a field inside a map whose keys
	// only the operator knows.
	// A non-positive cadence panics time.NewTicker where the source registers
	// it, which the per-channel recover boundary turns into a restart storm
	// ending in a terminal failed — so a typo has to fail at load time instead.
	// CUE cannot compare duration strings, so the loader bounds every duration
	// field on the decoded value (see checkDurations).
	heartbeatInterval: *"5s" | #Duration

	// inputs are the single-program transport streams this channel binds, keyed by
	// a name the operator chooses (ADR-0012). A pre-encoded ABR ladder is N of
	// them; the simplest channel is one carrying video and audio.
	inputs: [string]: #Input

	// segmentDuration is the grid's d: segment N covers [d·N, d·(N+1)) since the
	// grid's origin (TIME-1). The default matches common broadcast GOP cadences —
	// 48@24, 50@25 and 60@30 all land exactly — and gives reasonable live latency
	// without low-latency delivery.
	//
	// It has to be a **whole number of video frames**, and at the 1001-denominator
	// rates that is not the same as a whole number of seconds. A 30000/1001 frame
	// is 8008 of the grid's 240000 units and a two-second segment is 480000, which
	// is 59.94 frames — so 29.97, 59.94, 23.976 and 47.952 fps want 2.002s (or
	// 4.004s, or 6.006s) and not 2s. A segment that is not a whole number of frames
	// has no boundary an encoder's IDR cadence can land on (PKG-6) and no frame
	// positions for the slate generator to fill, which is a channel with no filler
	// at all (GEN-7). A channel that declares frameRate is refused at load with the
	// duration to use instead; one that discovers its rate says so when its
	// Configuration opens, because until then there is no rate to judge.
	//
	// It is at least 1s, and the loader refuses less (#567): $Number$ is the grid
	// position since 1970 and DASH's @startNumber is 32 bits, which at 1s lasts
	// until 2106 and below about 0.42s has already run out.
	//
	// Editing it is a new Configuration: a new grid, a new storage namespace, and a
	// restart through the existing reconcile path.
	//
	// On the hls-program-date-time anchor, and on arrival-time with an hls-pull
	// input, it has no default (ADR-0015, ING-15, #2362): unset it is the
	// source's EXTINF, read at the first playlist read and written into the
	// resolved configuration as one more layer before the config digest is
	// taken. Until then each load-time check that reads it is skipped, and the
	// layer runs them all. A source whose selected video renditions list unequal
	// EXTINFs is refused (extinf-unequal) and needs it written. A written value
	// wins, and is checked at load as on any other anchor.
	//
	// The default is a comprehension. The order CUE renders fields in depends on
	// the source files' names, and this one moves a channel's field order in the effective
	// rendering only when the operator's document is named exactly "config.cue",
	// the name config.cue in this directory is parsed under (schemaPackage). Under
	// any other name the rendering is byte-identical to what it was without it.
	segmentDuration?: #Duration
	let pulled = [for _, input in inputs if (input.address & {transport: "hls-pull", ...}) != _|_ {input}]
	if anchorSource != "hls-program-date-time" && (anchorSource != "arrival-time" || len(pulled) == 0) {
		segmentDuration: *"2s" | #Duration
	}

	// frameRate is the video frame rate the channel's grid counts in, as an exact
	// ratio: "25", "50", "30000/1001". It is optional, and declaring it is what
	// lets a channel be on air before its first ingest (GEN-5).
	//
	// A channel that is receiving media reads it too: the grid is built with the
	// declared rate, so the channel locks its rate on its first frame, and a
	// stream whose own frame steps contradict it is logged once and the
	// declaration is kept. Codec and resolution are discovered — a Configuration
	// is what the stream said it was — and this is what a channel synthesises a
	// Configuration from while there is no stream to ask: the first real media
	// either matches what was synthesised, and is adopted with no boundary at
	// all, or does not, and opens a new Configuration through the ordinary path.
	//
	// It belongs to the channel rather than to a track because the grid does: one
	// Configuration has one frame rate, and a per-rendition spelling would be N
	// answers to a question that has one.
	//
	// Declaring the format is all or nothing, and the loader says so. A channel
	// that states a rate and leaves a rendition's resolution undeclared has
	// described most of a format, which is not something to go on air with; a
	// channel that declares none of it keeps today's contract exactly — the start
	// deadline fails it by name rather than going on air with a ladder nobody
	// declared. That is the whole distinction between a channel that may
	// synthesise its ladder and one that must still fail loudly, and it is
	// written in the document rather than inferred from behaviour.
	//
	// The pattern is the whole of its shape here; its floor, 20 fps, and the int64
	// bound on each number are the loader's (checkFrameRate, #1623, #1738), since
	// a ratio string has no order or width in CUE.
	frameRate?: string & =~"^[1-9][0-9]*(/[1-9][0-9]*)?$"

	// chunkDuration is the CMAF chunk target: one moof plus mdat per chunk
	// (PKG-2). It is delivery-only — each chunk becomes readable at the live edge
	// the moment it is appended, and the store coalesces the chunks into one
	// stored fragment when the segment completes — so this is the edge-freshness
	// knob even before low-latency manifests exist.
	chunkDuration: *"500ms" | #Duration

	// window is the depth the node keeps (the RAM ring alone, or the segdir with a
	// hot tail), and the most any manifest may advertise: DASH's
	// timeShiftBufferDepth is this value, and the HLS media and I-frame playlists
	// list hlsWindow of it (#1018). It sizes the RAM ring, so an operator sizes
	// nothing else — ring size and spill retention are derivable, and three
	// numbers to keep mutually consistent by hand is two too many.
	//
	// It spans three target durations (T, segmentDuration rounded to the second)
	// in whole segments plus two, and the loader refuses less (#514, #523, #607,
	// #662): RFC 8216 §6.2.2 forbids a live playlist shorter than 3T, a playlist
	// lists whole segments, and its newest is the last packaged, up to two behind
	// the clock while the packager waits for it. The bound is (ceil(3T/d) + 2)·d:
	// "2s" needs "10s", "2.002s" needs "10.01s", and a window below it that loaded
	// before #662 is refused (timing.MinimumWindow).
	//
	// With thumbnails on, the image playlist lists whole sheets of the window, so
	// the same bound holds on the sheet's span S (3k·d) and its rounded target T:
	// ceil(3T/S)·S plus two segments, "94s" at "2s" and "121.6s" at "3.2s", and the
	// loader refuses less (#1162, timing.MinimumThumbnailWindow). Unset on such a
	// channel or template, window is that minimum, not "60s": the loader writes it
	// before this default applies, and /api/config shows it.
	//
	// Unset on a node running with a disk tier (node.segdir), window is "4h"
	// (#1523): the segdir holds the depth and RAM keeps only its hot tail, so an
	// hourly programme stays playable from its start. The tier that decides is the
	// one the node opened at start, since node.segdir takes effect only on restart:
	// a reload that adds a segdir leaves an unset window at "60s" until then, and
	// /api/config shows "60s" meanwhile. Size segdirQuota for it (the node warns
	// when the quota cannot hold the window, and never refuses).
	window: *"60s" | #Duration

	// hlsWindow is how much of window the HLS media and I-frame playlists list,
	// and the multivariant playlist's view of them (#1018): the segments in the
	// playlist, where window is the segments kept. A segment older than it but
	// inside window is still served by its URL. The image playlist is not capped
	// and lists the whole window, since a thumbnail sheet spans about 30 s and a
	// shorter list would hold one sheet or none.
	//
	// Unset, it is 15 × segmentDuration, clamped to window: "30s" at "2s",
	// "48s" at "3.2s". It is optional with no default here because that figure
	// is computed from two other fields; /api/config shows it only when it is
	// written. An explicit value is refused below window's own bound, (ceil(3T/d)
	// + 2)·d, and above window.
	hlsWindow?: #Duration

	// presentationDelay is the @suggestedPresentationDelay of the channel's DASH
	// documents: how far behind the live edge a player is told to sit. Unset, it
	// is derived: 2·d, plus the playlists' target duration T on an
	// hls-program-date-time channel (10.4 s on SVT's 3.2 s segments under a 4 s
	// T; ADR-0015's 2026-10-31 amendment). Like window, a reload applies it to
	// the next manifest without a restart, but a player fixes its delay when it
	// loads, so only a player that loads after the edit sits at the new one. It
	// is refused below 2·d, where a $Number$ client would ask for positions not
	// yet closed, and above window less one segmentDuration, since a $Number$
	// document's timeShiftBufferDepth is window cut down to whole segments.
	presentationDelay?: #Duration

	// thumbnails opts the channel into PKG-12's tiled-JPEG image track (ADR-0010):
	// thumbnails decoded from the channel's video IDRs and published beside its
	// renditions for scrub-bar preview. It is off by default because the decode is
	// a per-channel cost the node prices on admission, and a channel nobody scrubs
	// should not pay it.
	//
	// It is not refused on any codec, because the loader cannot see one: codec is
	// discovered (#Track.codec). What a channel whose video has no in-process
	// decoder (AV1, ADR-0014) does with it is decided where its Configuration
	// opens (#481), not here.
	//
	// Editing it is a restart, the default for a channel field.
	thumbnails: *false | bool

	// startPolicy is what to do when a declared track's input never arrives at
	// channel start. strict rejects the channel naming the track, because the most
	// common cause at start is a config error — a typo'd group, a wrong port — and
	// surfacing that beats going on air with a silently thinner ladder.
	//
	// Mid-stream behaviour is not configurable: a track lost while running always
	// continues degraded on the rest (ADR-0012).
	startPolicy: *"strict" | "degraded"

	// periodPolicy is where a DASH MPD starts a Period. configuration is one
	// Period per Configuration (PKG-14's single-period default); interval is one
	// per Interval, so a re-anchor opens a Period of its own (DEMUX-10's "DASH
	// new Period"). It is live: the writer records the policy in force on each
	// Interval as it opens, so an edit applies from the next Interval and never
	// re-splits a published Period. HLS is unaffected. A policy rather than a
	// switch, so later Period rules can be added as values.
	periodPolicy: *"configuration" | "interval"

	// anchorSource is how the channel establishes its PTS-to-grid map (ADR-0002).
	// The full hierarchy ships as vocabulary so a later source needs no schema
	// change. This build implements arrival-time, cmaf-ingest-tfdt and
	// hls-program-date-time (config.SupportedAnchorSources); declaring another is
	// a validation error rather than a silent fallback.
	anchorSource: *"arrival-time" | "cmaf-ingest-tfdt" | "hls-program-date-time" | "temi" | "smpte-timecode" | "coordinated-external"

	// carriage is where the channel's video parameter sets travel, and it is
	// PKG-1's codec-choice policy as one word per channel rather than as a
	// build-wide preference.
	//
	// "out-of-band" writes avc1 and hvc1: the sets live in the avcC and hvcC of
	// the sample entry, out of the sample band, and never between the access
	// units. It is the default because it is the encrypted/FairPlay/Safari path
	// PKG-1 requires — those players read the decoder configuration and some of
	// them read nothing else.
	//
	// "inband" writes avc3 and hev1 with no parameter sets required in the
	// decoder configuration: the sets ride in every sync sample instead, so an
	// encoder that re-emits SPS/PPS on a bitrate adjustment costs no new
	// Configuration when nothing init-defining changed (TIME-6,
	// m3-contribution AD-8). It is the resilient-live path, for contribution
	// feeds from publishers that restate their parameter sets.
	//
	// The rule this schema cannot yet enforce: "inband" must be refused for a
	// channel that encrypts its content, because that is exactly the path
	// PKG-1 reserves avc1/hvc1 for. There is no encryption field in this
	// configuration to key the refusal on — SRT's passphrase is a door's
	// encryption and not the content's — so the rule is stated here and the
	// loader refusal is owed to the DRM epic, which is the milestone that
	// introduces the field it has to read.
	carriage: *"out-of-band" | "inband"

	// filler is the always-on-channel policy (GEN-7, GEN-1, GEN-8): how long a
	// track may be silent before slate stands in for it, what that slate looks
	// like, and what the packager does with a GOP that arrived broken.
	//
	// There is no on/off switch, and its absence is the decision. A channel whose
	// input stops has to publish *something* on the next grid boundary — the
	// alternative is a manifest that stops advancing, which every player treats as
	// a stall rather than as a signal. So the question is never whether to fill,
	// only what the fill looks like and how long the channel waits first. An
	// operator who wants no slate configures a long lossTimeout; an operator who
	// wants the channel to give up configures maxDuration.
	//
	// The block is defaulted whole, so examples/single-track.cue keeps validating
	// with no edits and gets the behaviour a broadcast channel wants.
	filler: #Filler & {
		// The grid is passed in rather than reached for, because lossTimeout's
		// default is a multiple of it — see #Filler._grid. A grid the source
		// has not stated yet passes none.
		if segmentDuration != _|_ {
			_grid: segmentDuration
		}
	}

	// switchBack is what the redundancy arbiter does once a failed active input
	// is healthy again (ING-13, m3-contribution AD-5). "manual" stays on the
	// standby until an operator restarts the channel, which is what an operator
	// who wants to look at the failed leg before trusting it again wants. No
	// endpoint or field moves a running channel back: a DELETE then PUT of the
	// channel, an edit to any of its fields but the live ones (window, hlsWindow,
	// presentationDelay, periodPolicy, schedule; on an hls-pull channel a window
	// edit is not live, it stops the channel until its first read applies), or a
	// node restart builds the group again on the active. "preferred" returns to the active as soon
	// as it has been healthy for the filler hysteresis window.
	//
	// Under either policy a standby that has never delivered is never switched
	// to, and at the channel's start the active gets one filler.lossTimeout
	// (#554, #599): until it has delivered once, a standby takes the channel
	// only after it has delivered for that long with the active silent,
	// counted from the later of the channel's start and the standby's first
	// unit. A standby up first does not take the channel while the active is
	// still starting, and a channel started while its active is down comes up
	// on its standby about one lossTimeout after the standby's first unit.
	//
	// The window is filler.hysteresis and not a knob of its own. It is already
	// "how long real media must be sustained before a recovery is believed" and
	// "the minimum spacing between one subject's transitions", in both
	// directions, and a switch-back is exactly that question asked about an
	// input instead of a track — so a second threshold would be a second
	// answer, and an operator would have to know which of them held a given
	// return (internal/loss, Settled).
	//
	// The default is "manual" for the reason republish's is "refuse": a
	// failover has already moved an audience once, and moving it back
	// unattended on the strength of a threshold is the flapping the hysteresis
	// exists to prevent, one level up.
	switchBack: *"manual" | "preferred"

	// schedule is where the channel's planned Programmes come from (DEMUX-12):
	// one source and no fallback chain. Absent, the node generates an hourly
	// schedule, one Programme per UTC hour titled "<channel> HH:00", so every
	// channel has one. It is a live field, as window is (on an hls-pull channel a
	// window edit stops the channel for a new first read, a schedule edit does
	// not): editing, adding or removing it restarts nothing, and the running channel reads the new
	// source within one poll (decision, user, 2026-10-27, #1423).
	schedule?: #Schedule

	// Positivity of the durations above, and the relation between chunkDuration
	// and segmentDuration — a chunk target longer than a segment can never be
	// met, because the segment closes first — are checked by the loader rather
	// than asserted here: CUE cannot compare duration strings without a hidden
	// assertion whose failure names the assertion instead of the field, and the
	// loader can say both things in the operator's words.
}

// #Schedule is a channel's planned-schedule source. XMLTV is the only kind, so
// it is required: a block that names no source is a typo, not the hourly default.
#Schedule: {
	xmltv: #XMLTVSchedule
}

// #XMLTVSchedule is an XMLTV file the operator's converter keeps rewritten. The
// node re-reads it when its modification time changes, polled every 30 s, and a
// read that fails or does not parse keeps the schedule it last read.
#XMLTVSchedule: {
	// file is absolute for #SecretRef's reason: a relative path resolves against
	// whatever directory the process happened to be started in. A file that does
	// not exist yet is not refused: the schedule is empty until its first read.
	file: =~"^/"

	// channel is the XMLTV channel id whose <programme> entries are this
	// channel's, since one file may carry several channels.
	channel: string & !=""

	// refresh is how often the converter rewrites the file. It is required and
	// has no default: only the operator knows it, and the schedule's age is
	// judged against it. The loader refuses one that is not positive.
	refresh: #Duration
}

// #Filler is one channel's slate policy. It is a definition rather than an
// inline struct for #Input's reason — the block has a shape worth naming — and it
// takes the channel's grid as a hidden field because one of its defaults is
// derived from it.
#Filler: {
	// _grid is the channel's segmentDuration, supplied by whoever unifies this
	// definition. It is hidden, so it neither appears in the effective rendering
	// nor decodes into anything: it is a parameter, not a setting, and an operator
	// who could set it could give the timeout below a unit unrelated to the grid
	// the packager is publishing on. It is absent on the hls-program-date-time
	// anchor until the first playlist read states the grid, and lossTimeout has
	// no default until then.
	_grid?: #Duration

	// lossTimeout is how long a track may deliver nothing before the channel fills
	// it (GEN-7). It is per track and not per channel: video present with audio
	// gone fills audio only, and the channel reports DEGRADED rather than FILLER.
	//
	// The default is two of *this channel's* segments rather than a number of
	// seconds. One missed segment is a late arrival — reordering, a slow encoder,
	// a burst absorbed by the ingest buffer — and two is an input that is not
	// coming; that judgement is only meaningful in units of the grid, so a
	// hardcoded "4s" would give a 6 s channel a timeout shorter than a single
	// segment and declare loss during every normal segment's assembly.
	//
	// CUE parses duration strings and neither multiplies nor formats them, so the
	// derivation is spelt out: parse the grid to nanoseconds, double it, and
	// render it back in the largest unit that divides it exactly. The rendering
	// step is what earns its keep — the two shorter spellings CUE admits are the
	// grid concatenated with itself ("2s2s", which Go's ParseDuration reads as 4s)
	// and a raw nanosecond count ("4000000000ns"), and both of those reach an
	// operator through the effective rendering and GET /api/config looking like a
	// bug. Any concrete value an operator writes replaces the whole derivation.
	lossTimeout?: #Duration
	if _grid != _|_ {
		_twiceTheGrid: time.ParseDuration(_grid) * 2
		lossTimeout: *[
			if mod(_twiceTheGrid, 1_000_000_000) == 0 {"\(div(_twiceTheGrid, 1_000_000_000))s"},
			if mod(_twiceTheGrid, 1_000_000) == 0 {"\(div(_twiceTheGrid, 1_000_000))ms"},
			"\(_twiceTheGrid)ns",
		][0] | #Duration
	}

	// hysteresis is how long a recovered track must keep delivering before the
	// fill ends (GEN-7's debounce), and the minimum spacing between one track's
	// transitions in either direction. Without it a source that drops one segment
	// in three flaps the channel between live and filler at the rate of the fault,
	// and every transition is a timeline event, a metric edge and — for players
	// that resynchronise on one — a visible glitch.
	//
	// The rule is that real media must have flowed for the whole window: the run
	// is measured from the first unit stamped after it last broke — a frame the
	// demux was holding when the input died, flushed at the resume with its
	// pre-cut stamp, does not start it (#72) — and it is broken by any silence
	// presence would report on a live track (d minus the poll interval), not only
	// by a gap that has reached lossTimeout (#71). A return shorter than the
	// window followed by silence therefore never ends the fill, whatever the gap
	// between the two thresholds. Five seconds is longer than any grid this
	// schema's defaults produce, so a recovery survives at least one full segment
	// before it is believed.
	//
	// Zero is legal and means no debounce: the fill ends on the first real unit.
	// It is a test-shaped value rather than an operational one, so it is permitted
	// rather than defaulted.
	hysteresis: *"5s" | #Duration

	// maxDuration is how long a channel may stay on filler before it is declared
	// dead and alarms (GEN-7, MON-11). Zero — the default — means never: a channel
	// whose input is gone for a week keeps publishing slate, which is what a
	// 24/7 FAST channel is for and what an operator who did not ask for a deadline
	// gets.
	//
	// A positive value must be at least lossTimeout, checked by the loader: a
	// deadline shorter than the wait that precedes it declares the channel dead
	// before the first filler segment is published, which is not a shorter
	// deadline but a different feature nobody asked for.
	maxDuration: *"0s" | #Duration

	// appearance is what the slate looks like (GEN-1).
	appearance: #FillerAppearance

	// gopPolicy is what the packager does when a segment's GOP arrived broken —
	// a missing reference frame, a PTS gap, a truncated boundary, or a boundary
	// IDR lost so the position has no decodable head (GEN-8, #70). It is
	// deliberately not a clause of the loss detector above: this decision is made
	// at segment completion, on a channel whose input is still live, and the only
	// invariant it serves is that a segment is either valid or not published.
	//
	// short publishes what actually decodes and lets the segment be under its
	// nominal duration; pad repeats the last good frame to the boundary; splice
	// fills the remainder from the slate generator. A position with nothing
	// decodable — its head lost — is slate from its start under splice and is not
	// published under short or pad, marked missing rather than emitted corrupt.
	//
	// pad is the default because on a wall-clock grid the other reading does not
	// render (#89). Position N is [d·N, d·(N+1)) and the next position's tfdt is
	// d·(N+1) whatever this one holds, so a position covered to 0.28 s leaves a
	// 1.72 s hole in the presentation that no HLS tag states: EXTINF honest at
	// 0.28 contradicts the timeline the segments themselves are laid on, and
	// EXTINF nominal at 2.000 lies about the media (#70, #86). Apple's validator
	// names the first as a MUST 45 times in a 600 s soak and the second as a MUST
	// 126 times; DASH's $Number$ template cannot express either. The hole has to
	// be covered, and pad covers it with the picture already on screen —
	// P_Skips continuing the encoder's own frame_num, so nothing is invented but
	// the fact that it did not move.
	//
	// short is still here because GEN-8 names it, and it is still the honest
	// answer for an archive that must hold only what arrived. It is not
	// conformant on this grid, and choosing it is choosing that.
	gopPolicy: "short" | *"pad" | "splice"
}

// #FillerAppearance is the picture the slate carries. It is not a rendition of
// anything: resolution, framerate and codec all come from the live
// Configuration, so that slate and live share one init segment (GEN-4) and the
// switchover needs no player re-initialisation.
#FillerAppearance: {
	// pattern is the picture itself. bars is the SMPTE colour-bar pattern, which
	// is the broadcast convention for "this is the equipment talking, not the
	// programme"; color is a flat fill, which is what a channel that would rather
	// look off-air than faulty asks for.
	pattern: *"bars" | "color"

	// color is the fill, as a six-digit RGB hex triple. It is read only when
	// pattern is "color" and it is validated always: a colour that is a typo is a
	// typo whether or not this channel is currently showing it, and a channel that
	// switches pattern during an incident is a channel that would discover the
	// typo at the worst moment.
	//
	// The hex form is checked by the loader rather than by a regexp here, for the
	// reason the durations above are: a constraint on a field that also carries a
	// default reports a typo twice — once as a conflict with the default the
	// operator was replacing, once as the failed match — and the first of those
	// two messages points at a value nobody wrote. #Bytes and #Track.language can
	// hold their regexps because neither field has a default to conflict with.
	color: *"#000000" | string

	// overlay is the "No input HH:MM:SS" text and clock burnt into the slate
	// (GEN-1). It is on by default because the single most useful fact on a slate
	// is how long it has been up: an operator looking at a wall of monitors can
	// tell a channel that just lost its feed from one that has been down since
	// the small hours without reading a dashboard.
	//
	// It is the one part of the picture that is not a pure function of the
	// Configuration, so it takes the clock as a parameter rather than reading one
	// (AD-3) — which is what keeps a filler span regenerable byte-for-byte.
	overlay: *true | bool
}

// #ChannelTemplate is a reusable ChannelConfig that channels are built from
// (ADR-0011) — the mechanism M6's FAST templates and fleet-wide channel
// definitions reuse.
//
// A template is not itself a channel: it names no template of its own. M0
// resolves exactly one layer, and a chain would need a cycle check that no
// requirement has asked for.
#ChannelTemplate: #ChannelConfig & {
	template?: _|_
}
