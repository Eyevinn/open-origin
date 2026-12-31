package output

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Eyevinn/open-origin/internal/iframe"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The origin is a stateless projection. ARC-3 fixes the read side by invariant — a
// manifest is a pure function of (grid config, init segments, timeline events,
// interval), which is precisely api.ManifestInput — so this handler resolves a
// request against the store and the timeline and renders. It never reaches into
// the hub for a live writer.
//
// Three things follow, and each one is a property an operator notices. A view-role
// node serves identical bytes with no channels running at all (ADR-0013). A
// manifest stays available across a channel restart, which is when an operator most
// wants to look at one. And the conformance lane becomes a golden over a committed
// event log with a frozen ?nowMS: no ingest, no channel, no clock in the loop.
//
// Serving live channels from the writer and archived ones from a projection was
// rejected outright: two code paths producing one channel's bytes are two chances
// to disagree.
//
// The routes mirror the storage key, so a URL, a store key and a grid position are
// the same identifier all the way to the player:
//
//	GET /channels/{channel}/dash/manifest.mpd
//	GET /channels/{channel}/dash/timeline.mpd
//	GET /channels/{channel}/hls/index.m3u8
//	GET /channels/{channel}/hls/{track}.m3u8
//	GET /channels/{channel}/{configID}/{track}/init-{version}.mp4
//	GET /channels/{channel}/{configID}/{track}/{number}.m4s
//	GET /channels/{channel}/{configID}/{track}/time/{time}.m4s
//	GET /channels/{channel}/{configID}/{track}/{number}.jpg
//	GET /channels/{channel}/programmes
//	GET /channels/{channel}/programmes/{from}/…
//
// The .jpg route is a thumbnail track's, and only its: a sheet is the one object
// that is not CMAF, so a thumbnail track has no init and no .m4s address, and a
// media track has no .jpg one (dev-482, ADR-0010). Its number is the sheet's and not
// a grid position, which serveSheet maps.
//
// The init and {number} routes are shared by HLS and by dash/manifest.mpd, which is
// what "one packaging, several protocols" means as a set of URLs rather than as a
// claim (OUT-1): a CDN caches each segment once however those are mixed.
//
// The time route is the one exception, and it is a deliberate cost rather than an
// oversight. dash/timeline.mpd addresses by $Time$ because $Number$ under a
// SegmentTimeline requires a client to read S@n and dash.js does not, so the
// timeline document was unplayable by the reference DASH client. It resolves to the
// same store key and streams through the same code path — the bytes cannot differ —
// but a segment fetched by both a $Number$ and a $Time$ client occupies two CDN
// entries. The shared-URL property therefore holds across protocols that address
// the same way, not across all five documents. Closing that back up means retiring
// one of the two DASH addressing modes.

// protocolHLSMedia is the registry key internal/hls registers a per-track media
// playlist under, restated here because the route table is the only thing on this
// side that needs to name it.
//
// It is restated rather than imported on purpose. This package must not import a
// renderer: api.RenderManifest's ErrNoRenderer branch is what lets a build ship
// without DASH or without HLS and answer 404 for what it does not render, and an
// import here would link both into every binary and make that branch dead. The
// origin's own test imports internal/hls and asserts the two constants are equal,
// so the restatement fails by name rather than by serving a 404 nobody expected.
const protocolHLSMedia api.Protocol = "hls-media"

// protocolDASHTimeline is the SegmentTimeline registry key internal/dash
// registers, restated for the same reason protocolHLSMedia is: this package
// must not import a renderer.
const protocolDASHTimeline api.Protocol = "dash-timeline"

// errNoSuchTrack reports that the channel's Configuration in force carries no such
// track, which is a 404 and not a 500: from the read side, a track that was never
// declared and a channel that does not exist are the same fact.
var errNoSuchTrack = errors.New("output: no such track in the configuration in force")

// errNotDeclared reports a channel the node's configuration no longer declares
// (dev-665). Its log rows outlive it, and its last Configuration still projects,
// but the store ages its namespaces on the window it ran with while the origin
// would list back by a default window, so its manifests answered segments and
// inits the store had already released. It is the same 404 as a channel with
// no Configuration in force.
var errNotDeclared = errors.New("output: the configuration does not declare this channel")

// ChannelTimeline is the read side the origin projects: one channel's events over
// a span.
//
// It is a different seam from api.Timeline on purpose, not a subset of it: the
// frozen Query has no channel scope and most event variants carry no
// ChannelID, so the scope lives with the storage layer that already records it
// (internal/timeline's QueryChannel), and the watermark and measurement below
// read state api.Timeline's write side (PublishPackaged, PublishBitrate)
// produces but never itself exposes for reading back.
//
// The second method is the log's checkpoint companion rather than more log, and
// it is on this interface rather than on an optional one it would be legal to
// omit. A composition that supplied the events and not the watermark would render
// the predictive window again — silently, and only under an outage, which is the
// one condition nothing in a test rig reproduces by accident. Making a view
// service implement two functions is the cheaper of the two costs.
type ChannelTimeline interface {
	// QueryChannel returns one channel's events in [from, to), ordered by their
	// instant. A zero upper bound means the live edge.
	QueryChannel(channel api.ChannelID, from, to time.Time) ([]api.TimelineEvent, error)

	// PackagedThrough is one Configuration's packaged-through watermarks: the
	// newest grid position each track is known to have completed. A track with
	// no entry is one nobody is claiming anything about.
	PackagedThrough(channel api.ChannelID, configID api.ConfigID) map[api.TrackID]int64

	// ResolvedThrough is one Configuration's resolved-through checkpoints: the
	// newest position each track's backstop has ruled missing.
	// Only an hls-program-date-time channel publishes them (dev-1343), and nil is
	// every other channel's.
	ResolvedThrough(channel api.ChannelID, configID api.ConfigID) map[api.TrackID]int64

	// MeasuredBitrate is one Configuration's measured segment bitrates: the peak
	// and the mean each track's segments have actually weighed, in bits per
	// second. A track with no entry is one nobody has measured, and a renderer
	// states the operator's declaration for it.
	//
	// It is on this interface beside the watermark rather than on an optional one
	// for the reason stated above, and the failure is the same shape: a
	// composition that supplied the events and not the measurement would declare
	// whatever the configuration said, silently, and only fail a conformance run
	// somebody eventually thought to make.
	//
	// Both maps come from one call because a caller that could fetch them
	// separately could fetch them a segment apart, and a peak read before an
	// average is the one combination that renders AVERAGE-BANDWIDTH above
	// BANDWIDTH.
	MeasuredBitrate(channel api.ChannelID, configID api.ConfigID) (peak, average map[api.TrackID]int)
}

