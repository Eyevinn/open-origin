package hub

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A channel awaiting its first playlist read, at admission (#1248).
// cmd/open-origin's firstread_test.go (same basename) proves how the node
// applies that read across loads.

// TestAChannelAwaitingItsFirstReadIsHeldOutAndNeverBuiltWithAZeroD is #1248's
// proof that no reader of d sees 0 at runtime (review-1274 Q1 items 1 and 4).
//
// An hls-program-date-time channel with no segmentDuration written has d = 0
// until its first playlist read, and ChannelConfig.Hash panics on it. Both
// admission paths hash or weigh every channel, so one such channel would panic
// the start and every reconcile for every channel. It is held out instead, as
// rejected with awaiting_first_read, before anything digests it: no stage is
// built for it, the channels beside it run, and once the read is applied the
// next reconcile starts it.
//
// ch-q is the same hold-out for a channel whose d is pinned (the lead's O2 on
// #1248): its first read decides which declared tracks are built, so it waits
// too, though its digest could be taken.
//
// The hold-out is every hls-pull channel's ordinary start, so it is logged at
// INFO, not WARN (the user's N7 on #1248).
func TestAChannelAwaitingItsFirstReadIsHeldOutAndNeverBuiltWithAZeroD(t *testing.T) {
	baseline := goroutineBaseline(t)

	var mu sync.Mutex
	built := map[api.ChannelID]time.Duration{}
	stages := func(o StageOptions) (Source, Sink) {
		mu.Lock()
		built[o.ID] = o.Config.SegmentDuration.Duration()
		mu.Unlock()
		return NullStages(o)
	}

	document := `
channels: {
	"ch-a": heartbeatInterval: "1h"
	"ch-p": heartbeatInterval: "1h"
	"ch-q": heartbeatInterval: "1h"
}
`
	// The hub reads only the decoded channel, so each pulled one is the decoded
	// channel with an hls-pull input, as Load leaves it (read false) or as the
	// composition root hands it on once the first read is applied (read true,
	// with d written where the document left it to the source).
	pulled := map[string]config.Input{"origin": {Address: config.Address{
		Transport: "hls-pull", URL: "https://origin.example/master.m3u8"}}}
	generation := func(read bool, d time.Duration) *config.Config {
		cfg := mustLoad(t, document)
		channel := cfg.Channels["ch-p"]
		channel.AnchorSource, channel.SegmentDuration = config.AnchorHLSProgramDateTime, config.Duration(d)
		channel.Inputs, channel.FirstRead = pulled, read
		cfg.Channels["ch-p"] = channel
		pinned := cfg.Channels["ch-q"]
		pinned.Inputs, pinned.FirstRead = pulled, read
		cfg.Channels["ch-q"] = pinned
		return cfg
	}
	unresolved := func(time.Duration) *config.Config { return generation(false, 0) }

	recorder := newTraceRecorder()
	var logged lockedLog
	channels := New(Options{
		Stages: stages,
		Config: unresolved(0),
		Clock:  scriptedClock(),
		Logger: slog.New(slog.NewTextHandler(&logged, nil)),
		Trace:  recorder.record,
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	channels.Start(ctx)
	recorder.await(t, 2) // ch-a admitted and running

	held := func(when string) {
		t.Helper()
		for _, state := range channels.Snapshot() {
			if state.ID == "ch-a" {
				continue
			}
			if state.Lifecycle != LifecycleRejected || state.Reason != ReasonAwaitingFirstRead {
				t.Errorf("%s: %s is %s (%s), want rejected as %s", when, state.ID, state.Lifecycle, state.Reason,
					ReasonAwaitingFirstRead)
			}
			if state.ConfigHash != "" || state.RestartHash != "" {
				t.Errorf("%s: %s reports the digest %q before its first read", when, state.ID, state.ConfigHash)
			}
		}
	}
	held("at start")
	if text := logged.String(); strings.Count(text, `level=INFO msg="channel not admitted"`) != 2 ||
		strings.Contains(text, `level=WARN msg="channel not admitted"`) {
		t.Errorf("the two hold-outs were not each logged once at INFO:\n%s", text)
	}

	reconcile, release := context.WithTimeout(t.Context(), testsupport.WaitCap(t))
	defer release()
	plan := channels.Reconcile(reconcile, unresolved(0))
	for _, step := range plan {
		if step.Channel != "ch-a" && (step.Action != ReconcileReject || step.Reason != ReasonAwaitingFirstRead) {
			t.Errorf("a reapply before the read: %s's step is %+v, want a reject as %s", step.Channel, step,
				ReasonAwaitingFirstRead)
		}
	}
	held("after a reapply")

	plan = channels.Reconcile(reconcile, generation(true, 3200*time.Millisecond))
	for _, step := range plan {
		if step.Channel != "ch-a" && step.Action != ReconcileStart {
			t.Errorf("the reapply after the read: %s's step is %+v, want a start", step.Channel, step)
		}
	}

	mu.Lock()
	for id, d := range built {
		if d <= 0 {
			t.Errorf("channel %s was built with d = %s", id, d)
		}
	}
	for _, id := range []api.ChannelID{"ch-p", "ch-q"} {
		if _, has := built[id]; !has {
			t.Errorf("%s was not built once its first read was applied", id)
		}
	}
	mu.Unlock()

	stopHub(t, channels)
	assertNoGoroutineGrowth(t, baseline)
}

// lockedLog is a log a hub's goroutines write beside the test's reads.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}
