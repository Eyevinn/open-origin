package timeline

import (
	"cmp"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// The takeover's rows (ADR-0017, #2264): what a taker holds follows what the
// running node wrote.

// openRows appends a Configuration and its Interval for channel to log.
func openRows(t *testing.T, log *InProcess, channel api.ChannelID, at time.Time) {
	t.Helper()
	appender, err := log.OpenAppend(t.Context(), api.WriteScope{Channel: channel, ConfigID: 1})
	if err != nil {
		t.Fatalf("OpenAppend: %v", err)
	}
	grid := api.GridConfig{SegmentDuration: 2 * 90000, Timescale: 90000, FrameRate: api.Rational{Num: 25, Den: 1},
		AvailabilityStart: epoch}
	mustAppend(t, appender,
		api.ConfigurationOpened{ConfigID: 1, Grid: grid, Tracks: []api.TrackID{"v720"},
			Inits: []api.InitRef{{Track: "v720", Version: 1}}, Opened: at},
		api.IntervalOpened{ConfigID: 1, IntervalID: 0, Anchor: api.TimingAnchor{PTS: 0, At: at}, Opened: at},
	)
	_ = appender.Close()
}

// TestATakersHeldRowsFollowTheRowsTheRunningNodeWrote is #2264's hold on the
// log: the taker's rows wait while the running node writes, and its release
// writes them after the newest row in the file, which it never loaded; the
// running node's rows after it dropped reach no file. Every row is read back
// at the next start, and the taker's file still takes rows after the release.
func TestATakersHeldRowsFollowTheRowsTheRunningNodeWrote(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running, taker := openFile(t, path), openFile(t, path)
	taker.Hold()
	openRows(t, running, channelA, epoch)
	openRows(t, taker, "ch-b", epoch)
	running.Hold()
	if err := taker.Release(nil); err != nil {
		t.Fatalf("Release: %v", err)
	}
	running.Drop()
	openRows(t, running, "ch-dropped", epoch)
	openRows(t, taker, "ch-c", epoch.Add(time.Minute))
	_ = running.Close()
	_ = taker.Close()

	if got := openFile(t, path).Replayed(); got != 6 {
		t.Errorf("the file holds %d rows, want the running node's 2 and the taker's 4", got)
	}
}

// TestADroppedLogTakesNoRowEvenInMemory is #2389: once the running node has
// handed the file over, the segment.concealed row it writes as it stops, for
// the position the taker cut, reaches neither its records nor its watchers, so
// no log line prints it.
func TestADroppedLogTakesNoRowEvenInMemory(t *testing.T) {
	running := openFile(t, filepath.Join(t.TempDir(), "timeline.db"))
	t.Cleanup(func() { _ = running.Close() })
	openRows(t, running, channelA, epoch)
	appender := openAppender(t, running, 0)
	before := len(allRecords(running))
	_, watched, err := running.WatchRecordsFrom(t.Context(), before)
	if err != nil {
		t.Fatalf("WatchRecordsFrom: %v", err)
	}

	running.Hold()
	running.Drop()
	mustAppend(t, appender, api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 1,
		Policy: api.ConcealPad, Shortfall: time.Second})

	if got := len(allRecords(running)); got != before {
		t.Errorf("the exiting node holds %d rows in memory after the drop, want the %d before it", got, before)
	}
	select {
	case record := <-watched:
		t.Errorf("a watcher saw %s after the drop", record.Event.Type())
	default:
	}
}

// concealedAt lists the positions of records' segment.concealed rows, each with
// its shortfall, in the order the records hold them.
func concealedAt(records []Record) []api.SegmentConcealed {
	var rows []api.SegmentConcealed
	for _, record := range records {
		if row, ok := record.Event.(api.SegmentConcealed); ok {
			rows = append(rows, api.SegmentConcealed{Position: row.Position, Shortfall: row.Shortfall})
		}
	}
	return rows
}

