package monitor

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/config"
	"github.com/Eyevinn/fluxpackr/internal/hub"
	"github.com/Eyevinn/fluxpackr/internal/preview"
	"github.com/Eyevinn/fluxpackr/internal/testgolden"
	"github.com/Eyevinn/fluxpackr/internal/testroutes"
	"github.com/Eyevinn/fluxpackr/internal/timeline"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The page's goldens are written against scripted channel states, the same way
// the /api/streams goldens are and for the same reason: the page is a pure
// function of one snapshot, so pinning its rendering needs no pipeline, no
// goroutine and no clock — and a state this milestone cannot reach yet can still
// have its rendering reviewed before something starts producing it.
//
// pageEpoch is deliberately not stateEpoch. The scripted clock the fixtures run
// on reads 11:00:00 and stateEpoch is two minutes *after* it, which the JSON
// body never noticed because it prints instants rather than ages; a page that
// prints ages would have rendered "in 2m03s" for a channel that had already
// started. Every instant below is before the clock, which is what a real
// snapshot looks like.
var pageEpoch = time.Date(2026, time.August, 14, 10, 0, 0, 0, time.UTC)

// TestEveryNonGetControlRouteIsOneOfTheDeclaredMutations is what
// TestTheOperatorSurfaceMutatesNothingButTheConfigDryRun became when MON-9
// landed, and it is the same property with one clause changed.
//
// Before M3 the property was "nothing on this listener mutates but the dry
// run", and the comment there said this list "is where its routes have to be
// declared" when ADR-0011's transactional mutation path arrived. It has
// arrived, so the list is declared — below, as data — and the property is now
// "nothing on this listener mutates but these". An eighth mutating route, or a
// ninth non-GET of any kind, still fails here on the commit that adds it.
//
// The walk is over *every* registered route rather than over the ones this
// package's UI added, because the failure being guarded against is a route
// appearing anywhere on the control listener. It is the same walk auth_test.go
// asserts the guard over, for the same reason (internal/testroutes).
func TestEveryNonGetControlRouteIsOneOfTheDeclaredMutations(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	// POST /api/config/validate changes nothing — it runs the same config.Load
	// the signal handler runs and reports what would happen — but it is a POST
	// because the document is a body, so it is on this list as a dry run rather
	// than as a mutation.
	//
	// The five below are MON-9's transactions (handler.go, transaction.go), and
	// naming them here is deliberate friction: adding a mutating control route
	// means editing a test that says what the rule is, rather than widening a
	// rule by accident.
	declared := map[testroutes.Route]string{
		{Method: http.MethodPost, Pattern: "/api/config/validate"}:         "the dry run: validates, changes nothing",
		{Method: http.MethodPut, Pattern: "/api/config"}:                   "MON-9: replace the whole document",
		{Method: http.MethodPut, Pattern: "/api/config/channels/{id}"}:     "MON-9: stage one channel",
		{Method: http.MethodDelete, Pattern: "/api/config/channels/{id}"}:  "MON-9: remove one channel",
		{Method: http.MethodPut, Pattern: "/api/config/templates/{id}"}:    "MON-9: stage one template",
		{Method: http.MethodDelete, Pattern: "/api/config/templates/{id}"}: "MON-9: remove one template",

		// MON-3's two forms (#144). They are on the page's own prefix and not
		// under /api, so the two surfaces stay legible apart here and in a log —
		// and they are POSTs because an HTML form has no other verb, not
		// because a method override put a dispatch in front of this walk.
		{Method: http.MethodPost, Pattern: "/config/channels/{id}"}:  "MON-3: the channel form, over MON-9's transaction",
		{Method: http.MethodPost, Pattern: "/config/templates/{id}"}: "MON-3: the template form, over the same",
	}

	routes, err := testroutes.Of(handler)
	if err != nil {
		t.Fatalf("walking the control router: %v", err)
	}
	if len(routes) < 14 {
		t.Fatalf("the control router walked to only %d routes (%v); the walk is not seeing the tree",
			len(routes), routes)
	}

	seen := make(map[testroutes.Route]bool, len(declared))
	for _, route := range routes {
		if _, ok := declared[route]; ok {
			seen[route] = true
			continue
		}
		if route.Method != http.MethodGet {
			t.Errorf("%s is registered on the control listener and is neither a GET nor one of the "+
				"declared mutations; every route that changes this node has to be named in this test",
				route)
		}
	}
	for route, why := range declared {
		if !seen[route] {
			t.Errorf("%s is declared here (%s) but is not registered; a rule about a route that does "+
				"not exist protects nothing", route, why)
		}
	}
}

// TestThePageAnswers401Unauthenticated: the whole of what this page publishes —
// which channels this node runs, what they are called, what is on air — is the
// control plane's inventory, and SEC-1 puts it behind the guard on a listener of
// its own. auth_test.go asserts this over every route; it is asserted here by
// name as well, because this is the route somebody would be tempted to leave
// open so a browser could reach it without a credential.
func TestThePageAnswers401Unauthenticated(t *testing.T) {
	handler, _ := guardedControl(t, io.Discard)

	for _, target := range []string{"/", "/?channel=ch-a", "/ui.css"} {
		if got := do(t, handler, http.MethodGet, target, nil).Code; got != http.StatusUnauthorized {
			t.Errorf("GET %s unauthenticated = %d, want %d", target, got, http.StatusUnauthorized)
		}
	}
}

// TestThePageRendersWithNoChannels is the state a node spends its first seconds
// in, and the one an empty table would say nothing about. The page says what
// /readyz says about it instead: nothing to serve is not readiness.
func TestThePageRendersWithNoChannels(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	response := do(t, handler, http.MethodGet, "/", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	if got := response.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
		t.Errorf("Content-Type = %q", got)
	}
	testgolden.Assert(t, "empty", response.Body.Bytes())
}

// TestThePageListsAChannelThatWasRefusedAndOneThatNeverHeartbeat pins the two
// entries an operator most needs on the list and the two the page is most likely
// to be written without.
//
// A rejected channel stays on the list *with its reason*: "why isn't my channel
// running" must not require reading logs, and a page that only listed running
// channels would answer it with silence. A channel whose source has never
// reported shows "never" rather than an age — the same absent-beats-zero rule
// the body is on, because a heartbeat age of zero reads as perfectly healthy.
func TestThePageListsAChannelThatWasRefusedAndOneThatNeverHeartbeat(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{
		{
			ID: "ch-a", Lifecycle: hub.LifecycleRunning, Restarts: 2, ConfigHash: "a12f9c04",
			Since:         pageEpoch,
			LastHeartbeat: pageEpoch.Add(time.Hour), HeartbeatAge: 412 * time.Millisecond,
		},
		{
			// Admitted, started, and its source has never once reported. The
			// state is what a channel looks like between being built and its
			// first datagram — or for as long as a misconfigured input lasts.
			ID: "ch-silent", Lifecycle: hub.LifecycleRunning, ConfigHash: "7f3b1d55",
			Since: pageEpoch.Add(30 * time.Minute),
		},
		{
			ID: "ch-z", Lifecycle: hub.LifecycleRejected, ConfigHash: "d3391f70",
			Reason: "at_capacity: this node is configured for 4 channels and already runs 4",
			Since:  pageEpoch,
		},
	})
	producing(deps, "ch-a", ChannelFiller, nil)
	// Forty seconds on slate, and the segments still landing on the grid: the
	// reading MON-14 exists for, and the one an operator most needs the list to
	// show without opening the channel.
	deps.Clock.Advance(40 * time.Second)
	deps.Health.Channel("ch-a").SegmentProduced("v1080", 1, deps.Clock.Now().Add(-900*time.Millisecond))

	response := do(t, handler, http.MethodGet, "/", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET / = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	testgolden.Assert(t, "rejected-and-silent", response.Body.Bytes())
}

// TestTheDetailPageRendersEverythingAChannelPublishes is the whole per-channel
// surface in one render: the two axes, the input rate, declared versus
// producing tracks with their freshness and filled counts, the service and
// programme readouts, and the event history.
func TestTheDetailPageRendersEverythingAChannelPublishes(t *testing.T) {
	events := timeline.New()
	handler, deps := control(t, declaring(map[api.ChannelID]string{
		// The programme readout is the channel's schedule's (#1294).
		"ch-a": xmltvSchedule(t, "15m",
			xmltvEntry{"Rapport", nodeNow.Add(-5 * time.Minute), nodeNow.Add(25 * time.Minute)},
			xmltvEntry{"Sportnytt", nodeNow.Add(25 * time.Minute), nodeNow.Add(40 * time.Minute)}),
	}), scripted{{
		ID: "ch-a", Lifecycle: hub.LifecycleRunning, Restarts: 2, ConfigHash: "a12f9c04",
		Since:         pageEpoch,
		LastHeartbeat: pageEpoch.Add(time.Hour), HeartbeatAge: 412 * time.Millisecond,
		// Three declared inputs to two different ends: what each one is, which
		// is answered for all three, and what is arriving on it, which only the
		// two datagram transports below meter. The CMAF-Ingest row is the one
		// the table has to render without a rate — it counts access units, not
		// packets (#166, ING-14).
		//
		// All three wear the inherited-timeline badge, and they wear it because
		// this channel declares `anchorSource: cmaf-ingest-tfdt` — not because
		// of the door any of them is on (#248). An anchor belongs to a channel,
		// so a fixture that set it on one input of three would be a channel
		// that cannot exist, and the SRT and UDP rows below are what makes the
		// badge legible as the channel's anchor rather than as a second
		// spelling of the transport's name.
		Inputs: []hub.InputDescription{
			{Name: "primary", SourceInfo: api.SourceInfo{
				Transport: "srt", Endpoint: "srt://ch-a/primary", TimelineInherited: true}},
			{Name: "backup", SourceInfo: api.SourceInfo{
				Transport: "udp", Endpoint: "udp://239.0.0.7:5000", TimelineInherited: true}},
			{Name: "contribution", SourceInfo: api.SourceInfo{
				Transport: "cmaf-ingest", Endpoint: "cmaf-ingest:///live/ch-a",
				TimelineInherited: true}},
		},
	}}, func(o *Options) { o.Events = events })

	// The channel entered DEGRADED ninety-five seconds before the snapshot, so
	// the state is stamped first and the clock is then moved: a scripted state
	// whose instant is the snapshot's own would render "0ms ago", which is a
	// reading no running channel ever shows.
	reporter := deps.Health.Channel("ch-a")
	reporter.State(ChannelDegraded)
	deps.Clock.Advance(95 * time.Second)
	now := deps.Clock.Now()

	// Three declared tracks and one partial loss, which is the whole reason the
	// declared set is published beside the freshness map: v360 has never
	// completed a segment and is absent from that map entirely, and a-en's last
	// segment landed fourteen seconds ago and came from the generator.
	reporter.SegmentProduced("v1080", 1, now.Add(-900*time.Millisecond))
	reporter.SegmentProduced("a-en", 1, now.Add(-14*time.Second))
	reporter.TrackMissing("v1080", false)
	reporter.TrackMissing("a-en", true)
	reporter.TrackMissing("v360", true)
	reporter.SegmentFilled("a-en", 7)
	reporter.SegmentFilled("a-en", 8)
	reporter.IngestRate("primary", 4_812_400, 1478, now.Add(-800*time.Millisecond))
	reporter.IngestRate("backup", 0, 0, now.Add(-38*time.Second))
	reporter.ServiceObserved(1010, "SVT1 HD", "Sveriges Television", now.Add(-1200*time.Millisecond))

	appendEvents(t, events, "ch-a",
		api.ConfigurationOpened{ConfigID: 1, Tracks: []api.TrackID{"v1080", "v360", "a-en"},
			Opened: now.Add(-90 * time.Minute)},
		api.IntervalOpened{ConfigID: 1, IntervalID: 1, Opened: now.Add(-90 * time.Minute)},
		api.StateChange{ChannelID: "ch-a", State: ChannelLive, Changed: now.Add(-89 * time.Minute)},
		api.IntervalClosed{ConfigID: 1, IntervalID: 1, Reason: api.IntervalAnchorBroken,
			Closed: now.Add(-20 * time.Minute)},
		api.IntervalOpened{ConfigID: 1, IntervalID: 2, Opened: now.Add(-20*time.Minute + time.Second)},
		api.FillerOpened{ConfigID: 1, From: now.Add(-95 * time.Second)},
		api.StateChange{ChannelID: "ch-a", State: ChannelDegraded,
			Reason: "the a-en input stopped arriving", Changed: now.Add(-95 * time.Second)},
	)

	response := do(t, handler, http.MethodGet, "/?channel=ch-a", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET /?channel=ch-a = %d, want %d: %s", response.Code, http.StatusOK, response.Body)
	}
	testgolden.Assert(t, "detail", response.Body.Bytes())
}

// TestThePreviewsRefusalsAreExplainedRatherThanShownAsABrokenImage is the
// difference between a page an operator trusts and one they learn to ignore.
//
// Both refusals are *normal* answers on a healthy node — a channel that started
// two seconds ago has produced no IDR, and an AV1 channel never will, because
// hiav1 is generator-only and ADR-0014's answer is a subprocess this build does
// not run — so neither may render as an <img> with a broken-image icon, and the
// two need different sentences because an operator does a different thing about
// each. HEVC was the second channel here until hi265 landed and it decoded.
func TestThePreviewsRefusalsAreExplainedRatherThanShownAsABrokenImage(t *testing.T) {
	cells := preview.NewCells()
	channels := scripted{
		{ID: "ch-new", Lifecycle: hub.LifecycleRunning, ConfigHash: "a12f9c04", Since: pageEpoch},
		{ID: "ch-av1", Lifecycle: hub.LifecycleRunning, ConfigHash: "7f3b1d55", Since: pageEpoch},
	}
	handler, deps := control(t, config.Load, channels, func(o *Options) {
		o.Preview = preview.New(preview.Options{Cells: cells, Clock: o.Clock})
	})

	// ch-av1 has delivered a picture; nothing on this node can decode it.
	cells.For("ch-av1").Put(api.CodecAV1, nil, []byte{0, 0, 0, 1}, deps.Clock.Now())

	for _, want := range []struct {
		channel string
		golden  string
		phrase  string
	}{
		{"ch-new", "preview-no-idr", "has not delivered a random-access picture yet"},
		{"ch-av1", "preview-unsupported", "no in-process decoder"},
	} {
		response := do(t, handler, http.MethodGet, "/?channel="+want.channel, nil)
		if response.Code != http.StatusOK {
			t.Fatalf("GET /?channel=%s = %d: %s", want.channel, response.Code, response.Body)
		}
		if strings.Contains(response.Body.String(), "<img") {
			t.Errorf("%s renders an <img> for a picture that cannot be produced:\n%s",
				want.channel, response.Body)
		}
		if !strings.Contains(response.Body.String(), want.phrase) {
			t.Errorf("%s does not explain the refusal (%q missing):\n%s",
				want.channel, want.phrase, response.Body)
		}
		testgolden.Assert(t, want.golden, response.Body.Bytes())
	}
}

// TestAServiceNameCarryingMarkupRendersInert is the assertion that would
// otherwise never fire.
//
// Service and programme names arrive from the network. #33 sanitises them on
// ingress — control and format characters dropped, bounded to 64 runes — so the
// string reaching the template is already safe, which means an escaping bug here
// would be invisible in every normal operation and would appear only against a
// hostile multiplex. Nothing but a direct assertion catches that, so this is it:
// the markup must survive as text and must not survive as markup.
func TestAServiceNameCarryingMarkupRendersInert(t *testing.T) {
	const hostile = `<script>alert('pwned')</script>`

	handler, deps := control(t, declaring(map[api.ChannelID]string{
		"ch-a": xmltvSchedule(t, "15m",
			xmltvEntry{`</td><script>fetch('/api/config')</script>`, nodeNow, nodeNow.Add(time.Hour)}),
	}), scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, ConfigHash: "a12f9c04", Since: pageEpoch},
	})
	reporter := deps.Health.Channel("ch-a")
	reporter.State(ChannelLive)
	reporter.ServiceObserved(1010, hostile, `"><img src=x onerror=alert(1)>`, deps.Clock.Now())

	body := do(t, handler, http.MethodGet, "/?channel=ch-a", nil).Body.String()

	// What must not survive is a tag. The *text* "onerror=alert(1)" is on the
	// page and is meant to be — it is what the multiplex called itself, and a
	// page that hid it would be hiding evidence of the attempt; what would make
	// it dangerous is a `<` in front of it that a browser parsed, and that is
	// what these three look for.
	for _, live := range []string{"<script", "<img src=x", "</td><"} {
		if strings.Contains(body, live) {
			t.Errorf("the page carries %q as markup; a hostile multiplex can script this page:\n%s", live, body)
		}
	}
	// The other half: escaping that ate the name would be a page that could not
	// tell an operator what the stream called itself.
	if !strings.Contains(body, "&lt;script&gt;") {
		t.Errorf("the service name is not on the page at all, escaped or otherwise:\n%s", body)
	}
}

// TestEveryAgeOnThePageIsMeasuredFromTheSnapshotsInstant is NFR-5 as it applies
// to a rendered page.
//
// Ninety seconds is a number no wall clock will produce: the fixtures run on a
// scripted clock pinned to a date in the past, so a template that read a clock
// of its own would render an age in the millions of seconds. The rule it is
// holding is narrower than "the clock is injected" — every age on one page has
// to come from *one* reading, or two fields of one page can disagree about when
// the page was read, which happens precisely on the slow render an operator is
// looking at because something is wrong.
func TestEveryAgeOnThePageIsMeasuredFromTheSnapshotsInstant(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, ConfigHash: "a12f9c04", Since: pageEpoch},
	})
	reporter := deps.Health.Channel("ch-a")
	reporter.State(ChannelLive)
	deps.Clock.Advance(90 * time.Second)

	body := do(t, handler, http.MethodGet, "/", nil).Body.String()
	if !strings.Contains(body, "1m30s ago") {
		t.Errorf("the time in state is not 1m30s after the snapshot's own instant; "+
			"something read a second clock:\n%s", body)
	}
}

// TestTheDetailOfARefusedChannelCarriesItsReason. A rejected channel has a
// detail page like any other — it is a channel in the operator's own document —
// and the one thing it has to say is why it is not running. Every other section
// on it is an empty state, which is the other half of what is checked here:
// each of them says why it is empty rather than rendering a blank table.
func TestTheDetailOfARefusedChannelCarriesItsReason(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{{
		ID: "ch-z", Lifecycle: hub.LifecycleRejected, ConfigHash: "d3391f70",
		Reason: "not_my_shard: channel ch-z hashes to shard 3 and this node owns 0-1",
		Since:  pageEpoch,
		// A refused channel still says what it is declared on. That is the one
		// section here that is not an empty state, and deliberately: "which
		// streamid was that channel on" is asked most often about the channel
		// that is not running, and the answer does not depend on a pipeline
		// ever having existed (#166).
		Inputs: []hub.InputDescription{
			{Name: "main", SourceInfo: api.SourceInfo{
				Transport: "srt", Endpoint: "srt://ch-z/main"}},
		},
	}}, func(o *Options) { o.Events = timeline.New() })

	body := do(t, handler, http.MethodGet, "/?channel=ch-z", nil).Body.String()
	for _, want := range []string{
		"not_my_shard: channel ch-z hashes to shard 3 and this node owns 0-1",
		"no stage has reported on this channel",
		"srt://ch-z/main",
		"not metered",
		"No Configuration has opened on this channel",
		"No SDT has been read",
		"This channel's schedule has not been read yet",
		"Nothing has happened on this channel",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the detail of a refused channel does not say %q:\n%s", want, body)
		}
	}
}

// TestAChannelThisNodeDoesNotRunSaysSoAndNamesIt: a mistyped id has to produce a
// sentence an operator can act on. It is the argument previewJPEG makes for
// putting the channel in a query parameter rather than in the router's tree —
// there, a typo 404s from the mux with nothing in it.
func TestAChannelThisNodeDoesNotRunSaysSoAndNamesIt(t *testing.T) {
	handler, _ := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Since: pageEpoch},
	})

	response := do(t, handler, http.MethodGet, "/?channel=ch-typo", nil)
	if response.Code != http.StatusNotFound {
		t.Fatalf("GET /?channel=ch-typo = %d, want %d", response.Code, http.StatusNotFound)
	}
	if !strings.Contains(response.Body.String(), "ch-typo") {
		t.Errorf("the refusal does not name the channel asked for: %s", response.Body)
	}
}

// TestTheEventHistoryIsNewestFirstAndBounded: a channel flapping once a second
// must not push everything else off the screen, and keeping the *oldest* forty
// of such a channel would be the exact opposite of what a status page is for.
func TestTheEventHistoryIsNewestFirstAndBounded(t *testing.T) {
	events := timeline.New()
	handler, deps := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Since: pageEpoch},
	}, func(o *Options) { o.Events = events })

	now := deps.Clock.Now()
	flapping := make([]api.TimelineEvent, 0, historyLimit+10)
	for i := range historyLimit + 10 {
		flapping = append(flapping, api.StateChange{
			ChannelID: "ch-a", State: ChannelFiller,
			Reason:  "flap " + string(rune('a'+i%26)) + itoa(i),
			Changed: now.Add(-time.Duration(historyLimit+10-i) * time.Second),
		})
	}
	appendEvents(t, events, "ch-a", flapping...)

	body := do(t, handler, http.MethodGet, "/?channel=ch-a", nil).Body.String()
	if got := strings.Count(body, `<span class="kind">`); got != historyLimit {
		t.Errorf("the history rendered %d rows, want the %d newest", got, historyLimit)
	}
	newest := flapping[len(flapping)-1].(api.StateChange).Reason
	oldest := flapping[0].(api.StateChange).Reason
	if !strings.Contains(body, newest) {
		t.Errorf("the newest event %q is not on the page", newest)
	}
	if strings.Contains(body, oldest) {
		t.Errorf("the oldest event %q survived the bound; the history is trimmed from the wrong end", oldest)
	}
}

// TestAnEmptyHistorySaysWhyItIsEmpty. Three different facts render as an empty
// table — this node keeps no timeline, the channel has none in the window, the
// read failed — and an unexplained empty table reads as "nothing happened",
// which is only one of the three.
func TestAnEmptyHistorySaysWhyItIsEmpty(t *testing.T) {
	withTimeline, _ := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Since: pageEpoch},
	}, func(o *Options) { o.Events = timeline.New() })
	without, _ := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, Since: pageEpoch},
	})

	if body := do(t, withTimeline, http.MethodGet, "/?channel=ch-a", nil).Body.String(); !strings.Contains(
		body, "Nothing has happened on this channel") {
		t.Errorf("a channel with an empty window does not say so:\n%s", body)
	}
	if body := do(t, without, http.MethodGet, "/?channel=ch-a", nil).Body.String(); !strings.Contains(
		body, "keeps no timeline") {
		t.Errorf("a node with no timeline does not say so:\n%s", body)
	}
}

// TestTheStylesheetIsServedFromTheBinary: no CDN, no runtime fetch, nothing read
// from disk — the page has to render identically on a node with no route to the
// internet and no working directory anybody remembers (SEC-1).
func TestTheStylesheetIsServedFromTheBinary(t *testing.T) {
	handler, _ := control(t, config.Load, nil)

	response := do(t, handler, http.MethodGet, "/ui.css", nil)
	if response.Code != http.StatusOK {
		t.Fatalf("GET /ui.css = %d, want %d", response.Code, http.StatusOK)
	}
	if got := response.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/css") {
		t.Errorf("Content-Type = %q", got)
	}
	if response.Body.Len() == 0 {
		t.Error("the stylesheet is empty")
	}
}

// TestThePageCarriesNoExternalReference is the other half of the rule above, and
// the half a stylesheet test cannot make: a page that renders offline is a page
// with nothing in it pointing anywhere else. Checked against the rendered bytes
// rather than against the template source, because the template is not what a
// browser receives.
func TestThePageCarriesNoExternalReference(t *testing.T) {
	handler, deps := control(t, config.Load, scripted{
		{ID: "ch-a", Lifecycle: hub.LifecycleRunning, ConfigHash: "a12f9c04", Since: pageEpoch},
	}, func(o *Options) { o.Events = timeline.New() })
	producing(deps, "ch-a", ChannelLive, map[api.TrackID]time.Duration{"v1080": time.Second})

	for _, target := range []string{"/", "/?channel=ch-a"} {
		body := do(t, handler, http.MethodGet, target, nil).Body.String()
		for _, forbidden := range []string{"http://", "https://", "//cdn", "<script"} {
			if strings.Contains(body, forbidden) {
				t.Errorf("GET %s carries %q; the page must render with no network but this node's own:\n%s",
					target, forbidden, body)
			}
		}
	}
}

// --- fixtures -------------------------------------------------------------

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

// itoa keeps the flapping fixture's reasons distinct without pulling strconv in
// for one call.
func itoa(n int) string {
	if n < 10 {
		return string(rune('0' + n))
	}
	return itoa(n/10) + string(rune('0'+n%10))
}
