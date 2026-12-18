//go:build live

package live

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib"
	"github.com/datarhei/gosrt"
)

// The three hostile-connect lanes (ING-12, NFR-6, m3-contribution AD-9).
//
// Ten thousand connects at a contribution door, one lane per door, against a
// node whose channel is being fed legitimately through that same door
// throughout. What each lane gates on, in this order: the node did not exit and
// logged no panic; the channel did not restart; **nothing hostile was
// admitted**; the refusal counter advanced by the connect count; RSS, goroutines
// and open file descriptors are flat; and the teardown sweep is clean.
//
// Three things about the shape are worth stating, because each of them was a
// trap in the task's own analysis.
//
// **The connects are paced, not blasted.** The RSS bound is a settled-quarter
// against last-quarter comparison (growthSeries, probe_test.go) and the sampler
// produces one row a second, so a run that finishes in seconds gates on nothing
// at all: the row-count floor fails it for a reason that has nothing to do with
// memory, and the quarters it did produce are all first-row warm-up. So each
// lane takes a window, paces its connects across it, and **refuses a window too
// short to hold four quarters by name** rather than reporting a flat run it did
// not measure.
//
// **"Zero panics" is an outside measurement**, exactly as
// corruption_live_test.go makes it: the node is a separate process, so the test
// cannot recover anything. What it asserts is that the process did not exit,
// that its log carries no panic, that the restart counter did not move, and that
// a legitimate feed kept producing throughout.
//
// **"Zero admitted" is read off counters and not off log lines.** A hostile
// connect that was refused logs a refusal; a hostile connect that was *admitted*
// might log nothing at all. So the assertion is the absence of movement in the
// things an admission would move — the channel's input count, its produced
// segments' continuity on the legitimate feed, and the node's own admitted-source
// accounting — rather than the absence of a line.

// hostileConnects is the default connect count per lane, which is AD-9's
// number. It is a knob because a developer bringing the lane up wants a hundred
// and not ten thousand, and because the window below has to be long enough for
// whatever it is set to.
const hostileConnects = 10000

// hostileWindowSeconds is how long a lane paces its connects over.
//
// Four minutes, because the RSS comparison needs four quarters of samples and
// the sampler produces one row a second: a quarter of a four-minute window is
// sixty rows, which is a mean worth comparing. It is the same argument
// filler-soak's two hours is under, one order of magnitude down, because a
// hostile connect costs the node a handshake rather than a segment.
const hostileWindowSeconds = 240

// hostileMinimumQuarters is what a window has to hold to gate on anything.
//
// growthSeries compares the settled quarter's mean against the last quarter's,
// so a run with fewer than four quarters of rows is comparing warm-up with
// warm-up. The floor is stated in samples because that is what the sampler
// produces and what summariseGrowth counts.
const hostileMinimumQuarters = 4

// hostileOutcome is what happened to one hostile connect, and the distinction it
// draws is one this lane's first smoke run made necessary.
//
// 300 connects were all refused and the door counted **239**. The 61 never
// reached it: one of the six malformed shapes was a streamid longer than
// `srt.MAX_STREAMID_SIZE`, and gosrt's own `config.Validate` refuses to send one
// (config.go:730) — so `srt.Dial` failed locally and no packet left the process.
// "Refused" from the peer's side and "refused by the door" are therefore not the
// same fact, and a lane that conflated them would either fail on its own
// arithmetic or, worse, pass while 20% of its connects never arrived.
type hostileOutcome int

const (
	// hostileRefusedByTheDoor: the door answered this attempt and said no. It
	// is the only outcome the refusal counter is a count of.
	hostileRefusedByTheDoor hostileOutcome = iota

	// hostileNeverReachedTheDoor: the attempt failed before the door saw it —
	// a local validation, a dial that never completed. Not a door refusal, and
	// not an admission either.
	hostileNeverReachedTheDoor

	// hostileAdmitted: the door let it in. Any of these fails the lane.
	hostileAdmitted
)

// hostileLane is one door's lane: which fixture to bring the node up on, what a
// hostile connect looks like, and which refusal reasons it earns.
type hostileLane struct {
	// template is the harness fixture. Each of the three declares one door and
	// one input fed through it, so the legitimate feed and the attack arrive at
	// the same listener — which is the stronger arrangement: "zero admitted"
	// then means the hostile source never displaced a publisher that was on
	// air, not merely that it failed to reach a door nobody was using.
	template string

	// tracks are the channel's declared tracks, for waitForLive and the
	// sampler.
	tracks []string

	// feed starts the lane's legitimate feeder.
	//
	// It is the scenario's job on all three of these templates and on none of
	// the others, which is a property of the doors rather than of the harness:
	// the node is the side that binds, so there is nothing to dial or POST to
	// until it is up, and newHarness deliberately skips its own feed start for
	// srtListener, rtmpPublish and cmafIngestPost. A lane that forgot gets a
	// channel that fails its 10 s start deadline with `feed: <not started>` in
	// the report — measured, on this lane's first run.
	feed func(h *Harness) time.Time

	// connect makes one hostile connection and classifies what happened to it.
	connect func(t *testing.T, h *Harness) hostileOutcome

	// reasons are the refusal reasons this lane's hostile shape earns. More
	// than one is allowed because a door refuses at the first gate that
	// applies and a hostile connect can lose a race to a second: an SRT dial
	// whose streamid is malformed is refused under "streamid", but the same
	// dial arriving while the door is closing is "stopped".
	reasons []string

	// warnings are the node's own WARN lines this lane produces on purpose,
	// declared for the teardown sweep.
	warnings []string

	// canary, when set, makes the lane's first hostile connects: ones that carry
	// hostileCanary in the fields a peer controls, one per refusal reason the
	// door names first on its route (ingest's refusalLog), so the first line
	// node.log keeps for each reason is a canary's. They are refused like any other and counted with the rest.
	canary func(t *testing.T, h *Harness) []hostileOutcome
}