// servedFromVolume is a release's fromVolume naming, per track, the positions
// the taker serves as the volume holds them.
func servedFromVolume(positions map[api.TrackRef][]int64) func(api.TrackRef, int64) bool {
	return func(ref api.TrackRef, seg int64) bool { return slices.Contains(positions[ref], seg) }
}

// queriedConcealed is concealedAt over what QueryChannel answers for
// channelA: the read the playlist's EXTINF, the events route and catch-up take.
func queriedConcealed(t *testing.T, log *InProcess) []api.SegmentConcealed {
	t.Helper()
	events, err := log.QueryChannel(channelA, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	records := make([]Record, len(events))
	for i, event := range events {
		records[i] = Record{Event: event}
	}
	return concealedAt(records)
}

// TestATakersReleaseDropsOnlyItsOwnConcealedRowsForTheYieldedPositions is
// #2489's log side. The running node concealed position 3 and wrote its row
// before the taker opened the file. The taker cut 3 otherwise and its ring gave
// 3 up to the volume's bytes, so its own row for 3 describes bytes nobody
// serves: its release neither writes nor keeps it. The running node's row for
// 3, which describes the bytes now served, stays. Its row for 5, a position at
// or below the seal it cut as the running node did, whose pack the running
// node's seal committed while that node's log was held and whose row that
// node's drop discards (#2490's review B2), and its row for 7, past the seal,
// are written and kept.
func TestATakersReleaseDropsOnlyItsOwnConcealedRowsForTheYieldedPositions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running := openFile(t, path)
	openRows(t, running, channelA, epoch)
	mustAppend(t, openAppender(t, running, 0), api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 3,
		Policy: api.ConcealShort, Shortfall: 20 * time.Millisecond})
	taker := openFile(t, path)
	taker.Hold()
	appender := openAppender(t, taker, 0)
	for _, position := range []int64{3, 5, 7} {
		mustAppend(t, appender, api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: position,
			Policy: api.ConcealShort, Shortfall: 90 * time.Millisecond})
	}
	running.Hold()
	mustAppend(t, openAppender(t, running, 0), api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 5,
		Policy: api.ConcealShort, Shortfall: 90 * time.Millisecond})
	yielded := map[api.TrackRef][]int64{{Channel: channelA, ConfigID: 1, Track: "v720"}: {3}}
	if err := taker.Release(servedFromVolume(yielded)); err != nil {
		t.Fatalf("Release: %v", err)
	}
	running.Drop()
	_ = running.Close()

	want := []api.SegmentConcealed{{Position: 3, Shortfall: 20 * time.Millisecond},
		{Position: 5, Shortfall: 90 * time.Millisecond}, {Position: 7, Shortfall: 90 * time.Millisecond}}
	if got := queriedConcealed(t, taker); !slices.Equal(got, want) {
		t.Errorf("the taker's log answers concealed rows %+v after its release, want %+v: the running node's "+
			"for 3 and the taker's own for 5 and 7", got, want)
	}
	_ = taker.Close()
	if got := concealedAt(allRecords(openFile(t, path))); !slices.Equal(got, want) {
		t.Errorf("the file holds concealed rows %+v, want %+v", got, want)
	}
}

