//go:build live

package live

import (
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/datarhei/gosrt"
)

// The two outage shapes over SRT that the UDP lanes cannot have, and that no
// lane covered until this file (ING-4, ING-12, GEN-7).
//
// The seven always-on scenarios were re-run over SRT by hand on 2026-09-21 and
// found nothing the UDP lanes had not already stated. What those runs could not
// reach is the two places where the transport changes the *answer* rather than
// the latency:
//
//   - **A flapping input.** Over UDP the flapping criterion's first arm is
//     vacuous by construction: a 500 ms silence never reaches 2·d, so nothing
//     is ever filled and the loss timeout absorbs the whole flap. Over SRT
//     there is nothing to absorb it — every cut is a closed connection, which
//     is a fact the transport reports, so the fill opens at once — and every
//     return is a *connection attempt*, which the door counts and eventually
//     refuses. TestAFlappingSRTInputIsFilledOnEveryReportAndRefusedByTheAttempt
//     Bound is that, measured.
//
//   - **A wedged caller.** The written-down `lossTimeout` is unreachable over
//     SRT for a killed encoder, because a killed encoder is reported. The one
//     shape it could still govern is a caller that holds its connection open
//     and goes silent — and TestAWedgedSRTCallerIsDroppedByThePeerIdleTimeout
//     BeforeAWrittenDownLossTimeout is where that turns out to be governed by
//     the SRT library instead, above 5 s.
//
// Both lanes bring their node up with `feedChoice{coldStart: true}` and start
// their own feeder afterwards. That is the same order `srtListener` gives the
// `srt` template — the node is the side that binds, so there is nothing to dial
// until it is up — reached the one way a scenario can reach it without editing
// the harness: `h.srtListener` is keyed to the template name "srt" exactly, and
// `coldStart` is the supported way for a scenario to say "start the node with
// no feed of mine".

// srtLossStreamID is the route all three templates in this file declare. It is
// `srt.cue.tmpl`'s, because these channels are that channel with one field
// changed, and internal/ingest matches it exactly.
const srtLossStreamID = "ladder/hi"

// srtReportedFillBound is how long a *reported* disconnect may take to reach
// the channel's decision to fill.
//
// One second, against a `lossTimeout` of ten. The number being asserted is not
// this one — the measurement is the interval itself, logged — it is the gap
// between them: a fill inside a second cannot have come from a ten-second
// starvation timeout, and a fill that had come from one would miss this bound
// by an order of magnitude. Six readings on the existing SRT lane put the real
// figure at 33–76 ms and this lane's own first arm measured 81 ms on
// 2026-09-21, so a second is roughly a factor of twelve of headroom for a
// contended box, which is the margin every bound in this suite is sized for.
const srtReportedFillBound = time.Second

// srtPeerIdleTimeout is the listening side's own patience with a peer that
// stops sending, and it is the second clock the wedged lane is about.
//
// It is gosrt's `PeerIdleTimeout` default (config.go: 5 s), and it is reset by
// *any* packet the peer sends, keepalives included (connection.go:
// handlePacket, handleKeepAlive). So it does not fire on an idle encoder whose
// process is alive — libsrt keeps the link warm — and it does fire on one that
// has been frozen, because a frozen process sends no keepalives either. It is
// written here rather than read from the library because the library is the
// node's dependency and not this test's subject: if the default moves, this
// lane should fail and say so rather than silently re-derive its own
// expectation.
const srtPeerIdleTimeout = 5 * time.Second

// srtFillTick is how often a channel on these templates' 2 s grid asks whether
// its input has been silent long enough to fill: the tick runs twice per
// segment (internal/channel/fill.go). It is the reason a starvation fill is
// quantised and a reported one is not, and therefore the width every bound on
// a starvation fill in this file carries.
const srtFillTick = time.Second

