package dash

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The periodPolicy tests (#1063). A channel whose Intervals open under
// periodPolicy "interval" gets a Period per Interval. The policy is read off
// each api.IntervalOpened row, so these fixtures state it there, as the writer
// does, and never as a channel setting.

// TestAnIntervalPolicyAppendsAPeriodPerInterval is criterion 2 as bytes, in
// both MPD modes: one Configuration, two Intervals, two Periods. It is a
// golden for the reason TestAReconfigurationAppendsAPeriodRatherThanReplacingOne
// is one: a whole-document property.
func TestAnIntervalPolicyAppendsAPeriodPerInterval(t *testing.T) {
	in := reanchored(reconfigureEpoch.Add(40*time.Second), api.PeriodPerInterval)

	number, _, err := renderNumber(in)
	if err != nil {
		t.Fatalf("renderNumber: %v", err)
	}
	testgolden.Assert(t, "manifest.mpd", number)

	timeline, _, err := renderTimeline(in)
	if err != nil {
		t.Fatalf("renderTimeline: %v", err)
	}
	testgolden.Assert(t, "timeline.mpd", timeline)
}

// TestAnIntervalsPeriodStartsAtItsFirstPosition is the arithmetic the golden
// pins, stated as a relation: the second Period is cfg-7-i2, and its @start,
// @startNumber and @presentationTimeOffset all name its first position N.
// With tfdt = d·N the offset is d·N in each template's timescale: the track's
// in $Number$, the grid's in SegmentTimeline.
func TestAnIntervalsPeriodStartsAtItsFirstPosition(t *testing.T) {
	in := reanchored(reconfigureEpoch.Add(40*time.Second), api.PeriodPerInterval)
	n := int64(reconfigureHandover)
	start := `<Period id="cfg-7-i2" start="` + xsDuration(time.Duration(n)*2*time.Second) + `">`

	number := mustRender(t, in)
	for _, want := range []string{
		`<Period id="cfg-7" start="PT0S">`,
		start,
		`startNumber="` + strconv.FormatInt(n, 10) + `" timescale="240000" presentationTimeOffset="` +
			strconv.FormatInt(n*480000, 10) + `"`,
		`startNumber="` + strconv.FormatInt(n, 10) + `" timescale="48000" presentationTimeOffset="` +
			strconv.FormatInt(n*96000, 10) + `"`,
	} {
		if !strings.Contains(number, want) {
			t.Errorf("manifest.mpd does not carry %s:\n%s", want, number)
		}
	}

	timeline := mustRenderTimeline(t, in)
	for _, want := range []string{
		`<Period id="cfg-7" start="PT0S">`,
		start,
		`timescale="240000" presentationTimeOffset="` + strconv.FormatInt(n*480000, 10) + `"`,
		// The first Period's run ends where the second's begins.
		`t="` + strconv.FormatInt(n*480000, 10) + `"`,
	} {
		if !strings.Contains(timeline, want) {
			t.Errorf("timeline.mpd does not carry %s:\n%s", want, timeline)
		}
	}
}

// TestTheDefaultPolicyKeepsOnePeriodPerConfiguration is criterion 1's
// relation beside its goldens: an Interval that opened under "configuration",
// or that recorded no policy (a row written before the field existed), opens
// no Period, and the document is the one this package rendered before.
func TestTheDefaultPolicyKeepsOnePeriodPerConfiguration(t *testing.T) {
	at := reconfigureEpoch.Add(40 * time.Second)
	for _, policy := range []string{"", api.PeriodPerConfiguration} {
		body := mustRender(t, reanchored(at, policy))
		if got := strings.Count(body, "<Period "); got != 1 {
			t.Errorf("periodPolicy %q rendered %d Periods, want 1:\n%s", policy, got, body)
		}
		if body != mustRender(t, input(at)) {
			t.Errorf("periodPolicy %q changed a re-anchored channel's document from the one-Interval one", policy)
		}
	}
}

// TestAnIntervalsPeriodIsNeverMovedOrReplaced is criterion 3: over every
// update of a channel that re-anchors twice under "interval", a Period once
// published keeps its start, a Period is only ever appended at the end or
// dropped from the front, and one dropped never comes back. The second
// Interval is a minute after the first and the window is a minute deep, so
// the sequence runs until the first two Periods have both left it.
func TestAnIntervalsPeriodIsNeverMovedOrReplaced(t *testing.T) {
	log := reanchored(reconfigureEpoch, api.PeriodPerInterval).Events
	log = append(log, reanchor(3, 90*time.Second, api.PeriodPerInterval)...)

	for _, render := range []struct {
		name string
		fn   func(api.ManifestInput) ([]byte, string, error)
	}{{"manifest.mpd", renderNumber}, {"timeline.mpd", renderTimeline}} {
		t.Run(render.name, func(t *testing.T) {
			published := map[string]string{}
			var previous []string
			seen := map[string]bool{}
			for at := reconfigureEpoch.Add(4 * time.Second); at.Before(reconfigureEpoch.Add(240 * time.Second)); at = at.Add(time.Second) {
				in := input(at)
				in.Events = log
				ids := periodsOf(t, render.fn, in, published)
				// The document's Periods are previous less a prefix, plus a suffix.
				dropped := 0
				for dropped < len(previous) && !slices.Contains(ids, previous[dropped]) {
					dropped++
				}
				if !slices.Equal(previous[dropped:], ids[:min(len(ids), len(previous)-dropped)]) {
					t.Fatalf("at %s the Periods went from %v to %v: one was dropped from the middle or reordered",
						at.Format(time.TimeOnly), previous, ids)
				}
				for _, id := range ids[len(previous)-dropped:] {
					if seen[id] {
						t.Fatalf("at %s Period %s came back after leaving the document", at.Format(time.TimeOnly), id)
					}
				}
				for _, id := range ids {
					seen[id] = true
				}
				previous = ids
			}
			for _, id := range []string{"cfg-7", "cfg-7-i2", "cfg-7-i3"} {
				if !seen[id] {
					t.Errorf("Period %s was never published; the sequence proves nothing about it", id)
				}
			}
			if slices.Contains(previous, "cfg-7") || slices.Contains(previous, "cfg-7-i2") {
				t.Errorf("the last document still lists %v, after the window has passed them", previous)
			}
		})
	}
}

// TestEachIntervalRendersUnderThePolicyItOpenedWith is criterion 5, the reload:
// an edit to periodPolicy between Intervals reaches the next Interval only,
// because the writer stamps the policy on each row as it opens
// (internal/output's TestEachIntervalRecordsThePeriodPolicyInForceWhenItOpened)
// and this renderer reads only the rows. An Interval opened under
// "configuration" stays inside the Period it opened in, and every Period
// published before the edit keeps its id and start in every document after it.
func TestEachIntervalRendersUnderThePolicyItOpenedWith(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policies []string // Intervals 2, 3 and 4, in order
		want     []string
	}{
		{"interval, then configuration, then interval",
			[]string{api.PeriodPerInterval, api.PeriodPerConfiguration, api.PeriodPerInterval},
			[]string{"cfg-7", "cfg-7-i2", "cfg-7-i4"}},
		{"configuration, then interval",
			[]string{api.PeriodPerConfiguration, api.PeriodPerInterval, api.PeriodPerConfiguration},
			[]string{"cfg-7", "cfg-7-i3"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := input(reconfigureEpoch).Events
			for i, policy := range tc.policies {
				log = append(log, reanchor(api.IntervalID(i+2), time.Duration(i+1)*20*time.Second, policy)...)
			}
			published := map[string]string{}
			var last []string
			for at := reconfigureEpoch.Add(4 * time.Second); at.Before(reconfigureEpoch.Add(70 * time.Second)); at = at.Add(time.Second) {
				in := input(at)
				in.Events = log
				last = periodsOf(t, renderNumber, in, published)
			}
			if !slices.Equal(last, tc.want) {
				t.Errorf("the Periods are %v, want %v", last, tc.want)
			}
		})
	}
}

