package schedule

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// PollInterval is how often an XMLTV file's modification time is checked: the
// cadence /api/streams judges service information stale at (decision, user,
// 2026-10-22, #1292). No fsnotify.
const PollInterval = 30 * time.Second

// Schedule is one channel's planned schedule. It is safe for concurrent use.
//
// An XMLTV file is read only by Run, its poll loop, which publishes each good read
// whole; NowNext and Observed read the last one published and never the
// file, so a slow or hung read stalls the poll loop and no reader (#1402).
type Schedule struct {
	channel  api.ChannelID
	xmltv    *config.XMLTVSchedule // nil: the hourly default
	log      *slog.Logger          // nil discards
	readFile func(name string) ([]byte, error)

	last atomic.Pointer[snapshot] // the last good read; nil before the first

	mu     sync.Mutex // held by a poll, never by a reader
	read   stamp      // the file as of the last good read
	failed stamp      // the file as of the last read that failed, warned once
}

// snapshot is one good read of the file. It is never written to after it is
// published, so a reader may range over its entries unlocked.
type snapshot struct {
	entries []api.ProgrammeEntry // ordered by From
	readAt  time.Time            // the instant of the poll that read it
}

// stamp is what says a file was rewritten: its modification time and size.
type stamp struct {
	modified time.Time
	size     int64
}

// New returns channel's schedule as source names it: an XMLTV file, or with
// source nil, the hourly default. It reads nothing until Run polls it.
func New(channel api.ChannelID, source *config.Schedule) *Schedule {
	return &Schedule{channel: channel, xmltv: xmltvOf(source), readFile: os.ReadFile}
}

// xmltvOf is the XMLTV file source names, or nil for the hourly default.
func xmltvOf(source *config.Schedule) *config.XMLTVSchedule {
	if source == nil {
		return nil
	}
	return &source.XMLTV
}

// ProgrammeID is the identity of the Programme channel's schedule starts at
// from (decision, user, 2026-10-22): "svt1/2026-10-22T14:00:00Z".
func ProgrammeID(channel api.ChannelID, from time.Time) api.ProgrammeID {
	return api.ProgrammeID(string(channel) + "/" + from.UTC().Format(time.RFC3339))
}

// NowNext returns the Programme on at at, and the first one starting after at.
// Either is nil when the schedule holds none: past an XMLTV file's last entry
// both are, never the last title held over.
func (s *Schedule) NowNext(at time.Time) (now, next *api.ProgrammeEntry) {
	for _, entry := range s.entriesAt(at) {
		if !entry.From.After(at) && at.Before(entry.To) {
			now = &entry
		}
		if entry.From.After(at) && next == nil {
			next = &entry
		}
	}
	return now, next
}

// Entries is the schedule as of at, ordered by From, every entry NowNext
// chooses among: overlapping ones included, the same-start rule already
// applied. For an XMLTV file it is the whole last good read; the hourly default
// holds only two hours per instant, the hour at at and the next, so a caller
// wanting a longer span asks again later on. It is a copy, so no caller can
// alias the published read.
func (s *Schedule) Entries(at time.Time) []api.ProgrammeEntry {
	return slices.Clone(s.entriesAt(at))
}

// entriesAt is the schedule as of at, ordered by From: for an XMLTV file, its
// last good read, which touches no file.
func (s *Schedule) entriesAt(at time.Time) []api.ProgrammeEntry {
	if s.xmltv == nil {
		return hourly(s.channel, at)
	}
	if last := s.last.Load(); last != nil {
		return last.entries
	}
	return nil
}

// Observed is when the schedule as of at was last read good, on the node's
// clock, and whether it ever was. The hourly default reads nothing and is never
// old: it is observed at at. An XMLTV file is observed when a rewrite of it was
// last read and parsed, so a file its converter stopped rewriting, or whose
// read hangs, ages. It is never after at: the poll loop may have read a rewrite
// since at was taken, and an age is never negative.
func (s *Schedule) Observed(at time.Time) (time.Time, bool) {
	if s.xmltv == nil {
		return at, true
	}
	last := s.last.Load()
	if last == nil {
		return time.Time{}, false
	}
	if last.readAt.After(at) {
		return at, true
	}
	return last.readAt, true
}

