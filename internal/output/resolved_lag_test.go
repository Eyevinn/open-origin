package output

import (
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The guards on the renderers' side of ADR-0015's 2026-10-25 amendment that
// resolved_test.go leaves to a direct call or to nothing (dev-1371): through the
// origin, on a channel at several lags.

// TestAPDTPositionAboveWhatIsClosedIsNotServedAsSlateByTheOrigin is
// TestAPDTPositionAboveWhatIsClosedIsNotRegenerated through the origin, which
// is the only caller of filledPosition (ADR-0015, "a filled position is
// regenerated only up to what its track has closed"). Inside an open filler
// span the backstop has ruled one position. A GET of a position above the
// ruling is a 404, because the media it waits for may still arrive and a URL
// must not serve slate and then the media; a GET of the ruled one is slate.
func TestAPDTPositionAboveWhatIsClosedIsNotServedAsSlateByTheOrigin(t *testing.T) {
	live := fillLive(t)
	reopened := spanTo + 10
	if err := live.writer.PublishFiller(true, timing.InstantOfSegment(live.grid, reopened), "v720"); err != nil {
		t.Fatalf("PublishFiller(open): %v", err)
	}
	if err := live.events.PublishResolved(live.writer.scope, "v720", reopened+1); err != nil {
		t.Fatalf("PublishResolved: %v", err)
	}
	origin := live.viewNode(t)

	if body, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(reopened+1)+".m4s"); response.Code != http.StatusOK {
		t.Errorf("GET position %d, ruled and inside the open span = %d (%s), want slate", reopened+1, response.Code, body)
	}
	for _, seg := range []int64{reopened + 2, reopened + 3} {
		if body, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(seg)+".m4s"); response.Code != http.StatusNotFound {
			t.Errorf("GET position %d, above the ruling at %d = %d (%d bytes), want 404: the media it "+
				"waits for may still arrive", seg, reopened+1, response.Code, len(body))
		}
	}
}

// TestAClosedFromNeverPassesTheViewInstant: a window is counted back from the
// instant after the newest position any track has closed, and never from after
// the view instant (ADR-0015, the 2026-10-25 amendment).
func TestAClosedFromNeverPassesTheViewInstant(t *testing.T) {
	c := pdtFixture(t)
	end := func(seg int64) time.Time { return timing.InstantOfSegment(c.grid, seg+1) }
	for name, test := range map[string]struct {
		packaged, ruled map[api.TrackID]int64
		now, want       time.Time
	}{
		"closed before the view instant":     {map[api.TrackID]int64{"v720": 10}, nil, end(10).Add(time.Second), end(10)},
		"ruled beyond the watermark":         {map[api.TrackID]int64{"v720": 10}, map[api.TrackID]int64{"v720": 12}, end(12).Add(time.Second), end(12)},
		"closed at the view instant":         {map[api.TrackID]int64{"v720": 10}, nil, end(10), end(10)},
		"packaged past the view instant":     {map[api.TrackID]int64{"v720": 10}, nil, end(10).Add(-3 * time.Second), end(10).Add(-3 * time.Second)},
		"ruled past the view instant":        {nil, map[api.TrackID]int64{"v720": 10}, end(10).Add(-time.Millisecond), end(10).Add(-time.Millisecond)},
		"another track closed further":       {map[api.TrackID]int64{"v720": 10, "a-main": 11}, nil, end(11).Add(time.Second), end(11)},
		"nothing closed is the view instant": {nil, nil, end(10), end(10)},
	} {
		if got := closedFrom(c.grid, test.packaged, test.ruled, test.now); !got.Equal(test.want) {
			t.Errorf("%s: closedFrom = %s, want %s", name, got.Format(time.RFC3339Nano), test.want.Format(time.RFC3339Nano))
		}
	}
}

// pdtDocuments is a lagged channel's three documents at one view instant: the
// media playlist, the thumbnail track's image playlist and the DASH manifest.
type pdtDocuments struct{ media, image, manifest string }

func pdtGet(t *testing.T, origin *Origin, at string) pdtDocuments {
	t.Helper()
	var out pdtDocuments
	for path, into := range map[string]*string{
		"/channels/ch-a/hls/v720.m3u8":                        &out.media,
		"/channels/ch-a/hls/" + string(thumbsTrack) + ".m3u8": &out.image,
		"/channels/ch-a/dash/manifest.mpd":                    &out.manifest,
	} {
		body, response := get(t, origin, path+"?nowMS="+at)
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s = %d (%s)", path, response.Code, body)
		}
		*into = string(body)
	}
	return out
}

// attribute is the value of name on the MPD's root element.
func attribute(t *testing.T, manifest, name string) string {
	t.Helper()
	match := regexp.MustCompile(` ` + name + `="([^"]*)"`).FindStringSubmatch(manifest)
	if match == nil {
		t.Fatalf("the manifest has no @%s:\n%s", name, manifest)
	}
	return match[1]
}

// isoDuration reads an xs:duration of the form PT[nM][n.nS].
func isoDuration(t *testing.T, value string) time.Duration {
	t.Helper()
	match := regexp.MustCompile(`^PT(?:(\d+)M)?(?:([\d.]+)S)?$`).FindStringSubmatch(value)
	if match == nil {
		t.Fatalf("%q is not a PTnMnS duration", value)
	}
	var total time.Duration
	if match[1] != "" {
		minutes, _ := strconv.Atoi(match[1])
		total += time.Duration(minutes) * time.Minute
	}
	if match[2] != "" {
		seconds, _ := strconv.ParseFloat(match[2], 64)
		total += time.Duration(seconds*1000+0.5) * time.Millisecond
	}
	return total
}

