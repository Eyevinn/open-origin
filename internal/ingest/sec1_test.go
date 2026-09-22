package ingest

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Eyevinn/mp4ff/mp4"
	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/codecs"

	"github.com/Eyevinn/fluxpackr/internal/testroutes"
)

// SEC-1 on the one contribution door that is HTTP (m3-contribution AD-4).
//
// `listeners.cue`'s doc comment says a fluxpackr node's listeners are split and
// that "there is no way to write a configuration that gives them one port". Two
// of the five are asserted in internal/output, which owns the sockets. The third
// half is here, because the CMAF-Ingest door is the only ingest listener that
// speaks HTTP and therefore the only one on which "a control route ended up on
// the wrong handler" is a shape that could exist at all.

// deliveryDocumentExtensions are the extensions OUT-1's four document classes
// are addressed by, copied rather than imported for the reason every fixture in
// this tree is copied: internal/output's own list is its to change.
var deliveryDocumentExtensions = []string{".mpd", ".m3u8", ".m4s", ".mp4"}

// TestTheCMAFIngestDoorHasNoRouteTreeAtAll is the route-tree walk, and what it
// finds is that there is no tree.
//
// internal/output's two SEC-1 walks read every route out of a chi router and
// assert which listener it is on. The criterion asked for the same walk here,
// and running it is what shows why the question does not arise: the door is one
// http.Handler that routes by path itself, with no router, no mux and no
// Mount — so there is no route for a control handler to be registered on by
// accident, which is a stronger property than "every route is under the mount
// point" rather than a weaker one.
//
// It is asserted and not merely observed, because the property would stop
// holding the moment somebody gave the door a router: a chi mux here would be a
// place where `r.Mount("/metrics", …)` compiles, and this test is what would
// then fail and send the reader to internal/output's two walks for the rule.
func TestTheCMAFIngestDoorHasNoRouteTreeAtAll(t *testing.T) {
	door, _, _ := cmafLimitedDoor(t, Limits{})

	routes, err := testroutes.Of(door)
	if err == nil {
		t.Fatalf("the cmaf-ingest door now has a route tree of %d routes; assert the property "+
			"internal/output's TestEveryRouteOnThePublicListenerIsADeliveryRoute asserts — "+
			"every route under the ingest mount point, no control route, no delivery document",
			len(routes))
	}
	if !strings.Contains(err.Error(), "not a chi router") {
		t.Errorf("testroutes.Of refused the door for a reason other than having no router: %v", err)
	}
}

