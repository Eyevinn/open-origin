package main

// Concern file: the running node's lines and doors at the end of a takeover,
// and where a taker's reclaim lines print (#2668, the machines audit at milestone
// #7's close: SM3.T3, SM4.W13, SM17.F9; #2697's review).

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/ingest"
	"github.com/Eyevinn/open-origin/internal/ingest/handoff"
	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/output"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// runningOption changes what runningOver binds, or gives its node an SRT door.
type runningOption func(bind *output.BindOptions, srt **ingest.SRTDoor)

// runningOver is runningNodeWith over any takeover tier and log, with doors
// bound beside the pair and its channels started on stages (nil starts none).
func runningOver(t *testing.T, cfg *config.Config, tier takeoverTier, events *timeline.InProcess,
	stages hub.Stages, doors []output.IngestDoor, logger *slog.Logger, with ...runningOption) (*output.Listeners, <-chan error) {
	t.Helper()
	bind := output.BindOptions{Listeners: cfg.Listeners, Control: http.NewServeMux(),
		Public: answering("running"), Ingest: doors}
	var srt *ingest.SRTDoor
	for _, option := range with {
		option(&bind, &srt)
	}
	listeners, err := output.Bind(bind)
	if err != nil {
		t.Fatalf("Bind: %v", err)
	}
	served := make(chan error, 1)
	go func() { served <- listeners.Serve() }()
	answers := make(chan answeredTakeover)
	built := stages
	if built == nil {
		built = noStages
	}
	channels := hub.New(hub.Options{Config: cfg, Clock: timing.SystemClock{}, Logger: logger, Stages: built})
	var runs func() []hub.State
	if stages != nil {
		channels.Start(t.Context())
		runs = channels.Snapshot
	}
	t.Cleanup(serveHandoff(cfg, logger, listeners, events, config.NewStore(cfg), timing.SystemClock{},
		nil, runs, tier, answers, nil))
	node := supervision{
		logger: logger, clock: timing.SystemClock{}, configs: config.NewStore(cfg),
		readiness: &monitor.Readiness{}, listeners: listeners, served: served, answers: answers,
		channels: channels, srt: srt,
	}
	signals := make(chan os.Signal, 1)
	done, returned := make(chan error, 1), make(chan struct{})
	go func() { done <- node.loop(signals); close(returned) }()
	t.Cleanup(func() {
		select {
		case <-returned:
		default:
			signals <- syscall.SIGTERM
			<-returned
		}
	})
	return listeners, done
}

// answered is a taker that answers the running node once it has sealed, on its
// own log: takeOverWrites's return arrives on the channel returned.
func answered(t *testing.T, cfg *config.Config, taking *handoff.Taking) <-chan error {
	t.Helper()
	events := timeline.New()
	events.Hold()
	start := watchStart(make(chan os.Signal), &monitor.Readiness{})
	t.Cleanup(func() { start.end() })
	wrote := make(chan error, 1)
	go func() {
		wrote <- takeOverWrites(start, taking, cfg, slog.New(slog.DiscardHandler), newHeldTier(), ringless(), events,
			&atomic.Bool{}, nil)
	}()
	return wrote
}

// awaitLogged waits for want in logs.
func awaitLogged(t *testing.T, logs *lockedLog, want string) {
	t.Helper()
	for deadline := time.Now().Add(testsupport.WaitCap(t)); !strings.Contains(logs.String(), want); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the running node never logged %q:\n%s", want, logs)
		}
	}
}

