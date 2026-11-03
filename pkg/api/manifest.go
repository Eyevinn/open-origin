package api

import (
	"errors"
	"fmt"
	"time"
)

// A manifest is produced two ways: live and in-process from OutputWriter.
// Manifest, and statelessly from the archive by ARC-4's view fleet. Both call
// the same pure function and differ only in how they assemble its input, so
// ARC-3's regenerability invariant — a manifest is a pure function of grid
// config, inits, timeline events and window — exists in the code as a signature
// rather than as a CI equivalence test between two renderers.
//
// Byte equality between the live tail and a catch-up window over the same
// Interval is then true by construction. The rejected alternative, an
// incremental live renderer plus a separate event-driven view renderer
// reconciled by a test, downgrades the invariant to a checked property — and
// the check is exactly the one that lapses when the live path grows a
// low-latency attribute the view path does not know about.
//
// Rendering cost is not a concern at this scale: a channel's timeline is a few
// rows per day (ADR-0004), and a memoized assembler is an internal optimization
// that never touches this contract.

// ErrNoRenderer reports that no renderer is registered for a protocol. It is a
// sentinel because the caller's response is categorical: an unregistered
// protocol is a build that did not link the renderer, not a request to retry or
// a channel to mark unhealthy.
var ErrNoRenderer = errors.New("api: no manifest renderer is registered for this protocol")

// ErrNothingListed reports that a renderer has no document to give, because its
// Configuration is open but nothing in it is complete that the protocol could
// list. It is a sentinel because the caller's response is categorical: the same
// "not yet" a channel with no Configuration open gets, not a projection failure
// (#322).
var ErrNothingListed = errors.New("api: nothing is complete yet that this manifest could list")

// Window is the span of channel time a manifest covers: the half-open interval
// [From, To), plus whether its presentation times are rebased to its start.
//
// Two fields carry ARC-4's four uses. A live tail leaves To zero and is rendered
// up to the view instant; a catch-up or start-over window sets both bounds;
// trim-to-programme sets them to a ProgrammeEntry's span; and reset-to-zero adds
// RebaseToZero, which a renderer implements as presentationTimeOffset or an edit
// list. All four are manifest operations over one stored byte set — none of them
// rewrites media, which is what makes common-copy retrieval possible (ARC-5),
// with one exception: a programme path serves its last position cut at the
// programme's end (ADR-0016).
//
// Stability: frozen
//
// Designed against: ARC-4 (a stateless view renders (window, protocol, now) and
// must support trim-to-programme and reset-to-zero as pure manifest operations),
// ARC-2 (a harvest reads whole time-partitioned ranges), ARC-5 (a recording is a
// programme-scoped window over the common copy, usually rebased to zero), OUT-2
// (the live DVR window the ring bounds), AD-12 (a programme boundary is a window
// edge).
type Window struct {
	// From is the first instant the manifest covers.
	From time.Time

	// To is the first instant it does not. Zero means the live edge: the
	// manifest is a live tail ending at the view instant, so a live request needs
	// no clock reading of its own to state its upper bound.
	To time.Time

	// RebaseToZero renders presentation times relative to From rather than to
	// the grid's availability start — the reset-to-zero of ARC-4, expressed as
	// presentationTimeOffset or an edit list by the renderer that needs it.
	//
	// A DASH document whose To is set is rebased to zero whatever this says
	// (decision, user 2026-11-02, #1502): once To has passed it turns static at
	// the same URL, a static MPD's timeline runs from zero, and the start-over
	// document it replaces must already state the same Periods. HLS, which
	// carries no presentation offset, ignores it (#1501).
	RebaseToZero bool
}

