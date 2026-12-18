package schedule

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// With no schedule declared, the hourly default is on: at 14:20Z the 14:00
// Programme is on and the 15:00 one is next (#1292 criterion 4).
func TestAChannelWithNoScheduleHasAnHourlyOne(t *testing.T) {
	s := New("svt1", nil)
	now, next := s.NowNext(utc("2026-10-22T14:20:00Z"))
	want := []api.ProgrammeEntry{
		{ProgrammeID: "svt1/2026-10-22T14:00:00Z", From: utc("2026-10-22T14:00:00Z"), To: utc("2026-10-22T15:00:00Z"), Title: "svt1 14:00"},
		{ProgrammeID: "svt1/2026-10-22T15:00:00Z", From: utc("2026-10-22T15:00:00Z"), To: utc("2026-10-22T16:00:00Z"), Title: "svt1 15:00"},
	}
	if now == nil || next == nil || !sameEntry(*now, want[0]) || !sameEntry(*next, want[1]) {
		t.Fatalf("NowNext = %v, %v; want %v, %v", now, next, want[0], want[1])
	}
}

// The hourly default holds the current hour and the next, on UTC hours
// whatever zone the instant is in.
func TestTheHourlyScheduleHoldsTheCurrentHourAndTheNext(t *testing.T) {
	stockholm := time.FixedZone("CEST", 2*60*60)
	entries := hourly("svt1", time.Date(2026, 10, 22, 16, 20, 0, 0, stockholm))
	if len(entries) != 2 {
		t.Fatalf("%d entries, want 2", len(entries))
	}
	if first, last := entries[0], entries[1]; !first.From.Equal(utc("2026-10-22T14:00:00Z")) ||
		!last.To.Equal(utc("2026-10-22T16:00:00Z")) || first.Title != "svt1 14:00" {
		t.Errorf("hourly spans %s %v to %v, want svt1 14:00 from 14:00Z to 16:00Z", first.Title, first.From, last.To)
	}
}

// writeXMLTV writes one svt1 programme per span to path, and moves the file's
// modification time to modified, as a converter's rewrite would.
func writeXMLTV(t *testing.T, path string, modified time.Time, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
}

const (
	scheduleA = `<tv><programme channel="svt1.svt.se" start="20261022140000 +0000" stop="20261022150000 +0000"><title>A</title></programme></tv>`
	scheduleB = `<tv><programme channel="svt1.svt.se" start="20261022140000 +0000" stop="20261022150000 +0000"><title>B</title></programme></tv>`
)

func xmltvSchedule(path string) *config.Schedule {
	return &config.Schedule{XMLTV: config.XMLTVSchedule{File: path, Channel: "svt1.svt.se", Refresh: config.Duration(time.Minute)}}
}

// titleOn is the title on air at at, asked after the poll loop's poll at polled,
// or with no poll for a zero polled.
func titleOn(t *testing.T, s *Schedule, polled, at time.Time) string {
	t.Helper()
	if !polled.IsZero() {
		s.poll(polled)
	}
	now, _ := s.NowNext(at)
	if now == nil {
		return ""
	}
	return now.Title
}