// hostileCanary is the string every lane carries in what its peer controls
// (#734, OPS-5). A door names only what the document declares, so it must never
// reach node.log: an encoder carries a credential in a streamid, a request path
// or a stream key, and a door that logged the peer's string would log that.
const hostileCanary = "CNRYd05a8d02a5"

// TestTenThousandMalformedStreamIDsNeverReachTheSRTChannel is the SRT door's
// lane.
func TestTenThousandMalformedStreamIDsNeverReachTheSRTChannel(t *testing.T) {
	runHostileLane(t, hostileLane{
		template: "srt",
		tracks:   []string{"v1080", "a-main"},
		feed:     func(h *Harness) time.Time { return h.startSRTFeed() },
		connect:  dialMalformedStreamID,
		canary: func(t *testing.T, h *Harness) []hostileOutcome {
			// A shape, an undeclared channel and an undeclared input: the
			// three reasons a streamid the document does not declare earns.
			return []hostileOutcome{
				dialStreamID(t, h, "ladder/"+hostileCanary+"/extra"),
				dialStreamID(t, h, hostileCanary+"/main"),
				dialStreamID(t, h, "ladder/"+hostileCanary),
			}
		},
		reasons: []string{"streamid", "channel", "input", "transport", "stopped"},
		// The door logs a reason's first refusal on each route and then at
		// most a line a minute (ingest's refusalLog, #1153), and the counter
		// carries the rest, so ten thousand connects are a handful of lines.
		warnings: []string{
			"an srt connection was refused",
			"an srt connection this door admitted could not be established",
		},
	})
}

// TestTenThousandWrongKeyPublishesNeverReachTheRTMPChannel is the RTMP door's
// lane.
func TestTenThousandWrongKeyPublishesNeverReachTheRTMPChannel(t *testing.T) {
	runHostileLane(t, hostileLane{
		template: "rtmp",
		tracks:   []string{"v1080", "a-main"},
		feed:     func(h *Harness) time.Time { return h.startRTMPFeed() },
		connect:  dialWrongStreamKey,
		canary: func(t *testing.T, h *Harness) []hostileOutcome {
			// A key pasted into the app, and a key with no app at all.
			return []hostileOutcome{
				publishTo(t, fmt.Sprintf("rtmp://127.0.0.1:%d/%s/%s#%s",
					h.ports.RTMP, rtmpLaneApp, hostileCanary, hostileCanary)),
				publishTo(t, fmt.Sprintf("rtmp://127.0.0.1:%d/#%s", h.ports.RTMP, hostileCanary)),
			}
		},
		reasons: []string{"stream-key", "route", "tracks", "play", "unsupported-codec"},
		warnings: []string{
			"the rtmp door refused a publish whose stream key matches no input on this app",
			"the rtmp door refused a publish whose path is not an app and a stream key",
			"the rtmp door refused a publish",
			"the rtmp door refused a connection",
			"the rtmp door refused a play",
			"the rtmp door refused a publisher that declared a codec this build cannot carry",
			"an rtmp handshake did not complete",
			"an rtmp connection failed and was dropped",
			"an rtmp connection was not accepted",
		},
	})
}

// TestTenThousandOversizePostsNeverReachTheCMAFIngestChannel is the
// CMAF-Ingest door's lane.
//
// Oversize and not unauthenticated, because cmaf-ingest.cue.tmpl declares
// `auth: mode: "none"` — the lane the epic shipped runs the door open, so an
// unauthenticated POST there is not hostile, it is the ordinary case. The
// hostile shape that fixture does admit of is a body over the per-fragment
// budget, which is the other half of what AD-9 names and the one a door on a
// public interface actually meets. The authenticated shape is asserted in
// internal/ingest, where the credential can be set without a second fixture.
func TestTenThousandOversizePostsNeverReachTheCMAFIngestChannel(t *testing.T) {
	runHostileLane(t, hostileLane{
		template: "cmaf-ingest",
		// stream0 and stream1 and not v1080/a-main: cmaf-ingest.cue.tmpl names
		// its tracks from the DASH $RepresentationID$ both of its feeders
		// template, which is what makes one path routable by either.
		tracks:  []string{"stream0", "stream1"},
		feed:    func(h *Harness) time.Time { return h.startCMAFIngestFeed() },
		connect: postOversizeFragment,
		reasons: []string{
			"fragment-too-large", "box-too-large", "fragment-malformed",
			"path-unknown-channel", "path-unknown-track", "unauthorized",
			// The door's own two clocks, permitted rather than expected: ten
			// thousand hostile posts can starve the real feed for long enough
			// to trip the idle bound, and the rebind that follows opens the
			// window #232 named. Neither is this lane's subject.
			"idle", "rebinding",
		},
		warnings: []string{"a cmaf-ingest request was refused"},
	})
}

