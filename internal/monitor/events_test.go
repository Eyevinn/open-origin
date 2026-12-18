package monitor

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/internal/timeline"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The events route (operator console FR-3, #1509) over a scripted timeline:
// the span it answers, what was in force when it began, the order, the codec's
// payload and the sentence per event, the newest-N bound, and the refusals.
// The window golden is also the fixture timeline.test.mjs lays its bar out
// from.

// pageEpoch is when the fixture channel started: before the scripted clock,
// which is what a real snapshot looks like, so an age reads as an age and not
// as "in 2m03s".
var pageEpoch = time.Date(2026, time.August, 14, 10, 0, 0, 0, time.UTC)

// The narrow read interface really is satisfied by the timeline this node runs,
// rather than only by a fake shaped like it.
var _ ChannelEvents = (*timeline.InProcess)(nil)

// appendEvents writes a scripted history through the same fenced session the
// media stages append through, so what a test sets up is what a channel's own
// writer would have produced.
func appendEvents(t *testing.T, events *timeline.InProcess, channel api.ChannelID, written ...api.TimelineEvent) {
	t.Helper()

	appender, err := events.OpenAppend(t.Context(), api.WriteScope{Channel: channel, ConfigID: 1, Term: 1})
	if err != nil {
		t.Fatalf("opening an append session: %v", err)
	}
	defer func() {
		if err := appender.Close(); err != nil {
			t.Fatalf("closing the append session: %v", err)
		}
	}()
	for _, event := range written {
		if err := appender.Append(event); err != nil {
			t.Fatalf("appending %s: %v", event.Type(), err)
		}
	}
}

// at is an instant seconds from the fixture clock's now.
func at(now time.Time, seconds int) time.Time { return now.Add(time.Duration(seconds) * time.Second) }

// windowSchedule is the XMLTV schedule the fixture channel declares: Rapport
// begins before a 60 s window and ends inside it, so neither /api/streams'
// now nor the window's rows hold it; Sportnytt runs past the window's end.
func windowSchedule(t *testing.T, now time.Time) string {
	return xmltvSchedule(t, "15m",
		xmltvEntry{"Rapport", at(now, -90), at(now, -40)},
		xmltvEntry{"Sportnytt", at(now, -40), at(now, 1200)})
}

// windowEvents is two minutes of one channel. A filler span opens before a
// 60 s window and the channel goes DEGRADED; inside the window a second track
// joins the span, the state goes FILLER, the channel re-anchors, one track
// leaves the span and joins it again, a format change opens configuration 2
// (#1643), the span closes, and a closed missing span is written as its two
// identical rows. The state change at the window's end instant is left out by
// [from, to).
func windowEvents(now time.Time) []api.TimelineEvent {
	missing := api.SegmentsMissing{ConfigID: 1, Track: "a-en", From: 100, To: 106, Detected: at(now, -8)}
	programme := func(title string, from, to int) api.ProgrammeEntry {
		return api.ProgrammeEntry{ProgrammeID: schedule.ProgrammeID("ch-a", at(now, from)),
			Title: title, From: at(now, from), To: at(now, to)}
	}
	return []api.TimelineEvent{
		api.FillerOpened{ConfigID: 1, Tracks: []api.TrackID{"a-en"}, From: at(now, -120)},
		api.StateChange{ChannelID: "ch-a", State: ChannelDegraded, Reason: "the a-en input stopped arriving", Changed: at(now, -120)},
		programme("Rapport", -90, -40),
		api.FillerOpened{ConfigID: 1, Tracks: []api.TrackID{"v720"}, From: at(now, -55)},
		api.StateChange{ChannelID: "ch-a", State: ChannelFiller, Reason: "every input stopped arriving", Changed: at(now, -55)},
		programme("Sportnytt", -40, 1200),
		api.IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: api.IntervalAnchorBroken, Closed: at(now, -30)},
		api.IntervalOpened{ConfigID: 1, IntervalID: 2, Opened: at(now, -29)},
		api.FillerClosed{ConfigID: 1, Tracks: []api.TrackID{"v720"}, To: at(now, -20)},
		api.FillerOpened{ConfigID: 1, Tracks: []api.TrackID{"v720"}, From: at(now, -15)},
		api.ConfigurationOpened{ConfigID: 2, Grid: api.GridConfig{SegmentDuration: 2000, Timescale: 1000, AvailabilityStart: at(now, -10)},
			Tracks: []api.TrackID{"v720", "a-en"}, Opened: at(now, -10)},
		api.FillerClosed{ConfigID: 1, To: at(now, -8)},
		api.StateChange{ChannelID: "ch-a", State: ChannelLive, Changed: at(now, -8)},
		missing,
		missing,
		api.StateChange{ChannelID: "ch-a", State: ChannelDegraded, Changed: at(now, 0)},
	}
}