// Run polls the XMLTV file on clock, at once and then every PollInterval, until
// ctx ends. It is the only caller that reads the file, so a slow or hung read
// stalls this goroutine alone and the readout only ages (#1402). The
// hourly default reads nothing and returns at once.
func (s *Schedule) Run(ctx context.Context, clock timing.Scheduler) {
	if s.xmltv == nil {
		return
	}
	ticker := clock.NewTicker(PollInterval)
	defer ticker.Stop()
	for {
		s.poll(clock.Now())
		select {
		case <-ctx.Done():
			return
		case <-ticker.Ticks():
		}
	}
}

// absent is the stamp of a file that does not exist or cannot be stat'ed.
var absent = stamp{size: -1}

// poll re-reads the file when it changed since the last good read. A file
// that is missing, cannot be read or does not parse leaves the last good read in
// place, and is tried again at the next poll (PRD FR-2). Such a poll logs one
// WARN line per file stamp, a missing file's included, so a broken file costs one
// line per rewrite and a missing one a line per absence rather than one per poll
// (decisions, user, 2026-10-26, #1294, and 2026-10-27, #1422). A good read that
// gives the channel no programme logs one WARN line of its own, once per stamp
// since a stamp read good is not read again (#1422). Two poll loops of one
// schedule, a stopping run's and its restart's, take turns.
func (s *Schedule) poll(at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	file := absent
	info, err := os.Stat(s.xmltv.File)
	if err == nil {
		file = stamp{modified: info.ModTime(), size: info.Size()}
		if file == s.read {
			s.failed = stamp{} // back as last read good: a later absence is a new one
			return
		}
		if err = s.load(file, at); err == nil {
			return
		}
	}
	if file != s.failed && s.log != nil {
		s.log.Warn("the channel's schedule file could not be read; it keeps the schedule it last read",
			"channel", s.channel, "file", s.xmltv.File, "error", err)
	}
	s.failed = file
}

// load reads and parses the file at stamp file and publishes it as the last
// good read. The caller holds s.mu.
func (s *Schedule) load(file stamp, at time.Time) error {
	data, err := s.readFile(s.xmltv.File)
	if err != nil {
		return err
	}
	entries, err := parseXMLTV(data, s.xmltv.Channel, s.channel)
	if err != nil {
		return err
	}
	if len(entries) == 0 && s.log != nil {
		s.log.Warn("the channel's schedule file holds no programme for its XMLTV channel",
			"channel", s.channel, "file", s.xmltv.File, "xmltvChannel", s.xmltv.Channel)
	}
	s.read, s.failed = file, stamp{}
	s.last.Store(&snapshot{entries: entries, readAt: at})
	return nil
}

// hourly is the generated schedule at at: the current UTC hour and the next,
// the two NowNext reads (decision, user, 2026-10-26, #1403).
func hourly(channel api.ChannelID, at time.Time) []api.ProgrammeEntry {
	first := at.UTC().Truncate(time.Hour)
	entries := make([]api.ProgrammeEntry, 0, 2)
	for from := first; len(entries) < cap(entries); from = from.Add(time.Hour) {
		entries = append(entries, api.ProgrammeEntry{
			ProgrammeID: ProgrammeID(channel, from),
			From:        from,
			To:          from.Add(time.Hour),
			Title:       fmt.Sprintf("%s %02d:00", channel, from.Hour()),
		})
	}
	return entries
}

// Schedules is the node's table of channel schedules, one instance per channel,
// so the Programme producer and /api/streams read one poll loop's last good read
// and agree on it. A channel's entry outlives a restart that keeps its
// source, and is replaced when the source changes. A nil table holds nothing and
// builds a new schedule on every call.
type Schedules struct {
	log *slog.Logger // handed to every schedule this table builds; nil discards

	mu   sync.Mutex
	held map[api.ChannelID]*Schedule
}