// TestAFlappingSRTInputIsFilledOnEveryReportAndRefusedByTheAttemptBound is the
// flapping criterion over a connection-oriented transport.
//
// **The decision this pins, taken by the user on 2026-09-21: a door counts
// every attempt, its own encoder included, and refuses one that reconnects too
// often.** A legitimate encoder flapping into `attemptsPerMinute` is the
// intended outcome and not a defect — the handshake is what the bound protects,
// and a friendly source's handshake costs this node exactly what a hostile
// one's does. The lane asserts it so that a future change which exempted "our
// own" sources, or which stopped counting admitted attempts, is a failing test
// rather than a diff nobody reads.
//
// The feeder is an in-process gosrt caller relaying a committed capture, rather
// than an ffmpeg killed and restarted twenty times, and the reason is that a
// killed ffmpeg is two changes at once: the connection goes *and* the encoder's
// timeline restarts, which breaks the anchor and opens an Interval per cycle
// (TIME-8). The criterion is about a **healthy** input flapping, so the encoder
// has to survive the flap; one long-lived `-c copy` replay behind a connection
// this process opens and closes is what makes the connection the only thing
// that moves.
func TestAFlappingSRTInputIsFilledOnEveryReportAndRefusedByTheAttemptBound(t *testing.T) {
	t.Parallel()
	h := newHarnessWith(t, "srt-flap", feedChoice{coldStart: true})

	// What this lane owes the teardown sweep, re-derived for this shape rather
	// than taken from cutSRTFeed — that helper is about a killed feeder and
	// declares things a cut connection under a live encoder does not do.
	//
	// The first two are permissions and not predictions: the cut is
	// unsynchronised with the stream, so it can leave the demuxer half a PES
	// packet the way a killed feeder's does. It has not on this shape — an SRT
	// message here is one whole datagram of seven transport packets, so a cut
	// never splits one — and the sweep prints "0 WARN line(s) declared by" when
	// that holds.
	h.expectsCounterToMove("fluxpackr_dropped_units_total",
		"a cut lands wherever the stream is, and an SRT message boundary is not a PES one")
	h.expectsWarning("a transport packet on this input could not be demuxed",
		"the same half a PES packet, announced once per branch")
	h.expectsWarning("the input went away; rebinding",
		"every cut on this transport is a closed connection the branch reports, which is the signal "+
			"the fill is decided on and therefore this lane's own subject")
	h.expectsWarning("an srt connection was refused by this door's limits",
		"the flap crosses attemptsPerMinute, which is what this lane is about; the door names a "+
			"reason once and lets the counter carry the rest")

	flapper := newSRTFlapper(t, h)
	flapper.connect(t)
	waitForLive(t, h, "v1080", "a-main")
	// Settled before the first cut, and the first run of this lane is why: the
	// cut landed 68 ms after the channel reached LIVE, so the span the fill
	// opened began at the next grid position and `filler.opened` was logged
	// 1.7 s after a decision that had been made in under a millisecond.
	waitForPublishedHLSPlaylists(t, h)

	const (
		restartKey  = `fluxpackr_channel_restarts_total{channel="ladder"}`
		producedKey = `fluxpackr_segments_produced_total{channel="ladder",track="v1080"}`
		attemptsKey = `fluxpackr_ingest_refusals_total{reason="attempts",transport="srt"}`
	)
	if value, present, body, err := h.metric(attemptsKey); present || err != nil {
		t.Fatalf("the door had already refused an attempt before the flap began: %v (err=%v)\n%s",
			value, err, body)
	}
	restartsBefore, _, _, _ := h.metric(restartKey)
	producedBefore, _, _, _ := h.metric(producedKey)

	// (1) The first cut, which is the one that can be measured from LIVE: every
	// later one lands on a channel that is already filling. The claim is that
	// the fill is decided on the *report* and not on the timeout, so it is
	// measured against both.
	cut := flapper.disconnect()
	firstFill := waitForFillerDecision(t, h, cut).Sub(cut)
	t.Logf("SRT flap, first cut: the connection closed at %s and the channel decided FILLER %s "+
		"later, against this channel's written-down lossTimeout of 10s",
		cut.Format(time.RFC3339Nano), firstFill)
	if firstFill < 0 || firstFill > srtReportedFillBound {
		t.Fatalf("the first cut reached FILLER in %s, outside the %s a reported disconnect is "+
			"allowed: a fill this late is the starvation path, not the report",
			firstFill, srtReportedFillBound)
	}

	// The flap itself, on the UDP flapping lane's cadence: 500 ms down, 500 ms
	// up, so one connect a second. Sixteen cycles against a budget of eight —
	// of which the connect that brought the channel up is already one — leaves
	// eight admitted and nine refused, which is enough of each to read.
	const (
		flapHalfCycle = 500 * time.Millisecond
		flapCycles    = 16
	)
	var firstRefusal time.Time
	flap := time.Now()
	for cycle := 0; cycle < flapCycles; cycle++ {
		time.Sleep(flapHalfCycle)
		if err := flapper.dial(); err != nil && firstRefusal.IsZero() {
			firstRefusal = time.Now()
			t.Logf("SRT flap: the door began refusing %s into the flap, on connect attempt %d: %v",
				firstRefusal.Sub(flap), flapper.attempts, err)
		}
		time.Sleep(flapHalfCycle)
		flapper.disconnect()
	}
	t.Logf("SRT flap: %d cycles over %s produced %d connect attempts, %d admitted and %d refused",
		flapCycles, time.Since(flap), flapper.attempts, flapper.admitted, flapper.refused)
	if firstRefusal.IsZero() {
		t.Fatalf("%d connect attempts against this door's attempt bound and it refused none of "+
			"them; a door counts every attempt, its own encoder included", flapper.attempts)
	}

	// (3) The refusal, as the door counted it, and the channel's state while it
	// is refusing. A refused encoder is an outage and not a restart: the
	// channel stays on slate and the node does not take it down and put it back
	// up, which is the difference between a bound doing its job and a bound
	// causing an incident.
	refused, present, body, err := h.metric(attemptsKey)
	if err != nil {
		t.Fatalf("scraping after the flap: %v\n%s", err, body)
	}
	if !present || refused <= 0 {
		t.Fatalf("%s is %v (present=%t) after %d refused connects: the bound refused a source and "+
			"counted nothing\n%s", attemptsKey, refused, present, flapper.refused, body)
	}
	t.Logf("SRT flap: the door counted %v refusals under reason=attempts against the %d dials this "+
		"lane saw rejected; the whole refusal series was %v",
		refused, flapper.refused, refusalSeries(body))
	if reasons := refusalReasons(body); len(reasons) != 1 || reasons[0] != "attempts" {
		t.Fatalf("the door refused under %v, want attempts alone: a flap must not be refused as a "+
			"route, a republish or a connection count\n%s", reasons, body)
	}
	if !strings.Contains(body, `fluxpackr_channel_state{channel="ladder",state="FILLER"} 1`) {
		t.Fatalf("the channel is not on filler while its only source is being refused:\n%s", body)
	}
	if restarts := ParseMetrics([]byte(body))[restartKey]; restarts != restartsBefore {
		t.Fatalf("the channel restarted %v times while its source was refused (was %v): a refused "+
			"source is an outage, not a channel fault", restarts, restartsBefore)
	}

	// (2) One outage, one span. The hysteresis is the default 5 s and no return
	// in this flap is longer than half of it, so no return survives the
	// debounce: the milestone's allowance of six transitions and six spans is
	// the loose bound, and the exact counts are asserted beside it for the
	// reason the UDP lane asserts its own — reporting only the allowance would
	// let a regression from one span to five read as a pass.
	records := timelineRecords(t, h)
	spans := recordsOfType(records, "filler.opened")
	closed := recordsOfType(records, "filler.closed")
	into, outOf, states := fillerTransitions(records)
	t.Logf("SRT flap: %d filler.opened, %d filler.closed, %d transitions into FILLER and %d out of "+
		"it over %s of 500 ms flapping; the state sequence was %v",
		len(spans), len(closed), into, outOf, time.Since(flap), states)
	if into+outOf > 6 || len(spans) > 6 {
		t.Fatalf("a 500 ms SRT flap produced %d transitions into FILLER, %d out of it and %d spans, "+
			"past the allowance of 6", into, outOf, len(spans))
	}
	if len(spans) != 1 || len(closed) != 0 {
		t.Fatalf("a 500 ms SRT flap produced %d filler.opened and %d filler.closed, want one open "+
			"span held across the whole flap by the hysteresis", len(spans), len(closed))
	}

	// (4) The window clears and the source is admitted again. The attempt table
	// records only the attempts the door *admitted* (limits.go: an attempt that
	// is refused costs the source nothing but the refusal), so the budget frees
	// one slot a minute after the first admitted connect — which is the initial
	// one, not the last. Re-dialling on the poll is deliberate: a refused dial
	// does not extend the window, so the first success *is* the clearance.
	// Re-read here rather than reused from before the flap, for the reason the
	// wedged lane re-reads its own: media the node had already taken completes
	// its position inside the outage, so a baseline from before it is a
	// threshold the recovery does not have to cross.
	producedBefore, _, _, _ = h.metric(producedKey)
	stopped := time.Now()
	var admitted time.Time
	h.WaitFor(2*time.Minute, "the attempt window to clear and the next connect to be admitted",
		func() (bool, string, error) {
			if err := flapper.dial(); err != nil {
				return false, err.Error(), nil
			}
			admitted = time.Now()
			return true, "admitted", nil
		})
	t.Logf("SRT flap: the flap stopped at %s and the next connect was admitted %s later, %s after "+
		"the first admitted attempt of the run (the attempt window is one minute)",
		stopped.Format(time.RFC3339Nano), admitted.Sub(stopped), admitted.Sub(flapper.firstAdmitted))

	h.WaitFor(40*time.Second, "the channel back on real media after the attempt window cleared",
		func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, string(body), err
			}
			values := ParseMetrics(body)
			live := strings.Contains(string(body), `fluxpackr_channel_state{channel="ladder",state="LIVE"} 1`)
			return live && values[producedKey] > producedBefore,
				fmt.Sprintf("produced=%.0f->%.0f live=%t", producedBefore, values[producedKey], live), nil
		})

	// And the last word on the reasons: the whole run refused under one reason
	// and moved no restart. Read again at the end rather than trusted from the
	// reading above, because the admissions since then are the ones that could
	// have been refused for something else.
	final, err := h.metrics()
	if err != nil {
		t.Fatalf("scraping at the end of the flap lane: %v", err)
	}
	if reasons := refusalReasons(string(final)); len(reasons) != 1 || reasons[0] != "attempts" {
		t.Fatalf("by the end of the run the door had refused under %v, want attempts alone\n%s",
			reasons, final)
	}
	if restarts := ParseMetrics(final)[restartKey]; restarts != restartsBefore {
		t.Fatalf("the channel restarted %v times over the flap (was %v)", restarts, restartsBefore)
	}
	t.Logf("SRT flap: the refusal series at the end of the run was %v", refusalSeries(string(final)))
	// Before Harness.Close and not left to the cleanup it also registers: that
	// function checks that the ports this harness handed out were let go, and
	// the relay is holding one of them. A t.Cleanup would run after it.
	flapper.close()
	h.Close()
}