// TestAnIntervalIDOpensAtMostOnePeriod: before #1076 an in-process resume
// opened its ConfigID again at Interval 1 (internal/channel's nextConfigID), so
// a log written then can hold one IntervalID twice. The first row wins and a Period id never repeats.
// An Interval that starts at or before the Period in front of it opens nothing
// either, which keeps that Period in the document.
func TestAnIntervalIDOpensAtMostOnePeriod(t *testing.T) {
	at := reconfigureEpoch.Add(70 * time.Second)
	in := input(at)
	in.Events = append(in.Events, reanchor(2, 20*time.Second, api.PeriodPerInterval)...)
	// The resume: Interval 1 again, then a re-anchor that is Interval 2 again.
	in.Events = append(in.Events, reanchor(1, 40*time.Second, api.PeriodPerInterval)...)
	in.Events = append(in.Events, reanchor(2, 50*time.Second, api.PeriodPerInterval)...)
	// And one anchored below the Period before it.
	in.Events = append(in.Events, api.IntervalOpened{
		ConfigID: 7, IntervalID: 3, PeriodPolicy: api.PeriodPerInterval,
		Anchor: api.TimingAnchor{At: reconfigureEpoch.Add(10 * time.Second)},
		Opened: reconfigureEpoch.Add(60 * time.Second),
	})

	if got, want := periodsOf(t, renderNumber, in, map[string]string{}), []string{"cfg-7", "cfg-7-i2"}; !slices.Equal(got, want) {
		t.Errorf("the Periods are %v, want %v", got, want)
	}
}

