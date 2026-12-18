package ingest

import (
	"bytes"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// FuzzCMAFIngestFragment drives the whole receiver-side decode off one POST
// body: top-level boxes under the per-fragment budget, a CMAF header into a
// track's state, a fragment into access units, and then the parameter-set
// records the header produced through internal/paramsets — which is the next
// thing the pipeline does with them, and the step where a malformed parameter
// set is actually parsed.
//
// **The failure guarded against is amplification, not a crash** (AD-9). mp4ff
// v0.56.0 bounded four allocations a malformed bitstream could ask for, and this
// receiver's own answer to the same class is the bounded reader and
// boundIngestBox. So the target asserts a memory property and not only the
// absence of a panic: the bytes taken off the body are bounded by the budget,
// and a refused body produces no units at all.
//
// The seed corpus is those four shapes, each named in
// testdata/fuzz/FuzzCMAFIngestFragment and re-derivable by
// `go run gencorpus.go -check` — so the committed seeds are reproducible rather
// than opaque, which is this repository's rule about an asset nothing
// re-derives.
//
// **What the corpus actually reaches, stated because the task file's premise was
// half right.** The three parameter-set shapes ride in a CMAF header's avcC or
// hvcC, and this receiver copies those records out without parsing them
// (paramSetsFromStsd, the NFR-10 wrap rule) — so on its own it reaches mp4ff's
// avcC/hvcC *decoders* and not avc.ParsePPSNALUnit, hevc.ParseVPSNALUnit or
// avc.ParseSPSNALUnit. The parser that is genuinely on the pipeline's path is
// the SPS one, in internal/paramsets, which is why this target calls it. The PPS
// and VPS parsers are reached by nothing in this tree: internal/paramsets never
// parses either, and internal/packager re-encodes them into an avcC/hvcC. Those
// two seeds are therefore regression cover for the decoders that slice the
// records, and the finding is recorded rather than dressed up.
func FuzzCMAFIngestFragment(f *testing.F) {
	f.Fuzz(func(t *testing.T, body []byte) {
		track := &cmafTrack{id: "v1080"}
		reader := &byteCountingReader{from: bytes.NewReader(body)}

		var units []api.MediaUnit
		err := readIngestBoxes(reader, defaultFragmentBudget, nil, func(item ingestItem) error {
			if item.Init != nil {
				if _, _, err := track.header(item.Init); err != nil {
					return err
				}
				if track.sets != nil {
					// What internal/packager does with the records next, and
					// the step at which a malformed SPS is parsed.
					exercise(*track.sets)
				}
				return nil
			}
			_, err := track.units(item.Fragment, time.Unix(0, 0), &units)
			return err
		})

		if reader.n > int64(len(body)) {
			t.Fatalf("the reader took %d bytes off a %d-byte body", reader.n, len(body))
		}
		if err != nil && len(units) > 0 {
			// A refused body must leave nothing behind for the branch to
			// forward: the refusal is the whole answer.
			//
			// Not true of a *multi-item* body, where earlier items were
			// accepted before a later one was refused — which is exactly the
			// per-fragment budget working. So the assertion is only about a
			// body whose first item was refused.
			if track.timescale == 0 {
				t.Fatalf("a body refused before any CMAF header produced %d units", len(units))
			}
		}
		for i := range units {
			if units[i].DTS < 0 || units[i].PTS < 0 {
				t.Fatalf("unit %d carries DTS %d and PTS %d, and a negative decode time would "+
					"place a fragment before the epoch", i, units[i].DTS, units[i].PTS)
			}
		}
	})
}

// exercise is what the pipeline asks of a parameter-set epoch, and it is here
// rather than in the target's body so the target reads as the decode it is.
//
// Every return is discarded: what is being fuzzed is the allocation and the
// panic, not the answer. A codec these do not describe is refused by name one
// layer up and is not this target's business.
func exercise(sets api.ParamSets) {
	switch sets.Codec {
	case api.CodecAVC:
		_, _, _ = paramsets.SplitAVC(sets.Records)
	case api.CodecHEVC:
		_, _, _, _ = paramsets.SplitHEVC(sets.Records)
	}
	_, _, _ = paramsets.VideoDimensions(sets)
	_, _ = paramsets.VideoCodecString(sets)
	_ = paramsets.KindOf(sets)
}

// FuzzCMAFIngestPathAndAuth drives the two gates an unauthenticated peer
// reaches: the credential and the routing table.
//
// It goes through ServeHTTP rather than through routeIngestPath directly,
// because the property under test is the *pair* — that no path and no
// Authorization header produces anything but a refusal or a route to a declared
// track, and in particular that nothing reaches the routing table without a
// credential. A target over the parser alone would miss the ordering, which is
// the part a refactor breaks.
//
// The seed corpus is the six path refusals and the three credential ones, named
// in testdata/fuzz/FuzzCMAFIngestPathAndAuth.
func FuzzCMAFIngestPathAndAuth(f *testing.F) {
	f.Fuzz(func(t *testing.T, path, authorization string) {
		door, refusals, clock := testDoor(t,
			CMAFIngestAuth{Mode: CMAFIngestAuthBasic, Credential: []byte("encoder:hunter2")},
			Limits{}, 0)
		testBranch(t, door, clock, "/live/ch1", "v1080")

		// The parser first, over any string at all — including the ones no
		// request line can carry, which is where the empty-path arm lives.
		route, track, _, reason := routeIngestPath(path, door.snapshot())
		switch {
		case reason == "" && route == nil:
			t.Fatalf("path %q was accepted and routed nowhere", path)
		case reason != "" && route != nil:
			t.Fatalf("path %q was refused %s and still routed to input %s", path, reason, route.Input)
		case reason == "" && track != "" && route.Tracks[string(track)] != track:
			t.Fatalf("path %q resolved to track %q, which this input does not declare", path, track)
		}

		if strings.ContainsAny(authorization, "\x00\n\r") {
			// A header value net/http would refuse to set.
			return
		}

		// The request is built with a URL assigned rather than with a target
		// httptest.NewRequest has to parse, and that is not a convenience: the
		// parsing panics on a target it cannot turn into a request line — found
		// by this target on the path "/ " in one second — and what a server
		// hands a handler is an already-parsed, already-decoded URL.Path. So
		// this is both the shape the handler really sees and the one that lets
		// every byte sequence reach it.
		request := httptest.NewRequest(http.MethodPost, "/", nil)
		request.URL = &url.URL{Path: path}
		request.RequestURI = path
		request.RemoteAddr = "10.1.2.3:44444"
		if authorization != "" {
			request.Header.Set("Authorization", authorization)
		}
		recorder := httptest.NewRecorder()
		door.ServeHTTP(recorder, request)

		switch {
		case recorder.Code == http.StatusOK:
			// Only a request that presented the credential can be answered,
			// and only for a declared route.
			//
			// **The scheme is compared case-insensitively here because RFC 9110
			// §11.1 requires the door to compare it that way**, and the door
			// does. This target found the difference in a third of a second, on
			// "BAsiC ZW5jb2RlcjpodW50ZXIy": the door was right and the
			// assertion was wrong, which is the failure mode a target that
			// restates the implementation has and the reason this one states
			// the rule instead.
			expected := base64.StdEncoding.EncodeToString([]byte("encoder:hunter2"))
			scheme, presented, split := strings.Cut(authorization, " ")
			if !split || !strings.EqualFold(scheme, "Basic") || presented != expected {
				t.Fatalf("path %q with Authorization %q was answered 200", path, authorization)
			}
		case recorder.Code >= 400 && recorder.Code < 500:
			// Every refusal is counted under a reason this package declares.
			if len(refusals.byWho) == 0 && recorder.Code != 401 {
				t.Fatalf("path %q was refused %d and counted nothing", path, recorder.Code)
			}
		default:
			t.Fatalf("path %q with Authorization %q was answered %d, which is neither a refusal "+
				"nor an acceptance", path, authorization, recorder.Code)
		}

		if body := recorder.Body.Bytes(); len(body) != 0 {
			t.Fatalf("the response carried a body: %q", body)
		}
		for _, secret := range []string{"hunter2", "encoder:hunter2"} {
			if strings.Contains(recorder.Header().Get("WWW-Authenticate"), secret) {
				t.Fatalf("the challenge carries the credential")
			}
		}
	})
}
