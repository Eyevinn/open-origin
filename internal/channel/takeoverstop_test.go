package channel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The three stops a node's hub makes, read by a reader parked on the position
// the channel is writing (dev-2770). Each runs the ladder's real sink under a real
// hub, so the stop is the hub's own and not a cancel the test picked: a
// takeover's Hub.StopAtOnce, a reapply's Channel.StopAtOnce (through a reconcile
// that removes the channel), and a drain's Hub.Stop.

// TestATakenOverNodesStopAbandonsThePositionItWasWriting is dev-2770. A takeover
// stops the running node at once: from the answer on the taker writes, so no
// position is finished for anyone (Hub.StopAtOnce). The position the channel was
// writing is abandoned as a drain the deadline cut abandons it (dev-2315, dev-2318): a
// reader of it gets an aborted read and retries against the taker, rather than a
// complete, cacheable copy concealed by this node that differs from the taker's.
// A reapply's stop at once and a drain's graceful stop are the other arms through
// the same observers: both still complete the position (Channel.StopAtOnce says
// why a reapply does), so their readers end cleanly.
func TestATakenOverNodesStopAbandonsThePositionItWasWriting(t *testing.T) {
	t.Parallel()
	const takeover, reapply, drain = "a takeover's stop at once", "a reapply's stop at once", "a drain's graceful stop"
	for _, arm := range []string{takeover, reapply, drain} {
		t.Run(arm, func(t *testing.T) {
			t.Parallel()
			units := ladderFixture(readFixture(t))
			run, channels, graceful := startLadderOnHub(t)

			// 400 ms past midPosition, so every track holds a position open with
			// chunks already in it: a reader of it has bytes before it waits.
			before, _ := splitAtArrival(units, midPosition+400*time.Millisecond)
			run.feed(before)
			run.starve(pollStep)

			written := run.written()
			open := map[api.TrackID]int64{}
			for _, track := range ladderTracks() {
				positions := storedPositions(written, track.id)
				open[track.id] = positions[len(positions)-1]
			}
			// readToEnd reads a track's open position to its end, from a reader
			// opened now, and is what a client's GET of it does.
			readToEnd := func(track api.TrackID) <-chan error {
				ref := api.TrackRef{Channel: "ch-a", ConfigID: written.sink.ConfigID(), Track: track}
				reader, _, err := written.segments.Read(ref, open[track])
				if err != nil {
					t.Fatalf("reading %s's open position %d: %v", track, open[track], err)
				}
				done := make(chan error, 1)
				go func() {
					_, err := io.ReadAll(io.NewSectionReader(reader, 0, math.MaxInt64))
					done <- err
				}()
				return done
			}
			parked := map[api.TrackID]<-chan error{}
			for track := range open {
				parked[track] = readToEnd(track)
			}

			stop, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
			defer release()
			abandons := arm == takeover
			switch arm {
			case takeover:
				if err := channels.StopAtOnce(stop); err != nil {
					t.Fatalf("StopAtOnce: %v", err)
				}
			case reapply:
				removed, err := config.Load(config.FromBytes("config.cue", []byte("channels: {}\n")))
				if err != nil {
					t.Fatalf("loading a document with no channels: %v", err)
				}
				plan := channels.Reconcile(stop, removed)
				if len(plan) != 1 || plan[0].Action != hub.ReconcileStop || plan[0].Unfinished {
					t.Fatalf("the reapply's plan is %v, want ch-a stopped and finished", plan)
				}
			case drain:
				stopped := make(chan error, 1)
				go func() { stopped <- channels.Stop(stop) }()
				// Nothing more arrives, so the fill takes the position to its
				// boundary once the request is in.
				select {
				case <-graceful:
				case <-stop.Done():
					t.Fatal("Stop did not ask the channel to stop at its boundary before the test's deadline")
				}
				run.starve(10 * sinkSegment)
				if err := <-stopped; err != nil {
					t.Fatalf("Stop: %v", err)
				}
			}

			for track := range open {
				for _, reader := range []struct {
					who  string
					done <-chan error
				}{{"parked on", parked[track]}, {"arriving after the stop at", readToEnd(track)}} {
					var err error
					select {
					case err = <-reader.done:
					case <-stop.Done():
						t.Fatalf("a reader %s %s's open position was never released", reader.who, track)
					}
					switch {
					case abandons && !errors.Is(err, store.ErrAbandoned):
						t.Errorf("a reader %s %s's open position %d ended with %v, want %v: a taken-over "+
							"node's stop finishes no position, so its reader retries against the taker (dev-2770)",
							reader.who, track, open[track], err, store.ErrAbandoned)
					case !abandons && err != nil:
						t.Errorf("a reader %s %s's open position %d ended with %v; %s completes the "+
							"position it was writing (NFR-13, Channel.StopAtOnce)", reader.who, track, open[track], err, arm)
					}
				}
			}
			if rows := concealedPositions(t, run); abandons != (len(rows) == 0) {
				t.Errorf("the stop concealed %d positions (%v); a takeover's conceals none, it abandons the "+
					"position (dev-2315, dev-2318), and a reapply's or a drain's, whose input died, conceals what "+
					"it completes", len(rows), rows)
			}
			for _, event := range channelEvents(t, run.events) {
				if row, closed := event.(api.IntervalClosed); closed && abandons {
					t.Errorf("a takeover's stop closed Interval %d (%s); it stays open, as a drain the "+
						"deadline cut leaves it (dev-2318)", row.IntervalID, row.Reason)
				}
			}
		})
	}
}

