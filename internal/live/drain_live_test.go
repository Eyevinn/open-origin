//go:build live

package live

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file is NFR-13, and the live suite is the only lane it can be asserted
// in: a graceful drain is a property of a process that received a signal, and
// `make check` starts no process. Everything below therefore runs the shipped
// binary, signals it the way an orchestrator does, and reads the answers off
// the two listeners and the process's own exit status.
//
// The requirement has an *order* in it — fail readiness first, so a load
// balancer stops sending work before the process stops taking it — and an
// ordering claim is the easiest kind of assertion to write so that it passes
// for the wrong reason. Two things make the order here real rather than
// incidental:
//
//   - The scenario holds a delivery request open, so the window it observes is
//     not a race it has to win. supervise.drain runs four phases — delivery,
//     then the channels, then CloseIngest, then the control plane — so for as
//     long as a segment response is unfinished the control listener is still
//     answering, and it goes on answering through the channel stop after that.
//     That is what gives
//     /readyz a window to be read in at all. A drain with nothing in flight is
//     over in five milliseconds, and a poll against that is not an observation
//     of an order, it is a race against a node that has gone.
//
//   - It insists /readyz says *draining*, not merely that it says 503.
//     supervise.drain stops the channels a moment after it flips readiness, and
//     a node with no channel on the grid answers 503 by itself. Moving the
//     readiness flip to after the listener shutdown was run as a mutation, and
//     what came back was this:
//
//     503 not ready: policy "node": no admitted channel is on the grid (ladder is STOPPED)
//
//     Every second of the drain, in good faith, for the wrong reason. A
//     scenario that accepted any 503 would have called that a pass.

// drainDeadline must match hack/live/drain.cue.tmpl's listeners.drainTimeout.
// It is deliberately not the schema's own 30s default; requireConfiguredDrainDeadline
// reads the running node's effective configuration back and fails if either
// half of that claim stops being true.
const drainDeadline = 6 * time.Second

// schemaDrainDefault is defaults.cue's drainTimeout. Named here so the
// non-default claim is asserted against the value it is a claim about, rather
// than left to a reader to remember.
const schemaDrainDefault = 30 * time.Second

// heldFetchFloor is a sanity bar on the reference segment: a "segment" of a few
// hundred bytes would mean this scenario is measuring an error page rather than
// media. It no longer guarantees the hold. holdFetch caps the pipeline at 43 to
// 45 requests (originReadBuffer), so a segment at the floor asks for about
// 2.9 MB, no more than the 2.8 MB Mac loopback buffers absorbed in
// docs/internal/archive/m2-operability-verification.md. The smallest segment the
// matrix serves today (cmafposter, about 275 KB) asks for some 12 MB, clear of it.
const heldFetchFloor = 64 << 10

// heldQuiet is how long the delivery counter must stand still before the origin
// is taken to be blocked mid-response rather than merely between responses.
// It is an observation and not a wait: a counter that has moved and then stops
// moving is the product saying it has stopped finishing requests.
const heldQuiet = 200 * time.Millisecond

// heldStillDraining is how long after the signal the scenario insists the node
// is *still* draining. It is the anti-vacuity check, and it is the reason the
// happy path cannot pass for the wrong reason: a drain with nothing in flight
// finishes in single-digit milliseconds — measured at 5.2ms on this repository
// — so a node still up, still answering, and still refusing new connections a
// second later is a node whose shutdown is genuinely waiting on a delivery
// response. Two hundred times the margin, rather than a race to win.
const heldStillDraining = time.Second

// drainStoppedAtOnce is the floor TestADrainCompletesTheSegmentItWasWriting
// holds its channels phase above: a floor against a channel that waited for a
// boundary it was already standing on, or for nothing at all.
//
// **It has been half a segment duration, then a tenth of a second, and is half a
// segment duration again, and the number is a consequence of the instrument the
// lane lands with rather than an opinion about drains.** It was half a segment
// until #183, on the reading that a signal sent just after the live edge turns
// leaves the channel nearly a whole position to finish. The landing was right and
// the inference was not: the playlist edge is two lags in front of the packager
// (#192), the signal landed anywhere in the first three quarters of a position,
// and the lane failed four runs in ten measuring a drain that completed the
// position every time. So #183 dropped it to a hundred milliseconds — twenty
// times the 5.2 ms a drain with nothing in flight takes — which is all a lane
// with an uncontrolled landing can honestly claim.
//
// #192 gave the lane a controlled landing instead
// (requireThePackagerJustClosedAPosition), and with it the strong floor is
// reachable again with room to spare. Ten consecutive runs at this tip measured
// the channels phase at **2.416–2.436 s** — a spread of 20 ms, against the 464 ms
// to 1.063 s the same ten-run sweep gave off the playlist edge — so a floor of
// one second sits 1.4 s below the shortest of them. It is a real assertion now:
// a drain that skipped the wait, or landed the signal on a boundary it had
// already crossed, cannot clear it.
const drainStoppedAtOnce = ladderSegmentDuration / 2

// TestASIGTERMDrainFailsReadinessBeforeItFinishesAnInFlightSegment is NFR-13's
// happy path, asserted in the order the requirement states it.
func TestASIGTERMDrainFailsReadinessBeforeItFinishesAnInFlightSegment(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "drain")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	requireConfiguredDrainDeadline(t, h)

	segment := settledSegment(t, h, "v1080")
	reference := referenceBytes(t, h, segment)

	baseline, _, err := mediaRequestsServed(h)
	if err != nil {
		t.Fatalf("reading the delivery counter: %v", err)
	}
	held := holdSegmentFetch(t, h, segment, reference)
	defer held.Close()
	opening := held.readSome(t, 1)
	blocked := requireTheOriginIsBlocked(t, h, baseline)

	signalled := time.Now()
	if err := h.node.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signalling the node: %v", err)
	}

	// (1) Readiness fails, and fails *while the delivery request is still
	// unfinished*. Both halves are the assertion: a drain that failed readiness
	// only after the last response had gone out would have told the load
	// balancer nothing it could act on.
	readinessAt := requireDrainingReadiness(t, h, signalled)

	// (2) The listener stops accepting. This is a second observation and not a
	// restatement of the first: readiness is advice to a load balancer, and
	// what actually stops new sessions is the listener closing.
	refusedAt := requireThePublicListenerStoppedAccepting(t, h, signalled)
	if refusedAt < readinessAt {
		t.Errorf("the public listener stopped accepting after %s but readiness only failed after %s; "+
			"NFR-13 fails readiness first so a load balancer can act before connections are refused",
			refusedAt, readinessAt)
	}

	// (3) The node is still here, still draining, a full second later. This is
	// what makes (1) and (2) claims about a drain that waited for something,
	// rather than about polls that outran a node exiting in milliseconds.
	requireStillDraining(t, h, signalled)

	// (4) The responses that were under way finish, and finish whole. Byte
	// identity against a reference fetch of the same position is what makes
	// "completes successfully" mean more than "did not return an error".
	whole := held.finish(t, opening, reference)

	// (5) The process exits, inside the deadline, and says which of NFR-13's two
	// outcomes it had.
	elapsed := requireExit(t, h, signalled, drainDeadline+5*time.Second)
	if elapsed > drainDeadline {
		t.Errorf("the node took %s to exit, past its configured drainTimeout of %s", elapsed, drainDeadline)
	}
	if err := h.node.exitStatus(); err != nil {
		t.Errorf("a completed drain exited %v; a clean shutdown is not a failed run", err)
	}
	log := processText(h.node)
	if !strings.Contains(log, "msg=drained") {
		t.Errorf("the node never logged the finished outcome\n%s", log)
	}

	// (6) The channels stopped *after* delivery had drained, which is the whole
	// of what #45 reordered. The held response is not released until step (4),
	// which requireStillDraining puts a full second after the signal, so a
	// channel stop inside half of that is a channel stopped before delivery
	// finished — the pre-#45 order, in which the deadline was never spent on
	// anything the requirement asks for.
	stoppedAfter := logInstant(t, log, channelStoppedEvent).Sub(logInstant(t, log, drainBegunLine))
	if floor := heldStillDraining / 2; stoppedAfter < floor {
		t.Errorf("the channels stopped %s into the drain, inside the %s floor: they are phase two of "+
			"four and delivery had not finished (NFR-13, #45)\n%s", stoppedAfter, floor, log)
	}
	if strings.Contains(log, "drain deadline expired") {
		t.Errorf("a drain that finished logged the overrun outcome as well; NFR-13's two outcomes are logged apart\n%s", log)
	}

	h.persistReport("drain-ordering", map[string]any{
		"drainTimeout":         drainDeadline.String(),
		"segment":              segment,
		"segmentBytes":         len(reference),
		"pipelinedRequests":    held.requests,
		"servedBeforeBlocking": blocked - baseline,
		"responsesServedWhole": whole,
		"readinessFailedAt":    readinessAt.String(),
		"connectionsRefusedAt": refusedAt.String(),
		"exitedAfter":          elapsed.String(),
		"signalledAt":          signalled.UTC(),
	})
}

