package output

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/Eyevinn/fluxpackr/internal/monitor"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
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
// The routes mirror the storage key one-to-one, so a URL, a store key and a grid
// position are the same identifier all the way to the player:
//
//	GET /channels/{channel}/dash/manifest.mpd
//	GET /channels/{channel}/hls/index.m3u8
//	GET /channels/{channel}/hls/{track}.m3u8
//	GET /channels/{channel}/{configID}/{track}/init-{version}.mp4
//	GET /channels/{channel}/{configID}/{track}/{number}.m4s
//
// The last two are shared by both protocols, which is what "one packaging, several
// protocols" means as a set of URLs rather than as a claim (OUT-1): a CDN caches
// each segment once however the two are mixed.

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

// errNoSuchTrack reports that the channel's Configuration in force carries no such
// track, which is a 404 and not a 500: from the read side, a track that was never
// declared and a channel that does not exist are the same fact.
var errNoSuchTrack = errors.New("output: no such track in the configuration in force")

// DefaultWindow is the live window a channel advertises when none is configured.
// It is the schema's default restated, because the origin has to answer a request
// for a channel whose ChannelConfig it was not handed.
const DefaultWindow = 60 * time.Second

// ChannelTimeline is the read side the origin projects: one channel's events over
// a span.
//
// It is narrower than api.Timeline on purpose. The frozen Query has no channel
// scope and most event variants carry no ChannelID, so the scope lives with the
// storage layer that already records it — and asking for exactly the one method
// keeps a view service's implementation to one function (internal/timeline's
// QueryChannel).
type ChannelTimeline interface {
	// QueryChannel returns one channel's events in [from, to), ordered by their
	// instant. A zero upper bound means the live edge.
	QueryChannel(channel api.ChannelID, from, to time.Time) ([]api.TimelineEvent, error)
}

// InitStore is the init half of the read side. api.SegmentStore has PutInit on the
// write session and no read verb beside it, so the one in-process reader an init
// has asks for it here — the same internal-addition shape as QueryChannel.
type InitStore interface {
	// ReadInit returns a track's init segment bytes.
	ReadInit(track api.TrackRef, version int) ([]byte, error)
}

// OriginOptions are the delivery origin's dependencies.
type OriginOptions struct {
	// Store is where segment bytes come from. A read at the live edge blocks and
	// then returns growing bytes, which is what makes chunked transfer of an
	// in-progress segment possible without a poll loop (OUT-3, OUT-7).
	Store api.SegmentStore

	// Inits is where init segments come from. It is the same object as Store in
	// every real composition; it is a second field because it is a second seam,
	// and a test that serves only manifests needs neither.
	Inits InitStore

	// Timeline is the event log the manifests are projected from.
	Timeline ChannelTimeline

	// Clock is the fallback for a request that states no view time. It is the
	// node's clock rather than a package-level reading, so a test pins view time
	// by scripting the same clock it pins production time with.
	Clock timing.Clock

	// Window resolves a channel's advertised live window. Nil, or a nil answer,
	// means DefaultWindow — the origin answers for channels it holds no
	// ChannelConfig for, which is the whole point of being a projection.
	Window func(api.ChannelID) time.Duration

	// Metrics turns delivery requests into MON-2's series. Nil means no request
	// metrics, which is what an httptest fixture wants.
	Metrics *monitor.Metrics
}

// Origin is the public listener's handler.
type Origin struct {
	store    api.SegmentStore
	inits    InitStore
	timeline ChannelTimeline
	clk      timing.Clock
	window   func(api.ChannelID) time.Duration

	handler http.Handler
}

