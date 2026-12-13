package channel

import (
	"crypto/sha256"
	"database/sql"
	"io"
	"maps"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: a node restart over the timeline's database (HA-1, #2259).
// The log survives the process and the checkpoints beside it do not, so the
// second process takes nextConfigID's surviving-log branch with no
// packaged-through watermark for the Configuration it continues.

// durableEvents opens the timeline's database under segdir, as cmd/open-origin
// does after the startup sweep.
func durableEvents(t *testing.T, dir string) *timeline.InProcess {
	t.Helper()
	events, err := timeline.Open(store.TimelineDatabase(dir), nil)
	if err != nil {
		t.Fatalf("timeline.Open: %v", err)
	}
	t.Cleanup(func() { _ = events.Close() })
	return events
}

// TestANodeRestartOverTheTimelineDatabaseMarksItsOutageMissing is the restart's
// window over a log that outlived its process: the same Configuration carries
// on, and every position between the last one the volume holds and the first
// the new process produces is a closed missing span, as it is on a restart
// with no database (TestAResumedRestartRebuildsTheAdvertisedWindowFromTheVolume)
// and on one inside a process (TestARestartOverASurvivingLogDoesNotRebuildItsWindowFromTheVolume).
// Without it, the replayed Interval runs on over the outage, and the renderers
// list positions nothing wrote.
func TestANodeRestartOverTheTimelineDatabaseMarksItsOutageMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	segments, spill := spillingStore(t, dir)
	events := durableEvents(t, dir)
	first := editedTrunkRun(t, segments, events, sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)
	if err := events.Close(); err != nil {
		t.Fatalf("closing the first run's timeline: %v", err)
	}

	second := editedTrunkRun(t, resumedStore(t, dir), durableEvents(t, dir),
		sinkEpoch.Add(20*time.Second), func(*SinkOptions) {})
	if second.ConfigID() != first.ConfigID() {
		t.Fatalf("the restarted run opened Configuration %d over a log whose Configuration is %d; a "+
			"restart that changed nothing carries on in it", second.ConfigID(), first.ConfigID())
	}
	for _, track := range declaredFixtureTracks() {
		_, high := producedSpan(t, first, track.id)
		low, _ := producedSpan(t, second, track.id)
		want := [2]int64{high + 1, low}
		found := false
		for _, span := range missingSpans(t, second, track.id) {
			found = found || span == want
		}
		if !found {
			t.Errorf("%s: the log holds missing spans %v and none is %v, the outage between the last "+
				"position the volume holds and the first this run produced; the replayed Interval "+
				"then lists positions that 404", track.id, missingSpans(t, second, track.id), want)
		}
	}
}

// TestASegdirWrittenBeforeTheDatabaseResumesThroughItsRecord is #2259's third
// criterion: a volume a binary without the database wrote has packs and a
// .configuration and no timeline.db, so the first start over it opens an empty
// database, and resumes the Configuration off the record with its window
// rebuilt from the packs, exactly as before the database.
func TestASegdirWrittenBeforeTheDatabaseResumesThroughItsRecord(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	segments, spill := spillingStore(t, dir)
	first := editedTrunkRun(t, segments, newEvents(t), sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)

	events := durableEvents(t, dir)
	if got := events.Replayed(); got != 0 {
		t.Fatalf("a new database replayed %d rows", got)
	}
	second := editedTrunkRun(t, resumedStore(t, dir), events, sinkEpoch.Add(20*time.Second),
		func(*SinkOptions) {})
	if second.ConfigID() != first.ConfigID() {
		t.Fatalf("the first start over the database opened Configuration %d over a record of %d; "+
			"the record is the only account of it on a volume with no database", second.ConfigID(),
			first.ConfigID())
	}
	low, _ := producedSpan(t, first, "v720")
	if got := handoverOf(t, second); got > low {
		t.Errorf("the resumed Configuration hands over at %d and the volume holds media from %d; "+
			"the window was not rebuilt from the packs (#119)", got, low)
	}
}