// OriginOptions are the delivery origin's dependencies.
type OriginOptions struct {
	// Store is where every byte a request answers with comes from: the segments,
	// the init segments, and the retention floor that says how far back the
	// segments reach. A read at the live edge blocks and then returns growing
	// bytes, which is what makes chunked transfer of an in-progress segment
	// possible without a poll loop (OUT-3, OUT-7).
	//
	// One field for all three, because the floor has to describe the very store
	// the bytes come from: a floor resolved from any other object would advertise
	// one node's depth over another's bytes, and a second field is exactly how a
	// composition root arranges that (see api.SegmentStore.RetainedFrom).
	Store api.SegmentStore

	// Timeline is the event log the manifests are projected from.
	Timeline ChannelTimeline

	// Clock is the fallback for a request that states no view time. It is the
	// node's clock rather than a package-level reading, so a test pins view time
	// by scripting the same clock it pins production time with. It is a
	// Scheduler because a held manifest request (holdManifest) re-renders on
	// its cadence, which a test drives by advancing the same clock.
	Clock timing.Scheduler

	// Window resolves a channel's advertised live window, and NewOrigin refuses
	// a nil one: the window is the configuration's, and an origin that restated
	// a default would list back past what the store keeps for a channel whose
	// window is shorter. A lookup that answers zero names a channel the
	// configuration does not declare, and its manifests answer 404 (dev-665).
	Window func(api.ChannelID) time.Duration

	// HLSWindow resolves how much of the window a channel's HLS media and
	// I-frame playlists list, and the multivariant playlist's view of them
	// (dev-1018). Nil, or an answer of zero, means the whole window. The origin
	// takes the shorter of the two, so it never lists past what the node keeps.
	// DASH's documents and a thumbnail track's image playlist keep the window: a
	// sheet spans about 30 s, so a shorter image playlist would hold one or none.
	HLSWindow func(api.ChannelID) time.Duration

	// PresentationDelay resolves what a channel's DASH documents add to their
	// 2·d presentation delay (api.ManifestInput.PresentationDelay): a written
	// presentationDelay less 2·d, or on an hls-program-date-time channel its
	// playlists' T. Nil, or zero, leaves 2·d.
	PresentationDelay func(api.ChannelID) time.Duration

	// Next resolves the programme a channel's schedule starts next after an
	// instant, which the programme list ends with (OUT-12). Nil, or a nil
	// answer, lists none.
	Next func(api.ChannelID, time.Time) *api.ProgrammeEntry

	// Channels lists the node's channels as of an instant, which GET /channels
	// answers (OUT-13). Nil, or a nil answer, lists none.
	Channels func(time.Time) []ChannelListing

	// Slate resolves a channel's filler source: the generator a past filler
	// span is regenerated with, and the chunk cadence it was packaged at
	// (filler.go). Nil, or a nil generator, means this node regenerates
	// nothing and a filled position that has left the ring is a 404 like any
	// other position it does not hold.
	//
	// It is a lookup rather than one generator because appearance is the
	// operator's, per channel (ADR-0011), and a node serving two channels
	// whose slate differs must not answer for one with the other's picture.
	// What a composition root must hand back is the generator internal/channel
	// filled that channel with, not a second one built from the same
	// configuration: two constructions of one appearance are two places for
	// the picture to drift, and the drift would be invisible — a valid segment,
	// of the right length, showing something else.
	Slate func(api.ChannelID) SlateSource

	// Metrics turns delivery requests into MON-2's series. Nil means no request
	// metrics, which is what an httptest fixture wants.
	Metrics *monitor.Metrics

	// Version is the build every delivery answer names in its Open-Origin
	// header. Empty sends no header.
	Version string

	// Logger is where a manifest the origin could not project is named. Nil
	// discards. The origin otherwise logs nothing — a 404 is an answer and a
	// player's business — but a 500 on a manifest is the one response that
	// says the channel is dead to its whole audience, and until dev-222 it was
	// written with its reason appearing nowhere: not in the body, not in a
	// log, only as a code in the delivery counter.
	Logger *slog.Logger
}

// Origin is the public listener's handler.
type Origin struct {
	store    api.SegmentStore
	timeline ChannelTimeline
	clk      timing.Scheduler
	window   func(api.ChannelID) time.Duration
	hls      func(api.ChannelID) time.Duration
	delay    func(api.ChannelID) time.Duration
	next     func(api.ChannelID, time.Time) *api.ProgrammeEntry
	channels func(time.Time) []ChannelListing
	slate    func(api.ChannelID) SlateSource
	logger   *slog.Logger
	metrics  *monitor.Metrics

	// held is how many manifest requests are being held right now (dev-338).
	held atomic.Int64

	// complained is when each channel's manifest failure was last named, so
	// a dead channel a player polls every target duration is one line a minute
	// in the log rather than thirty (see manifestFailed).
	mu         sync.Mutex
	complained map[api.ChannelID]time.Time

	handler http.Handler
}

// NewOrigin builds the delivery routes.
//
// It returns an http.Handler and not a router a caller can add to, for the same
// reason the control handler does: SEC-1 survives because each listener is handed
// one finished handler, so putting a control route on the delivery port would have
// to be a visible act at the composition root.
// both registers one handler for GET and for HEAD.
//
// RFC 9110 §9.3.2 makes HEAD the same request minus the body, so the same
// handler answers both and nothing here branches on the method -- net/http
// discards the body a HEAD handler writes and keeps the headers, so a HEAD
// reports the Content-Length its GET would, including the compressed length
// when gzip was negotiated (OUT-11).
//
// The one place that does branch is stream, and it has to: a stored segment is
// copied from a reader that blocks until the segment is complete, so a HEAD at
// the live edge would hold a goroutine and a store reader for up to a segment
// duration writing bytes net/http then throws away. See stream.
//
// Registering both matters because the guide tells an operator to put a CDN or
// a reverse proxy in front of this origin, and both of those -- and Apple's
// validator -- issue HEAD against manifests and segments for freshness,
// revalidation and content-type probes. Answering 405 to that is a surprise
// from an origin that otherwise behaves (dev-127).
func both(r chi.Router, pattern string, h http.HandlerFunc) {
	r.Get(pattern, h)
	r.Head(pattern, h)
}

func NewOrigin(o OriginOptions) (*Origin, error) {
	if o.Store == nil || o.Timeline == nil || o.Clock == nil || o.Window == nil {
		return nil, errors.New("output: the origin needs a store, a timeline, a clock, and a window lookup")
	}

	logger := o.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	origin := &Origin{
		store:      o.Store,
		timeline:   o.Timeline,
		clk:        o.Clock,
		window:     o.Window,
		hls:        o.HLSWindow,
		delay:      o.PresentationDelay,
		next:       o.Next,
		channels:   o.Channels,
		slate:      o.Slate,
		logger:     logger,
		metrics:    o.Metrics,
		complained: make(map[api.ChannelID]time.Time),
	}

	router := chi.NewRouter()
	router.Use(anyOrigin)
	if o.Version != "" {
		router.Use(namesBuild(o.Version))
	}
	routes := func(channel chi.Router) {
		channel.Group(func(manifests chi.Router) {
			if o.Metrics != nil {
				manifests.Use(o.Metrics.Delivery(o.Clock, monitor.KindManifest, api.ProtocolDASH))
			}
			both(manifests, "/dash/manifest.mpd", origin.serveManifest(api.ProtocolDASH))
		})
		// The SegmentTimeline document is served at its own URL rather than
		// behind a query parameter, so a conformance tool addresses it
		// directly and both modes are always available to diff against each
		// other from one running channel.
		channel.Group(func(timelines chi.Router) {
			if o.Metrics != nil {
				timelines.Use(o.Metrics.Delivery(o.Clock, monitor.KindManifest, protocolDASHTimeline))
			}
			both(timelines, "/dash/timeline.mpd", origin.serveManifest(protocolDASHTimeline))
		})
		// Each document class gets its own protocol label, because "the ladder" and
		// "one rendition's window" have different request rates by construction — a
		// player fetches the multivariant playlist once and a media playlist every
		// segment — and one label over both would make the ratio unreadable (MON-2).
		channel.Group(func(multivariant chi.Router) {
			if o.Metrics != nil {
				multivariant.Use(o.Metrics.Delivery(o.Clock, monitor.KindManifest, api.ProtocolHLS))
			}
			both(multivariant, "/hls/index.m3u8", origin.serveManifest(api.ProtocolHLS))
		})
		channel.Group(func(playlists chi.Router) {
			if o.Metrics != nil {
				playlists.Use(o.Metrics.Delivery(o.Clock, monitor.KindManifest, protocolHLSMedia))
			}
			// A static path element beats a pattern in chi, so index.m3u8 above
			// wins over this route and a track named "index" would be shadowed by
			// the ladder it belongs to. That is the cost of the URL shape the
			// technical design fixed, and it is one the configuration can see: a
			// track name is an operator's choice, made once, in a file.
			both(playlists, "/hls/{track}.m3u8", origin.serveManifest(protocolHLSMedia))
		})
		channel.Group(func(inits chi.Router) {
			if o.Metrics != nil {
				inits.Use(o.Metrics.Delivery(o.Clock, monitor.KindInit, ""))
			}
			both(inits, "/{configID}/{track}/init-{version}.mp4", origin.serveInit)
		})
		channel.Group(func(media chi.Router) {
			if o.Metrics != nil {
				media.Use(o.Metrics.Delivery(o.Clock, monitor.KindMedia, ""))
			}
			// The time-addressed alias comes first because it is the more
			// specific pattern: a static "time" element cannot be a segment
			// number, so the two can never both match one path.
			both(media, "/{configID}/{track}/time/{time}.m4s", origin.serveMediaByTime)
			both(media, "/{configID}/{track}/{number}.m4s", origin.serveMedia)
		})
		channel.Group(func(sheets chi.Router) {
			if o.Metrics != nil {
				sheets.Use(o.Metrics.Delivery(o.Clock, monitor.KindImage, ""))
			}
			both(sheets, "/{configID}/{track}/{number}.jpg", origin.serveSheet)
		})
	}
	router.Route("/channels/{channel}", func(channel chi.Router) {
		routes(channel)
		// A programme's documents are the channel's route tree mounted again
		// under its start (OUT-12): every renderer writes ../{configID}/{track}/…
		// URIs, which then resolve under this prefix to the same media bytes, at
		// the cost of a second URL for them. The documents resolve the
		// programme (serveManifest), and a segment does only to stop at its end
		// (stream, programmeEnd, dev-1532); otherwise it is served as a live one is.
		channel.Route("/programmes/{from}", routes)
		channel.Group(func(list chi.Router) {
			if o.Metrics != nil {
				list.Use(o.Metrics.Delivery(o.Clock, monitor.KindProgrammes, ""))
			}
			both(list, "/programmes", origin.serveProgrammes)
		})
	})

	// The channel list is the sibling of a channel's programme list (OUT-13),
	// and like it is served with no guard: the public listener has none.
	// Nothing counts it in the delivery metrics yet (dev-2393).
	both(router, "/channels", origin.serveChannels)

	// An unmatched path and a wrong method are origin errors like any other, so
	// they go out through writeText and carry its no-store (dev-571). Every route
	// above is registered by both, so GET and HEAD are the whole Allow list.
	router.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		writeText(w, http.StatusNotFound, "no such resource\n")
	})
	router.MethodNotAllowed(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Allow", "GET, HEAD")
		writeText(w, http.StatusMethodNotAllowed, "the origin answers GET and HEAD only\n")
	})

	origin.handler = router
	return origin, nil
}