// NewSchedules returns an empty table whose schedules log to log. Nil discards.
func NewSchedules(log *slog.Logger) *Schedules {
	return &Schedules{log: log, held: map[api.ChannelID]*Schedule{}}
}

// For returns channel's schedule as source names it, building it on first sight
// or when source differs from the one it was built from.
func (t *Schedules) For(channel api.ChannelID, source *config.Schedule) *Schedule {
	if t == nil {
		return New(channel, source)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	built := New(channel, source)
	built.log = t.log
	if held, ok := t.held[channel]; ok && sameSource(held.xmltv, built.xmltv) {
		return held
	}
	t.held[channel] = built
	return built
}

// Lookup is For for a reader, which never installs: only the channel's stage
// does, so a reader asking with a ChannelConfig a reapply has since replaced
// cannot displace the instance the channel's poll loop reads into (#1402).
// It is the schedule the table holds for channel, whatever source that was
// built from, and a new one, for an XMLTV file never read, only for a channel
// the table holds nothing for. The trade (decision, user, 2026-11-09, #1637):
// until the channel's stage installs an edited source, a reader sees the
// schedule the channel's poll loop still reads, the one the Programme producer
// answers from, rather than one nobody has read, which has no now/next and no
// observed instant; a move to the hourly default included.
func (t *Schedules) Lookup(channel api.ChannelID, source *config.Schedule) *Schedule {
	built := New(channel, source)
	if t == nil {
		return built
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if held, ok := t.held[channel]; ok {
		return held
	}
	return built
}

// Forget drops a channel's entry, for a channel a reapply removed.
func (t *Schedules) Forget(channel api.ChannelID) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.held, channel)
}

// sameSource reports whether two sources name the same schedule.
func sameSource(a, b *config.XMLTVSchedule) bool {
	return a == b || (a != nil && b != nil && *a == *b)
}

// Followed is a channel's schedule as the live configuration names it: the
// channel's sink reads now/next through it, and Run swaps what it reads when an
// edit moves the source (#1423).
type Followed struct {
	table   *Schedules
	channel api.ChannelID
	source  *config.Schedule // the source it was built from; Run starts from it

	current atomic.Pointer[Schedule]
}

// Follow returns channel's schedule as source names it, installed in t (For),
// for Run to keep to the live configuration's source.
func (t *Schedules) Follow(channel api.ChannelID, source *config.Schedule) *Followed {
	f := &Followed{table: t, channel: channel, source: source}
	f.current.Store(t.For(channel, source))
	return f
}

// NowNext is the current schedule's NowNext.
func (f *Followed) NowNext(at time.Time) (now, next *api.ProgrammeEntry) {
	return f.current.Load().NowNext(at)
}

// Run runs the current schedule's poll loop until ctx ends and, with live
// set, asks it for the channel's source once per PollInterval. A source that
// moved is installed in the table, which /api/streams reads, and the old loop is
// stopped and the new one started, so one loop runs per channel and the new
// source is read within one poll of the edit. A stopped loop whose read hangs
// returns once the read does; it holds its own schedule's lock and no other.
func (f *Followed) Run(ctx context.Context, clock timing.Scheduler, live func(api.ChannelID) (*config.Schedule, bool)) {
	if live == nil {
		f.current.Load().Run(ctx, clock)
		return
	}
	ticker := clock.NewTicker(PollInterval)
	defer ticker.Stop()
	source := f.source
	for {
		polling, stop := context.WithCancel(ctx)
		go f.current.Load().Run(polling, clock)
		next := source
		for sameSource(xmltvOf(next), xmltvOf(source)) {
			select {
			case <-ctx.Done():
				stop()
				return
			case <-ticker.Ticks():
				if declared, ok := live(f.channel); ok {
					next = declared
				}
			}
		}
		stop()
		source = next
		f.current.Store(f.table.For(f.channel, source))
	}
}