// TestADrainThatOverrunsItsDeadlineSaysSoAndStillExitsZero is the other
// outcome, and the reason NFR-13 asks for a deadline at all.
//
// A supervisor reads two things when a process goes away: how long it took, and
// what it exited with. An overrun that exited non-zero would make every busy
// shutdown indistinguishable from a crash — restart backoff, alert, page — for
// a process that did exactly what it was asked. So the overrun is a log line
// and nothing else, and that is what this asserts: the distinct line is there,
// and the status is still zero.
func TestADrainThatOverrunsItsDeadlineSaysSoAndStillExitsZero(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "drain")
	h.expectsWarning("drain deadline expired",
		"the distinct line is what this lane asserts is there: an overrun is a log line and nothing else")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	requireConfiguredDrainDeadline(t, h)

	held := holdControlRequest(t, h)
	defer held.Close()

	signalled := time.Now()
	if err := h.node.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signalling the node: %v", err)
	}

	elapsed := requireExit(t, h, signalled, drainDeadline+10*time.Second)
	if elapsed < drainDeadline {
		t.Fatalf("the node exited after %s, inside its %s deadline; nothing overran and this scenario "+
			"is not measuring the overrun path", elapsed, drainDeadline)
	}
	if err := h.node.exitStatus(); err != nil {
		t.Errorf("an overrunning drain exited %v; a busy shutdown must not look like a crash to a supervisor (NFR-13)", err)
	}

	log := processText(h.node)
	// The phase is asserted with the message rather than beside it. With three
	// phases able to spend one deadline, "the drain ran out of time" on its own
	// sends an operator to lengthen a deadline that was not the problem (#50) —
	// and this scenario is the only one that knows which phase it held open.
	if !strings.Contains(log, `msg="drain deadline expired" phase=control`) {
		t.Errorf("the overrun was not logged as its own outcome, naming the phase that spent the "+
			"deadline; a process that exits the same way in both cases has told an operator nothing, "+
			"and one that will not say which of three phases overran has told them nearly as little "+
			"(NFR-13)\n%s", log)
	}
	if strings.Contains(log, "msg=drained") {
		t.Errorf("an overrunning drain also logged the finished outcome\n%s", log)
	}

	// The channels stopped at their own boundary rather than at the deadline, and
	// that is the assertion that pins the control phase *as* the last one. Nothing
	// is in flight on the delivery side here, so a correctly ordered drain reaches the
	// channel stop as soon as the position each track is writing is finished —
	// one segment duration at the most (#52) — and only then blocks on the held
	// control request. Drain the control plane before the channels — the naive
	// reordering #45 warns about, which would leave the interesting part of a
	// drain unobservable — and the channels do not stop until the deadline
	// expires, six seconds later. The ceiling separates those two answers and is
	// deliberately generous about the first.
	stoppedAfter := logInstant(t, log, channelStoppedEvent).Sub(logInstant(t, log, drainBegunLine))
	if ceiling := drainDeadline - ladderSegmentDuration; stoppedAfter > ceiling {
		t.Errorf("the channels stopped %s into the drain, past the %s ceiling, so something ahead of "+
			"them held the deadline: the control plane is drained last, after the channels, so that a "+
			"draining node can be watched while they stop (NFR-13, MON-14)\n%s", stoppedAfter, ceiling, log)
	}

	h.persistReport("drain-overrun", map[string]any{
		"drainTimeout": drainDeadline.String(),
		"exitedAfter":  elapsed.String(),
		"phase":        "control",
	})
}

// holdControlRequest opens a request the drain has to wait for and can never
// finish, by leaving a declared request body unsent.
//
// It is on the control listener and blocked on a *read*, and both halves are
// deliberate.
//
// A read, because the delivery-side hold this file's happy path uses does not
// survive six seconds. Holding a response open means leaving a socket's receive
// window at zero, and a connection parked that way is released by the operating
// system, not by the test: measured on macOS, three runs of an earlier version
// of this scenario released at 4.81s, 4.75s and never, against a six-second
// deadline. A server blocked reading a body that will not arrive depends on no
// timer at all.
//
// The control listener, because it is the last of the drain's four phases, so
// a request held there overruns the deadline without also holding the delivery
// port open or delaying the channel stop -- which keeps this scenario about the
// deadline and nothing else, and makes the phase the overrun is attributed to a
// known answer rather than a race. NFR-13's overrun outcome is a property of the
// drain, not of one listener: what it promises is that a node which ran out of
// time says so distinctly and still exits zero.
//
// Expect: 100-continue is what makes the hold observable rather than assumed.
// net/http sends the interim response when the handler first reads the body, so
// receiving it is the server saying "your request is being served" -- and a
// request being served is a connection Shutdown must wait for. Without it the
// signal could land before the request line had been read, and a connection
// that is merely open is one Shutdown closes immediately.
type heldControlRequest struct{ conn net.Conn }

func holdControlRequest(t *testing.T, h *Harness) *heldControlRequest {
	t.Helper()

	addr := fmt.Sprintf("127.0.0.1:%d", h.ports.Control)
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dialling the control listener: %v", err)
	}

	// The dry run reads its document and changes nothing, which is what makes it
	// the honest endpoint to be slow at: an operator's client that stalled
	// mid-upload leaves no trace beyond the drain it delayed.
	request := "POST /api/config/validate HTTP/1.1\r\n" +
		"Host: " + addr + "\r\n" +
		"Content-Type: text/plain\r\n" +
		"Content-Length: 64\r\n" +
		"Expect: 100-continue\r\n\r\n"
	if _, err := io.WriteString(conn, request); err != nil {
		_ = conn.Close()
		t.Fatalf("writing the held control request: %v", err)
	}

	if err := conn.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		_ = conn.Close()
		t.Fatalf("setting a deadline on the held control request: %v", err)
	}
	line, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil {
		_ = conn.Close()
		t.Fatalf("waiting for the handler to start reading the held request: %v", err)
	}
	if !strings.Contains(line, "100 Continue") {
		_ = conn.Close()
		t.Fatalf("the control listener answered %q rather than 100 Continue, so nothing is holding the drain open", line)
	}
	return &heldControlRequest{conn: conn}
}

func (h *heldControlRequest) Close() { _ = h.conn.Close() }

