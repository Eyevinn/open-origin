package ui

import (
	"strings"
	"testing"
	"time"
)

// The page's goldens pin what these produce for one snapshot. These pin the
// boundaries between the forms, which a golden cannot reach without a fixture
// per branch — and the boundaries are where a duration renderer goes wrong:
// "172800s" for a channel that has been on slate for two days is a true number
// and an unreadable one.
func TestOneDurationIsRenderedInTheShortestUsefulForm(t *testing.T) {
	for _, c := range []struct {
		in   time.Duration
		want string
	}{
		{0, "0ms"},
		{412 * time.Millisecond, "412ms"},
		{999 * time.Millisecond, "999ms"},
		{time.Second, "1.0s"},
		{90500 * time.Millisecond, "1m30s"},
		{59 * time.Second, "59.0s"},
		{time.Minute, "1m00s"},
		{59*time.Minute + 59*time.Second, "59m59s"},
		{time.Hour, "1h00m"},
		{25*time.Hour + 30*time.Minute, "1d01h"},
		{50 * 24 * time.Hour, "50d00h"},
	} {
		if got := short(c.in); got != c.want {
			t.Errorf("short(%s) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestAnAgeIsMeasuredFromTheInstantItIsGiven, not from a clock. The reference
// here is a date long past, so anything reading a real clock renders an age in
// the millions of seconds — which is the whole rule this package is under
// (NFR-5) and the one that a template is easiest to break.
func TestAnAgeIsMeasuredFromTheInstantItIsGiven(t *testing.T) {
	const now = "2026-08-14T11:00:00Z"

	for _, c := range []struct {
		instant, want string
	}{
		{"2026-08-14T10:58:30Z", "1m30s ago"},
		{"2026-08-14T11:00:00Z", "0ms ago"},
		// Future-dated is not an error: an EPG entry legitimately announces a
		// programme that has not started.
		{"2026-08-14T11:25:00Z", "in 25m00s"},
		// Absent, and anything unparsable, is an em dash and never an age. A
		// zero rendered as "0ms ago" for a fact that never happened is the
		// absent-beats-zero rule broken at the last possible moment.
		{"", "—"},
		{"not a time", "—"},
	} {
		if got := ago(c.instant, now); got != c.want {
			t.Errorf("ago(%q, %q) = %q, want %q", c.instant, now, got, c.want)
		}
	}
	if got := ago("2026-08-14T10:58:30Z", "not a time"); got != "—" {
		t.Errorf("an age against an unreadable reference = %q, want an em dash", got)
	}
}

// TestARateIsRenderedInTheUnitAnEncoderIsConfiguredIn: an operator comparing the
// page with their own encoder configuration is reading megabits.
func TestARateIsRenderedInTheUnitAnEncoderIsConfiguredIn(t *testing.T) {
	for _, c := range []struct {
		in   float64
		want string
	}{
		{0, "0 bit/s"},
		{999, "999 bit/s"},
		{1000, "1 kbit/s"},
		{128_000, "128 kbit/s"},
		{4_812_400, "4.81 Mbit/s"},
	} {
		if got := bitrate(c.in); got != c.want {
			t.Errorf("bitrate(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

// TestAnAbsentReadingIsNeverRenderedAsAZero is the absent-beats-zero rule at the
// last place it can be broken. A track that has never completed a segment and a
// track that completed one this instant are different facts, and only one of
// them is "perfectly fresh".
func TestAnAbsentReadingIsNeverRenderedAsAZero(t *testing.T) {
	if got := freshness(nil); got != "—" {
		t.Errorf("freshness(nil) = %q, want an em dash", got)
	}
	if got := millis(nil); got != "—" {
		t.Errorf("millis(nil) = %q, want an em dash", got)
	}
	zero, zeroMS := 0.0, int64(0)
	if got := freshness(&zero); got != "0ms" {
		t.Errorf("freshness(0) = %q, want a real zero", got)
	}
	if got := millis(&zeroMS); got != "0ms" {
		t.Errorf("millis(0) = %q, want a real zero", got)
	}
}

// TestTheStylesheetIsEmbeddedAndComplete: the route serves these bytes, and a
// build that embedded an empty file would serve an unstyled page rather than
// failing.
func TestTheStylesheetIsEmbeddedAndComplete(t *testing.T) {
	if len(Stylesheet) == 0 {
		t.Fatal("the embedded stylesheet is empty")
	}
	if !strings.Contains(string(Stylesheet), "prefers-color-scheme") {
		t.Error("the stylesheet has lost its dark palette")
	}
	// Nothing in it may reach off the node — @import and url() are the two ways
	// a stylesheet fetches, and both would break the offline rendering the page
	// is built for (SEC-1).
	for _, forbidden := range []string{"@import", "url("} {
		if strings.Contains(string(Stylesheet), forbidden) {
			t.Errorf("the stylesheet carries %q; it must fetch nothing", forbidden)
		}
	}
}
