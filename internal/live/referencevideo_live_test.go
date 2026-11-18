//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// Concern: a declared reference video that is not the first declared (#1664,
// TIME-8's note), on a real two-rendition feed.

// TestADeclaredReferenceNotFirstAnchorsTheChannel is #1664's criterion 1 on the
// two-encoder ladder: lo's v540, the second video the channel declares (inputs
// in name order), is marked `reference: true`. One ffmpeg writes both legs
// frame by frame together (startLadderEncoder), so the legs' first keyframes
// arrive within a segment of each other and the channel anchors on the
// reference's, whichever comes first. hi is stamped 10 ms late, inside the band
// (a frame late), so its keyframes still open their positions on lo's map.
//
// The row states v540 (criterion 3), and every Interval the channel opens is
// anchored on one of lo's keyframes, none on hi's, which sit 10 ms off them:
// only the reference opens an Interval (decision 31). Under today's rule, the
// field ignored, v1080 is the reference: the anchor sits on hi's keyframes, and
// lo, 10 ms early on that map, is placed at the anchor (#1451's early-sibling
// case, fixed for the anchor by #1938), so the anchors' instants, not a lost
// GOP, tell the two apart. No jitter and no step, so the teardown sweep holds the channel to no
// re-anchor, nothing refused, filled or dropped on either leg.
func TestADeclaredReferenceNotFirstAnchorsTheChannel(t *testing.T) {
	t.Parallel()
	const (
		d      = 2 * time.Second
		frame  = 40 * time.Millisecond
		gop    = 50 // the harness encoders' keyframe cadence, in frames
		settle = 4  // segments on air the lane reads
		late   = 10 * time.Millisecond
		tick   = 90 // 90 kHz ticks per millisecond
	)
	const plain = `{name: "v540", kind: "video", bandwidth: 900000}`
	if !strings.Contains(twoLegLadderDocument, plain) {
		t.Fatalf("the two-leg ladder document no longer declares %s, which the lane marks", plain)
	}
	body := strings.Replace(twoLegLadderDocument, plain,
		`{name: "v540", kind: "video", bandwidth: 900000, reference: true}`, 1)
	h := newHarnessFromBody(t, "twoencoders", []byte(body), feedChoice{coldStart: true})
	h.startLadderEncoder(
		ladderLeg{input: "hi", size: "640x360", audio: true, offset: late},
		ladderLeg{input: "lo", size: "320x180"},
	)
	waitForLiveChannel(t, h, "twoencoders", "v1080", "v540", "a-main")
	h.WaitFor(settle*d+10*time.Second, fmt.Sprintf("%d segments through both taps", settle), func() (bool, string, error) {
		hi, lo := len(h.taps["hi"].videoPTS()), len(h.taps["lo"].videoPTS())
		want := int((settle*d + d) / frame)
		return hi >= want && lo >= want, fmt.Sprintf("hi=%d lo=%d", hi, lo), nil
	})

	records := timelineRecords(t, h)
	opened := 0
	for _, record := range recordsOfType(records, "configuration.opened") {
		if record.Channel != "twoencoders" {
			continue
		}
		opened++
		if got, _ := record.Payload["referenceVideo"].(string); got != "v540" {
			t.Errorf("Configuration %v states reference %q, want v540, the track the channel marked",
				record.Payload["configID"], got)
		}
	}
	if opened == 0 {
		t.Fatal("the channel logged no configuration.opened")
	}

	lo := h.taps["lo"].videoPTS()
	key := int64(gop*frame/time.Millisecond) * tick
	intervals := openedIntervals(t, h, "twoencoders")
	if len(intervals) == 0 {
		t.Fatal("the channel opened no Interval")
	}
	for _, interval := range intervals {
		if interval.Timescale <= 0 {
			t.Fatalf("an Interval anchored at %v in a Configuration with no timescale", interval.Anchor)
		}
		off := (interval.Anchor.PTS*90000/interval.Timescale - lo[0]) % key
		if off > key/2 {
			off -= key
		} else if off < -key/2 {
			off += key
		}
		if off < -tick || off > tick {
			t.Errorf("an Interval opened at %s anchored %.1f ms off lo's keyframes, want within 1 ms: only the "+
				"declared reference, v540, opens an Interval (decision 31)", interval.Logged.Format(time.RFC3339Nano),
				float64(off)/tick)
		}
	}
	t.Logf("the channel opened %d Interval(s), each on lo's keyframes", len(intervals))
}