// TestAWedgedSRTCallerIsDroppedByThePeerIdleTimeoutBeforeAWrittenDownLossTimeout
// is the other shape, in the two arms a written-down timeout can take.
//
// A killed SRT peer is reported and bypasses `lossTimeout` entirely, so the
// only outage the written-down number could still govern is a caller that keeps
// its connection up and goes silent. This lane produces one with SIGSTOP —
// which is the honest way to do it, because a *process* that is stopped is
// exactly what an encoder wedged on a full disk or a stalled capture card is —
// and then measures which clock ended the silence.
//
// **The finding, and it is the reason the arm is written as a pair.** The
// listening side has a patience of its own: gosrt's `PeerIdleTimeout`, 5 s by
// default, reset by any packet the peer sends including a keepalive. A frozen
// process sends no keepalives, so the transport drops it at 5 s and the outage
// arrives at the channel as an ordinary *reported* disconnect. A `lossTimeout`
// written down longer than that can therefore never be reached over SRT by a
// wedged caller, and one written down shorter is reached as written. The two
// arms are on either side of that line, which is what makes this a measurement
// rather than an assertion: 10 s fills at the peer-idle timeout, 3 s fills at
// the timeout.
//
// **The schema's derived default is deliberately not one of the arms**, and
// that is itself the measurement worth carrying. A starvation fill is
// quantised by the fill tick — which runs twice per segment
// (internal/channel/fill.go), so a second on this grid — while a reported one
// is not, so a channel on the derived 2·d decides somewhere in [4 s, 5 s)
// against a transport that reports at 5 s exactly. Measured over four runs on
// 2026-09-21: 4.19, 4.30, 4.19 and 4.80 s against a report at 4.99 s. That is
// a photo finish, not a lane: the outage is the same length either way and
// which mechanism ended it is a coin the tick's phase tosses, so asserting one
// of them would be shipping a flake. srt-wedged-short.cue.tmpl's 3 s is one
// whole tick clear of it and is what this arm's control uses instead.
func TestAWedgedSRTCallerIsDroppedByThePeerIdleTimeoutBeforeAWrittenDownLossTimeout(t *testing.T) {
	t.Parallel()
	for _, arm := range []struct {
		name     string
		template string
		// lossTimeout is the channel's own, as its template writes it down.
		lossTimeout time.Duration
		// reported says whether the transport is expected to get there first.
		reported bool
	}{
		{"a written-down 5·d timeout, which the peer-idle timeout pre-empts", "srt-wedged", 10 * time.Second, true},
		{"a written-down timeout a whole tick inside it, which is reached", "srt-wedged-short", 3 * time.Second, false},
	} {
		t.Run(arm.name, func(t *testing.T) {
			t.Parallel()
			h := newHarnessWith(t, arm.template, feedChoice{coldStart: true})
			// Permissions and not predictions, for the flapping lane's reason:
			// the freeze stops the caller mid-stream and the session ends with
			// whatever the demuxer had of the last PES packet, which on this
			// shape has been nothing.
			h.expectsCounterToMove("fluxpackr_dropped_units_total",
				"the freeze stops the caller mid-stream and the session ends where it stands")
			h.expectsWarning("a transport packet on this input could not be demuxed",
				"the same half a PES packet, announced once per branch")
			h.expectsWarning("the input went away; rebinding",
				"a frozen caller sends no keepalives either, so the listening side's peer-idle "+
					"timeout closes the connection and the branch reports it: that instant is what "+
					"this lane measures")

			startSRTCallerFeed(t, h)
			waitForLive(t, h, "v1080", "a-main")

			const (
				restartKey  = `fluxpackr_channel_restarts_total{channel="ladder"}`
				producedKey = `fluxpackr_segments_produced_total{channel="ladder",track="v1080"}`
			)
			restartsBefore, _, _, _ := h.metric(restartKey)
			if body, err := h.metrics(); err == nil && strings.Contains(string(body), "fluxpackr_ingest_refusals_total") {
				t.Fatalf("the door refused something before the caller was even frozen:\n%s", body)
			}

			// The freeze. The instant is taken before the signal, so every
			// interval measured from it is at least as long as the real one.
			frozen := pauseProcess(t, h.feed)
			decided := waitForFillerDecision(t, h, frozen)
			fill := decided.Sub(frozen)
			disconnect, reported := firstNodeLineAfter(t, h, "the input went away; rebinding", frozen)

			reportedIn := time.Duration(-1)
			if reported {
				reportedIn = disconnect.Sub(frozen)
			}
			t.Logf("wedged SRT caller on a %s lossTimeout: frozen at %s, FILLER decided %s later; the "+
				"transport reported the peer gone %s after the freeze (reported=%t, gosrt's "+
				"PeerIdleTimeout is %s); the reported-disconnect path on a killed peer is ~81 ms",
				arm.lossTimeout, frozen.Format(time.RFC3339Nano), fill, reportedIn, reported,
				srtPeerIdleTimeout)

			// Whichever clock won, the fill is nowhere near the reported path a
			// killed peer takes: a frozen caller is not a closed connection and
			// nothing is reported at the instant of the freeze.
			if fill < srtReportedFillBound {
				t.Fatalf("a frozen caller reached FILLER in %s, inside the %s a *reported* "+
					"disconnect takes: the connection was not silent, it was closed",
					fill, srtReportedFillBound)
			}

			switch arm.reported {
			case true:
				// The written-down timeout is above the peer-idle timeout, so
				// it is unreachable: the transport gets there first and the
				// channel never waits the 10 s out. A reported fill is not
				// tick-quantised, so the window around it is the same second
				// of slack every reported path in this file is allowed.
				floor := srtPeerIdleTimeout - srtReportedFillBound
				ceiling := srtPeerIdleTimeout + srtReportedFillBound
				if fill < floor || fill > ceiling {
					t.Fatalf("a frozen caller on a written-down %s timeout filled after %s, outside "+
						"[%s, %s]: the claim is that gosrt's %s peer-idle timeout ends this outage "+
						"and the channel's own timeout is never reached",
						arm.lossTimeout, fill, floor, ceiling, srtPeerIdleTimeout)
				}
				if fill > arm.lossTimeout {
					t.Fatalf("a frozen caller on a written-down %s timeout filled after %s, which is "+
						"the starvation path after all", arm.lossTimeout, fill)
				}
				if !reported {
					t.Fatalf("the channel filled %s after the freeze and the node reported no "+
						"disconnect at all: on this arm the fill is supposed to be the transport's "+
						"doing\n%s", fill, processText(h.node))
				}
			case false:
				// The timeout is a whole fill tick inside the peer-idle
				// timeout, so the channel's own clock is the one that runs
				// out. A starvation fill is decided on the tick, so the
				// ceiling is the timeout plus one of those and a second of
				// slack — and that whole window still ends below the peer-idle
				// timeout, which is what the template's 3 s was chosen for.
				floor := arm.lossTimeout - srtReportedFillBound/4
				ceiling := arm.lossTimeout + srtFillTick + srtReportedFillBound
				if fill < floor || fill > ceiling {
					t.Fatalf("a frozen caller on a written-down %s timeout filled after %s, outside "+
						"[%s, %s]: inside gosrt's %s peer-idle timeout the channel's own timeout is "+
						"what ends the outage, and it is what the document asked for",
						arm.lossTimeout, fill, floor, ceiling, srtPeerIdleTimeout)
				}
				if reported && !disconnect.After(decided) {
					t.Fatalf("the node reported the peer gone %s after the freeze, at or before the "+
						"channel decided FILLER at %s: on this arm the starvation path is supposed "+
						"to win", reportedIn, fill)
				}
			}

			// The door is not involved in either arm. A silent peer is not a
			// connection attempt, so nothing is refused and no bound is
			// approached — which is the half of "what a wedged caller costs"
			// that is easy to assume and worth reading.
			body, err := h.metrics()
			if err != nil {
				t.Fatalf("scraping during the freeze: %v", err)
			}
			if strings.Contains(string(body), "fluxpackr_ingest_refusals_total") {
				t.Fatalf("the door refused something while the caller was merely silent: %v\n%s",
					refusalSeries(string(body)), body)
			}
			if restarts := ParseMetrics(body)[restartKey]; restarts != restartsBefore {
				t.Fatalf("the channel restarted %v times over a wedged caller (was %v)",
					restarts, restartsBefore)
			}

			// The recovery, and it is deliberately the one the SRT lane
			// asserts rather than a return to LIVE. Whether the resumed
			// process still has a connection depends on the arm — above the
			// peer-idle timeout it does not — so the lane thaws it, replaces
			// it if the transport had already dropped it, and asserts what is
			// true either way: the input is served again and the channel
			// produced real media *after the outage*. How quickly a
			// re-anchored channel re-reaches LIVE is the anchoring stage's
			// business (srt_live_test.go says why it is not asserted at a
			// door).
			//
			// The baseline is re-read here and not reused from before the
			// freeze, and the first run of this lane is why: the media the node
			// had already buffered completes its position during the fill, so
			// "produced has moved since before the freeze" was true 2 ms after
			// the thaw and the assertion measured nothing.
			producedAtThaw := ParseMetrics(body)[producedKey]
			thawed := resumeProcess(t, h.feed)
			onTheSameConnection := true
			h.WaitFor(40*time.Second, "the feeder serving the channel again after the thaw",
				func() (bool, string, error) {
					scrape, err := h.metrics()
					if err != nil {
						return false, string(scrape), err
					}
					if ParseMetrics(scrape)[producedKey] > producedAtThaw {
						return true, "produced", nil
					}
					if h.feed.hasExited() && onTheSameConnection {
						// The transport had already dropped it, so the thawed
						// ffmpeg wrote to a closed connection and died. A new
						// caller is the encoder's own reconnect, which is what an
						// operator's encoder would do by itself.
						onTheSameConnection = false
						startSRTCallerFeed(t, h)
					}
					return false, fmt.Sprintf("produced=%.0f->%.0f exited=%t",
						producedAtThaw, ParseMetrics(scrape)[producedKey], h.feed.hasExited()), nil
				})
			recovery := "the same connection"
			if !onTheSameConnection {
				recovery = "a reconnect, the frozen caller having already been dropped"
			}
			t.Logf("wedged SRT caller on a %s lossTimeout: thawed at %s and producing beyond the "+
				"outage's own %.0f positions %s later, on %s", arm.lossTimeout,
				thawed.Format(time.RFC3339Nano), producedAtThaw, time.Since(thawed), recovery)

			final, err := h.metrics()
			if err != nil {
				t.Fatalf("scraping after the recovery: %v", err)
			}
			if restarts := ParseMetrics(final)[restartKey]; restarts != restartsBefore {
				t.Fatalf("the channel restarted %v times over a wedged caller and its recovery (was %v)",
					restarts, restartsBefore)
			}
			t.Logf("wedged SRT caller on a %s lossTimeout: the refusal series at the end of the run was %v",
				arm.lossTimeout, refusalSeries(string(final)))
			h.Close()
		})
	}
}