// runHostileLane is the lane, once per door.
func runHostileLane(t *testing.T, lane hostileLane) {
	if os.Getenv("HOSTILE_LANE") != "1" {
		t.Skip("the hostile-connect lanes run only through their own make targets")
	}

	connects := hostileConnects
	if raw := os.Getenv("HOSTILE_CONNECTS"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			t.Fatalf("HOSTILE_CONNECTS=%q is not a positive number of connects", raw)
		}
		connects = parsed
	}
	window := time.Duration(hostileWindowSeconds) * time.Second
	if raw := os.Getenv("HOSTILE_WINDOW_SECONDS"); raw != "" {
		seconds, err := strconv.Atoi(raw)
		if err != nil || seconds <= 0 {
			t.Fatalf("HOSTILE_WINDOW_SECONDS=%q is not a positive number of seconds", raw)
		}
		window = time.Duration(seconds) * time.Second
	}

	// The window is refused by name before the node is started, the way
	// filler-soak refuses its own: a lane that cannot hold four quarters gates
	// on nothing, and a run that reported "flat" from three quarters of warm-up
	// would be worse than no run at all.
	//
	// The sampler produces one row a second and summariseGrowth needs four
	// quarters, so the floor is four seconds of rows per quarter — sixteen
	// samples — and the row-count floor the lane applies afterwards is the same
	// number the other growth lanes use, half the window.
	if samples := int(window.Seconds()); samples < hostileMinimumQuarters*4 {
		t.Fatalf("the hostile window %s yields about %d samples, and the RSS bound compares four "+
			"quarter means: below %d samples this lane gates on warm-up against warm-up. "+
			"Raise HOSTILE_WINDOW_SECONDS to at least %d.",
			window, samples, hostileMinimumQuarters*4, hostileMinimumQuarters*4)
	}

	h := newHarness(t, lane.template)
	for _, warning := range lane.warnings {
		h.expectsWarning(warning, "this lane drives "+strconv.Itoa(connects)+
			" refused connections at the door on purpose, and the door names them under its "+
			"refusal-logging rule")
	}
	// The legitimate feeder, before the channel can be live: these three
	// templates leave it to the scenario (see hostileLane.feed).
	lane.feed(h)
	waitForLive(t, h, lane.tracks...)

	sampler := startSamplerFor(t, h, int(window.Seconds())+120, lane.tracks...)

	// The baseline: every reading the lane compares against, taken while the
	// channel is live on its legitimate feed and before the first hostile
	// connect.
	restartKey := fmt.Sprintf(`open_origin_channel_restarts_total{channel=%q}`, "ladder")
	producedKey := fmt.Sprintf(`open_origin_segments_produced_total{channel=%q,track=%q}`,
		"ladder", lane.tracks[0])
	// A channel is LIVE before it has produced anything: waitForLive reads the
	// state and the declared tracks, and the produced counter does not exist
	// until a segment has been *completed*, which is a segment duration later.
	// Measured — this lane's second run reached here 3 s after the feed started
	// and found the series absent. So the baseline waits for the thing it is a
	// baseline of, as an observation rather than as a sleep.
	h.WaitFor(60*time.Second, "the legitimate feed to complete its first segment",
		func() (bool, string, error) {
			value, ok, body, err := h.metric(producedKey)
			return ok && value > 0, body, err
		})

	baselineBody, _ := h.metrics()
	baseline := ParseMetrics(baselineBody)
	restartsBefore := baseline[restartKey]
	producedBefore, hasProduced := baseline[producedKey]
	if !hasProduced {
		t.Fatalf("the channel is live and %s is absent, so this lane cannot tell whether the "+
			"legitimate feed kept producing\n%s", producedKey, baselineBody)
	}
	refusalsBefore := refusalTotal(baseline)
	admissionBefore := admissionEvidenceOf(baseline, "ladder")

	// The connects, paced across the window. One goroutine so the pacing is
	// the pacing and not a thundering herd: this lane is about a source that
	// keeps arriving, not about the accept queue's depth, and a blast would
	// finish before the second quarter.
	var (
		attempted atomic.Int64
		refused   atomic.Int64
		unreached atomic.Int64
		admitted  atomic.Int64
	)
	tally := func(outcome hostileOutcome) {
		switch outcome {
		case hostileRefusedByTheDoor:
			refused.Add(1)
		case hostileNeverReachedTheDoor:
			unreached.Add(1)
		case hostileAdmitted:
			admitted.Add(1)
		}
	}
	if lane.canary != nil {
		for _, outcome := range lane.canary(t, h) {
			tally(outcome)
		}
	}

	interval := window / time.Duration(connects)
	started := time.Now()
	ticker := time.NewTicker(max(interval, time.Microsecond))
	defer ticker.Stop()

	// The legitimate feed is checked mid-run as well as at the end, so a lane
	// that killed the channel in its first minute says so then rather than
	// after four.
	midway := connects / 2
	var (
		producedMidway  float64
		admissionMidway admissionEvidence
	)

	for attempted.Load() < int64(connects) {
		<-ticker.C
		attempted.Add(1)
		tally(lane.connect(t, h))
		if int(attempted.Load()) == midway {
			value, ok, body, err := h.metric(producedKey)
			if err != nil || !ok || value <= producedBefore {
				t.Fatalf("halfway through %d hostile connects the legitimate feed had produced "+
					"%.0f segments against a baseline of %.0f (present=%t err=%v)\n%s",
					connects, value, producedBefore, ok, err, body)
			}
			producedMidway = value
			admissionMidway = admissionEvidenceOf(ParseMetrics([]byte(body)), "ladder")
		}
		if h.node.hasExited() {
			t.Fatalf("the node exited after %d hostile connects\n%s",
				attempted.Load(), processText(h.node))
		}
	}
	elapsed := time.Since(started)

	// The window is held open to the end even if the connects finished early,
	// because the sampler's quarters are the measurement and a lane that
	// stopped sampling when it stopped connecting would compare three quarters
	// of attack with one of quiet.
	if remaining := window - elapsed; remaining > 0 {
		time.Sleep(remaining)
	}

	// --- the verdict, in the order the criterion words it -------------------

	afterBody, _ := h.metrics()
	after := ParseMetrics(afterBody)

	stopProcess(sampler)
	rows := parseSamplerOutput(processText(sampler))
	growth := summariseGrowth(rows)

	evidence := map[string]any{
		"template": lane.template, "connects": connects, "window": window.String(),
		"elapsed": elapsed.String(), "attempted": attempted.Load(),
		"refused": refused.Load(), "unreached": unreached.Load(), "admitted": admitted.Load(),
		"restartsBefore": restartsBefore, "restartsAfter": after[restartKey],
		"producedBefore": producedBefore, "producedMidway": producedMidway,
		"producedAfter":  after[producedKey],
		"refusalsBefore": refusalsBefore, "refusalsAfter": refusalTotal(after),
		"admissionBefore": admissionBefore, "admissionMidway": admissionMidway,
		"admissionAfter": admissionEvidenceOf(after, "ladder"),
		"stateChanges":   strings.Count(processText(h.node), "type=state.change"),
		"growth":         growth, "samples": len(rows),
		"baselineMetrics": string(baselineBody), "metrics": string(afterBody),
	}
	dir := h.persistReport("hostile-"+lane.template, evidence)
	t.Logf("%d connects over %s at %s: %d refused at the door, %d never reached it, %d admitted; "+
		"%s; evidence in %s", connects, window, lane.template,
		refused.Load(), unreached.Load(), admitted.Load(), growth, dir)
	if len(admissionBefore.Inputs) == 0 {
		t.Logf("the %s door publishes no arrival-rate reading, so the input-label half of the "+
			"zero-admitted assertion is vacuous here; it rests on the channel reading LIVE and "+
			"never FILLER or STOPPED, production continuing, and format changes and adoptions "+
			"flat, all read at three instants", lane.template)
	}

	// One: zero panics, measured from outside — the process is alive and its
	// log carries none.
	if h.node.hasExited() {
		t.Fatalf("the node exited during the lane; evidence in %s", dir)
	}
	if log := processText(h.node); strings.Contains(strings.ToLower(log), "panic") {
		t.Fatalf("the node logged a panic under %d hostile connects; evidence in %s", connects, dir)
	}

	// And no line the node wrote carries a string the hostile peer chose
	// (#734, OPS-5).
	if strings.Contains(processText(h.node), hostileCanary) {
		t.Errorf("node.log carries the hostile peer's canary %q: a door logged a string the document "+
			"does not declare (OPS-5); evidence in %s", hostileCanary, dir)
	}

	// Two: the channel did not restart.
	if got := after[restartKey]; got != restartsBefore {
		t.Errorf("%s moved %.0f -> %.0f under %d hostile connects; evidence in %s",
			restartKey, restartsBefore, got, connects, dir)
	}

	// Three: zero admitted. Every connect was refused by the transport, the
	// node admitted no new source, and the legitimate feed's segments kept
	// coming throughout.
	if got := admitted.Load(); got != 0 {
		t.Errorf("%d of %d hostile connects were admitted; evidence in %s", got, connects, dir)
	}
	// And every one of them has to have *reached* the door, or the lane is a
	// smaller lane than it says it is. A shortfall is named rather than
	// tolerated: the first smoke run lost 20% of its connects to a shape the
	// peer's own library would not send, and a lane that shrugged at that would
	// have reported ten thousand while driving eight.
	if got := unreached.Load(); got != 0 {
		t.Errorf("%d of %d hostile connects never reached the door, so this lane drove %d and not "+
			"%d; every shape it sends must be one the wire can carry; evidence in %s",
			got, connects, connects-int(got), connects, dir)
	}
	admissionAfter := admissionEvidenceOf(after, "ladder")
	if !slices.Equal(admissionAfter.Inputs, admissionBefore.Inputs) {
		t.Errorf("the channel's inputs went from %v to %v under %d hostile connects, so one of "+
			"them was admitted; evidence in %s",
			admissionBefore.Inputs, admissionAfter.Inputs, connects, dir)
	}
	// Never displaced: the channel read LIVE, and never FILLER or STOPPED, at
	// every one of the three instants this lane reads. The latter two mean the
	// legitimate feed stopped arriving, which is what an admitted source
	// displacing it would look like; LIVE is the assertion #175 gave back — see
	// admissionEvidence for what it was weakened to and why.
	instants := []struct {
		when  string
		state admissionEvidence
	}{
		{"the baseline", admissionBefore},
		{"the end", admissionAfter},
	}
	if producedMidway > 0 {
		// Only when the midway read happened: a lane run at one or two
		// connects has no midpoint, and a zero-valued reading asserted as a
		// state would fail for never having been taken.
		instants = append(instants, struct {
			when  string
			state admissionEvidence
		}{"midway", admissionMidway})
	}
	for _, each := range instants {
		if each.state.Filler != 0 || each.state.Stopped != 0 {
			t.Errorf("at %s the channel read filler=%.0f stopped=%.0f; either means the "+
				"legitimate feed stopped reaching it, which is what a displaced publisher "+
				"looks like; evidence in %s", each.when, each.state.Filler, each.state.Stopped, dir)
		}
		if each.state.Live == 0 {
			t.Errorf("at %s the channel did not read LIVE (live=%.0f degraded=%.0f "+
				"filler=%.0f stopped=%.0f); evidence in %s", each.when, each.state.Live,
				each.state.Degraded, each.state.Filler, each.state.Stopped, dir)
		}
	}
	// And the state the three instants sampled has to be the only state the
	// channel ever published, which is the reading those three cannot take.
	//
	// A channel that oscillates LIVE ↔ DEGRADED at the poll cadence reads LIVE
	// at almost every instant anybody samples — #185 measured the eRTMP door
	// spending 974 ms of every second in LIVE while writing two timeline rows a
	// second — so the assertion above passes on a door whose steady state is a
	// flap, twice over in #163 and once more here. The timeline is where a flap
	// cannot hide: one `state.change` is the channel going LIVE and every row
	// after it is a change nothing in this lane asked for. Both defects this
	// lane's own history turned up were this shape (#175 on the CMAF-Ingest
	// door, #185 on the eRTMP one), and neither was caught by a sampled state.
	if rows := strings.Count(processText(h.node), "type=state.change"); rows != 1 {
		t.Errorf("the channel published %d state.change rows over %s, want 1 — the one that "+
			"opened it LIVE. A door whose state changes while it is fed legitimately "+
			"throughout is flapping, whatever the sampled reading says; evidence in %s",
			rows, window, dir)
	}
	if admissionAfter.FormatChanges != admissionBefore.FormatChanges ||
		admissionAfter.FormatAdoptions != admissionBefore.FormatAdoptions {
		t.Errorf("format changes moved %.0f -> %.0f and adoptions %.0f -> %.0f under %d hostile "+
			"connects; anything an intruder sent would land here; evidence in %s",
			admissionBefore.FormatChanges, admissionAfter.FormatChanges,
			admissionBefore.FormatAdoptions, admissionAfter.FormatAdoptions, connects, dir)
	}
	if got := after[producedKey]; got <= producedMidway || got <= producedBefore {
		t.Errorf("%s read %.0f at the baseline, %.0f midway and %.0f at the end; the legitimate "+
			"feed has to keep producing throughout; evidence in %s",
			producedKey, producedBefore, producedMidway, got, dir)
	}

	// Four: the refusal counter advanced by the connect count. Equality and not
	// "at least", because a door that refused twice per connect would be
	// double-counting and that is exactly what #158's own limiter fix was
	// about.
	if advanced := refusalTotal(after) - refusalsBefore; int(advanced) != int(refused.Load()) {
		t.Errorf("open_origin_ingest_refusals_total advanced by %.0f and %d connects were refused at "+
			"the door; a door that refused twice per connect would be double-counting, which is "+
			"what one of #158's own fixes was about; evidence in %s",
			advanced, refused.Load(), dir)
	}
	// And every one of them landed under this door's transport label and one of
	// the reasons this lane's shape earns — the closed label set MON-12 asks
	// for, read off a series ten thousand distinct hostile inputs moved.
	for series, value := range after {
		if !strings.HasPrefix(series, "open_origin_ingest_refusals_total{") {
			continue
		}
		if value <= baseline[series] {
			continue
		}
		reason := labelOf(series, "reason")
		if !slices.Contains(lane.reasons, reason) {
			t.Errorf("the refusals landed under reason %q, which this lane does not expect "+
				"(%v); a reason off the wire is MON-12's cardinality leak; evidence in %s",
				reason, lane.reasons, dir)
		}
	}

	// Five: flat, against the three bounds every growth-gating lane in this
	// tree shares.
	if len(rows) < int(window.Seconds())/2 {
		t.Fatalf("the sampler produced %d rows over %s, too few to be a memory series; "+
			"evidence in %s", len(rows), window, dir)
	}
	for _, finding := range growth.findings() {
		t.Errorf("%s over %d hostile connects; evidence in %s", finding, connects, dir)
	}
	// The fd series is the one that matters most on this lane — a door that
	// leaked a socket per refused connect would leak ten thousand — so a run
	// that could not read it fails rather than reporting a claim it did not
	// measure, exactly as filler-soak does.
	if !growth.fdsMeasured() {
		t.Errorf("the fd count was unreadable in %d of %d samples, so this lane gates on two "+
			"series and not three; evidence in %s", growth.FDsUnreadable, growth.Samples, dir)
	}
	if !growth.goroutinesMeasured() {
		t.Errorf("the goroutine count was unreadable in %d of %d samples; evidence in %s",
			growth.GoroutinesUnreadable, growth.Samples, dir)
	}

	// Six: the teardown sweep.
	h.Close()
}