// NewOrigin builds the delivery routes.
//
// It returns an http.Handler and not a router a caller can add to, for the same
// reason the control handler does: SEC-1 survives because each listener is handed
// one finished handler, so putting a control route on the delivery port would have
// to be a visible act at the composition root.
func NewOrigin(o OriginOptions) (*Origin, error) {
	if o.Store == nil || o.Timeline == nil || o.Clock == nil {
		return nil, errors.New("output: the origin needs a store, a timeline, and a clock")
	}

	origin := &Origin{
		store:    o.Store,
		inits:    o.Inits,
		timeline: o.Timeline,
		clk:      o.Clock,
		window:   o.Window,
	}

	router := chi.NewRouter()
	router.Route("/channels/{channel}", func(channel chi.Router) {
		channel.Group(func(manifests chi.Router) {
			if o.Metrics != nil {
				manifests.Use(o.Metrics.Delivery(o.Clock, monitor.KindManifest, api.ProtocolDASH))
			}
			manifests.Get("/dash/manifest.mpd", origin.serveManifest(api.ProtocolDASH))
		})
		// Each document class gets its own protocol label, because "the ladder" and
		// "one rendition's window" have different request rates by construction — a
		// player fetches the multivariant playlist once and a media playlist every
		// segment — and one label over both would make the ratio unreadable (MON-2).
		channel.Group(func(multivariant chi.Router) {
			if o.Metrics != nil {
				multivariant.Use(o.Metrics.Delivery(o.Clock, monitor.KindManifest, api.ProtocolHLS))
			}
			multivariant.Get("/hls/index.m3u8", origin.serveManifest(api.ProtocolHLS))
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
			playlists.Get("/hls/{track}.m3u8", origin.serveManifest(protocolHLSMedia))
		})
		channel.Group(func(inits chi.Router) {
			if o.Metrics != nil {
				inits.Use(o.Metrics.Delivery(o.Clock, monitor.KindInit, ""))
			}
			inits.Get("/{configID}/{track}/init-{version}.mp4", origin.serveInit)
		})
		channel.Group(func(media chi.Router) {
			if o.Metrics != nil {
				media.Use(o.Metrics.Delivery(o.Clock, monitor.KindMedia, ""))
			}
			media.Get("/{configID}/{track}/{number}.m4s", origin.serveMedia)
		})
	})

	origin.handler = router
	return origin, nil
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

		input, err := o.manifestInput(channel, protocol, track, nowMS)
		if err != nil {
			// A channel with no Configuration in force at the view instant has no
			// manifest, and that is a 404 rather than a 500: it is the same answer
			// as a channel that does not exist, because from the read side it is
			// the same fact.
			if errors.Is(err, api.ErrNoTimingLock) {
				writeText(w, http.StatusNotFound, "no configuration is open for this channel at that instant\n")
				return
			}
			if errors.Is(err, errNoSuchTrack) {
				writeText(w, http.StatusNotFound, "no such track in this channel's configuration\n")
				return
			}
			writeText(w, http.StatusInternalServerError, "the manifest could not be projected\n")
			return
		}

		body, contentType, err := api.RenderManifest(input)
		if err != nil {
			if errors.Is(err, api.ErrNoRenderer) {
				writeText(w, http.StatusNotFound, "this build serves no "+string(protocol)+" manifest\n")
				return
			}
			writeText(w, http.StatusInternalServerError, "the manifest could not be rendered\n")
			return
		}

		w.Header().Set("Content-Type", contentType)
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(body)
	}
}

