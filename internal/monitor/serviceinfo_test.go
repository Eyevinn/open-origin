package monitor

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// MON-5's surfacing half, asserted the way the rest of this surface is: against
// a scripted snapshot, so a body is a pure function of what the stages reported
// and no test needs a transport stream to pin a rendering.
//
// The scripted clock the control handler runs on is 2026-08-14T11:00:00Z
// (handler_test.go), and every instant below is expressed against it.

var nodeNow = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

// TestStreamsCarriesServiceAndProgrammeInformation pins the three shapes a
// channel can be in at once: nothing announced, a service with no schedule, and
// both. They are one body rather than three because the distinction that matters
// is between the entries — a reader has to be able to see that ch-quiet has no
// service key at all while ch-named has one.
func TestStreamsCarriesServiceAndProgrammeInformation(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{
		running("ch-named"), running("ch-scheduled"), running("ch-quiet"),
	})

	announcing(deps, "ch-named", 1, "Kanal Ett", "Eyevinn", 2*time.Second)

	announcing(deps, "ch-scheduled", 42, "Kanal Två", "Eyevinn", time.Second)
	scheduling(deps, "ch-scheduled", false, "Nyheterna",
		nodeNow.Add(-30*time.Minute), 45*time.Minute, time.Second)
	scheduling(deps, "ch-scheduled", true, "Vädret",
		nodeNow.Add(15*time.Minute), 15*time.Minute, time.Second)

	response := do(t, handler, http.MethodGet, "/api/streams", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("/api/streams = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	testgolden.Assert(t, "service-and-programme", response.Body.Bytes())
}

// TestAChannelCarryingNoSDTHasNoServiceKeyAtAll is the absent-versus-empty rule
// stated as an assertion rather than left to a golden's shape.
//
// A present-and-empty block is worse than no block: it says the multiplex was
// asked and answered with nothing, when in truth it was never heard from. That
// is the same distinction heartbeat_age_ms has drawn since M0, and it is the one
// an operator uses to tell "this stream carries no SI" from "this stream's SI
// says the service has no name".
func TestAChannelCarryingNoSDTHasNoServiceKeyAtAll(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{running("ch-quiet")})
	producing(deps, "ch-quiet", ChannelLive, map[api.TrackID]time.Duration{"v1080": time.Second})

	body := do(t, handler, http.MethodGet, "/api/streams", nil).Body.String()
	for _, key := range []string{`"service"`, `"programme"`, `"service_id"`, `"now"`} {
		if strings.Contains(body, key) {
			t.Errorf("a channel carrying no SDT and no EIT serves %s:\n%s", key, body)
		}
	}
}

// TestAServiceTheStreamStoppedRepeatingIsMarkedStale. A stream that stops
// carrying an SDT leaves its last section behind, and a surface with no bound
// would serve that name as current forever. It is flagged rather than dropped:
// the name a multiplex published a minute ago is still the best answer to "what
// is this channel", and dropping it silently would replace a stale fact with no
// fact and tell an operator nothing about which happened.
func TestAServiceTheStreamStoppedRepeatingIsMarkedStale(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{running("ch-named"), running("ch-fresh")})

	announcing(deps, "ch-named", 1, "Kanal Ett", "Eyevinn", 90*time.Second)
	scheduling(deps, "ch-named", false, "Nyheterna",
		nodeNow.Add(-10*time.Minute), time.Hour, 90*time.Second)

	// The same instant's snapshot, judged against the same bound, on a channel
	// whose multiplex is still talking. The two entries together are what makes
	// the flag evidence rather than a constant.
	announcing(deps, "ch-fresh", 2, "Kanal Två", "Eyevinn", 29*time.Second)

	testgolden.Assert(t, "stale-service", do(t, handler, http.MethodGet, "/api/streams", nil).Body.Bytes())
}

// TestAFinishedProgrammeIsNotStillOnAir is the rollover rule.
//
// ch-rolled is the ordinary case at a junction: the multiplex is still repeating
// its present/following table, the table still names the programme that ended
// half an hour ago, and the following event's window has opened. The readout
// rolls, so "now" is what is actually on.
//
// ch-ended is the case with nowhere to roll to: the present event has finished
// and the following one has not begun. There is then nothing that is on air, and
// the honest body says so — an observed_at with no now — rather than keeping the
// finished programme because it is the only one it has.
func TestAFinishedProgrammeIsNotStillOnAir(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{running("ch-rolled"), running("ch-ended")})

	scheduling(deps, "ch-rolled", false, "Nyheterna",
		nodeNow.Add(-90*time.Minute), 30*time.Minute, 2*time.Second)
	scheduling(deps, "ch-rolled", true, "Vädret",
		nodeNow.Add(-60*time.Minute), 90*time.Minute, 2*time.Second)

	scheduling(deps, "ch-ended", false, "Nyheterna",
		nodeNow.Add(-90*time.Minute), 30*time.Minute, 2*time.Second)
	scheduling(deps, "ch-ended", true, "Vädret",
		nodeNow.Add(30*time.Minute), 15*time.Minute, 2*time.Second)

	testgolden.Assert(t, "rolled-over-programme",
		do(t, handler, http.MethodGet, "/api/streams", nil).Body.Bytes())
}