// segmentTimeline is the manifest's S elements, which the lag does not move.
func segmentTimeline(manifest string) string {
	return strings.Join(regexp.MustCompile(`<S [^>]*>`).FindAllString(manifest, -1), "\n")
}

// TestALaggedPDTChannelsDocumentsAreDrawnFromWhatIsClosed is ADR-0015's
// 2026-10-25 amendment on a channel at one lag after another, in one table: what
// the media playlist, the image playlist and the DASH manifest list is what is
// closed whatever the lag, @timeShiftBufferDepth is the window plus the lag,
// @publishTime is the view instant, a view instant before the close counts the
// window back from itself, and the documents freeze while nothing closes and
// resume when something does. The window is 70 s, so that the image playlist
// lists two sheets and a window counted from the view instant loses one at the
// larger lags.
func TestALaggedPDTChannelsDocumentsAreDrawnFromWhatIsClosed(t *testing.T) {
	const window = 70 * time.Second
	c := pdtFixtureOf(t, true)
	top := c.base + 99
	writeAll := func(from, to int64) {
		c.produce(t, "a-main", from, to)
		c.produce(t, "v720", from, to)
		for sheet := int64(0); timing.SheetPosition(c.grid, sheet) < to; sheet++ {
			if position := timing.SheetPosition(c.grid, sheet); position >= from {
				c.produce(t, thumbsTrack, position, position+1)
			}
		}
	}
	writeAll(c.base, top+1)
	origin, err := NewOrigin(OriginOptions{
		Store: c.segments, Timeline: c.events, Clock: timing.NewScriptedClock(originEpoch),
		Window:            func(api.ChannelID) time.Duration { return window },
		PresentationDelay: func(api.ChannelID) time.Duration { return pdtDelay },
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	// What is closed: the window's positions up to the watermark, and the
	// sheets whose last tile is among them.
	listed := int64(window / (2 * time.Second))
	var sheets []int64
	for sheet := int64(0); timing.SheetPosition(c.grid, sheet) <= top; sheet++ {
		if timing.SheetPosition(c.grid, sheet) > top-listed {
			sheets = append(sheets, sheet)
		}
	}
	if len(sheets) < 2 {
		t.Fatalf("the window holds %d sheets, want two for the image playlist to lose one", len(sheets))
	}

	var frozen pdtDocuments
	for _, lag := range []time.Duration{300 * time.Millisecond, 2300 * time.Millisecond, 4600 * time.Millisecond,
		6600 * time.Millisecond, 31 * time.Second} {
		view := timing.InstantOfSegment(c.grid, top+1).Add(lag)
		docs := pdtGet(t, origin, millis(view))

		entries := listedEntries(docs.media)
		if first, last := entries[0].position(t), entries[len(entries)-1].position(t); int64(len(entries)) != listed ||
			first != top-listed+1 || last != top {
			t.Errorf("lag %s: the media playlist lists %d positions from %d to %d, want %d from %d to %d "+
				"(the window counted back from what is closed)", lag, len(entries), first, last, listed, top-listed+1, top)
		}
		var images []int64
		for _, line := range strings.Split(docs.image, "\n") {
			if strings.HasSuffix(line, ".jpg") {
				number, _ := strconv.ParseInt(strings.TrimSuffix(line[strings.LastIndex(line, "/")+1:], ".jpg"), 10, 64)
				images = append(images, number)
			}
		}
		if !slices.Equal(images, sheets) {
			t.Errorf("lag %s: the image playlist lists sheets %v, want %v (the window counted back from what is closed)",
				lag, images, sheets)
		}
		if got := isoDuration(t, attribute(t, docs.manifest, "timeShiftBufferDepth")); got != window+lag {
			t.Errorf("lag %s: @timeShiftBufferDepth = %s, want the window plus the lag, %s", lag, got, window+lag)
		}
		if got, want := attribute(t, docs.manifest, "publishTime"), view.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z"); got != want {
			t.Errorf("lag %s: @publishTime = %s, want the view instant, %s", lag, got, want)
		}

		// The documents stand still while nothing closes.
		if frozen.media == "" {
			frozen = docs
			continue
		}
		if docs.media != frozen.media || docs.image != frozen.image ||
			segmentTimeline(docs.manifest) != segmentTimeline(frozen.manifest) {
			t.Errorf("lag %s: a document moved with the view instant while nothing closed", lag)
		}
	}

	// A view instant before the close counts the window back from itself, so the
	// depth is the window and not less.
	before := timing.InstantOfSegment(c.grid, top+1).Add(-3 * time.Second)
	if got := isoDuration(t, attribute(t, pdtGet(t, origin, millis(before)).manifest, "timeShiftBufferDepth")); got != window {
		t.Errorf("a view instant before the close: @timeShiftBufferDepth = %s, want the window, %s", got, window)
	}

	// And they resume when the next position closes.
	writeAll(top+1, top+2)
	resumed := pdtGet(t, origin, millis(timing.InstantOfSegment(c.grid, top+2).Add(300*time.Millisecond)))
	entries := listedEntries(resumed.media)
	if last := entries[len(entries)-1].position(t); last != top+1 {
		t.Errorf("after position %d closed, the media playlist ends at %d, want %d", top+1, last, top+1)
	}
	if segmentTimeline(resumed.manifest) == segmentTimeline(frozen.manifest) {
		t.Errorf("after position %d closed, the SegmentTimeline did not move:\n%s", top+1, resumed.manifest)
	}
}
