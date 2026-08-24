package main

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// stubHistory is a hand-written channelHistory (no mocking framework): canned
// events per channel, and a canned failure, because the two answers this
// projection has to get right are "a log that holds a Configuration" and "a log
// that cannot be read" — neither of which a real in-process timeline reaches at
// startup.
type stubHistory struct {
	events map[api.ChannelID][]api.TimelineEvent
	fail   map[api.ChannelID]error
}

func (h stubHistory) QueryChannel(channel api.ChannelID, _, _ time.Time) ([]api.TimelineEvent, error) {
	if err := h.fail[channel]; err != nil {
		return nil, err
	}
	return h.events[channel], nil
}

// stubSweeper records what the composition root asked for and answers with what
// a test wants it to have found.
type stubSweeper struct {
	asked  []api.ChannelID
	called int
	result store.Reclamation
	err    error
}

func (s *stubSweeper) Put(api.TrackRef, int64, []byte) error { return nil }

func (s *stubSweeper) ReclaimPreviousRuns(resumable []api.ChannelID) (store.Reclamation, error) {
	s.called++
	s.asked = resumable
	return s.result, s.err
}

func configWithChannels(ids ...api.ChannelID) *config.Config {
	cfg := &config.Config{Channels: map[api.ChannelID]config.ChannelConfig{}}
	cfg.Node.SegDir = "/var/lib/fluxpackr/segments"
	for _, id := range ids {
		cfg.Channels[id] = config.ChannelConfig{}
	}
	return cfg
}

func captureLog(t *testing.T) (*slog.Logger, *bytes.Buffer) {
	t.Helper()

	var out bytes.Buffer
	return slog.New(slog.NewTextHandler(&out, &slog.HandlerOptions{Level: slog.LevelDebug})), &out
}

// TestAChannelWithNoHistoryCannotResumeItsMedia is the check the whole sweep
// rests on, and it is a check rather than an assumption on purpose: the
// outline's premise — a new ConfigID every run, so no old pack is addressable —
// is not what internal/channel does. nextConfigID reuses the prior ConfigID
// when the stream matches the log, so what makes today's packs dead is that the
// log is empty at startup, not that the ConfigID is new.
func TestAChannelWithNoHistoryCannotResumeItsMedia(t *testing.T) {
	logger, _ := captureLog(t)
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)

	history := stubHistory{
		events: map[api.ChannelID][]api.TimelineEvent{
			// A channel whose log survived the restart: it can project a
			// Configuration, so it can mint the ConfigID that addresses the
			// packs already on the volume.
			"resumed": {api.ConfigurationOpened{
				ConfigID: 4,
				Tracks:   []api.TrackID{"v0"},
				Opened:   now.Add(-time.Hour),
			}},
			// A channel with rows but no Configuration open: nothing to resume.
			"empty": nil,
		},
	}

	got := channelsThatMayResume(logger, history, configWithChannels("resumed", "empty"), now)
	if len(got) != 1 || got[0] != api.ChannelID("resumed") {
		t.Fatalf("channelsThatMayResume = %v, want only [resumed]", got)
	}
}

// TestAHistoryThatCannotBeReadKeepsItsMedia: the only safe answer to "can this
// channel still claim these bytes" is yes when nobody knows. An unreadable log
// that read as "no history" would turn a projection failure into a delete.
func TestAHistoryThatCannotBeReadKeepsItsMedia(t *testing.T) {
	logger, logged := captureLog(t)
	history := stubHistory{fail: map[api.ChannelID]error{"broken": errors.New("the log is unavailable")}}

	got := channelsThatMayResume(logger, history, configWithChannels("broken"), time.Now())
	if len(got) != 1 || got[0] != api.ChannelID("broken") {
		t.Fatalf("channelsThatMayResume = %v, want [broken] — an unreadable log is not an empty one", got)
	}
	if !strings.Contains(logged.String(), "could not be projected") {
		t.Errorf("nothing was logged about the unreadable history:\n%s", logged)
	}
}

// TestAnUnconfiguredChannelsMediaIsNotKept. The other direction, and it is the
// one that frees a volume: an operator who removed a channel from the file has
// said its media is finished, and no channel will ever run to claim it.
func TestAnUnconfiguredChannelsMediaIsNotKept(t *testing.T) {
	logger, _ := captureLog(t)
	history := stubHistory{
		events: map[api.ChannelID][]api.TimelineEvent{
			"gone": {api.ConfigurationOpened{ConfigID: 2, Opened: time.Now().Add(-time.Hour)}},
		},
	}

	if got := channelsThatMayResume(logger, history, configWithChannels("still-here"), time.Now()); len(got) != 0 {
		t.Fatalf("channelsThatMayResume = %v, want none — neither channel can claim anything", got)
	}
}