// TestANodeRestartOverTheTimelineDatabaseRecordsEachProgrammeOnce is the
// programme journal over a database: the journal replays only what the log does
// not hold (journalledProgrammes), so a Programme the database brought back is
// on the log once, not once from the file and once from the journal.
func TestANodeRestartOverTheTimelineDatabaseRecordsEachProgrammeOnce(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	withSchedule := func(o *SinkOptions) { o.Schedule = schedule.New("ch-a", nil) }

	before := schedule.ProgrammeID("ch-a", sinkEpoch.Truncate(time.Hour))
	events := durableEvents(t, dir)
	first := startDeclaredOn(t, spilledStore(t, dir), events, withSchedule)
	first.starve(3 * sinkSegment)
	if err := first.stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	if err := events.Close(); err != nil {
		t.Fatalf("closing the first run's timeline: %v", err)
	}

	reopened := sinkEpoch.Truncate(time.Hour).Add(time.Hour + sinkSegment)
	events = durableEvents(t, dir)
	second := startDeclaredAtOn(t, reopened, spilledStore(t, dir), events, withSchedule)
	second.starve(3 * sinkSegment)
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}

	after := schedule.ProgrammeID("ch-a", reopened.Truncate(time.Hour))
	if rows := programmesOn(t, events); len(rows) != 2 || rows[before] != 1 || rows[after] != 1 {
		t.Errorf("the restarted node's log holds %v, want %q (from the database) and %q (on air) once each",
			rows, before, after)
	}
}

// TestAMintOverTheTimelineDatabaseMarksTheRetiredConfigurationsTail is OUT-8's
// mint over a log that outlived its process: the retired Configuration is on
// the log, so the renderers list it before the new one, and everything past the
// newest position each of its tracks holds on the volume, up to the bound on
// the new one's handover, is a closed missing span on its namespace (#721,
// retiredTail). Without it, the restart's outage is listed under the retired
// Configuration as media that 404s.
func TestAMintOverTheTimelineDatabaseMarksTheRetiredConfigurationsTail(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	segments, spill := spillingStore(t, dir)
	events := durableEvents(t, dir)
	first := editedTrunkRun(t, segments, events, sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)
	if err := events.Close(); err != nil {
		t.Fatalf("closing the first run's timeline: %v", err)
	}

	second := editedTrunkRun(t, resumedStore(t, dir), durableEvents(t, dir), sinkEpoch.Add(20*time.Second),
		func(o *SinkOptions) { o.SegmentDuration = 2 * sinkSegment })
	if second.ConfigID() == first.ConfigID() {
		t.Fatalf("the restarted run resumed Configuration %d; this test is about a mint", first.ConfigID())
	}
	for _, track := range declaredFixtureTracks() {
		_, high := producedSpan(t, first, track.id)
		var tail []api.SegmentsMissing
		for _, event := range second.timelineEvents(t) {
			if row, ok := event.(api.SegmentsMissing); ok && row.ConfigID == first.ConfigID() && row.Track == track.id {
				tail = append(tail, row)
			}
		}
		marked := false
		for _, row := range tail {
			marked = marked || (row.From == high+1 && row.To > row.From)
		}
		if !marked {
			t.Errorf("%s: Configuration %d's missing rows are %v, and none opens at %d, the position after the "+
				"last one the volume holds; its Period then lists the restart's outage as media",
				track.id, first.ConfigID(), tail, high+1)
		}
	}
}

