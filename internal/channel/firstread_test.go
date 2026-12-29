package channel

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/Eyevinn/open-origin/internal/store"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// A concern file: FR2 of docs/contracts/assumptions.md (dev-1710), the half the
// store cannot hold. The store accepts a write before a record, so the order
// that makes a d of 0 safe lives here: internal/store's firstread_test.go holds
// what a namespace with no recorded grid would cost.

// TestAConfigurationsGridIsRecordedBeforeItsFirstSegmentIsWritten: the inits
// may be stored before the record (generation.go says why: neither resolves a d
// nor sweeps), and every segment of a Configuration is written after its grid
// is recorded.
func TestAConfigurationsGridIsRecordedBeforeItsFirstSegmentIsWritten(t *testing.T) {
	t.Parallel()
	calls := &callOrder{}
	segments := &orderedStore{Memory: store.NewMemory(store.Options{}), calls: calls}
	events := timeline.New()
	t.Cleanup(func() { _ = events.Close() })

	options := sinkOptions(segments.Memory, events, sinkEpoch)
	options.Store = segments
	sink := NewSink(options)
	media, sourceEvents, err := syntheticSource(readFixture(t), sinkEpoch)(t.Context())
	if err != nil {
		t.Fatalf("starting the synthetic source: %v", err)
	}
	go func() {
		for range sourceEvents {
		}
	}()
	if err := sink.Drain(t.Context(), media, nil); err != nil {
		t.Fatalf("Drain: %v", err)
	}

	recorded := map[api.ConfigID]bool{}
	segmentsSeen := 0
	order := calls.list()
	for i, call := range order {
		switch call.verb {
		case "record":
			recorded[call.configID] = true
		case "segment":
			segmentsSeen++
			if !recorded[call.configID] {
				t.Fatalf("Configuration %d wrote %s before its grid was recorded; the order was %v",
					call.configID, call.what, order[:i+1])
			}
		}
	}
	if segmentsSeen == 0 || len(recorded) == 0 {
		t.Fatalf("the run recorded %d Configurations and wrote %d segment chunks; the fixture proves nothing",
			len(recorded), segmentsSeen)
	}
}

// call is one store call the sink made, in the order it made them.
type call struct {
	verb     string // "init", "record" or "segment"
	configID api.ConfigID
	what     string
}

func (c call) String() string { return fmt.Sprintf("%s(%d %s)", c.verb, c.configID, c.what) }

type callOrder struct {
	mu    sync.Mutex
	calls []call
}

func (o *callOrder) add(c call) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls = append(o.calls, c)
}

func (o *callOrder) list() []call {
	o.mu.Lock()
	defer o.mu.Unlock()
	return append([]call(nil), o.calls...)
}

// orderedStore is a Memory that notes each record and each write session's
// first-hand calls. The embedded Memory keeps the resumption methods, so the
// sink records through it as it does in production.
type orderedStore struct {
	*store.Memory
	calls *callOrder
}

func (s *orderedStore) RecordConfiguration(channel api.ChannelID, opened api.ConfigurationOpened) error {
	s.calls.add(call{verb: "record", configID: opened.ConfigID})
	return s.Memory.RecordConfiguration(channel, opened)
}

func (s *orderedStore) OpenWrite(ctx context.Context, scope api.WriteScope) (api.SegmentWriteSession, error) {
	session, err := s.Memory.OpenWrite(ctx, scope)
	if err != nil {
		return nil, err
	}
	return orderedSession{SegmentWriteSession: session, configID: scope.ConfigID, calls: s.calls}, nil
}

type orderedSession struct {
	api.SegmentWriteSession
	configID api.ConfigID
	calls    *callOrder
}

func (s orderedSession) PutInit(track api.TrackID, version int, data []byte) error {
	s.calls.add(call{verb: "init", configID: s.configID, what: string(track)})
	return s.SegmentWriteSession.PutInit(track, version, data)
}

func (s orderedSession) AppendChunk(track api.TrackID, seg int64, chunk []byte) error {
	s.calls.add(call{verb: "segment", configID: s.configID, what: fmt.Sprintf("%s/%d", track, seg)})
	return s.SegmentWriteSession.AppendChunk(track, seg, chunk)
}
