package api

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// manifestEpoch is the fixture's instant. As in the codec tests it is
// deliberately not a round number: a renderer that truncated or re-zoned a
// window bound would still pass against midnight UTC.
var manifestEpoch = time.Date(2026, time.August, 14, 11, 22, 33, 456789000, time.UTC)

// fixtureInput is the cheapest high-value test surface M0 has: a value in, bytes
// out, no clock, no goroutines, no HTTP. Every field is set, so a dispatcher
// that dropped one would be visible in the echo below.
func fixtureInput(protocol Protocol) ManifestInput {
	return ManifestInput{
		Grid: GridConfig{
			SegmentDuration:   480000,
			Timescale:         240000,
			FrameRate:         Rational{Num: 30000, Den: 1001},
			AvailabilityStart: manifestEpoch.Add(-72 * time.Hour),
		},
		Inits: map[TrackID]InitRef{
			"v0": {Track: "v0", Version: 1, ParamSets: ParamSets{Codec: CodecAVC, Records: [][]byte{{0x67}}}},
			"a0": {Track: "a0", Version: 1, ParamSets: ParamSets{Codec: CodecAAC, Records: [][]byte{{0x12}}}},
		},
		Events: []TimelineEvent{
			ConfigurationOpened{ConfigID: 7, Opened: manifestEpoch},
			IntervalOpened{ConfigID: 7, IntervalID: 1, Opened: manifestEpoch.Add(time.Second)},
		},
		Window:   Window{From: manifestEpoch, RebaseToZero: true},
		Protocol: protocol,
		NowMS:    manifestEpoch.Add(90 * time.Second).UnixMilli(),
	}
}

// echo renders an input's identity as text. It stands in for internal/dash: what
// is under test is that the registry hands a renderer the caller's input
// unaltered, not what a real manifest looks like.
func echo(in ManifestInput) ([]byte, string, error) {
	return fmt.Appendf(nil, "%s grid=%d/%d tracks=%d events=%d from=%s rebased=%t nowMS=%d",
			in.Protocol, in.Grid.SegmentDuration, in.Grid.Timescale, len(in.Inits), len(in.Events),
			in.Window.From.UTC().Format(time.RFC3339Nano), in.Window.RebaseToZero, in.NowMS),
		"text/plain; charset=utf-8", nil
}

func init() {
	RegisterRenderer("test-echo", echo)
	RegisterRenderer("test-failing", func(ManifestInput) ([]byte, string, error) {
		return nil, "", errors.New("this renderer always fails")
	})
}

// TestRenderManifestDispatchesToTheRegisteredRenderer is the M1 attachment point
// proved once: pkg/api cannot import internal/dash, so the only evidence that
// registration reaches RenderManifest is a registration made from outside it.
func TestRenderManifestDispatchesToTheRegisteredRenderer(t *testing.T) {
	body, contentType, err := RenderManifest(fixtureInput("test-echo"))
	if err != nil {
		t.Fatalf("RenderManifest: %v", err)
	}

	want := "test-echo grid=480000/240000 tracks=2 events=2 " +
		"from=2026-08-14T11:22:33.456789Z rebased=true nowMS=1786706643456"
	if string(body) != want {
		t.Errorf("body  = %q\nwant  = %q", body, want)
	}
	if contentType != "text/plain; charset=utf-8" {
		t.Errorf("contentType = %q", contentType)
	}
}

// TestAnUnregisteredProtocolIsATypedError: a build that did not link a renderer
// must say so as a sentinel a caller can match, not as an empty manifest — an
// empty body would look like a channel with nothing in it.
func TestAnUnregisteredProtocolIsATypedError(t *testing.T) {
	body, contentType, err := RenderManifest(fixtureInput(ProtocolHLS))

	if !errors.Is(err, ErrNoRenderer) {
		t.Fatalf("RenderManifest = %v, want %v", err, ErrNoRenderer)
	}
	if !strings.Contains(err.Error(), string(ProtocolHLS)) {
		t.Errorf("error %q does not name the protocol it could not render", err)
	}
	if body != nil || contentType != "" {
		t.Errorf("RenderManifest returned %d bytes as %q alongside its error", len(body), contentType)
	}
}