// TestANodeRestartInsideTheLastCellTreatsItsMediaAsANodeWithoutTheDatabaseDoes
// is a node restart whose returning feed lands inside the cell the previous
// process last completed: an hls-pull channel rejoins its origin at the newest
// listed segment, which its PDT puts at a position the previous run already
// packaged (#2269's gate, TestAnHLSPullChannelKeepsItsWindowThroughAGracefulRestart).
// Over the timeline database the restart must do what it does without one:
// the store refuses nothing (#923's A7), and every position the first run
// stored keeps the bytes it was served with (OUT-8, the user's decision of
// 2026-11-22 on #2271). The returning feed's units at a held position are
// dropped and counted on the sink edge as a below-handover drop (the user's
// decision of 2026-11-23), and each track's first new position is the one
// above the newest it holds, so nothing between is listed without bytes.
func TestANodeRestartInsideTheLastCellTreatsItsMediaAsANodeWithoutTheDatabaseDoes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		log     func(t *testing.T, dir string) *timeline.InProcess
		crashed bool
	}{
		{"without the database", func(t *testing.T, _ string) *timeline.InProcess { return newEvents(t) }, false},
		{"over the timeline database", durableEvents, false},
		{"after a crash", durableEvents, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			units := readFixture(t)

			segments, spill := spillingStore(t, dir)
			events := tc.log(t, dir)
			first := startTrunkOn(t, sinkEpoch, segments, events)
			first.feed(units)
			if err := first.stop(); err != nil {
				t.Fatalf("the first run: %v", err)
			}
			if !tc.crashed {
				sealed(t, spill)
			}
			grid := first.written().grid(t).Config()
			video := storedPositions(first.written(), "v720")
			if len(video) == 0 {
				t.Fatal("the first run stored no v720 position")
			}
			_ = events.Close()
			served := make(map[api.TrackID]map[int64][sha256.Size]byte)
			for _, track := range declaredFixtureTracks() {
				served[track.id] = segmentDigests(t, first.written(), track.id, storedPositions(first.written(), track.id))
			}

			if tc.crashed {
				// The restart runs over a copy of the volume as the crash left
				// it, as the SIGKILL test does: a real SIGKILL releases the
				// open pack's flock, and the first run's Spill, still alive in
				// this process, does not, so the sweep would leave its pack as
				// one another writer holds (#2262, #2302).
				killed := t.TempDir()
				if err := os.CopyFS(killed, os.DirFS(dir)); err != nil {
					t.Fatalf("copying the volume as the crash left it: %v", err)
				}
				dir = killed
			}
			restartAt := timing.InstantOfSegment(grid, slices.Max(video)).Add(100 * time.Millisecond)
			second := startTrunkOn(t, restartAt, resumedStore(t, dir), tc.log(t, dir))
			second.feed(afterOutage(units, restartAt.Sub(sinkEpoch)))
			if err := second.stop(); err != nil {
				t.Fatalf("the second run: %v", err)
			}
			if got := second.sink.ConfigID(); got != 1 {
				t.Fatalf("the restarted run opened Configuration %d, want the same 1", got)
			}
			for _, refused := range second.states.refused {
				t.Errorf("the archive refused %s position %d: %v", refused.track, refused.seg, refused.cause)
			}
			for track, before := range served {
				after := segmentDigests(t, second.written(), track, slices.Collect(maps.Keys(before)))
				for position, digest := range before {
					if after[position] != digest {
						t.Errorf("%s position %d changed its bytes across the restart; a URL a player was "+
							"already served must keep them (OUT-8, #2271)", track, position)
					}
				}
			}
			dropped := second.states.droppedOnTracks(monitor.EdgeSink)
			for track, before := range served {
				held := slices.Max(slices.Collect(maps.Keys(before)))
				stored := storedPositions(second.written(), track)
				if len(stored) == 0 || stored[0] != held+1 {
					t.Errorf("%s: the restarted run stored %v; its first position should be %d, the one above "+
						"the newest the volume holds", track, stored, held+1)
				}
				if dropped[track] == 0 {
					t.Errorf("%s: no unit was dropped on %q, though the returning feed lands inside held "+
						"position %d; a discarded unit is counted (#658)", track, monitor.EdgeSink, held)
				}
			}
		})
	}
}

