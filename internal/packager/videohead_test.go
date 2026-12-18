package packager

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport/timingshapes"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// Concern: when a late video head is recorded (#1937): past half a frame, and
// only where the previous position's media ends before it.

// TestAVideoHeadPastHalfAFrameIsRecordedOnlyOverAGap is #1937: a late step
// lands the next IDR 2,970 ticks past d·N on a 3,003-tick frame and the stage
// re-anchors there. The head was judged against the whole mean step, as
// audio's is (#1737), so no row stated it and law 7 read an unrecorded tfdt
// gap. A video head counts once it is beyond half the mean step (user,
// 2026-11-12), but only where the previous position's media ends before it
// (user, 2026-11-16): keyframes 2,000 ticks late on a 3,600-tick frame, which
// the previous position's last frame runs up to, lose nothing and get no row.
func TestAVideoHeadPastHalfAFrameIsRecordedOnlyOverAGap(t *testing.T) {
	for _, tc := range []struct {
		shape string
		gap   bool
	}{
		{shape: "#1937 ", gap: true},
		{shape: "keyframes 2000 ticks late on their own", gap: false},
	} {
		named := timingshapes.Named()
		i := slices.IndexFunc(named, func(f timingshapes.Feed) bool { return strings.HasPrefix(f.Name, tc.shape) })
		if i < 0 {
			t.Fatalf("no named shape starts %q", tc.shape)
		}
		f := named[i]
		placed := identityPlace(t, f)
		trackGrid, err := placed[0].Grid.Track(timing.VideoTimescale)
		if err != nil {
			t.Fatal(err)
		}
		frame := int64(timing.VideoTimescale) * f.Rate.Den / f.Rate.Num
		for _, policy := range identityPolicies(f) {
			written := identityPackage(t, f, placed, policy)
			heads := 0
			prevSeg, prevEnd := int64(-1), int64(0)
			for _, seg := range writtenSegments(written, timingshapes.V720) {
				body, _ := written.segment(timingshapes.V720, seg)
				samples := allSamples(t, body)
				tfdt := int64(samples[0].DecodeTime)
				head := tfdt - trackGrid.PresentationStart(seg)
				gap := prevSeg == seg-1 && prevEnd < tfdt
				prevSeg, prevEnd = seg, tfdt
				for _, s := range samples {
					prevEnd += int64(s.Dur)
				}
				if 2*head <= frame || gap != tc.gap {
					continue
				}
				heads++
				want := time.Duration(head * int64(time.Second) / timing.VideoTimescale)
				rows := slices.DeleteFunc(written.concealedOn(timingshapes.V720),
					func(row api.SegmentConcealed) bool { return row.Position != seg })
				switch {
				case gap && (len(rows) != 1 || rows[0].Shortfall < want):
					t.Errorf("%s, %s: v720 position %d opens %d ticks past d·N, beyond half its %d-tick frame,"+
						" over a tfdt gap; rows %+v, want one stating at least %v", f.Name, policy, seg, head, frame, rows, want)
				case !gap && len(rows) != 0:
					t.Errorf("%s, %s: v720 position %d opens %d ticks past d·N with no tfdt gap before it;"+
						" rows %+v, want none", f.Name, policy, seg, head, rows)
				}
			}
			if heads == 0 {
				t.Fatalf("%s, %s: no v720 position opens beyond half a frame past d·N (gap %v); the shape no longer reaches #1937's case",
					f.Name, policy, tc.gap)
			}
		}
	}
}