// waitForFillerDecision is the instant the channel itself decided to fill,
// taken from the `state.change` record's own `changed` field and no earlier
// than `since`.
//
// It is not waitForFillerState, and the difference is the whole of what these
// lanes measure. That helper returns the `filler.opened` record, whose instant
// is the *span's* — a span begins at a grid position, so a cut 68 ms after the
// channel went LIVE opens a span 1.7 s later and a lane reading it would
// conclude the report had taken 1.7 s (measured, on this lane's first run).
// The decision is what the report drives, it is recorded to the microsecond,
// and it is what "the fill opens on the report rather than on the timeout" is
// a claim about.
//
// The metric is still the gate, because it is the readiness signal the rest of
// this suite waits on; the record is read inside the same poll so that a state
// observed before its line reached this process's buffer is waited out rather
// than missed.
func waitForFillerDecision(t *testing.T, h *Harness, since time.Time) time.Time {
	t.Helper()
	var decided time.Time
	h.WaitFor(30*time.Second, "the channel's own FILLER decision after the outage began",
		func() (bool, string, error) {
			body, err := h.metrics()
			if err != nil {
				return false, string(body), err
			}
			if !strings.Contains(string(body), `fluxpackr_channel_state{channel="ladder",state="FILLER"} 1`) {
				return false, "state not yet FILLER", nil
			}
			for _, record := range recordsOfType(timelineRecords(t, h), "state.change") {
				if state, _ := record.Payload["state"].(string); state != "FILLER" {
					continue
				}
				if changed := payloadInstant(t, record, "changed"); !changed.Before(since) {
					decided = changed
					return true, "decided", nil
				}
			}
			return false, "FILLER reported with no state.change record after the outage began", nil
		})
	return decided
}