// TestARestartWhoseFeedGoesSilentFillsNoHeldPosition is the fill's half of
// #2271: a node restart over the timeline database whose returning feed goes
// silent on a-main before a-main passes the positions the first process
// packaged and served. The video either keeps coming or stops with the audio.
// The slate takes over from each track's held mark, never below it: while
// those positions are still in the ring, each keeps the bytes it was served with
// (OUT-8), and no FillerOpened row names a track at a position it holds. That
// includes the row opening a span for another track, which names every track
// awaiting fill (#2682).
func TestARestartWhoseFeedGoesSilentFillsNoHeldPosition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		kept api.TrackID // the track whose feed goes on, if any
	}{
		{"only the audio does not come back", "v720"},
		{"nothing comes back", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			units := readFixture(t)

			segments, spill := spillingStore(t, dir)
			events := durableEvents(t, dir)
			first := startTrunkOn(t, sinkEpoch, segments, events, filled)
			first.feed(units)
			if err := first.stop(); err != nil {
				t.Fatalf("the first run: %v", err)
			}
			sealed(t, spill)
			grid := first.written().grid(t).Config()
			video := storedPositions(first.written(), "v720")
			if len(video) == 0 {
				t.Fatal("the first run stored no v720 position")
			}
			_ = events.Close()
			served := make(map[api.TrackID]map[int64][sha256.Size]byte)
			held := make(map[api.TrackID]int64)
			for _, track := range declaredFixtureTracks() {
				stored := storedPositions(first.written(), track.id)
				served[track.id] = segmentDigests(t, first.written(), track.id, stored)
				held[track.id] = slices.Max(stored) + 1
			}

			restartAt := timing.InstantOfSegment(grid, slices.Max(video)).Add(100 * time.Millisecond)
			second := startTrunkOn(t, restartAt, resumedStore(t, dir), durableEvents(t, dir), filled)
			var returning []fixtureUnit
			for _, unit := range afterOutage(units, restartAt.Sub(sinkEpoch)) {
				if unit.track == tc.kept || unit.arrivalOffset-restartAt.Sub(sinkEpoch) < 500*time.Millisecond {
					returning = append(returning, unit)
				}
			}
			second.feed(returning)
			second.starve(6 * time.Second)
			// Read while the ring still holds the second run's writes: once they
			// are evicted the volume serves the first bytes again, which would
			// hide a slate written over them.
			for track, before := range served {
				after := segmentDigests(t, second.written(), track, slices.Collect(maps.Keys(before)))
				for position, digest := range before {
					if after[position] != digest {
						t.Errorf("%s position %d changed its bytes across the restart: the fill wrote a "+
							"position the first run served (OUT-8, #2682)", track, position)
					}
				}
			}
			if err := second.stop(); err != nil {
				t.Fatalf("the second run: %v", err)
			}
			if len(second.states.filled["a-main"]) == 0 {
				t.Fatal("a-main was never filled, so this measures nothing")
			}
			for _, event := range channelEvents(t, second.events) {
				opened, ok := event.(api.FillerOpened)
				if !ok {
					continue
				}
				at := timing.SegmentAt(grid, opened.From)
				for _, track := range opened.Tracks {
					if at < held[track] {
						t.Errorf("a FillerOpened row names %s at position %d, below its held mark %d (#2682)",
							track, at, held[track])
					}
				}
			}
		})
	}
}

// TestARestartWhoseFeedBlipsInsideItsHeldCellsStillBracketsASpan is #279's
// shape after a restart whose clock stands a cell behind every position the
// volume holds, as it does when the first run's media ran ahead of the clock:
// the returning feed is lost and comes back before the generator gets a
// position. The channel went LIVE → FILLER → LIVE, so the timeline holds one
// span, and it is held where the fill would have taken over: at a track's held
// mark, never below it, so its row names no track at a position the first run
// served (OUT-8, #2682).
func TestARestartWhoseFeedBlipsInsideItsHeldCellsStillBracketsASpan(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	units := readFixture(t)

	segments, spill := spillingStore(t, dir)
	events := durableEvents(t, dir)
	first := startTrunkOn(t, sinkEpoch, segments, events, filled)
	first.feed(units)
	if err := first.stop(); err != nil {
		t.Fatalf("the first run: %v", err)
	}
	sealed(t, spill)
	grid := first.written().grid(t).Config()
	video := storedPositions(first.written(), "v720")
	if len(video) == 0 {
		t.Fatal("the first run stored no v720 position")
	}
	_ = events.Close()
	held := make(map[api.TrackID]int64)
	for _, track := range declaredFixtureTracks() {
		held[track.id] = slices.Max(storedPositions(first.written(), track.id)) + 1
	}

	restartAt := timing.InstantOfSegment(grid, slices.Max(video)-1).Add(100 * time.Millisecond)
	second := startTrunkOn(t, restartAt, resumedStore(t, dir), durableEvents(t, dir), filled)
	rest := afterOutage(units, restartAt.Sub(sinkEpoch))
	var blip []fixtureUnit
	for _, unit := range rest {
		if unit.arrivalOffset-restartAt.Sub(sinkEpoch) < 300*time.Millisecond {
			blip = append(blip, unit)
		}
	}
	second.feed(blip)
	second.say(api.SourceLost)
	second.feed(restartedAfter(rest, restartAt.Sub(sinkEpoch)+1200*time.Millisecond))
	second.starve(fillHysteresis + 2*sinkSegment)
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}
	for track, filled := range second.states.filled {
		if len(filled) != 0 {
			t.Fatalf("track %s was filled at %v, so the generator had a position and this measures "+
				"nothing", track, filled)
		}
	}

	opened, closed := fillerSpans(t, second)
	if len(opened) != 1 || len(closed) != 1 {
		t.Fatalf("LIVE → FILLER → LIVE recorded %d filler.opened and %d filler.closed rows, want one "+
			"of each (#279)", len(opened), len(closed))
	}
	at := timing.SegmentAt(grid, opened[0].From)
	for _, track := range opened[0].Tracks {
		if at < held[track] {
			t.Errorf("the FillerOpened row names %s at position %d, below its held mark %d (#2682)",
				track, at, held[track])
		}
	}
}