// TestADrainCompletesTheSegmentItWasWriting is NFR-13's second half — "complete
// in-flight LL chunks" — and it is the inversion of the pin this file used to
// carry.
//
// What stood here was TestADrainClosesTheSegmentItWasWritingShortRatherThanCompletingIt,
// a scenario that recorded a finding rather than a property: stopping a channel
// cancelled it, `channel.Sink.consume` returned on `<-ctx.Done()`, and
// `closeGeneration` concluded every open position by concealment — wherever in
// the drain the stop landed. #45 reordered the drain's phases and left
// that standing, because what concludes the position is not *when* the channel
// is stopped but *how*. #52 built the graceful stop the pin asked for, so the
// finding is gone and this asserts the property in its place.
//
// The concealment row is the whole assertion, and it is a statement about the
// published duration rather than a proxy for one: internal/hls reads a position's
// `segment.concealed` row for its EXTINF (#70), so a drained channel whose last
// position carries no such row is one whose last position is listed at the grid's
// full segment duration. Under the channel's default policy — `pad` since #89 — a
// concealed position is padded to its boundary and still listed at full duration,
// which is exactly why the row and not the duration is what separates a position
// that was *completed* from one that was covered over.
//
// The second assertion is the wait itself, and it is what says the channel
// actually finished the position rather than merely suppressing the row. The
// signal is sent just after the live edge turns over, which lands it inside a
// position the channel is still writing — but not, as this file claimed until
// #183, at the *top* of one: the edge is read off the playlist, and the
// playlist lists a position some way into it. What is left to wait for is
// therefore a fraction of a segment rather than all of one, and the fraction
// varies; the numbers are at the assertion. So what the phase excludes is an
// instant stop — a cancellation, a sink that returned on the request — and not
// a short one. A channel that could not reach a boundary at all would produce a
// phase of six seconds, which is the ceiling's to catch.
//
// The position number itself is deliberately not asserted, because nothing the
// lane can read after the process exits carries it: the public listener is
// drained *first*, so no playlist can be fetched once the channels stop; the
// timeline's `interval.closed` row carries an instant and not a position; and
// this fixture configures no spill directory, so there is no pack to open. What
// survives the process is the log and the clock, and between them they say the
// channel spent a segment duration finishing a position and concealed nothing
// doing it.
func TestADrainCompletesTheSegmentItWasWriting(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "drain")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")

	// A settled position behind the live edge is the channel saying it is
	// producing whole segments on the grid. It is what keeps the assertions
	// below from passing for the wrong reason: a node with nothing in flight
	// has no in-flight segment to complete.
	settled := settledSegment(t, h, "v1080")
	edge := requireThePackagerJustClosedAPosition(t, h, "v1080")

	signalled := time.Now()
	if err := h.node.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signalling the node: %v", err)
	}
	elapsed := requireExit(t, h, signalled, drainDeadline+5*time.Second)
	if err := h.node.exitStatus(); err != nil {
		t.Errorf("a completed drain exited %v; a clean shutdown is not a failed run", err)
	}

	log := processText(h.node)
	shutdown := strings.Index(log, `msg="shutting down"`)
	if shutdown < 0 {
		t.Fatalf("the node never logged the signal it was sent\n%s", log)
	}
	drained := strings.Index(log, "msg=drained")
	if drained < 0 {
		t.Fatalf("the node never logged a finished drain\n%s", log)
	}
	if drained < shutdown {
		t.Fatalf("the node logged a finished drain before the signal that began it\n%s", log)
	}

	// The timeline event goes through the package's own codec on its way to the
	// log, so this matches the bytes an external timeline adapter would store —
	// the escaping is the text handler's, not this test's invention. Matched by
	// kind and not by policy, because which policy covers a shortfall is the
	// channel's configuration and has moved once already (#89): what this
	// asserts is that nothing was short in the first place.
	const concealedRow = `type=segment.concealed`
	if strings.Contains(log[shutdown:drained], concealedRow) {
		t.Errorf("a position was concealed while the channel was being drained. NFR-13 asks a stopping "+
			"channel to complete the segment it is writing, and a concealed position is one that was "+
			"concluded short of its boundary and covered over — which is what hub.Channel.Stop's "+
			"cancellation used to do to whatever position the drain landed in (#45, #52)\n%s", log)
	}

	// The channels are phase two of four, and they now wait for the position in
	// flight — for what is left of it, which is the correction #183 made here.
	//
	// **The landing was the loose end, and #192 is where it stopped being one.**
	// The grid is not what the channel is waiting for: a packager opens a
	// position when that position's first unit arrives, which on this fixture
	// trails the wall clock by 242–880 ms, and the playlist listed it a further
	// 0.12–1.23 s after that. So a signal sent off the *playlist* edge landed
	// anywhere in the first three quarters of the position and the remainder was
	// anywhere between half a second and a whole one — sixteen runs at eec96a2:
	// 0.52, 0.52, 0.54, 0.57, 0.61, 0.77, 0.83, 1.24, 1.25, 1.26, 1.53, 1.58,
	// 1.87, 1.87, 1.88, 1.92 s, four of the first ten under a half-segment floor,
	// every one of them a position the channel completed.
	//
	// The signal now lands off the packager's own completion counter instead, so
	// the remainder is a whole position rather than a draw from it. Ten runs at
	// this tip: 2.416, 2.418, 2.422, 2.422, 2.425, 2.427, 2.427, 2.431, 2.435,
	// 2.436 s.
	//
	// The concealment assertion above is what says nothing was concluded short.
	// This one is the anti-vacuity check under it, and what it has to exclude is
	// a stop that finished *nothing* — a cancellation, or a sink that returned on
	// the request, which is 5.2 ms on this repository — and, now that the landing
	// is controlled, also a stop that only looked like a wait because the signal
	// arrived on a boundary the channel had already crossed.
	stoppedAfter := logInstant(t, log, channelStoppedEvent).Sub(logInstant(t, log, drainBegunLine))
	if stoppedAfter < drainStoppedAtOnce {
		t.Errorf("the channels stopped %s into the drain, inside the %s floor. The signal was sent "+
			"within %s of v1080 completing its %gth position, so the next one was open and barely "+
			"begun and a channel that finished it waited out most of a %s — this one did not, and "+
			"suppressing the concealment row is not the same as completing the segment (NFR-13)\n%s",
			stoppedAfter, drainStoppedAtOnce, landingBound, edge, ladderSegmentDuration, log)
	}
	if ceiling := 2 * ladderSegmentDuration; stoppedAfter > ceiling {
		t.Errorf("the channels took %s to stop, past the %s ceiling: a graceful stop waits for the "+
			"position it is writing and no longer, and anything near the %s deadline is a channel that "+
			"never reached a boundary and was cancelled instead (NFR-13)\n%s",
			stoppedAfter, ceiling, drainDeadline, log)
	}
	if strings.Contains(log, "drain deadline expired") {
		t.Errorf("a drain that finished logged the overrun outcome as well; NFR-13's two outcomes "+
			"are logged apart\n%s", log)
	}

	h.persistReport("drain-completes-in-flight-segment", map[string]any{
		"drainTimeout":        drainDeadline.String(),
		"settledSegment":      settled,
		"positionsAtSignal":   edge,
		"segmentDuration":     ladderSegmentDuration.String(),
		"channelsPhase":       stoppedAfter.String(),
		"exitedAfter":         elapsed.String(),
		"concealedWhileDrain": false,
	})
}

// drainBegunLine and channelStoppedEvent are the two log lines the phase
// ordering is read off. The first is supervise.drain's own; the second is the
// timeline event a channel publishes when it is stopped, which is the only
// thing either listener's drain cannot fake.
const (
	drainBegunLine      = `msg="readiness failing; draining"`
	channelStoppedEvent = `\"reason\":\"channel-stopped\"`
)

// logInstant reports when the node logged the first line carrying marker.
//
// It reads the node's own clock rather than the test's, because both endpoints
// of the interval being measured are the node's: a duration built from one of
// each would be measuring the round trip as well as the drain.
func logInstant(t *testing.T, log, marker string) time.Time {
	t.Helper()

	for line := range strings.SplitSeq(log, "\n") {
		if !strings.Contains(line, marker) {
			continue
		}
		stamp, found := strings.CutPrefix(line, "time=")
		if !found {
			t.Fatalf("the line carrying %s does not begin with a timestamp: %q", marker, line)
		}
		stamp, _, _ = strings.Cut(stamp, " ")
		at, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			t.Fatalf("parsing the timestamp on the line carrying %s: %v (%q)", marker, err, line)
		}
		return at
	}
	t.Fatalf("the node never logged %s\n%s", marker, log)
	return time.Time{}
}