// A rewritten file is picked up at the first poll after it, and not before; a
// truncated or unparsable rewrite keeps the schedule last read (#1292
// criterion 3, PRD FR-2). Each poll is one step of Run's loop, taken here by
// hand at the instant Run's ticker would.
func TestARewrittenScheduleIsPickedUpWithinOnePollAndABrokenOneKeepsTheLast(t *testing.T) {
	path := filepath.Join(t.TempDir(), "svt1.xml")
	s := New("svt1", xmltvSchedule(path))
	t0 := utc("2026-10-22T14:00:10Z")
	modified := utc("2026-10-22T13:00:00Z")

	if title := titleOn(t, s, t0, t0); title != "" {
		t.Fatalf("with no file yet the schedule says %q, want nothing", title)
	}
	writeXMLTV(t, path, modified, scheduleA)
	if title := titleOn(t, s, t0.Add(PollInterval), t0.Add(PollInterval)); title != "A" {
		t.Fatalf("after the first poll with a file: %q, want A", title)
	}

	modified = modified.Add(time.Minute)
	writeXMLTV(t, path, modified, scheduleB)
	if title := titleOn(t, s, time.Time{}, t0.Add(2*PollInterval-time.Second)); title != "A" {
		t.Errorf("before the next poll: %q, want A still", title)
	}
	if title := titleOn(t, s, t0.Add(2*PollInterval), t0.Add(2*PollInterval)); title != "B" {
		t.Errorf("at the next poll: %q, want the rewrite, B", title)
	}

	for i, broken := range []string{scheduleA[:len(scheduleA)/2], "not XMLTV at all", ""} {
		modified = modified.Add(time.Minute)
		writeXMLTV(t, path, modified, broken)
		at := t0.Add(time.Duration(3+i) * PollInterval)
		if title := titleOn(t, s, at, at); title != "B" {
			t.Errorf("after the broken rewrite %q: %q, want the last good read, B", broken, title)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if title := titleOn(t, s, t0.Add(6*PollInterval), t0.Add(6*PollInterval)); title != "B" {
		t.Errorf("with the file gone: %q, want the last good read, B", title)
	}
}

// An XMLTV file that is empty or does not parse at its first read gives no
// schedule, never the hourly default in its place, and is not observed, so
// /api/streams serves no block for it (PRD FR-1, no fallback chain; #1404
// criterion 4).
func TestABrokenFileBeforeAnyGoodReadGivesNoSchedule(t *testing.T) {
	for name, body := range map[string]string{
		"empty": "", "not XMLTV": "not XMLTV at all", "truncated": scheduleA[:len(scheduleA)/2],
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "svt1.xml")
			writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), body)
			s := New("svt1", xmltvSchedule(path))
			at := utc("2026-10-22T14:20:00Z")
			s.poll(at)
			if now, next := s.NowNext(at); now != nil || next != nil {
				t.Errorf("NowNext = %v, %v; want nothing for either", now, next)
			}
			if observed, read := s.Observed(at); read {
				t.Errorf("observed at %v, want never read good", observed)
			}
		})
	}
}

// Past an XMLTV schedule's last entry there is no now and no next, never the
// last title held over (#1292 criterion 5, PRD FR-5).
func TestPastTheLastXMLTVEntryThereIsNoNowAndNoNext(t *testing.T) {
	path := filepath.Join(t.TempDir(), "svt1.xml")
	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), scheduleA)
	s := New("svt1", xmltvSchedule(path))
	s.poll(utc("2026-10-22T13:59:59Z"))

	if now, next := s.NowNext(utc("2026-10-22T13:59:59Z")); now != nil || next == nil || next.Title != "A" {
		t.Errorf("before A: NowNext = %v, %v; want nothing on and A next", now, next)
	}
	if now, next := s.NowNext(utc("2026-10-22T15:00:00Z")); now != nil || next != nil {
		t.Errorf("past the last entry: NowNext = %v, %v; want nothing for either", now, next)
	}
}

// Entries is every entry of the last good read, nested ones included and the
// same-start rule applied (Film kept over Trailer, the first in the file), and
// a copy: writing to it changes nothing NowNext answers (#1559).
func TestEntriesIsEveryPlannedEntryAndACopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "svt1.xml")
	programme := func(start, stop, title string) string {
		return `<programme channel="svt1.svt.se" start="20261022` + start + `00 +0000" stop="20261022` + stop +
			`00 +0000"><title>` + title + `</title></programme>`
	}
	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), "<tv>"+programme("1400", "1600", "Film")+
		programme("1400", "1405", "Trailer")+programme("1430", "1440", "Inner")+"</tv>")
	s := New("svt1", xmltvSchedule(path))
	s.poll(utc("2026-10-22T13:00:00Z"))

	entries := s.Entries(utc("2026-10-22T14:35:00Z"))
	var got []string
	for _, e := range entries {
		got = append(got, e.Title+" "+e.From.Format("1504")+"–"+e.To.Format("1504"))
	}
	if want := "Film 1400–1600, Inner 1430–1440"; strings.Join(got, ", ") != want {
		t.Fatalf("Entries = %q, want %s", got, want)
	}
	entries[1].Title = "written by a caller"
	if now, _ := s.NowNext(utc("2026-10-22T14:35:00Z")); now == nil || now.Title != "Inner" {
		t.Errorf("after a caller wrote to Entries' answer, NowNext's now = %v, want Inner", now)
	}
}