// anyOrigin lets a page on any origin read every delivery answer, refusals
// included, and the Date header dash.js reads off the UTCTiming HEAD (dev-2690):
// without it a cross-origin player falls back to the instant written in the
// manifest (internal/dash/number.go). It is set on the origin's own router, so
// the control port's /origin/* carries it too, serving the bytes the public
// listener serves any page (internal/monitor/origin.go says what its guard
// still holds). For the public listener alone, drop the router.Use and wrap
// o.Public where Bind binds "public" (listeners.go). No preflight is answered
// and nothing varies by Origin: a GET or a HEAD with no custom header is not
// preflighted.
func anyOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Expose-Headers", "Date, "+versionHeader)
		next.ServeHTTP(w, r)
	})
}

// versionHeader names the build that made a delivery answer. It is a header of
// its own and not Server, which a CDN in front often replaces with its own name.
const versionHeader = "Open-Origin"

// namesBuild sets versionHeader on every delivery answer, refusals included. It
// is on the origin's own router for anyOrigin's reason, so /origin/* on the
// control port carries it too. An answer a cache kept names the build that made
// it, not the one running now.
func namesBuild(version string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(versionHeader, version)
			next.ServeHTTP(w, r)
		})
	}
}

// ServeHTTP implements http.Handler.
func (o *Origin) ServeHTTP(w http.ResponseWriter, r *http.Request) { o.handler.ServeHTTP(w, r) }

// serveManifest renders one protocol's document for a channel.
//
// A route that carries a {track} parameter asks for that track's document alone,
// and the bridge expresses it by narrowing Inits — api.ManifestInput has no track
// field and needs none, because a media playlist for one rendition genuinely is a
// function of {grid, that track's init, events, window}. One handler serves both
// because the difference between them is one argument, and a second handler would
// be a second place the view instant is read.
func (o *Origin) serveManifest(protocol api.Protocol) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		channel := api.ChannelID(chi.URLParam(r, "channel"))
		track := api.TrackID(chi.URLParam(r, "track"))

		nowMS, err := monitor.ViewTime(r, o.clk)
		if err != nil {
			writeText(w, http.StatusBadRequest, err.Error()+"\n")
			return
		}

		programme, err := o.programmeWindow(channel, chi.URLParam(r, "from"), nowMS)
		if err != nil {
			o.programmeRefused(w, channel, err)
			return
		}
		// One input function for the first render and the hold's, so a
		// programme's re-render keeps the programme's window.
		inputAt := func(nowMS int64) (api.ManifestInput, error) {
			return o.manifestInput(channel, protocol, track, nowMS, programme)
		}

		input, err := inputAt(nowMS)
		if err != nil {
			// A channel with no Configuration in force at the view instant has no
			// manifest, and that is a 404 rather than a 500: it is the same answer
			// as a channel that does not exist, because from the read side it is
			// the same fact.
			if errors.Is(err, api.ErrNoTimingLock) || errors.Is(err, errNotDeclared) {
				writeText(w, http.StatusNotFound, "no configuration is open for this channel at that instant\n")
				return
			}
			if errors.Is(err, errNoSuchTrack) {
				writeText(w, http.StatusNotFound, "no such track in this channel's configuration\n")
				return
			}
			o.manifestFailed(channel, protocol, track, err, "a manifest could not be projected; every request for it "+
				"answers 500 until the timeline it is projected from changes")
			writeText(w, http.StatusInternalServerError, "the manifest could not be projected\n")
			return
		}

		body, contentType, err := api.RenderManifest(input)
		if errors.Is(err, api.ErrNothingListed) && !monitor.ViewTimePinned(r) {
			body, contentType, err = o.holdManifest(r.Context(), protocol, holdBound(input), err,
				func() ([]byte, string, error) {
					again, err := inputAt(o.clk.Now().UnixMilli())
					if err != nil {
						return nil, "", err
					}
					return api.RenderManifest(again)
				})
		}
		if err != nil {
			if errors.Is(err, api.ErrNoRenderer) {
				writeText(w, http.StatusNotFound, "this build serves no "+string(protocol)+" manifest\n")
				return
			}
			// The same "not yet" as ErrNoTimingLock above, a segment later: the
			// Configuration is open but the document has nothing to list (dev-322),
			// and a hold (dev-338) did not see that change.
			if errors.Is(err, api.ErrNothingListed) {
				writeText(w, http.StatusNotFound, "nothing is complete yet that this manifest could list\n")
				return
			}
			o.manifestFailed(channel, protocol, track, err, "a manifest could not be rendered; every request for it "+
				"answers 500 until the Configuration it describes changes")
			writeText(w, http.StatusInternalServerError, "the manifest could not be rendered\n")
			return
		}

		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Cache-Control", "no-cache")

		// OUT-11 is negotiated here, on the two manifest handlers, and
		// deliberately not in a middleware on the public listener. The rule is
		// about content and not about routes or clients: a document compresses
		// and a segment must not. A listener-wide gzip would satisfy Apple's
		// hlsreport and violate the requirement that report raised — encoding a
		// segment spends CPU per request on bytes that are already compressed,
		// breaks the byte ranges OUT-3 and PKG-12 address, and defeats CDN range
		// caching. serveInit, serveMedia and stream therefore share none of this
		// code, and compression_test.go asserts a segment stays plain even when
		// the client offers gzip, so a later blanket middleware fails a test
		// rather than a player.
		//
		// Vary is stated whether or not this response ends up compressed: the
		// representation varies by the request header either way, and a cache
		// that did not know it would hand a compressed body to the next client,
		// which may be the one that did not ask.
		w.Header().Set("Vary", "Accept-Encoding")
		if offersGzip(r.Header.Get("Accept-Encoding")) {
			// A gzip writer over a bytes.Buffer has no failure mode that is not
			// a bug in this process, and the right answer to one is the document
			// uncompressed rather than a 500: the client asked for an encoding,
			// not for a manifest it could do without.
			if compressed, gzipErr := gzipped(body); gzipErr == nil {
				w.Header().Set("Content-Encoding", "gzip")
				body = compressed
			}
		}

		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}
}