// requireConfiguredDrainDeadline reads the deadline back off the running node
// and holds it to two claims: it is what this file signals against, and it is
// not the schema default. The second is what makes the scenario a test of the
// configuration path rather than of a constant that happens to agree with it.
func requireConfiguredDrainDeadline(t *testing.T, h *Harness) {
	t.Helper()

	configured := effectiveDrainTimeout(t, h)
	if configured == schemaDrainDefault {
		t.Fatalf("the node is running the schema default of %s, so this scenario would prove the "+
			"default rather than that the drain reads a configured deadline; hack/live/drain.cue.tmpl "+
			"has lost its drainTimeout", schemaDrainDefault)
	}
	if configured != drainDeadline {
		t.Fatalf("the node is running drainTimeout %s but this scenario asserts against %s; "+
			"hack/live/drain.cue.tmpl and drainDeadline have drifted apart", configured, drainDeadline)
	}
}

// effectiveDrainTimeout reads listeners.drainTimeout back off the running node,
// so a scenario signals against the deadline the node actually runs rather than
// the one its template is believed to carry.
func effectiveDrainTimeout(t *testing.T, h *Harness) time.Duration {
	t.Helper()

	body, status, err := h.get(h.control, h.controlBase+"/api/config")
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET /api/config: status=%d err=%v\n%s", status, err, body)
	}
	var response struct {
		Effective struct {
			Listeners struct {
				DrainTimeout string `json:"drainTimeout"`
			} `json:"listeners"`
		} `json:"effective"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatalf("parsing /api/config: %v\n%s", err, body)
	}

	configured, err := time.ParseDuration(response.Effective.Listeners.DrainTimeout)
	if err != nil {
		t.Fatalf("the node reports drainTimeout %q, which is not a duration: %v",
			response.Effective.Listeners.DrainTimeout, err)
	}
	return configured
}

// settledSegment names a position the channel has finished writing: the one
// before the live edge. The edge itself is still being appended to, and a
// reference fetch of it would block until it completed, which would measure the
// segment duration rather than the drain.
func settledSegment(t *testing.T, h *Harness, track string) string {
	t.Helper()

	var chosen string
	h.WaitFor(30*time.Second, "a settled position behind the live edge", func() (bool, string, error) {
		positions, body, err := mediaPositions(h, track)
		if err != nil {
			return false, body, err
		}
		if len(positions) < 3 {
			return false, body, nil
		}
		settled := positions[len(positions)-2]
		if settled.Gap {
			return false, body, nil
		}
		parsed, err := url.Parse(settled.URI)
		if err != nil {
			return false, body, err
		}
		chosen = parsed.RequestURI()
		return true, body, nil
	})
	return chosen
}

// requireTheLiveEdgeJustTurned waits for the channel to advertise a new position
// and returns its number.
//
// **It names a position. It does not land in one, and a lane that needs the
// second wants requireThePackagerJustClosedAPosition instead** (#192). The
// sentence this comment used to carry — "the live edge advancing *is* the
// packager closing one position and opening the next" — is what was wrong with
// it. An LL-HLS playlist lists the position that is being *written*, so what
// advances here is a publisher's advertisement and not a producer's event, and
// #183 measured the two lags in between: the packager opens a position 242–880 ms
// behind the wall clock, and the playlist lists it a further 0.12–1.23 s after
// that. A signal aimed at this edge therefore lands anywhere in roughly the first
// three quarters of a position — measured as 464 ms to 1.063 s of remainder over
// ten consecutive drain runs — and any lane asserting on "how far into a position
// did X happen" off this helper is asserting on an uncontrolled variable.
//
// It stays, because naming the position is a real use and the only instrument
// that carries a grid cell at all: `open_origin_segments_produced_total` counts
// completions and does not number them (MON-12). spill_gap and spill_overrun want
// the number and not the instant, which is why they still call this.
func requireTheLiveEdgeJustTurned(t *testing.T, h *Harness, track string) int64 {
	t.Helper()

	var held, turned int64
	h.WaitFor(4*ladderSegmentDuration, "the live edge to turn over", func() (bool, string, error) {
		positions, body, err := mediaPositions(h, track)
		if err != nil || len(positions) == 0 {
			return false, body, err
		}
		edge := positions[len(positions)-1].Number
		if held == 0 {
			held = edge
			return false, fmt.Sprintf("edge=%d, waiting for the next position", edge), nil
		}
		if edge == held {
			return false, fmt.Sprintf("edge=%d", edge), nil
		}
		turned = edge
		return true, fmt.Sprintf("edge=%d (was %d)", edge, held), nil
	})
	return turned
}

// requireThePackagerJustClosedAPosition waits until the node's own
// `open_origin_segments_produced_total` moves for one track, and returns the count
// it moved to.
//
// **This is the observable requireTheLiveEdgeJustTurned is not** (#192), and the
// difference is which instrument the instant comes off. The playlist edge is the
// *publisher's* reading of a position that is still being written, and #183
// measured two independent lags in front of it: the packager opens a position
// 242–880 ms behind the wall clock, and the playlist lists it a further
// 0.12–1.23 s after it opens. Neither is controllable from the playlist, so a
// signal aimed at the playlist edge lands anywhere in the first three quarters
// of a position.
//
// This counter is the *producer's* own. internal/packager increments it in
// closeSegment, after the writer's Complete — so it moves at the instant the
// packager closed the position it was writing and opened the next one, which is
// the very event a drain then has to wait for again. Nothing is published, listed
// or rendered in between, so the only lag left in front of it is this loop's own.
//
// Which is why the loop is here and not `h.WaitFor`: WaitFor ticks at 100 ms,
// and the tick *is* the quantity being minimised.
//
// **The bound is enforced and not hoped for**, which is the difference between
// an observable and a helper that looks like one. The lag left in front of the
// counter is exactly the gap between the scrape that still read the old value
// and the scrape that read the new one, and on a contended box a scrape is not
// reliably quick — the harness's own client allows two seconds. So the gap is
// measured, and a completion this loop only noticed late is *discarded*: it goes
// back to waiting for the next one. What a caller gets back is therefore a
// landing inside landingBound or a t.Fatal, never a wide landing reported as a
// narrow one.
//
// What it does not give is the position number — the series carries a channel
// and a track and not a grid cell, on purpose (MON-12: what becomes a label is
// internal/monitor's decision). So callers that want to *name* the position still
// need a playlist, and callers that want to *land in* one want this.
func requireThePackagerJustClosedAPosition(t *testing.T, h *Harness, track string) float64 {
	t.Helper()

	key := fmt.Sprintf(`open_origin_segments_produced_total{channel="ladder",track=%q}`, track)
	var held float64
	var seen bool
	var last string
	var lastRead time.Time
	deadline := time.Now().Add(6 * ladderSegmentDuration)
	for time.Now().Before(deadline) {
		value, ok, body, err := h.metric(key)
		read := time.Now()
		switch {
		case err != nil:
			last, seen = fmt.Sprintf("scraping %s: %v", key, err), false
		case !ok:
			last, seen = fmt.Sprintf("%s is absent; the track has completed no position yet\n%s", key, body), false
		case !seen:
			held, seen, last = value, true, fmt.Sprintf("%s = %v, waiting for the next completion", key, value)
		case value > held:
			if gap := read.Sub(lastRead); gap <= landingBound {
				return value
			}
			// Seen late, so the landing this would hand back is not the one
			// documented. Take the new value as the baseline and wait for the
			// next completion rather than report a lag nobody asked for.
			held = value
			last = fmt.Sprintf("%s reached %v but %s after the previous scrape, past the %s landing bound; "+
				"waiting for the next completion", key, value, read.Sub(lastRead), landingBound)
		default:
			last = fmt.Sprintf("%s = %v", key, value)
		}
		lastRead = read
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for the packager to complete a position on %s inside the %s landing "+
		"bound\n%s\n%s", track, landingBound, last, h.diagnostics(last, nil))
	return 0
}

// landingBound is how far into a position requireThePackagerJustClosedAPosition
// may have got before it noticed the position opened, and so the whole of the
// uncertainty a caller that signals on its return is signalling with.
//
// A twentieth of the fixture's segment duration. It is a bound on this loop's own
// scrape gap and on nothing else — the two lags #192 is about are in front of the
// playlist, not in front of this counter — so it is set at what a 10 ms poll
// against a loopback /metrics comfortably meets while leaving room for a
// scheduler that is sharing the box with three other harnesses.
const landingBound = ladderSegmentDuration / 20

// referenceBytes fetches the whole segment the ordinary way, so the held fetch
// below has something exact to be compared against, and so this file fails by
// name if the encoder's output ever drops below what the held fetch needs.
func referenceBytes(t *testing.T, h *Harness, segment string) []byte {
	t.Helper()

	body, status, err := h.get(h.public, h.publicBase+segment)
	if err != nil || status != http.StatusOK {
		t.Fatalf("GET %s: status=%d err=%v", segment, status, err)
	}
	if len(body) < heldFetchFloor {
		t.Fatalf("%s is %d bytes, under the %d-byte floor this scenario needs to hold a response open: "+
			"a segment that fits inside one socket's buffers is served before the signal can arrive, and "+
			"every assertion here would be about a request that was never in flight",
			segment, len(body), heldFetchFloor)
	}
	return body
}

// holdSegmentFetch is holdFetch (heldfetch_test.go) over a new connection to
// h's public listener.
func holdSegmentFetch(t *testing.T, h *Harness, segment string, reference []byte) *heldFetch {
	t.Helper()

	addr := fmt.Sprintf("127.0.0.1:%d", h.ports.Public)
	return holdFetch(t, dialHeldFetch(t, addr), addr, segment, reference)
}

// requireTheOriginIsBlocked waits until the origin has stopped finishing
// delivery requests, which is how this scenario knows the held connection is
// mid-response rather than between responses.
//
// The distinction is not academic, and it is what the first draft of this file
// got wrong. http.Server marks a connection idle in the gap between one
// pipelined response and the next, and Shutdown closes every connection that is
// idle at the instant it is called — so a signal that lands in that gap drops
// the remaining requests, the drain finds nothing to wait for, and every
// ordering assertion downstream measures a node that exited in two
// milliseconds. Signalling only once the counter has gone quiet closes that
// window with an observed product fact rather than with a sleep.
func requireTheOriginIsBlocked(t *testing.T, h *Harness, baseline float64) float64 {
	t.Helper()

	var served float64
	h.WaitFor(20*time.Second, "the origin to stop finishing delivery requests", func() (bool, string, error) {
		before, text, err := mediaRequestsServed(h)
		if err != nil {
			return false, text, err
		}
		time.Sleep(heldQuiet)
		after, text, err := mediaRequestsServed(h)
		if err != nil {
			return false, text, err
		}
		served = after
		observation := fmt.Sprintf("baseline=%.0f before=%.0f after=%.0f", baseline, before, after)
		return after > baseline && after == before, observation, nil
	})
	return served
}

// mediaRequestsServed sums MON-2's delivery counter over the media route class.
// Summed rather than read at one label set, because the status code is a label:
// a scenario that named code="200" would go blind the moment anything answered
// differently, and "has the origin stopped finishing requests" is a question
// about all of them.
func mediaRequestsServed(h *Harness) (float64, string, error) {
	body, err := h.metrics()
	if err != nil {
		return 0, string(body), err
	}
	var total float64
	found := false
	for key, value := range ParseMetrics(body) {
		if strings.HasPrefix(key, "open_origin_delivery_requests_total{") && strings.Contains(key, `kind="media"`) {
			total += value
			found = true
		}
	}
	if !found {
		return 0, string(body), fmt.Errorf("no open_origin_delivery_requests_total series for the media route class")
	}
	return total, string(body), nil
}

// requireStillDraining is the assertion that keeps the happy path from passing
// for the wrong reason.
//
// Everything else in that scenario is an "eventually", and every one of them
// would also hold against a node that had nothing in flight at all and simply
// exited very fast — the polls would win by microseconds and report a drain
// that never waited for anything. So the scenario stops and looks: a full
// second after the signal, is this node still here, still saying it is
// draining, and still refusing new delivery connections? A drain with nothing
// to wait for is over in milliseconds, so only a genuinely held response can
// answer yes.
func requireStillDraining(t *testing.T, h *Harness, signalled time.Time) {
	t.Helper()

	remaining := heldStillDraining - time.Since(signalled)
	if remaining > 0 {
		select {
		case <-h.node.done:
			t.Fatalf("the node exited %s after SIGTERM with a delivery response still unfinished; "+
				"nothing was held open and every ordering assertion in this scenario was vacuous\n%s",
				time.Since(signalled), h.diagnostics("early exit", nil))
		case <-time.After(remaining):
		}
	}
	if h.node.hasExited() {
		t.Fatalf("the node exited inside %s of SIGTERM with a delivery response still unfinished\n%s",
			heldStillDraining, h.diagnostics("early exit", nil))
	}

	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	body, status, err := h.get(client, h.controlBase+"/readyz")
	if err != nil {
		t.Fatalf("the control listener stopped answering %s into the drain (%v); it is drained last of "+
			"the four phases, so a delivery response still in flight should be holding it open\n%s",
			heldStillDraining, err, h.diagnostics("readyz", err))
	}
	if status != http.StatusServiceUnavailable || !strings.HasPrefix(string(body), "draining") {
		t.Fatalf("/readyz %s into the drain = %d %q, want 503 draining", heldStillDraining, status, body)
	}
}

// requireDrainingReadiness polls /readyz until it reports the drain, and
// reports how long that took.
//
// It insists on the body as well as the status. "not ready: ..." is the same
// 503 a node returns when its channels are no longer producing, and
// supervision.drain stops the channels a moment after it flips readiness — so a
// scenario that accepted any 503 would pass against a drain that never touched
// readiness at all, which is precisely the mutation this file exists to catch.
//
// A control listener that stops answering is not a slower answer, it is the
// wrong order: it means the listeners were shut down before readiness failed,
// so the node left rotation by refusing connections rather than by saying it
// was leaving.
func requireDrainingReadiness(t *testing.T, h *Harness, signalled time.Time) time.Duration {
	t.Helper()

	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	var last string
	for time.Since(signalled) < drainDeadline {
		body, status, err := h.get(client, h.controlBase+"/readyz")
		if err != nil {
			t.Fatalf("the control listener stopped answering /readyz after %s (%v) and readiness had "+
				"never reported the drain; the last answer was %q. NFR-13 fails readiness first, before "+
				"any listener stops accepting\n%s",
				time.Since(signalled), err, last, h.diagnostics(last, err))
		}
		last = fmt.Sprintf("status=%d body=%q", status, body)
		if status == http.StatusServiceUnavailable && strings.HasPrefix(string(body), "draining") {
			return time.Since(signalled)
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatalf("/readyz never reported the drain within %s of SIGTERM; last answer %s\n%s",
		drainDeadline, last, h.diagnostics(last, nil))
	return 0
}

// requireThePublicListenerStoppedAccepting polls the delivery port until a
// fresh connection is refused, and reports how long that took. It is a TCP
// connect and not a request: what NFR-13 asks for is that no *new session*
// starts, and a listener that still completes a handshake has started one.
func requireThePublicListenerStoppedAccepting(t *testing.T, h *Harness, signalled time.Time) time.Duration {
	t.Helper()

	addr := fmt.Sprintf("127.0.0.1:%d", h.ports.Public)
	for time.Since(signalled) < drainDeadline {
		conn, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			return time.Since(signalled)
		}
		_ = conn.Close()
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the public listener was still accepting connections %s after SIGTERM; a draining node "+
		"must stop taking new sessions (NFR-13)\n%s", drainDeadline, h.diagnostics("still accepting", nil))
	return 0
}

// requireExit waits for the node to go away and reports how long the whole
// drain took, measured from the signal rather than from this call: what NFR-13
// bounds is the interval between SIGTERM and exit, and a scenario that spent
// part of that interval asserting other things would otherwise report a shorter
// drain than the one the operator waited through.
func requireExit(t *testing.T, h *Harness, signalled time.Time, within time.Duration) time.Duration {
	t.Helper()

	select {
	case <-h.node.done:
		return time.Since(signalled)
	case <-time.After(within - time.Since(signalled)):
		t.Fatalf("the node was still running %s after SIGTERM\n%s", within, h.diagnostics("no exit", nil))
		return 0
	}
}

// TestAControlTransactionDuringTheDrainIsRefusedAndRestartsNothing is #573 on a
// real node. A PUT that reconciled during the drain started again every channel
// the drain was stopping — stopped is terminal, so every channel plans as a
// restart — and those channels ran past the seal, unstopped, until the process
// exited. A draining node takes no configuration change: the PUT is refused 503,
// the document stays as it was, no channel is planned or started after the drain
// begins, and the next start finds every pack sealed.
//
// The spill scenario, because the last claim is about packs and only a node with
// a disk tier has any. The delivery hold is the happy path's: it keeps the drain
// in its first phase, with the control listener still answering, for as long as
// the PUT takes.
func TestAControlTransactionDuringTheDrainIsRefusedAndRestartsNothing(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "spill")
	h.expectsWarning(`msg="control transaction"`,
		"the refused PUT's audit line, which a refusal writes at WARN; the refusal is what this lane asserts")
	waitForLive(t, h, "v1080", "a-main")

	before, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the scenario document: %v", err)
	}
	const from, to = `chunkDuration: "500ms"`, `chunkDuration: "1s"`
	if !bytes.Contains(before, []byte(from)) {
		t.Fatalf("the spill scenario no longer declares %s; this lane edits it into a restart:\n%s", from, before)
	}
	edited := bytes.ReplaceAll(before, []byte(from), []byte(to))
	if _, _, writable := controlConfig(t, h); writable == "" {
		t.Fatal("the node reports no writable document, so a PUT would be refused for that reason and not the drain")
	}
	_, tag, _ := controlConfig(t, h)

	segment := settledSegment(t, h, "v1080")
	reference := referenceBytes(t, h, segment)
	baseline, _, err := mediaRequestsServed(h)
	if err != nil {
		t.Fatalf("reading the delivery counter: %v", err)
	}
	held := holdSegmentFetch(t, h, segment, reference)
	defer held.Close()
	opening := held.readSome(t, 1)
	requireTheOriginIsBlocked(t, h, baseline)

	signalled := time.Now()
	if err := h.node.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signalling the node: %v", err)
	}
	requireDrainingReadiness(t, h, signalled)

	status, body := controlPut(t, h, "/api/config", tag, edited)
	if status != http.StatusServiceUnavailable || !bytes.Contains(body, []byte("draining")) {
		t.Errorf("a PUT %s into the drain = %d, want 503 naming the drain: a transaction during the drain "+
			"restarts the channels the drain is stopping (#573)\n%s", time.Since(signalled), status, body)
	}

	held.finish(t, opening, reference)
	requireExit(t, h, signalled, schemaDrainDefault+5*time.Second)
	if err := h.node.exitStatus(); err != nil {
		t.Errorf("the drain exited %v", err)
	}
	log := processText(h.node)
	draining := log[strings.Index(log, drainBegunLine):]
	for _, restarted := range []string{"kind=reconcile", `msg="channels reconciled"`, `msg="channel started"`} {
		if strings.Contains(draining, restarted) {
			t.Errorf("the node logged %s after the drain began: a channel was planned or started on its way "+
				"out (#573)\n%s", restarted, tail(draining))
		}
	}
	if !strings.Contains(log, "outcome=refused") || !strings.Contains(log, "status=503") {
		t.Errorf("the refused PUT left no audit line naming the 503\n%s", tail(log))
	}
	if !strings.Contains(log, sealedOnDrain) {
		t.Errorf("the draining node never logged %q\n%s", sealedOnDrain, tail(log))
	}
	if after, err := os.ReadFile(h.configPath); err != nil || !bytes.Equal(after, before) {
		t.Errorf("the refused PUT changed the document (read error %v):\n%s", err, after)
	}

	// The node has exited; stopNode only retires it, so the restart can take
	// its ports.
	h.stopNode(syscall.SIGTERM)
	h.restartNode()
	waitForLive(t, h, "v1080", "a-main")
	next := processText(h.node)
	if strings.Contains(next, reclaimedOnStart) {
		t.Errorf("the next start reclaimed packs the drain should have sealed:\n%s", tail(next))
	}
	if !strings.Contains(next, keptOnStart) {
		t.Errorf("the next start never logged %q, so nothing proves its sweep ran:\n%s", keptOnStart, tail(next))
	}
}

// restartExitStatus is cmd/open-origin's exitRestart, sysexits' EX_TEMPFAIL.
const restartExitStatus = 75

// TestAControlRestartDrainsAsASIGTERMDoesAndExitsForItsSupervisor is the
// console's Restart on a real node (MON-3, #2204). POST /api/node/restart asked
// for as a form is refused 415, since a page on another site can send a form
// without a preflight. Asked for as JSON, it drains as a SIGTERM drains
// (NFR-13): readiness fails while a delivery response is still under way, that
// response finishes whole, and the node exits with status 75 for its supervisor
// to start the binary again. The harness is that supervisor here: it retires the
// exited node and starts the next, and the quiet sweep at teardown reads both
// nodes' logs, and the second node's counters. The node runs over a segdir and
// a schedule of short programmes, so a Programme that ended before the restart
// is listed by the next node only from the programme journal (DEMUX-12, #2221).
func TestAControlRestartDrainsAsASIGTERMDoesAndExitsForItsSupervisor(t *testing.T) {
	t.Parallel()
	h := newRestartLaneHarness(t)
	waitForLive(t, h, "v1080", "a-main")
	requireConfiguredDrainDeadline(t, h)
	aired := waitForAnEndedProgramme(t, h)

	if status, body := controlRestart(t, h, "application/x-www-form-urlencoded"); status != http.StatusUnsupportedMediaType {
		t.Fatalf("a restart asked for as a form = %d, want 415: a page on another site sends a form with no "+
			"preflight, so only JSON may restart the node\n%s", status, body)
	}

	segment := settledSegment(t, h, "v1080")
	reference := referenceBytes(t, h, segment)
	baseline, _, err := mediaRequestsServed(h)
	if err != nil {
		t.Fatalf("reading the delivery counter: %v", err)
	}
	held := holdSegmentFetch(t, h, segment, reference)
	defer held.Close()
	opening := held.readSome(t, 1)
	requireTheOriginIsBlocked(t, h, baseline)

	asked := time.Now()
	if status, body := controlRestart(t, h, "application/json"); status != http.StatusAccepted {
		t.Fatalf("POST /api/node/restart = %d, want 202\n%s", status, body)
	}
	requireDrainingReadiness(t, h, asked)
	held.finish(t, opening, reference)
	elapsed := requireExit(t, h, asked, drainDeadline+5*time.Second)
	if elapsed > drainDeadline {
		t.Errorf("the restart took %s to exit, past its configured drainTimeout of %s", elapsed, drainDeadline)
	}
	var exit *exec.ExitError
	if err := h.node.exitStatus(); !errors.As(err, &exit) || exit.ExitCode() != restartExitStatus {
		t.Errorf("the restart exited %v, want status %d (EX_TEMPFAIL), which tells the supervisor to start "+
			"the binary again", err, restartExitStatus)
	}
	log := processText(h.node)
	for _, line := range []string{`msg="restarting: draining`, drainBegunLine, "msg=drained"} {
		if !strings.Contains(log, line) {
			t.Errorf("the restarting node never logged %s\n%s", line, tail(log))
		}
	}

	// The node has exited; stopNode only retires it, so the restart can take
	// its ports.
	h.stopNode(syscall.SIGTERM)
	h.restartNode()
	waitForLive(t, h, "v1080", "a-main")

	// aired ended before the restart was asked for, so the next node never had
	// it on air: only the journal it replays at open can list it.
	h.WaitFor(matrixSegment, "the Programme that aired before the restart in the next node's list",
		func() (bool, string, error) {
			list, body, err := listedProgrammes(h)
			if err != nil {
				return false, body, err
			}
			for _, p := range list {
				if p.From == aired.From {
					return p.To == aired.To, body, nil
				}
			}
			return false, fmt.Sprintf("no programme from %s: %s", aired.From, body), nil
		})
}