// Observed is the last good read's instant: the poll that read a rewrite, kept
// through polls that find the file unchanged, broken or gone, so a file its
// converter stopped rewriting ages (#1294). The hourly default is observed at
// every instant it is asked at.
func TestObservedIsTheLastGoodReadOfARewrite(t *testing.T) {
	if at, read := New("svt1", nil).Observed(utc("2026-10-22T14:20:00Z")); !read || !at.Equal(utc("2026-10-22T14:20:00Z")) {
		t.Errorf("the hourly default is observed at %v (%t), want the instant asked", at, read)
	}

	path := filepath.Join(t.TempDir(), "svt1.xml")
	s := New("svt1", xmltvSchedule(path))
	t0 := utc("2026-10-22T14:00:10Z")
	s.poll(t0)
	if _, read := s.Observed(t0); read {
		t.Fatal("a file not yet written is observed")
	}
	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), scheduleA)
	read1 := t0.Add(PollInterval)
	for i, at := range []time.Time{read1, read1.Add(PollInterval), read1.Add(10 * PollInterval)} {
		if i == 2 {
			writeXMLTV(t, path, utc("2026-10-22T13:01:00Z"), "not XMLTV at all")
		}
		s.poll(at)
		if observed, read := s.Observed(at); !read || !observed.Equal(read1) {
			t.Errorf("at %v: observed %v (%t), want the first good read, %v", at, observed, read, read1)
		}
	}
	writeXMLTV(t, path, utc("2026-10-22T13:02:00Z"), scheduleB)
	s.poll(read1.Add(11 * PollInterval))
	if observed, _ := s.Observed(read1.Add(11 * PollInterval)); !observed.Equal(read1.Add(11 * PollInterval)) {
		t.Errorf("after a good rewrite: observed %v, want the poll that read it", observed)
	}
}

// A table hands every reader of a channel's schedule the same instance while
// its source is unchanged, so the producer and /api/streams read one file at one
// poll and agree on its last good read, and a new one when the source changes
// (#1294).
func TestATableHandsEveryReaderOneSchedulePerSource(t *testing.T) {
	schedules := NewSchedules(nil)
	hourly := schedules.For("svt1", nil)
	if schedules.For("svt1", nil) != hourly {
		t.Error("an unchanged source built a second schedule")
	}
	file := schedules.For("svt1", xmltvSchedule("/a.xml"))
	if file == hourly {
		t.Error("a changed source kept the schedule built from the old one")
	}
	if schedules.For("svt1", xmltvSchedule("/a.xml")) != file {
		t.Error("an equal source from a new document built a second schedule")
	}
	schedules.Forget("svt1")
	if schedules.For("svt1", xmltvSchedule("/a.xml")) == file {
		t.Error("a forgotten channel kept its schedule")
	}
}

// A reader's Lookup answers the instance the channel's stage installed, with
// its own source or any other, and never installs one of its own: a
// scrape that took the configuration before a reapply changed the channel's
// schedule cannot displace the instance the restarted channel's poll loop reads
// into, which would leave every later reader on one nobody polls (#1402 review,
// N3). For a channel the table holds nothing for it answers a new schedule, and
// keeps it no more than before (#1637 criterion 2).
func TestALookupNeverDisplacesTheChannelsSchedule(t *testing.T) {
	schedules := NewSchedules(nil)
	running := schedules.For("svt1", xmltvSchedule("/new.xml"))
	if schedules.Lookup("svt1", xmltvSchedule("/new.xml")) != running {
		t.Error("a lookup with the channel's own source did not answer the installed schedule")
	}
	if schedules.Lookup("svt1", xmltvSchedule("/old.xml")) != running {
		t.Error("a lookup with another source did not answer the installed schedule")
	}
	if schedules.For("svt1", xmltvSchedule("/new.xml")) != running {
		t.Error("a lookup with a replaced source displaced the channel's schedule")
	}
	unheld := schedules.Lookup("svt2", xmltvSchedule("/new.xml"))
	if _, read := unheld.Observed(utc("2026-10-22T14:20:00Z")); read || unheld.xmltv == nil {
		t.Error("a lookup for a channel holding nothing did not answer a new, unread XMLTV schedule")
	}
	if schedules.For("svt2", xmltvSchedule("/new.xml")) == unheld {
		t.Error("a lookup for a channel holding nothing installed the schedule it answered")
	}
	// A move to the hourly default, too, answers the installed schedule until
	// the stage installs the new source.
	if schedules.Lookup("svt1", nil) != running {
		t.Error("a lookup with no source did not answer the installed schedule")
	}
	at := utc("2026-10-22T14:20:00Z")
	if now, _ := schedules.Lookup("hourly", nil).NowNext(at); now == nil || now.Title != "hourly 14:00" {
		t.Errorf("a lookup for a channel holding nothing answered %v, want the hourly default", now)
	}
}