// ManifestInput is everything a manifest is a function of. Nothing else may
// influence the bytes: a renderer reads no clock, no store, and no channel
// state, so the same input renders the same manifest in a live origin, in a
// view service, and in a golden test.
//
// NowMS is view time and is an ordinary parameter, which is the whole of NFR-5's
// separation. Production time — the grid anchoring and heartbeat cadence
// a channel runs on — is constructor-injected into the pipeline as a
// timing.Clock and never appears here. A request can therefore say what a
// manifest should look like at an instant without being able to move the
// channel's grid, because there is no field through which a clock could travel.
//
// Neither this struct nor Window carries JSON tags: they are an argument list
// rather than a wire type. Events is a sealed interface, so only MarshalEvent
// can encode one, and a view service assembling this from stored rows builds it
// from UnmarshalEvent rather than from a decoded ManifestInput.
//
// Events is the source of every *boundary*, and PackagedThrough is the source of
// the one fact the log deliberately does not carry — which positions actually
// exist. The two are separate because they have different rates: a boundary is an
// exception a few times a day (ADR-0004), and production is once per segment per
// track. See PackagedThrough for why a log plus a checkpoint is the shape rather
// than a longer log.
//
// PackagedThrough and RetainedFrom are the two ends of the same claim: the
// newest position a track has produced and the oldest one it can still serve.
// Between them is what a client may fetch and get bytes for, and the window an
// operator configured is narrowed to that rather than asserted over it. The
// first is published by the leader because HA-4 makes it a shared fact; the
// second is read from the local tiers because it is not one. Both are absent
// per track when nobody is claiming, and both fall back to the predictive
// window when they are.
//
// MeasuredPeak and MeasuredAverage are a third pair of the same kind, and about
// bytes rather than about positions: what a track's segments actually weigh.
// They are here for the same rate reason — a segment's size is a per-segment
// fact — and they are published rather than derived for the same HA-4 reason.
// A renderer that has them states a bitrate the stream can be held to; a
// renderer that does not states the operator's declaration, which is every
// golden in this tree.
//
// Stability: frozen
//
// Designed against: ARC-3 (a manifest is a pure function of grid config, inits,
// timeline events and interval — this struct is that argument list), ARC-4 (the
// stateless view signature (mediaRef, window, protocol, now), so the in-process
// and external renderers are one function), OUT-6 (?nowMS determinism), NFR-5
// (injectable time with no hidden clock), OUT-1 (DASH and HLS render from one
// packaging, so protocol is an argument rather than a renderer's identity),
// MEDIA-4 (the Configuration whose grid and inits these are), HA-4 (two nodes
// given the same input must produce the same bytes).
type ManifestInput struct {
	// Grid is the Configuration's wall-clock grid: the arithmetic every segment
	// URL in the manifest is derived from.
	Grid GridConfig

	// Inits describes each track well enough to render its AdaptationSet or
	// rendition group. It is a map because a renderer addresses tracks by name;
	// a renderer that emits them must order them itself — by TrackID — since map
	// order is not stable and HA-4 requires the bytes to be.
	Inits map[TrackID]InitRef

	// Events are the timeline events covering Window, in ascending At order.
	// They are the only source of boundaries: what a renderer knows about
	// Intervals, filler spans, key periods, cues and programmes, it knows from
	// here (ARC-3).
	Events []TimelineEvent

	// PackagedThrough is the newest grid position each track's packaging has
	// reached: a segment that is complete, or one currently being written and
	// therefore already readable at the live edge (OUT-7). A renderer that
	// enumerates segments — an HLS media playlist, a DASH SegmentTimeline —
	// must not advertise a position past its track's entry as an ordinary
	// segment, because nothing has begun writing those bytes.
	//
	// "Reached" rather than "completed" is load-bearing, and the difference is
	// one whole segment of live latency. ADR-0002 snaps the anchor down to a
	// grid boundary, so a segment's units finish arriving up to a whole d after
	// its nominal wall-clock end — 1.02 s into each 2 s cell, measured on the
	// baseline feed. A watermark counting only completions would sit one
	// position behind the predictive edge for that fraction of every cell,
	// which is the "drop the upper bound by one d" cost this design exists to
	// avoid, arriving indirectly and varying with wherever the anchor snapped.
	// An open segment is the right answer to the question a renderer is really
	// asking — whether a client gets bytes or a 404 — because the origin serves
	// it growing and blocks until it completes.
	//
	// It is here rather than in Events because of a rate mismatch that has no
	// other resolution. A renderer decides what to list from the grid and the
	// view instant, which makes listing *predictive*: position N is listed once
	// d·(N+1) has passed. The packager's deadline backstop is *reactive*: it
	// cannot call N missing until d·(N+1) plus a grace, or a merely late segment
	// gets marked. Between those two instants N is advertised, absent and
	// silent, and a client at the live edge lands there whenever it refreshes
	// into it — a bare 404, which hls.js escalates to a fatal error on a
	// rendition with no alternate, exactly as it does not for one carrying
	// EXT-X-GAP. Closing that window needs positive evidence that a position was
	// begun, and evidence stale by more than one d spends live latency instead —
	// so the fact has to move at the segment rate, which is the one rate
	// ADR-0004 forbids the timeline to carry ("a few rows per channel per day,
	// never per-segment").
	//
	// So it is a checkpoint beside the log rather than more log: a bounded,
	// monotonic integer per track that the leader publishes under the same
	// fenced WriteScope its appends carry, and that a follower or a view service
	// reads rather than derives. The log stays append-only and small, HA-4 still
	// holds because both nodes read one published number, and ARC-3 still holds
	// because this is an argument to the renderer and not a store lookup inside
	// it. The rejected alternatives all spend something the milestone promises:
	// dropping the window's upper bound by one d costs every client a segment of
	// latency always, shortening the grace shrinks the race without closing it
	// and buys false marks, and a row per segment is 43,200 a day per track at
	// the default d.
	//
	// One failure it does not close, deliberately: a segment that was begun and
	// then refused by the archive is inside the watermark, so that one position
	// is still listed bare until the deadline marks it. It is one segment wide
	// rather than open-ended, because the watermark does not advance past a
	// refusal — closing it entirely means the packager recording a span when it
	// abandons, which is a change on the write side rather than here.
	//
	// A track with no entry is a track with no evidence, and a renderer falls
	// back to the predictive edge for it — which is what a golden test, an
	// external adapter compiled before this field existed, and a view with no
	// checkpoint all get. It is not "reached nothing": a live writer publishes
	// a position before the Configuration's first from the moment it opens, so
	// absence means nobody is claiming, never that nothing exists.
	PackagedThrough map[TrackID]int64

	// ResolvedThrough is the newest grid position the packager's backstop has
	// ruled missing, at least the watermark's seed, per Configuration and track:
	// Timeline.PublishResolved's checkpoint. Positions produced are
	// PackagedThrough's, and the newer of the two is what is closed. Only an
	// hls-program-date-time channel publishes it. Its positions are ruled on
	// the origin's live edge, which runs behind the wall clock by a lag that
	// varies, so a span still open is extended to what was ruled rather than to
	// a frontier computed from NowMS, and a mark is never listed early and then
	// taken back (#21, #1343).
	//
	// It is keyed by Configuration, as RetainedFromByConfig is, because a
	// span's own namespace is what a ruling is about. A track with no entry
	// falls back to the frontier on NowMS, which is every other anchor, every
	// golden and every adapter compiled before this field existed.
	ResolvedThrough map[ConfigID]map[TrackID]int64

	// PresentationDelay is what a DASH document adds to its 2·d
	// @suggestedPresentationDelay: a channel's written presentationDelay less
	// 2·d, or else on an hls-program-date-time channel the largest
	// EXT-X-TARGETDURATION T its playlists list, zero until one is listed.
	// Neither is a lag: it does not follow how far behind the channel runs
	// (ADR-0015). Zero, every other channel's, leaves 2·d.
	PresentationDelay time.Duration

	// RetainedFrom is the oldest grid position each track's bytes are still
	// retrievable from: the floor of the advertised window, where
	// PackagedThrough is its ceiling. A renderer must not advertise a position
	// below its track's entry, because a node that has let those bytes go
	// answers 404 for them.
	//
	// It exists because window is what an operator *asks* for and not what a
	// node can serve. The two came apart the moment segments started living
	// somewhere other than RAM: a spill volume that fills refuses whichever
	// pack is open, so a partition's worth of positions stops being reachable
	// once the hot tail passes them while the manifest goes on listing them
	// (see internal/store's Decision 14). Measured on a real feed, a quota at
	// 20% of the projected window put 30 of 59 advertised positions on bare
	// 404s in steady state, with the channel running, the quota honoured to the
	// byte, every refusal counted, and not one warning in the log. Those are
	// the same bare 404s inside the window that PackagedThrough exists to close
	// at the head of it, arriving at the tail by a different road.
	//
	// It is a floor and not a length, so a renderer intersects rather than
	// replaces: the advertised span is the operator's window narrowed by what
	// is held, never widened past it. A manifest that offered more depth
	// because a node happened to hold more would be answering a question the
	// operator did not ask.
	//
	// It is node-local, and that is what makes it different in kind from
	// PackagedThrough beside it. A watermark is published by the leader and
	// read by everyone, because HA-4 forbids two nodes rendering one instant to
	// disagree about which positions exist. Retention is a fact about *this*
	// node's tiers — two nodes have two rings and two volumes and genuinely
	// different depths — so it is read from the local store rather than from
	// the log, and a node with less says less. HA-4 still holds where it is
	// about the same bytes: two nodes holding the same segments compute the
	// same floor.
	//
	// It is per track for the same reason the watermark is: a full volume
	// refuses whichever pack happened to be open, which is one track's
	// partition and not the channel's.
	//
	// A track with no entry is a track nobody is claiming anything about, and a
	// renderer falls back to the window it was given — which is what a golden
	// test, an adapter compiled before this field existed, a view service with
	// no local tier, and a store that evicts nothing all get. It is not
	// "retained from nothing": absence means nobody is claiming, never that the
	// node holds none of it.
	RetainedFrom map[TrackID]int64

	// RetainedFromByConfig is RetainedFrom for every Configuration a document
	// lists, keyed by ConfigID and then by track: each namespace's own floor,
	// as the store reports it per {channel, ConfigID}.
	//
	// It exists because RetainedFrom is keyed by track alone and so can only
	// describe the Configuration in force, while a document goes on listing the
	// one before it for a window after a reconfiguration. A node whose spill
	// refused packs has let that retired namespace's early positions go as well,
	// and without its own floor a renderer listed them down to the window's
	// bottom: 404s, on the one span the floor was not applied to (#723). It is
	// a second field rather than a change to the first because this struct is
	// frozen, and an additive field is the route a frozen row takes.
	//
	// A renderer raises a span's bottom by that span's own floor only where that
	// cannot empty a run between two others: an HLS media playlist on the oldest
	// run it lists, an MPD on every Period from the oldest up to the first one
	// whose namespace still holds anything, and the MPD's depth is measured from
	// that Period, the oldest its namespace still holds.
	//
	// The entry for the Configuration in force, where present, says what
	// RetainedFrom says. A Configuration or a track with no entry is one nobody
	// is claiming anything about, which is RetainedFrom's absence and has its
	// fallback.
	RetainedFromByConfig map[ConfigID]map[TrackID]int64

	// MeasuredPeak is the largest bit rate any one segment of a track has
	// actually delivered so far in this Configuration, in bits per second: the
	// segment's size in bits over its EXTINF duration, which is the arithmetic
	// HLS defines BANDWIDTH by and the arithmetic mediastreamvalidator checks it
	// with.
	//
	// A renderer states max(InitRef.Bandwidth, this) and never one of them
	// alone. The declaration is the only answer that exists before a segment
	// does, and a manifest is served for channels that are not running at all —
	// the origin is a stateless projection — so measurement alone would leave a
	// cold ladder with no bitrates and a one-segment-old ladder with the
	// bitrate of one quiet scene, which every client would then pick and stall
	// on. The measurement alone is also wrong in the other direction for an
	// operator who left headroom on purpose. The larger of the two is the only
	// combination that is safe from the first byte: under-declaring stalls a
	// player, over-declaring costs it a rung of the ladder.
	//
	// It never falls, and that is a decision rather than an artifact. Three
	// things make a monotonic peak the right shape and a window-scoped one
	// wrong:
	//
	//   - A peak over the advertised window is a function of the *request*, and
	//     retention is node-local — two nodes with different depths would state
	//     different BANDWIDTHs for one instant, which is precisely what HA-4
	//     forbids. A peak over the Configuration is published by the leader and
	//     read by everyone, exactly as PackagedThrough is.
	//   - A window-scoped peak is not a checkpoint. It needs the per-segment
	//     size series, which is the per-segment rate the log-plus-checkpoint
	//     shape exists to keep out of the log, and it would have to reach a
	//     renderer as an unbounded map to be intersected here. Monotonic keeps
	//     it one integer per track for as long as the Configuration lives.
	//   - A multivariant playlist is fetched once by most clients and cached, so
	//     a number that could fall later is a number nobody re-reads. The value
	//     of falling is near zero; the cost of ever being too low is a stall.
	//
	// What that costs is real and is paid for rather than denied: one spike
	// inflates the declaration for the life of the Configuration, and an
	// inflated BANDWIDTH makes a client pick a lower rendition than it could
	// afford. Two things bound it. The scope is the Configuration, not the
	// process — a reconfiguration mints a new ConfigID and the peak starts
	// again, so a re-encoded ladder does not inherit the old feed's spike. And
	// MeasuredAverage below is what a client should plan with, which is why it
	// is emitted rather than left as an optional extra.
	//
	// A track with no entry is a track nobody has measured, and a renderer
	// states the declaration — which is what a golden test, an adapter compiled
	// before this field existed, a view service over an archive, and a channel
	// that has not produced a segment yet all get. It is not "measured zero".
	MeasuredPeak map[TrackID]int

	// MeasuredAverage is a track's mean segment bit rate over this
	// Configuration so far, in bits per second, and it is HLS's
	// AVERAGE-BANDWIDTH. Apple's authoring specification asks a variant to carry
	// it and its own report reads it back.
	//
	// It is emitted because the measurement is being taken anyway and because it
	// is the counterweight that makes a monotonic MeasuredPeak affordable. A
	// well-behaved client plans on the average and keeps the peak as the safety
	// check, so one spike costs a rung only for clients that read the peak
	// alone. Publishing the peak without the average would be choosing the
	// pessimistic number and then hiding the honest one.
	//
	// It is not derived from a declaration when nobody measured. A declared
	// bitrate is an encoder target, not an average, and stating it as one would
	// be inventing a fact to fill an optional attribute — the same mistake
	// LANGUAGE="und" was. So an unmeasured track carries no AVERAGE-BANDWIDTH,
	// and a variant emits one only when every track it is assembled from has
	// been measured.
	//
	// AVERAGE-BANDWIDTH must never exceed BANDWIDTH, and it cannot: the mean of
	// a track's segments is at most its peak, which is at most the figure the
	// renderer states. That holds per track and therefore across the sum a
	// variant is.
	//
	// DASH has no counterpart. A Representation carries @bandwidth and nothing
	// else about rate, so this is HLS-only — which does not break the rule that
	// the two protocols state one bitrate per track, because that rule is about
	// the number they both have.
	MeasuredAverage map[TrackID]int

	// Window is the span to render and how to rebase it.
	Window Window

	// Protocol selects the renderer.
	Protocol Protocol

	// NowMS is view time: Unix milliseconds naming the instant the manifest
	// should describe. A handler reads it from ?nowMS or from its own clock
	// (OUT-6); nothing below the handler learns that request time exists.
	NowMS int64
}