// startSRTCallerFeed is startSRTFeed for the templates in this file: ffmpeg as
// an SRT caller dialling the door the node has just bound.
//
// It is a second copy of that function rather than a call to it because the
// door here carries no pre-shared key (the templates say why), and presenting
// one to a door that has none is a handshake that fails in the least
// diagnosable way there is. Everything else is the original's, including the
// wait on the node's own line naming the address its door took, which is proof
// the socket exists rather than the two seconds a person would allow.
func startSRTCallerFeed(t *testing.T, h *Harness) time.Time {
	t.Helper()
	h.WaitFor(15*time.Second, "the node's srt door to name the address it bound",
		func() (bool, string, error) {
			log := processText(h.node)
			return strings.Contains(log, fmt.Sprintf("srt=127.0.0.1:%d", h.ports.SRT)), log, nil
		})
	h.feed = startProcess(t, "ffmpeg srt-caller", "ffmpeg", h.srtFeedArgs(
		fmt.Sprintf("srt://127.0.0.1:%d?mode=caller&latency=120000&streamid=%s",
			h.ports.SRT, srtLossStreamID))...)
	h.WaitFor(30*time.Second, "srt feed progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
	return time.Now()
}

// pauseProcess freezes a feeder where it stands, and it is the only way to
// produce the outage the wedged lane is about: a connection that is still bound
// and still silent. Killing the process closes the connection, which is the
// other lane's shape entirely.
//
// The whole group is signalled, for the reason stopProcess signals it: a feeder
// may be a shell or a `go run` with the real program underneath, and a signal
// to the leader alone would stop the wrong half. The instant is taken before
// the signal so that every interval measured from it is at least as long as the
// real one.
func pauseProcess(t *testing.T, p *Process) time.Time {
	t.Helper()
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		t.Fatal("there is no feeder to freeze")
	}
	at := time.Now()
	signalGroup(p, syscall.SIGSTOP)
	return at
}