// restartProgrammeLength is the restart lane's programme length: two
// positions, so a programme the first node aired has ended within a few
// seconds of LIVE.
const restartProgrammeLength = 2 * matrixSegment

// restartLaneWindow covers the longest the lane can take from the end of the
// programme it waits for to its first read after the restart, every wait at its
// bound: that programme (one length), settledSegment's 30 s, the blocked
// origin's 20 s, the exit's drainDeadline plus 5 s, restartNode's 10 s and
// waitForLive. Both the journal's floor and the list's are the window behind
// now, so the programme is still in both.
const restartLaneWindow = restartProgrammeLength + 30*time.Second + 20*time.Second +
	drainDeadline + 5*time.Second + 10*time.Second + waitForLiveBound

// newRestartLaneHarness is the drain scenario with a segdir, which keeps the
// programme journal across the restart, a window of restartLaneWindow and a
// schedule of restartProgrammeLength programmes.
func newRestartLaneHarness(t *testing.T) *Harness {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "hack", "live", "drain.cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	templateWindow := []byte(`window: "20s"`)
	if n := bytes.Count(body, templateWindow); n != 1 {
		t.Fatalf("the drain template declares %s %d times, want once", templateWindow, n)
	}
	body = bytes.Replace(body, templateWindow, fmt.Appendf(nil, "window: %q", restartLaneWindow), 1)
	body = fmt.Appendf(body, "\nnode: {segdir: @SEGDIR@, segdirQuota: \"1GiB\"}\nchannels: ladder: %s\n",
		scheduleField(writeShortProgrammes(t, restartProgrammeLength, 0)))
	return newHarnessFromBody(t, "drain", body, feedChoice{})
}

