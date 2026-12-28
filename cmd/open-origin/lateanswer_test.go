//go:build unix

package main

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/ingest/handoff"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: what a takeover leaves on the volume and in the log when the
// running node's drain timeout and the taker's answer cross (#2516, D-2516-1).
// Both processes are real spills and real logs on one segdir and one database;
// only the running node's hand-off half is played by the test, so its timer
// can fall where each case needs it.

// Their shortfalls tell the two processes' concealment rows apart in the log.
const (
	runningShortfall = 10 * time.Millisecond
	takerShortfall   = 20 * time.Millisecond
)

func runningCut(seg int64) []byte { return []byte{byte(seg), 0xAA} }
func takerCut(seg int64) []byte   { return []byte{byte(seg), 0xEE, 0xEE} }

// spillResident is a store.Reporter that keeps the bytes the spill last said
// it holds of newsTrack: the quota's books for the one track the volume holds.
type spillResident struct {
	mu    sync.Mutex
	bytes int64
}

func (r *spillResident) SpillResident(ref api.TrackRef, bytes int64) {
	if ref == newsTrack {
		r.mu.Lock()
		r.bytes = bytes
		r.mu.Unlock()
	}
}

func (r *spillResident) held() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bytes
}

func (*spillResident) PartitionEvicted(api.TrackRef, int64, int)   {}
func (*spillResident) Resident(api.TrackRef, int)                  {}
func (*spillResident) HeldByCommit(api.TrackRef, int)              {}
func (*spillResident) TimeShiftDepth(api.ChannelID, time.Duration) {}
func (*spillResident) PackWritten(api.TrackRef, int64, int64)      {}
func (*spillResident) PackRefused(api.TrackRef, int64)             {}
func (*spillResident) SpillReadFailed(api.TrackRef)                {}
func (*spillResident) Released(api.TrackRef)                       {}

// pressed is one press on a segdir: the running node has committed 0..7 of
// newsTrack and sealed, holding 8..17 and a concealment row for each; the taker
// has cut 7 unlike it and 8 up to cutTo, each concealed, all held, and is on
// the running node's hand-off socket, which hand plays.
type pressed struct {
	segdir    string
	running   *store.Spill
	resident  *spillResident
	runningDB *timeline.InProcess
	sealed    api.Term

	taking   *handoff.Taking
	taker    *store.Spill
	takerDB  *timeline.InProcess
	segments *store.Memory
	session  api.SegmentWriteSession
	logs     *lockedLog
	cfg      *config.Config                // the taker's, whose drain timeout a case may shorten before run
	signals  chan os.Signal                // what the taker's start watch reads
	tee      io.Writer                     // where run copies the taker's log too, when set
	run      func(tier takeoverTier) error // the taker's takeOverWrites
}