// TestARamOnlyNodeSweepsNothing: openSpill returns a nil store.WriteThrough when
// no segdir is configured, and a node with no directory has no directory to
// sweep. The assertion is that the path is silent as well as safe — a startup
// line about a spill directory on a node that has none is a line an operator
// has to work out the meaning of.
func TestARamOnlyNodeSweepsNothing(t *testing.T) {
	logger, logged := captureLog(t)
	reclaimSegDir(logger, nil, stubHistory{}, configWithChannels("demo"), time.Now())

	if logged.Len() != 0 {
		t.Errorf("a RAM-only node logged about reclaiming a spill directory:\n%s", logged)
	}
}

// TestAFailedReclamationIsLoudAndNamesWhatItCosts. A disk problem costs depth
// and never liveness, so nothing here returns an error — which is exactly why
// the log line has to carry the consequence rather than only the errno. A
// sweep that failed quietly is the quota understating the volume for the life
// of the process, which is the defect this whole path removes.
func TestAFailedReclamationIsLoudAndNamesWhatItCosts(t *testing.T) {
	logger, logged := captureLog(t)
	sweeper := &stubSweeper{
		result: store.Reclamation{Packs: 2, Bytes: 4096},
		err:    errors.New("permission denied"),
	}

	reclaimSegDir(logger, sweeper, stubHistory{}, configWithChannels("demo"), time.Now())

	line := logged.String()
	if !strings.Contains(line, "level=ERROR") {
		t.Errorf("a failed reclamation was not logged at ERROR:\n%s", line)
	}
	for _, want := range []string{"quota now understates", "permission denied", "packs_reclaimed=2"} {
		if !strings.Contains(line, want) {
			t.Errorf("the failure line does not mention %q:\n%s", want, line)
		}
	}
}

// TestAStrayFileIsNotReportedAsAReclamation. Found by running the node rather
// than by reading the code: a file an operator left in segdir is a permanent
// condition, so a single line carrying both facts would announce "reclaimed a
// previous run's packs ... packs=0" on every start for as long as that file
// exists. A startup line that is false on most starts is a line an operator
// stops reading.
func TestAStrayFileIsNotReportedAsAReclamation(t *testing.T) {
	logger, logged := captureLog(t)
	sweeper := &stubSweeper{result: store.Reclamation{Foreign: 1}}

	reclaimSegDir(logger, sweeper, stubHistory{}, configWithChannels("demo"), time.Now())

	line := logged.String()
	if strings.Contains(line, "reclaimed a previous run's packs") {
		t.Errorf("a sweep that reclaimed nothing announced a reclamation:\n%s", line)
	}
	if !strings.Contains(line, "left alone") {
		t.Errorf("the stray entry was not mentioned at all:\n%s", line)
	}
}

// TestASweptCleanDirectoryIsSilent: the steady state is a node restarting onto
// a volume it already emptied, and it has nothing to say about that.
func TestASweptCleanDirectoryIsSilent(t *testing.T) {
	logger, logged := captureLog(t)

	reclaimSegDir(logger, &stubSweeper{}, stubHistory{}, configWithChannels("demo"), time.Now())

	if logged.Len() != 0 {
		t.Errorf("a sweep with nothing to do logged:\n%s", logged)
	}
}

// TestTheSweepIsToldWhichChannelsMayResume is the wiring, and it is worth its
// own test because the two halves are written apart: the projection decides,
// the tier obeys, and a root that computed the list and then swept with nil
// would delete a resumed channel's window with both halves individually
// correct.
func TestTheSweepIsToldWhichChannelsMayResume(t *testing.T) {
	logger, _ := captureLog(t)
	now := time.Now()
	sweeper := &stubSweeper{}
	history := stubHistory{
		events: map[api.ChannelID][]api.TimelineEvent{
			"resumed": {api.ConfigurationOpened{ConfigID: 9, Opened: now.Add(-time.Minute)}},
		},
	}

	reclaimSegDir(logger, sweeper, history, configWithChannels("resumed", "fresh"), now)

	if sweeper.called != 1 {
		t.Fatalf("the sweep ran %d times, want once", sweeper.called)
	}
	if len(sweeper.asked) != 1 || sweeper.asked[0] != api.ChannelID("resumed") {
		t.Fatalf("the sweep was told %v may resume, want [resumed]", sweeper.asked)
	}
}