// TestARendererErrorReachesTheCaller: the dispatcher adds nothing to a
// renderer's own failure, so a caller matching on a renderer's sentinel still
// can.
func TestARendererErrorReachesTheCaller(t *testing.T) {
	if _, _, err := RenderManifest(fixtureInput("test-failing")); err == nil {
		t.Fatal("a failing renderer reported success through RenderManifest")
	}
}

// TestRegisteringBadlyPanicsAtInit: all three of these are programming errors
// that happen at process start, and the alternative to a panic — last
// registration wins — means two renderers silently disagreeing about a channel's
// bytes, which HA-4 cannot tolerate and no log makes obvious.
func TestRegisteringBadlyPanicsAtInit(t *testing.T) {
	cases := []struct {
		name     string
		protocol Protocol
		render   RendererFunc
	}{
		{"a duplicate registration", "test-echo", echo},
		{"an unnamed protocol", "", echo},
		{"a nil renderer", "test-nil", nil},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			defer func() {
				if recovered := recover(); recovered == nil {
					t.Errorf("RegisterRenderer accepted %s", c.name)
				}
			}()
			RegisterRenderer(c.protocol, c.render)
		})
	}
}

// TestRegisteredProtocolsReportsWhatThisBuildAnswersFor: "which protocols does
// this binary render" is a question about the linked set, and reading the
// registry beats maintaining a second list that can disagree with it.
func TestRegisteredProtocolsReportsWhatThisBuildAnswersFor(t *testing.T) {
	protocols := RegisteredProtocols()

	if !slices.Contains(protocols, Protocol("test-echo")) {
		t.Errorf("RegisteredProtocols = %v, want it to contain the renderer registered in this package", protocols)
	}
	if slices.Contains(protocols, ProtocolDASH) {
		t.Errorf("RegisteredProtocols = %v, but no DASH renderer exists yet", protocols)
	}
}

// clocklike is anything that could answer "what time is it". The point of the
// test below is that no such thing can travel in a ManifestInput.
type clocklike interface{ Now() time.Time }

// TestAManifestInputCannotCarryAClock is NFR-5's separation as a structural
// fact. View time is an int64 parameter and production time is
// constructor-injected, so a request can say what a manifest should look like at
// an instant without being able to move the channel's grid. That property holds
// only while no field here can carry a clock — including an "any" field, which
// anything satisfies.
func TestAManifestInputCannotCarryAClock(t *testing.T) {
	clock := reflect.TypeOf((*clocklike)(nil)).Elem()
	empty := reflect.TypeOf((*any)(nil)).Elem()

	var walk func(path string, t reflect.Type)
	seen := map[reflect.Type]bool{}

	walk = func(path string, typ reflect.Type) {
		if seen[typ] {
			return
		}
		seen[typ] = true

		switch typ.Kind() {
		case reflect.Slice, reflect.Array, reflect.Pointer:
			walk(path+"[]", typ.Elem())
			return
		case reflect.Map:
			walk(path+"{}", typ.Elem())
			return
		case reflect.Interface:
			if typ == empty {
				t.Errorf("%s is an empty interface, so a clock could be carried in it", path)
			}
			if typ.Implements(clock) {
				t.Errorf("%s is an interface a clock satisfies", path)
			}
			return
		case reflect.Struct:
			for i := range typ.NumField() {
				field := typ.Field(i)
				walk(path+"."+field.Name, field.Type)
			}
			return
		default:
			if typ.Implements(clock) || reflect.PointerTo(typ).Implements(clock) {
				t.Errorf("%s can report the current time", path)
			}
		}
	}

	walk("ManifestInput", reflect.TypeOf(ManifestInput{}))
}