// TestARunningNodeThatTakesBackKeepsTheConcealedRowsItHeld is #2490's review
// B3: from its seal the running node's log is held, and a position it
// conceals then is in its records at once, which its playlist's EXTINF reads,
// and stays there, and reaches the file, when it takes the file back. Its
// playlist never lists the position nominal and then short.
func TestARunningNodeThatTakesBackKeepsTheConcealedRowsItHeld(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running := openFile(t, path)
	openRows(t, running, channelA, epoch)
	running.Hold()
	mustAppend(t, openAppender(t, running, 0), api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 7,
		Policy: api.ConcealShort, Shortfall: 90 * time.Millisecond})
	want := []api.SegmentConcealed{{Position: 7, Shortfall: 90 * time.Millisecond}}
	if got := concealedAt(allRecords(running)); !slices.Equal(got, want) {
		t.Errorf("the held running node's records hold concealed rows %+v, want %+v", got, want)
	}
	if err := running.Release(nil); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if got := concealedAt(allRecords(running)); !slices.Equal(got, want) {
		t.Errorf("after the take-back the running node's records hold concealed rows %+v, want %+v", got, want)
	}
	_ = running.Close()
	if got := concealedAt(allRecords(openFile(t, path))); !slices.Equal(got, want) {
		t.Errorf("the file holds concealed rows %+v after the take-back, want %+v", got, want)
	}
}

// TestAWithdrawnRowKeepsItsPlaceInTheOffsetsAWatcherCounts is #2491's review
// F1: Release withdraws a yielded row from what QueryChannel reads, not from
// the records, whose offsets a consumer that counts what it read re-watches
// from (logTimeline, cmd/open-origin/serve.go). One that read every record up to
// the release gets the next row appended, not nothing, and never the
// withdrawn row again.
func TestAWithdrawnRowKeepsItsPlaceInTheOffsetsAWatcherCounts(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	openRows(t, openFile(t, path), channelA, epoch)
	taker := openFile(t, path)
	taker.Hold()
	appender := openAppender(t, taker, 0)
	for _, position := range []int64{3, 5} {
		mustAppend(t, appender, api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: position,
			Policy: api.ConcealShort, Shortfall: 90 * time.Millisecond})
	}
	read, _, err := taker.WatchRecordsFrom(t.Context(), 0)
	if err != nil {
		t.Fatalf("WatchRecordsFrom: %v", err)
	}
	logged := len(read)
	if err := taker.Release(servedFromVolume(map[api.TrackRef][]int64{{Channel: channelA, ConfigID: 1, Track: "v720"}: {3}})); err != nil {
		t.Fatalf("Release: %v", err)
	}
	mustAppend(t, appender, api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 9,
		Policy: api.ConcealShort, Shortfall: 90 * time.Millisecond})

	missed, _, err := taker.WatchRecordsFrom(t.Context(), logged)
	if err != nil {
		t.Fatalf("WatchRecordsFrom(%d): %v", logged, err)
	}
	if got, want := concealedAt(missed), []api.SegmentConcealed{{Position: 9, Shortfall: 90 * time.Millisecond}}; !slices.Equal(got, want) {
		t.Errorf("a re-watch from the %d records read returns concealed rows %+v, want %+v: the row appended "+
			"after the release", logged, got, want)
	}
	want := []api.SegmentConcealed{{Position: 5, Shortfall: 90 * time.Millisecond}, {Position: 9, Shortfall: 90 * time.Millisecond}}
	if got := queriedConcealed(t, taker); !slices.Equal(got, want) {
		t.Errorf("the taker's log answers concealed rows %+v, want %+v: 3 withdrawn", got, want)
	}
}

// TestAReleaseWithdrawsTheHeldRowNotAReplayedOneEqualToIt is #2491's review
// F2: the running node concealed position 3 as the taker did, to the same
// shortfall, and wrote its row before the taker opened the file. The taker's
// ring gave 3 up, so its own held row goes; the running node's, equal to it
// field for field, describes the bytes now served and stays.
func TestAReleaseWithdrawsTheHeldRowNotAReplayedOneEqualToIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running := openFile(t, path)
	openRows(t, running, channelA, epoch)
	row := api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 3,
		Policy: api.ConcealShort, Shortfall: 90 * time.Millisecond, Concealed: epoch}
	mustAppend(t, openAppender(t, running, 0), row)
	taker := openFile(t, path)
	taker.Hold()
	mustAppend(t, openAppender(t, taker, 0), row)
	if err := taker.Release(servedFromVolume(map[api.TrackRef][]int64{{Channel: channelA, ConfigID: 1, Track: "v720"}: {3}})); err != nil {
		t.Fatalf("Release: %v", err)
	}
	running.Drop()

	want := []api.SegmentConcealed{{Position: 3, Shortfall: 90 * time.Millisecond}}
	if got := queriedConcealed(t, taker); !slices.Equal(got, want) {
		t.Errorf("the taker's log answers concealed rows %+v, want %+v: the running node's, replayed", got, want)
	}
	_ = running.Close()
	_ = taker.Close()
	if got := concealedAt(allRecords(openFile(t, path))); !slices.Equal(got, want) {
		t.Errorf("the file holds concealed rows %+v, want %+v", got, want)
	}
}

