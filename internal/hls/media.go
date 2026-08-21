package hls

import (
	"fmt"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// A media playlist is the one place the two protocols genuinely differ in kind
// rather than in spelling. DASH's $Number$ mode hands a client arithmetic — a
// start number, a duration and an availabilityStartTime — and lets it derive every
// segment URL itself, which is why an MPD is nearly static and a missing segment
// is simply a 404. HLS has no template: the playlist enumerates, so this renderer
// has to compute the same set of numbers a DASH client would have computed, and
// state them.
//
// It computes them from the grid and the view instant, never from the store. That
// is not an optimization, it is ARC-3: a playlist is a pure function of
// api.ManifestInput, so a view-role node with no channels running renders the same
// bytes as the node that produced the segments. The store's opinion about which
// segments exist would be a second source of truth, and it is the one that cannot
// be replayed from a log.
//
// The consequence is deliberate and matches DASH's: a segment the packager never
// produced is listed and 404s, and a client falls back — ADR-0012's mechanism.
// Making the absence explicit is EXT-X-GAP, which needs the missing-span events
// that arrive in Phase 4; until then the window is a healthy one by construction.

// instantLayout is how this package renders an instant in an error message. The
// tags themselves use the library's RFC 3339 layout, which is what EXT-X-PROGRAM-
// DATE-TIME requires.
const instantLayout = time.RFC3339

// mediaPlaylistVersion is the protocol version every media playlist this package
// renders requires. EXT-X-MAP in a playlist that is not I-frames-only is version 6,
// and every rendition here has a CMAF init, so there is no lower case.
//
// The multivariant playlist declares at least this much even though its own tags
// need far less: a client that cannot parse a rendition cannot play the ladder that
// points at it, so a ladder claiming a lower bar than the documents it names is a
// claim no client can act on. The media renderer derives its own version from its
// contents rather than from this constant, and a test holds the two equal — so the
// constant cannot quietly fall behind the tags.
const mediaPlaylistVersion uint8 = 6

// renderMedia renders one track's sliding live window.
func renderMedia(in api.ManifestInput) ([]byte, string, error) {
	lock, err := project(in)
	if err != nil {
		return nil, "", err
	}

	ref, err := soleTrack(in, lock)
	if err != nil {
		return nil, "", err
	}

	listed := liveWindow(in, lock)
	count := listed.count()

	// The window size is what the window holds, so the library's sliding-window
	// path always runs and the playlist is a live one even when it is momentarily
	// empty — a Configuration that opened this second has no complete segment yet,
	// and that is a playlist a client reloads rather than an error.
	playlist, err := m3u8.NewMediaPlaylist(max(count, 1), max(count, 1))
	if err != nil {
		return nil, "", fmt.Errorf("hls: sizing %s's playlist to %d segments: %w", ref.Track, count, err)
	}

	// EXT-X-MEDIA-SEQUENCE is the grid position of the first segment listed, which
	// is what makes a media sequence number mean the same wall-clock instant on
	// every rendition (PKG-6). It has to be set before the first append: the
	// library numbers appended segments from it.
	playlist.SeqNo = uint64(listed.first)

	// TARGETDURATION comes from d rather than from the segments in this window, and
	// the difference matters twice. The tag MUST NOT change over a playlist's
	// lifetime, and an audio window whose segments happened to be a frame short
	// would otherwise declare a different figure from the next window. And a client
	// derives its reload interval from it, so a value that moved would move the
	// polling cadence of every player at once.
	playlist.SetTargetDuration(targetDuration(in.Grid))

	// One EXT-X-MAP for the whole document: an init is immutable within a
	// Configuration, which is exactly what the configID in its path guarantees, so
	// a Configuration boundary is a new path rather than a second tag (ADR-0004).
	playlist.SetDefaultMap(initURI(lock.ConfigID, ref), 0, 0)

	extinf := float64(in.Grid.SegmentDuration) / float64(in.Grid.Timescale)
	for seg := listed.first; seg <= listed.last; seg++ {
		if err := playlist.Append(segmentURI(lock.ConfigID, ref.Track, seg), extinf, ""); err != nil {
			return nil, "", fmt.Errorf("hls: listing segment %d of %s: %w", seg, ref.Track, err)
		}
		if seg != listed.first {
			continue
		}
		// EXT-X-PROGRAM-DATE-TIME on the first segment and nowhere else. Every
		// later segment's date is the previous one plus its EXTINF, and on a
		// wall-clock grid that derivation is exact — so repeating the tag would
		// restate a fact the client already has. What does need a restatement is a
		// discontinuity, which arrives with Phase 4.
		if err := playlist.SetProgramDateTime(instantOf(in.Grid, seg)); err != nil {
			return nil, "", fmt.Errorf("hls: dating segment %d of %s: %w", seg, ref.Track, err)
		}
	}

	playlist.SetVersion(minVersion(playlist))
	return []byte(playlist.String()), contentType, nil
}

// soleTrack is the one track a media playlist describes.
//
// The track selector is a narrowed Inits and nothing else: api.ManifestInput has
// no track field, and a media playlist for one rendition genuinely is a function
// of {grid, that track's init, events, window}. Refusing anything but exactly one
// is what keeps that narrowing an invariant rather than a convention — a whole
// ladder handed to this renderer would otherwise silently become whichever
// rendition the map iterated first.
func soleTrack(in api.ManifestInput, lock api.TimingLock) (api.InitRef, error) {
	if len(in.Inits) != 1 {
		return api.InitRef{}, fmt.Errorf(
			"hls: a media playlist describes one track, but configuration %d was rendered with %d",
			lock.ConfigID, len(in.Inits))
	}
	for _, ref := range in.Inits {
		return ref, nil
	}
	return api.InitRef{}, fmt.Errorf("hls: configuration %d has no track to render", lock.ConfigID)
}

// span is the inclusive run of grid positions a playlist lists.
type span struct{ first, last int64 }

// count is how many segments the run holds; zero when it is empty.
func (s span) count() uint {
	if s.last < s.first {
		return 0
	}
	return uint(s.last - s.first + 1)
}

// liveWindow is the run of segments a client may fetch at the view instant.
//
// The upper bound is the newest *complete* segment. Segment N covers
// [d·N, d·(N+1)), so at the view instant the segment containing it is still being
// written — the origin will serve it, growing, to a client that asks (OUT-7), but
// listing it with a full EXTINF would tell a player a duration the bytes do not
// have yet. That is the same instant DASH makes a segment available at, so the two
// protocols advertise one live edge.
//
// The lower bound is the later of the window the caller asked for and the first
// segment this Configuration could have produced — the position its first
// Interval's anchor pinned. Without the second, a channel that started a minute
// ago would advertise a minute of segments that were never written.
func liveWindow(in api.ManifestInput, lock api.TimingLock) span {
	edge := viewInstant(in)
	if !in.Window.To.IsZero() && in.Window.To.Before(edge) {
		edge = in.Window.To
	}

	first := int64(0)
	if !in.Window.From.IsZero() {
		first = segmentAt(in.Grid, in.Window.From)
	}
	// A caller that stated no window asked for everything the Configuration has,
	// which is what a zero From means rather than a window of nothing. Every
	// caller in this tree states one.
	if anchored, ok := anchoredFrom(in, lock.ConfigID); ok && anchored > first {
		first = anchored
	}
	if first < 0 {
		// No grid position precedes the grid's own origin.
		first = 0
	}
	return span{first: first, last: segmentAt(in.Grid, edge) - 1}
}

// anchoredFrom is the first grid position the Configuration can have produced: the
// segment its earliest Interval anchored in.
//
// It reads the events rather than the lock because the lock carries the Interval
// open *now*, and a Configuration that has re-anchored has an earlier one whose
// segments are still in the window. Events arrive in ascending order, so the first
// match is the earliest.
func anchoredFrom(in api.ManifestInput, configID api.ConfigID) (int64, bool) {
	for _, event := range in.Events {
		opened, ok := event.(api.IntervalOpened)
		if !ok || opened.ConfigID != configID {
			continue
		}
		return segmentAt(in.Grid, opened.Anchor.At), true
	}
	return 0, false
}

// segmentAt is the grid position of an instant: floor((t - availabilityStart) / d),
// the same arithmetic ADR-0002 fixes and the packager applies.
func segmentAt(grid api.GridConfig, at time.Time) int64 {
	return floorDiv(timing.TicksIn(at.Sub(grid.AvailabilityStart), grid.Timescale), grid.SegmentDuration)
}

// instantOf inverts segmentAt: the wall-clock instant segment N starts at.
//
// The whole seconds are scaled separately from the remainder because the obvious
// one-line form overflows an int64 for any instant within decades of now — the
// same split internal/timing makes, and for the same reason.
func instantOf(grid api.GridConfig, seg int64) time.Time {
	ticks := seg * grid.SegmentDuration
	seconds := floorDiv(ticks, grid.Timescale)
	remainder := ticks - seconds*grid.Timescale
	return grid.AvailabilityStart.
		Add(time.Duration(seconds) * time.Second).
		Add(time.Duration(remainder) * time.Second / time.Duration(grid.Timescale))
}

// targetDuration is d rounded to the nearest second, which is what
// EXT-X-TARGETDURATION means from protocol version 6 onwards. It is never zero: a
// playlist declaring a target of nothing is one a client polls without pause.
func targetDuration(grid api.GridConfig) uint {
	d := time.Duration(grid.SegmentDuration) * time.Second / time.Duration(grid.Timescale)
	if rounded := (d + time.Second/2) / time.Second; rounded > 1 {
		return uint(rounded)
	}
	return 1
}

// segmentURI and initURI mirror the storage key one-to-one:
// channel/{configID}/{track}/{number} (ARC-1). A URL, a store key and a grid
// position are therefore the same identifier all the way to the player, and a CDN
// caches each segment once however the two protocols are mixed — which is what
// makes "one packaging, several protocols" a property of the bytes rather than a
// claim in a document.
//
// The paths are relative to the playlist's own directory, which is the channel's
// hls/ prefix, so they climb one level exactly as internal/dash's do from dash/.
func segmentURI(configID api.ConfigID, track api.TrackID, seg int64) string {
	return fmt.Sprintf("../%d/%s/%d.m4s", configID, track, seg)
}

func initURI(configID api.ConfigID, ref api.InitRef) string {
	return fmt.Sprintf("../%d/%s/init-%d.mp4", configID, ref.Track, ref.Version)
}

// viewInstant is the instant the caller asked to be described. It is a parameter
// and never a clock reading, which is the whole of NFR-5's separation as it
// reaches this package.
func viewInstant(in api.ManifestInput) time.Time { return time.UnixMilli(in.NowMS).UTC() }

// floorDiv is integer division that rounds towards negative infinity. Go's /
// truncates towards zero, which would put an instant one tick before the grid
// origin into segment 0 alongside the tick after it.
func floorDiv(a, b int64) int64 {
	quotient := a / b
	if (a%b != 0) && ((a < 0) != (b < 0)) {
		quotient--
	}
	return quotient
}
