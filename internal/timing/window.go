package timing

import (
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// MinSegmentDuration is the floor under a channel's d (dev-567), which
// internal/config refuses a segmentDuration below. DASH's @startNumber is an
// xs:unsignedInt and $Number$ is the grid position since the 1970 epoch (OUT-8),
// so a Configuration that takes over once the epoch's age over d passes 2³² has a
// manifest.mpd that cannot state where it starts. A fixed second, and not a
// bound that moves with the date: at 1s the position fits until 2106.
//
// It is also the d an hls-pull input counts while its source's d is unread
// (internal/channel's playlistEntries, internal/ingest's playlist refusal): the
// smallest d any channel can have, so a bound taken at it never refuses what
// the read value would admit (dev-1248).
const MinSegmentDuration = time.Second

// MinimumWindow is the shortest live window a grid of segment duration d may
// have: (ceil(3T/d) + DeadlineGraceSegments)·d, where T is TargetDuration(d).
// internal/config refuses a channel window below it.
//
// It is not 3T (dev-607). A media playlist lists whole segments, those between
// SegmentAt(edge − window) and the edge (internal/hls's mediaRuns), so at some
// instant it spans only floor(window/d)·d, and RFC 8216 §6.2.2's three target
// durations hold at every instant only when the listed run is ceil(3T/d)
// segments long. Where d divides 3T the two agree: 6s at d = 2s or 1.5s. Where
// it does not, 3T is short: at d = 1.6s a 6s window lists three segments, 4.8s,
// at some instants; at d = 2.002s it lists two, 4.004s.
//
// Nor is it ceil(3T/d)·d (dev-662). The playlist's top is not the clock's edge but
// the packaged-through watermark (PackagedThrough), while its bottom slides on
// the clock. After every boundary the segment that just ended is listed only
// once its completion is published, and during an outage the watermark stays
// behind until the backstop rules, which is up to DeadlineGraceSegments
// positions. The bottom has dropped those segments already, so the window
// carries them on top of the ceil(3T/d) a playlist has to list: 10.01s at
// d = 2.002s, 10s at d = 2s, 30.03s at d = 6.006s. On the hls-program-date-time
// anchor the bottom is counted back from what the channel has closed instead
// (dev-1343), so the lag its clock runs behind the wall clock is not taken out of it.
func MinimumWindow(d time.Duration) time.Duration {
	three := 3 * TargetDuration(d)
	return ((three+d-1)/d + time.Duration(DeadlineGraceSegments)) * d
}

// MinimumThumbnailWindow is the shortest live window a channel with thumbnails
// on may have at segment duration d (dev-1162): ceil(3T/S)·S + DeadlineGraceSegments·d,
// where S is a sheet's span, SheetSpan·d, and T is TargetDuration(S), the image
// playlist's EXT-X-TARGETDURATION. internal/config refuses a smaller window on
// such a channel, and fills it in when window is unset. 94s at d = 2s (three
// sheets of 30s and two segments) and 121.6s at d = 3.2s (four sheets of 28.8s
// against 3 × 29s, and two segments).
//
// It is MinimumWindow's argument on the sheet grid. The image playlist lists
// whole sheets, those whose last tile (SheetPosition) is inside the run
// SegmentAt(edge − window) to the watermark (internal/hls's sheetsOf), and every
// SheetSpan consecutive positions hold exactly one such key, so a run of
// ceil(3T/S)·SheetSpan positions lists ceil(3T/S) sheets at every phase and one
// position less lists one fewer at some phase. The run's top is the image
// track's watermark, which moves when the stage writes the sheet at its last
// tile's position: as late as that position's packaging, which the backstop
// bounds by DeadlineGraceSegments, so the window carries those positions on top
// as MinimumWindow does. The newest key's distance below the top is the phase
// the count already covers, not a further sheet.
func MinimumThumbnailWindow(d time.Duration) time.Duration {
	sheet := time.Duration(SheetSpan(api.GridConfig{SegmentDuration: int64(d), Timescale: int64(time.Second)})) * d
	three := 3 * TargetDuration(sheet)
	return (three+sheet-1)/sheet*sheet + time.Duration(DeadlineGraceSegments)*d
}