// manifestInput is the sole request-to-ManifestInput bridge on the delivery side,
// and it takes no request: the one field a request may set is nowMS, which arrives
// as an int64 from monitor.ViewTime.
//
// The projection is api.TimingLockAt over the channel's events, which is the same
// projection a follower runs to adopt a leader's grid. Same events plus same
// instant give the same lock, so a manifest is reproducible from the log alone.
func (o *Origin) manifestInput(
	channel api.ChannelID, protocol api.Protocol, track api.TrackID, nowMS int64,
) (api.ManifestInput, error) {
	now := time.UnixMilli(nowMS).UTC()
	window := o.windowFor(channel)
	from := now.Add(-window)

	// The query runs from the window's start rather than from the epoch, but with
	// no upper bound: an event that opened the Configuration in force may predate
	// the window, and dropping it would leave the projection with no grid.
	events, err := o.timeline.QueryChannel(channel, time.Time{}, time.Time{})
	if err != nil {
		return api.ManifestInput{}, fmt.Errorf("output: reading %s's timeline: %w", channel, err)
	}

	lock, err := api.TimingLockAt(events, now)
	if err != nil {
		return api.ManifestInput{}, fmt.Errorf("output: projecting %s at %s: %w",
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
		return api.ManifestInput{}, fmt.Errorf("output: %s carries no track %s in configuration %d at %s: %w",
			channel, track, lock.ConfigID, now.Format(time.RFC3339), errNoSuchTrack)
	}

	return api.ManifestInput{
		Grid:     lock.Grid,
		Inits:    inits,
		Events:   events,
		Window:   api.Window{From: from},
		Protocol: protocol,
		NowMS:    nowMS,
	}, nil
}

// windowFor resolves the channel's advertised live window.
func (o *Origin) windowFor(channel api.ChannelID) time.Duration {
	if o.window == nil {
		return DefaultWindow
	}
	if window := o.window(channel); window > 0 {
		return window
	}
	return DefaultWindow
}

// serveInit serves a track's init segment.
//
// An init is always complete, so its length is known and it goes out with a
// Content-Length and an immutable cache lifetime: an init cannot change within a
// Configuration, which is exactly what the configID in the path guarantees. A
// change that would need a new one is a new Configuration and therefore a new
// path (ADR-0004).
func (o *Origin) serveInit(w http.ResponseWriter, r *http.Request) {
	ref, ok := o.trackRef(w, r)
	if !ok {
		return
	}
	version, err := strconv.Atoi(chi.URLParam(r, "version"))
	if err != nil {
		writeText(w, http.StatusBadRequest, "the init version must be an integer\n")
		return
	}
	if o.inits == nil {
		writeText(w, http.StatusNotFound, "no such init segment\n")
		return
	}

	data, err := o.inits.ReadInit(ref, version)
	if err != nil {
		writeText(w, http.StatusNotFound, "no such init segment\n")
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

// serveMedia serves a media segment, streaming it as it grows.
//
// There is no Content-Length: a segment at the live edge is still being appended
// to, and the store's blocking read is what turns that into chunked transfer with
// no poll loop (OUT-3, OUT-7). Announcing a length would mean waiting for the
// segment to complete, which is exactly the latency the chunking exists to avoid.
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
	o.stream(w, ref, number)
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
// writer completes it or abandons it.
func (o *Origin) stream(w http.ResponseWriter, ref api.TrackRef, seg int64) {
	reader, _, err := o.store.Read(ref, seg)
	if err != nil {
		// A segment that was never written and one that has been evicted past the
		// window are the same answer to a client: 404, fall back (ADR-0012).
		writeText(w, http.StatusNotFound, "no such segment\n")
		return
	}

	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "public, max-age=3600")
	w.WriteHeader(http.StatusOK)

	// A SectionReader turns the store's blocking ReadAt into an io.Reader: it reads
	// until the store reports io.EOF, which happens when the segment is complete
	// and not when it merely has no bytes right now.
	_, _ = io.Copy(newFlushWriter(w), io.NewSectionReader(reader, 0, maxSegmentBytes))
}

// maxSegmentBytes bounds a SectionReader's declared extent. It is not a limit on a
// segment — the store decides when a segment ends — it is the "read until EOF"
// idiom expressed in a type that wants a length.
const maxSegmentBytes int64 = 1 << 40

// flushWriter pushes each chunk to the client as it is copied. Without it the
// http.Server buffers, and a chunk that became readable the moment it was appended
// would wait for the next one — which would make the chunking invisible to
// precisely the low-latency client it exists for.
type flushWriter struct {
	writer  io.Writer
	flusher http.Flusher
}

func newFlushWriter(w http.ResponseWriter) io.Writer {
	if flusher, ok := w.(http.Flusher); ok {
		return &flushWriter{writer: w, flusher: flusher}
	}
	return w
}

func (f *flushWriter) Write(p []byte) (int, error) {
	n, err := f.writer.Write(p)
	f.flusher.Flush()
	if err != nil {
		return n, fmt.Errorf("output: writing a segment to the client: %w", err)
	}
	return n, nil
}

// writeText is the origin's one plain-text response path, for the answers that are
// not media.
func writeText(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}
