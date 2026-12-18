package monitor

import (
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The schedule route (#1550's visual spec §6): the planned entries that overlap
// [from, to), whole, over an XMLTV file with a gap in it, over one with an
// entry nested inside another (#1559) and over the hourly default; nothing for
// a file never read; and the refusals the events route makes, its 12 h bound
// among them (#1534). The ch-a golden is the body the console's timeline draws
// its future half from.

func scheduleHandler(t *testing.T) http.Handler {
	t.Helper()
	minutes := func(m int) time.Time { return nodeNow.Add(time.Duration(m) * time.Minute) }
	handler, deps := control(t, declaring(map[api.ChannelID]string{
		"ch-a": xmltvSchedule(t, "15m",
			xmltvEntry{"Rapport", minutes(-90), minutes(-10)},
			xmltvEntry{"Sportnytt", minutes(-10), minutes(20)},
			xmltvEntry{"Vädret", minutes(60), minutes(90)},
			xmltvEntry{"Natt", minutes(13 * 60), minutes(14 * 60)}),
		"ch-b": "",
		"ch-c": fmt.Sprintf(`xmltv: {file: %q, channel: "epg", refresh: "5m"}`, filepath.Join(t.TempDir(), "none.xml")),
		// PR #1554's review probe (#1559): a trailer sharing the film's start,
		// and a programme nested inside the film.
		"ch-d": xmltvSchedule(t, "15m",
			xmltvEntry{"Film", minutes(0), minutes(120)},
			xmltvEntry{"Trailer", minutes(0), minutes(5)},
			xmltvEntry{"Inner", minutes(30), minutes(40)}),
	}), scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Since: pageEpoch},
		{ID: "ch-b", Lifecycle: hub.LifecycleRunning, Since: pageEpoch},
		{ID: "ch-c", Lifecycle: hub.LifecycleRunning, Since: pageEpoch},
		{ID: "ch-d", Lifecycle: hub.LifecycleRunning, Since: pageEpoch},
	})
	if !deps.Clock.Now().Equal(nodeNow) {
		t.Fatalf("the fixture clock reads %s; the schedule is written against %s", deps.Clock.Now(), nodeNow)
	}
	return handler
}

func scheduleTarget(channel, from, to time.Duration) string {
	return fmt.Sprintf("/api/channels/%s/schedule?from=%s&to=%s", "ch-"+string(rune('a'+channel)),
		nodeNow.Add(from).Format(time.RFC3339), nodeNow.Add(to).Format(time.RFC3339))
}

func getSchedule(t *testing.T, handler http.Handler, target string) (scheduleResponse, []byte) {
	t.Helper()
	response := do(t, handler, http.MethodGet, target, nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200: %s", target, response.Code, response.Body)
	}
	var body scheduleResponse
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil {
		t.Fatalf("decoding the schedule body: %v\n%s", err, response.Body)
	}
	return body, response.Body.Bytes()
}

// titles is each entry as "title from–to", in minutes from nodeNow.
func titles(body scheduleResponse) []string {
	out := []string{}
	for _, entry := range body.Entries {
		from, _ := time.Parse(time.RFC3339, entry.From)
		to, _ := time.Parse(time.RFC3339, entry.To)
		out = append(out, fmt.Sprintf("%s %d–%d", entry.Title, int(from.Sub(nodeNow).Minutes()), int(to.Sub(nodeNow).Minutes())))
	}
	return out
}

func TestTheScheduleRouteAnswersThePlannedEntriesOverlappingTheSpan(t *testing.T) {
	handler := scheduleHandler(t)
	h := func(hours float64) time.Duration { return time.Duration(hours * float64(time.Hour)) }

	body, raw := getSchedule(t, handler, scheduleTarget(0, 0, h(12)))
	testgolden.Assert(t, "ch-a", raw)
	for _, c := range []struct {
		name   string
		target string
		want   []string
	}{
		// The one on air at from is whole, from before the span; the gap is
		// skipped; one starting past to is not listed.
		{"the next 12 h", scheduleTarget(0, 0, h(12)), []string{"Sportnytt -10–20", "Vädret 60–90"}},
		{"by default the 12 h from now", "/api/channels/ch-a/schedule", []string{"Sportnytt -10–20", "Vädret 60–90"}},
		{"an hour back", scheduleTarget(0, h(-1), 0), []string{"Rapport -90–-10", "Sportnytt -10–20"}},
		{"from inside the gap", scheduleTarget(0, h(0.5), h(2)), []string{"Vädret 60–90"}},
		{"to is not in the span", scheduleTarget(0, h(0.5), h(1)), []string{}},
		{"past the file's last entry", scheduleTarget(0, h(14), h(15)), []string{}},
		// The hourly default, which every channel with no file has.
		{"the hourly default", scheduleTarget(1, h(0.5), h(3)),
			[]string{"ch-b 11:00 0–60", "ch-b 12:00 60–120", "ch-b 13:00 120–180"}},
		// A file never read good is no planned schedule.
		{"a file never read", scheduleTarget(2, 0, h(12)), []string{}},
		// Every entry the feed plans in the span, a nested one beside the one
		// it sits in (decision, user, 2026-11-02, #1559); of two with one
		// start, the first in the file is kept (#1422).
		{"a nested entry, from before both", scheduleTarget(3, h(-0.5), h(11.5)), []string{"Film 0–120", "Inner 30–40"}},
		{"a nested entry, from inside it", scheduleTarget(3, h(35.0/60), h(2)), []string{"Film 0–120", "Inner 30–40"}},
		{"a nested entry, from past it", scheduleTarget(3, h(0.75), h(2)), []string{"Film 0–120"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			body, raw := getSchedule(t, handler, c.target)
			if got := titles(body); fmt.Sprint(got) != fmt.Sprint(c.want) {
				t.Errorf("GET %s answers %q, want %q", c.target, got, c.want)
			}
			if len(c.want) == 0 && !strings.Contains(string(raw), `"entries": []`) {
				t.Errorf("no entries is written %s, want an empty list", raw)
			}
		})
	}
	if body.From != "2026-08-14T11:00:00Z" || body.To != "2026-08-14T23:00:00Z" {
		t.Errorf("the span is written %s to %s", body.From, body.To)
	}
}

func TestTheScheduleRouteRefusesASpanPastTwelveHours(t *testing.T) {
	handler := scheduleHandler(t)
	for target, sentence := range map[string]string{
		scheduleTarget(0, 0, 12*time.Hour+time.Second): "schedule: the span from 2026-08-14T11:00:00Z to 2026-08-14T23:00:01Z " +
			"is longer than the 12h0m0s bound; ask for at most 12h0m0s",
		scheduleTarget(0, 0, 0):                        "schedule: from must be before to",
		"/api/channels/ch-a/schedule?from=tomorrow":    "schedule: from is not an RFC 3339 instant: tomorrow",
		"/api/channels/ch-a/schedule?to=" + "tomorrow": "schedule: to is not an RFC 3339 instant: tomorrow",
	} {
		response := do(t, handler, http.MethodGet, target, nil)
		if response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), sentence) {
			t.Errorf("GET %s = %d %q, want a 400 saying %q", target, response.Code, response.Body, sentence)
		}
	}
	if response := do(t, handler, http.MethodGet, "/api/channels/ch-z/schedule", nil); response.Code != http.StatusNotFound {
		t.Errorf("a channel this node does not run = %d %q, want a 404", response.Code, response.Body)
	}
}