// holdPoll is how often a held manifest request re-renders. There is no
// notification to wake on: a segment completing moves the packaged-through
// watermark (ChannelTimeline.PackagedThrough), which is read, not watched.
const holdPoll = 100 * time.Millisecond

// holdBound is how long a manifest request may be held: d for the first
// segment to end on the grid — a Configuration can open at the very start of
// one — then d/2, because a channel on slate completes a position on its sink's
// deadline poll, twice a segment (internal/channel's deadlineCheckInterval), and
// then one chunkDuration for packaging and publishing the watermark: the
// cadence the run in force states on its ConfigurationOpened row (dev-2677), zero
// for a row that states none. On the dev-338 rig's cold starts (d = 2 s, slate,
// the default 500 ms chunk) the first segment was listed 1–828 ms after its
// grid end, over 8 starts, so d alone plus half a second would have cut off a
// request that arrived at a segment's start in 2 of them. At the default chunk,
// 3.5 s at d = 2 s and 9.5 s at d = 6 s, which is still under hls.js 1.5's 10 s
// time-to-first-byte on a media playlist and well under a CDN's origin timeout
// (CloudFront's default is 30 s); at d = 6 s a chunk of 1 s or more reaches
// the former, which then fires before the 404 arrives. A first segment later than that is a stall, not the start-up window,
// and gets the nothing-listed 404.
func holdBound(in api.ManifestInput) time.Duration {
	segment := timing.SegmentDuration(in.Grid)
	var chunk time.Duration
	for _, event := range in.Events {
		if row, is := event.(api.ConfigurationOpened); is {
			chunk = row.ChunkDuration
		}
	}
	return segment + segment/2 + chunk
}

// maxHolds bounds how many manifest requests one origin holds at once. A held
// request costs no goroutine of its own — it is the one net/http already runs
// for the connection — but it re-renders every holdPoll, so what grows with the
// number held is render work: 6–31 µs a render on this package's fixture, so a
// full cap is ~0.3 of a core for the second or two a start-up window lasts.
// Past the cap a request gets the nothing-listed 404 at once, as it would with
// no hold: the start-up failure for those clients, and a bounded cost for the
// origin.
const maxHolds = 1024

// holdManifest holds a manifest request whose document has nothing to list yet
// (api.ErrNothingListed) and re-renders it every holdPoll, answering as soon as
// there is something to list (dev-338).
//
// The window it covers is the first segment of a channel's first Configuration,
// and of a restart without segdir: ~1–2 s in which every document used to answer
// either an empty document or a 404, and in which Safari's native engine,
// hls.js and dash.js each failed and stayed failed when they loaded. None of
// them retries a first 404 on the document it was pointed at usefully (Safari
// not at all, hls.js not on the multivariant playlist, dash.js three times in
// 1.5 s), and none can play a document with nothing in it. Holding the answer
// is LL-HLS's blocking playlist reload applied to the one moment a document has
// no segment at all, and it makes the first answer a client gets a playable one.
//
// A thumbnail track's image playlist (internal/hls) is the exception to that
// window: it has nothing to list until its first sheet is complete, up to one
// sheet's span, 3k·d (about 30–36 s), after a start. Each request for it in that
// span is held for the bound, counts manifest_holds_total{outcome="expired"},
// and answers 404. No alert reads that counter.
//
// It is bounded by holdBound, measured on the node's clock, and ends early when
// the client goes away. It returns a rendered document, or else first — the
// nothing-listed error it began with. Any other failure while it holds, such as
// a Configuration closing under it, ends the hold with the answer the request
// would have had at once.
func (o *Origin) holdManifest(
	ctx context.Context, protocol api.Protocol, bound time.Duration, first error,
	render func() ([]byte, string, error),
) ([]byte, string, error) {
	outcome := "expired"
	defer func() {
		if o.metrics != nil {
			o.metrics.ManifestHeld(protocol, outcome)
		}
	}()
	if o.held.Add(1) > maxHolds {
		o.held.Add(-1)
		outcome = "refused"
		return nil, "", first
	}
	defer o.held.Add(-1)

	deadline := o.clk.Now().Add(bound)
	ticker := o.clk.NewTicker(holdPoll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			outcome = "cancelled"
			return nil, "", first
		case <-ticker.Ticks():
		}
		body, contentType, err := render()
		if err == nil {
			outcome = "listed"
			return body, contentType, nil
		}
		if !errors.Is(err, api.ErrNothingListed) || !o.clk.Now().Before(deadline) {
			return nil, "", first
		}
	}
}

// offersGzip reports whether an Accept-Encoding header names gzip as acceptable.
//
// Only an explicit gzip token negotiates. A bare "*" is not read as an offer,
// because the two mistakes are not symmetric: serving a document uncompressed to
// a client that would have taken gzip costs bytes, while serving gzip to one
// that cannot decode it costs the stream.
//
// "gzip;q=0" is the one way a client names gzip and refuses it (RFC 9110
// §12.5.3), so it is read rather than matched as a token.
func offersGzip(header string) bool {
	for _, offer := range strings.Split(header, ",") {
		token, params, _ := strings.Cut(offer, ";")
		if !strings.EqualFold(strings.TrimSpace(token), "gzip") {
			continue
		}
		return !refused(params)
	}
	return false
}

// refused reads the one accept-parameter that turns an offer into a refusal: a
// quality value of zero. A parameter this cannot parse is not a refusal.
func refused(params string) bool {
	for _, param := range strings.Split(params, ";") {
		name, value, ok := strings.Cut(param, "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(name), "q") {
			continue
		}
		weight, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		return err == nil && weight == 0
	}
	return false
}

// gzipWriters is the compressor, kept across requests. gzip.NewWriter allocates
// deflate's window and hash tables — about 800 KiB at the default level, some
// three orders of magnitude more than any manifest this serves — and a manifest
// handler is the one place in this process that would run it per request.
//
// It is not the dominant cost of serving a manifest: the document is projected
// and rendered per request either way, and that is the work. It is, though, the
// whole of what OUT-11 adds to a request that was going to be answered anyway,
// which is the cost the requirement's own argument is about, and a pool is the
// cheapest way not to add it.
var gzipWriters = sync.Pool{New: func() any { return gzip.NewWriter(io.Discard) }}