// A read of a changed file stamp that fails logs one WARN line naming the
// channel, the file and the error; the same stamp failing again at later polls
// logs nothing more, and a new stamp that fails logs again (decision, user,
// 2026-10-26, #1294).
func TestAFailedReadWarnsOncePerFileStamp(t *testing.T) {
	var logged strings.Builder
	path := filepath.Join(t.TempDir(), "svt1.xml")
	s := NewSchedules(slog.New(slog.NewTextHandler(&logged, nil))).For("svt1", xmltvSchedule(path))
	t0 := utc("2026-10-22T14:00:10Z")
	warnings := func() int { return strings.Count(logged.String(), "level=WARN") }

	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), "not XMLTV at all")
	for i := 1; i <= 3; i++ {
		s.poll(t0.Add(time.Duration(i) * PollInterval))
	}
	if n := warnings(); n != 1 {
		t.Fatalf("three polls of one broken stamp logged %d WARN lines, want 1:\n%s", n, logged.String())
	}
	for _, want := range []string{"channel=svt1", "file=" + path, "error="} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the WARN line does not carry %s:\n%s", want, logged.String())
		}
	}

	writeXMLTV(t, path, utc("2026-10-22T13:01:00Z"), "still not XMLTV")
	s.poll(t0.Add(4 * PollInterval))
	if n := warnings(); n != 2 {
		t.Errorf("a new broken stamp logged %d WARN lines in all, want 2:\n%s", n, logged.String())
	}

	writeXMLTV(t, path, utc("2026-10-22T13:02:00Z"), scheduleA)
	s.poll(t0.Add(5 * PollInterval))
	if n := warnings(); n != 2 {
		t.Errorf("a good rewrite logged a WARN line:\n%s", logged.String())
	}
}

// A file that does not exist logs one WARN line naming the channel, the file
// and the error, however many polls find it missing; once it appears it is read
// at the next poll, and a later absence warns again (#1422 criterion 1;
// decision, user, 2026-10-27).
func TestAMissingFileWarnsOncePerAbsenceAndIsReadWhenItAppears(t *testing.T) {
	var logged strings.Builder
	path := filepath.Join(t.TempDir(), "svt1.xml")
	s := NewSchedules(slog.New(slog.NewTextHandler(&logged, nil))).For("svt1", xmltvSchedule(path))
	t0 := utc("2026-10-22T14:00:10Z")
	warnings := func() int { return strings.Count(logged.String(), "level=WARN") }

	for i := range 3 {
		s.poll(t0.Add(time.Duration(i) * PollInterval))
	}
	if n := warnings(); n != 1 {
		t.Fatalf("three polls of a missing file logged %d WARN lines, want 1:\n%s", n, logged.String())
	}
	for _, want := range []string{"channel=svt1", "file=" + path, "no such file"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the WARN line does not carry %s:\n%s", want, logged.String())
		}
	}

	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), scheduleA)
	at := t0.Add(3 * PollInterval)
	if title := titleOn(t, s, at, at); title != "A" {
		t.Errorf("at the first poll after the file appeared: %q, want A", title)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for i := 4; i < 7; i++ {
		s.poll(t0.Add(time.Duration(i) * PollInterval))
	}
	if n := warnings(); n != 2 {
		t.Errorf("a second absence over three polls logged %d WARN lines in all, want 2:\n%s", n, logged.String())
	}

	// The file comes back unchanged, at the stamp last read good (a flapping
	// mount, a sync tool keeping its mtime), so it is not read again; going
	// missing once more is a third absence (#1422 review r1, B1).
	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), scheduleA)
	s.poll(t0.Add(7 * PollInterval))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	s.poll(t0.Add(8 * PollInterval))
	if n := warnings(); n != 3 {
		t.Errorf("an absence after the file came back at its last good stamp logged %d WARN lines in all, want 3:\n%s",
			n, logged.String())
	}
}

// An XMLTV file that parses but holds no programme for its channel id, the
// typo'd id the file never names, logs one WARN line naming the id once per
// rewrite however many polls find it, and gives the channel no schedule (#1422
// criterion 2).
func TestAFileWithNoProgrammeForItsChannelWarnsOncePerStamp(t *testing.T) {
	var logged strings.Builder
	path := filepath.Join(t.TempDir(), "svt1.xml")
	source := xmltvSchedule(path)
	source.XMLTV.Channel = "svt1.svt.sw"
	s := NewSchedules(slog.New(slog.NewTextHandler(&logged, nil))).For("svt1", source)
	t0 := utc("2026-10-22T14:00:10Z")
	warnings := func() int { return strings.Count(logged.String(), "level=WARN") }

	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), scheduleA)
	for i := range 3 {
		s.poll(t0.Add(time.Duration(i) * PollInterval))
	}
	if n := warnings(); n != 1 {
		t.Fatalf("three polls of one stamp with no programme for the channel logged %d WARN lines, want 1:\n%s",
			n, logged.String())
	}
	for _, want := range []string{"channel=svt1", "file=" + path, "xmltvChannel=svt1.svt.sw"} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("the WARN line does not carry %s:\n%s", want, logged.String())
		}
	}
	if title := titleOn(t, s, time.Time{}, t0); title != "" {
		t.Errorf("the channel has %q on air from a file with no programme for it", title)
	}

	writeXMLTV(t, path, utc("2026-10-22T13:01:00Z"), scheduleB)
	s.poll(t0.Add(3 * PollInterval))
	if n := warnings(); n != 2 {
		t.Errorf("a rewrite still holding no programme for the channel logged %d WARN lines in all, want 2:\n%s",
			n, logged.String())
	}
}