// TestARestartAfterTheDatabaseStoppedTakingRowsMarksEveryOutageMissing is the
// user's decision of 2026-11-21 over three runs on one segdir. The second run's
// first write fails (another connection holds the file's write lock past the
// busy timeout), so the file keeps only the first run's rows while the second
// run goes on in memory and on the volume. A third start that replayed that
// prefix would list the outage between the first two runs as media that 404s:
// no row marks it, and the volume's packs say only how far the second run got.
// The file is set aside instead, and the third run resumes from the packs and
// .configuration, so both outages are closed missing spans.
func TestARestartAfterTheDatabaseStoppedTakingRowsMarksEveryOutageMissing(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	segments, spill := spillingStore(t, dir)
	events := durableEvents(t, dir)
	first := editedTrunkRun(t, segments, events, sinkEpoch, func(*SinkOptions) {})
	sealed(t, spill)
	_ = events.Close()

	segments, spill = spillingStore(t, dir)
	events = durableEvents(t, dir)
	held, err := sql.Open("sqlite", store.TimelineDatabase(dir))
	if err != nil {
		t.Fatal(err)
	}
	lock, err := held.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := lock.ExecContext(t.Context(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatalf("taking the file's write lock: %v", err)
	}
	second := editedTrunkRun(t, segments, events, sinkEpoch.Add(20*time.Second), func(*SinkOptions) {})
	sealed(t, spill)
	_, _ = lock.ExecContext(t.Context(), "ROLLBACK")
	_ = lock.Close()
	_ = held.Close()
	_ = events.Close()

	third := editedTrunkRun(t, resumedStore(t, dir), durableEvents(t, dir), sinkEpoch.Add(40*time.Second),
		func(*SinkOptions) {})
	if third.ConfigID() != first.ConfigID() || second.ConfigID() != first.ConfigID() {
		t.Fatalf("the runs opened Configurations %d, %d and %d; this test is about one resumed three times",
			first.ConfigID(), second.ConfigID(), third.ConfigID())
	}
	for _, track := range declaredFixtureTracks() {
		_, firstHigh := producedSpan(t, first, track.id)
		secondLow, secondHigh := producedSpan(t, second, track.id)
		thirdLow, _ := producedSpan(t, third, track.id)
		spans := missingSpans(t, third, track.id)
		for _, outage := range [][2]int64{{firstHigh + 1, secondLow}, {secondHigh + 1, thirdLow}} {
			for position := outage[0]; position < outage[1]; position++ {
				covered := false
				for _, span := range spans {
					covered = covered || (span[0] <= position && position < span[1])
				}
				if !covered {
					t.Errorf("%s: position %d, in the outage %v, is in no missing span of the third run's log "+
						"(%v), so it is listed as media that 404s", track.id, position, outage, spans)
					break
				}
			}
		}
	}
}

// segmentDigests is, per position of one track, the digest of the bytes the
// store serves for it: the hot tier's, or the volume's when the ring does not
// hold the position.
func segmentDigests(t *testing.T, run trunkRun, track api.TrackID, positions []int64) map[int64][sha256.Size]byte {
	t.Helper()

	ref := api.TrackRef{Channel: "ch-a", ConfigID: run.sink.ConfigID(), Track: track}
	digests := make(map[int64][sha256.Size]byte)
	for _, position := range positions {
		reader, size, err := run.segments.Read(ref, position)
		if err != nil {
			t.Fatalf("reading %s position %d: %v", track, position, err)
		}
		data, err := io.ReadAll(io.NewSectionReader(reader, 0, size))
		if err != nil {
			t.Fatalf("reading %s position %d: %v", track, position, err)
		}
		digests[position] = sha256.Sum256(data)
	}
	return digests
}

// TestASIGKILLLosesThePositionItWasBuildingRatherThanPackagingItAgain is OUT-8 over a write a SIGKILL
// tore (#2293). The first run is killed, not stopped: the volume and the
// timeline database are copied as they stand while it is still writing,
// mid-cell, which is what the next process finds after a SIGKILL. Nothing drained, nothing sealed, and no closing row was written. The
// cell the run was building had chunks, so it was listed and may have been
// served, and it is in no pack. The restart's returning feed lands in that very
// cell (hls-pull rejoins at the origin's newest segment). The position is lost:
// marked missing and never packaged again, since only a position never served
// is packaged (the user's decision of 2026-11-22, #2271).
func TestASIGKILLLosesThePositionItWasBuildingRatherThanPackagingItAgain(t *testing.T) {
	t.Parallel()
	dir, killed := t.TempDir(), t.TempDir()
	units := readFixture(t)

	segments, spill := spillingStore(t, dir)
	first := startTrunkOn(t, sinkEpoch, segments, durableEvents(t, dir))
	const cut = 5 * time.Second // inside the third 2 s cell
	var before []fixtureUnit
	for _, unit := range units {
		if unit.arrivalOffset < cut {
			before = append(before, unit)
		}
	}
	first.feed(before)
	spill.Settle()
	listed := first.events.PackagedThrough("ch-a", first.sink.ConfigID())
	if err := os.CopyFS(killed, os.DirFS(dir)); err != nil {
		t.Fatalf("copying the volume as the SIGKILL left it: %v", err)
	}
	_ = first.stop() // into the original directory, which nothing reads again

	resumed, _ := spillingStore(t, killed)
	building := map[api.TrackID]int64{}
	for _, track := range declaredFixtureTracks() {
		at, ok := listed[track.id]
		if !ok {
			t.Fatalf("%s: the first run listed nothing", track.id)
		}
		committed, err := resumed.CommittedPositions(api.TrackRef{
			Channel: "ch-a", ConfigID: first.sink.ConfigID(), Track: track.id,
		})
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(committed, at) {
			t.Fatalf("%s: position %d, the newest listed, is in a pack (%v); this test is about one that is not",
				track.id, at, committed)
		}
		building[track.id] = at
	}

	grid := first.written().grid(t).Config()
	restartAt := timing.InstantOfSegment(grid, slices.Min(slices.Collect(maps.Values(building)))).
		Add(100 * time.Millisecond)
	second := startTrunkOn(t, restartAt, resumed, durableEvents(t, killed))
	second.feed(afterOutage(units, restartAt.Sub(sinkEpoch)))
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}
	if got := second.sink.ConfigID(); got != first.sink.ConfigID() {
		t.Fatalf("the restarted run opened Configuration %d, want the same %d", got, first.sink.ConfigID())
	}
	for track, lost := range building {
		if slices.Contains(storedPositions(second.written(), track), lost) {
			t.Errorf("%s: position %d was listed before the SIGKILL and is in no pack, and the restarted run "+
				"packaged it again; a crash loses it and marks it missing (OUT-8, #2293)", track, lost)
		}
		spans := missingSpans(t, second.written(), track)
		covered := false
		for _, span := range spans {
			covered = covered || (span[0] <= lost && lost < span[1])
		}
		if !covered {
			t.Errorf("%s: position %d, lost to the SIGKILL, is in no missing span (%v), so it is listed as "+
				"media that 404s", track, lost, spans)
		}
	}
}

