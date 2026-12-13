package monitor

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/testsupport"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// MON-5's surfacing half, asserted the way the rest of this surface is: against
// a scripted snapshot, so a body is a pure function of what the stages reported
// and no test needs a transport stream to pin a rendering.
//
// The scripted clock the control handler runs on is 2026-08-14T11:00:00Z
// (handler_test.go), and every instant below is expressed against it.

var nodeNow = time.Date(2026, time.August, 14, 11, 0, 0, 0, time.UTC)

// TestStreamsCarriesServiceAndProgrammeInformation pins the shapes a channel can
// be in at once: an SDT and the hourly default, an SDT and an XMLTV schedule,
// and no SDT. They are one body rather than three because the distinction that
// matters is between the entries — a reader has to be able to see that ch-quiet
// has no service key at all while ch-named has one, and that every declared
// channel has a programme block whatever its inputs carry.
func TestStreamsCarriesServiceAndProgrammeInformation(t *testing.T) {
	handler, deps := control(t, declaring(map[api.ChannelID]string{
		"ch-named": "",
		"ch-scheduled": xmltvSchedule(t, "5m",
			xmltvEntry{"Nyheterna", nodeNow.Add(-30 * time.Minute), nodeNow.Add(15 * time.Minute)},
			xmltvEntry{"Vädret", nodeNow.Add(15 * time.Minute), nodeNow.Add(30 * time.Minute)}),
		"ch-quiet": "",
	}), scripted{running("ch-named"), running("ch-scheduled"), running("ch-quiet")})

	announcing(deps, "ch-named", 1, "Kanal Ett", "Eyevinn", 2*time.Second)
	announcing(deps, "ch-scheduled", 42, "Kanal Två", "Eyevinn", time.Second)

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
	for _, key := range []string{`"service"`, `"service_id"`} {
		if strings.Contains(body, key) {
			t.Errorf("a channel carrying no SDT serves %s:\n%s", key, body)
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

	// The same instant's snapshot, judged against the same bound, on a channel
	// whose multiplex is still talking. The two entries together are what makes
	// the flag evidence rather than a constant.
	announcing(deps, "ch-fresh", 2, "Kanal Två", "Eyevinn", 29*time.Second)

	testgolden.Assert(t, "stale-service", do(t, handler, http.MethodGet, "/api/streams", nil).Body.Bytes())
}

// TestAServiceIsStaleJustPastThirtySecondsAndNotBefore pins the bound itself.
// The golden above reads a service 29 s old as fresh and one 90 s old as stale,
// so a bound anywhere from 30 s to 89 s passes it. The 30 s is fifteen missed
// repetitions of an SDT actual, whose maximum interval ETSI TR 101 211 puts at
// 2 s; it is written out here and not taken from serviceStaleAfter, which a
// moved constant would agree with. The comparison is strict: a readout exactly
// 30 s old is still fresh.
func TestAServiceIsStaleJustPastThirtySecondsAndNotBefore(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{running("ch-30"), running("ch-31")})
	announcing(deps, "ch-30", 1, "Kanal Ett", "Eyevinn", 30*time.Second)
	announcing(deps, "ch-31", 2, "Kanal Två", "Eyevinn", 31*time.Second)

	var body streamsResponse
	if err := json.Unmarshal(do(t, handler, http.MethodGet, "/api/streams", nil).Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	stale := map[string]bool{}
	for _, channel := range body.Channels {
		if channel.Service == nil {
			t.Fatalf("channel %s serves no service block", channel.ID)
		}
		stale[channel.ID] = channel.Service.Stale
	}
	if len(stale) != 2 || stale["ch-30"] || !stale["ch-31"] {
		t.Errorf("stale by channel = %v, want a 30 s readout fresh and a 31 s readout stale", stale)
	}
}

// TestTheHourlyDefaultIsNowAndNextWithNoEIT is #1294's criterion 1: a channel
// that declares no schedule serves the hourly default's now and next, read off
// nothing its inputs carry — here an SDT and no EIT at all. The default reads
// nothing, so it is observed at the snapshot's own instant and is never stale.
func TestTheHourlyDefaultIsNowAndNextWithNoEIT(t *testing.T) {
	handler, deps := control(t, declaring(map[api.ChannelID]string{"svt1": ""}), scripted{running("svt1")})
	announcing(deps, "svt1", 1, "SVT1 HD", "Sveriges Television", time.Second)

	got := programmeOf(t, handler, "svt1")
	want := &programmeBlock{
		Now:        &programmeEntry{Title: "svt1 11:00", Start: "2026-08-14T11:00:00Z", DurationMS: 3_600_000},
		Next:       &programmeEntry{Title: "svt1 12:00", Start: "2026-08-14T12:00:00Z", DurationMS: 3_600_000},
		ObservedAt: "2026-08-14T11:00:00Z",
	}
	if got == nil || *got.Now != *want.Now || *got.Next != *want.Next ||
		got.ObservedAt != want.ObservedAt || got.Stale {
		t.Fatalf("programme = %s, want %s", render(got), render(want))
	}
}

// TestPastTheSchedulesLastEntryTheBlockHasNoNowAndNoNext is criterion 3: a file
// whose last programme has ended has nothing on air and nothing next, and says
// so with a block that has an observed_at and neither entry, never the last
// title held over.
func TestPastTheSchedulesLastEntryTheBlockHasNoNowAndNoNext(t *testing.T) {
	handler, _ := control(t, declaring(map[api.ChannelID]string{
		"svt1": xmltvSchedule(t, "15m", xmltvEntry{"Rapport", nodeNow.Add(-time.Hour), nodeNow.Add(-time.Minute)}),
	}), scripted{running("svt1")})

	got := programmeOf(t, handler, "svt1")
	if got == nil || got.Now != nil || got.Next != nil || got.ObservedAt != "2026-08-14T11:00:00Z" {
		t.Fatalf("programme = %s, want a block observed at 11:00:00Z with no now and no next", render(got))
	}
}

// TestAScheduleReadOlderThanTwiceItsRefreshIsStale is criterion 4: a file the
// node last read good more than 2 × refresh ago is served stale, and
// open_origin_schedule_age_seconds says how old it is (decision, user,
// 2026-10-22). One missed rewrite is not stale; the bound is exclusive, as
// goneStale's is. The hourly default is 0 and never stale, and an XMLTV file
// never read good has neither a block nor a series.
func TestAScheduleReadOlderThanTwiceItsRefreshIsStale(t *testing.T) {
	schedules := schedule.NewSchedules(nil)
	channels := scripted{running("svt1"), running("hourly"), running("unread")}
	handler, deps := control(t, declaring(map[api.ChannelID]string{
		"svt1":   xmltvSchedule(t, "15m", xmltvEntry{"Rapport", nodeNow.Add(-time.Hour), nodeNow.Add(24 * time.Hour)}),
		"hourly": "",
		"unread": `xmltv: {file: "/nonexistent/epg.xml", channel: "epg", refresh: "15m"}`,
	}), channels, func(o *Options) { o.Schedules = schedules })
	deps.Metrics.RegisterSchedules(channels, deps.Store, schedules, deps.Clock)

	if got := programmeOf(t, handler, "svt1"); got == nil || got.Stale || got.Now == nil || got.Now.Title != "Rapport" {
		t.Fatalf("a schedule read just now = %s, want Rapport on air, not stale", render(got))
	}

	deps.Clock.Advance(30 * time.Minute)
	if got := programmeOf(t, handler, "svt1"); got == nil || got.Stale || got.ObservedAt != "2026-08-14T11:00:00Z" {
		t.Errorf("a read exactly 2 × refresh old = %s, want observed at 11:00:00Z and not stale", render(got))
	}

	deps.Clock.Advance(time.Second)
	if got := programmeOf(t, handler, "svt1"); got == nil || !got.Stale || got.Now == nil || got.Now.Title != "Rapport" {
		t.Errorf("a read 2 × refresh + 1 s old = %s, want Rapport still served, stale", render(got))
	}
	if got := programmeOf(t, handler, "hourly"); got == nil || got.Stale || got.ObservedAt != "2026-08-14T11:30:01Z" {
		t.Errorf("the hourly default = %s, want observed at the snapshot's instant and never stale", render(got))
	}
	if got := programmeOf(t, handler, "unread"); got != nil {
		t.Errorf("an XMLTV file never read good serves %s, want no block", render(got))
	}

	exported := exposition(t, deps.Metrics)
	for _, line := range []string{
		`open_origin_schedule_age_seconds{channel="svt1"} 1801`,
		`open_origin_schedule_age_seconds{channel="hourly"} 0`,
	} {
		if !strings.Contains(exported, line+"\n") {
			t.Errorf("/metrics does not carry %s:\n%s", line, exported)
		}
	}
	if strings.Contains(exported, `open_origin_schedule_age_seconds{channel="unread"}`) {
		t.Errorf("an XMLTV file never read good has an age series:\n%s", exported)
	}
}

// TestABrokenScheduleKeepsNowAndNextWhileItsAgeRisesToStale is SC-4 as one
// scenario (#1404 criterion 5): the file is read good, then rewritten broken;
// the failed read keeps now and next on /api/streams while the clock moves on,
// open_origin_schedule_age_seconds rises from the good read, and past twice
// refresh the same block turns stale, still serving the last good read.
func TestABrokenScheduleKeepsNowAndNextWhileItsAgeRisesToStale(t *testing.T) {
	var logged lockedBuffer
	schedules := schedule.NewSchedules(slog.New(slog.NewTextHandler(&logged, nil)))
	channels := scripted{running("svt1")}
	handler, deps := control(t, declaring(map[api.ChannelID]string{
		"svt1": xmltvSchedule(t, "15m",
			xmltvEntry{"Rapport", nodeNow.Add(-time.Hour), nodeNow.Add(time.Hour)},
			xmltvEntry{"Sportnytt", nodeNow.Add(time.Hour), nodeNow.Add(2 * time.Hour)}),
	}), channels, func(o *Options) { o.Schedules = schedules })
	deps.Metrics.RegisterSchedules(channels, deps.Store, schedules, deps.Clock)

	cfg, _ := deps.Store.Current()
	file := cfg.Channels["svt1"].Schedule.XMLTV.File
	if err := os.WriteFile(file, []byte("not XMLTV at all"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, nodeNow, nodeNow); err != nil {
		t.Fatal(err)
	}
	deps.Clock.Advance(schedule.PollInterval)
	if !deps.Clock.SettleTicks(testsupport.WaitCap(t)) {
		t.Fatal("the poll loop had not finished its poll within the wait cap")
	}
	if !strings.Contains(logged.String(), "level=WARN") {
		t.Fatalf("the poll of the broken rewrite logged no WARN line:\n%s", logged.String())
	}

	for _, step := range []struct {
		advance time.Duration
		age     string
		stale   bool
	}{
		{0, "30", false},
		{30*time.Minute + time.Second - schedule.PollInterval, "1801", true},
	} {
		deps.Clock.Advance(step.advance)
		got := programmeOf(t, handler, "svt1")
		if got == nil || got.Now == nil || got.Now.Title != "Rapport" || got.Next == nil ||
			got.Next.Title != "Sportnytt" || got.ObservedAt != "2026-08-14T11:00:00Z" || got.Stale != step.stale {
			t.Errorf("%s after the good read: programme = %s, want Rapport now, Sportnytt next, observed at "+
				"11:00:00Z, stale %t", step.age, render(got), step.stale)
		}
		if line := `open_origin_schedule_age_seconds{channel="svt1"} ` + step.age; !strings.Contains(exposition(t, deps.Metrics), line+"\n") {
			t.Errorf("/metrics does not carry %s", line)
		}
	}
}

// lockedBuffer is a log destination a poll loop writes while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestOnlyAChannelThatHasRunServesItsSchedule pins the narrowing #1402 made:
// an XMLTV file is read only by the poll loop its channel's stage runs, and the
// handler reads no file, so a rejected channel and an admitted one whose
// stages never started serve no programme block and no age series, while one
// that has run serves both.
func TestOnlyAChannelThatHasRunServesItsSchedule(t *testing.T) {
	schedules := schedule.NewSchedules(nil)
	inLifecycle := func(id api.ChannelID, lifecycle hub.Lifecycle) hub.State {
		state := running(id)
		state.Lifecycle = lifecycle
		return state
	}
	channels := scripted{
		running("svt1"),
		inLifecycle("refused", hub.LifecycleRejected),
		inLifecycle("waiting", hub.LifecycleAdmitted),
	}
	entry := xmltvEntry{"Rapport", nodeNow.Add(-time.Hour), nodeNow.Add(time.Hour)}
	handler, deps := control(t, declaring(map[api.ChannelID]string{
		"svt1":    xmltvSchedule(t, "15m", entry),
		"refused": xmltvSchedule(t, "15m", entry),
		"waiting": xmltvSchedule(t, "15m", entry),
	}), channels, func(o *Options) { o.Schedules = schedules })
	deps.Metrics.RegisterSchedules(channels, deps.Store, schedules, deps.Clock)

	if got := programmeOf(t, handler, "svt1"); got == nil || got.Now == nil || got.Now.Title != "Rapport" {
		t.Errorf("a running channel serves %s, want Rapport on air", render(got))
	}
	exported := exposition(t, deps.Metrics)
	for _, id := range []string{"refused", "waiting"} {
		if got := programmeOf(t, handler, id); got != nil {
			t.Errorf("channel %s, which never ran, serves %s, want no block", id, render(got))
		}
		if series := fmt.Sprintf(`open_origin_schedule_age_seconds{channel=%q}`, id); strings.Contains(exported, series) {
			t.Errorf("channel %s, which never ran, has %s:\n%s", id, series, exported)
		}
	}
}

// render is a block as JSON, for a failure message.
func render(block *programmeBlock) string {
	out, _ := json.Marshal(block)
	return string(out)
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

	handler, deps := control(t, declaring(map[api.ChannelID]string{
		"ch-named": xmltvSchedule(t, "5m", xmltvEntry{title, nodeNow.Add(-time.Minute), nodeNow.Add(time.Hour)}),
	}), scripted{running("ch-named")})
	announcing(deps, "ch-named", 1, name, provider, time.Second)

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

// declaring loads a configuration declaring each channel on a UDP input of its
// own, with the schedule block given for it: "" declares none, the hourly
// default.
func declaring(schedules map[api.ChannelID]string) func(...config.Source) (*config.Config, error) {
	return func(sources ...config.Source) (*config.Config, error) {
		var document strings.Builder
		for port, id := range slices.Sorted(maps.Keys(schedules)) {
			fmt.Fprintf(&document, `channels: %q: inputs: main: {
	address: {transport: "udp", host: "127.0.0.1", port: %d}
	tracks: [{name: "v720", kind: "video", bandwidth: 3_000_000}]
}
`, id, 5000+port)
			if block := schedules[id]; block != "" {
				fmt.Fprintf(&document, "channels: %q: schedule: %s\n", id, block)
			}
		}
		return config.Load(append(sources, config.FromBytes("config.cue", []byte(document.String())))...)
	}
}

// xmltvEntry is one programme an XMLTV file under test holds.
type xmltvEntry struct {
	title    string
	from, to time.Time
}

// xmltvSchedule writes an XMLTV file holding entries and returns the schedule
// block declaring it, rewritten every refresh.
func xmltvSchedule(t *testing.T, refresh string, entries ...xmltvEntry) string {
	t.Helper()
	const layout = "20060102150405 -0700"
	var file strings.Builder
	file.WriteString("<tv>")
	for _, entry := range entries {
		fmt.Fprintf(&file, `<programme channel="epg" start="%s" stop="%s"><title>`,
			entry.from.UTC().Format(layout), entry.to.UTC().Format(layout))
		_ = xml.EscapeText(&file, []byte(entry.title))
		file.WriteString("</title></programme>")
	}
	file.WriteString("</tv>")
	path := filepath.Join(t.TempDir(), "epg.xml")
	if err := os.WriteFile(path, []byte(file.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`xmltv: {file: %q, channel: "epg", refresh: %q}`, path, refresh)
}

// programmeOf is one channel's programme block off /api/streams, nil when it has
// none.
func programmeOf(t *testing.T, handler http.Handler, id string) *programmeBlock {
	t.Helper()
	var body streamsResponse
	if err := json.Unmarshal(do(t, handler, http.MethodGet, "/api/streams", nil).Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	for _, channel := range body.Channels {
		if channel.ID == id {
			return channel.Programme
		}
	}
	t.Fatalf("no channel %q in /api/streams", id)
	return nil
}
