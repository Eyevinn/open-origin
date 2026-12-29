// The hls-pull session's pool size, read at the callers that pass it (dev-1812).

package ingest

import (
	"fmt"
	"log/slog"
	"net/http/httptest"
	"testing"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// pooledInput is pulledInput with n tracks: the pool is sized from their count.
// Its tracks bind no rendition, so every dial and read of it is refused after the
// pool is sized.
func pooledInput(server string, n int) InputSpec {
	input := pulledInput(server)
	input.Tracks = nil
	for i := range n {
		input.Tracks = append(input.Tracks, demux.TrackBinding{ID: api.TrackID(fmt.Sprintf("v%d", i)), Kind: demux.KindVideo})
	}
	return input
}

// madePools runs run and returns MaxIdleConnsPerHost of each puller it built.
func madePools(run func()) []int {
	var got []int
	pullerMade = func(p *puller) { got = append(got, p.transport.MaxIdleConnsPerHost) }
	defer func() { pullerMade = nil }()
	run()
	return got
}

// TestTheSessionsCallersSizeThePoolFromTheInputsTrackCount is dev-1616's decision
// held at its two callers (dev-1812): ReadFirst and dialHLSPull pass the input's
// track count, so one connection per track stays idle and none churns.
func TestTheSessionsCallersSizeThePoolFromTheInputsTrackCount(t *testing.T) {
	server := httptest.NewServer(newPullOrigin(t))
	defer server.Close()
	for _, n := range []int{1, 7} {
		input := pooledInput(server.URL, n)
		got := madePools(func() {
			// The master read refuses the unbound tracks: the pool is sized before it.
			_, _ = ReadFirst(t.Context(), []InputSpec{input}, 0, timing.SystemClock{})
		})
		if fmt.Sprint(got) != fmt.Sprint([]int{n}) {
			t.Errorf("ReadFirst with %d tracks sized the pool %v, want [%d]", n, got, n)
		}
		got = madePools(func() {
			b := &branch{input: input, log: slog.New(slog.DiscardHandler),
				options: CompositeOptions{Clock: timing.SystemClock{}}}
			_, _ = dialHLSPull(t.Context(), b) // refused likewise
		})
		if fmt.Sprint(got) != fmt.Sprint([]int{n}) {
			t.Errorf("dialHLSPull with %d tracks sized the pool %v, want [%d]", n, got, n)
		}
	}
}