// --- fixtures -------------------------------------------------------------

// reanchored is input's channel re-anchored thirty seconds in, at
// reconfigureHandover, with Interval 2 opened under policy.
func reanchored(at time.Time, policy string) api.ManifestInput {
	in := input(at)
	in.Events = append(in.Events, reanchor(2, 30*time.Second, policy)...)
	return in
}

// reanchor is the two rows the writer's StartInterval appends for Interval id
// of cfg-7, after into the channel and on the grid.
func reanchor(id api.IntervalID, after time.Duration, policy string) []api.TimelineEvent {
	instant := reconfigureEpoch.Add(after)
	return []api.TimelineEvent{
		api.IntervalClosed{ConfigID: 7, IntervalID: id - 1, Reason: api.IntervalAnchorBroken, Closed: instant},
		api.IntervalOpened{
			ConfigID: 7, IntervalID: id, PeriodPolicy: policy,
			Anchor: api.TimingAnchor{PTS: int64(after / time.Second * 90000), At: instant},
			Opened: instant,
		},
	}
}

// periodsOf renders in and returns its Period ids in order, failing if a
// Period already in published names a different start than it did there.
func periodsOf(
	t *testing.T, render func(api.ManifestInput) ([]byte, string, error), in api.ManifestInput,
	published map[string]string,
) []string {
	t.Helper()
	body, _, err := render(in)
	if err != nil {
		t.Fatalf("rendering at %d: %v", in.NowMS, err)
	}
	document, err := mpd.ReadFromString(string(body))
	if err != nil {
		t.Fatalf("parsing: %v\n%s", err, body)
	}
	ids := make([]string, 0, len(document.Periods))
	for _, period := range document.Periods {
		start := period.Start.String()
		if before, ok := published[period.Id]; ok && before != start {
			t.Fatalf("Period %s moved from %s to %s:\n%s", period.Id, before, start, body)
		}
		published[period.Id] = start
		ids = append(ids, period.Id)
	}
	return ids
}