func press(t *testing.T, cutTo int64, hand func(p *pressed, h *handoff.Handoff)) *pressed {
	t.Helper()
	cfg := handoffConfig(t, "news")
	segdir := cfg.Node.SegDir
	retention := func(api.ChannelID) store.Retention {
		return store.Retention{Window: 40 * time.Second, SegmentDuration: 2 * time.Second}
	}
	p := &pressed{segdir: segdir, resident: &spillResident{}, logs: &lockedLog{}, cfg: cfg,
		signals: make(chan os.Signal)}
	var err error
	if p.running, err = store.NewSpill(store.SpillOptions{Dir: segdir, Retention: retention,
		Reporter: p.resident}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.running.ReclaimPreviousRuns(cfg.ChannelIDs()); err != nil { // marks the segdir
		t.Fatal(err)
	}
	path := store.TimelineDatabase(segdir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	open := func() *timeline.InProcess {
		events, err := timeline.Open(path, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = events.Close() })
		return events
	}
	scope := api.WriteScope{Channel: newsTrack.Channel, ConfigID: newsTrack.ConfigID}
	conceal := func(events *timeline.InProcess, from, to int64, shortfall time.Duration) {
		appender, err := events.OpenAppend(t.Context(), scope)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = appender.Close() }()
		for seg := from; seg < to; seg++ {
			if err := appender.Append(api.SegmentConcealed{ConfigID: newsTrack.ConfigID, Track: newsTrack.Track,
				Position: seg, Policy: api.ConcealShort, Shortfall: shortfall}); err != nil {
				t.Fatal(err)
			}
		}
	}

	// The running node: 0..7 committed, sealed, 8..17 held.
	p.runningDB = open()
	p.running.FenceWith(p.runningDB)
	if err := p.running.TakeTerm(newsTrack.Channel); err != nil {
		t.Fatal(err)
	}
	p.sealed, _ = p.runningDB.WriterTerm(newsTrack.Channel)
	for seg := range int64(8) {
		if err := p.running.Put(newsTrack, seg, runningCut(seg)); err != nil {
			t.Fatal(err)
		}
	}
	p.runningDB.Hold()
	if err := p.running.Seal(t.Context()); err != nil {
		t.Fatal(err)
	}
	for seg := int64(8); seg < 18; seg++ {
		if err := p.running.Put(newsTrack, seg, runningCut(seg)); err != nil {
			t.Fatal(err)
		}
	}
	conceal(p.runningDB, 8, 18, runningShortfall)

	// Its hand-off socket, which hand plays once the taker is on it.
	socket := store.HandoffSocket(segdir)
	listener, err := handoff.Listen(socket)
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() {
		served <- handoff.Serve(listener, func() handoff.Offer { return handoff.Offer{} },
			func(h *handoff.Handoff) {
				if err := h.Seal(map[api.ChannelID]api.Term{newsTrack.Channel: p.sealed}); err != nil {
					t.Error(err)
					return
				}
				hand(p, h)
			})
	}()
	t.Cleanup(func() { _ = listener.Close(); <-served })

	// The taker, holding everything from its start: 7 cut unlike the running
	// node, and 8 up to cutTo.
	p.takerDB = open()
	p.takerDB.Hold()
	if p.taker, err = store.NewSpill(store.SpillOptions{Dir: segdir, Retention: retention}); err != nil {
		t.Fatal(err)
	}
	p.taker.FenceWith(p.takerDB)
	p.taker.Hold()
	p.segments = store.NewMemory(store.Options{WriteThrough: p.taker, Retention: retention})
	if p.session, err = p.segments.OpenWrite(t.Context(), scope); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.session.Close() })
	p.cut(t, 7, cutTo)
	conceal(p.takerDB, 7, cutTo, takerShortfall)
	if p.taking, err = takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	t.Cleanup(p.taking.Close)
	p.run = func(tier takeoverTier) error {
		start := watchStart(p.signals, &monitor.Readiness{})
		defer start.end()
		var out io.Writer = p.logs
		if p.tee != nil {
			out = io.MultiWriter(p.logs, p.tee)
		}
		return takeOverWrites(start, p.taking, p.cfg, slog.New(slog.NewTextHandler(out, nil)), tier, p.segments,
			p.takerDB, &atomic.Bool{}, nil)
	}
	return p
}

// cut is the taker's channel completing from up to to; what it cannot write
// through, fenced, is its own concern.
func (p *pressed) cut(t *testing.T, from, to int64) {
	t.Helper()
	for seg := from; seg < to; seg++ {
		if err := p.session.AppendChunk(newsTrack.Track, seg, takerCut(seg)); err != nil {
			t.Fatal(err)
		}
		_ = p.session.CompleteSegment(newsTrack.Track, seg)
	}
}