// TestASIGKILLWithNoSurvivingLogLosesThePositionItWasBuilding is #2293's rule
// on the path with no timeline log (#2296): the restart's timeline.db would not
// open, so the log is a fresh one in memory and the Configuration resumes off
// the volume's own record. The only sign of the kill is the footerless pack the
// startup sweep recovers, and the position to hold is the one above the newest
// whole segment it held: listed before the kill, in no pack, and lost.
func TestASIGKILLWithNoSurvivingLogLosesThePositionItWasBuilding(t *testing.T) {
	t.Parallel()
	dir, killed := t.TempDir(), t.TempDir()
	units := readFixture(t)

	segments, spill := spillingStore(t, dir)
	first := startTrunkOn(t, sinkEpoch, segments, timeline.New())
	const cut = 5 * time.Second // inside the third 2 s cell
	var before []fixtureUnit
	for _, unit := range units {
		if unit.arrivalOffset < cut {
			before = append(before, unit)
		}
	}
	first.feed(before)
	spill.Settle()
	listed := first.events.PackagedThrough("ch-a", first.sink.ConfigID())
	if err := os.CopyFS(killed, os.DirFS(dir)); err != nil {
		t.Fatalf("copying the volume as the SIGKILL left it: %v", err)
	}
	_ = first.stop() // into the original directory, which nothing reads again

	resumed, _ := spillingStore(t, killed)
	building := map[api.TrackID]int64{}
	for _, track := range declaredFixtureTracks() {
		at, ok := listed[track.id]
		if !ok {
			t.Fatalf("%s: the first run listed nothing", track.id)
		}
		ref := api.TrackRef{Channel: "ch-a", ConfigID: first.sink.ConfigID(), Track: track.id}
		committed, err := resumed.CommittedPositions(ref)
		if err != nil {
			t.Fatal(err)
		}
		if len(committed) == 0 || slices.Max(committed)+1 != at || !resumed.Unfinished(ref) {
			t.Fatalf("%s: listed through %d over a recovered pack holding %v (footerless: %t); this test "+
				"is about the position above a footerless pack's newest", track.id, at, committed,
				resumed.Unfinished(ref))
		}
		building[track.id] = at
	}

	grid := first.written().grid(t).Config()
	restartAt := timing.InstantOfSegment(grid, slices.Min(slices.Collect(maps.Values(building)))).
		Add(100 * time.Millisecond)
	second := startTrunkOn(t, restartAt, resumed, timeline.New())
	second.feed(afterOutage(units, restartAt.Sub(sinkEpoch)))
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}
	if got := second.sink.ConfigID(); got != first.sink.ConfigID() {
		t.Fatalf("the restarted run opened Configuration %d, want the same %d", got, first.sink.ConfigID())
	}
	for track, lost := range building {
		if slices.Contains(storedPositions(second.written(), track), lost) {
			t.Errorf("%s: position %d was listed before the SIGKILL and is in no pack, and the restarted run "+
				"with no log packaged it again; a crash loses it and marks it missing (OUT-8, #2296)",
				track, lost)
		}
		spans := missingSpans(t, second.written(), track)
		covered := false
		for _, span := range spans {
			covered = covered || (span[0] <= lost && lost < span[1])
		}
		if !covered {
			t.Errorf("%s: position %d, lost to the SIGKILL, is in no missing span (%v), so it is listed as "+
				"media that 404s", track, lost, spans)
		}
	}
}

