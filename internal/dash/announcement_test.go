package dash

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testgolden"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// @minimumUpdatePeriod around a Configuration handover.
//
// The attribute is the cadence a client re-fetches a dynamic MPD at, and d is
// the right answer almost all of the time: nothing in a $Number$ document
// changes between segments except @publishTime, so a client that polls faster
// learns nothing. The exception is the handover, where the document gains a
// Period — and a client that only reloads every d can be a whole segment late
// discovering the Configuration it is about to have to switch to.
//
// So the cadence is shortened *around* the handover, and "around" is a count of
// refreshes rather than a duration: the bound is adoptionRefreshes grid
// positions either side of the takeover, which at the nominal cadence is that
// many refreshes and scales with d on its own (m3-contribution AD-8).
//
// The two things it must not touch are asserted here too, because they are set
// from the same `segment` value one line below it. @minBufferTime is a client's
// buffering target and @suggestedPresentationDelay is where the live edge is:
// shortening either turns an announcement into a latency change, which is a
// different thing to do to every player at once.

// TestTheUpdateCadenceShortensAroundAHandoverAndComesBack is the headline. The
// shortened value holds for the refreshes adoptionRefreshes either side of the
// takeover and for no others, so a reader can count positions rather than trust
// a duration.
func TestTheUpdateCadenceShortensAroundAHandoverAndComesBack(t *testing.T) {
	d := 2 * time.Second
	announced := xsDuration(d / announcedUpdateDivisor)
	nominal := xsDuration(d)

	// The handover instant itself is where cfg-2's numbering takes over, and
	// the positions after it are the "two after". Before it is unreachable from
	// this fixture — cfg-2 is not on the log until it opens — and has its own
	// test below.
	for _, probe := range []struct {
		offset time.Duration
		want   string
		why    string
	}{
		{28 * time.Second, nominal, "one refresh before cfg-2 exists at all"},
		{30 * time.Second, announced, "the takeover position"},
		{32 * time.Second, announced, "one refresh after"},
		{34 * time.Second, announced, "two refreshes after"},
		{36 * time.Second, nominal, "three refreshes after, back to d"},
		{40 * time.Second, nominal, "well clear of the handover"},
	} {
		body := mustRender(t, reconfigured(reconfigureEpoch.Add(probe.offset)))
		want := `minimumUpdatePeriod="` + probe.want + `"`
		if !strings.Contains(body, want) {
			t.Errorf("at +%s (%s) the document does not carry %s:\n%s",
				probe.offset, probe.why, want, body)
		}
		// The two attributes derived from the same d, unchanged at every
		// instant: a shortened MUP with an unmoved delay is what makes the
		// announcement a re-fetch rather than a latency change.
		for _, unchanged := range []string{
			`minBufferTime="` + nominal + `"`,
			`suggestedPresentationDelay="` + xsDuration(2*d) + `"`,
		} {
			if !strings.Contains(body, unchanged) {
				t.Errorf("at +%s (%s) the document does not carry %s:\n%s",
					probe.offset, probe.why, unchanged, body)
			}
		}
	}
}

// TestTheUpdateCadenceShortensBeforeAHandoverItAlreadyKnowsAbout is the other
// half of the count, and it is reachable rather than decorative.
//
// ADR-0002 snaps an anchor *down* to the grid boundary containing it, so a feed
// arriving at the wall clock anchors at or below the view position and the
// handover is never in the future. A feed running ahead of the wall clock is —
// internal/timing places a unit by its own timestamps and `place`'s plausibility
// clamp admits a whole minute of lead — so a Configuration can be on the log
// with its takeover still two positions above the instant a client is asking
// about. That is the announcement the shortened cadence is for.
func TestTheUpdateCadenceShortensBeforeAHandoverItAlreadyKnowsAbout(t *testing.T) {
	d := 2 * time.Second
	announced := `minimumUpdatePeriod="` + xsDuration(d/announcedUpdateDivisor) + `"`
	nominal := `minimumUpdatePeriod="` + xsDuration(d) + `"`

	for _, probe := range []struct {
		offset time.Duration
		want   string
		why    string
	}{
		{30 * time.Second, announced, "two refreshes before a takeover four seconds ahead"},
		{32 * time.Second, announced, "one refresh before it"},
		{34 * time.Second, announced, "the takeover position"},
		{38 * time.Second, announced, "two refreshes after it"},
		{40 * time.Second, nominal, "three refreshes after it, back to d"},
	} {
		body := mustRender(t, aheadOfTheClock(reconfigureEpoch.Add(probe.offset)))
		if !strings.Contains(body, probe.want) {
			t.Errorf("at +%s (%s) the document does not carry %s:\n%s",
				probe.offset, probe.why, probe.want, body)
		}
	}
}

