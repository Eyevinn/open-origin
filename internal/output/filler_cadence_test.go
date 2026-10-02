package output

import (
	"bytes"
	"net/http"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/store"
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// changedChunk is the cadence an operator changes chunkDuration to in the test
// below. A chunk change is not a new Configuration — it resumes the same ConfigID
// — so both cadences end up with positions under one namespace (#499).
const changedChunk = time.Second

// TestAFillerPositionIsRegeneratedAtTheCadenceItWasServedAtAfterAChunkChange is
// #499's criterion. The live run fills [spanFrom, spanTo) at 500 ms chunks; the
// channel restarts with chunkDuration 1 s, resumes ConfigID 1 and fills a second
// span at the new cadence. The regenerating node's snapshot says 1 s, and it did
// not package either span: a view node, or this node after a process restart
// over the surviving log. Every position of both spans must come back
// byte-identical to what was served live.
func TestAFillerPositionIsRegeneratedAtTheCadenceItWasServedAtAfterAChunkChange(t *testing.T) {
	live := fillLive(t)

	resumed := originEpoch.Add(time.Minute)
	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:       "ch-a",
		ConfigID:      1,
		Store:         live.segments,
		Timeline:      live.events,
		Checkpoints:   live.events,
		Clock:         timing.NewScriptedClock(resumed),
		Grid:          live.grid,
		ChunkDuration: changedChunk,
		Tracks:        []api.TrackID{"v720"},
		Inits: []Init{
			{Ref: api.InitRef{Track: "v720", Version: 1, ParamSets: slateParamSets}, Data: []byte("video-init-bytes")},
			{Ref: api.InitRef{Track: iframeTrack, Version: 1, ParamSets: slateParamSets}, Data: []byte("iframe-init-bytes")},
		},
		Anchor: api.TimingAnchor{PTS: 0, At: resumed},
		Window: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewWriter (the resumed run): %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	laterFrom := timing.SegmentAt(live.grid, resumed)
	laterTo := laterFrom + 4
	fillSpan(t, writer, live.generator, live.grid, changedChunk, laterFrom, laterTo)

	origin, err := NewOrigin(OriginOptions{
		Store:    store.NewMemory(store.Options{}),
		Timeline: live.events,
		Clock:    timing.NewScriptedClock(originEpoch.Add(time.Hour)),
		Window:   func(api.ChannelID) time.Duration { return 60 * time.Second },
		Slate: func(api.ChannelID) SlateSource {
			return SlateSource{Generator: live.generator, Chunk: changedChunk}
		},
	})
	if err != nil {
		t.Fatalf("NewOrigin: %v", err)
	}

	for _, span := range []struct {
		name     string
		from, to int64
		chunks   int
	}{
		{"before the change, served at 500ms", spanFrom, spanTo, 5},
		{"after the change, served at 1s", laterFrom, laterTo, 2},
	} {
		for seg := span.from; seg < span.to; seg++ {
			want := live.captured(t, seg)
			if got := bytes.Count(want, []byte("moof")); got != span.chunks {
				t.Fatalf("%s: the live capture of %d holds %d fragments, want %d; the fixture is not the claim",
					span.name, seg, got, span.chunks)
			}
			body, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(seg)+".m4s")
			if response.Code != http.StatusOK {
				t.Fatalf("%s: GET filled position %d = %d: %s", span.name, seg, response.Code, body)
			}
			if !bytes.Equal(want, body) {
				t.Errorf("%s: position %d regenerated as %d bytes in %d fragments, served live as %d bytes in %d",
					span.name, seg, len(body), bytes.Count(body, []byte("moof")), len(want), span.chunks)
			}
		}
	}
}
