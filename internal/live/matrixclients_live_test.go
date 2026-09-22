//go:build live

package live

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// The clients and readings the transport matrix's scenarios share.
//
// Each of these was written for one door's bespoke lane and is now used by a
// scenario that runs over four transports, which is the whole point of the
// matrix: a flap needs a way to reconnect, and what that *is* differs per
// transport, but nothing above this line should have to know which.

// rtmpFlapper is the flapping lane's client: one TCP connection to the door,
// classified and closed.
//
// It is deliberately not an RTMP publisher. The door asks its limiter in
// `serve`, immediately after `Accept` and before gortmplib reads a byte
// (internal/ingest/ertmp.go), so a connection is the whole of what an attempt
// is on this transport — and a client that only connects is therefore both the
// cheapest flap that exercises the bound and the most faithful one, since a
// hostile reconnect loop has no reason to finish a handshake either.
type rtmpFlapper struct {
	address                     string
	attempts, admitted, refused int
}

// newRTMPFlapper waits for the door to name the address it bound, the way every
// other feeder on this door does.
func newRTMPFlapper(t *testing.T, h *Harness) *rtmpFlapper {
	t.Helper()
	h.WaitFor(15*time.Second, "the node's rtmp door to name the address it bound",
		func() (bool, string, error) {
			log := processText(h.node)
			return strings.Contains(log, fmt.Sprintf("rtmp=127.0.0.1:%d", h.ports.RTMP)), log, nil
		})
	return &rtmpFlapper{address: fmt.Sprintf("127.0.0.1:%d", h.ports.RTMP)}
}

// rtmpRefusalProbe is how long an admitted connection has to stay open to be
// called admitted.
//
// The classification cannot be the dial, because a refused connection is one
// the door accepted and then closed: the kernel completed the three-way
// handshake before the accept loop asked the limiter, so `net.Dial` succeeds
// either way. What separates them is the next moment — a refused connection is
// closed at once and reads EOF, and an admitted one sits in gortmplib's
// handshake waiting for a C0 this client will never send. 300 ms is three
// orders of magnitude over a loopback close and two under the door's own 15 s
// handshake deadline.
const rtmpRefusalProbe = 300 * time.Millisecond

