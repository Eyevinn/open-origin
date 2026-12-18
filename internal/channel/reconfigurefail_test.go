package channel

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Eyevinn/open-origin/internal/monitor"
	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// errNamespaceRefused is the store's refusal of the new Configuration's write
// session, the failure the test below drives the reconfiguration's open into.
var errNamespaceRefused = errors.New("the store refuses this Configuration's namespace")

// namespaceRefusingStore is a segment store that refuses to open one
// Configuration's write session and serves every other one.
type namespaceRefusingStore struct {
	*store.Memory
	refuse api.ConfigID
}

func (s namespaceRefusingStore) OpenWrite(ctx context.Context, scope api.WriteScope) (api.SegmentWriteSession, error) {
	if scope.ConfigID == s.refuse {
		return nil, errNamespaceRefused
	}
	return s.Memory.OpenWrite(ctx, scope)
}

// TestAReconfigurationWhoseOpenFailsReportsTheChannelStopped is #1720: a
// reconfiguration closes the old Configuration and then fails to open the new
// one, so no Configuration is open and the channel's content is STOPPED (the
// user's decision of 2026-11-09). The gauge and the durable log both have to
// say so before the sink returns, or a view reading either sees a failed
// channel as LIVE for as long as it stays failed.
//
// The open fails on the store rather than on PKG-6: the anchoring stage refuses
// every grid checkTrackAlignment would (timing's regrid restates d at each
// declared track's timescale), so a reconfiguration through Drain never reaches
// that check with a track set it refuses. Every failure of Sink.open takes the
// same way out of commitReconfigure, which is the path under test.
//
// The old Configuration's Interval keeps the reason it closed with,
// reconfigured: the log is append-only, so the STOPPED row is added after it
// rather than written over it (the user's decision of 2026-11-12).
func TestAReconfigurationWhoseOpenFailsReportsTheChannelStopped(t *testing.T) {
	t.Parallel()
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	segments := namespaceRefusingStore{Memory: store.NewMemory(store.Options{}), refuse: 2}
	options := sinkOptions(segments.Memory, events, sinkEpoch)
	options.Store = segments
	states := &recordingStates{}
	options.Report = states
	sink := NewSink(options)

	units := reconfigureUnits(sinkEpoch)
	in := make(chan api.MediaUnit, len(units))
	for _, unit := range units {
		in <- unit
	}
	close(in)
	if err := sink.Drain(t.Context(), in, nil); !errors.Is(err, errNamespaceRefused) {
		t.Fatalf("Drain returned %v, want the refused open of Configuration 2", err)
	}

	if n := len(states.states); n == 0 || states.states[n-1] != monitor.ChannelStopped {
		t.Errorf("the channel reported %v and returned, want its last state %s: no Configuration is open",
			states.states, monitor.ChannelStopped)
	}

	var opened []api.ConfigID
	var reason api.IntervalReason
	var last api.ChannelState
	for _, event := range (trunkRun{events: events}).timelineEvents(t) {
		switch event := event.(type) {
		case api.ConfigurationOpened:
			opened = append(opened, event.ConfigID)
		case api.IntervalClosed:
			if event.ConfigID == 1 {
				reason = event.Reason
			}
		case api.StateChange:
			last = event.State
		}
	}
	if !slices.Equal(opened, []api.ConfigID{1}) {
		t.Fatalf("the log opened Configurations %v, want only 1: the refusal did not happen at the reconfiguration", opened)
	}
	if reason != api.IntervalReconfigured {
		t.Errorf("Configuration 1's Interval closed with reason %q, want %q", reason, api.IntervalReconfigured)
	}
	if last != monitor.ChannelStopped {
		t.Errorf("the log's last StateChange for the channel is %q, want %q: a view reading it sees the failed channel on air",
			last, monitor.ChannelStopped)
	}
}

// errCloseRefused is the store's refusal to close the old Configuration's write
// session, the failure the test below drives the reconfiguration's close into.
var errCloseRefused = errors.New("the store refuses to close this Configuration's session")

// closeRefusingStore is a segment store whose write session for one
// Configuration fails to close and serves every other one.
type closeRefusingStore struct {
	*store.Memory
	refuse api.ConfigID
}

func (s closeRefusingStore) OpenWrite(ctx context.Context, scope api.WriteScope) (api.SegmentWriteSession, error) {
	session, err := s.Memory.OpenWrite(ctx, scope)
	if err != nil || scope.ConfigID != s.refuse {
		return session, err
	}
	return closeRefusingSession{SegmentWriteSession: session}, nil
}

// closeRefusingSession closes its session and reports the close failed.
type closeRefusingSession struct{ api.SegmentWriteSession }

func (s closeRefusingSession) Close() error {
	return errors.Join(s.SegmentWriteSession.Close(), errCloseRefused)
}

// TestAReconfigurationWhoseCloseFailsReportsTheChannelStopped is #1978, the
// close-side twin of the test above: the old Configuration fails to close, so
// the sink returns before it opens the next one and no Configuration is open.
// The gauge and the durable log both have to say STOPPED (the user's decision
// of 2026-11-13), and the old Interval keeps its reason, reconfigured.
func TestAReconfigurationWhoseCloseFailsReportsTheChannelStopped(t *testing.T) {
	t.Parallel()
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })
	segments := closeRefusingStore{Memory: store.NewMemory(store.Options{}), refuse: 1}
	options := sinkOptions(segments.Memory, events, sinkEpoch)
	options.Store = segments
	states := &recordingStates{}
	options.Report = states
	sink := NewSink(options)

	units := reconfigureUnits(sinkEpoch)
	in := make(chan api.MediaUnit, len(units))
	for _, unit := range units {
		in <- unit
	}
	close(in)
	if err := sink.Drain(t.Context(), in, nil); !errors.Is(err, errCloseRefused) {
		t.Fatalf("Drain returned %v, want the refused close of Configuration 1", err)
	}

	if n := len(states.states); n == 0 || states.states[n-1] != monitor.ChannelStopped {
		t.Errorf("the channel reported %v and returned, want its last state %s: no Configuration is open",
			states.states, monitor.ChannelStopped)
	}

	var opened []api.ConfigID
	var reason api.IntervalReason
	var changes []api.ChannelState
	for _, event := range (trunkRun{events: events}).timelineEvents(t) {
		switch event := event.(type) {
		case api.ConfigurationOpened:
			opened = append(opened, event.ConfigID)
		case api.IntervalClosed:
			if event.ConfigID == 1 {
				reason = event.Reason
			}
		case api.StateChange:
			changes = append(changes, event.State)
		}
	}
	if !slices.Equal(opened, []api.ConfigID{1}) {
		t.Fatalf("the log opened Configurations %v, want only 1: the refusal did not happen at the reconfiguration", opened)
	}
	if reason != api.IntervalReconfigured {
		t.Errorf("Configuration 1's Interval closed with reason %q, want %q", reason, api.IntervalReconfigured)
	}
	if !slices.Equal(changes, []api.ChannelState{monitor.ChannelLive, monitor.ChannelStopped}) {
		t.Errorf("the log's StateChanges for the channel are %v, want [%s %s]: one STOPPED for the one stop",
			changes, monitor.ChannelLive, monitor.ChannelStopped)
	}
}
