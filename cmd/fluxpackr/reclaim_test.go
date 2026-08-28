package main

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// This file is the composition root's half of crash recovery: the exact
// startup log sentence `reclaimSegDir` produces for each outcome the sweep
// can report — silent on a RAM-only node or a clean volume, an ERROR that
// names both the cost and the errno on failure, "kept" versus "reclaimed"
// never sharing a line even when a crash restart produces both in one pass,
// a stray or unmarked directory called out rather than folded into a false
// "reclaimed" count, and the configured-channel list the root hands the
// sweep. internal/store's reclaim_test.go (same basename) is the sweep
// engine itself: what actually gets unlinked, kept, or adopted on disk.

// stubSweeper records what the composition root asked for and answers with what
// a test wants it to have found. Hand-written, no mocking framework: the two
// things worth asserting are which channels the root named and which sentence
// each Reclamation produces, and neither needs a real volume.
type stubSweeper struct {
	asked  []api.ChannelID
	called int
	result store.Reclamation
	err    error
}

func (s *stubSweeper) Put(api.TrackRef, int64, []byte) error { return nil }

func (s *stubSweeper) ReclaimPreviousRuns(configured []api.ChannelID) (store.Reclamation, error) {
	s.called++
	s.asked = configured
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

// TestARamOnlyNodeSweepsNothing: openSpill returns a nil store.WriteThrough when
// no segdir is configured, and a node with no directory has no directory to
// sweep. The assertion is that the path is silent as well as safe — a startup
// line about a spill directory on a node that has none is a line an operator
// has to work out the meaning of.
func TestARamOnlyNodeSweepsNothing(t *testing.T) {
	logger, logged := captureLog(t)
	reclaimSegDir(logger, nil, configWithChannels("demo"))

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

	reclaimSegDir(logger, sweeper, configWithChannels("demo"))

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

	reclaimSegDir(logger, sweeper, configWithChannels("demo"))

	line := logged.String()
	if strings.Contains(line, "reclaimed a previous run") {
		t.Errorf("a sweep that reclaimed nothing announced a reclamation:\n%s", line)
	}
	if !strings.Contains(line, "left alone") {
		t.Errorf("the stray entry was not mentioned at all:\n%s", line)
	}
}

// TestKeptPacksAreAnnouncedWithTheirBytesAndNotAsAReclamation is the line the
// SIGKILL defect would have needed to exist. After a crash the usual outcome is
// packs kept and none reclaimed, and the two facts must not share a message: an
// operator reading "reclaimed ... packs=0" over a restart that in fact carried a
// window of DVR media forward learns the opposite of what happened.
//
// The bytes are asserted because they are the half that closes the original
// defect from the other side: kept media is counted against the quota, so a
// spill gauge that starts at a number rather than at zero has a sentence in the
// log that accounts for it.
func TestKeptPacksAreAnnouncedWithTheirBytesAndNotAsAReclamation(t *testing.T) {
	logger, logged := captureLog(t)
	sweeper := &stubSweeper{result: store.Reclamation{Kept: 4, KeptBytes: 8326677}}

	reclaimSegDir(logger, sweeper, configWithChannels("ladder"))

	line := logged.String()
	if strings.Contains(line, "reclaimed a previous run") {
		t.Errorf("a sweep that only kept packs announced a reclamation:\n%s", line)
	}
	for _, want := range []string{"kept a previous run's committed packs", "packs=4", "bytes=8326677"} {
		if !strings.Contains(line, want) {
			t.Errorf("the kept-packs line does not mention %q:\n%s", want, line)
		}
	}
}

// TestACrashRestartReportsBothHalvesSeparately: the sweep after a SIGKILL
// unlinks the footer-less packs and keeps the committed ones in the same pass,
// and an operator needs both numbers. One line with both would have to choose a
// verb for a sweep that did two opposite things.
func TestACrashRestartReportsBothHalvesSeparately(t *testing.T) {
	logger, logged := captureLog(t)
	sweeper := &stubSweeper{result: store.Reclamation{Packs: 2, Bytes: 939742, Kept: 2, KeptBytes: 7386935}}

	reclaimSegDir(logger, sweeper, configWithChannels("ladder"))

	line := logged.String()
	if !strings.Contains(line, "reclaimed a previous run's unusable packs") {
		t.Errorf("the footer-less half was not reported:\n%s", line)
	}
	if !strings.Contains(line, "kept a previous run's committed packs") {
		t.Errorf("the committed half was not reported:\n%s", line)
	}
	if strings.Contains(line, "level=ERROR") || strings.Contains(line, "level=WARN") {
		t.Errorf("an ordinary crash recovery was reported as a problem:\n%s", line)
	}
}

// TestASweptCleanDirectoryIsSilent: the steady state is a node restarting onto
// a volume it already emptied, and it has nothing to say about that.
func TestASweptCleanDirectoryIsSilent(t *testing.T) {
	logger, logged := captureLog(t)

	reclaimSegDir(logger, &stubSweeper{}, configWithChannels("demo"))

	if logged.Len() != 0 {
		t.Errorf("a sweep with nothing to do logged:\n%s", logged)
	}
}

// TestAnUnmarkedDirectoryIsReportedAsUntouched. Adoption is the one outcome
// where the node deliberately leaves the quota understating the volume for one
// run, so it is a Warn and it says that nothing was counted — an operator who
// reads it and does nothing has chosen the delay knowingly.
func TestAnUnmarkedDirectoryIsReportedAsUntouched(t *testing.T) {
	logger, logged := captureLog(t)
	sweeper := &stubSweeper{result: store.Reclamation{Adopted: true, Foreign: 3}}

	reclaimSegDir(logger, sweeper, configWithChannels("demo"))

	line := logged.String()
	if !strings.Contains(line, "level=WARN") {
		t.Errorf("an unmarked directory was not reported at WARN:\n%s", line)
	}
	if !strings.Contains(line, "nothing was counted") {
		t.Errorf("the adoption line does not say the quota is short:\n%s", line)
	}
}

// TestTheSweepIsToldWhichChannelsAreConfigured is the wiring, and it is worth
// its own test because the two halves are written apart: the root names the
// channels whose media may stay, the tier decides pack by pack, and a root that
// swept with nil would delete every channel's committed window with both halves
// individually correct.
//
// The list is *configured* channels rather than resumable ones, which is the
// correction the SIGKILL defect forced: the old projection answered "none" on
// every start, because internal/timeline's log does not outlive the process.
func TestTheSweepIsToldWhichChannelsAreConfigured(t *testing.T) {
	logger, _ := captureLog(t)
	sweeper := &stubSweeper{}

	reclaimSegDir(logger, sweeper, configWithChannels("ladder", "demo"))

	if sweeper.called != 1 {
		t.Fatalf("the sweep ran %d times, want once", sweeper.called)
	}
	got := map[api.ChannelID]bool{}
	for _, id := range sweeper.asked {
		got[id] = true
	}
	if len(got) != 2 || !got["ladder"] || !got["demo"] {
		t.Fatalf("the sweep was told %v is configured, want both channels", sweeper.asked)
	}
}