// missingFrom is each segments.missing row in records as [From, To).
func missingFrom(records []Record) [][2]int64 {
	var spans [][2]int64
	for _, record := range records {
		if row, ok := record.Event.(api.SegmentsMissing); ok {
			spans = append(spans, [2]int64{row.From, row.To})
		}
	}
	return spans
}

// queriedMissing is missingFrom over what QueryChannel answers for channelA:
// the read the playlist's EXT-X-GAP and the DASH timeline's holes take.
func queriedMissing(t *testing.T, log *InProcess) [][2]int64 {
	t.Helper()
	events, err := log.QueryChannel(channelA, time.Time{}, time.Time{})
	if err != nil {
		t.Fatalf("QueryChannel: %v", err)
	}
	records := make([]Record, len(events))
	for i, event := range events {
		records[i] = Record{Event: event}
	}
	return missingFrom(records)
}

// TestATakersReleaseWithdrawsTheMissingSpansTheVolumeHolds is #2501: the taker
// ruled a position missing that the running node then completed, and the
// volume holds. Its two rows go at the release, from the file and from what
// QueryChannel reads; a span the volume holds only in part stays whole, and so
// does one it does not hold at all (#859).
func TestATakersReleaseWithdrawsTheMissingSpansTheVolumeHolds(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	openRows(t, openFile(t, path), channelA, epoch)
	taker := openFile(t, path)
	taker.Hold()
	appender := openAppender(t, taker, 0)
	for _, span := range [][2]int64{{3, 4}, {3, 4}, {5, 7}, {5, 7}, {9, 10}, {9, 10}} {
		mustAppend(t, appender, api.SegmentsMissing{ConfigID: 1, Track: "v720", From: span[0], To: span[1]})
	}
	if err := taker.Release(servedFromVolume(map[api.TrackRef][]int64{{Channel: channelA, ConfigID: 1, Track: "v720"}: {3, 5}})); err != nil {
		t.Fatalf("Release: %v", err)
	}

	want := [][2]int64{{5, 7}, {5, 7}, {9, 10}, {9, 10}}
	if got := queriedMissing(t, taker); !slices.Equal(got, want) {
		t.Errorf("the taker's log answers missing rows %v, want %v: 3's withdrawn, 5-7 held in part", got, want)
	}
	if got := missingFrom(taker.Withdrawn()); !slices.Equal(got, [][2]int64{{3, 4}, {3, 4}}) {
		t.Errorf("the taker withdrew missing rows %v, want 3's two", got)
	}
	_ = taker.Close()
	if got := missingFrom(allRecords(openFile(t, path))); !slices.Equal(got, want) {
		t.Errorf("the file holds missing rows %v, want %v", got, want)
	}
}