// resumeProcess thaws what pauseProcess froze. A feeder left stopped would
// survive its own t.Cleanup: SIGINT does not run in a stopped process, so
// stopProcess would wait out its three seconds and SIGKILL it, and the run
// would pay that per lane.
func resumeProcess(t *testing.T, p *Process) time.Time {
	t.Helper()
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		t.Fatal("there is no feeder to thaw")
	}
	at := time.Now()
	signalGroup(p, syscall.SIGCONT)
	return at
}

// srtLossLogInstant lifts the timestamp off any node log line. The node logs UTC
// with millisecond precision (`logging: utc: true` in every template), which is
// the same shape timelineLine reads and the same resolution — so an interval
// measured between a log line and a timeline record is measured in one clock.
var srtLossLogInstant = regexp.MustCompile(`^time=(\S+) `)

// firstNodeLineAfter is when the node first logged a line carrying match at or
// after `since`, and whether it ever did.
//
// The `since` bound is not decoration. Every lane here cuts more than once —
// the flap does it sixteen times, the wedged lane's recovery does it again —
// and a search from the top of the log would answer with the first cut's line
// for every later measurement, which is a green assertion about the wrong
// instant.
func firstNodeLineAfter(t *testing.T, h *Harness, match string, since time.Time) (time.Time, bool) {
	t.Helper()
	for _, line := range strings.Split(processText(h.node), "\n") {
		if !strings.Contains(line, match) {
			continue
		}
		fields := srtLossLogInstant.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if fields == nil {
			t.Fatalf("a node log line carries no timestamp:\n%s", line)
		}
		at, err := time.Parse("2006-01-02T15:04:05.999Z", fields[1])
		if err != nil {
			t.Fatalf("a node log line's timestamp %q did not parse: %v", fields[1], err)
		}
		// Truncated to the logged millisecond, so a line logged inside the same
		// millisecond as the signal counts as after it.
		if !at.Before(since.Truncate(time.Millisecond)) {
			return at, true
		}
	}
	return time.Time{}, false
}