// listedProgrammes reads GET /channels/ladder/programmes.
func listedProgrammes(h *Harness) ([]listedProgramme, string, error) {
	body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/programmes")
	if err != nil || status != http.StatusOK {
		return nil, string(body), err
	}
	var list []listedProgramme
	if err := json.Unmarshal(body, &list); err != nil {
		return nil, string(body), err
	}
	return list, string(body), nil
}

// waitForAnEndedProgramme waits for the node to list a programme whose To has
// passed and returns the latest such. The one on air at LIVE ends within one
// programme length, and its row is appended when the channel opens.
func waitForAnEndedProgramme(t *testing.T, h *Harness) listedProgramme {
	t.Helper()
	var aired listedProgramme
	h.WaitFor(restartProgrammeLength+2*matrixSegment, "a listed programme that has ended",
		func() (bool, string, error) {
			list, body, err := listedProgrammes(h)
			if err != nil {
				return false, body, err
			}
			for _, p := range list {
				if to, err := time.Parse(time.RFC3339, p.To); err == nil && !to.After(time.Now()) {
					aired = p
				}
			}
			return aired.From != "", body, nil
		})
	return aired
}

// controlRestart asks the control listener for a restart, with an empty body
// of the given Content-Type.
func controlRestart(t *testing.T, h *Harness, contentType string) (int, []byte) {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost,
		h.controlBase+"/api/node/restart", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("building the restart request: %v", err)
	}
	request.Header.Set("Content-Type", contentType)
	response, err := h.control.Do(request)
	if err != nil {
		t.Fatalf("POST /api/node/restart: %v", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("reading the restart's answer: %v", err)
	}
	return response.StatusCode, body
}

