package ingest

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// transportPDTTeller is a transport registered for one test only: a source
// that holds the PDT facts its branch was built with, so the test can tell one
// the way an hls-pull session tells a step.
const transportPDTTeller = "test-pdt-teller"

var (
	tellersMu sync.Mutex
	tellers   = map[string]*PDTFacts{}
)

// registerPDTTeller puts the transport in the registry for the test's length.
// The test is not parallel, so no parallel test reads the registry meanwhile.
func registerPDTTeller(t *testing.T) {
	register(transportPDTTeller, func(o CompositeOptions, input InputSpec, _ *slog.Logger) api.IngestSource {
		tellersMu.Lock()
		defer tellersMu.Unlock()
		tellers[input.Name] = o.Pull.PDT
		return &pdtTeller{units: make(chan api.MediaUnit), events: make(chan api.SourceEvent)}
	})
	t.Cleanup(func() { delete(transports, transportPDTTeller) })
}

type pdtTeller struct {
	units  chan api.MediaUnit
	events chan api.SourceEvent
}

func (p *pdtTeller) Start(ctx context.Context) (<-chan api.MediaUnit, error) {
	go func() {
		<-ctx.Done()
		close(p.units)
		close(p.events)
	}()
	return p.units, nil
}

func (p *pdtTeller) Events() <-chan api.SourceEvent { return p.events }
func (p *pdtTeller) Describe() api.SourceInfo       { return api.SourceInfo{} }
func (p *pdtTeller) Close() error                   { return nil }

// TestAHotStandbysPDTFactsNeverReachTheChannel is N3 of #1307's review: every
// branch of a channel was built with the channel's one PDTFacts, so a hot
// standby's session, which runs and tells, put a PDT step or a missing PDT on
// the channel's timeline for media the channel never carried. An input's facts
// now pass only while the arbiter forwards its units, as its units do: the
// active's reach the channel and the standby's are discarded.
func TestAHotStandbysPDTFactsNeverReachTheChannel(t *testing.T) {
	registerPDTTeller(t)
	channel := &PDTFacts{}
	tracks := []demux.TrackBinding{{ID: "v", Kind: demux.KindVideo}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, _, err := Composite(CompositeOptions{
		Channel: "ch", Clock: timing.SystemClock{}, Heartbeat: time.Second, Pull: PullOptions{PDT: channel},
		Inputs: []InputSpec{
			{Name: "main", Address: Address{Transport: transportPDTTeller}, Tracks: tracks},
			{Name: "backup", Address: Address{Transport: transportPDTTeller}, Tracks: tracks, Standby: true},
		},
	})(ctx)
	if err != nil {
		t.Fatal(err)
	}
	tellersMu.Lock()
	for _, name := range []string{"main", "backup"} {
		tellers[name].Add(PDTFact{Track: api.TrackID(name), Step: time.Second})
	}
	tellersMu.Unlock()
	if got := channel.Take(); len(got) != 1 || got[0].Track != "main" {
		t.Errorf("the channel was told %v, want the active input's one step and not the standby's", got)
	}
}