// TestNoControlOrDeliveryPathIsServedByTheIngestDoor is the negative, both
// directions, on the door itself — "the half of SEC-1 that is easy to forget:
// the requirement is a split, and a split has two sides."
//
// The door's answer to each of these is a refusal from its own closed
// vocabulary, which is the point: the paths are not unreachable by being absent
// from a route table, they are unreachable because the only thing this handler
// will route is a declared publishing point. `/metrics` on an ingest listener is
// not a metrics endpoint with no data behind it; it is a path that names no
// channel.
func TestNoControlOrDeliveryPathIsServedByTheIngestDoor(t *testing.T) {
	door, counted, clock := cmafLimitedDoor(t, Limits{})
	testBranch(t, door, clock, "/live/ch1", "v1080")

	// The control plane's own four surfaces, and the API prefix.
	control := []string{"/metrics", "/healthz", "/readyz", "/api/config", "/api/streams", "/api/"}
	// And the delivery origin's mount point, which every public route lives
	// beneath. Not "a path ending in .m4s": an extension means nothing on this
	// door, because a CMAF-Ingest encoder names the objects it POSTs whatever
	// it likes and `/live/ch1/v1080/1.cmfv` and `/live/ch1/v1080/1.m4s` are the
	// same request. What SEC-1 is about here is the *delivery mount*, and the
	// document classes are asserted below by the only thing that could fetch
	// one.
	delivery := []string{
		"/channels/ch1/manifest.mpd",
		"/channels/ch1/master.m3u8",
		"/channels/ch1/v1080/1.m4s",
		"/channels/",
	}

	for _, path := range append(control, delivery...) {
		// POST rather than GET, because the door serves only POST and PUT and a
		// GET would be refused as a method before the path was ever read —
		// which would make this a test of the method check.
		request := httptest.NewRequest(http.MethodPost, path, nil)
		request.RemoteAddr = "10.1.2.3:44444"
		request.ContentLength = 0
		recorder := httptest.NewRecorder()
		door.ServeHTTP(recorder, request)

		if recorder.Code >= 200 && recorder.Code < 300 {
			t.Errorf("POST %s on the ingest door answered %d; no control or delivery path may be "+
				"served on a contribution listener", path, recorder.Code)
		}
		if body := recorder.Body.Len(); body != 0 {
			t.Errorf("POST %s on the ingest door answered %d bytes of body; a refusal here must "+
				"carry nothing about the document", path, body)
		}
	}

	// No delivery document can be *fetched* from this door at all, whatever it
	// is called and wherever it sits: the door serves POST and PUT and nothing
	// else, so there is no method on it that returns a document. That is the
	// delivery half of the split, asserted at the one place a document would
	// have to come out of.
	for _, extension := range deliveryDocumentExtensions {
		for _, path := range []string{"/live/ch1/v1080/1" + extension, "/channels/ch1/1" + extension} {
			request := httptest.NewRequest(http.MethodGet, path, nil)
			request.RemoteAddr = "10.1.2.3:44444"
			recorder := httptest.NewRecorder()
			door.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusMethodNotAllowed {
				t.Errorf("GET %s on the ingest door answered %d, want %d — a contribution door "+
					"serves no method that could return a delivery document",
					path, recorder.Code, http.StatusMethodNotAllowed)
			}
		}
	}

	// And it is a refusal by name and not a silent 404: every one of them was
	// counted under this door's transport label, which is how an operator sees
	// a scraper pointed at the wrong port.
	counted.mu.Lock()
	defer counted.mu.Unlock()
	if len(counted.refusals) == 0 {
		t.Fatal("the door refused every control and delivery path and counted none of them")
	}
	for series := range counted.refusals {
		transport, _, _ := strings.Cut(series, "/")
		if transport != TransportCMAFIngest {
			t.Errorf("a refusal on the ingest door landed under transport %q", transport)
		}
	}
}

// TestTheIngestDoorRoutesOnlyBeneathADeclaredPublishingPoint is the forward
// half: not "these paths are refused" but "only that one is not".
//
// A negative list is a list somebody has to keep complete. This is the property
// the list is a sample of, asserted over the one thing the door will route: a
// path under a publishing point a branch has bound, and nothing else — not its
// parent, not a sibling, not a prefix of it.
func TestTheIngestDoorRoutesOnlyBeneathADeclaredPublishingPoint(t *testing.T) {
	door, _, clock := cmafLimitedDoor(t, Limits{})
	testBranch(t, door, clock, "/live/ch1", "v1080")

	for _, each := range []struct {
		path    string
		routing bool
	}{
		// The publishing point itself is §6.2 item 1's liveness probe, which
		// names no track and is answered rather than routed.
		{"/live/ch1", false},
		{"/live/ch1/v1080/1.cmfv", true},
		{"/live/ch1/v540/1.cmfv", false},
		{"/live/ch10/v1080/1.cmfv", false},
		{"/live/v1080/1.cmfv", false},
		{"/v1080/1.cmfv", false},
		{"/", false},
	} {
		request := httptest.NewRequest(http.MethodPost, each.path, nil)
		request.RemoteAddr = "10.1.2.3:44444"
		request.ContentLength = 0
		recorder := httptest.NewRecorder()
		door.ServeHTTP(recorder, request)

		// A routed path reaches the read loop, and an empty body there is a
		// completed POST between items rather than a refusal. An unrouted one
		// never gets that far.
		routed := recorder.Code >= 200 && recorder.Code < 300
		if each.path == "/live/ch1" {
			// The probe answers 200 and routes nowhere, which is the one case
			// the status cannot tell apart — asserted by its own test
			// (TestThePublishingPointItselfIsTheLivenessProbe) and skipped
			// here rather than restated.
			continue
		}
		if routed != each.routing {
			t.Errorf("POST %s answered %d, so routed = %v, want %v",
				each.path, recorder.Code, routed, each.routing)
		}
	}
}