// TestASIGTERMDuringASIGHUPReapplyFailsReadinessBeforeTheReapplyEnds is #577 on
// a real node. The signal loop ran a SIGHUP's reapply inline, so a SIGTERM that
// arrived during one waited behind it, and the node answered ready the whole
// time. Readiness fails at the signal, and the reapply ends after it.
//
// The reapply is held open on its own read. The document is replaced by a FIFO
// before the SIGHUP, so the reload's config.Load blocks in the read until this
// lane writes the document into it: the node is provably inside a reapply, for
// exactly as long as the lane chooses, without anything in the node slowed for
// the test. A writer opened with O_NONBLOCK fails until a reader has the FIFO
// open, which is how the lane knows the reload has reached the read.
func TestASIGTERMDuringASIGHUPReapplyFailsReadinessBeforeTheReapplyEnds(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "drain")
	h.expectsWarning("no configuration document it may write",
		"the reload adopts the FIFO this lane put at the -config path, which is not a regular file")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	requireConfiguredDrainDeadline(t, h)

	document, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the scenario document: %v", err)
	}
	if err := os.Remove(h.configPath); err != nil {
		t.Fatalf("removing the scenario document: %v", err)
	}
	if err := syscall.Mkfifo(h.configPath, 0o600); err != nil {
		t.Fatalf("making a FIFO at the scenario document's path: %v", err)
	}
	var writer *os.File
	t.Cleanup(func() {
		if writer != nil {
			_ = writer.Close()
		}
		_ = os.Remove(h.configPath)
		_ = os.WriteFile(h.configPath, document, 0o600)
	})
	applied := strings.Count(processText(h.node), `msg="configuration applied"`)

	if err := h.node.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("signalling SIGHUP: %v", err)
	}
	h.WaitFor(10*time.Second, "the reload to open the document for reading", func() (bool, string, error) {
		opened, err := os.OpenFile(h.configPath, os.O_WRONLY|syscall.O_NONBLOCK, 0)
		if err != nil {
			return false, err.Error(), nil
		}
		writer = opened
		return true, "", nil
	})

	signalled := time.Now()
	if err := h.node.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("signalling SIGTERM: %v", err)
	}
	readinessAt := requireDrainingReadiness(t, h, signalled)
	if readinessAt > time.Second {
		t.Errorf("/readyz reported the drain %s after SIGTERM; readiness fails at the signal (#577, NFR-13)",
			readinessAt)
	}
	if got := strings.Count(processText(h.node), `msg="configuration applied"`); got != applied {
		t.Fatalf("the reapply finished before readiness was read, so this lane did not hold it open")
	}

	if _, err := writer.Write(document); err != nil {
		t.Fatalf("writing the document into the FIFO: %v", err)
	}
	_ = writer.Close()
	writer = nil

	elapsed := requireExit(t, h, signalled, drainDeadline+5*time.Second)
	if elapsed > drainDeadline {
		t.Errorf("the node took %s to exit, past its drainTimeout of %s", elapsed, drainDeadline)
	}
	if err := h.node.exitStatus(); err != nil {
		t.Errorf("the drain exited %v", err)
	}
	log := processText(h.node)
	if !strings.Contains(log, "msg=drained") {
		t.Errorf("the drain did not finish inside its deadline\n%s", tail(log))
	}
	if begun, ended := logInstant(t, log, drainBegunLine), lastLogInstant(t, log, `msg="configuration applied"`); !begun.Before(ended) {
		t.Errorf("readiness failed at %s and the reapply in flight applied at %s: the SIGTERM waited behind "+
			"the reapply (#577)", begun.Format(time.RFC3339Nano), ended.Format(time.RFC3339Nano))
	}
	h.persistReport("drain-during-reapply", map[string]any{
		"drainTimeout":      drainDeadline.String(),
		"readinessFailedAt": readinessAt.String(),
		"exitedAfter":       elapsed.String(),
	})
}

// lastLogInstant is logInstant for the last line carrying marker.
func lastLogInstant(t *testing.T, log, marker string) time.Time {
	t.Helper()
	index := strings.LastIndex(log, marker)
	if index < 0 {
		t.Fatalf("the node never logged %s\n%s", marker, log)
	}
	start := strings.LastIndex(log[:index], "\n") + 1
	return logInstant(t, log[start:], marker)
}