// dial makes one attempt and reports what the door did with it.
func (f *rtmpFlapper) dial() error {
	f.attempts++
	conn, err := net.DialTimeout("tcp", f.address, 2*time.Second)
	if err != nil {
		f.refused++
		return fmt.Errorf("dialling the rtmp door: %w", err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetReadDeadline(time.Now().Add(rtmpRefusalProbe)); err != nil {
		return fmt.Errorf("setting the classification deadline: %w", err)
	}
	var probe [1]byte
	_, err = conn.Read(probe[:])
	var timeout net.Error
	if errors.As(err, &timeout) && timeout.Timeout() {
		f.admitted++
		return nil
	}
	f.refused++
	return fmt.Errorf("the door closed this connection without a handshake: %v", err)
}

// cmafFlapper is the flapping lane's client: one HTTP POST to the publishing
// point's manifest, which is routed, counted and dropped.
//
// It uses one http.Client with keep-alives left on, which is the shape a real
// encoder has (§5.2 item 19 asks for a persistent connection) and is also the
// sharper measurement: a door that counted connections rather than requests
// would refuse nothing at all here, so the lane's refusals are evidence about
// where the limiter sits and not only that it exists.
type cmafFlapper struct {
	client                      *http.Client
	url                         string
	attempts, admitted, refused int
}

func newCMAFFlapper(h *Harness) *cmafFlapper {
	return &cmafFlapper{
		client: &http.Client{Timeout: 5 * time.Second},
		url:    h.cmafIngestURL() + "/manifest.mpd",
	}
}

// cmafFlapManifest is what the flapper posts: Interface 1's manifest, minimal
// and well-formed, so the door's only possible objection is the bound.
const cmafFlapManifest = `<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011"/>`

// post makes one attempt and returns the status the door answered.
func (f *cmafFlapper) post() (int, error) {
	f.attempts++
	response, err := f.client.Post(f.url, "application/dash+xml",
		bytes.NewReader([]byte(cmafFlapManifest)))
	if err != nil {
		return 0, err
	}
	defer func() { _ = response.Body.Close() }()
	// Drained, so the connection can be reused: a client that abandoned each
	// body would open a new connection per request and would be measuring the
	// kernel rather than the door.
	_, _ = response.Body.Read(make([]byte, 512))
	if response.StatusCode == http.StatusTooManyRequests {
		f.refused++
	} else {
		f.admitted++
	}
	return response.StatusCode, nil
}

// assertRefusedOnlyByTheAttemptBound holds the flap to the one bound it
// declares, and to the one refusal an outage on this door produces anyway.
//
// `attempts` is what the lane is about. `rebinding` is the window the loss lane
// measures — a branch that has reported a loss withdraws its route while it
// rebinds, and anything that arrives inside that window is answered 503 — and
// it is admitted here for that reason alone, since this lane kills its poster
// before it flaps. Anything else means the flap was refused for a second
// reason and the bound is not what was measured.
func assertRefusedOnlyByTheAttemptBound(t *testing.T, metrics string) {
	t.Helper()
	reasons := refusalReasons(metrics)
	attempts := false
	for _, reason := range reasons {
		switch reason {
		case "attempts":
			attempts = true
		case "rebinding":
		default:
			t.Fatalf("the door refused under %v; a flap must not be refused as a credential, a "+
				"method or a second bound\n%s", reasons, metrics)
		}
	}
	if !attempts {
		t.Fatalf("the door refused under %v and none of it was the attempt bound\n%s", reasons, metrics)
	}
}

// logInstantAfter is logInstant restricted to the lines a given instant or
// later, which is what a measurement about the *second* occurrence of a
// recurring line needs: a node logs "waiting for a cmaf-ingest POST" when the
// branch first binds the door as well as when it rebinds after a loss, and the
// first of those is minutes before the outage.
func logInstantAfter(t *testing.T, log, marker string, since time.Time) time.Time {
	t.Helper()
	for line := range strings.SplitSeq(log, "\n") {
		if !strings.Contains(line, marker) {
			continue
		}
		stamp, found := strings.CutPrefix(line, "time=")
		if !found {
			continue
		}
		stamp, _, _ = strings.Cut(stamp, " ")
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil || at.Before(since) {
			continue
		}
		return at
	}
	t.Fatalf("the node never logged %s after %s\n%s", marker, since.Format(time.RFC3339Nano), log)
	return time.Time{}
}

// theRebindWindowSaysItIsARebind is the loss lane's second measurement, and it
// is one this lane found rather than one it set out to make.
//
// **A branch that has reported a loss withdraws its route while it rebinds, and
// a request that arrives inside that window used to be answered 404
// `path-unknown-channel` — "the request path routes nowhere".** On the first
// run of this lane the dying poster's second track retried 290 ms after the
// cut and was answered exactly that, while the branch was between "the input
// went away; rebinding" and "waiting for a cmaf-ingest POST". The window is
// about a second on this machine, and it is measured here rather than assumed.
//
// **#232 went through two answers and this asserts the second.** The first was
// to tell the truth — 503 `rebinding` with a Retry-After, since 404 is what a
// *misconfigured* encoder earns and the client in that window is almost always
// the one whose loss opened it. This lane then measured what an encoder does
// with a status it may retry: ffmpeg's dash muxer posted its two init objects
// 259 ms in, took the 503 and the Connection: close with it, and died of a
// broken pipe without ever retrying, so the channel never came back at all.
// The door now *holds* such a request until the route is back and serves it,
// and the refusal is what is left when a rebind outlasts the door's patience.
//
// So what this asserts is, in order: `path-unknown-channel` does not move over
// an ordinary recovery — which is what makes an alert on it mean "somebody is
// posting to the wrong place" again; any refusal that did happen is a
// `rebinding` one; and the window itself, which is measured whether or not
// anything arrived in it. It returns that window.
func theRebindWindowSaysItIsARebind(t *testing.T, h *Harness, metrics string) time.Duration {
	t.Helper()
	for _, reason := range refusalReasons(metrics) {
		switch reason {
		case "rebinding":
		case "idle":
			// #235's other half on the same lane: on the per-fragment arm the
			// door's own idle bound is what reports the loss, and it counts
			// itself here.
		case "path-unknown-channel":
			t.Errorf("ordinary loss recovery moved reason=%q, so an alert on it cannot mean "+
				"'somebody is posting to the wrong place' (#232)\n%s", reason, metrics)
		case "attempts":
			t.Errorf("a two-track encoder was refused under reason=%q by a bound of %d a minute, "+
				"which is what it spends on itself when every request is an attempt: that is how "+
				"a channel ends up running on one track with the other refused (#249)\n%s",
				reason, matrixCMAFAttempts, metrics)
		default:
			t.Errorf("the door refused something under reason=%q over an outage with no bounds "+
				"declared; the only refusals this lane admits are the rebind window's and the "+
				"door's own idle bound\n%s", reason, metrics)
		}
	}
	log := processText(h.node)
	if !strings.Contains(log, `msg="the input went away; rebinding"`) {
		t.Logf("CMAF-Ingest outage: nothing was reported on this arm, so there was no route " +
			"withdrawal to measure")
		return 0
	}
	withdrawn := logInstant(t, log, `msg="the input went away; rebinding"`)
	// After the withdrawal and not the first in the log: the node logs this
	// line once when the branch first binds the door, long before any of this.
	rebound := logInstantAfter(t, log, `msg="waiting for a cmaf-ingest POST"`, withdrawn)
	window := rebound.Sub(withdrawn)
	if window < 0 {
		t.Errorf("the branch was waiting on the door %s *before* it reported the loss, which is "+
			"two lines that cannot be in this order", -window)
	}

	if !strings.Contains(log, `msg="a cmaf-ingest request was refused"`) {
		// The outcome the hold exists to produce: either nothing arrived in
		// the window, or what did was held until the route was back and then
		// served. Both are a recovery with no refusal in it.
		t.Logf("CMAF-Ingest outage: the branch withdrew its route at %s and was waiting on the "+
			"door again %s later, and nothing was refused in that window",
			withdrawn.Format(time.RFC3339Nano), window)
		return window
	}
	if !strings.Contains(log, "reason=rebinding") {
		t.Errorf("a request was refused over this outage and none of it was reason=rebinding; a "+
			"receiver between a reported loss and its rebind has to be distinguishable from a "+
			"path that names nothing (#232)\n%s", log)
		return window
	}
	refused := logInstant(t, log, `msg="a cmaf-ingest request was refused"`)
	t.Logf("CMAF-Ingest outage: the branch withdrew its route at %s and was waiting on the door "+
		"again %s later; a request %s into that window outlasted the door's patience and was "+
		"answered 503 rebinding",
		withdrawn.Format(time.RFC3339Nano), window, refused.Sub(withdrawn))
	return window
}

// assertTheJoinServesEveryPositionItAdvertises is the post-join availability
// probe. It was written as a measurement because the first run of this lane
// found something with it — and because the finding turned out not to be this
// door's.
//
// **The first position of the new Configuration was advertised and never
// served.** Measured on 2026-09-21 over all three cold-start arms: the instant
// the EXT-X-MAP moved, the playlist carried seven positions, every one of them
// answered 200 except the first under the new Configuration's directory, and
// that one answered 404 for as long as it was advertised — 56.2 s over
// CMAF-Ingest, 55.1 s over eRTMP and 54.4 s over UDP, which in each case is
// the position ageing out of the channel's sixty-second window rather than the
// segment arriving. The UDP and eRTMP figures were taken by lifting this
// function into the shared cold-start body for one run; the shared body does
// not probe after its join, which is why nothing had seen it.
//
// The cause was the write rule and not this door, nor the renderer: a
// cold-started channel fills the cell the joining encoder's first unit arrives
// in, "the slot the fill won stays won" drops the encoder's own units for it,
// and the new Configuration's handover landed on that cell anyway — so the
// playlist addressed under the new namespace a position whose bytes are under
// the old one. internal/channel's handoverFloor now clears every position the
// generator won (#231).
//
// So the assertion is the one that was false when this was written: every
// position the playlist advertises at the join is fetchable at the join. The
// measurement is kept beside it rather than replaced by it — a failure still
// records how long the document went on advertising a position nothing would
// serve, which is what tells a reader whether the regression is one window or
// several. The bound is the channel's window plus a margin, because a position
// still advertised after that is not late — the window itself has stopped
// working.
func assertTheJoinServesEveryPositionItAdvertises(
	t *testing.T, h *Harness, track string, at []Position,
) time.Duration {

	t.Helper()
	began := time.Now()
	first, err := ProbeAvailability(t.Context(), h.public, at)
	if err != nil {
		t.Fatalf("probing the positions the playlist advertised at the join: %v", err)
	}
	if first.Plain404 == 0 && len(first.Unexpected) == 0 {
		t.Logf("join: all %d advertised positions were fetchable at the instant the EXT-X-MAP "+
			"moved", len(at))
		return 0
	}
	for _, row := range first.Positions {
		if row.Status != 200 {
			t.Errorf("join: position %d (%s) answered %d at the instant the EXT-X-MAP moved. A "+
				"position the playlist advertises is one the origin serves, and the boundary the "+
				"new Configuration opens at is no exception (#231)",
				row.Position.Number, row.Position.Init, row.Status)
		}
	}
	h.WaitFor(coldStartWindow+2*coldStartSegment,
		"every position the playlist advertises to be fetchable after the join",
		func() (bool, string, error) {
			positions, body, err := mediaPositions(h, track)
			if err != nil {
				return false, body, err
			}
			report, err := ProbeAvailability(t.Context(), h.public, positions)
			if err != nil {
				return false, body, err
			}
			return report.Plain404 == 0 && len(report.Unexpected) == 0,
				fmt.Sprintf("positions=%d plain404=%d unexpected=%v",
					len(positions), report.Plain404, report.Unexpected), nil
		})
	settled := time.Since(began)
	t.Logf("join: the playlist stopped advertising an unfetchable boundary position %s after the "+
		"EXT-X-MAP moved; a figure near the %s window is the position ageing out rather than the "+
		"segment arriving", settled, coldStartWindow)
	return settled
}

// coldStartWindow is what the cold-start templates declare, and the bound the
// probe above uses: a position still missing after a whole time-shift window
// is missing rather than late.
const coldStartWindow = time.Minute

// waitForFreshness waits until every named track exports the liveness gauge.
//
// It is the readiness signal observeAcrossSpan needs and does not take: that
// function treats an absent gauge as a defect, which it is once a track has
// completed a position and is not while the channel is still filling its
// first.
func waitForFreshness(t *testing.T, h *Harness, tracks ...string) {
	t.Helper()
	h.WaitFor(30*time.Second, "every track to export its freshness gauge",
		func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, string(body), err
			}
			values := ParseMetrics(body)
			for _, track := range tracks {
				key := fmt.Sprintf(`fluxpackr_segment_freshness_seconds{channel="ladder",track=%q}`, track)
				if _, present := values[key]; !present {
					return false, "no freshness for " + track, nil
				}
			}
			return true, "all tracks fresh", nil
		})
}