// --- the three hostile shapes ----------------------------------------------

// dialMalformedStreamID dials the node's SRT door with a streamid that cannot
// be a route.
//
// The passphrase is the lane's real one, which is deliberate: a wrong key would
// be refused by the key exchange before the streamid was ever read, and this
// lane is about the parser and not about encryption. So the connection gets as
// far as a peer that has authenticated and asked for a route that does not
// exist, which is the deepest a malformed streamid reaches.
func dialMalformedStreamID(t *testing.T, h *Harness) hostileOutcome {
	t.Helper()
	return dialStreamID(t, h, malformedStreamID())
}

// dialStreamID dials the node's SRT door with one streamid and the lane's key.
func dialStreamID(t *testing.T, h *Harness, streamID string) hostileOutcome {
	t.Helper()

	config := srt.DefaultConfig()
	config.StreamId = streamID
	config.Passphrase = srtLanePassphrase
	config.ConnectionTimeout = 3 * time.Second
	conn, err := srt.Dial("srt", fmt.Sprintf("127.0.0.1:%d", h.ports.SRT), config)
	if err == nil {
		// Admitted. Closed so the lane's own connection does not hold the
		// door's capacity while the failure is reported.
		_ = conn.Close()
		return hostileAdmitted
	}
	// A door rejection is what gosrt reports as "connection rejected"; anything
	// else — a local config validation, a dial that never completed — never
	// reached the door and must not be counted as one of its refusals.
	if strings.Contains(err.Error(), "rejected") {
		return hostileRefusedByTheDoor
	}
	return hostileNeverReachedTheDoor
}