// eventsFixture is the control handler over a channel declaring the window
// schedule, with extra configuration after it, and its timeline.
func eventsFixture(t *testing.T, extra string) (http.Handler, dependencies, *timeline.InProcess) {
	t.Helper()
	events := timeline.New()
	declared := declaring(map[api.ChannelID]string{"ch-a": windowSchedule(t, nodeNow)})
	handler, deps := control(t, func(sources ...config.Source) (*config.Config, error) {
		if extra != "" {
			sources = append(sources, config.FromBytes("extra.cue", []byte(extra)))
		}
		return declared(sources...)
	}, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Since: pageEpoch},
	}, func(o *Options) { o.Events = events })
	if !deps.Clock.Now().Equal(nodeNow) {
		t.Fatalf("the fixture clock reads %s; the schedule is written against %s", deps.Clock.Now(), nodeNow)
	}
	return handler, deps, events
}

func eventsHandler(t *testing.T, extra string) (http.Handler, time.Time) {
	t.Helper()
	handler, deps, events := eventsFixture(t, extra)
	appendEvents(t, events, "ch-a", windowEvents(deps.Clock.Now())...)
	return handler, deps.Clock.Now()
}

func getEvents(t *testing.T, handler http.Handler, query string) eventsResponse {
	t.Helper()
	response := do(t, handler, http.MethodGet, "/api/channels/ch-a/events"+query, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET events%s = %d, want 200: %s", query, response.Code, response.Body)
	}
	var body eventsResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding the events body: %v\n%s", err, response.Body)
	}
	return body
}

func typesOf(records []eventRecord) []api.EventType {
	types := make([]api.EventType, len(records))
	for i, record := range records {
		types[i] = record.Type
	}
	return types
}

// decoded is a record's payload through pkg/api's codec.
func decoded(t *testing.T, record *eventRecord) api.TimelineEvent {
	t.Helper()
	if record == nil {
		t.Fatal("the record is absent")
	}
	event, err := api.UnmarshalEvent(record.Type, record.Event)
	if err != nil {
		t.Fatalf("%s does not decode through pkg/api's codec: %v", record.Type, err)
	}
	return event
}

