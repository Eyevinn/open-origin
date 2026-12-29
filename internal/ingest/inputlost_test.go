package ingest

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestASourceLostNamesTheInputItCameFrom is dev-349's half in this package. The
// composite merges every branch's events onto one channel, so a channel fed by
// several inputs read one input's closed socket as all of them: the audio input
// of a two-input channel went away and the video input's tracks were filled
// with slate while their video kept arriving. The SourceLost names its input in
// the event's Input field (dev-510), and its error keeps its own text and chain.
func TestASourceLostNamesTheInputItCameFrom(t *testing.T) {
	inputs := ladderTracks()[1:]
	inputs[0].Address = Address{Transport: TransportUDP, Host: "127.0.0.1", Port: freePort(t)}
	// A multicast group on an interface this host does not have: the bind fails
	// every time, which is a SourceLost from this input and no other.
	inputs[1].Address = Address{
		Transport: TransportUDP, Host: "239.0.0.7", Port: freePort(t), Interface: "nope0",
	}

	source := Composite(CompositeOptions{
		Channel:   "ladder",
		Clock:     timing.NewScriptedClock(epoch),
		Heartbeat: time.Hour,
		Inputs:    inputs,
	})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	units, events, err := source(ctx)
	if err != nil {
		t.Fatalf("starting the source: %v", err)
	}
	go func() {
		for range units {
		}
	}()

	deadline := time.After(testsupport.WaitCap(t))
	for {
		select {
		case <-deadline:
			t.Fatal("the input that cannot bind never reported SourceLost")
		case event := <-events:
			input, named := LostInput(event)
			if event.Kind != api.SourceLost {
				if named {
					t.Errorf("a %s event was read as a loss of input %q", event.Kind, input)
				}
				continue
			}
			if !named || input != "aud" {
				t.Fatalf("the SourceLost names input %q (named=%t), want %q", input, named, "aud")
			}
			if strings.HasPrefix(event.Err.Error(), "ingest: input ") || errors.Unwrap(event.Err) == nil {
				t.Errorf("the SourceLost's error lost the session's own failure: %v", event.Err)
			}
			return
		}
	}
}