// TestAClosingRowAfterTheReleaseNeverStandsAlone is #2501's guard: a span's
// closing row can land after the release withdrew its opening row, and alone it
// would read as a span still open, growing to the live edge. One the volume
// holds goes too; one whose extent reaches past what the volume holds is the
// taker's gap after all, and its opening row is written back beside it.
func TestAClosingRowAfterTheReleaseNeverStandsAlone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	openRows(t, openFile(t, path), channelA, epoch)
	taker := openFile(t, path)
	taker.Hold()
	appender := openAppender(t, taker, 0)
	for _, from := range []int64{3, 6} {
		mustAppend(t, appender, api.SegmentsMissing{ConfigID: 1, Track: "v720", From: from, To: from + 1})
	}
	if err := taker.Release(servedFromVolume(map[api.TrackRef][]int64{{Channel: channelA, ConfigID: 1, Track: "v720"}: {3, 6}})); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if got := queriedMissing(t, taker); len(got) != 0 {
		t.Fatalf("the released taker's log answers missing rows %v, want none", got)
	}
	mustAppend(t, appender,
		api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 3, To: 4},
		api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 6, To: 8},
	)

	want := [][2]int64{{6, 7}, {6, 8}}
	if got := queriedMissing(t, taker); !slices.Equal(got, want) {
		t.Errorf("the taker's log answers missing rows %v, want %v: 3's closing row withdrawn, 6's span "+
			"reaching 7, which the volume lacks, whole", got, want)
	}
	_ = taker.Close()
	if got := missingFrom(allRecords(openFile(t, path))); !slices.Equal(got, want) {
		t.Errorf("the file holds missing rows %v, want %v", got, want)
	}
}

// sortedSpans is spans in order, for a comparison that ignores the rows' order.
func sortedSpans(spans [][2]int64) [][2]int64 {
	slices.SortFunc(spans, func(a, b [2]int64) int { return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1])) })
	return spans
}

// unkeptSpan appends a closed span of [from, to) the volume did not keep, as
// output.MarkUnwritten does: two rows.
func unkeptSpan(t *testing.T, log *InProcess, from, to int64) {
	t.Helper()
	appender := openAppender(t, log, 0)
	defer func() { _ = appender.Close() }()
	span := api.SegmentsMissing{ConfigID: 1, Track: "v720", From: from, To: to, Detected: epoch, Unkept: true}
	mustAppend(t, appender, span, span)
}

// TestATakerAdoptsTheUnkeptSpansTheRunningNodeWroteAfterItLoaded is D-2576-2:
// a taker reads the file once, at its start, and its release wrote after the
// newest row without reading the running node's later ones, so a position the
// running node marked unkept after the taker's start was listed by the taker
// with no gap mark. The release adopts each such span into the taker's view,
// without the positions the taker serves itself, and writes none of them twice;
// the running node's other rows stay its own.
func TestATakerAdoptsTheUnkeptSpansTheRunningNodeWroteAfterItLoaded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running := openFile(t, path)
	openRows(t, running, channelA, epoch)
	taker := openFile(t, path)
	taker.Hold()
	unkeptSpan(t, running, 4, 8)
	mustAppend(t, openAppender(t, running, 0), api.SegmentConcealed{ConfigID: 1, Track: "v720", Position: 9,
		Policy: api.ConcealShort, Shortfall: time.Millisecond})
	running.Hold()
	running.Drop()

	ref := api.TrackRef{Channel: channelA, ConfigID: 1, Track: "v720"}
	serves := servedFromVolume(map[api.TrackRef][]int64{ref: {5, 6}})
	if err := taker.ReleaseServing(func(api.TrackRef, int64) bool { return false }, serves); err != nil {
		t.Fatalf("ReleaseServing: %v", err)
	}
	want := [][2]int64{{4, 5}, {4, 5}, {7, 8}, {7, 8}}
	if got := sortedSpans(queriedMissing(t, taker)); !slices.Equal(got, want) {
		t.Errorf("the taker's view holds missing rows %v, want %v: the running node's unkept span "+
			"without 5 and 6, which the taker serves", got, want)
	}
	if got := queriedConcealed(t, taker); len(got) != 0 {
		t.Errorf("the taker adopted %v, want only unkept spans", got)
	}
	_ = taker.Close()
	if got := sortedSpans(missingFrom(allRecords(openFile(t, path)))); !slices.Equal(got, [][2]int64{{4, 8}, {4, 8}}) {
		t.Errorf("the file holds missing rows %v, want the running node's span once", got)
	}
}