// malformedStreamID is one of the shapes ING-4 names, chosen at random so that
// ten thousand connects are ten thousand distinct strings — which is the
// cardinality MON-12 is about, and what the lane's closed-label assertion reads.
//
// **Every shape here is one the wire can carry, and one that is not used to be.**
// The first smoke run sent `strings.Repeat("a", 600)` and lost 61 of 300
// connects, because the door's own cap *is* the protocol's — `maxStreamID` is
// `srt.MAX_STREAMID_SIZE` — and gosrt's `config.Validate` refuses to send a
// longer one (config.go:730), so `srt.Dial` failed locally and no packet left
// the process. The over-long refusal path is therefore unreachable from a
// conforming peer and is covered where it can be: `FuzzParseStreamID`'s
// `maxStreamID+1` seed and the parser's own table.
//
// What replaces it is the longest streamid the wire *will* carry that is still
// not a route — the cap exactly, with no separator in it — which reaches the
// same shape clause one byte below the length clause.
func malformedStreamID() string {
	suffix := randomToken(8)
	switch randomIndex(6) {
	case 0:
		return ""
	case 1:
		return "ladder"
	case 2:
		return "/" + suffix
	case 3:
		return "ladder/" + suffix + "/extra"
	case 4:
		return "#!::m=publish,r=" + suffix
	default:
		return strings.Repeat("a", srt.MAX_STREAMID_SIZE-len(suffix)) + suffix
	}
}

