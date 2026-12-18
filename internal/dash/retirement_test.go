package dash

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// How long a retired Configuration goes on being described, asserted rather
// than assumed.
//
// `inWindow` states the rule as one comparison — a Period is dropped once the
// position it hands over at has left `Window.From` — and the claim on top of it
// is arithmetic the comparison does not say out loud: the retired Configuration
// is served for **exactly one time-shift window** after its handover. One
// window, to the segment, in both documents (internal/hls's
// retirement_test.go is the other half, through the aging rule
// configuration.go:88-95 states).
//
// Both halves of "exactly" matter and they fail in opposite directions. A Period
// dropped early takes bytes the origin is still serving out of the document,
// which is the defect period.go's own header exists to prevent — a client
// playing inside the old Configuration resolves every segment through that
// Period's @start, so deleting it mid-playback is the same class of illegal
// update as moving one. A Period dropped late advertises positions whose bytes
// the retention floor has let go, which is a run of 404s no tag warns about.
//
// The three instants are one window apart and each says something different:
//
//   - **inside the window** — thirty seconds past the handover, both Periods
//     described, the retired one carrying a full run.
//   - **at the boundary** — exactly one window past the handover, where
//     `Window.From` and the handover position coincide and the retired Period is
//     gone. This is the instant the claim is about.
//   - **one segment past** — the state the document settles in, and in HLS the
//     instant EXT-X-DISCONTINUITY-SEQUENCE takes the boundary's count over.
//
// The goldens are whole documents because the claim is a whole-document one:
// what matters is the Period *set*, and every attribute that derives from a
// Period's start moving with it, so any assertion narrow enough to name one of
// those would pass over a document that got another one wrong.

// retirementWindow is the window `input` configures, restated so the arithmetic
// below reads against one name rather than against `time.Minute` in six places.
const retirementWindow = time.Minute

// The three view instants, as offsets from the handover.
const (
	retirementInside   = 30 * time.Second
	retirementBoundary = retirementWindow
	retirementPast     = retirementWindow + 2*time.Second
)

// TestARetiredPeriodIsServedForExactlyOneWindow is the claim, at the three
// instants and as bytes.
func TestARetiredPeriodIsServedForExactlyOneWindow(t *testing.T) {
	for _, instant := range []struct {
		name   string
		offset time.Duration
		want   int
	}{
		{"inside", retirementInside, 2},
		{"boundary", retirementBoundary, 1},
		{"one-segment-past", retirementPast, 1},
	} {
		t.Run(instant.name, func(t *testing.T) {
			in := reconfigured(reconfigureEpoch.Add(30*time.Second + instant.offset))

			number, _, err := renderNumber(in)
			if err != nil {
				t.Fatalf("renderNumber: %v", err)
			}
			testgolden.Assert(t, "manifest.mpd", number)

			// The count is asserted beside the golden rather than left to it,
			// because a golden regenerated with -update would accept a changed
			// count without anybody noticing what changed.
			if got := strings.Count(string(number), "<Period "); got != instant.want {
				t.Errorf("the $Number$ document describes %d Periods, want %d:\n%s",
					got, instant.want, number)
			}

			// Both addressing modes, because a retirement rule that held in one
			// of them would be two documents disagreeing about where a
			// Configuration ends — which is exactly what sharing `periods`
			// exists to prevent.
			timeline, _, err := renderTimeline(in)
			if err != nil {
				t.Fatalf("renderTimeline: %v", err)
			}
			if got := strings.Count(string(timeline), "<Period "); got != instant.want {
				t.Errorf("the timeline document describes %d Periods, want %d:\n%s",
					got, instant.want, timeline)
			}
			retired := strings.Contains(string(number), `id="cfg-1"`)
			if retired != strings.Contains(string(timeline), `id="cfg-1"`) {
				t.Errorf("the two modes disagree about whether cfg-1 is retired:\n%s\n---\n%s",
					number, timeline)
			}
			if want := instant.want == 2; retired != want {
				t.Errorf("cfg-1 described = %v, want %v:\n%s", retired, want, number)
			}
		})
	}
}