// TestATakenOverNodeClosesItsDoorsBeforeItsChannelsStop is SM3.T3: at the
// taker's answer the contribution doors close at once, before the channels stop,
// so a sender's session ends there and reconnects to the taker. Left to Serve's
// way out they would close only after delivery and control had drained.
//
// The observable is a keep-alive connection to the door, asked again at the
// moment the channel's stage has ended, inside the channels' stop.
func TestATakenOverNodeClosesItsDoorsBeforeItsChannelsStop(t *testing.T) {
	cfg := handoffConfig(t, "news")
	cfg.Node.Role, cfg.Node.MaxChannels, cfg.Node.MaxUnits = "all-in-one", 1, 1000
	tier := newHeldTier()
	door := config.ListenerConfig{Host: "127.0.0.1"}
	var idle atomic.Value // func() error: the door asked again on the kept connection
	running, stopped := make(chan struct{}), make(chan error, 1)
	begun := sync.OnceFunc(func() { close(running) })
	var once sync.Once
	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		source, sink := idleStages(o)
		return source, func(ctx context.Context, media <-chan api.MediaUnit, events <-chan api.SourceEvent) error {
			begun()
			err := sink(ctx, media, events)
			if ask, ok := idle.Load().(func() error); ok {
				once.Do(func() { stopped <- ask() })
			}
			return err
		}
	}
	listeners, done := runningOver(t, cfg, tier, timeline.New(), stages,
		[]output.IngestDoor{{Name: "cmafIngest", Listener: door, Handler: answering("door")}},
		slog.New(slog.DiscardHandler))
	t.Cleanup(func() {
		if file := handoff.TakeInherited(output.SocketKey("cmafIngest", door.Address())); file != nil {
			_ = file.Close()
		}
	})
	select {
	case <-running:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("channel news never started")
	}

	conn, err := net.Dial("tcp", listeners.IngestAddrs()[0].Addr)
	if err != nil {
		t.Fatalf("dialling the door: %v", err)
	}
	defer func() { _ = conn.Close() }()
	reader := bufio.NewReader(conn)
	ask := func() error {
		if _, err := fmt.Fprint(conn, "GET / HTTP/1.1\r\nHost: door\r\n\r\n"); err != nil {
			return err
		}
		response, err := http.ReadResponse(reader, nil)
		if err != nil {
			return err
		}
		_, _ = io.Copy(io.Discard, response.Body)
		return response.Body.Close()
	}
	if err := ask(); err != nil {
		t.Fatalf("the door before the takeover: %v", err)
	}
	idle.Store(ask)

	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	takerSockets()
	wrote := answered(t, cfg, taking)
	cutAlike(t, tier, taking, "pack", "pack")
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	if err := loopResult(t, done); err != nil {
		t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
	}
	<-wrote
	select {
	case err := <-stopped:
		if err == nil {
			t.Errorf("the contribution door still answered a sender's kept connection when channel news " +
				"stopped: the doors close at the taker's answer, before the channels stop (SM3.T3)")
		}
	default:
		t.Fatal("channel news never stopped, so this run proved nothing about the doors")
	}
}

// unreleasable is a heldTier whose release fails, as a volume that refuses
// the writes it held does.
type unreleasable struct{ *heldTier }

func (f unreleasable) Release() ([]store.Unwritten, error) {
	f.ask("release")
	return nil, errors.New("the volume refused the held writes")
}

// TestATakeBackThatCannotReleaseSaysSoAndRunsOn is SM17.F9: a taker that went
// away after the seal is taken back, and a take-back whose release fails has an
// ERROR of its own, so it never reads as the one that succeeded; the node runs
// on whether or not it holds its writer terms.
func TestATakeBackThatCannotReleaseSaysSoAndRunsOn(t *testing.T) {
	cfg := handoffConfig(t, "news")
	tier := newHeldTier()
	logs := &lockedLog{}
	_, done := runningOver(t, cfg, unreleasable{tier}, timeline.New(), nil, nil,
		slog.New(slog.NewTextHandler(logs, nil)))
	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	takerSockets()
	cutAlike(t, tier, taking, "pack", "pack")
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	taking.Close() // gone without answering

	// Either take-back line ends "runs on"; waited for, it must be the failure's.
	awaitLogged(t, logs, `runs on"`)
	if logged := logs.String(); !strings.Contains(logged, `level=ERROR msg="the process taking this node over `+
		`went away or did not answer, and this node could not take its writer terms back; it runs on"`) ||
		strings.Contains(logged, "takes its writer terms back and runs on") {
		t.Errorf("a take-back whose release failed did not log its own ERROR alone:\n%s", logged)
	}
	stillRuns(t, done)
}