// dialWrongStreamKey publishes to the node's RTMP door with a stream key that
// is not the lane's.
//
// It uses gortmplib's own client, which is the one in-process RTMP publisher
// this repository has, and it uses it because nothing cheaper reaches the gate.
// A raw socket carrying a malformed handshake is refused by
// `ServerConn.Initialize` before the door has decided anything, and that path
// logs "an rtmp handshake did not complete" and **counts no refusal** — so a
// lane built on it would assert that the refusal counter advanced and watch it
// not move. The gate that counts is the publish action's, and reaching it means
// completing the handshake.
//
// Which is also the honest attack: an encoder with the wrong credential is a
// peer that completes a handshake, and the cost of that handshake is what the
// door's attempt bound exists for.
func dialWrongStreamKey(t *testing.T, h *Harness) hostileOutcome {
	t.Helper()

	// The app is the document's and is not a secret; the key is not the
	// lane's. Randomised so that ten thousand publishes present ten thousand
	// distinct credentials.
	return publishTo(t, fmt.Sprintf("rtmp://127.0.0.1:%d/%s#%s", h.ports.RTMP, rtmpLaneApp, randomToken(16)))
}

// publishTo publishes to one RTMP URL, whose fragment gortmplib sends as the
// stream key, and classifies what the door did with it.
func publishTo(t *testing.T, raw string) hostileOutcome {
	t.Helper()

	target, err := url.Parse(raw)
	if err != nil {
		// This lane's own URL is wrong, which is not the door's doing.
		t.Fatalf("building the publish URL: %v", err)
	}
	client := &gortmplib.Client{URL: target, Publish: true}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.Initialize(ctx); err != nil {
		// The door answers a wrong key by closing the connection, which the
		// client reports. A deadline that expired with nothing said is the one
		// shape that did not reach a decision.
		if errors.Is(err, context.DeadlineExceeded) {
			return hostileNeverReachedTheDoor
		}
		return hostileRefusedByTheDoor
	}
	// Admitted. Closed at once so the lane's own connection does not hold the
	// door's capacity while the failure is reported.
	client.Close()
	return hostileAdmitted
}