// TestARunningNodeWritesItsHeldUnkeptSpansThroughBeforeItDrops is D-2576-3: the
// running node holds its log from its seal and drops every held row once the
// taker answered, so a mark it makes then, or one its ring made while held,
// reached no file. WriteUnkept writes the held unkept spans to the file and
// leaves the rest held: the drop discards those, and a release after it would
// not write the unkept spans twice.
func TestARunningNodeWritesItsHeldUnkeptSpansThroughBeforeItDrops(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running := openFile(t, path)
	openRows(t, running, channelA, epoch)
	running.Hold()
	unkeptSpan(t, running, 4, 6)
	mustAppend(t, openAppender(t, running, 0), api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 9, To: 10})
	if err := running.WriteUnkept(); err != nil {
		t.Fatalf("WriteUnkept: %v", err)
	}
	running.Drop()
	_ = running.Close()
	if got := missingFrom(allRecords(openFile(t, path))); !slices.Equal(got, [][2]int64{{4, 6}, {4, 6}}) {
		t.Errorf("the file holds missing rows %v, want the held unkept span alone", got)
	}

	again := filepath.Join(t.TempDir(), "timeline.db")
	takenBack := openFile(t, again)
	openRows(t, takenBack, channelA, epoch)
	takenBack.Hold()
	unkeptSpan(t, takenBack, 4, 6)
	if err := takenBack.WriteUnkept(); err != nil {
		t.Fatalf("WriteUnkept: %v", err)
	}
	if err := takenBack.Release(nil); err != nil {
		t.Fatalf("Release: %v", err)
	}
	_ = takenBack.Close()
	if got := missingFrom(allRecords(openFile(t, again))); !slices.Equal(got, [][2]int64{{4, 6}, {4, 6}}) {
		t.Errorf("after a release the file holds missing rows %v, want the span's two rows once", got)
	}
}

// TestATakerSplitsASpansTwoRowsAlike is review-2601-r2 N2: a taker adopts a
// span's two rows one after the other, and its ring can let a position go
// between them. Asked again for the second row, it would split that row
// otherwise than the first, leaving one row of a span alone, an open span in
// its view. It asks once per position, so both rows split alike.
func TestATakerSplitsASpansTwoRowsAlike(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running := openFile(t, path)
	openRows(t, running, channelA, epoch)
	taker := openFile(t, path)
	taker.Hold()
	unkeptSpan(t, running, 4, 8)
	ring := map[int64]bool{4: true, 5: true, 6: true, 7: true}
	serves := func(_ api.TrackRef, seg int64) bool {
		in := ring[seg]
		if seg == 7 { // the ring lets 4 and 5 go once the first row's scan has passed
			delete(ring, 4)
			delete(ring, 5)
		}
		return in
	}
	if err := taker.ReleaseServing(func(api.TrackRef, int64) bool { return false }, serves); err != nil {
		t.Fatalf("ReleaseServing: %v", err)
	}
	if got := queriedMissing(t, taker); len(got) != 0 {
		t.Errorf("the taker's view holds missing rows %v, want none: it served 4 to 7 when it read the span, "+
			"so each of its two rows leaves them all out", got)
	}
}

