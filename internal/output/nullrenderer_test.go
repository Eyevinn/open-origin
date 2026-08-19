package output

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// rendererEpoch is the fixture's instant, offset from the writer tests' epoch so
// a golden written against one cannot silently pass against the other.
var rendererEpoch = time.Date(2026, time.August, 14, 16, 30, 15, 250000000, time.UTC)

// populatedInput is a ManifestInput with every field set. M0's own writer
// produces a nearly empty one, so a fixture built only from a running channel
// would leave the grid, track and window rendering untested until M1.
func populatedInput() api.ManifestInput {
	return api.ManifestInput{
		Grid: api.GridConfig{
			SegmentDuration:   480000,
			Timescale:         240000,
			FrameRate:         api.Rational{Num: 30000, Den: 1001},
			AvailabilityStart: rendererEpoch.Add(-24 * time.Hour),
		},
		Inits: map[api.TrackID]api.InitRef{
			"v0": {Track: "v0", Version: 1, ParamSets: api.ParamSets{Codec: api.CodecAVC}},
			"a0": {Track: "a0", Version: 2, ParamSets: api.ParamSets{Codec: api.CodecAAC}},
		},
		Events: []api.TimelineEvent{
			api.ConfigurationOpened{ConfigID: 3, Opened: rendererEpoch},
			api.IntervalOpened{ConfigID: 3, IntervalID: 1, Opened: rendererEpoch.Add(time.Second)},
			api.IntervalClosed{ConfigID: 3, IntervalID: 1, Reason: api.IntervalAnchorBroken,
				Closed: rendererEpoch.Add(11 * time.Second)},
		},
		Window:   api.Window{From: rendererEpoch, To: rendererEpoch.Add(30 * time.Second)},
		Protocol: ProtocolNull,
		NowMS:    rendererEpoch.Add(20 * time.Second).UnixMilli(),
	}
}

// TestTheNullRendererIsReachedThroughTheRegistry: the registration in init is
// the whole point of the file, and a golden over the dispatched output is what
// proves the path from api.RenderManifest to a renderer in another package.
func TestTheNullRendererIsReachedThroughTheRegistry(t *testing.T) {
	body, contentType, err := api.RenderManifest(populatedInput())
	if err != nil {
		t.Fatalf("RenderManifest: %v", err)
	}
	if contentType != nullContentType {
		t.Errorf("contentType = %q, want %q", contentType, nullContentType)
	}
	testgolden.Assert(t, "populated", body)
}

// TestRenderingIsAPureFunctionOfTheInput is ARC-3's regenerability invariant at
// the smallest scale it can be tested: two calls with one value, and a value
// whose track map is iterated in whatever order the runtime chooses. Bytes that
// differed here would mean two nodes rendering one Configuration differently
// (HA-4).
func TestRenderingIsAPureFunctionOfTheInput(t *testing.T) {
	first, _, err := api.RenderManifest(populatedInput())
	if err != nil {
		t.Fatalf("RenderManifest: %v", err)
	}

	for range 32 {
		again, _, renderErr := api.RenderManifest(populatedInput())
		if renderErr != nil {
			t.Fatalf("RenderManifest: %v", renderErr)
		}
		if string(again) != string(first) {
			t.Fatalf("the same input rendered differently:\n%s\n%s", first, again)
		}
	}
}

// TestAnEmptyInputRendersAsEmptyRatherThanAsZeros: M0's writer has no grid and
// no tracks, and a rendering of zeros would read as a grid of zero-length
// segments rather than as a channel with no media yet.
func TestAnEmptyInputRendersAsEmptyRatherThanAsZeros(t *testing.T) {
	body, _, err := api.RenderManifest(api.ManifestInput{Protocol: ProtocolNull})
	if err != nil {
		t.Fatalf("RenderManifest: %v", err)
	}

	rendered := string(body)
	for _, want := range []string{"grid: unset\n", "tracks: none\n", "events: none\n", "live edge"} {
		if !strings.Contains(rendered, want) {
			t.Errorf("the empty rendering does not contain %q:\n%s", want, rendered)
		}
	}
}

// TestAChannelRendersItsOwnTimeline: the live half of ARC-3. The writer
// assembles from the events it produced and dispatches through the same function
// a view service will call over the same events read back from storage.
func TestAChannelRendersItsOwnTimeline(t *testing.T) {
	fixture := newWriter(t, 0)

	body, contentType, err := fixture.writer.Manifest(ProtocolNull, writerEpoch.UnixMilli())
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	if contentType != nullContentType {
		t.Errorf("contentType = %q, want %q", contentType, nullContentType)
	}
	testgolden.Assert(t, "channel", body)
}

// TestAManifestErrorNamesTheChannel: a rendering failure reaches an operator
// through a log line, where "no renderer for dash" without a channel name is a
// line nobody can act on.
func TestAManifestErrorNamesTheChannel(t *testing.T) {
	fixture := newWriter(t, 0)

	_, _, err := fixture.writer.Manifest(api.ProtocolHLS, 0)
	if !errors.Is(err, api.ErrNoRenderer) {
		t.Fatalf("Manifest = %v, want %v", err, api.ErrNoRenderer)
	}
	if !strings.Contains(err.Error(), string(writerChannel)) {
		t.Errorf("error %q does not name the channel it failed for", err)
	}
}