// RendererFunc renders one protocol. It is a function rather than an interface
// because a renderer has exactly one operation and no state worth holding — the
// state is the input.
//
// Stability: frozen
//
// Designed against: ARC-4 (the stateless view function), OUT-4 (the writer
// abstracts DASH, HLS and later MoQ), OUT-1 (one packaging, several protocols),
// MOQ-1 (a catalog joins the set as another registration).
type RendererFunc func(in ManifestInput) (body []byte, contentType string, err error)

// renderers is the protocol-to-renderer registry. It is package state because
// registration happens at init from packages this one must not import — the
// stdlib-only rule means pkg/api cannot name internal/dash or internal/hls, so
// they name it. Registration is init-only, so after package initialization the
// map is read-only and needs no lock.
var renderers = map[Protocol]RendererFunc{}

// RegisterRenderer registers the renderer for a protocol. Renderer packages call
// it from init, which is what lets RenderManifest stay a frozen function in a
// package that cannot import them: internal/dash and internal/hls register
// themselves, and a build that does not link one simply does not answer for
// that protocol.
//
// It panics on a duplicate or empty registration. Both are programming errors
// visible at process start, and the alternative — last registration wins — would
// mean two renderers silently disagreeing about a channel's bytes, which is the
// one failure HA-4 cannot tolerate and the hardest to see in a log.
func RegisterRenderer(protocol Protocol, render RendererFunc) {
	if protocol == "" {
		panic("api: a renderer must be registered for a named protocol")
	}
	if render == nil {
		panic(fmt.Sprintf("api: the renderer registered for %s is nil", protocol))
	}

	if _, exists := renderers[protocol]; exists {
		panic(fmt.Sprintf("api: a renderer is already registered for %s; two renderers for one "+
			"protocol means one of them silently decides a channel's bytes", protocol))
	}
	renderers[protocol] = render
}

// RenderManifest renders in.Protocol's manifest from in, and nothing else. It is
// the whole of ARC-3's regenerability invariant as a signature: same input, same
// bytes, whether the caller is a live channel assembling from its own state or a
// view service assembling from an archive.
//
// It returns ErrNoRenderer when nothing is registered for the protocol.
func RenderManifest(in ManifestInput) (body []byte, contentType string, err error) {
	render, registered := renderers[in.Protocol]
	if !registered {
		return nil, "", fmt.Errorf("api: rendering %q: %w", in.Protocol, ErrNoRenderer)
	}
	return render(in)
}

// RegisteredProtocols reports the protocols a renderer is registered for, in no
// particular order. It exists for the control surface and for tests: "which
// protocols does this build answer for" is a question about the binary, and
// answering it by reading the registry beats maintaining a second list.
func RegisteredProtocols() []Protocol {
	protocols := make([]Protocol, 0, len(renderers))
	for protocol := range renderers {
		protocols = append(protocols, protocol)
	}
	return protocols
}