// TestTheEventsRouteAnswersTheWindowByDefault: a request naming no span gets
// the channel's window (60 s, the schema's default) ending now, so Rapport's
// row 90 s back is not in it and the state change at now is not either. Each
// event is the codec's own payload with its sentence, computed
// over the span: the FillerOpened at -15 s reads as a join, and the missing
// span's second copy is gone. in_force says what the rows cannot: Rapport on
// air at from (the schedule), DEGRADED (the last change before from), and the
// filler span opened before it.
func TestTheEventsRouteAnswersTheWindowByDefault(t *testing.T) {
	handler, now := eventsHandler(t, "")

	response := do(t, handler, http.MethodGet, "/api/channels/ch-a/events", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET events = %d, want 200: %s", response.Code, response.Body)
	}
	if got := response.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store: a picture of now", got)
	}
	testgolden.Assert(t, "window", response.Body.Bytes())
	// The last 30 s of the window, which timeline.test.mjs cuts from the
	// window's answer as the console's timeline does (zoomed, #1602).
	testgolden.Assert(t, "last-30s", do(t, handler, http.MethodGet,
		"/api/channels/ch-a/events?from="+url.QueryEscape(at(now, -30).Format(time.RFC3339)), nil).Body.Bytes())

	body := getEvents(t, handler, "")
	if want := at(now, -60).Format(time.RFC3339Nano); body.From != want {
		t.Errorf("from = %s, want the channel's 60s window before now, %s", body.From, want)
	}
	if want := now.Format(time.RFC3339Nano); body.To != want {
		t.Errorf("to = %s, want now, %s", body.To, want)
	}
	want := []api.EventType{
		api.EventFillerOpened, api.EventStateChange, api.EventProgrammeEntry, api.EventIntervalClosed,
		api.EventIntervalOpened, api.EventFillerClosed, api.EventFillerOpened, api.EventConfigurationOpened,
		api.EventFillerClosed, api.EventStateChange, api.EventSegmentsMissing,
	}
	if got := typesOf(body.Events); !slices.Equal(got, want) {
		t.Fatalf("events = %v,\nwant %v", got, want)
	}

	// The window's rows less the missing span's second copy and the row at now.
	written := windowEvents(now)[3:14]
	joins := fillerJoins(written)
	for i, record := range body.Events {
		event := decoded(t, &record)
		if got, want := event.At(), written[i].At(); !got.Equal(want) {
			t.Errorf("event %d decodes to an instant %s, want %s", i, got, want)
		}
		if want := event.At().UTC().Format(time.RFC3339Nano); record.At != want {
			t.Errorf("event %d at = %s, want %s", i, record.At, want)
		}
		if want := string(api.KindOf(record.Type)); record.Kind != want {
			t.Errorf("event %d kind = %s, want %s", i, record.Kind, want)
		}
		if want := describe(written[i], joins[i]); record.Text != want {
			t.Errorf("event %d text = %q, want %q", i, record.Text, want)
		}
	}
	if text := body.Events[6].Text; !strings.HasPrefix(text, "v720 joined the filler span") {
		t.Errorf("the FillerOpened at -15s reads %q, want a join: its span opened earlier in the window", text)
	}

	if p, ok := decoded(t, body.InForce.Programme).(api.ProgrammeEntry); !ok || p.Title != "Rapport" || !p.From.Equal(at(now, -90)) {
		t.Errorf("the programme in force at from = %+v, want Rapport from -90s, from the schedule", body.InForce.Programme)
	}
	if s, ok := decoded(t, body.InForce.State).(api.StateChange); !ok || s.State != ChannelDegraded || !s.Changed.Equal(at(now, -120)) {
		t.Errorf("the state in force at from = %+v, want DEGRADED since -120s", body.InForce.State)
	}
	if len(body.InForce.Filler) != 1 {
		t.Fatalf("the filler spans in force at from = %+v, want the one opened at -120s", body.InForce.Filler)
	}
	if f, ok := decoded(t, &body.InForce.Filler[0]).(api.FillerOpened); !ok || !f.From.Equal(at(now, -120)) {
		t.Errorf("the filler span in force at from = %+v, want the one opened at -120s", body.InForce.Filler[0])
	}
}

// TestTheEventsRouteAnswersTheSpanItIsAskedFor: [from, to), both RFC 3339, so
// an event at from is in and one at to is out, and in_force is asked at from.
func TestTheEventsRouteAnswersTheSpanItIsAskedFor(t *testing.T) {
	handler, now := eventsHandler(t, "")

	span := url.Values{
		"from": {at(now, -30).Format(time.RFC3339)},
		"to":   {at(now, -8).Format(time.RFC3339)},
	}
	body := getEvents(t, handler, "?"+span.Encode())
	want := []api.EventType{
		api.EventIntervalClosed, api.EventIntervalOpened, api.EventFillerClosed, api.EventFillerOpened,
		api.EventConfigurationOpened,
	}
	if got := typesOf(body.Events); !slices.Equal(got, want) {
		t.Errorf("events in [now-30s, now-8s) = %v,\nwant %v", got, want)
	}
	if body.From != span.Get("from") || body.To != span.Get("to") {
		t.Errorf("the body names [%s, %s), want the span asked for, [%s, %s)",
			body.From, body.To, span.Get("from"), span.Get("to"))
	}
	if p, ok := decoded(t, body.InForce.Programme).(api.ProgrammeEntry); !ok || p.Title != "Sportnytt" {
		t.Errorf("the programme in force at -30s = %+v, want Sportnytt", body.InForce.Programme)
	}
	if s, ok := decoded(t, body.InForce.State).(api.StateChange); !ok || s.State != ChannelFiller {
		t.Errorf("the state in force at -30s = %+v, want FILLER", body.InForce.State)
	}

	// to alone moves the window with it.
	body = getEvents(t, handler, "?to="+url.QueryEscape(at(now, -30).Format(time.RFC3339)))
	want = []api.EventType{api.EventProgrammeEntry, api.EventFillerOpened, api.EventStateChange, api.EventProgrammeEntry}
	if got := typesOf(body.Events); !slices.Equal(got, want) {
		t.Errorf("events in the window before now-30s = %v,\nwant %v", got, want)
	}
	// That window begins on Rapport's start, so Rapport is its first row and
	// not also in force: drawn once, not twice.
	if body.InForce.Programme != nil {
		t.Errorf("the programme starting at from is also in force: %+v", body.InForce.Programme)
	}
}