// TestWriteUnkeptNeverWritesOneRowOfASpan is review-2601-r2 N1: a writer
// appends a closed span's two rows one at a time, so WriteUnkept can run
// between them. Written alone, the first row is an open span to every reader,
// a gap from its From to the live edge; the second, appended held, would go
// with the drop. WriteUnkept writes a span's rows only together: one whose twin
// is not held yet stays held, with the rows after it.
func TestWriteUnkeptNeverWritesOneRowOfASpan(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running := openFile(t, path)
	openRows(t, running, channelA, epoch)
	running.Hold()
	appender := openAppender(t, running, 0)
	split := api.SegmentsMissing{ConfigID: 1, Track: "v720", From: 4, To: 6, Detected: epoch, Unkept: true}
	mustAppend(t, appender, split)
	unkeptSpan(t, running, 7, 8)
	if err := running.WriteUnkept(); err != nil {
		t.Fatalf("WriteUnkept: %v", err)
	}
	mustAppend(t, appender, split)
	running.Drop()
	_ = running.Close()
	if got := missingFrom(allRecords(openFile(t, path))); !slices.Equal(got, [][2]int64{{7, 8}, {7, 8}}) {
		t.Errorf("the file holds missing rows %v, want the whole span alone: none of the one split by the write",
			got)
	}
}

// TestTheSurvivorOfATakeoverWarnsOnceThatTheOtherProcessMarkedTheFile is
// #2686: a failed write in either process marks the one file both hold, and
// the next start sets it aside, the survivor's rows with it. The survivor says
// so once at its release, which the taker's ReleaseServing and the running
// node's take-back, Release(nil), both are; writes nothing more to the file;
// and goes on in memory.
func TestTheSurvivorOfATakeoverWarnsOnceThatTheOtherProcessMarkedTheFile(t *testing.T) {
	var logged strings.Builder
	path := filepath.Join(t.TempDir(), "timeline.db")
	survivor, err := Open(path, slog.New(slog.NewTextHandler(&logged, nil)))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = survivor.Close() })
	other := openFile(t, path)
	survivor.Hold()
	openRows(t, survivor, channelA, epoch)
	other.mu.Lock()
	other.file.failed(errors.New("a write failed in the other process"))
	other.file = nil
	other.mu.Unlock()

	if err := survivor.Release(nil); err != nil {
		t.Fatalf("Release: %v", err)
	}
	openRows(t, survivor, "ch-b", epoch.Add(time.Minute))
	survivor.Hold()
	if err := survivor.Release(nil); err != nil {
		t.Fatalf("the second Release: %v", err)
	}
	warned := strings.Count(logged.String(), `level=WARN msg="another process sharing the timeline database`)
	if warned != 1 || strings.Count(logged.String(), "level=WARN") != 1 {
		t.Errorf("the survivor logged %d WARN lines naming the other process's marker, want 1 and no other:\n%s",
			warned, logged.String())
	}
	survivor.mu.Lock()
	writing := survivor.file != nil
	survivor.mu.Unlock()
	if writing {
		t.Error("the survivor still writes to the file the next start sets aside")
	}
	if got := len(allRecords(survivor)); got != 4 {
		t.Errorf("the survivor holds %d rows in memory, want its 4", got)
	}
}

// TestATakerStillAdoptsTheUnkeptSpansOfAFileTheRunningNodeMarked is #2686 with
// D-2576-2: the marker says the next start sets the file aside, not that its
// rows no longer read. The running node's unkept span, written before its
// write failed, is adopted into the taker's view as from an unmarked file, so
// the taker lists those positions with their gap mark for the rest of its run.
func TestATakerStillAdoptsTheUnkeptSpansOfAFileTheRunningNodeMarked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	running := openFile(t, path)
	openRows(t, running, channelA, epoch)
	taker := openFile(t, path)
	taker.Hold()
	unkeptSpan(t, running, 4, 8)
	running.mu.Lock()
	running.file.failed(errors.New("a write failed in the running node"))
	running.file = nil
	running.mu.Unlock()

	if err := taker.ReleaseServing(func(api.TrackRef, int64) bool { return false }, nil); err != nil {
		t.Fatalf("ReleaseServing: %v", err)
	}
	if got := queriedMissing(t, taker); !slices.Equal(got, [][2]int64{{4, 8}, {4, 8}}) {
		t.Errorf("the taker's view holds missing rows %v, want the running node's unkept span", got)
	}
}