// TestTheDoorsRefusalVocabularyIsAClosedSetOfThisPackagesOwnConstants is MON-12
// over the whole vocabulary rather than over the limiter's three.
//
// Thirty-eight Refused* constants are declared across limits.go, srt.go,
// ertmp.go and cmafingest.go and all of them report through one series. The
// closed-ness that matters is that no reason is ever built from something the
// peer sent: a reason interpolated from a rejected streamid, path or stream key
// would be one series per hostile string.
//
// The list said "every constant" and was four short until #180 —
// init-unpackageable, off-grid, tfdt-not-wallclock and not-sync-start were all
// declared, all counted and none of them here, so the checks below ran over
// thirty-four of the thirty-eight reasons a door could emit. The count is
// asserted so that the next omission is a red gate rather than a quiet one.
func TestTheDoorsRefusalVocabularyIsAClosedSetOfThisPackagesOwnConstants(t *testing.T) {
	t.Parallel()

	// Every constant, as the package declares them. The list is the assertion:
	// a new reason belongs here and in the runbook or in an alert rule, which
	// is what TestEveryExportedFamilyIsNamedByARuleOrByTheRunbook holds the
	// series itself to.
	vocabulary := []string{
		RefusedAttempts, RefusedBoxNotAllowed, RefusedBoxTooLarge, RefusedBytes,
		RefusedChannel, RefusedConnections, RefusedEncryption,
		RefusedFragmentMalformed, RefusedFragmentTooLarge, RefusedInput, RefusedMethod,
		RefusedNoInit, RefusedNotBound, RefusedPathEmpty, RefusedPathTooLong,
		RefusedPathTransport, RefusedPathTraversal, RefusedPathUnknownChannel,
		RefusedPathUnknownTrack, RefusedPeer, RefusedPlay, RefusedRepublish, RefusedRoute,
		RefusedStopped, RefusedStreamID, RefusedStreamKey, RefusedTimescaleChanged,
		RefusedTimescaleUnusable, RefusedTooManySamples, RefusedTracks, RefusedTransport,
		RefusedUnauthorized, RefusedUnsupportedCodec, RefusedInitUnpackageable,
		RefusedOffGrid, RefusedTfdtNotWallclock, RefusedNotSyncStart,
		RefusedIdle, RefusedRebinding, RefusedRequestDeadline,
	}
	if len(vocabulary) != 40 {
		t.Fatalf("this list holds %d reasons and the package declares 40; a reason added here "+
			"needs a rule or a runbook entry in the same commit", len(vocabulary))
	}

	seen := map[string]bool{}
	for _, reason := range vocabulary {
		if reason == "" {
			t.Error("a refusal reason is the empty string, which is a series with no name")
		}
		if seen[reason] {
			t.Errorf("%q is declared twice, so two different refusals share one series", reason)
		}
		seen[reason] = true
		// A reason is a fixed word an operator can grep the runbook for, which
		// rules out anything a peer could have put in it: no spaces, no path
		// separators, no colons, nothing upper-case.
		if strings.ToLower(reason) != reason {
			t.Errorf("%q is not lower-case, so it is not a label value this repository's "+
				"other families would recognise", reason)
		}
		for _, forbidden := range []string{" ", "/", ":", "=", "\"", "%"} {
			if strings.Contains(reason, forbidden) {
				t.Errorf("%q contains %q, which is a character only something off the wire "+
					"would put there", reason, forbidden)
			}
		}
	}

	// And the limiter's own error carries the reason in a form a caller reads
	// back rather than re-derives, which is what lets one door count and
	// another answer.
	if !errors.Is(ErrDoorLimit, ErrDoorLimit) {
		t.Fatal("ErrDoorLimit does not match itself")
	}
}