// TestARenderedPeriodNeverDisappearsEarly is the half a frozen instant cannot
// see. A Period that is described at one refresh and gone at the next, with the
// window still covering positions it owns, is the illegal update period.go
// exists to prevent — and it would be invisible to any assertion made at a
// single instant, because at every single instant the document is valid.
//
// So the document is sampled at the grid's own cadence from the handover to well
// past the retirement, and three things are required of the retired Period: that
// it is described continuously from the handover until it goes, that its @start
// never moves while it is described, and that it goes exactly one window after
// its handover and not a segment before.
func TestARenderedPeriodNeverDisappearsEarly(t *testing.T) {
	handoverAt := reconfigureEpoch.Add(30 * time.Second)
	start := `<Period id="cfg-1" start="PT0S">`

	// Forty-five refreshes: from the handover to fifty per cent past a
	// one-minute window, so the retirement is inside the sweep with room after
	// it for a Period that came back.
	described, gone := 0, time.Time{}
	for step := range 45 {
		at := handoverAt.Add(time.Duration(step) * 2 * time.Second)
		body := mustRender(t, reconfigured(at))

		if !strings.Contains(body, `id="cfg-1"`) {
			if gone.IsZero() {
				gone = at
			}
			continue
		}
		if !gone.IsZero() {
			t.Fatalf("cfg-1 was dropped at %s and described again at %s:\n%s", gone, at, body)
		}
		described++
		if !strings.Contains(body, start) {
			t.Errorf("at %s the retired Period's start moved from %s:\n%s", at, start, body)
		}
	}

	if gone.IsZero() {
		t.Fatal("cfg-1 was described at every sampled instant, so this test measured no retirement")
	}
	// Exactly one window, to the segment. The last refresh that describes it is
	// one d below this instant, which is what "served one window" means on a
	// grid whose positions are d apart.
	if want := handoverAt.Add(retirementWindow); !gone.Equal(want) {
		t.Errorf("cfg-1 stopped being described at %s, want %s — exactly one %s window"+
			" after its handover", gone, want, retirementWindow)
	}
	if want := int(retirementWindow / (2 * time.Second)); described != want {
		t.Errorf("cfg-1 was described at %d refreshes, want %d — one window at d = 2s",
			described, want)
	}
}

// TestTheLivePeriodSurvivesItsOwnHandoverLeavingTheWindow. `inWindow` drops a
// Period by its handover, and the live Configuration's handover leaves the
// window like anybody else's — it is kept because it has no *bound* above it,
// not by a special case. A channel long past its last reconfiguration still has
// to serve a manifest a client reloads, and a document with no Period in it is
// one a player retries forever.
func TestTheLivePeriodSurvivesItsOwnHandoverLeavingTheWindow(t *testing.T) {
	// Ten windows past the handover: cfg-2's own handover left `Window.From`
	// nine windows ago.
	body := mustRender(t, reconfigured(reconfigureEpoch.Add(30*time.Second+10*retirementWindow)))

	if got := strings.Count(body, "<Period "); got != 1 {
		t.Fatalf("a channel long past its reconfiguration describes %d Periods, want 1:\n%s", got, body)
	}
	if !strings.Contains(body, `id="cfg-2"`) {
		t.Errorf("the live Period was dropped by its own handover leaving the window:\n%s", body)
	}
}

// TestTheRetirementIsMeasuredFromTheHandoverAndNotFromTheOpening is the
// distinction a Configuration that re-anchors makes visible, and getting it
// wrong retires a Period while the window still lists its positions.
//
// A Configuration's Period is dropped by the position it *hands over* at, which
// is its earliest Interval's anchor — not by when the row was written and not by
// its latest Interval. A Configuration that re-anchored ten seconds after taking
// over still owns every position from its handover, so a retirement measured
// from the re-anchor would drop the Period ten seconds early with those
// positions still advertised.
func TestTheRetirementIsMeasuredFromTheHandoverAndNotFromTheOpening(t *testing.T) {
	// One refresh before the retirement, with a re-anchor inside cfg-1 that a
	// rule reading the *latest* Interval would measure the window from.
	at := reconfigureEpoch.Add(30*time.Second + retirementWindow - 2*time.Second)
	in := reconfigured(at)
	in.Events = append(in.Events, api.IntervalOpened{
		ConfigID: 1, IntervalID: 2,
		Anchor: api.TimingAnchor{PTS: 0, At: reconfigureEpoch.Add(10 * time.Second)},
		Opened: reconfigureEpoch.Add(10 * time.Second),
	})

	if body := mustRender(t, in); !strings.Contains(body, `id="cfg-1"`) {
		t.Errorf("a re-anchor inside the retired Configuration retired it early:\n%s", body)
	}
}