// TestADrainThatOverranLosesThePositionItWasBuildingWhateverTheTeardownOrder is
// the same rule over a SIGTERM whose channels phase ran out of time (#2318, the
// user's decision of 2026-11-24 on #2315: a position the stop could not finish
// is a gap, never served half-built). The graceful request is raised, the
// boundary is out of reach, and the deadline cancels the channel mid-cell. Its
// teardown then runs to the end with the timeline still open, which is the order
// serve loses when the channel's goroutine wins the race against the deferred
// events.Close(). Nothing seals the packs, since the drain seals only after a
// stop that finished. The next process must find what a SIGKILL leaves: the cell
// in no pack and its Interval open, so it holds that cell as missing.
func TestADrainThatOverranLosesThePositionItWasBuildingWhateverTheTeardownOrder(t *testing.T) {
	t.Parallel()
	dir, retired := t.TempDir(), t.TempDir()
	units := readFixture(t)

	segments, spill := spillingStore(t, dir)
	graceful := make(chan struct{})
	first := startTrunkOn(t, sinkEpoch, segments, durableEvents(t, dir),
		func(o *SinkOptions) { o.Graceful = graceful })
	const cut = 5 * time.Second // inside the third 2 s cell
	var before []fixtureUnit
	for _, unit := range units {
		if unit.arrivalOffset < cut {
			before = append(before, unit)
		}
	}
	first.feed(before)
	close(graceful)
	first.cancel() // the drain deadline: nothing more arrives, so the boundary is out of reach
	if err := first.awaitDrain(); err != nil {
		t.Fatalf("an overrun stop returned %v", err)
	}
	spill.Settle()
	listed := first.events.PackagedThrough("ch-a", first.sink.ConfigID())
	for _, event := range channelEvents(t, first.events) {
		if row, ok := event.(api.IntervalClosed); ok {
			t.Errorf("the overrun stop closed Interval %d (%s) with its teardown finished before the "+
				"timeline closed; an overrun is a kill, and its newest Interval stays open (#2318)",
				row.IntervalID, row.Reason)
		}
	}
	if err := os.CopyFS(retired, os.DirFS(dir)); err != nil {
		t.Fatalf("copying the volume as the overrun left it: %v", err)
	}

	resumed, _ := spillingStore(t, retired)
	building := map[api.TrackID]int64{}
	for _, track := range declaredFixtureTracks() {
		at, ok := listed[track.id]
		if !ok {
			t.Fatalf("%s: the first run listed nothing", track.id)
		}
		building[track.id] = at
	}
	grid := first.written().grid(t).Config()
	restartAt := timing.InstantOfSegment(grid, slices.Min(slices.Collect(maps.Values(building)))).
		Add(100 * time.Millisecond)
	second := startTrunkOn(t, restartAt, resumed, durableEvents(t, retired))
	second.feed(afterOutage(units, restartAt.Sub(sinkEpoch)))
	if err := second.stop(); err != nil {
		t.Fatalf("the second run: %v", err)
	}
	if got := second.sink.ConfigID(); got != first.sink.ConfigID() {
		t.Fatalf("the restarted run opened Configuration %d, want the same %d", got, first.sink.ConfigID())
	}
	for track, lost := range building {
		if slices.Contains(storedPositions(second.written(), track), lost) {
			t.Errorf("%s: position %d, the one the overrun stop was building, is served by the restarted "+
				"run; a position the stop could not finish is a gap (#2315, #2318)", track, lost)
		}
		spans := missingSpans(t, second.written(), track)
		covered := false
		for _, span := range spans {
			covered = covered || (span[0] <= lost && lost < span[1])
		}
		if !covered {
			t.Errorf("%s: position %d, which the overrun stop could not finish, is in no missing span (%v)",
				track, lost, spans)
		}
	}
}