// TestATakerThatStalledBeforeTheSealIsTakenBack is SM17.F6: a taker that
// stopped reading what the running node forwards before it was told the seal
// is taken back, with a WARN when what the node held is written and an ERROR of
// its own when it cannot be; either way the node runs on. The stall is made
// while the node seals, after the gate agreed (handoff.StallForwarding).
func TestATakerThatStalledBeforeTheSealIsTakenBack(t *testing.T) {
	const stalled = "the process taking this node over stopped reading what this node forwards before it was told the seal"
	for _, c := range []struct {
		name string
		tier func(*heldTier) takeoverTier
		line string
	}{
		{"what it held is written", func(h *heldTier) takeoverTier { return h },
			`level=WARN msg="` + stalled + `; this node takes the takeover back, writes what it held and runs on"`},
		{"what it held cannot be written", func(h *heldTier) takeoverTier { return unreleasable{h} },
			`level=ERROR msg="` + stalled + `, and this node could not write what it held; it runs on"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			tier := newHeldTier()
			var stalledAtSeal atomic.Bool
			tier.sealing = func() { stalledAtSeal.Store(handoff.StallForwarding()) }
			logs := &lockedLog{}
			_, done := runningOver(t, cfg, c.tier(tier), timeline.New(), nil, nil,
				slog.New(slog.NewTextHandler(logs, nil)))
			taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("takeOver: %v", err)
			}
			defer taking.Close()
			takerSockets()
			cutAlike(t, tier, taking, "pack", "pack")

			awaitLogged(t, logs, `runs on"`)
			if !stalledAtSeal.Load() {
				t.Fatal("the running node had no unsealed hand-off to stall while it sealed")
			}
			if logged := logs.String(); !strings.Contains(logged, c.line) {
				t.Errorf("a take-back after a stall at the seal did not log %s:\n%s", c.line, logged)
			}
			stillRuns(t, done)
		})
	}
}

// TestTheLastCommitAtATakeoverSaysWhenItsMarksDoNotReachTheLog is SM4.W13 at a
// takeover: once the taker answered, the running node marks what its tier holds
// unwritten (markUnwritten) and writes the held marks through (WriteUnkept); a
// failure of either is the WARN unmarkedSpans, and the takeover goes on.
func TestTheLastCommitAtATakeoverSaysWhenItsMarksDoNotReachTheLog(t *testing.T) {
	for _, c := range []struct {
		name   string
		events func(t *testing.T, cfg *config.Config) (*timeline.InProcess, func())
	}{
		{"the mark is refused", func(t *testing.T, _ *config.Config) (*timeline.InProcess, func()) {
			return fencedLog(t), func() {}
		}},
		{"the held marks cannot be written", func(t *testing.T, cfg *config.Config) (*timeline.InProcess, func()) {
			path := filepath.Join(cfg.Node.SegDir, "timeline.db")
			events, err := timeline.Open(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = events.Close() })
			// Its file loses the table the held rows are read back from, after
			// the seal and before the answer.
			return events, func() {
				db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = db.Close() }()
				if _, err := db.Exec(`DROP TABLE timeline_event`); err != nil {
					t.Fatal(err)
				}
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			events, broken := c.events(t, cfg)
			tier := newHeldTier()
			tier.unwritten = []store.Unwritten{{Track: newsTrack, From: 4, To: 6}}
			logs := &lockedLog{}
			_, done := runningOver(t, cfg, tier, events, nil, nil, slog.New(slog.NewTextHandler(logs, nil)))
			taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("takeOver: %v", err)
			}
			defer taking.Close()
			takerSockets()
			cutAlike(t, tier, taking, "pack", "pack")
			if err := sealOutcome(t, taking); err != nil {
				t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
			}
			broken()
			wrote := answered(t, cfg, taking)
			if err := loopResult(t, done); err != nil {
				t.Fatalf("the running node's loop returned %v after the taker answered, want nil", err)
			}
			<-wrote
			if got := strings.Count(logs.String(), `level=WARN msg="`+unmarkedSpans+`"`); got != 1 {
				t.Errorf("the running node logged unmarkedSpans %d times, want once:\n%s", got, logs)
			}
		})
	}
}

// fencedLog is a log whose news channel is fenced at term 1, so an append
// session opened with no term, as output.MarkUnwritten opens one, is refused.
func fencedLog(t *testing.T) *timeline.InProcess {
	t.Helper()
	events := timeline.New()
	session, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: newsTrack.Channel,
		ConfigID: newsTrack.ConfigID, Term: 1})
	if err != nil {
		t.Fatal(err)
	}
	_ = session.Close()
	return events
}

// recovering is a spill Reporter that counts
// open_origin_spill_segments_recovered_total, read across goroutines.
type recovering struct {
	spillResident
	recovered atomic.Int64
}