// TestAProgrammeWithNoStatedWindowIsNeitherEndedNorPromoted. A multiplex that
// gives an event no start or no duration has said "I do not know", and inventing
// a window from it would retire a programme that is still on air or promote one
// that has not begun (psi.Event keeps the two zeroes distinct from a real zero
// for exactly this reason).
func TestAProgrammeWithNoStatedWindowIsNeitherEndedNorPromoted(t *testing.T) {
	noWindow := ProgrammeReading{Title: "Nyheterna"}
	if noWindow.Ended(nodeNow) {
		t.Error("an event with no stated window is reported as ended")
	}
	if noWindow.Started(nodeNow) {
		t.Error("an event with no stated start is reported as started")
	}

	openEnded := ProgrammeReading{Title: "Valvaka", Start: nodeNow.Add(-6 * time.Hour)}
	if openEnded.Ended(nodeNow) {
		t.Error("an event with a start and no duration is reported as ended")
	}
	if !openEnded.Started(nodeNow) {
		t.Error("an event whose start has passed is not reported as started")
	}
}

// TestServiceNamesNeverBecomeMetricLabels is MON-12 as a test rather than as a
// review habit.
//
// A service name is operator-authored nowhere: it arrives from the network, it
// changes when a multiplex is re-planned, and a fleet reading a hundred streams
// would mint a series per distinct name. Putting one on a counter is the
// cardinality failure the requirement names, and it is the kind that is invisible
// until a Prometheus falls over — so the assertion is that the strings reach the
// body and reach nothing else.
func TestServiceNamesNeverBecomeMetricLabels(t *testing.T) {
	const name = "Kanal Ett"
	const provider = "Eyevinn"
	const title = "Nyheterna"

	handler, deps := control(t, config.Load, scripted{running("ch-named")})
	announcing(deps, "ch-named", 1, name, provider, time.Second)
	scheduling(deps, "ch-named", false, title, nodeNow.Add(-time.Minute), time.Hour, time.Second)

	body := do(t, handler, http.MethodGet, "/api/streams", nil).Body.String()
	for _, text := range []string{name, provider, title} {
		if !strings.Contains(body, text) {
			t.Fatalf("/api/streams does not carry %q, so this test is asserting nothing:\n%s", text, body)
		}
	}

	// The health collector is scraped directly rather than through the control
	// handler's own /metrics. The handler's registry carries only the channel
	// collector, so a scrape of it would pass this assertion whatever the health
	// collector did with a service name — which is exactly how the first version
	// of this test passed the mutation it was written to catch.
	exported := scrape(t, deps.Health)
	for _, text := range []string{name, provider, title} {
		if strings.Contains(exported, text) {
			t.Errorf("%q reached /metrics; free text off the network is body and page "+
				"content only (MON-12):\n%s", text, exported)
		}
	}
}

// TestFreeTextFromTheNetworkIsBoundedAndControlFree.
//
// internal/demux/psi decodes a name and deliberately does not bound it — its own
// argument is that the length of an unreadable field is the last true thing left
// about it. This is the boundary where the fact stops being a parse and becomes
// something a person reads, so it is where the bound goes.
func TestFreeTextFromTheNetworkIsBoundedAndControlFree(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"a NUL in the middle of a name", "Kanal\x00Ett", "KanalEtt"},
		{"an escape sequence", "\x1b[31mKanal", "[31mKanal"},
		{"a newline the DVB decoder emits for CR/LF", "Kanal\nEtt", "KanalEtt"},
		{"a right-to-left override", "Kanal\u202eEtt", "KanalEtt"},
		{"a zero-width joiner", "Kanal\u200dEtt", "KanalEtt"},
		{"a name at the bound", strings.Repeat("k", maxNameRunes), strings.Repeat("k", maxNameRunes)},
		{"a name past it", strings.Repeat("k", maxNameRunes+1), strings.Repeat("k", maxNameRunes) + ellipsis},
		{"ordinary text is untouched", "Kanal Ett — Sverige", "Kanal Ett — Sverige"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := sanitise(c.raw); got != c.want {
				t.Errorf("sanitise(%q) = %q, want %q", c.raw, got, c.want)
			}
		})
	}
}

// --- fixtures -------------------------------------------------------------

func running(id api.ChannelID) hub.State {
	return hub.State{
		ID: id, Lifecycle: hub.LifecycleRunning,
		ConfigHash: "a12f9c04", Since: stateEpoch,
	}
}

// announcing scripts what a multiplex published about one channel's service,
// through the Reporter the ingest branch reports through — so a test sets up
// what a stream actually does to the published state rather than filling a fake.
func announcing(
	deps dependencies, id api.ChannelID, service uint16, name, provider string, ago time.Duration,
) {
	deps.Health.Channel(id).ServiceObserved(service, name, provider, deps.Clock.Now().Add(-ago))
}

// scheduling scripts one half of a channel's EIT present/following readout.
func scheduling(
	deps dependencies, id api.ChannelID, following bool, title string,
	start time.Time, window, ago time.Duration,
) {
	deps.Health.Channel(id).ProgrammeObserved(
		following, title, start, window, deps.Clock.Now().Add(-ago))
}