// TestAReplacementBesideALivePredecessorPackagesTheNextPositionRatherThanLosingIt
// is the other side of #2293's predicate: an open Interval is a kill only when
// this process holds no checkpoint for it. A replacement can open beside a
// predecessor still running in the same process, on the same timeline, before
// the predecessor's IntervalClosed lands (internal/hub/reconcile.go,
// leftoverEndOrBound's bound). The predecessor is alive, so the position after
// its newest listed one was never listed and is the replacement's to package:
// it must not be held and marked missing.
func TestAReplacementBesideALivePredecessorPackagesTheNextPositionRatherThanLosingIt(t *testing.T) {
	t.Parallel()
	units := readFixture(t)

	segments, spill := spillingStore(t, t.TempDir())
	first := startTrunkOn(t, sinkEpoch, segments, durableEvents(t, t.TempDir()))
	const cut = 5 * time.Second // inside the third 2 s cell
	var before []fixtureUnit
	for _, unit := range units {
		if unit.arrivalOffset < cut {
			before = append(before, unit)
		}
	}
	first.feed(before)
	spill.Settle()
	listed := first.events.PackagedThrough("ch-a", first.sink.ConfigID())

	next := map[api.TrackID]int64{}
	for _, track := range declaredFixtureTracks() {
		at, ok := listed[track.id]
		if !ok {
			t.Fatalf("%s: the first run listed nothing", track.id)
		}
		next[track.id] = at + 1
	}
	grid := first.written().grid(t).Config()
	restartAt := timing.InstantOfSegment(grid, slices.Min(slices.Collect(maps.Values(next)))).
		Add(100 * time.Millisecond)
	second := startTrunkOn(t, restartAt, segments, first.events)
	second.feed(afterOutage(units, restartAt.Sub(sinkEpoch)))
	if err := second.stop(); err != nil {
		t.Fatalf("the replacement: %v", err)
	}
	_ = first.stop()
	if got := second.sink.ConfigID(); got != first.sink.ConfigID() {
		t.Fatalf("the replacement opened Configuration %d, want the same %d", got, first.sink.ConfigID())
	}
	for track, at := range next {
		if !slices.Contains(storedPositions(second.written(), track), at) {
			t.Errorf("%s: position %d, the one after the live predecessor's newest listed, was not packaged; "+
				"only a killed predecessor's position is lost (#2293)", track, at)
		}
		for _, span := range missingSpans(t, second.written(), track) {
			if span[0] <= at && at < span[1] {
				t.Errorf("%s: position %d is in missing span %v, though the predecessor is alive and never listed it",
					track, at, span)
			}
		}
	}
}