func (r *recovering) SpillSegmentsRecovered(segments int) { r.recovered.Add(int64(segments)) }

// The lines a taker's segdir sweep prints for what it removes and recovers.
const (
	reclaimedLine = "reclaimed a previous run's unusable packs from the spill directory"
	recoveredLine = "a previous run left spill packs with no commit footer"
)

// TestATakersReclaimLinesPrintAtItsReleaseAndNotAfterATakeBack is #2697's
// review on #2683 (D-2, "book only until release"): a taker's sweep runs held,
// after the seal and before its answer, and books what it removes and
// recovers. Its reclaim lines and open_origin_spill_segments_recovered_total come
// at its release, when the removals happen, not at its sweep, and not at all
// after a take-back, which never releases.
func TestATakersReclaimLinesPrintAtItsReleaseAndNotAfterATakeBack(t *testing.T) {
	for _, takenBack := range []bool{false, true} {
		t.Run(fmt.Sprintf("taken back %t", takenBack), func(t *testing.T) {
			cfg := handoffConfig(t, "news")
			segdir := cfg.Node.SegDir
			retention := func(api.ChannelID) store.Retention {
				return store.Retention{Window: 40 * time.Second, SegmentDuration: 2 * time.Second}
			}
			running, err := store.NewSpill(store.SpillOptions{Dir: segdir, Retention: retention})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := running.ReclaimPreviousRuns(cfg.ChannelIDs()); err != nil { // marks the segdir
				t.Fatal(err)
			}
			// A footerless pack of news's to recover, and a removed channel's to
			// unlink, as a previous run killed mid-partition leaves them.
			gone := api.TrackRef{Channel: "gone", ConfigID: 1, Track: "v"}
			leftOpen(t, segdir, retention, newsTrack, 3)
			leftOpen(t, segdir, retention, gone, 1)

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
			runningDB, takerDB := open(), open()
			running.FenceWith(runningDB)
			if err := running.TakeTerm(newsTrack.Channel); err != nil {
				t.Fatal(err)
			}
			sealed, _ := runningDB.WriterTerm(newsTrack.Channel)

			counter := &recovering{}
			logs := &lockedLog{}
			atAnswer := make(chan string, 1)
			listener, err := handoff.Listen(store.HandoffSocket(segdir))
			if err != nil {
				t.Fatal(err)
			}
			served := make(chan error, 1)
			go func() {
				served <- handoff.Serve(listener, func() handoff.Offer { return handoff.Offer{} },
					func(h *handoff.Handoff) {
						if err := h.Seal(map[api.ChannelID]api.Term{newsTrack.Channel: sealed}); err != nil {
							t.Error(err)
							return
						}
						<-h.Answered()
						// The taker swept before it answered.
						atAnswer <- fmt.Sprintf("%s recovered=%d", logs, counter.recovered.Load())
						if takenBack {
							h.Refuse(errTakerUnanswered)
							if err := running.TakeTerm(newsTrack.Channel); err != nil {
								t.Errorf("the running node's take-back: %v", err)
							}
							return
						}
						_ = h.End(nil)
					})
			}()
			t.Cleanup(func() { _ = listener.Close(); <-served })

			taker, err := store.NewSpill(store.SpillOptions{Dir: segdir, Retention: retention, Reporter: counter})
			if err != nil {
				t.Fatal(err)
			}
			taker.FenceWith(takerDB)
			taker.Hold()
			takerDB.Hold()
			taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
			if err != nil {
				t.Fatalf("takeOver: %v", err)
			}
			t.Cleanup(taking.Close)
			start := watchStart(make(chan os.Signal), &monitor.Readiness{})
			defer start.end()
			wrote := takeOverWrites(start, taking, cfg, slog.New(slog.NewTextHandler(logs, nil)), taker, ringless(),
				takerDB, &atomic.Bool{}, nil)

			swept := <-atAnswer
			if strings.Contains(swept, reclaimedLine) || strings.Contains(swept, recoveredLine) ||
				!strings.HasSuffix(swept, "recovered=0") {
				t.Errorf("at its answer, after its sweep and before its release, the taker had logged or "+
					"counted what it reclaims:\n%s", swept)
			}
			after := logs.String()
			if takenBack {
				if !errors.Is(wrote, errTakeoverEnded) {
					t.Fatalf("the taken-back taker's takeOverWrites returned %v, want errTakeoverEnded", wrote)
				}
				if strings.Contains(after, reclaimedLine) || strings.Contains(after, recoveredLine) ||
					counter.recovered.Load() != 0 {
					t.Errorf("a taker taken back, which never releases, logged or counted what it reclaims "+
						"(recovered=%d):\n%s", counter.recovered.Load(), after)
				}
				return
			}
			if wrote != nil {
				t.Fatalf("takeOverWrites: %v", wrote)
			}
			if !strings.Contains(after, reclaimedLine+`" segdir=`+segdir+" packs=1") ||
				!strings.Contains(after, "segments_recovered=3") {
				t.Errorf("at its release the taker did not log the pack it unlinked and the pack it "+
					"recovered:\n%s", after)
			}
			if got := counter.recovered.Load(); got != 3 {
				t.Errorf("at its release open_origin_spill_segments_recovered_total counted %d, want 3", got)
			}
		})
	}
}