// concealed is each concealment row the log's file holds for newsTrack, as a
// third process reading it sees them: position to shortfall, and how many.
func concealed(t *testing.T, segdir string) (map[int64]time.Duration, int) {
	t.Helper()
	reader, err := timeline.Open(store.TimelineDatabase(segdir), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	rows, err := reader.QueryChannel(newsTrack.Channel, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	out, n := map[int64]time.Duration{}, 0
	for _, row := range rows {
		if row, ok := row.(api.SegmentConcealed); ok {
			out[row.Position] = row.Shortfall
			n++
		}
	}
	return out, n
}

// onVolume is the bytes of every file under the channel's directory.
func onVolume(t *testing.T, segdir string) int64 {
	t.Helper()
	var total int64
	err := filepath.WalkDir(filepath.Join(segdir, string(newsTrack.Channel)), func(_ string, entry fs.DirEntry,
		err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		info, err := entry.Info()
		total += info.Size()
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return total
}

// expiring is the taker's tier at base's order, where it released before it
// answered: once its Release has committed what it rolled, the running node's
// drain timeout falls, and it goes on once the take-back is done.
type expiring struct {
	*store.Spill
	expire   func()
	tookBack <-chan struct{}
}

func (e expiring) Release() ([]store.Unwritten, error) {
	unwritten, err := e.Spill.Release()
	e.Settle()
	e.expire()
	<-e.tookBack
	return unwritten, err
}

// TestALateAnswerLeavesTheVolumeAndTheLogTheRunningNodesAlone is #2516 at the
// node (D-2516-1, the user 2026-12-03). The running node's drain timeout falls
// before the taker's answer reaches it, at either of the issue's two points:
// with the taker's channel at 12, inside what base's Release wrote, or at 18,
// after it. The running node takes its term back and writes what it held.
// Afterwards the volume holds every position, each its own cut, the quota it
// counts is the volume's, and the log holds its rows alone. The taker, which
// writes only once its answer is acknowledged, wrote nothing and logged no
// withdrawn line.
func TestALateAnswerLeavesTheVolumeAndTheLogTheRunningNodesAlone(t *testing.T) {
	for _, row := range []struct {
		name string
		at   int64
	}{
		{"during the taker's Release", 12},
		{"after the taker's Release", 18},
	} {
		t.Run(row.name, func(t *testing.T) {
			expire, tookBack := make(chan struct{}), make(chan struct{})
			p := press(t, row.at, func(p *pressed, h *handoff.Handoff) {
				defer close(tookBack)
				select { // the timer, or an answer it crossed with
				case <-expire:
				case <-h.Answered():
				}
				h.Refuse(errTakerUnanswered)
				if err := errors.Join(p.running.TakeTerm(newsTrack.Channel), releaseHeld(p.running),
					p.runningDB.Release(nil)); err != nil {
					t.Errorf("the running node's take-back: %v", err)
				}
			})
			wrote := p.run(expiring{Spill: p.taker, expire: sync.OnceFunc(func() { close(expire) }),
				tookBack: tookBack})
			if !errors.Is(wrote, errTakeoverEnded) {
				t.Errorf("the late taker's takeOverWrites returned %v, want errTakeoverEnded", wrote)
			}
			<-tookBack
			p.cut(t, row.at, 18) // its channel goes on until it exits
			_, _ = p.taker.CommitOpenPacks(t.Context())
			if _, err := p.running.CommitOpenPacks(t.Context()); err != nil {
				t.Fatalf("the running node's commit: %v", err)
			}
			p.running.Settle()

			positions, err := p.running.CommittedPositions(newsTrack)
			if err != nil {
				t.Fatal(err)
			}
			if want := []int64{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17}; !slices.Equal(positions,
				want) {
				t.Errorf("the volume holds %v, want %v", positions, want)
			}
			for _, seg := range positions {
				if got, err := p.running.Get(newsTrack, seg); err != nil || !slices.Equal(got, runningCut(seg)) {
					t.Errorf("the volume holds %x at %d (%v), want the running node's cut %x", got, seg, err,
						runningCut(seg))
				}
			}
			if got, want := p.resident.held(), onVolume(t, p.segdir); got != want {
				t.Errorf("the running node counts %d bytes against its quota, the volume holds %d", got, want)
			}
			rows, n := concealed(t, p.segdir)
			for seg := int64(8); seg < 18; seg++ {
				if rows[seg] != runningShortfall {
					t.Errorf("the log's row for %d is %v, want the running node's", seg, rows[seg])
				}
			}
			if n != 10 {
				t.Errorf("the log holds %d concealment rows, want the running node's 10 alone: %v", n, rows)
			}
			if strings.Contains(p.logs.String(), "withdrew the segment.concealed") {
				t.Errorf("the late taker logged a withdrawn line:\n%s", p.logs)
			}
		})
	}
}

// TestATakerWritesNothingUntilTheRunningNodesEnd is #2505's property under
// D-2516-1: the taker's rows, its withdrawn ones gone, and its packs are written
// only after the running node's 'E', and all of them before takeOverWrites
// returns, so before delivery starts (serve.go). The running node here holds
// its 'E' after the answer.
func TestATakerWritesNothingUntilTheRunningNodesEnd(t *testing.T) {
	answered, end := make(chan struct{}), make(chan struct{})
	p := press(t, 18, func(p *pressed, h *handoff.Handoff) {
		<-h.Answered()
		p.running.Drop()
		p.runningDB.Drop()
		close(answered)
		<-end
		_ = h.End(nil)
	})
	sealed := onVolume(t, p.segdir)
	wrote := make(chan error, 1)
	go func() { wrote <- p.run(p.taker) }()

	<-answered
	if _, err := p.taker.CommitOpenPacks(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.taker.Settle()
	if got := onVolume(t, p.segdir); got != sealed {
		t.Errorf("before the running node's 'E' the volume holds %d bytes, want the %d it held at the seal", got, sealed)
	}
	if _, n := concealed(t, p.segdir); n != 0 {
		t.Errorf("before the running node's 'E' the log holds %d concealment rows, want none", n)
	}
	if strings.Contains(p.logs.String(), "withdrew the segment.concealed") {
		t.Errorf("the taker logged its withdrawn line before the running node's 'E':\n%s", p.logs)
	}
	close(end)
	if err := <-wrote; err != nil {
		t.Fatalf("takeOverWrites: %v", err)
	}
	if _, err := p.taker.CommitOpenPacks(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.taker.Settle()

	const withdrew = `level=INFO msg="withdrew the segment.concealed and segments.missing events for positions this ` +
		`node serves as the running node cut them" withdrawn=[news/1/v720/7]`
	logs := p.logs.String()
	if strings.Count(logs, withdrew) != 1 || strings.Index(logs, withdrew) > strings.Index(logs, "it writes from here on") {
		t.Errorf("want the one withdrawn line before the taker says it writes, %s:\n%s", withdrew, logs)
	}
	rows, n := concealed(t, p.segdir)
	for seg := int64(8); seg < 18; seg++ {
		if rows[seg] != takerShortfall {
			t.Errorf("the log's row for %d is %v, want the taker's", seg, rows[seg])
		}
	}
	if n != 10 {
		t.Errorf("the log holds %d concealment rows, want the taker's 10 past the seal: %v", n, rows)
	}
	for seg := int64(8); seg < 18; seg++ {
		if got, err := p.taker.Get(newsTrack, seg); err != nil || !slices.Equal(got, takerCut(seg)) {
			t.Errorf("the volume holds %x at %d (%v), want the taker's cut", got, seg, err)
		}
	}
}

// The taker's lines for a running node that read its answer and has not ended
// (D-2516-3, D-2516-6, D-2516-7).
const (
	unconfirmed = "the running node has not confirmed the takeover within the drain timeout of this node's answer"
	stoppedLine = `level=ERROR msg="serve --takeover was stopped, and the running node did not confirm the ` +
		`takeover within the drain timeout of the stop; this node exits having written nothing, so if the ` +
		`running node read its answer, every channel's media since the seal is on no volume and nothing serves ` +
		`until a node is started" signal=terminated`
	undrained = "the running node stopped reading, but had not been caught up with and exited within the drain " +
		"timeout after that; serving on"
)

// noticing closes seen at the first record written to it that holds want, and,
// when held is set, holds every such record until held is closed.
type noticing struct {
	want string
	seen chan struct{}
	once sync.Once
	held chan struct{}
}

func notice(want string) *noticing { return &noticing{want: want, seen: make(chan struct{})} }

func (n *noticing) Write(b []byte) (int, error) {
	if strings.Contains(string(b), n.want) {
		n.once.Do(func() { close(n.seen) })
		if n.held != nil {
			<-n.held
		}
	}
	return len(b), nil
}

// await is c closed, or the case failed naming what, at the run's cap.
func await(t *testing.T, c <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatalf("never: %s", what)
	}
}

// awaitInHand is await for hand, which runs off the test's goroutine.
func awaitInHand(t *testing.T, c <-chan struct{}, what string) {
	select {
	case <-c:
	case <-time.After(testsupport.WaitCap(t)):
		t.Errorf("never: %s", what)
	}
}

// begin is the taker's takeOverWrites run in the background.
func (p *pressed) begin(t *testing.T) func() error {
	wrote := make(chan error, 1)
	go func() { wrote <- p.run(p.taker) }()
	return func() error {
		t.Helper()
		select {
		case err := <-wrote:
			return err
		case <-time.After(testsupport.WaitCap(t)):
			t.Fatal("takeOverWrites never returned")
			return nil
		}
	}
}

// handedOver is the taker's cut and rows on 8..17, and its line that it writes.
func (p *pressed) handedOver(t *testing.T) {
	t.Helper()
	if _, err := p.taker.CommitOpenPacks(t.Context()); err != nil {
		t.Fatal(err)
	}
	p.taker.Settle()
	for seg := int64(8); seg < 18; seg++ {
		if got, err := p.taker.Get(newsTrack, seg); err != nil || !slices.Equal(got, takerCut(seg)) {
			t.Errorf("the volume holds %x at %d (%v), want the taker's cut", got, seg, err)
		}
	}
	if rows, n := concealed(t, p.segdir); n != 10 || rows[8] != takerShortfall {
		t.Errorf("the log holds %d concealment rows, want the taker's 10 past the seal: %v", n, rows)
	}
	if logs := p.logs.String(); !strings.Contains(logs, "it writes from here on") ||
		strings.Contains(logs, "serve --takeover was stopped") {
		t.Errorf("want the taker's hand-over and no stop line:\n%s", logs)
	}
}

// TestAStopWhileTheTakerWaitsForTheEndIsHonouredWithinTheDrainTimeout is
// D-2516-7 at the node: the running node read the taker's answer and then
// neither ended nor closed (frozen). The taker says once that the wait has
// passed the drain timeout, waits out a SIGTERM after it for the drain timeout,
// and exits having written nothing: no pack past the seal, no row, no withdrawn
// line, and it never says it writes; its ERROR says what that costs.
func TestAStopWhileTheTakerWaitsForTheEndIsHonouredWithinTheDrainTimeout(t *testing.T) {
	const drain = 50 * time.Millisecond
	frozen := make(chan struct{})
	p := press(t, 18, func(_ *pressed, h *handoff.Handoff) {
		<-h.Answered()
		<-frozen
	})
	defer close(frozen)
	p.cfg.Listeners.DrainTimeout = config.Duration(drain)
	line := notice(unconfirmed)
	p.tee = line
	sealed := onVolume(t, p.segdir)
	wrote := p.begin(t)

	await(t, line.seen, "the taker's line that the wait passed the drain timeout")
	signalled := time.Now()
	p.signals <- syscall.SIGTERM
	if err := wrote(); !errors.Is(err, errTakeoverInterrupted) {
		t.Errorf("takeOverWrites returned %v, want errTakeoverInterrupted", err)
	}
	if waited := time.Since(signalled); waited < drain {
		t.Errorf("the taker exited %v after the SIGTERM, want the drain timeout %v waited out", waited, drain)
	}
	_, _ = p.taker.CommitOpenPacks(t.Context())
	p.taker.Settle()
	if got := onVolume(t, p.segdir); got != sealed {
		t.Errorf("the stopped taker left %d bytes on the volume, want the %d it held at the seal", got, sealed)
	}
	if _, n := concealed(t, p.segdir); n != 0 {
		t.Errorf("the stopped taker left %d concealment rows in the log, want none", n)
	}
	logs := p.logs.String()
	for _, never := range []string{"withdrew the segment.concealed", "it writes from here on"} {
		if strings.Contains(logs, never) {
			t.Errorf("the stopped taker logged %q:\n%s", never, logs)
		}
	}
	if n := strings.Count(logs, unconfirmed); n != 1 {
		t.Errorf("the taker logged its unconfirmed line %d times, want once:\n%s", n, logs)
	}
	if !strings.Contains(logs, stoppedLine) {
		t.Errorf("want the taker's one ERROR line for the stop, %s:\n%s", stoppedLine, logs)
	}
}

// TestAnEndInsideTheDrainTimeoutOfAStopIsTheHandOver is D-2516-7's other side:
// a SIGTERM while the taker waits for the running node's 'E', and the 'E'
// arriving inside the drain timeout of it. The taker goes the as-built way:
// it writes what it held, says so, and returns to serve, whose loop then drains
// for the signal (supervision.loop, interrupted).
func TestAnEndInsideTheDrainTimeoutOfAStopIsTheHandOver(t *testing.T) {
	answered, end := make(chan struct{}), make(chan struct{})
	p := press(t, 18, func(p *pressed, h *handoff.Handoff) {
		<-h.Answered()
		p.running.Drop()
		p.runningDB.Drop()
		close(answered)
		<-end
		_ = h.End(nil)
	})
	wrote := p.begin(t)

	await(t, answered, "the taker's answer")
	p.signals <- syscall.SIGTERM // taken by the start watch before the send returns
	close(end)
	if err := wrote(); err != nil {
		t.Fatalf("takeOverWrites returned %v after an 'E' inside the drain timeout of the stop, want nil", err)
	}
	p.handedOver(t)
}

// TestTheUnconfirmedLineIsLoggedWithNoSignal is D-2516-3's line with no signal:
// a running node that holds its 'E' past the drain timeout of the answer has
// the taker say so, naming the way out, and the 'E' then goes the as-built way. That the line is
// said once is the stop case's count, over a further drain timeout.
func TestTheUnconfirmedLineIsLoggedWithNoSignal(t *testing.T) {
	line := notice(unconfirmed)
	p := press(t, 18, func(p *pressed, h *handoff.Handoff) {
		<-h.Answered()
		p.running.Drop()
		p.runningDB.Drop()
		awaitInHand(t, line.seen, "the taker's line that the wait passed the drain timeout")
		_ = h.End(nil)
	})
	p.cfg.Listeners.DrainTimeout = config.Duration(20 * time.Millisecond)
	p.tee = line
	if err := p.begin(t)(); err != nil {
		t.Fatalf("takeOverWrites: %v", err)
	}
	// The whole line: what the wait costs, and the way out it names (#2516-10).
	const warn = `level=WARN msg="` + unconfirmed + `; this node writes and serves nothing until it does. Ending ` +
		`the running node's process (SIGKILL if a SIGTERM does not end it) lets this node write what it holds and ` +
		`serve; stopping this node loses the channels' media since the seal" drain_timeout=20ms`
	if logs := p.logs.String(); !strings.Contains(logs, warn) {
		t.Errorf("want the WARN line, %s:\n%s", warn, logs)
	}
	p.handedOver(t)
}

// TestTheRunningNodesDrainIsCountedFromItsEnd is D-2516-6: an 'E' later than
// the drain timeout of the answer, from a running node that then never exits,
// is waited for a drain timeout counted from the end of the taker's Release,
// which comes after the 'E', before the taker serves on and says the running
// node did not exit.
func TestTheRunningNodesDrainIsCountedFromItsEnd(t *testing.T) {
	const drain = 100 * time.Millisecond
	line, ended, exits := notice(unconfirmed), make(chan time.Time, 1), make(chan struct{})
	p := press(t, 18, func(p *pressed, h *handoff.Handoff) {
		<-h.Answered()
		p.running.Drop()
		p.runningDB.Drop()
		awaitInHand(t, line.seen, "the taker's line that the wait passed the drain timeout")
		ended <- time.Now()
		_ = h.End(nil)
		<-exits
	})
	defer close(exits)
	p.cfg.Listeners.DrainTimeout = config.Duration(drain)
	p.tee = line
	if err := p.begin(t)(); err != nil {
		t.Fatalf("takeOverWrites: %v", err)
	}
	if waited := time.Since(<-ended); waited < drain {
		t.Errorf("the taker served on %v after the running node's 'E', want the drain timeout %v from it", waited,
			drain)
	}
	if logs := p.logs.String(); !strings.Contains(logs, `level=WARN msg="`+undrained) {
		t.Errorf("want the taker's line that the running node did not exit, %s:\n%s", undrained, logs)
	}
	p.handedOver(t)
}

// TestALateEndTheTakerHasNotCaughtUpWithIsWaitedOn is D-2516-6's other wait: a
// late 'E' naming a position the taker has not packaged, from a running node
// that exits right after it, is waited on to be caught up with for the drain
// timeout, counted from the end of the taker's Release, before the taker serves
// on and says so.
func TestALateEndTheTakerHasNotCaughtUpWithIsWaitedOn(t *testing.T) {
	const drain = 100 * time.Millisecond
	line, ended := notice(unconfirmed), make(chan time.Time, 1)
	p := press(t, 18, func(p *pressed, h *handoff.Handoff) {
		<-h.Answered()
		p.running.Drop()
		p.runningDB.Drop()
		awaitInHand(t, line.seen, "the taker's line that the wait passed the drain timeout")
		ended <- time.Now()
		_ = h.End([]handoff.Cut{{Track: newsTrack, Seg: 99}})
	}) // hand returns: the running node exits right after its 'E', so Gone closes
	p.cfg.Listeners.DrainTimeout = config.Duration(drain)
	p.tee = line
	if err := p.begin(t)(); err != nil {
		t.Fatalf("takeOverWrites: %v", err)
	}
	if waited := time.Since(<-ended); waited < drain {
		t.Errorf("served on %v after a late 'E' it had not caught up with, want the drain timeout %v", waited, drain)
	}
	if logs := p.logs.String(); !strings.Contains(logs, `level=WARN msg="`+undrained) {
		t.Errorf("want the taker's line that the running node was not caught up with, %s:\n%s", undrained, logs)
	}
	p.handedOver(t)
}

// TestStoppingTheRunningNodeLetsTheTakerWriteAndServe is the way out the
// unconfirmed line names (D-2516-7): the running node read the answer, dropped
// its writes and then closed its connection with no 'E' and no take-back, as a
// running node whose process ended then does. The taker finds every term its
// own, writes what it held and serves; the running node said nothing it had,
// so the taker waits for no catching up and logs no line after its own
// (D-2516-9). How soon it serves is the next case's.
func TestStoppingTheRunningNodeLetsTheTakerWriteAndServe(t *testing.T) {
	line := notice(unconfirmed)
	p := press(t, 18, func(p *pressed, h *handoff.Handoff) {
		<-h.Answered()
		p.running.Drop()
		p.runningDB.Drop()
		awaitInHand(t, line.seen, "the taker's line that the wait passed the drain timeout")
	}) // hand returns: the running node's connection closes
	p.cfg.Listeners.DrainTimeout = config.Duration(50 * time.Millisecond)
	p.tee = line
	if err := p.begin(t)(); err != nil {
		t.Fatalf("takeOverWrites returned %v after the running node closed with no 'E', want nil", err)
	}
	if logs := p.logs.String(); strings.Contains(logs, undrained) {
		t.Errorf("the taker logged that the running node was not caught up with, after a connection end with "+
			"no 'E':\n%s", logs)
	}
	p.handedOver(t)
}

// TestAConnectionEndedWithNoEndIsServedOnAtOnce is D-2516-9's bound: a running
// node whose connection ends after the answer with no 'E' (its process ended
// inside the drain timeout) never says what it had, and has gone, so the taker
// serves once it has written what it held, not a drain timeout after. The
// drain timeout is twice the run's cap, so a taker that waits it out is never
// seen to return, and one that returns is under half of it. With no cap
// (-timeout 0) it is the cap itself, which doubled would overflow.
func TestAConnectionEndedWithNoEndIsServedOnAtOnce(t *testing.T) {
	drain := testsupport.WaitCap(t)
	if drain < math.MaxInt64/2 {
		drain *= 2
	}
	closed := make(chan time.Time, 1)
	p := press(t, 18, func(p *pressed, h *handoff.Handoff) {
		<-h.Answered()
		p.running.Drop()
		p.runningDB.Drop()
		closed <- time.Now()
	}) // hand returns: the running node's connection closes
	p.cfg.Listeners.DrainTimeout = config.Duration(drain)
	if err := p.begin(t)(); err != nil {
		t.Fatalf("takeOverWrites returned %v after the running node closed with no 'E', want nil", err)
	}
	if waited := time.Since(<-closed); waited >= drain/2 {
		t.Errorf("the taker served %v after the running node's connection closed, want well under the drain "+
			"timeout %v", waited, drain)
	}
	if logs := p.logs.String(); strings.Contains(logs, undrained) || strings.Contains(logs, unconfirmed) {
		t.Errorf("the taker logged a line for a running node that has gone:\n%s", logs)
	}
	p.handedOver(t)
}

// TestAnEndThatArrivedWhenTheStopsDrainTimeoutFiresIsTheHandOver is the stop's
// edge (D-2516-7, row (b)): the 'E' has arrived by the time the wait sees the
// drain timeout of the stop, both ready at once. It is the hand-over, whichever
// the wait reads first. The taker's line holds it while the SIGTERM and the 'E'
// arrive, so both, and the stop's timer of 1 ns, are ready when it goes on.
func TestAnEndThatArrivedWhenTheStopsDrainTimeoutFiresIsTheHandOver(t *testing.T) {
	for i := range 24 { // a select reads ready cases at random: a quarter of them go the stop's way
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			line, signalled := notice(unconfirmed), make(chan struct{})
			line.held = make(chan struct{})
			p := press(t, 18, func(p *pressed, h *handoff.Handoff) {
				<-h.Answered()
				p.running.Drop()
				p.runningDB.Drop()
				awaitInHand(t, signalled, "the SIGTERM")
				_ = h.End(nil)
			})
			p.cfg.Listeners.DrainTimeout = config.Duration(time.Nanosecond)
			p.tee = line
			wrote := p.begin(t)
			await(t, line.seen, "the taker's line that the wait passed the drain timeout")
			p.signals <- syscall.SIGTERM
			close(signalled)
			await(t, p.taking.Ended(), "the running node's 'E'")
			close(line.held)
			if err := wrote(); err != nil {
				t.Fatalf("takeOverWrites returned %v with the 'E' in at the stop's drain timeout, want nil", err)
			}
			p.handedOver(t)
		})
	}
}

// failingRelease is the taker's tier whose pack writes fail once the running
// node's 'E' is in: it writes what it can and names the positions that did not
// go (#2523).
type failingRelease struct{ *store.Spill }

func (f failingRelease) Release() ([]store.Unwritten, error) {
	unwritten, err := f.Spill.Release()
	return append(unwritten, store.Unwritten{Track: newsTrack, From: 18, To: 20}), err
}

// failingRecord is the taker's tier whose record write fails once the running
// node's 'E' is in: every position went, so its line names none.
type failingRecord struct{ *store.Spill }

func (f failingRecord) Release() ([]store.Unwritten, error) {
	unwritten, err := f.Spill.Release()
	return unwritten, errors.Join(err, errors.New("the volume refused a record"))
}

// failingRead is the taker's tier whose read of the volume's committed
// positions fails once the running node's 'E' is in: it wrote what it held, so
// its line names neither a position nor a record.
type failingRead struct{ *store.Spill }

func (f failingRead) Release() ([]store.Unwritten, error) {
	unwritten, err := f.Spill.Release()
	return unwritten, errors.Join(err, fmt.Errorf("%w: news/1/v720: a read failed", store.ErrUnreadVolume))
}

// refuseEventRows has every later insert into the log's file fail, as a
// volume that stops taking writes does, through a trigger a third connection
// adds: the taker's own connection is untouched.
func refuseEventRows(t *testing.T, segdir string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+store.TimelineDatabase(segdir)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON timeline_event ` +
		`BEGIN SELECT RAISE(ABORT, 'the volume refused a row'); END`); err != nil {
		t.Fatal(err)
	}
}

// TestATakerWhoseReleaseFailsSaysSoAndServesOn is #2516-8 and #2516-8b: the
// running node's 'E' is in, so the takeover is the taker's, and what it held
// since the seal does not all reach the volume, its packs' or its events'. It
// logs the one ERROR each failure has, naming what that costs, and serves on:
// takeOverWrites returns nil, having said it writes from here on.
func TestATakerWhoseReleaseFailsSaysSoAndServesOn(t *testing.T) {
	const (
		packs = `level=ERROR msg="this node could not write every position it held since the seal; it serves on, ` +
			`and each is marked missing once memory lets it go" unwritten=[news/1/v720/18-20]`
		records = `level=ERROR msg="this node could not write every record it held since the seal; it serves on" ` +
			`error="the volume refused a record"`
		reads = `level=ERROR msg="this node could not read which positions the volume holds for a track it ` +
			`held since the seal, so it wrote each one it held for it; it serves on" error="store: the volume's ` +
			`committed positions did not read: news/1/v720: a read failed"`
		events = `level=ERROR msg="this node could not write the events it held since the seal; it serves on" ` +
			`error=`
	)
	for _, row := range []struct {
		name string
		tier func(p *pressed) takeoverTier
		want string
	}{
		{"its packs", func(p *pressed) takeoverTier { return failingRelease{p.taker} }, packs},
		{"its records", func(p *pressed) takeoverTier { return failingRecord{p.taker} }, records},
		{"its read of the volume", func(p *pressed) takeoverTier { return failingRead{p.taker} }, reads},
		{"its events", func(p *pressed) takeoverTier { refuseEventRows(t, p.segdir); return p.taker }, events},
	} {
		t.Run(row.name, func(t *testing.T) {
			p := press(t, 18, func(p *pressed, h *handoff.Handoff) {
				<-h.Answered()
				p.running.Drop()
				p.runningDB.Drop()
				_ = h.End(nil)
			})
			if err := p.run(row.tier(p)); err != nil {
				t.Fatalf("takeOverWrites returned %v after a Release that failed, want nil: it serves on", err)
			}
			logs := p.logs.String()
			if strings.Count(logs, row.want) != 1 || strings.Count(logs, "level=ERROR") != 1 {
				t.Errorf("want the one ERROR %s:\n%s", row.want, logs)
			}
			if !strings.Contains(logs, "it writes from here on") {
				t.Errorf("the taker did not say it writes from here on:\n%s", logs)
			}
		})
	}
}

// TestAVolumeThatDoesNotReadAtYieldRefusesThePress is #2489-8 at the node: a
// read of the volume that fails other than as a miss, as the running node's
// committed packs this process may not open, ends the takeover at Yield, before
// the answer, with the existing ERROR. The taker never answers, so the running node
// is told only that it went, and runs on; nothing past the seal is written.
func TestAVolumeThatDoesNotReadAtYieldRefusesThePress(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root opens a file whatever its mode")
	}
	answered := make(chan error, 1)
	p := press(t, 18, func(p *pressed, h *handoff.Handoff) {
		<-h.Answered()
		answered <- h.Err()
		if h.Err() == nil { // the taker answered: let it go on, so the case fails rather than hangs
			p.running.Drop()
			p.runningDB.Drop()
			_ = h.End(nil)
		}
	})
	packs, err := filepath.Glob(filepath.Join(p.segdir, string(newsTrack.Channel), "*", string(newsTrack.Track),
		"*.pack"))
	if err != nil || len(packs) == 0 {
		t.Fatalf("the running node committed no pack to make unreadable (%v)", err)
	}
	sealed := onVolume(t, p.segdir)
	for _, pack := range packs {
		if err := os.Chmod(pack, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(pack, 0o600) })
	}
	if err := p.begin(t)(); !errors.Is(err, errTakeoverEnded) {
		t.Errorf("takeOverWrites returned %v over a volume that does not read, want errTakeoverEnded", err)
	}
	const refused = `level=ERROR msg="the takeover ended before this node answered; it exits, and the running node ` +
		`runs on" error=`
	if logs := p.logs.String(); !strings.Contains(logs, refused) || strings.Contains(logs, "it writes from here on") {
		t.Errorf("want the ERROR %s and no hand-over:\n%s", refused, logs)
	}
	p.taking.Close() // the taker exits
	select {
	case err := <-answered:
		if err == nil {
			t.Error("the taker answered the running node over a volume that does not read")
		}
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the running node was never told the taker went")
	}
	_, _ = p.taker.CommitOpenPacks(t.Context())
	p.taker.Settle()
	if got := onVolume(t, p.segdir); got != sealed {
		t.Errorf("the refused taker left %d bytes on the volume, want the %d it held at the seal", got, sealed)
	}
}