// postOversizeFragment POSTs a body whose first box declares far more than the
// door's per-fragment budget to a path under the lane's publishing point.
//
// The door refuses it at that box's header, before its payload is read: a
// request's declared Content-Length is not compared with the budget (#553),
// because the budget is per fragment and a request may carry many.
func postOversizeFragment(t *testing.T, h *Harness) hostileOutcome {
	t.Helper()

	// Random so that ten thousand POSTs are ten thousand distinct bodies.
	body := make([]byte, 64*1024)
	if _, err := rand.Read(body); err != nil {
		t.Fatalf("building the oversize body: %v", err)
	}
	// A moof header that declares 2 GiB, far more than the body holds and past
	// both the metadata box bound and defaultFragmentBudget.
	copy(body, []byte{0x7f, 0xff, 0xff, 0xff, 'm', 'o', 'o', 'f'})

	// Under the publishing point cmaf-ingest.cue.tmpl declares, and on the
	// track it declares: a path that routed nowhere would be refused by the
	// routing gate before the budget was ever consulted, which would make this
	// a lane about paths. The object name and the query are the peer's, and
	// carry the canary on every POST: whichever refusal this door logs must not
	// quote it (#734).
	url := fmt.Sprintf("http://127.0.0.1:%d/live/ladder/stream0/%s%s.cmfv?token=%s",
		h.ports.CMAFIngest, hostileCanary, randomToken(8), hostileCanary)
	request, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("building the oversize POST: %v", err)
	}
	request.ContentLength = int64(len(body))
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		// The door sets Connection: close on every refusal and answers a
		// status first, so a transport error here is a request that did not
		// get an answer.
		return hostileNeverReachedTheDoor
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, response.Body)
	if response.StatusCode >= 200 && response.StatusCode < 300 {
		return hostileAdmitted
	}
	return hostileRefusedByTheDoor
}

// --- readings ---------------------------------------------------------------

// refusalTotal is every series of the refusal family summed, which is what
// "advanced by 10 000" is a statement about: the door refused that many
// connections, whatever reason each one earned.
func refusalTotal(values map[string]float64) float64 {
	var total float64
	for series, value := range values {
		if strings.HasPrefix(series, "open_origin_ingest_refusals_total{") ||
			series == "open_origin_ingest_refusals_total" {
			total += value
		}
	}
	return total
}

