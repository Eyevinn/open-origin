package channel

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// mpdPeriods finds each Period an MPD lists, whole.
var mpdPeriods = regexp.MustCompile(`(?s)<Period .*?</Period>`)

// mpdUpdatePeriod is the one header attribute an announced Period may change.
var mpdUpdatePeriod = regexp.MustCompile(` minimumUpdatePeriod="[^"]*"`)

// mpdHeader is everything an MPD says before its first Period, with
// minimumUpdatePeriod masked.
func mpdHeader(mpd string) string {
	header, _, _ := strings.Cut(mpd, "<Period ")
	return mpdUpdatePeriod.ReplaceAllString(header, "")
}

// TestARecoveryFromFillerNeverRewritesADocumentAlreadyServed is dev-1080 and
// dev-1063's B1: an encoder restarts out of a fill, and the documents served at
// one view instant before the returning feed reaches the sink are the
// documents served at that same instant after it. The re-anchor's Interval is
// pushed past every position the fill wrote (Sink.reanchor, as a new
// Configuration's handover is), so its EXT-X-DISCONTINUITY and, under
// periodPolicy "interval", its DASH Period begin at the first position the
// fill did not write. Left at the snapped anchor, HLS inserted the tag before
// a filler segment it had already listed without one, and DASH cut the end
// off a Period it had published.
//
// Two returns: one whose first IDR snaps a position behind the clock, which
// is the ordinary recovery, and one on the clock. Both policies, because the
// HLS half holds under either. Under "interval" the MPD may gain the new
// Period at the end, since a dynamic MPD announces a Period before it begins;
// what it already listed may not change.
func TestARecoveryFromFillerNeverRewritesADocumentAlreadyServed(t *testing.T) {
	t.Parallel()
	const outage = 20 * time.Second
	for _, policy := range []string{api.PeriodPerConfiguration, api.PeriodPerInterval} {
		for _, arm := range []struct {
			name   string
			behind time.Duration
		}{{"a position behind the clock", sinkSegment}, {"on the clock", 0}} {
			t.Run(policy+", "+arm.name, func(t *testing.T) {
				units := ladderFixture(readFixture(t))
				run := startLadderWith(t, func(o *SinkOptions) {
					filled(o)
					o.PeriodPolicy = func(api.ChannelID) string { return policy }
				})
				origin := originOver(t, run)
				run.feed(units)
				run.starve(outage)

				now := "?nowMS=" + strconv.FormatInt(run.clock.Now().UnixMilli(), 10)
				documents := []string{
					"/channels/ch-a/hls/v720.m3u8", "/channels/ch-a/dash/timeline.mpd", "/channels/ch-a/dash/manifest.mpd",
				}
				before := map[string]string{}
				for _, path := range documents {
					before[path] = string(fetch(t, origin, path+now))
				}
				run.feed(restartedAfter(units, outage-arm.behind))
				for _, path := range documents {
					after := string(fetch(t, origin, path+now))
					same := after == before[path]
					if policy == api.PeriodPerInterval && strings.HasSuffix(path, ".mpd") {
						// The re-anchor's rows are stamped no later than the
						// clock (B2), so at this instant the MPD already
						// announces the Period that begins at the next cell,
						// and its header's update period shortens for it. A
						// dynamic MPD may append; every Period it listed
						// stays as it was, and so does every other attribute
						// of the header. Where the new one begins, past
						// everything listed, is the check after the run.
						was, is := mpdPeriods.FindAllString(before[path], -1), mpdPeriods.FindAllString(after, -1)
						same = len(was) > 0 && len(is) >= len(was) && slices.Equal(was, is[:len(was)]) &&
							mpdHeader(before[path]) == mpdHeader(after)
					}
					if !same {
						t.Errorf("%s at one view instant changed when the feed returned:\nbefore:\n%s\nafter:\n%s",
							path, before[path], after)
					}
				}
				if err := run.stop(); err != nil {
					t.Fatalf("Drain: %v", err)
				}

				// And the boundary is where the content breaks: the first
				// position the fill did not write.
				var reach int64 = -1
				for _, segment := range run.states.filled["v720"] {
					reach = max(reach, segment)
				}
				reanchors := 0
				for _, event := range channelEvents(t, run.events) {
					opened, ok := event.(api.IntervalOpened)
					if !ok || opened.IntervalID < 2 {
						continue
					}
					reanchors++
					if got := timing.SegmentAt(ladderGrid(), opened.Anchor.At); got != reach+1 {
						t.Errorf("Interval %d begins at position %d, want %d, the first the fill did not write",
							opened.IntervalID, got, reach+1)
					}
				}
				if reanchors != 1 || reach < 0 {
					t.Fatalf("the restart opened %d re-anchored Intervals over a fill reaching %d; want one over a fill, "+
						"or this test measured nothing", reanchors, reach)
				}
			})
		}
	}
}