// TestTheEventsRouteBoundsAConcealingChannelsAnswer (#1636): a channel that
// concealed every 2 s position of one track for 12 h holds 21,600
// segment.concealed rows besides the window's. The timeline's call excludes
// concealed and answers none of them; the list's call, limit=40, answers the
// newest 40 and says it was truncated. With neither, every row is answered and
// truncated is not written, as before.
func TestTheEventsRouteBoundsAConcealingChannelsAnswer(t *testing.T) {
	handler, deps, events := eventsFixture(t, "")
	now := deps.Clock.Now()
	const positions = 21600
	concealed := make([]api.TimelineEvent, 0, positions)
	for i := range positions {
		concealed = append(concealed, api.SegmentConcealed{ConfigID: 1, Track: "a-en", Position: int64(i),
			Policy: api.ConcealShort, Shortfall: 40 * time.Millisecond,
			Concealed: now.Add(-historyWindow + time.Second + time.Duration(i)*2*time.Second)})
	}
	appendEvents(t, events, "ch-a", concealed...)
	appendEvents(t, events, "ch-a", windowEvents(now)...)
	// The window's 16 rows less the row at now and the missing span's copy.
	const window = 14
	span := "?from=" + url.QueryEscape(now.Add(-historyWindow).Format(time.RFC3339))

	for _, ask := range []struct {
		query     string
		rows      int
		truncated bool
		concealed bool
	}{
		{"", positions + window, false, true},
		{"&exclude=concealed", window, false, false},
		{"&limit=40", 40, true, true},
		{"&exclude=concealed&limit=40", window, false, false},
		// A repeated exclude is read whole, not its first value only.
		{"&exclude=state&exclude=concealed", window - 3, false, false},
	} {
		response := do(t, handler, http.MethodGet, "/api/channels/ch-a/events"+span+ask.query, nil)
		var body eventsResponse
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK {
			t.Fatalf("%q = %d, decoding: %v\n%s", ask.query, response.Code, err, response.Body)
		}
		if len(body.Events) != ask.rows || body.Truncated != ask.truncated {
			t.Errorf("%q answered %d rows, truncated %v; want %d, truncated %v",
				ask.query, len(body.Events), body.Truncated, ask.rows, ask.truncated)
		}
		if got := slices.ContainsFunc(body.Events, func(r eventRecord) bool { return r.Kind == string(api.KindConcealed) }); got != ask.concealed {
			t.Errorf("%q answered a concealed row: %v, want %v", ask.query, got, ask.concealed)
		}
		if !ask.truncated && strings.Contains(response.Body.String(), `"truncated"`) {
			t.Errorf("%q writes truncated with nothing left out", ask.query)
		}
		if ask.truncated {
			// The newest kept: the last position concealed, a second before now.
			if newest := body.Events[len(body.Events)-1]; newest.At != at(now, -1).Format(time.RFC3339Nano) {
				t.Errorf("%q keeps %s %s as its newest, want the concealment at -1s", ask.query, newest.At, newest.Type)
			}
		}
	}
}

// TestTheEventsRoutesDefaultSpanIsTheChannelsWindow: a channel whose window
// is two minutes gets two minutes, so Rapport's row is in, and nothing the
// schedule holds was on air at from.
func TestTheEventsRoutesDefaultSpanIsTheChannelsWindow(t *testing.T) {
	handler, now := eventsHandler(t, `channels: "ch-a": window: "2m"`)

	body := getEvents(t, handler, "")
	if want := at(now, -120).Format(time.RFC3339Nano); body.From != want {
		t.Errorf("from = %s, want the channel's 2m window before now, %s", body.From, want)
	}
	if !slices.ContainsFunc(body.Events, func(r eventRecord) bool { return strings.Contains(r.Text, `"Rapport"`) }) {
		t.Errorf("Rapport's row, 90s back, is not in a 2m window: %+v", body.Events)
	}
	if body.InForce.Programme != nil {
		t.Errorf("a programme is in force at -120s, which the schedule leaves empty: %+v", body.InForce.Programme)
	}
}