// leftOpen leaves on segdir the footerless pack a run killed mid-partition
// leaves for track: segments 0 up to n, written by a spill of its own and
// copied before any commit.
func leftOpen(t *testing.T, segdir string, retention func(api.ChannelID) store.Retention, track api.TrackRef, n int64) {
	t.Helper()
	scratch := t.TempDir()
	spill, err := store.NewSpill(store.SpillOptions{Dir: scratch, Retention: retention})
	if err != nil {
		t.Fatal(err)
	}
	for seg := range n {
		if err := spill.Put(track, seg, []byte{byte(seg), 0xAA}); err != nil {
			t.Fatal(err)
		}
	}
	rel := filepath.Join(string(track.Channel), fmt.Sprint(track.ConfigID), string(track.Track), "0.pack")
	raw, err := os.ReadFile(filepath.Join(scratch, rel))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(filepath.Join(segdir, rel)), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(segdir, rel), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestAHandOverThatOverranItsDrainSaysSoAsTheDrainDoes is #2665 (1) (the user,
// 2026-12-10): a taken-over node whose channel does not stop within the drain
// timeout names the drain's error and its phase in its hand-over line, as drain's
// overrun line does, and exits as that overrun does, with no error.
func TestAHandOverThatOverranItsDrainSaysSoAsTheDrainDoes(t *testing.T) {
	cfg := handoffConfig(t, "news")
	cfg.Node.Role, cfg.Node.MaxChannels, cfg.Node.MaxUnits = "all-in-one", 1, 1000
	cfg.Listeners.DrainTimeout = config.Duration(200 * time.Millisecond)
	tier := newHeldTier()
	running, release := make(chan struct{}), make(chan struct{})
	begun := sync.OnceFunc(func() { close(running) })
	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		source, _ := idleStages(o)
		return source, func(context.Context, <-chan api.MediaUnit, <-chan api.SourceEvent) error {
			begun()
			<-release // deaf to the stop, so the channel phase spends the drain timeout
			return nil
		}
	}
	logs := &lockedLog{}
	_, done := runningOver(t, cfg, tier, timeline.New(), stages, nil, slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { close(release) })
	select {
	case <-running:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("channel news never started")
	}

	taking, err := takeOver(t.Context(), cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("takeOver: %v", err)
	}
	defer taking.Close()
	takerSockets()
	wrote := answered(t, cfg, taking)
	cutAlike(t, tier, taking, "pack", "pack")
	if err := sealOutcome(t, taking); err != nil {
		t.Fatalf("the running node ended the takeover rather than sealing: %v", err)
	}
	if err := loopResult(t, done); err != nil {
		t.Errorf("the running node's loop returned %v after an overrun hand-over, want nil as drain's", err)
	}
	<-wrote
	line := regexp.MustCompile(`(?m)level=INFO msg="handed over to the process taking this node over; exiting" ` +
		`elapsed=\S+ phase=channels error="hub: channel news did not finish draining: context deadline exceeded"$`)
	logged := logs.String()
	if !line.MatchString(logged) {
		t.Errorf("the hand-over line did not name the drain's phase and error, %s:\n%s", line, logged)
	}
	// Its taker read all along, so no stall after the seal paused the reads (#2665 (2)).
	if strings.Contains(logged, "a stall after the seal") {
		t.Errorf("a takeover whose taker read all along logged a pause of the reads:\n%s", logged)
	}
}