// TestASingleConfigurationChannelNeverShortensItsUpdateCadence is the negative
// that keeps every existing golden in this tree byte-identical: the oldest
// Configuration in the log takes its numbering over at the grid origin, which is
// not a handover from anybody, so there is no takeover for the count to be
// measured against.
func TestASingleConfigurationChannelNeverShortensItsUpdateCadence(t *testing.T) {
	want := `minimumUpdatePeriod="` + xsDuration(2*time.Second) + `"`
	for _, offset := range []time.Duration{2 * time.Second, 6 * time.Second, time.Minute} {
		if body := mustRender(t, input(renderEpoch.Add(offset))); !strings.Contains(body, want) {
			t.Errorf("at +%s a one-Configuration document does not carry %s:\n%s", offset, want, body)
		}
	}
}

// TestTheAnnouncedCadenceIsAGolden. The whole document at the takeover instant,
// so the shortened attribute is read beside the Period it is shortened for
// rather than asserted on its own — and so the two attributes that must not
// move are pinned as bytes rather than as a `strings.Contains`.
func TestTheAnnouncedCadenceIsAGolden(t *testing.T) {
	in := reconfigured(reconfigureEpoch.Add(30 * time.Second))

	number, _, err := renderNumber(in)
	if err != nil {
		t.Fatalf("renderNumber: %v", err)
	}
	testgolden.Assert(t, "manifest.mpd", number)
}

// TestBothAddressingModesAnnounceTheSameCadence. newDocument is shared by the
// two modes exactly so the arithmetic every Period hangs off cannot disagree,
// and the update cadence is now part of that arithmetic. The handover's
// announcement is the same in both; away from one, the timeline document
// refreshes at d/2 and the $Number$ one at d (#360,
// TestATimelineRefreshesTwiceASegment).
func TestBothAddressingModesAnnounceTheSameCadence(t *testing.T) {
	for _, offset := range []time.Duration{30 * time.Second, 34 * time.Second} {
		in := reconfigured(reconfigureEpoch.Add(offset))
		number := mustRender(t, in)
		timeline, _, err := renderTimeline(in)
		if err != nil {
			t.Fatalf("renderTimeline: %v", err)
		}
		if got, want := updatePeriodOf(t, string(timeline)), updatePeriodOf(t, number); got != want {
			t.Errorf("at +%s the timeline document announces %s and the $Number$ one %s",
				offset, got, want)
		}
	}
}

// TestTheAnnouncedCadenceIsAPureFunctionOfTheInputAndTheViewInstant. HA-4: two
// nodes serving one channel have to render the same number, so the cadence may
// read the input and the view instant and nothing else — no clock, no store, no
// process state that a second node would not share.
func TestTheAnnouncedCadenceIsAPureFunctionOfTheInputAndTheViewInstant(t *testing.T) {
	for _, offset := range []time.Duration{30 * time.Second, 34 * time.Second, 40 * time.Second} {
		in := reconfigured(reconfigureEpoch.Add(offset))
		first := updatePeriodOf(t, mustRender(t, in))
		for range 32 {
			if again := updatePeriodOf(t, mustRender(t, in)); again != first {
				t.Fatalf("at +%s two renders announced %s and %s", offset, first, again)
			}
		}
	}
}

// --- fixtures -------------------------------------------------------------

// aheadOfTheClock is `reconfigured` with cfg-2's anchor four seconds above the
// instant it was opened at: a feed running ahead of the wall clock, which is the
// one shape that puts a handover on the log before the view instant reaches it.
func aheadOfTheClock(at time.Time) api.ManifestInput {
	in := reconfigured(at)
	for i, event := range in.Events {
		opened, ok := event.(api.IntervalOpened)
		if !ok || opened.ConfigID != 2 {
			continue
		}
		opened.Anchor.At = reconfigureEpoch.Add(34 * time.Second)
		in.Events[i] = opened
	}
	return in
}

// updatePeriodOf lifts the attribute out of a rendered document, so a test
// comparing two documents compares the number rather than two substrings that
// might both be absent.
func updatePeriodOf(t *testing.T, body string) string {
	t.Helper()

	const attribute = `minimumUpdatePeriod="`
	opens := strings.Index(body, attribute)
	if opens < 0 {
		t.Fatalf("the document carries no %s:\n%s", attribute, body)
	}
	rest := body[opens+len(attribute):]
	closes := strings.Index(rest, `"`)
	if closes < 0 {
		t.Fatalf("the document's %s is unterminated:\n%s", attribute, body)
	}
	return rest[:closes]
}