// TestWhatFollowsARecoveryFromFillerSortsAfterIt is dev-1063's B2. The Interval a
// recovery from filler opens is pushed past every position the fill wrote, and
// on a recovery the fill has written the cell the clock is in, so its Anchor is
// up to one cell ahead of the clock. Its rows were stamped there too, and every
// row the channel appended at the clock inside that cell sorted ahead of them.
// A reconfiguration's Configuration then opened before the Interval in front
// of it, the projection read an Interval opening under a Configuration no
// longer in force, and every manifest answered 500 for good (dev-222's failure,
// reached from the other side). A stop left the Interval open after the
// channel stopped, and a resumed run's opening rows came before its
// predecessor's last ones.
//
// Each arm follows the recovery inside that cell, at the same clock reading.
// The rows the timing lock reads are never stamped after the clock, the lock
// projects, and both protocols answer.
func TestWhatFollowsARecoveryFromFillerSortsAfterIt(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name    string
		running bool
		follow  func(t *testing.T, run *starvedRun, back []api.MediaUnit) *starvedRun
	}{
		{"a reconfiguration", true, func(_ *testing.T, run *starvedRun, back []api.MediaUnit) *starvedRun {
			run.feedUnits(back[reconfigureBoundary:])
			return run
		}},
		{"a stop", false, func(t *testing.T, run *starvedRun, _ []api.MediaUnit) *starvedRun {
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}
			return run
		}},
		{"a resume", true, func(t *testing.T, run *starvedRun, _ []api.MediaUnit) *starvedRun {
			if err := run.stop(); err != nil {
				t.Fatalf("Drain: %v", err)
			}
			next := resumedOn(t, run)
			next.feedUnits(reconfigureUnits(next.clock.Now())[:reconfigureBoundary])
			return next
		}},
	} {
		t.Run(arm.name, func(t *testing.T) {
			run := startLadderWith(t, func(o *SinkOptions) {
				filled(o)
				o.Tracks = declaredFixtureTracks()
			})
			run.feedUnits(reconfigureUnits(sinkEpoch)[:reconfigureBoundary])
			run.starve(fillTimeout + 3*sinkSegment)

			// The encoder restarts, PTS from zero, three seconds behind the
			// clock, and it re-anchors out of the fill.
			back := reconfigureUnits(run.clock.Now().Add(-3 * time.Second))
			run.feedUnits(back[:reconfigureBoundary])
			run = arm.follow(t, run, back)

			now, pushed := run.clock.Now(), false
			for _, event := range channelEvents(t, run.events) {
				switch row := event.(type) {
				case api.IntervalOpened:
					pushed = pushed || (row.IntervalID > 1 && row.Anchor.At.After(now))
				case api.IntervalClosed, api.ConfigurationOpened, api.StateChange:
				default:
					continue
				}
				if event.At().After(now) {
					t.Errorf("%T is stamped %s, after the clock's %s: whatever the channel appends at the "+
						"clock before then sorts ahead of it", event, event.At().Sub(sinkEpoch), now.Sub(sinkEpoch))
				}
			}
			if !pushed {
				t.Fatalf("no re-anchored Interval begins after the clock's %s; this test measured nothing",
					now.Sub(sinkEpoch))
			}

			if arm.running {
				run.starve(3 * sinkSegment)
				if _, err := api.TimingLockAt(channelEvents(t, run.events), run.clock.Now()); err != nil {
					t.Errorf("TimingLockAt %s: %v", run.clock.Now().Sub(sinkEpoch), err)
				}
			}
			origin := originOver(t, run)
			for _, path := range []string{"/channels/ch-a/hls/v720.m3u8", "/channels/ch-a/dash/manifest.mpd"} {
				fetch(t, origin, path)
			}
		})
	}
}

// resumedOn is a second run on prior's store and log, from prior's instant and
// under the same declaration: the channel restarted in process, resuming its
// Configuration over the log it ran on.
func resumedOn(t *testing.T, prior *starvedRun) *starvedRun {
	t.Helper()

	clock := timing.NewScriptedClock(prior.clock.Now())
	run := startLadderWith(t, func(o *SinkOptions) {
		filled(o)
		o.Tracks = declaredFixtureTracks()
		o.Store, o.Timeline, o.Clock = prior.segments, prior.events, clock
	})
	run.segments, run.events, run.clock = prior.segments, prior.events, clock
	return run
}
