package channel

import (
	"context"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"testing"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// refusingStore is a real store whose sessions refuse one track's bytes the way
// an archive refuses a span that contradicts what the key already holds:
// api.ErrUnwritable, which the packager reads as the end of one segment and not
// of the writer. It wraps rather than replaces, so every other track is written
// to the real store and the channel keeps running, which is what ING-12 says a
// refusal does.
type refusingStore struct {
	api.SegmentStore
	track api.TrackID
}

func (s refusingStore) OpenWrite(ctx context.Context, scope api.WriteScope) (api.SegmentWriteSession, error) {
	inner, err := s.SegmentStore.OpenWrite(ctx, scope)
	if err != nil {
		return nil, err
	}
	return refusingSession{SegmentWriteSession: inner, track: s.track}, nil
}

type refusingSession struct {
	api.SegmentWriteSession
	track api.TrackID
}

func (s refusingSession) AppendChunk(track api.TrackID, seg int64, chunk []byte) error {
	if track == s.track {
		return fmt.Errorf("segment %d of %s: %w", seg, track, api.ErrUnwritable)
	}
	return s.SegmentWriteSession.AppendChunk(track, seg, chunk)
}

// TestAStoreRefusalMovesTheChannelsRefusedCounter is A7's trigger end to end
// inside a channel (#984 gap 4): the archive refuses a track's span, and
// open_origin_segments_refused_total{channel,track} moves for that track and no
// other.
//
// The packager reports the refusal and internal/monitor counts it, and both
// halves have their own tests; the link between them is the channel's two
// forwards — stallWatch's (presence.go) and the refusal announcer's
// (stages.go) — and either could be deleted with every test still green
// (probes A1 and A2 survived). The reporter here is the one Stages hands a
// sink: announceRefusals around the node's Health, read back off /metrics.
func TestAStoreRefusalMovesTheChannelsRefusedCounter(t *testing.T) {
	t.Parallel()
	const refused api.TrackID = "v540"

	health := monitor.NewHealth(timing.NewScriptedClock(sinkEpoch))
	var channel api.ChannelID
	run := startLadderWith(t, func(o *SinkOptions) {
		channel = o.Channel
		o.Store = refusingStore{SegmentStore: o.Store, track: refused}
		o.Report = announceRefusals(health.Channel(o.Channel), slog.New(slog.DiscardHandler), o.Channel, o.Clock)
	})
	run.feed(ladderFixture(readFixture(t)))
	run.starve(2 * sinkSegment)
	if err := run.stop(); err != nil {
		t.Fatalf("Drain: %v; a refused span is the end of one segment, not of the channel (ING-12)", err)
	}

	series := regexp.MustCompile(`(?m)^open_origin_segments_refused_total\{channel="([^"]*)",track="([^"]*)"\} (\S+)$`)
	scraped := scrapeHealth(t, health)
	counted := map[api.TrackID]float64{}
	for _, match := range series.FindAllStringSubmatch(scraped, -1) {
		if api.ChannelID(match[1]) != channel {
			t.Errorf("a refused span was counted on channel %q, want %q: %s", match[1], channel, match[0])
		}
		value, err := strconv.ParseFloat(match[3], 64)
		if err != nil {
			t.Fatalf("parsing %q: %v", match[0], err)
		}
		counted[api.TrackID(match[2])] = value
	}

	if counted[refused] < 1 {
		t.Errorf("the archive refused %s's spans and open_origin_segments_refused_total{track=%q} "+
			"did not move — the counter is the only evidence a refusal happened (ING-12)\n%s",
			refused, refused, grepLines(scraped, "open_origin_segments_refused_total"))
	}
	for track, n := range counted {
		if track != refused && n != 0 {
			t.Errorf("track %s counts %v refusals; only %s's spans were refused", track, n, refused)
		}
	}
}
