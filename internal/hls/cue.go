package hls

import (
	"encoding/hex"
	"strings"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"

	"github.com/Eyevinn/open-origin/internal/ads"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// stateBreaks puts the channel's SCTE-35 cues on a playlist as EXT-X-DATERANGE
// tags (AD-4, RFC 8216 clause 4.3.2.7.1).
//
// Each tag stands before the segment its splice point falls in, and after the last
// segment while the point is ahead. START-DATE states the time, so the place is
// for a reader that switches on segments and does not decide anything. Every
// rendition states the same tags, because an ad inserter reads each on its own.
func stateBreaks(playlist *m3u8.MediaPlaylist, in api.ManifestInput, runs []mediaRun) {
	from := timing.InstantOfSegment(runs[0].span.Grid, runs[0].listed.First)
	breaks := ads.Stated(in, from)
	if len(breaks) == 0 {
		return
	}

	segments := playlist.GetAllSegments()
	ends := make([]time.Time, 0, len(segments))
	for _, run := range runs {
		for seg := run.listed.First; seg <= run.listed.Last; seg++ {
			ends = append(ends, timing.InstantOfSegment(run.span.Grid, seg+1))
		}
	}
	for _, b := range breaks {
		for _, tag := range dateRanges(b) {
			placed := false
			for i, end := range ends {
				if tag.at.Before(end) {
					segments[i].SCTE35DateRanges = append(segments[i].SCTE35DateRanges, tag.DateRange)
					placed = true
					break
				}
			}
			if !placed {
				playlist.AppendTrailingDateRange(tag.DateRange)
			}
		}
	}
}

// dateRange is a tag and the splice point it stands at.
type dateRange struct {
	*m3u8.DateRange
	at time.Time
}

// dateRanges is a break's tags: one for its out point, and one more with the same
// ID once its in point is announced, which gives the range the duration the first
// could only plan. The first is never rewritten, since a date range may gain
// attributes and not change them (draft-pantos-hls-rfc8216bis clause 4.4.5.1.1).
// Both carry START-DATE, which RFC 8216 requires of every tag.
func dateRanges(b ads.Break) []dateRange {
	if b.Cancelled != nil {
		return nil
	}
	first := &m3u8.DateRange{ID: b.ID, StartDate: b.Start.UTC()}
	if b.Planned > 0 {
		first.PlannedDuration = seconds(b.Planned)
	}
	if b.Command != nil {
		first.SCTE35Cmd = hexadecimal(b.Command)
		return []dateRange{{first, b.Start}}
	}
	if b.Out == nil {
		// Nobody announced the out point, so how long the break was is not known.
		end := b.End.UTC()
		first.EndDate, first.SCTE35In = &end, hexadecimal(b.In)
		return []dateRange{{first, b.Start}}
	}
	first.SCTE35Out = hexadecimal(b.Out)
	if b.In == nil {
		return []dateRange{{first, b.Start}}
	}
	return []dateRange{{first, b.Start}, {&m3u8.DateRange{
		ID: b.ID, StartDate: b.Start.UTC(), Duration: seconds(b.End.Sub(b.Start)), SCTE35In: hexadecimal(b.In),
	}, b.End}}
}

func seconds(d time.Duration) *float64 {
	s := d.Seconds()
	return &s
}

// hexadecimal is RFC 8216's hexadecimal-sequence.
func hexadecimal(section []byte) string { return "0x" + strings.ToUpper(hex.EncodeToString(section)) }