// TestTheStateInForceIsTheContentStateWhenNoChangeIsInTheLookBack: a channel
// whose content state has held since before from, with no state change in the
// look-back, reads that state as in force.
func TestTheStateInForceIsTheContentStateWhenNoChangeIsInTheLookBack(t *testing.T) {
	handler, deps, _ := eventsFixture(t, "")
	deps.Health.Channel("ch-a").State(ChannelLive)
	since := deps.Clock.Now()
	deps.Clock.Advance(90 * time.Second)

	body := getEvents(t, handler, "")
	if s, ok := decoded(t, body.InForce.State).(api.StateChange); !ok || s.State != ChannelLive || !s.Changed.Equal(since) {
		t.Errorf("the state in force = %+v, want LIVE since %s", body.InForce.State, since)
	}

	// Entered inside the window, it was not in force at from, which is unknown.
	deps.Health.Channel("ch-a").State(ChannelFiller)
	deps.Clock.Advance(10 * time.Second)
	if body := getEvents(t, handler, ""); body.InForce.State != nil {
		t.Errorf("a state entered 10s ago is in force at from, 60s ago: %+v", body.InForce.State)
	}
}

// TestTheEventsRouteRefusesWhatItCannotAnswer: 404 names the channel or the
// missing timeline, and 400 names what is wrong with the span, the limit or the
// kinds excluded, a span longer than the 12 h bound (lead decision, #1509)
// among them, where exactly 12 h is answered. Any positive limit is answered:
// above the list's 40 it is still smaller than asking for none (#1534 review).
// A name that is not a kind is refused naming the kinds, as a long span is
// (#1636).
func TestTheEventsRouteRefusesWhatItCannotAnswer(t *testing.T) {
	handler, now := eventsHandler(t, "")
	stamp := func(d time.Duration) string { return url.QueryEscape(now.Add(d).Format(time.RFC3339)) }

	without, _ := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Since: pageEpoch},
	})
	if response := do(t, without, http.MethodGet, "/api/channels/ch-a/events", nil); response.Code != http.StatusNotFound ||
		!strings.Contains(response.Body.String(), "keeps no timeline") {
		t.Errorf("a node with no timeline = %d %q, want 404 saying so", response.Code, response.Body)
	}

	for _, refusal := range []struct {
		target string
		code   int
		says   string
	}{
		{"/api/channels/ch-typo/events", http.StatusNotFound, "does not run a channel called ch-typo"},
		{"/api/channels/ch-a/events?from=yesterday", http.StatusBadRequest, "from is not an RFC 3339 instant"},
		{"/api/channels/ch-a/events?to=1786700000", http.StatusBadRequest, "to is not an RFC 3339 instant"},
		{"/api/channels/ch-a/events?from=" + stamp(0) + "&to=" + stamp(0), http.StatusBadRequest, "from must be before to"},
		{"/api/channels/ch-a/events?from=" + stamp(0) + "&to=" + stamp(-time.Second), http.StatusBadRequest, "from must be before to"},
		{"/api/channels/ch-a/events?from=" + stamp(-12*time.Hour-time.Second), http.StatusBadRequest, "longer than the 12h0m0s bound"},
		{"/api/channels/ch-a/events?from=" + stamp(-12*time.Hour), http.StatusOK, `"channel": "ch-a"`},
		{"/api/channels/ch-a/events?limit=0", http.StatusBadRequest, "limit is not a positive count: 0"},
		{"/api/channels/ch-a/events?limit=many", http.StatusBadRequest, "limit is not a positive count: many"},
		{"/api/channels/ch-a/events?limit=41", http.StatusOK, `"channel": "ch-a"`},
		// A type name is not a kind name (pkg/api KindOf); the refusal lists the kinds.
		{"/api/channels/ch-a/events?exclude=segment.concealed", http.StatusBadRequest,
			`exclude names no event kind: "segment.concealed"; the kinds are configuration, interval, filler, programme, state, missing, concealed, pdt`},
		{"/api/channels/ch-a/events?exclude=concealed,", http.StatusBadRequest, `exclude names no event kind: ""`},
		{"/api/channels/ch-a/events?exclude=concealed,missing", http.StatusOK, `"channel": "ch-a"`},
		// A repeated parameter drops no value: limit is refused, exclude's
		// values are read together (#1636 review).
		{"/api/channels/ch-a/events?limit=40&limit=41", http.StatusBadRequest, "limit is given more than once"},
		{"/api/channels/ch-a/events?exclude=state&exclude=segment.concealed", http.StatusBadRequest,
			`exclude names no event kind: "segment.concealed"`},
	} {
		response := do(t, handler, http.MethodGet, refusal.target, nil)
		if response.Code != refusal.code || !strings.Contains(response.Body.String(), refusal.says) {
			t.Errorf("GET %s = %d %q, want %d saying %q",
				refusal.target, response.Code, response.Body, refusal.code, refusal.says)
		}
	}
}