// Observed is never after the instant asked at. The producer and /api/streams
// read one schedule on one clock but take their instants apart, so one may read
// a rewrite at a later instant than the other asks at; the earlier asker is told
// the schedule was observed at its own instant, never in its future, so the age
// it serves is never negative (#1294 review).
func TestObservedIsNeverAfterTheInstantAsked(t *testing.T) {
	path := filepath.Join(t.TempDir(), "svt1.xml")
	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), scheduleA)
	s := New("svt1", xmltvSchedule(path))
	later := utc("2026-10-22T14:00:00.005Z")
	s.poll(later)

	earlier := later.Add(-3 * time.Millisecond)
	if observed, read := s.Observed(earlier); !read || !observed.Equal(earlier) {
		t.Errorf("asked at %v after a read at %v: observed %v (%t), want %v", earlier, later, observed, read, earlier)
	}
}

// A live edit of a channel's schedule source, here only its refresh, keeps the
// readers on the schedule the channel's poll loop reads until the follower
// swaps: Lookup with the edited source is observed and answers now/next through
// the window up to the follower's tick, where it answered a never-read schedule
// and /api/streams, the age series and the origin's next went blank for up to
// PollInterval (#1637 criterion 1). After the swap the readers are on the new
// source's schedule once its first read lands, which its loop takes at once.
func TestALiveScheduleEditKeepsTheReadersOnTheHeldScheduleUntilTheSwap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "svt1.xml")
	writeXMLTV(t, path, utc("2026-10-22T13:00:00Z"), scheduleA)
	before := xmltvSchedule(path)
	edited := xmltvSchedule(path)
	edited.XMLTV.Refresh = config.Duration(2 * time.Minute)

	schedules := NewSchedules(nil)
	followed := schedules.Follow("svt1", before)
	held := followed.current.Load()
	reads := make(chan struct{}, 1)
	held.readFile = func(name string) ([]byte, error) {
		reads <- struct{}{}
		return os.ReadFile(name)
	}
	var declared atomic.Pointer[config.Schedule]
	declared.Store(before)
	live := func(api.ChannelID) (*config.Schedule, bool) { return declared.Load(), true }

	clock := timing.NewScriptedClock(utc("2026-10-22T14:00:10Z"))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		followed.Run(ctx, clock, live)
	}()
	defer func() { cancel(); <-done }()
	<-reads
	held.mu.Lock()
	held.mu.Unlock() //nolint:staticcheck // an empty critical section: waiting for the first poll to publish

	answers := func(when string, at time.Time) {
		t.Helper()
		plan := schedules.Lookup("svt1", edited)
		if observed, read := plan.Observed(at); !read || !observed.Equal(utc("2026-10-22T14:00:10Z")) {
			t.Errorf("%s: observed %v (%t), want the first read at 14:00:10Z", when, observed, read)
		}
		if now, _ := plan.NowNext(at); now == nil || now.Title != "A" {
			t.Errorf("%s: now %v, want A", when, now)
		}
	}
	declared.Store(edited)
	answers("at the edit", clock.Now())
	answers("a second before the follower's tick", clock.Advance(PollInterval-time.Second))

	clock.Advance(time.Second)
	if !clock.SettleTicks(testsupport.WaitCap(t)) {
		t.Fatal("the follower did not take its tick within the wait cap")
	}
	swapped := followed.current.Load()
	if swapped == held || schedules.Lookup("svt1", edited) != swapped {
		t.Fatal("the follower did not install the edited source at its tick")
	}
	// The new schedule's loop reads at once; its next tick proves that read done.
	clock.Advance(PollInterval)
	if !clock.SettleTicks(testsupport.WaitCap(t)) {
		t.Fatal("the new schedule's loop did not take its tick within the wait cap")
	}
	if now, _ := schedules.Lookup("svt1", edited).NowNext(clock.Now()); now == nil || now.Title != "A" {
		t.Errorf("after the swap's first read: now %v, want A", now)
	}
}