// TestEveryDoorKeepsItsSessionAndRefusesANewOneThroughTheDrain is SM3 on every
// contribution door (NFR-13, #1724): a drain refuses a new session as
// `draining`, keeps the live one, and closes the door only after the channel
// phase, so each channel finishes the position it was writing on its own feed.
//
// Before #1724 only CMAF-Ingest was told about the drain, and every door was
// closed at the start of DrainDelivery: the encoder's session ended while the
// channels still had a position to finish, and they finished it on filler or
// concealed it. So the lane reads, per door, the three things that bug moved:
// a connect during the drain is refused under `draining` on the door's own
// refusal counter, and between the signal and the drained line the channel
// neither lost its input, nor opened a filler span, nor concealed a position.
//
// The drain is held open by a delivery response, as in
// TestASIGTERMDrainFailsReadinessBeforeItFinishesAnInFlightSegment, so the
// lane's connect lands inside it rather than racing an exit: the doors are
// told before DrainDelivery closes the public listener, so a public listener
// that has stopped accepting is a node whose doors are draining.
//
// The new connect is the door's own client. On SRT it is a dial with the
// lane's key and route, and on eRTMP a second publish of the same key. On
// CMAF-Ingest a POST from the encoder's own peer to its own publishing point is
// the established publisher by design (a per-fragment encoder's next POST is
// not a new connect), so the new source is a POST to a path no source
// publishes; the door refuses `draining` before it routes, so the path names
// nothing else.
func TestEveryDoorKeepsItsSessionAndRefusesANewOneThroughTheDrain(t *testing.T) {
	t.Parallel()
	for _, arm := range matrixOutageArms() {
		if arm.transport == "udp" {
			continue // No door: a UDP input has no session to keep or refuse.
		}
		runCell(t, arm.name, arm.cell(), arm.feed.chunked, 1, func(t *testing.T, sender string) {
			r := startMatrix(t, scenarioSpec{Transport: arm.transport, Framing: arm.framing, LossTimeout: "10s",
				Passphrase: arm.transport == "srt", SourceIdleTimeout: arm.idle}, sender)
			r.expectsWarning(drainRefusalLine[arm.transport],
				"the lane's own new connect during the drain, which the door refuses draining (#1724)")
			if arm.transport == "cmaf-ingest" {
				r.expectsWarning("reason=fragment-malformed",
					"CloseIngest closes the encoder's POST wherever it is once the channel phase is over, "+
						"or the encoder cuts it inside a fragment while the door drains (#1958, #1960)")
			}
			r.startFeed(arm.feed)
			waitForLive(t, r.Harness, r.tracks()...)

			segment := settledSegment(t, r.Harness, r.video)
			reference := referenceBytes(t, r.Harness, segment)
			baseline, _, err := mediaRequestsServed(r.Harness)
			if err != nil {
				t.Fatalf("reading the delivery counter: %v", err)
			}
			held := holdSegmentFetch(t, r.Harness, segment, reference)
			defer held.Close()
			opening := held.readSome(t, 1)
			requireTheOriginIsBlocked(t, r.Harness, baseline)

			r.stopWatchingChannelStarts()
			signalled := time.Now()
			if err := r.node.cmd.Process.Signal(syscall.SIGTERM); err != nil {
				t.Fatalf("signalling the node: %v", err)
			}
			requireThePublicListenerStoppedAccepting(t, r.Harness, signalled)

			connect := r.connectDuringTheDrain(t, arm.feed)
			refusals := r.drainRefusals(arm.transport)
			if refusals == 0 {
				t.Errorf("%s: a new connect during the drain (%s) moved no %s refusal under reason=\"draining\"; "+
					"a draining door refuses a new session on its own refusal path (SM3, #1724)",
					arm.name, connect, arm.transport)
			}

			whole := held.finish(t, opening, reference)
			elapsed := requireExit(t, r.Harness, signalled, drainDeadlineDefault+10*time.Second)
			if err := r.node.exitStatus(); err != nil {
				t.Errorf("a completed drain exited %v; a clean shutdown is not a failed run", err)
			}
			log := processText(r.node)
			shutdown := strings.Index(log, `msg="shutting down"`)
			drained := strings.Index(log, "msg=drained")
			if shutdown < 0 || drained < shutdown {
				t.Fatalf("the node did not log a signal followed by a finished drain\n%s", log)
			}
			window := log[shutdown:drained]
			lost := strings.Contains(window, "the input went away")
			filled := strings.Contains(window, "type=filler.opened")
			concealed := strings.Contains(window, "type=segment.concealed")
			if lost || filled || concealed {
				t.Errorf("%s: during the drain the channel lost its input: %t, opened a filler span: %t, "+
					"concealed a position: %t. A door keeps its live session until the channel phase is "+
					"over, so the channel finishes the position it was writing on its own feed "+
					"(NFR-13, SM3, #1724)\n%s", arm.name, lost, filled, concealed, window)
			}

			dir := r.persistReport("drain-every-door-"+arm.name, map[string]any{
				"transport": arm.transport, "arm": arm.name, "connect": connect,
				"drainingRefusals": refusals, "inputLost": lost, "filled": filled, "concealed": concealed,
				"responsesServedWhole": whole, "exitedAfter": elapsed.String(),
			})
			t.Logf("%s: a connect during the drain was %s (draining refusals %.0f); lost %t, filled %t, "+
				"concealed %t; exited %s after SIGTERM; evidence in %s",
				arm.name, connect, refusals, lost, filled, concealed, elapsed, dir)
		})
	}
}

// drainDeadlineDefault is the matrix's drainTimeout: scenarioDocument sets
// none, so it is the schema's.
const drainDeadlineDefault = schemaDrainDefault

// drainRefusalLine is the WARN each door logs for a connect it refuses
// draining: the reason field on the two that carry one, the message on eRTMP.
var drainRefusalLine = map[string]string{
	"srt":         "reason=draining",
	"ertmp":       "the rtmp door refused a publish because the node is draining",
	"cmaf-ingest": "reason=draining",
}

// connectDuringTheDrain makes one new connect to r's door and says what came
// of it, for the report: the counter is the verdict.
func (r *matrixRun) connectDuringTheDrain(t *testing.T, feed matrixFeed) string {
	t.Helper()
	switch r.transport {
	case "srt":
		switch dialStreamID(t, r.Harness, matrixStreamID) {
		case hostileRefusedByTheDoor:
			return "refused by the door"
		case hostileAdmitted:
			return "admitted"
		default:
			return "never reached the door"
		}
	case "ertmp":
		probe := startProcess(t, "ffmpeg drain probe", "ffmpeg", r.feedArgs(feed)...)
		select {
		case <-probe.done:
			return "a publish that ended: " + lastLine(processText(probe))
		case <-time.After(5 * time.Second):
			return "a publish still running after 5s"
		}
	default:
		client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		target := fmt.Sprintf("http://127.0.0.1:%d/live/drain-probe/video/init.cmf", r.ports.CMAFIngest)
		response, err := client.Post(target, "application/octet-stream", bytes.NewReader([]byte("probe")))
		if err != nil {
			return "a POST that failed: " + err.Error()
		}
		_ = response.Body.Close()
		return "a POST answered " + response.Status
	}
}

// drainRefusals waits up to a few seconds for the door's draining refusal
// counter to move, and returns its value. Zero is the finding; it is not
// fatal, so a node that fails it still drains and says what its channel did.
func (r *matrixRun) drainRefusals(transport string) float64 {
	key := fmt.Sprintf(`open_origin_ingest_refusals_total{reason="draining",transport=%q}`, transport)
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(waitForPoll) {
		if value, ok, _, err := r.metric(key); err == nil && ok && value > 0 {
			return value
		}
	}
	return 0
}

// lastLine is text's last non-empty line.
func lastLine(text string) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return lines[len(lines)-1]
}
