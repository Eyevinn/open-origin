package output

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The null renderer is the M0 occupant of api.RenderManifest's registry: the
// attachment point internal/dash and internal/hls take over in M1, exercised
// once so the dispatch path is not first tried under feature pressure.
//
// It is deliberately not reachable from a route. Nothing on either listener
// serves a manifest at M0, and registering a renderer for "dash" that produced
// this text would be a claim about capability at a URL a player would actually
// request — the same lie a stub delivery route returning 503 would tell. So it
// answers for a protocol no client asks for, and the only callers are
// NullWriter.Manifest and the tests that prove dispatch reaches a renderer.
//
// What it renders is a plain-text restatement of its input, which makes it a
// useful thing to keep beyond M0: it is a pure function of api.ManifestInput and
// of nothing else, so a golden over its output is a direct test of the
// regenerability invariant (ARC-3) — if a renderer ever produced bytes that
// depended on a clock or on channel state, this is where it would show.

// ProtocolNull is the protocol the null renderer answers for. It is defined here
// rather than in pkg/api because it is a milestone artifact, not part of the
// frozen protocol set: a "null" constant beside dash, hls and moq-catalog would
// outlive the reason it exists.
const ProtocolNull api.Protocol = "null"

// nullContentType is what the null renderer produces. It is text because the
// output is for a human reading a golden diff, and it is not any real
// manifest's media type for the same reason the protocol is not a real one.
const nullContentType = "text/plain; charset=utf-8"

// Registration happens at init because that is how M1's renderers will do it:
// internal/dash and internal/hls cannot be imported by pkg/api, so they name it
// instead, and the registry is populated by the act of linking them in.
func init() {
	api.RegisterRenderer(ProtocolNull, renderNull)
}

// renderNull restates a ManifestInput as text, in a fixed field order and with
// every instant in UTC, so the same input renders the same bytes on any node
// (HA-4) and a golden diff reads as prose.
func renderNull(in api.ManifestInput) ([]byte, string, error) {
	var out strings.Builder

	out.WriteString("fluxpackr null manifest\n")
	fmt.Fprintf(&out, "protocol: %s\n", in.Protocol)
	fmt.Fprintf(&out, "nowMS: %d\n", in.NowMS)
	fmt.Fprintf(&out, "window: %s\n", describeWindow(in.Window))
	fmt.Fprintf(&out, "grid: %s\n", describeGrid(in.Grid))
	fmt.Fprintf(&out, "tracks: %s\n", describeTracks(in.Inits))

	if len(in.Events) == 0 {
		out.WriteString("events: none\n")
		return []byte(out.String()), nullContentType, nil
	}

	fmt.Fprintf(&out, "events: %d\n", len(in.Events))
	for _, event := range in.Events {
		fmt.Fprintf(&out, "  %s %s\n", event.Type(), instant(event.At()))
	}
	return []byte(out.String()), nullContentType, nil
}

// describeWindow renders the span. A zero upper bound is the live edge, which is
// a different statement from "up to the epoch" and has to read as one.
func describeWindow(w api.Window) string {
	upper := "live edge"
	if !w.To.IsZero() {
		upper = instant(w.To)
	}

	span := "[" + instant(w.From) + ", " + upper + ")"
	if w.RebaseToZero {
		span += " rebased to zero"
	}
	return span
}

// describeGrid renders the grid, or says it is unset. M0 has no stream to derive
// a grid from, and printing zeros would read like a grid of zero-length
// segments rather than like a channel with no media yet.
func describeGrid(g api.GridConfig) string {
	if g == (api.GridConfig{}) {
		return "unset"
	}
	return fmt.Sprintf("d=%d timescale=%d fps=%d/%d availabilityStart=%s",
		g.SegmentDuration, g.Timescale, g.FrameRate.Num, g.FrameRate.Den, instant(g.AvailabilityStart))
}

// describeTracks names the tracks in sorted order. The input holds them in a
// map, so a renderer that emitted them in range order would produce different
// bytes on different runs of the same input — the exact failure HA-4 forbids.
func describeTracks(inits map[api.TrackID]api.InitRef) string {
	if len(inits) == 0 {
		return "none"
	}

	names := make([]string, 0, len(inits))
	for track, init := range inits {
		names = append(names, fmt.Sprintf("%s@v%d", track, init.Version))
	}
	slices.Sort(names)
	return strings.Join(names, " ")
}

// instant renders a time the one way this file ever renders one.
func instant(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }
