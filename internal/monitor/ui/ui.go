package ui

import (
	"embed"
	"fmt"
	"html/template"
	"io"
	"math"
	"time"
)

// files is the page's three templates, compiled into the binary beside the
// stylesheet below.
//
// Embedded rather than read from disk because a monitoring page that stops
// rendering when somebody changes the working directory is a monitoring page
// that fails exactly when a node is being debugged. There is no asset here from
// anywhere else — no CDN, no font, no script — so the page renders identically
// on a node with no route to the internet, which is the deployment SEC-1
// describes.
//
//go:embed templates/*.html
var files embed.FS

// Stylesheet is the one embedded stylesheet, served at its own route rather than
// inlined into every render: the page refreshes itself on a timer, and a
// cacheable stylesheet is the difference between re-sending it every few seconds
// and sending it once.
//
//go:embed static/ui.css
var Stylesheet []byte

// StylesheetPath is where internal/monitor registers it. The template and the
// route read the same constant, so the page cannot ask for a path nothing
// serves.
const StylesheetPath = "/ui.css"

// Refresh is how often the page reloads itself.
//
// Five seconds is a little under the shortest segment duration the product
// ships with, so a channel that stops producing shows a freshness that visibly
// climbs rather than one that jumps. It is a meta-refresh and not a script, and
// the cost is stated rather than hidden: a reload loses the scroll position, so
// the list is built to fit a screen and the detail page puts the answer above
// the history rather than below it.
const Refresh = 5 * time.Second

var templates = template.Must(template.New("ui").Funcs(funcs).ParseFS(files, "templates/*.html"))

// Render writes the operator page for one snapshot.
//
// The template set is parsed once at package initialisation, so a syntax error
// in a template fails the first test that touches this package rather than the
// first request on a node.
func Render(w io.Writer, data any) error {
	if err := templates.ExecuteTemplate(w, "page.html", data); err != nil {
		return fmt.Errorf("ui: rendering the operator page: %w", err)
	}
	return nil
}

// funcs is the whole of what a template may compute.
//
// It is deliberately small, and every entry that touches the snapshot is a
// *rendering* of a value it already holds rather than a derivation of a new
// one: a template that could reach past its data is a second place where the
// product decides what is true. The two that touch nothing — refresh and css —
// exist so the page cannot state a cadence or a path that disagrees with the
// route serving it.
var funcs = template.FuncMap{
	"ago":       ago,
	"stamp":     stamp,
	"millis":    millis,
	"freshness": freshness,
	"bitrate":   bitrate,
	"perSecond": perSecond,
	"refresh":   func() int { return int(Refresh.Seconds()) },
	"css":       func() string { return StylesheetPath },
}

// ago renders how long before the snapshot's instant something happened.
//
// Both arguments are the RFC 3339 strings the snapshot itself carries, and the
// "now" it measures from is the snapshot's, never a clock read here. That is the
// rule this whole package is under (NFR-5): a page whose fields each read their
// own clock is a page whose fields can disagree about when it was read, and the
// disagreement would appear precisely on the slow render an operator is looking
// at because something is wrong.
//
// An empty instant renders as an em dash rather than as an age, because "this
// has never happened" is a different fact from "this happened zero seconds ago"
// — the same absent-beats-zero rule the snapshot's own optional fields are on.
func ago(instant, now string) string {
	at, err := time.Parse(time.RFC3339, instant)
	if err != nil {
		return "—"
	}
	reference, err := time.Parse(time.RFC3339, now)
	if err != nil {
		return "—"
	}
	elapsed := reference.Sub(at)
	if elapsed < 0 {
		// A future-dated instant is not an error: an EPG entry legitimately
		// starts later than the snapshot was read.
		return "in " + short(-elapsed)
	}
	return short(elapsed) + " ago"
}

// stamp renders an instant for reading. It stays UTC — every instant the product
// states is UTC (NFR-5) — and drops the timezone letter and the date when the
// date is the snapshot's own, because an operator scanning twenty rows is
// comparing times of day.
func stamp(instant string) string {
	at, err := time.Parse(time.RFC3339, instant)
	if err != nil {
		return "—"
	}
	return at.UTC().Format("2006-01-02 15:04:05Z")
}

// seconds renders a duration already expressed in seconds. It is freshness's
// body rather than a template function of its own: a template that reached a
// raw seconds value would be a template rendering a zero the snapshot meant as
// an absence.
func seconds(value float64) string { return short(time.Duration(value * float64(time.Second))) }

// freshness renders how long ago a track last completed a segment. It takes the
// pointer the snapshot resolves a track id to, so a track that has never
// completed one is a nil the caller branches on rather than a zero this function
// would render as "perfectly fresh".
func freshness(value *float64) string {
	if value == nil {
		return "—"
	}
	return seconds(*value)
}

// millis renders an optional age in milliseconds — the shape the snapshot
// carries a heartbeat age in. A nil is the channel's source never having
// reported, which is not an age at all and must not render as one.
func millis(value *int64) string {
	if value == nil {
		return "—"
	}
	return short(time.Duration(*value) * time.Millisecond)
}

// short is one duration in the shortest form that keeps the reading useful:
// milliseconds below a second, then seconds, minutes, hours, days. A channel
// that has been on slate for two days must not read "172800s".
func short(d time.Duration) string {
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", d.Milliseconds())
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd%02dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// bitrate renders bits per second in the unit an operator's own encoder
// configuration is written in.
func bitrate(bits float64) string {
	switch {
	case math.IsNaN(bits) || math.IsInf(bits, 0):
		return "—"
	case bits >= 1e6:
		return fmt.Sprintf("%.2f Mbit/s", bits/1e6)
	case bits >= 1e3:
		return fmt.Sprintf("%.0f kbit/s", bits/1e3)
	default:
		return fmt.Sprintf("%.0f bit/s", bits)
	}
}

// perSecond renders a datagram rate.
func perSecond(rate float64) string {
	if math.IsNaN(rate) || math.IsInf(rate, 0) {
		return "—"
	}
	return fmt.Sprintf("%.0f/s", rate)
}
