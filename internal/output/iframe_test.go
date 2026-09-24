package output

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/fluxpackr/internal/timing"
)

// AD-3's payoff is measured here rather than argued: because the I-frame track is
// a track, its playlist, its init and its segments are served by the routes and
// handlers this origin already had, and a filled position of it regenerates on
// read the way its parent's does. Both are properties of the origin, and both are
// the reason no per-segment byte fact had to enter pkg/api.

// TestTheIFrameDocumentsNeedNoNewRouteOrHandler.
//
// renderMedia requires exactly one entry in Inits and Origin.manifestInput
// narrows the map by the {track} path parameter, so a track that is in Inits
// renders through the same handler as any rendition and one that is not is a 404
// rather than a 500. That is the whole of what makes a derived track free to
// serve, and it is the difference between this design and a byte-range one, which
// would have needed Range support the origin has nowhere in the tree.
func TestTheIFrameDocumentsNeedNoNewRouteOrHandler(t *testing.T) {
	live := fillLive(t)
	origin := live.viewNode(t)

	// At the span's end, where every position of it is listed.
	end := "?nowMS=" + millis(timing.InstantOfSegment(live.grid, spanTo))
	playlist, response := get(t, origin, "/channels/ch-a/hls/"+string(iframeTrack)+".m3u8"+end)
	if response.Code != http.StatusOK {
		t.Fatalf("GET the I-frame playlist = %d: %s", response.Code, playlist)
	}
	body := string(playlist)
	if !strings.Contains(body, "#EXT-X-I-FRAMES-ONLY") {
		t.Errorf("the I-frame playlist is served without saying it is one:\n%s", body)
	}
	if !strings.Contains(body, "../1/"+string(iframeTrack)+"/") {
		t.Errorf("the I-frame playlist points at no segment of its own:\n%s", body)
	}

	ladder, response := get(t, origin, "/channels/ch-a/hls/index.m3u8"+end)
	if response.Code != http.StatusOK {
		t.Fatalf("GET the multivariant playlist = %d: %s", response.Code, ladder)
	}
	if !strings.Contains(string(ladder), `URI="`+string(iframeTrack)+`.m3u8"`) {
		t.Errorf("the ladder does not name the I-frame playlist:\n%s", ladder)
	}

	// Over the node that actually holds the bytes, because an init is stored and
	// never regenerated: the claim here is about the route, not about the tier.
	initBody, response := get(t, live.originNode(t),
		"/channels/ch-a/1/"+string(iframeTrack)+"/init-1.mp4")
	if response.Code != http.StatusOK {
		t.Fatalf("GET the I-frame init = %d: %s", response.Code, initBody)
	}
	if !bytes.Equal(initBody, []byte("iframe-init-bytes")) {
		t.Errorf("the I-frame init served %q, want its own bytes", initBody)
	}

	// And a derived name this Configuration does not carry is the ordinary
	// answer for a track it does not carry, which is the second half of the
	// claim: the narrowing is what answers, not a special case for this suffix.
	missing, response := get(t, origin, "/channels/ch-a/hls/v1080-iframe.m3u8")
	if response.Code != http.StatusNotFound {
		t.Errorf("GET an undeclared I-frame playlist = %d (%s), want 404",
			response.Code, missing)
	}
}

// TestARegeneratedIFramePositionCarriesOneSample is the hardest trap in this
// change, and it fails silently without this test.
//
// Origin.regenerate resolves a filled position, asks the generator for it, and
// hands every returned unit to the packager. The generator generates for a track
// and knows nothing about this one being derived, so it answers with a whole
// position of slate — fifty frames — and the result would be a segment that is not
// I-frames-only, advertised in a playlist that says it is. It would not 404 and it
// would not fail a golden: the bytes parse, the numbering is right, and nothing
// else in the tree has an opinion about how many samples a segment holds.
//
// The duration is asserted beside the count for the same reason. A single
// generated unit measures no step, so a sample left to the ordinary fallback would
// be one tick long inside a position advertised as two seconds.
func TestARegeneratedIFramePositionCarriesOneSample(t *testing.T) {
	live := fillLive(t)
	origin := live.viewNode(t)

	for seg := spanFrom; seg < spanTo; seg++ {
		body, response := get(t, origin,
			"/channels/ch-a/1/"+string(iframeTrack)+"/"+decimal(seg)+".m4s")
		if response.Code != http.StatusOK {
			t.Fatalf("GET regenerated I-frame position %d = %d: %s", seg, response.Code, body)
		}

		samples := samplesIn(t, body)
		if len(samples) != 1 {
			t.Errorf("regenerated I-frame position %d holds %d samples, want the one IDR "+
				"an I-frames-only playlist promises", seg, len(samples))
			continue
		}
		if want := uint32(2 * timing.VideoTimescale); samples[0].Dur != want {
			t.Errorf("regenerated I-frame position %d lasts %d ticks, want the position's own %d",
				seg, samples[0].Dur, want)
		}

		// And the parent's own regeneration is untouched: this is one track's
		// rule, not a change to what a filled position is.
		parent, response := get(t, origin, "/channels/ch-a/1/v720/"+decimal(seg)+".m4s")
		if response.Code != http.StatusOK {
			t.Fatalf("GET regenerated position %d = %d: %s", seg, response.Code, parent)
		}
		if len(samplesIn(t, parent)) <= 1 {
			t.Errorf("the parent's regenerated position %d holds %d samples, so this test is "+
				"asserting nothing about the derived one", seg, len(samplesIn(t, parent)))
		}
	}
}

// TestARegeneratedIFramePositionIsByteIdenticalToWhatWasServedLive extends ARC-3's
// invariant to the derived track: a node holding none of these bytes produces
// exactly the ones the node that filled the span produced, so an I-frame playlist
// is regenerable from (Configuration, grid instant) like every other document, and
// a view-role node with no channels serves the same segment (HA-4).
func TestARegeneratedIFramePositionIsByteIdenticalToWhatWasServedLive(t *testing.T) {
	live := fillLive(t)
	origin := live.viewNode(t)

	for seg := spanFrom; seg < spanTo; seg++ {
		want := live.capturedOn(t, iframeTrack, seg)
		body, response := get(t, origin,
			"/channels/ch-a/1/"+string(iframeTrack)+"/"+decimal(seg)+".m4s")
		if response.Code != http.StatusOK {
			t.Fatalf("GET regenerated I-frame position %d = %d: %s", seg, response.Code, body)
		}
		assertEveryByteMatches(t, seg, want, body)
	}
}

// samplesIn is every sample of a segment, in decode order across its fragments.
func samplesIn(t *testing.T, body []byte) []mp4.Sample {
	t.Helper()

	parsed, err := mp4.DecodeFile(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("re-parsing a media segment: %v", err)
	}
	if len(parsed.Segments) != 1 {
		t.Fatalf("a media segment parsed as %d segments", len(parsed.Segments))
	}
	var out []mp4.Sample
	for _, fragment := range parsed.Segments[0].Fragments {
		out = append(out, fragment.Moof.Traf.Trun.Samples...)
	}
	return out
}