// gzipped compresses a rendered document.
//
// It buffers rather than streams because the response carries a Content-Length
// and the whole document is already in memory: streaming would save nothing but
// the compressed copy, and would cost every client a chunked response for a
// document it wants whole.
func gzipped(body []byte) ([]byte, error) {
	var out bytes.Buffer

	writer := gzipWriters.Get().(*gzip.Writer)
	defer func() {
		// Back to the pool pointed at nothing. A gzip.Writer holds its
		// destination until the next Reset, and that destination is the buffer
		// whose array is about to be the response body — so a pool entry that
		// kept it would keep one served document alive until the next request.
		// Resetting does not touch what was written, so the bytes returned
		// below are unaffected.
		writer.Reset(io.Discard)
		gzipWriters.Put(writer)
	}()
	writer.Reset(&out)

	if _, err := writer.Write(body); err != nil {
		return nil, fmt.Errorf("output: compressing a manifest: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("output: finishing a compressed manifest: %w", err)
	}
	return out.Bytes(), nil
}

// manifestFailed names a manifest this origin answered 500 for: the channel,
// the document asked for, and the projection's or the renderer's own error.
// The renderer's half is dev-660's: a document that could not be rendered was
// once a 500 counted on open_origin_delivery_requests_total with no channel and
// no cause anywhere.
//
// Once a minute per channel, and a minute rather than once: a player polls a
// dead channel every target duration, so every request is a WARN nobody can
// read past, while a channel that stays dead across a shift has to be in that
// shift's log too. The rate is per channel and not per node because the
// failure is per channel — dev-222 had one channel answering 500 and another
// projecting fine on the same node, and a line that named only the first
// would have been silent about the second.
//
// The clock is the origin's, so a test pins it the way it pins view time.
func (o *Origin) manifestFailed(
	channel api.ChannelID, protocol api.Protocol, track api.TrackID, err error, message string,
) {
	now := o.clk.Now()
	o.mu.Lock()
	last, said := o.complained[channel]
	if said && now.Sub(last) < time.Minute {
		o.mu.Unlock()
		return
	}
	o.complained[channel] = now
	o.mu.Unlock()
	o.logger.Warn(message, "channel", channel, "protocol", protocol, "track", track, "error", err)
}

// manifestInput is the sole request-to-ManifestInput bridge on the delivery side,
// and it takes no request: the one field a request may set is nowMS, which arrives
// as an int64 from monitor.ViewTime.
//
// The projection is api.TimingLockAt over the channel's events, which is the same
// projection a follower runs to adopt a leader's grid. Same events plus same
// instant give the same lock, so a manifest is reproducible from the log alone.
//
// It is over programme's window in place of the live one, unless programme is
// the zero Window (OUT-12). The window is set before the floors are read,
// because it decides which Configurations are listed.
func (o *Origin) manifestInput(
	channel api.ChannelID, protocol api.Protocol, track api.TrackID, nowMS int64, programme api.Window,
) (api.ManifestInput, error) {
	isProgramme := !programme.From.IsZero()
	narrowed := track
	if isProgramme {
		// A programme's tracks are judged over its own Configurations
		// (programmeInits), not over the one in force at the view instant.
		narrowed = ""
	}
	in, lock, err := o.projectedInput(channel, protocol, narrowed, nowMS)
	if err != nil {
		return api.ManifestInput{}, err
	}
	if isProgramme {
		in.Window = programme
		if err := programmeInits(&in, lock, track); err != nil {
			return api.ManifestInput{}, fmt.Errorf("output: %s: %w", channel, err)
		}
	}
	// The floor is read for the Configuration the projection landed on and for
	// the same reason as the watermark: segment numbers live in a
	// {configID, track} namespace, so a floor from the Configuration before this
	// one names positions on a grid this document does not describe. And every
	// other Configuration the document lists has its own, because a document goes
	// on listing the one before for a window and its namespace has a floor of its
	// own (dev-723); the one in force is read once for both fields.
	//
	// It comes off the store while the watermark comes off the log, and that
	// asymmetry is deliberate. A watermark is published and read back because
	// HA-4 forbids a follower to form its own opinion about which positions
	// exist — two nodes rendering one instant must not disagree. Retention is
	// not that kind of fact: two nodes have two rings and two volumes and
	// genuinely different depths, and a node advertising a depth it does not hold
	// is precisely the defect this closes. A store that is not the local tier
	// answers nil, which is the "nobody is claiming" case every renderer already
	// falls back from, so a view service over an archive keeps rendering the
	// window it was configured with.
	in.RetainedFromByConfig = o.retainedByConfig(channel, in, lock)
	in.RetainedFrom = in.RetainedFromByConfig[lock.ConfigID]
	return in, nil
}

// projectedInput is manifestInput without the retention floors: everything a
// document is rendered from that the log states, and the projection's lock. A
// $Time$ segment request needs the events and nothing the store would have to
// be asked for, and asking it on every segment GET was a store-wide lock per
// request for floors nobody read.
func (o *Origin) projectedInput(
	channel api.ChannelID, protocol api.Protocol, track api.TrackID, nowMS int64,
) (api.ManifestInput, api.TimingLock, error) {
	now := time.UnixMilli(nowMS).UTC()
	window := o.windowFor(channel)
	if window <= 0 {
		return api.ManifestInput{}, api.TimingLock{}, fmt.Errorf("output: %s: %w", channel, errNotDeclared)
	}
	from := now.Add(-o.listedFor(channel, protocol, track, window))

	// The query runs from the window's start rather than from the epoch, but with
	// no upper bound: an event that opened the Configuration in force may predate
	// the window, and dropping it would leave the projection with no grid.
	events, err := o.timeline.QueryChannel(channel, time.Time{}, time.Time{})
	if err != nil {
		return api.ManifestInput{}, api.TimingLock{}, fmt.Errorf("output: reading %s's timeline: %w", channel, err)
	}

	lock, err := api.TimingLockAt(events, now)
	if err != nil {
		return api.ManifestInput{}, api.TimingLock{}, fmt.Errorf("output: projecting %s at %s: %w",
			channel, now.Format(time.RFC3339), err)
	}

	inits := make(map[api.TrackID]api.InitRef, len(lock.Inits))
	for _, ref := range lock.Inits {
		if track != "" && ref.Track != track {
			// A per-track document is a function of that track's init and the same
			// grid, window and events — so narrowing the map is the whole of the
			// track selector, and api.ManifestInput needs no field for it.
			continue
		}
		inits[ref.Track] = ref
	}
	if track != "" && len(inits) == 0 {
		// The narrowing found nothing, and the renderer must not be handed an empty
		// ladder to guess at: a media playlist for a track this Configuration never
		// carried is a 404, told apart here from the 500 a projection failure gets.
		return api.ManifestInput{}, api.TimingLock{}, fmt.Errorf("output: %s carries no track %s in configuration %d at %s: %w",
			channel, track, lock.ConfigID, now.Format(time.RFC3339), errNoSuchTrack)
	}

	measuredPeak, measuredAverage := o.timeline.MeasuredBitrate(channel, lock.ConfigID)
	packaged := o.timeline.PackagedThrough(channel, lock.ConfigID)
	var resolved map[api.ConfigID]map[api.TrackID]int64
	var delay time.Duration
	if ruled := o.timeline.ResolvedThrough(channel, lock.ConfigID); ruled != nil {
		// An hls-program-date-time channel's, the one anchor that publishes
		// what its backstop ruled (dev-1343). Its positions are ruled on the
		// origin's live edge, which runs behind this instant by a lag that
		// varies, so the window is counted back from what is closed rather
		// than from now: a bottom on now would take the lag out of the window
		// and break RFC 8216's 3·T on a channel at timing.MinimumWindow.
		// What is closed only moves forward, so neither end retracts.
		resolved = map[api.ConfigID]map[api.TrackID]int64{lock.ConfigID: ruled}
		from = closedFrom(lock.Grid, packaged, ruled, now).Add(-o.listedFor(channel, protocol, track, window))
		if protocol == api.ProtocolDASH {
			// $Number$ addresses positions off the client's wall clock, which no
			// document can bound by what is closed; a SegmentTimeline lists only that
			// (dev-1343).
			protocol = protocolDASHTimeline
		}
	}
	if o.delay != nil {
		delay = o.delay(channel)
	}

	in := api.ManifestInput{
		Grid:  lock.Grid,
		Inits: inits,
		// The watermark is read for the Configuration the projection landed on,
		// not for the channel: segment numbers live in a {configID, track}
		// namespace, so a watermark from the Configuration before this one names
		// positions on a grid this document does not describe.
		Events:          events,
		PackagedThrough: packaged,
		ResolvedThrough: resolved,
		// The DASH documents' delay past 2·d: a written presentationDelay's,
		// or T on the PDT anchor; zero otherwise.
		PresentationDelay: delay,
		// And the measurement for the same Configuration, for a third reason of
		// the same kind: a peak measured on the previous ladder describes tracks
		// the current one may not even have, and a re-encode is exactly when the
		// bitrates change.
		MeasuredPeak:    measuredPeak,
		MeasuredAverage: measuredAverage,
		Window:          api.Window{From: from},
		Protocol:        protocol,
		NowMS:           nowMS,
	}
	return in, lock, nil
}

// closedFrom is the instant after the newest position any track has closed,
// produced or ruled missing, and never after now: where an
// hls-program-date-time channel's window is counted back from (dev-1343).
func closedFrom(grid api.GridConfig, packaged, ruled map[api.TrackID]int64, now time.Time) time.Time {
	newest := int64(math.MinInt64)
	for _, through := range packaged {
		newest = max(newest, through)
	}
	for _, through := range ruled {
		newest = max(newest, through)
	}
	if newest == math.MinInt64 {
		return now
	}
	closed := timing.InstantOfSegment(grid, newest+1)
	if closed.After(now) {
		return now
	}
	return closed
}

// retainedByConfig is the store's retention floor for each Configuration a
// document over this input lists — timing.Listed, the one rule internal/dash
// renders its Periods by — and always for the one in force, keyed by ConfigID.
// A namespace the store claims nothing about has no entry, which is
// RetainedFrom's "nobody is claiming".
//
// The listed chain and not the log: every RetainedFrom takes the store's lock
// and walks its tracks, and a manifest is rendered on every client refresh, so a
// channel reconfigured a hundred times over its life would pay a hundred of them
// for the one or two Configurations a window can hold. A channel with no window
// declared never gets here: manifestInput answers it as undeclared.
//
// The store answers only for namespaces this process has written or swept, so
// a Configuration a previous process retired has no floor here even if its
// packs are still on the volume. That is unreachable in standalone, where no
// document lists one because the in-process log that named it died with that
// process, and it is HA's concern: a durable log keeps it, and its
// retired Period then falls back to the window, as every Configuration did
// before dev-723. TestAFloorIsOnlyClaimedForANamespaceThisRunHolds pins that.
func (o *Origin) retainedByConfig(
	channel api.ChannelID, in api.ManifestInput, lock api.TimingLock,
) map[api.ConfigID]map[api.TrackID]int64 {
	out := map[api.ConfigID]map[api.TrackID]int64{}
	current := false
	for _, span := range timing.Listed(in, lock, time.UnixMilli(in.NowMS).UTC()) {
		current = current || span.ConfigID == lock.ConfigID
		if floors := o.store.RetainedFrom(channel, span.ConfigID); floors != nil {
			out[span.ConfigID] = floors
		}
	}
	if !current {
		if floors := o.store.RetainedFrom(channel, lock.ConfigID); floors != nil {
			out[lock.ConfigID] = floors
		}
	}
	return out
}

// windowFor resolves the channel's advertised live window, or zero for a
// channel the configuration does not declare.
func (o *Origin) windowFor(channel api.ChannelID) time.Duration {
	return o.window(channel)
}

// listedFor is how far back from the view instant the document for protocol
// and track lists: the channel's HLS window for the HLS media and I-frame
// playlists and the multivariant playlist that names them, and the whole
// window for everything else (dev-1018). The multivariant playlist takes the
// media playlists' span because it advertises a rendition only while that
// rendition's playlist lists a segment (internal/hls's lists), and a ladder
// judged on a longer span than the playlists it names would disagree with
// them. The cap is the origin choosing Window.From per document, so
// api.ManifestInput carries no second window and every renderer stays a pure
// function of its input (ARC-4). Segments are served by URL with no window
// check, so one older than the cap but inside the window is still a 200.
func (o *Origin) listedFor(
	channel api.ChannelID, protocol api.Protocol, track api.TrackID, window time.Duration,
) time.Duration {
	_, kind := iframe.ParentOf(track)
	capped := protocol == api.ProtocolHLS || protocol == protocolHLSMedia && kind != iframe.KindThumbnail
	if !capped || o.hls == nil {
		return window
	}
	if hls := o.hls(channel); hls > 0 {
		return min(hls, window)
	}
	return window
}

// serveInit serves a track's init segment.
//
// An init is always complete, so its length is known and it goes out with a
// Content-Length. The cache lifetime is the manifests' own no-cache, and not the
// year an unchanging object would earn. An init cannot change within a
// Configuration, which is what the configID in the path guarantees, and a change
// that would need a new one is a new Configuration and therefore a new path
// (ADR-0004) — but that uniqueness holds only within one process lifetime. A
// standalone node mints configIDs afresh on a restart, so the same URL can carry
// different bytes after one (dev-114), and a client that had been promised it never
// needs to refetch would keep the old init. dev-116 narrowed that without closing
// it — with segdir and a readable resumption record the same stream back resumes
// its namespace and so serves the same bytes, and a changed grid, track set or init mints
// above the floor and so lands on a new URL — but a node with no segdir is
// ConfigID 1 again at every restart, and a record that is missing or corrupt
// reads as absent and mints. The hazard outlives the fix wherever the record
// does not reach, which is why this header does not narrow with it: it is told
// to revalidate instead.
// There is no validator to revalidate against, deliberately: an ETag would save a
// few hundred bytes on a ~700-byte object, at the price of the range-request and
// validator questions it drags in.
func (o *Origin) serveInit(w http.ResponseWriter, r *http.Request) {
	ref, ok := o.trackRef(w, r)
	if !ok {
		return
	}
	// A thumbnail track is declared in the Configuration's inits so that it is a
	// track at all, and the writer stores whatever bytes an init carries, empty
	// ones too (Writer.open). So that it has no init is said here, by kind,
	// rather than as a 200 with an empty body.
	if isThumbnail(ref.Track) {
		writeText(w, http.StatusNotFound, "a thumbnail track has no init segment\n")
		return
	}
	version, err := strconv.Atoi(chi.URLParam(r, "version"))
	if err != nil {
		writeText(w, http.StatusBadRequest, "the init version must be an integer\n")
		return
	}
	data, err := o.store.ReadInit(ref, version)
	if err != nil {
		writeText(w, http.StatusNotFound, "no such init segment\n")
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// serveMedia serves a media segment, streaming it as it grows.
//
// There is no Content-Length: a segment at the live edge is still being appended
// to, and the store's blocking read is what turns that into chunked transfer with
// no poll loop (OUT-3, OUT-7). Announcing a length would mean waiting for the
// segment to complete, which is exactly the latency the chunking exists to avoid.
// The one exception is a programme's last position where it is cut at the
// programme's end (dev-1532, dev-1577: audio, and video at an off-grid To), which
// stream reads whole to cut (endAt) and answers with its length.
func (o *Origin) serveMedia(w http.ResponseWriter, r *http.Request) {
	ref, ok := o.trackRef(w, r)
	if !ok {
		return
	}
	number, err := strconv.ParseInt(chi.URLParam(r, "number"), 10, 64)
	if err != nil {
		writeText(w, http.StatusBadRequest, "a segment number must be an integer\n")
		return
	}
	o.stream(w, r, ref, number, nil)
}

// serveMediaByTime is the same bytes under the address dash/timeline.mpd's
// $Time$ template produces: a presentation time in grid ticks rather than a
// grid position.
//
// It is an alias and not a second representation — it resolves to the same
// store key and streams through the same code path, so the two URLs cannot
// disagree about a segment's bytes. What it costs is cache locality: a segment
// fetched by both a $Number$ client and a $Time$ client occupies two CDN
// entries, so the shared-URL property OUT-1 claims holds within a document and
// across protocols addressing the same way, rather than across all four
// documents. That is the price of dash.js reading the timeline at all, and it
// is stated here because the route table is where a reader would look for it.
//
// The mapping is exact rather than approximate. Every segment starts at N·d on
// the grid, and the timeline states its @t in the grid's own timescale for every
// track, so N is t/d with no per-track knowledge — which is what keeps this
// package from having to learn a track's media timescale, and so from having to
// import a codec parser to find an AAC sampling rate.
func (o *Origin) serveMediaByTime(w http.ResponseWriter, r *http.Request) {
	ref, ok := o.trackRef(w, r)
	if !ok {
		return
	}
	at, err := strconv.ParseInt(chi.URLParam(r, "time"), 10, 64)
	if err != nil || at < 0 {
		writeText(w, http.StatusBadRequest, "a segment time must be a non-negative integer\n")
		return
	}

	grid, events, ok := o.gridOf(ref)
	if !ok {
		writeText(w, http.StatusNotFound, "no such segment\n")
		return
	}
	d := grid.SegmentDuration
	if at%d != 0 {
		// A time that is not a segment boundary names no segment. Rounding it
		// would serve a client bytes for an instant it did not ask for, which
		// is worse than telling it the address was wrong.
		writeText(w, http.StatusNotFound, "no segment starts at that time\n")
		return
	}
	o.stream(w, r, ref, at/d, events)
}

// gridOf is the grid the path's own Configuration recorded, not the one in
// force now, and false when there is none to address by.
//
// A segmentDuration change mints a Configuration on a live node, and
// timeline.mpd keeps the retired one's Period for a window with its S@t on that
// Configuration's own grid (dev-533). The path names that Configuration, so its row
// is the grid the client's address was computed on (dev-564), and dividing by the
// live d would turn every address in the retired Period into a 404 that a
// re-read MPD only repeats. The Configuration in force has the same d either
// way; the projection's grid is the floor for a row that states none, as in
// timing.ConfigChain. The events come from the same projection every manifest is
// rendered from, so a request answers against the same log a client just read
// its document out of. They are returned for programmeEnd, so a programme
// path's request reads the log once (dev-1627).
func (o *Origin) gridOf(ref api.TrackRef) (api.GridConfig, []api.TimelineEvent, bool) {
	in, _, err := o.projectedInput(ref.Channel, protocolDASHTimeline, "", o.clk.Now().UnixMilli())
	if err != nil {
		return api.GridConfig{}, nil, false
	}
	grid := in.Grid
	if recorded, _, opened := configurationOf(in.Events, ref); opened && recorded.SegmentDuration > 0 {
		grid = recorded
	}
	return grid, in.Events, grid.SegmentDuration > 0
}

// serveSheet serves a thumbnail track's sheet as the JPEG it was stored as.
//
// The URL's number is the sheet s, which holds the tiles at positions s·3k,
// s·3k+k and s·3k+2k, k being timing.ThumbnailCadence. The store keys it under
// its last tile's position, s·3k+2k (timing.SheetPosition, which the stage
// writes by and dash lists by), so that the track's watermark, partitions
// and retention floor stay in grid positions like every other track's (dev-481).
// The k is the path's own Configuration's, for the reason gridOf gives.
//
// A miss is a 404 and nothing else: a sheet is stored and never made on read
// (ADR-0010).
func (o *Origin) serveSheet(w http.ResponseWriter, r *http.Request) {
	ref, ok := o.trackRef(w, r)
	if !ok {
		return
	}
	sheet, err := strconv.ParseInt(chi.URLParam(r, "number"), 10, 64)
	if err != nil || sheet < 0 {
		writeText(w, http.StatusBadRequest, "a sheet number must be a non-negative integer\n")
		return
	}
	if !isThumbnail(ref.Track) {
		writeText(w, http.StatusNotFound, "only a thumbnail track has sheets\n")
		return
	}
	grid, events, ok := o.gridOf(ref)
	if !ok || grid.Timescale <= 0 {
		writeText(w, http.StatusNotFound, "no such sheet\n")
		return
	}
	span := timing.SheetSpan(grid)
	if sheet > (math.MaxInt64-span)/span {
		// Past any position a grid reaches, and the product would wrap onto
		// one a real sheet is stored under.
		writeText(w, http.StatusNotFound, "no such sheet\n")
		return
	}
	// A programme's paths serve no sheet starting at or past its stated end
	// (dev-1577), as stream serves no position there.
	if end, _, _, programme := o.programmeEnd(r, ref, events); programme && sheet*span >= end {
		writeText(w, http.StatusNotFound, "no such sheet in this programme\n")
		return
	}
	reader, _, err := o.store.Read(ref, timing.SheetPosition(grid, sheet))
	if err != nil {
		// Evicted, never written and not yet written are one answer, as for a
		// media segment: 404, fall back (ADR-0012).
		writeText(w, http.StatusNotFound, "no such sheet\n")
		return
	}
	copyStored(w, r, reader, "image/jpeg")
}

// endRefusedFrom is the earliest instant a programme path refuses a position at
// or past its end, To + 2·d + MUP (dev-1899), and the zero time where a refusal is
// answered at once: a view time the request pins (dev-338), or an instant before
// To, when the programme has not ended and nothing is about to change. Past the
// bound holdEndRefusal waits for nothing.
//
// manifest.mpd stays dynamic until To + 2·d (internal/dash's static, dev-1587),
// and a client following it refetches within its @minimumUpdatePeriod, whose
// longest is d (internal/dash's updatePeriod). grid is the timing lock's in
// force when the request arrives (api.TimingLockAt at its view instant), the
// grid a document rendered at that instant takes both of its d's from
// (projectedInput's lock.Grid), not the path's own Configuration's, which a
// Configuration changing d near To would make differ. One that opens during the
// hold is not seen. A refusal answered sooner can be dash.js 5.2.1's final
// retry of the position past To while its document is still dynamic: it
// blacklists the one BaseURL for good, the track's request is lost with no end
// to complete it at, and endOfStream is never signalled, so `ended` never fires
// (dev-1899's report).
func endRefusedFrom(r *http.Request, grid api.GridConfig, to, now time.Time) time.Time {
	until := to.Add(3 * timing.SegmentDuration(grid))
	if monitor.ViewTimePinned(r) || now.Before(to) {
		return time.Time{}
	}
	return until
}

// holdEndRefusal holds a refusal past a programme's end until until
// (endRefusedFrom), on the node's clock, until the client goes away, or until
// its listener's drain begins (drainingOf), which answers it at once rather
// than spend the drain's deadline on it (dev-1932). A held refusal costs the
// goroutine net/http already runs for the connection, at most 3·d of it, and
// shows in the delivery histogram as a slow 404.
func (o *Origin) holdEndRefusal(ctx context.Context, until time.Time) {
	if until.IsZero() {
		return
	}
	wait := until.Sub(o.clk.Now())
	if wait <= 0 {
		return
	}
	ticker := o.clk.NewTicker(wait)
	defer ticker.Stop()
	select {
	case <-ctx.Done():
	case <-drainingOf(ctx):
	case <-ticker.Ticks():
	}
}

// isThumbnail is whether a track is a thumbnail track, by the one name rule
// that makes it one.
func isThumbnail(track api.TrackID) bool {
	_, kind := iframe.ParentOf(track)
	return kind == iframe.KindThumbnail
}

// trackRef reads the storage address out of the path. The path is the key, so this
// is a parse and not a lookup.
func (o *Origin) trackRef(w http.ResponseWriter, r *http.Request) (api.TrackRef, bool) {
	configID, err := strconv.ParseUint(chi.URLParam(r, "configID"), 10, 64)
	if err != nil {
		writeText(w, http.StatusBadRequest, "a configuration id must be a positive integer\n")
		return api.TrackRef{}, false
	}
	track := chi.URLParam(r, "track")
	if track == "" {
		writeText(w, http.StatusBadRequest, "a segment path names a track\n")
		return api.TrackRef{}, false
	}
	return api.TrackRef{
		Channel:  api.ChannelID(chi.URLParam(r, "channel")),
		ConfigID: api.ConfigID(configID),
		Track:    api.TrackID(track),
	}, true
}

// stream copies a segment to the client, blocking at the live edge until the
// writer completes it or abandons it. events is the channel's log when the
// route has read it already (gridOf), nil otherwise (programmeEnd).
func (o *Origin) stream(w http.ResponseWriter, r *http.Request, ref api.TrackRef, seg int64, events []api.TimelineEvent) {
	// A thumbnail track stores JPEG sheets under grid positions, so a .m4s
	// address on a stored one would serve it as video/mp4. Its sheets are
	// served as .jpg. (A miss is refused already: filledPosition never
	// regenerates a thumbnail track.)
	if isThumbnail(ref.Track) {
		writeText(w, http.StatusNotFound, "a thumbnail track is served as .jpg sheets\n")
		return
	}
	// A programme's paths serve no media past its stated end (programmeEnd),
	// and refuse it no earlier than endRefusedFrom (dev-1899).
	end, ticks, holdUntil, programme := o.programmeEnd(r, ref, events)
	if programme && seg >= end {
		o.holdEndRefusal(r.Context(), holdUntil)
		writeText(w, http.StatusNotFound, "no such segment in this programme\n")
		return
	}
	trim := programme && ticks > 0 && seg == end-1 && r.Method != http.MethodHead
	_, derived := iframe.ParentOf(ref.Track)
	shorten := derived == iframe.KindIFrame
	reader, _, err := o.store.Read(ref, seg)
	if err != nil {
		// Only a store that never held the position regenerates (dev-746). A
		// filled position is refused by every durable tier, so a pack that does not
		// read back may have held real media at this position: slate there could be
		// wrong and is cached for an hour, where a 404 is only a miss. ErrAbandoned
		// is the interface's other never-completed answer; store.Memory.Read
		// returns it from neither tier today (only segment.ReadAt does, after the
		// 200).
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrAbandoned) {
			if body, filled := o.regenerate(ref, seg); filled {
				// A position inside a past filler span: nothing stored it (ARC-2)
				// and the log says what it was, so it is generated again rather
				// than refused (ARC-3, filler.go). It is whole by construction —
				// there is no writer still appending to something that was
				// computed — so it goes out with a length, which is the one way a
				// regenerated segment's response differs from a stored one's.
				writeWhole(w, body, trim, ticks, shorten)
				return
			}
		}
		// A segment that was never written and one that has been evicted past the
		// window are the same answer to a client: 404, fall back (ADR-0012). So
		// is one whose spill pack does not read back, inside a filler span or
		// not, which a client can do nothing else with either; the store has
		// already counted that read and named the pack once (store.Memory.Read,
		// dev-570), so it is not a miss to the operator.
		writeText(w, http.StatusNotFound, "no such segment\n")
		return
	}
	if trim {
		// The trimmed segment is whole before a byte of it goes out, so this
		// one position waits for its writer instead of streaming.
		body, err := io.ReadAll(io.NewSectionReader(reader, 0, maxSegmentBytes))
		if err != nil {
			writeText(w, http.StatusNotFound, "no such segment\n")
			return
		}
		writeWhole(w, body, trim, ticks, shorten)
		return
	}
	copyStored(w, r, reader, "video/mp4")
}

// writeWhole answers with a whole media segment and its length, less the
// samples presented past ticks when trim says so, an I-frame track's one sample
// shortened at ticks instead (endAt).
func writeWhole(w http.ResponseWriter, body []byte, trim bool, ticks uint64, shorten bool) {
	if trim {
		trimmed, err := endAt(body, ticks, shorten)
		if err != nil {
			writeText(w, http.StatusInternalServerError, "the programme's last segment could not be ended at its end\n")
			return
		}
		body = trimmed
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// copyStored answers with a stored object, streaming it as it grows: a media
// segment, or a sheet, which caches as one.
func copyStored(w http.ResponseWriter, r *http.Request, reader io.ReaderAt, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)

	if r.Method == http.MethodHead {
		// The one place a HEAD cannot simply write its body and let net/http
		// throw it away (dev-127). The copy below reads until the store reports
		// io.EOF, which is when the segment is *complete* -- so a HEAD against
		// the live edge would hold a goroutine and a store reader for up to a
		// segment duration producing bytes nobody receives, which is a worse
		// answer than the 405 this used to give.
		//
		// The headers above are the whole of what a GET sends before its body,
		// and a stored segment's GET carries no Content-Length either: it is
		// streamed precisely because it may still be growing. So this response
		// states exactly what a GET would, which is what RFC 9110 9.3.2 asks
		// for, and the store read above has already answered the only question
		// a HEAD is really asking -- whether the segment is there. The one GET
		// it does not match is a programme's last position where it is cut
		// (audio, and video at an off-grid To), which stream answers whole and
		// with a length (dev-1532, dev-1577): a HEAD there still answers at once, with
		// no length, rather than wait for the position to complete.
		return
	}

	// A SectionReader turns the store's blocking ReadAt into an io.Reader: it reads
	// until the store reports io.EOF, which happens when the segment is complete
	// and not when it merely has no bytes right now.
	_, err := io.Copy(newFlushWriter(w), io.NewSectionReader(reader, 0, maxSegmentBytes))
	if err != nil && !errors.Is(err, errWritingToClient) {
		// A read that fails ends a segment that will never complete: one
		// abandoned while open (store.ErrAbandoned), by a graceful stop its
		// deadline cut (dev-2318), an open segment swept or removed, and a
		// takeover's stop once dev-2770 makes it abandon (dev-2764). Ending the
		// response cleanly would send a short 200 that looks whole and is
		// cached for an hour, so it is aborted: net/http closes the connection
		// before the chunked terminator (HTTP/1.1) or resets the stream
		// (HTTP/2), and logs nothing for ErrAbortHandler. A client that went
		// away is not one.
		panic(http.ErrAbortHandler)
	}
}

// maxSegmentBytes bounds a SectionReader's declared extent. It is not a limit on a
// segment — the store decides when a segment ends — it is the "read until EOF"
// idiom expressed in a type that wants a length, so it is the largest length.
const maxSegmentBytes int64 = math.MaxInt64

// flushWriter pushes each chunk to the client as it is copied. Without it the
// http.Server buffers, and a chunk that became readable the moment it was appended
// would wait for the next one — which would make the chunking invisible to
// precisely the low-latency client it exists for. http.ResponseController flushes
// through wrapped ResponseWriters too, which a bare http.Flusher assertion silently
// does not.
type flushWriter struct {
	writer  io.Writer
	control *http.ResponseController
}

func newFlushWriter(w http.ResponseWriter) io.Writer {
	return &flushWriter{writer: w, control: http.NewResponseController(w)}
}

func (f *flushWriter) Write(p []byte) (int, error) {
	n, err := f.writer.Write(p)
	_ = f.control.Flush()
	if err != nil {
		return n, fmt.Errorf("%w: %w", errWritingToClient, err)
	}
	return n, nil
}

// errWritingToClient marks a copy that failed on the client's side, which
// copyStored tells apart from a read that failed.
var errWritingToClient = errors.New("output: writing a segment to the client")

// writeText is the origin's one plain-text response path, for the answers that are
// not media.
//
// Every one of them is an error, and every error the origin gives is transient:
// a segment not yet complete, a manifest with nothing to list yet, a
// Configuration not opened yet. So none may be stored (dev-571): a CDN applying
// its own negative-caching default would go on serving the error to every
// viewer behind it after the resource exists.
func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}