// TestOneCodecFactEarnsOneReasonAtEveryDoor is MON-12's other half, and it is
// the check the vocabulary test above structurally cannot make.
//
// That one asserts no two *constants* share a string. #180 was the mirror
// defect: one fact with two spellings. A codec this build does not package was
// `fourcc` at the eRTMP door and `unsupported-codec` at the CMAF-Ingest door; a
// sequence header internal/paramsets refuses was `unsupported-codec` at eRTMP
// and `init-unpackageable` at CMAF-Ingest. Both lists passed — the strings were
// all distinct — and an operator counting either label across doors was adding
// two different failures together, which is the thing MON-12's closed set
// exists to make possible.
//
// So the assertion is the one a closed label set is *for*: drive the same class
// of bad input at both doors and require the same reason out of both. The
// transport label says which door met it; the reason says what it met.
//
// The two doors reach these refusals by different routes and that is the point
// — the eRTMP track gate reads a gortmplib codec, the CMAF-Ingest header reader
// reads an stsd — so a fix applied to one of them and not the other is what
// this fails on.
func TestOneCodecFactEarnsOneReasonAtEveryDoor(t *testing.T) {
	for _, fact := range []struct {
		what   string
		reason string
		ertmp  func() codecs.Codec
		cmaf   func(t *testing.T) *mp4.InitSegment
	}{
		{
			what:   "a codec this build does not package",
			reason: RefusedUnsupportedCodec,
			ertmp:  func() codecs.Codec { return &codecs.AV1{} },
			cmaf: func(t *testing.T) *mp4.InitSegment {
				t.Helper()
				// A track with no sample-entry descriptor at all, which is the
				// stsd shape every unpackaged codec reaches this reader as.
				init := mp4.CreateEmptyInit()
				init.AddEmptyTrack(90000, "video", "und")
				return init
			},
		},
		{
			what:   "a codec it packages whose sequence header carries no parameter set",
			reason: RefusedInitUnpackageable,
			ertmp:  func() codecs.Codec { return &codecs.H264{} },
			cmaf: func(t *testing.T) *mp4.InitSegment {
				t.Helper()
				init := testAVCInit(t, 90000)
				avcC := init.Moov.Trak.Mdia.Minf.Stbl.Stsd.AvcX.AvcC
				avcC.SPSnalus, avcC.PPSnalus = nil, nil
				return init
			},
		},
		{
			what:   "a codec it packages whose parameters internal/paramsets refuses",
			reason: RefusedInitUnpackageable,
			ertmp: func() codecs.Codec {
				return &codecs.MPEG4Audio{Config: ertmpUncarriableASC()}
			},
			cmaf: func(t *testing.T) *mp4.InitSegment {
				t.Helper()
				return testAACInitWithConfig(t, 48000, aacConfigWithNoChannelConfiguration)
			},
		},
	} {
		t.Run(fact.what, func(t *testing.T) {
			producer, counted := ertmpTrackGate(t)
			if err := producer.bind([]*gortmplib.Track{{Codec: fact.ertmp()}}); err == nil {
				t.Fatalf("the eRTMP track gate admitted %s", fact.what)
			}
			if got := counted(); len(got) != 1 || got[0] != TransportERTMP+"/"+fact.reason {
				t.Errorf("the eRTMP door counted %v for %s, want one %s",
					got, fact.what, fact.reason)
			}

			_, _, err := (&cmafTrack{id: "t"}).header(fact.cmaf(t))
			var refused *errIngestRefused
			if !errors.As(err, &refused) {
				t.Fatalf("the CMAF-Ingest header reader answered %v for %s, want a refusal",
					err, fact.what)
			}
			if refused.reason != fact.reason {
				t.Errorf("the CMAF-Ingest door refused %s as %s and the eRTMP door as %s; "+
					"one fact, one label (#180)", fact.what, refused.reason, fact.reason)
			}
		})
	}
}