// admissionEvidence is what an admitted source would move, gathered as one
// reading so the lane can compare it before and after.
//
// There is no `open_origin_sources_admitted_total`, and asserting the absence of a
// SourceConnected *log line* would be exactly the mistake the analysis warned
// about: a refused connect logs a refusal, and an admitted one might log
// nothing. So this is the set of things a source that actually got in would have
// to move — the channel would leave LIVE if a publisher were displaced, a new
// input would appear as a new label value on the ingest families, and anything
// the intruder sent would register as a format change or an adoption at the
// ingest edge.
type admissionEvidence struct {
	// Live is the channel's LIVE indicator, and the lane asserts on it at every
	// instant it reads.
	//
	// **It was weakened to FILLER-or-STOPPED for one task and is back**, and
	// both halves of that are a measurement rather than a preference. The
	// CMAF-Ingest lane's channel oscillated LIVE ↔ DEGRADED about once a second
	// with `track_missing` toggling, while its input stayed connected, both
	// tracks stayed fresh and production continued — 322 state changes over a
	// four-minute run at 10 000 hostile connects, and 263 over the same window
	// at 20, against 1 apiece on the SRT and RTMP lanes. That made the flapping
	// this door's steady state rather than the hostile load's doing, so the
	// assertion stood down to what could still be read: the legitimate publisher
	// was never *displaced*.
	//
	// #175 is what it was. A CMAF-Ingest track arrives a whole segment at a
	// time, and neither of presence.go's two clauses had ever been shown that
	// delivery shape — the silence threshold sits below d by construction and
	// missingLag is two, which is exactly what one delivery in flight ahead of a
	// track reaches. Both are sized for it now, this lane reads 1 state change
	// over a flat window on all three doors, and the assertion is a reading of
	// LIVE again.
	//
	// **It is no longer the lane's only reading of the channel's state, and
	// #185 is why.** A sampled LIVE cannot see a flap: the eRTMP door spent
	// 974 ms of every second LIVE while changing state twice a second, so this
	// field read 1 on a channel nobody should have called healthy. The lane now
	// also counts the `state.change` rows the channel wrote, which is the
	// reading both of this lane's defects were found by hand with.
	Live float64 `json:"live"`

	// Degraded, Filler and Stopped are the other three content states.
	//
	// FILLER and STOPPED stay asserted beside LIVE rather than being folded into
	// it, because they say something LIVE's absence does not: both mean the real
	// feed stopped reaching the channel, which is what a displaced publisher
	// looks like, and naming them is what tells a reader of a failure which of
	// the two happened.
	Degraded float64 `json:"degraded"`
	Filler   float64 `json:"filler"`
	Stopped  float64 `json:"stopped"`

	// Inputs is every `input=` label value the ingest families carry for this
	// channel, sorted. A source admitted to a channel gets a branch, and a
	// branch reports under its input's name.
	//
	// **It is empty on two of the three doors, and that is a fact about the
	// meter rather than about this lane.** The ingest families are the arrival
	// meter's, and an access-unit producer has no datagrams to count — so an
	// eRTMP publish and a CMAF-Ingest POST publish no rate reading at all (#158
	// recorded this). On those two doors this reading is vacuous and the three
	// below are what carry the claim; the lane logs which was which so a reader
	// is not left assuming all four spoke.
	//
	// `/api/streams`' own inputs block used to be absent with it and no longer
	// is: #166 built that block from the channel's *declared* inputs rather
	// than from the readings, so an input with no meter is listed with its
	// transport and routing key and simply carries no rate. This series is
	// still the meter's, which is why the sentence above still holds here.
	Inputs []string `json:"inputs"`

	// FormatChanges and FormatAdoptions are what anything the intruder managed
	// to send would land in: a change counted at the ingest edge, or a
	// Configuration opened for it.
	FormatChanges   float64 `json:"formatChanges"`
	FormatAdoptions float64 `json:"formatAdoptions"`
}

func admissionEvidenceOf(values map[string]float64, channel string) admissionEvidence {
	evidence := admissionEvidence{}
	inputs := map[string]bool{}
	for series, value := range values {
		switch {
		case series == fmt.Sprintf(`open_origin_channel_state{channel=%q,state="LIVE"}`, channel):
			evidence.Live = value
		case series == fmt.Sprintf(`open_origin_channel_state{channel=%q,state="DEGRADED"}`, channel):
			evidence.Degraded = value
		case series == fmt.Sprintf(`open_origin_channel_state{channel=%q,state="FILLER"}`, channel):
			evidence.Filler = value
		case series == fmt.Sprintf(`open_origin_channel_state{channel=%q,state="STOPPED"}`, channel):
			evidence.Stopped = value
		case strings.HasPrefix(series, "open_origin_format_changes_total{"):
			evidence.FormatChanges += value
		case strings.HasPrefix(series, "open_origin_format_adoptions_total{"):
			evidence.FormatAdoptions += value
		case strings.HasPrefix(series, "open_origin_ingest_bitrate_bps{"),
			strings.HasPrefix(series, "open_origin_ingest_datagrams_per_second{"),
			strings.HasPrefix(series, "open_origin_ingest_rate_age_seconds{"):
			if labelOf(series, "channel") == channel {
				if input := labelOf(series, "input"); input != "" {
					inputs[input] = true
				}
			}
		}
	}
	for input := range inputs {
		evidence.Inputs = append(evidence.Inputs, input)
	}
	slices.Sort(evidence.Inputs)
	return evidence
}

// randomToken is n bytes of randomness as lower-case hex, for the hostile
// shapes that need to be distinct from each other.
func randomToken(n int) string {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		return "0000000000000000"
	}
	return fmt.Sprintf("%x", raw)
}

// randomIndex is a uniform index below n, from the same source.
func randomIndex(n int) int {
	raw := make([]byte, 1)
	if _, err := rand.Read(raw); err != nil {
		return 0
	}
	return int(raw[0]) % n
}