// refusalSeries is every refusal series in a scrape, sorted, for the record.
// The lanes log this rather than only asserting on it: which reasons a door
// refused under is the diagnosis the runbook asks an operator to read first,
// and a lane that asserted the reason and threw the counts away would leave the
// next reader re-running it to see them.
func refusalSeries(body string) []string {
	var series []string
	for name, value := range ParseMetrics([]byte(body)) {
		if strings.HasPrefix(name, "fluxpackr_ingest_refusals_total{") {
			series = append(series, fmt.Sprintf("%s = %v", name, value))
		}
	}
	sort.Strings(series)
	return series
}

// refusalReasons is the distinct reason labels in a scrape's refusal series.
var refusalReason = regexp.MustCompile(`fluxpackr_ingest_refusals_total\{[^}]*reason="([^"]+)"`)

func refusalReasons(body string) []string {
	seen := map[string]bool{}
	for name := range ParseMetrics([]byte(body)) {
		if fields := refusalReason.FindStringSubmatch(name); fields != nil {
			seen[fields[1]] = true
		}
	}
	reasons := make([]string, 0, len(seen))
	for reason := range seen {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	return reasons
}

// srtFlapper is the flapping lane's feed path: one long-lived ffmpeg paces a
// committed capture at a UDP socket this process owns, and this relays each
// datagram onto an SRT connection it can drop and re-dial per cycle.
//
// The split is what makes the flap a *connection* flapping rather than an
// encoder restarting. ffmpeg replays `capture.ts` with `-c copy`, so the
// timestamps are continuous across every cycle and the channel's anchor
// survives the whole flap; the SRT connection is this process's, so a cut is
// one `Close` and a return is one `Dial` — which is also what makes the
// attempt accounting exact, since every attempt the door sees is one this type
// counted.
type srtFlapper struct {
	h        *Harness
	source   *net.UDPConn
	address  string
	datagram []byte

	closeOnce sync.Once

	mu   sync.Mutex
	conn srt.Conn

	// attempts, admitted and refused are this side's own count of what it
	// asked the door for, held against the door's counter.
	attempts, admitted, refused int

	// firstAdmitted is when the door first admitted this source, which is the
	// instant the attempt window is measured from: limits.go records only
	// admitted attempts, so the budget frees its first slot one minute after
	// this and not one minute after the last dial.
	firstAdmitted time.Time
}

// newSRTFlapper takes the reserved input port for its own use, starts the
// replay, and starts relaying. It does not connect: the first dial is the
// lane's own, so that the initial connect is counted like every other.
//
// The UDP port is the harness's `Hi`, adopted from the reservation rather than
// bound: the reservation has held it since the kernel picked it, and taking the
// socket means there is no window in which the number is free for another
// harness's `:0` to be handed (#58). This template names no UDP input, so the
// node never wanted it.
func newSRTFlapper(t *testing.T, h *Harness) *srtFlapper {
	t.Helper()
	h.WaitFor(15*time.Second, "the node's srt door to name the address it bound",
		func() (bool, string, error) {
			log := processText(h.node)
			return strings.Contains(log, fmt.Sprintf("srt=127.0.0.1:%d", h.ports.SRT)), log, nil
		})

	source := h.reservation.takeUDP(h.ports.Hi)
	if source == nil {
		t.Fatalf("the reservation no longer holds UDP port %d for the relay to read on", h.ports.Hi)
	}
	f := &srtFlapper{
		h:        h,
		source:   source,
		address:  fmt.Sprintf("127.0.0.1:%d", h.ports.SRT),
		datagram: make([]byte, 2048),
	}
	t.Cleanup(f.close)

	// `-c copy` and not an encode, for startSRTIdentityFeed's reason turned to
	// this lane's purpose: a re-encode would make every cycle's media different
	// and would spend a core per flap on a box already running four harnesses.
	h.feed = startProcess(t, "ffmpeg udp replay", "ffmpeg",
		"-hide_banner", "-loglevel", "error", "-re", "-stream_loop", "-1",
		"-i", filepath.Join("..", "channel", "testdata", "capture.ts"),
		"-map", "0", "-c", "copy", "-f", "mpegts",
		fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", h.ports.Hi),
		"-progress", "pipe:1", "-nostats")
	h.WaitFor(20*time.Second, "the replay feed's progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
	go f.relay()
	return f
}

// relay forwards each datagram onto the connection, if there is one. A datagram
// that arrives while the connection is cut is dropped on the floor, which is
// what a real encoder's would be: the encoder does not stop producing because
// its uplink is down.
//
// One datagram is one SRT message, 1316 bytes — seven transport packets, which
// is the payload internal/ingest's packets() takes unchanged and what every
// other feeder in this suite sends.
func (f *srtFlapper) relay() {
	for {
		n, err := f.source.Read(f.datagram)
		if err != nil {
			return
		}
		f.mu.Lock()
		if f.conn != nil {
			if _, err := f.conn.Write(f.datagram[:n]); err != nil {
				// The far side went away without this side asking. The next
				// dial re-establishes; dropping the handle here is what stops
				// the relay writing into a dead connection once a datagram.
				_ = f.conn.Close()
				f.conn = nil
			}
		}
		f.mu.Unlock()
	}
}

// connect is the first dial, and it fails the lane rather than returning: a
// door that refuses the very first connect has nothing for the rest of the lane
// to measure.
func (f *srtFlapper) connect(t *testing.T) {
	t.Helper()
	if err := f.dial(); err != nil {
		t.Fatalf("the door refused this lane's first connect: %v", err)
	}
}

// dial makes one connection attempt and records what the door did with it.
//
// A rejection is what gosrt reports as "connection rejected", which is the same
// classification the hostile lane makes and for the same reason: a dial that
// failed locally or never completed is not one of the door's refusals and must
// not be counted as one.
func (f *srtFlapper) dial() error {
	config := srt.DefaultConfig()
	config.StreamId = srtLossStreamID
	config.ConnectionTimeout = 3 * time.Second
	conn, err := srt.Dial("srt", f.address, config)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	if err != nil {
		f.refused++
		return err
	}
	f.admitted++
	if f.firstAdmitted.IsZero() {
		f.firstAdmitted = time.Now()
	}
	if f.conn != nil {
		_ = f.conn.Close()
	}
	f.conn = conn
	return nil
}

// disconnect cuts the connection and returns the instant it did, taken before
// the close so that an interval measured from it is never flattered.
func (f *srtFlapper) disconnect() time.Time {
	at := time.Now()
	f.mu.Lock()
	conn := f.conn
	f.conn = nil
	f.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
	return at
}

// close ends the relay and gives the port back. The lane calls it before
// Harness.Close, because that function checks that the ports this harness
// handed out were let go and the relay is holding one of them; the t.Cleanup is
// the net under a lane that fails before it gets there, which is why this is
// idempotent.
func (f *srtFlapper) close() {
	f.closeOnce.Do(func() {
		f.disconnect()
		_ = f.source.Close()
	})
}
