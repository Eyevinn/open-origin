//go:build live

package live

import (
	"bytes"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file is #559's lane: a running channel reloaded onto a larger
// segmentDuration. d is a restart field, so the reapply rebuilds the channel
// over the in-process log that survives it, and the rebuilt channel mints a
// Configuration on a new grid. Its predecessor's handover is a position on the
// old grid, and compared raw with a position on the new one it pushed the new
// Interval to 2083: the channel went on running and wrote nothing, filler
// included, until the process restarted. No other lane changes d across a
// restart.

// reloadedSegmentDuration is the d the lane reloads the ladder onto, twice
// ladderSegmentDuration so the feed's two-second GOP still puts an IDR on every
// boundary of the new grid.
const reloadedSegmentDuration = 2 * ladderSegmentDuration

var configuredTrackSegment = regexp.MustCompile(`/([0-9]+)/v720/([0-9]+)\.m4s$`)

// TestASegmentDurationReloadKeepsWritingNearTheWallClock reloads a live ladder
// from d = 2 s to 4 s with SIGHUP and requires the Configuration the rebuild
// mints to be anchored at the reload and to be written at the wall clock, as
// both renderers list it.
func TestASegmentDurationReloadKeepsWritingNearTheWallClock(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	h.expectsDiscards("sink", "the reload restarts the channel on a new segment duration: units past "+
		"the old generation's stop boundary and below the new one's handover are dropped: 488 units in "+
		"the run that first counted it")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	// A running channel, not one that has only just opened: the first
	// Configuration has published segments before the reload, so the handover
	// the rebuild is pushed past is one a client has already been told about.
	h.WaitFor(20*time.Second, "v720.m3u8 listing the first Configuration", func() (bool, string, error) {
		positions, body, err := mediaPositions(h, "v720")
		return err == nil && len(positions) >= 3, body, err
	})

	before, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the scenario document: %v", err)
	}
	stated := fmt.Sprintf("segmentDuration: %q", ladderSegmentDuration.String())
	if !bytes.Contains(before, []byte(stated)) {
		t.Fatalf("the ladder scenario no longer declares %s; this lane edits that field:\n%s", stated, before)
	}
	reloaded := bytes.ReplaceAll(before, []byte(stated),
		[]byte(fmt.Sprintf("segmentDuration: %q", reloadedSegmentDuration.String())))
	if err := os.WriteFile(h.configPath, reloaded, 0o600); err != nil {
		t.Fatal(err)
	}
	h.expectsDiscards("timing", "the reload rebuilds the ladder, so the old pipeline's stage is cancelled with "+
		"media still held ahead of the clock, and the rebuilt one starts again on the live feed (#658)")
	if err := h.node.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("signalling the node: %v", err)
	}
	reloadedAt := time.Now()
	h.WaitFor(30*time.Second, "a reapply that rebuilds the ladder", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, "rebuilt=1"), tail(log), nil
	})

	// The Configuration on the new grid, and where its numbering took over. The
	// stream puts the anchor at the cell the rebuilt channel's first unit
	// arrived in, and nothing on the log is in front of it to push it past.
	ticks := reloadedSegmentDuration.Nanoseconds() * 240000 / int64(time.Second)
	var configID int64
	var anchored time.Time
	h.WaitFor(30*time.Second, "a Configuration on the reloaded grid with an Interval", func() (bool, string, error) {
		records := timelineRecords(t, h)
		configID = 0
		for _, record := range recordsOfType(records, "configuration.opened") {
			grid, _ := record.Payload["grid"].(map[string]any)
			if d, _ := grid["segmentDuration"].(float64); int64(d) == ticks {
				id, _ := record.Payload["configID"].(float64)
				configID = int64(id)
			}
		}
		for _, record := range recordsOfType(records, "interval.opened") {
			if id, _ := record.Payload["configID"].(float64); configID != 0 && int64(id) == configID {
				anchor, _ := record.Payload["anchor"].(map[string]any)
				raw, _ := anchor["at"].(string)
				if at, parseErr := time.Parse(time.RFC3339Nano, raw); parseErr == nil {
					anchored = at
					return true, raw, nil
				}
			}
		}
		return false, fmt.Sprintf("configID=%d", configID), nil
	})
	if lag := anchored.Sub(reloadedAt); lag < -2*reloadedSegmentDuration || lag > 3*reloadedSegmentDuration {
		t.Fatalf("Configuration %d's Interval anchored at %s, %s from the reload at %s; want within a few %s",
			configID, anchored.UTC().Format(time.RFC3339), lag, reloadedAt.UTC().Format(time.RFC3339),
			reloadedSegmentDuration)
	}

	// HLS: the media playlist lists the new Configuration's segments up to the
	// wall clock, and every one it lists is served.
	var listed []Position
	var newest time.Time
	h.WaitFor(6*reloadedSegmentDuration, "v720.m3u8 listing the reloaded Configuration near the wall clock",
		func() (bool, string, error) {
			positions, body, err := mediaPositions(h, "v720")
			if err != nil {
				return false, body, err
			}
			listed = listed[:0]
			newest = time.Time{}
			for _, position := range positions {
				id, number, ok := configuredSegment(position.URI)
				if !ok || id != configID || position.Gap {
					continue
				}
				listed = append(listed, position)
				newest = time.Unix(0, 0).Add(time.Duration(number) * reloadedSegmentDuration)
			}
			return len(listed) >= 2 && time.Since(newest) < 3*reloadedSegmentDuration,
				fmt.Sprintf("configID=%d listed=%d newest=%s\n%s", configID, len(listed), newest, body), nil
		})
	report, err := ProbeAvailability(t.Context(), h.public, listed)
	requireCompleteAvailability(t, "reloaded v720", listed, report, err)

	// DASH: the newest Period is the new Configuration's, on the new d, and the
	// segment its template puts one whole d behind the wall clock is served.
	mpdURL := h.publicBase + "/channels/ladder/dash/manifest.mpd"
	template := fmt.Sprintf(`media="../%d/v720/$Number$.m4s"`, configID)
	duration := fmt.Sprintf(`duration="%d"`, ticks)
	var fetched string
	h.WaitFor(6*reloadedSegmentDuration, "the MPD's newest Period on the reloaded grid, served at the wall clock",
		func() (bool, string, error) {
			body, status, err := h.get(h.public, mpdURL)
			if err != nil || status != 200 {
				return false, fmt.Sprintf("status=%d\n%s", status, body), err
			}
			period := newestPeriod(body)
			if !strings.Contains(period, fmt.Sprintf(`id="cfg-%d"`, configID)) ||
				!strings.Contains(period, template) || !strings.Contains(period, duration) {
				return false, period, nil
			}
			number := time.Since(time.Unix(0, 0))/reloadedSegmentDuration - 2
			segment := mustURL(mpdURL).ResolveReference(mustURL(fmt.Sprintf("../%d/v720/%d.m4s", configID, number)))
			fetched = segment.String()
			_, status, err = h.get(h.public, fetched)
			return err == nil && status == 200, fmt.Sprintf("GET %s = %d\n%s", fetched, status, period), err
		})

	h.persistReport("segment-duration-reload", map[string]any{
		"reloadedAt":      reloadedAt,
		"configID":        configID,
		"anchoredAt":      anchored,
		"segmentDuration": reloadedSegmentDuration,
		"hlsListed":       len(listed),
		"hlsNewest":       newest,
		"dashFetched":     fetched,
		"availability":    report,
	})
	h.Close()
}

// configuredSegment reads the Configuration and the grid position out of a
// v720 segment URI.
func configuredSegment(uri string) (configID, number int64, ok bool) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return 0, 0, false
	}
	match := configuredTrackSegment.FindStringSubmatch(parsed.Path)
	if match == nil {
		return 0, 0, false
	}
	configID, _ = strconv.ParseInt(match[1], 10, 64)
	number, _ = strconv.ParseInt(match[2], 10, 64)
	return configID, number, true
}