// startLadderOnHub is startLadderWith with the sink run by a hub rather than by
// the test: the hub's stop is what ends it. The source hands the hub what the
// test feeds and closes when the hub cancels it, as a source does. The returned
// channel is the graceful request the hub raised, once it has started the sink.
func startLadderOnHub(t *testing.T) (*starvedRun, *hub.Hub, <-chan struct{}) {
	t.Helper()

	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	clock := timing.NewScriptedClock(sinkEpoch)
	states := &recordingStates{clk: clock}
	segments := store.NewMemory(store.Options{})
	run := &starvedRun{
		states:   states,
		events:   events,
		segments: segments,
		clock:    clock,
		in:       make(chan api.MediaUnit),
		said:     make(chan api.SourceEvent),
		drained:  make(chan error, 1),
		t:        t,
	}

	cfg, err := config.Load(config.FromBytes("config.cue", fmt.Appendf(nil, declaredDocument, 5000, captureVideoPID)))
	if err != nil {
		t.Fatalf("loading the document: %v", err)
	}
	graceful := make(chan (<-chan struct{}), 1)
	stages := func(o hub.StageOptions) (hub.Source, hub.Sink) {
		options := sinkOptions(segments, events, sinkEpoch)
		options.Tracks = ladderTracks()
		options.Clock = clock
		options.Report = states
		options.Graceful = o.Graceful
		run.sink = NewSink(options)
		graceful <- o.Graceful

		source := func(ctx context.Context) (<-chan api.MediaUnit, <-chan api.SourceEvent, error) {
			media := make(chan api.MediaUnit)
			said := make(chan api.SourceEvent)
			go func() {
				defer close(said)
				defer close(media)
				for {
					select {
					case unit := <-run.in:
						select {
						case media <- unit:
						case <-ctx.Done():
							return
						}
					case <-ctx.Done():
						return
					}
				}
			}()
			return media, said, nil
		}
		sink := func(ctx context.Context, in <-chan api.MediaUnit, said <-chan api.SourceEvent) error {
			err := run.sink.Drain(ctx, in, said)
			run.drained <- err
			return err
		}
		return source, sink
	}

	channels := hub.New(hub.Options{
		Config: cfg,
		Clock:  timing.NewScriptedClock(sinkEpoch),
		Logger: slog.New(slog.DiscardHandler),
		Stages: stages,
	})
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	channels.Start(ctx)

	var asked <-chan struct{}
	select {
	case asked = <-graceful:
	case <-time.After(testsupport.WaitCap(t)):
		t.Fatal("the hub did not build the channel's stages before the test's deadline")
	}
	return run, channels, asked
}
