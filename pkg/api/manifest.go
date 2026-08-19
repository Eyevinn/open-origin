package api

import (
	"errors"
	"fmt"
	"sync"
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

// Window is the span of channel time a manifest covers: the half-open interval
// [From, To), plus whether its presentation times are rebased to its start.
//
// Two fields carry ARC-4's four uses. A live tail leaves To zero and is rendered
// up to the view instant; a catch-up or start-over window sets both bounds;
// trim-to-program sets them to a ProgramEntry's span; and reset-to-zero adds
// RebaseToZero, which a renderer implements as presentationTimeOffset or an edit
// list. All four are manifest operations over one stored byte set — none of them
// rewrites media, which is what makes common-copy retrieval possible (ARC-5).
//
// Stability: frozen
//
// Designed against: ARC-4 (a stateless view renders (window, protocol, now) and
// must support trim-to-program and reset-to-zero as pure manifest operations),
// ARC-2 (a harvest reads whole time-partitioned ranges), ARC-5 (a recording is a
// program-scoped window over the common copy, usually rebased to zero), OUT-2
// (the live DVR window the ring bounds), AD-12 (a program boundary is a window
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
	RebaseToZero bool
}

// ManifestInput is everything a manifest is a function of. Nothing else may
// influence the bytes: a renderer reads no clock, no store, and no channel
// state, so the same input renders the same manifest in a live origin, in a
// view service, and in a golden test.
//
// NowMS is view time and is an ordinary parameter, which is the whole of NFR-5's
// separation. Production time — the grid anchoring, prft and heartbeat cadence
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
	// Intervals, filler spans, key periods, cues and programs, it knows from
	// here (ARC-3).
	Events []TimelineEvent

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
// they name it.
var renderers = struct {
	sync.RWMutex
	byProtocol map[Protocol]RendererFunc
}{byProtocol: map[Protocol]RendererFunc{}}

// RegisterRenderer registers the renderer for a protocol. Renderer packages call
// it from init, which is what lets RenderManifest stay a frozen function in a
// package that cannot import them: internal/dash, internal/hls and later
// internal/moq register themselves, and a build that does not link one simply
// does not answer for that protocol.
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

	renderers.Lock()
	defer renderers.Unlock()

	if _, exists := renderers.byProtocol[protocol]; exists {
		panic(fmt.Sprintf("api: a renderer is already registered for %s; two renderers for one "+
			"protocol means one of them silently decides a channel's bytes", protocol))
	}
	renderers.byProtocol[protocol] = render
}

// RenderManifest renders in.Protocol's manifest from in, and nothing else. It is
// the whole of ARC-3's regenerability invariant as a signature: same input, same
// bytes, whether the caller is a live channel assembling from its own state or a
// view service assembling from an archive.
//
// It returns ErrNoRenderer when nothing is registered for the protocol.
func RenderManifest(in ManifestInput) (body []byte, contentType string, err error) {
	renderers.RLock()
	render, registered := renderers.byProtocol[in.Protocol]
	renderers.RUnlock()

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
	renderers.RLock()
	defer renderers.RUnlock()

	protocols := make([]Protocol, 0, len(renderers.byProtocol))
	for protocol := range renderers.byProtocol {
		protocols = append(protocols, protocol)
	}
	return protocols
}
