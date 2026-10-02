package output

import (
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The origin's half of the multi-Period change, which is the half that can be
// correct in the renderer and deliver nothing here.
//
// internal/dash reads two Configurations' grids and inits out of
// api.ManifestInput.Events, and nothing in this package was changed to put them
// there — the bridge already queries the whole log rather than the window,
// because an event opening the Configuration in force may predate the window.
// "Already true" and "true because a test says so" read the same until one of
// them is asserted, and this is the assertion: the same defect would come back
// the day somebody bounds that query by the window it renders.
//
// internal/channel's reconfigure_test.go (same basename) proves the Sink itself
// opens a new Configuration on a paramset change; internal/dash's proves the
// MPD appends a Period rather than replacing one; internal/hls's proves the
// media playlist carries the boundary as a discontinuity and second EXT-X-MAP.
// This file closes the loop over HTTP: that a real writer, store, and timeline
// together leave both Configurations' segments actually fetchable, not just
// correctly described.

// TestAReconfigurationIsTwoPeriodsAndBothAreFetchable drives a real
// reconfiguration through the real writer, the real store and the real timeline,
// and then holds the served documents to the bytes behind them.
//
// A 200 on a position the manifest lists is the claim; two Periods is what makes
// the claim about a channel rather than about a Configuration.
func TestAReconfigurationIsTwoPeriodsAndBothAreFetchable(t *testing.T) {
	origin, written := fixture(t)
	reconfigure(t, written, originEpoch.Add(6*time.Second), firstSegment+3, 3)

	at := originEpoch.Add(12 * time.Second)
	body, response := get(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+
		strconv.FormatInt(at.UnixMilli(), 10))
	if response.Code != http.StatusOK {
		t.Fatalf("GET manifest.mpd = %d, want 200", response.Code)
	}

	document := string(body)
	for _, want := range []string{
		`<Period id="cfg-1" start="PT0S">`,
		`initialization="../1/v720/init-1.mp4"`,
		`initialization="../2/v720/init-1.mp4"`,
		`startNumber="` + strconv.FormatInt(firstSegment+3, 10) + `"`,
	} {
		if !strings.Contains(document, want) {
			t.Errorf("the MPD does not carry %s:\n%s", want, document)
		}
	}
	if got := strings.Count(document, "<Period "); got != 2 {
		t.Fatalf("a reconfiguration produced %d Periods, want 2:\n%s", got, document)
	}

	// The newer Period starts where its numbering takes over, checked as the
	// relation rather than against a transcribed literal: Period@start is
	// @startNumber segments after the grid's origin.
	if got, want := periodStart(t, document, "cfg-2"), (firstSegment+3)*2; got != want {
		t.Errorf("the newer Period starts at %d s, want %d s (segment %d on a 2 s grid):\n%s",
			got, want, firstSegment+3, document)
	}
	if !strings.Contains(document, `availabilityStartTime="1970-01-01T00:00:00Z"`) {
		t.Errorf("the availability start moved with the Configuration:\n%s", document)
	}

	// And the enumerating document, which is where a wrong bound is a positive
	// claim rather than an arithmetic a client may find nothing at the end of.
	timelineBody, response := get(t, origin, "/channels/ch-a/dash/timeline.mpd?nowMS="+
		strconv.FormatInt(at.UnixMilli(), 10))
	if response.Code != http.StatusOK {
		t.Fatalf("GET timeline.mpd = %d, want 200", response.Code)
	}
	addresses := listedAddresses(t, string(timelineBody))
	if len(addresses) == 0 {
		t.Fatalf("the timeline document lists nothing:\n%s", timelineBody)
	}

	configurations := map[string]bool{}
	for _, address := range addresses {
		configurations[strings.SplitN(strings.TrimPrefix(address, "/channels/ch-a/"), "/", 2)[0]] = true
		if _, listed := get(t, origin, address); listed.Code != http.StatusOK {
			t.Errorf("%s is listed and answers %d, want 200", address, listed.Code)
		}
	}
	for _, configuration := range []string{"1", "2"} {
		if !configurations[configuration] {
			t.Errorf("the timeline lists nothing from configuration %s: %v", configuration, addresses)
		}
	}
}

// TestAPeriodIsDroppedOnceItsPositionsLeaveTheWindow is the other half of what
// keeps the document bounded, driven through the origin so the window that drops
// it is the one an operator configured rather than one a fixture set.
func TestAPeriodIsDroppedOnceItsPositionsLeaveTheWindow(t *testing.T) {
	origin, written := fixture(t)
	// Producing up to the view instant, so the newer Period lists a segment.
	reconfigure(t, written, originEpoch.Add(6*time.Second), firstSegment+3, 60)

	// Two minutes past the boundary, against the fixture's one-minute window.
	at := originEpoch.Add(2 * time.Minute)
	body, response := get(t, origin, "/channels/ch-a/dash/manifest.mpd?nowMS="+
		strconv.FormatInt(at.UnixMilli(), 10))
	if response.Code != http.StatusOK {
		t.Fatalf("GET manifest.mpd = %d, want 200", response.Code)
	}

	document := string(body)
	if strings.Contains(document, `<Period id="cfg-1"`) {
		t.Errorf("a Period outlived the window that named its positions:\n%s", document)
	}
	if got, want := periodStart(t, document, "cfg-2"), (firstSegment+3)*2; got != want {
		t.Errorf("the surviving Period starts at %d s, want %d s — it moved when its neighbour went:\n%s",
			got, want, document)
	}
}

// --- fixtures -------------------------------------------------------------

// reconfigure opens a second Configuration on the fixture's channel and writes
// segments into it, the way internal/channel does at a reconfigure boundary: a
// new ConfigID, a new writer, a fresh init for every track, and an anchor of its
// own. The store and the timeline are the ones the first Configuration wrote to,
// because a channel is what the two share.
func reconfigure(t *testing.T, written writtenChannel, at time.Time, from, segments int64) {
	t.Helper()
	reconfigureOn(t, written, secondGrid(2*timing.VideoTimescale), at, from, segments)
}

// secondGrid is the fixture's grid with another segmentDuration, which is what a
// segmentDuration change mints a Configuration on (#533).
func secondGrid(d int64) api.GridConfig {
	return api.GridConfig{
		SegmentDuration:   d,
		Timescale:         timing.VideoTimescale,
		FrameRate:         api.Rational{Num: 25, Den: 1},
		AvailabilityStart: timing.Epoch(),
	}
}

// reconfigureOn is reconfigure on a grid of the caller's choosing; from is a
// position on that grid.
func reconfigureOn(t *testing.T, written writtenChannel, grid api.GridConfig, at time.Time, from, segments int64) {
	t.Helper()

	writer, err := NewWriter(t.Context(), WriterOptions{
		Channel:     "ch-a",
		ConfigID:    2,
		Store:       written.segments,
		Timeline:    written.events,
		Checkpoints: written.events,
		Clock:       timing.NewScriptedClock(at),
		Grid:        grid,
		Tracks:      []api.TrackID{"a-main", "v720"},
		Inits: []Init{
			{
				Ref:  api.InitRef{Track: "v720", Version: 1, ParamSets: videoParamSets},
				Data: []byte("second-video-init-bytes"),
			},
			{
				Ref:  api.InitRef{Track: "a-main", Version: 1, ParamSets: audioParamSets},
				Data: []byte("second-audio-init-bytes"),
			},
		},
		Classification: api.ClassificationPolicy{DriftTolerance: time.Second, Debounce: 8},
		Anchor:         api.TimingAnchor{PTS: 0, At: at},
		Window:         60 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewWriter for the second Configuration: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })

	for i := range segments {
		for _, track := range []api.TrackID{"a-main", "v720"} {
			segment, beginErr := writer.BeginSegment(track, from+i)
			if beginErr != nil {
				t.Fatalf("BeginSegment: %v", beginErr)
			}
			if err := segment.Append([]byte("reconfigured-segment-bytes")); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if err := segment.Complete(); err != nil {
				t.Fatalf("Complete: %v", err)
			}
		}
	}
}

// periodStart reads one Period's @start out of the served document and returns
// it in seconds. It parses the attribute rather than formatting an expectation,
// because the two directions are not the same test: an expectation built with
// the writer's own formatter would agree with a formatter that was wrong.
func periodStart(t *testing.T, document, id string) int64 {
	t.Helper()

	period := regexp.MustCompile(`<Period id="` + regexp.QuoteMeta(id) + `" start="([^"]+)"`)
	found := period.FindStringSubmatch(document)
	if found == nil {
		t.Fatalf("the document carries no Period %s:\n%s", id, document)
	}

	// xs:duration as the MPD writer spells one: hours are its largest unit,
	// because days are not all the same length.
	parts := regexp.MustCompile(`^PT(?:(\d+)H)?(?:(\d+)M)?(?:(\d+)S)?$`).FindStringSubmatch(found[1])
	if parts == nil {
		t.Fatalf("Period %s states a start this test cannot read: %q", id, found[1])
	}
	units := []int64{3600, 60, 1}
	total := int64(0)
	for i, part := range parts[1:] {
		if part == "" {
			continue
		}
		value, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			t.Fatalf("Period %s states a start this test cannot read: %q", id, found[1])
		}
		total += value * units[i]
	}
	return total
}

// listedAddresses is every media URL a SegmentTimeline document positively
// claims: each S run expanded by its @r, substituted into its own template's
// $Time$, and resolved against the manifest's directory.
//
// Reading the document rather than recomputing the window is the point. A test
// that derived the addresses from the same arithmetic the renderer used would
// agree with a renderer that was wrong.
func listedAddresses(t *testing.T, document string) []string {
	t.Helper()

	template := regexp.MustCompile(`media="\.\./([^"]*)\$Time\$([^"]*)"`)
	run := regexp.MustCompile(`<S t="(\d+)" d="(\d+)"(?: r="(\d+)")?`)

	var addresses []string
	for _, block := range strings.Split(document, "<SegmentTemplate ")[1:] {
		media := template.FindStringSubmatch(block)
		if media == nil {
			continue
		}
		for _, entry := range run.FindAllStringSubmatch(block, -1) {
			start, _ := strconv.ParseInt(entry[1], 10, 64)
			step, _ := strconv.ParseInt(entry[2], 10, 64)
			repeats := int64(0)
			if entry[3] != "" {
				repeats, _ = strconv.ParseInt(entry[3], 10, 64)
			}
			for i := int64(0); i <= repeats; i++ {
				addresses = append(addresses, fmt.Sprintf("/channels/ch-a/%s%d%s",
					media[1], start+i*step, media[2]))
			}
		}
	}
	return addresses
}

// TestTheHLSWindowAcrossAReconfigurationFetchesEveryPositionItLists is the HLS
// half of the same claim, driven the same way and asserted the same way: a 200
// on every position the document names, from the real writer, the real store and
// the real timeline.
//
// It is the assertion shape this package already uses for the other end of the
// window (eviction_test.go) precisely because it catches the off-by-one an
// arithmetic comparison would restate. Here it has a second job: a media playlist
// that spans two Configurations addresses each one's bytes under its own
// configID, so a run listed under the wrong one is a silent 404 rather than a
// document that merely reads oddly.
//
// The fixture is the measured reconfiguration and not a clean one. The encoder is
// killed after three segments and comes back eight seconds later at another size,
// so the Configuration that is ending owns four positions it never produced —
// which is exactly the tail that used to sit below the new Configuration's floor
// where nobody could see it, and is now inside the document.
//
// Fixture claim: multiple-configurations.
func TestTheHLSWindowAcrossAReconfigurationFetchesEveryPositionItLists(t *testing.T) {
	origin, written := fixture(t)
	outage(t, written, firstSegment+3, firstSegment+7)
	reconfigure(t, written, originEpoch.Add(14*time.Second), firstSegment+7, 3)

	at := originEpoch.Add(20 * time.Second)
	for _, track := range []api.TrackID{"a-main", "v720"} {
		body, response := get(t, origin,
			"/channels/ch-a/hls/"+string(track)+".m3u8?nowMS="+millis(at))
		if response.Code != http.StatusOK {
			t.Fatalf("GET %s.m3u8 = %d: %s", track, response.Code, body)
		}
		playlist := string(body)

		entries := listedEntries(playlist)
		if len(entries) == 0 {
			t.Fatalf("%s's window straddling a reconfiguration lists nothing:\n%s", track, playlist)
		}

		configurations := map[string]bool{}
		marked := 0
		for _, entry := range entries {
			address := "/channels/ch-a/" + strings.TrimPrefix(entry.uri, "../")
			configurations[strings.SplitN(strings.TrimPrefix(address, "/channels/ch-a/"), "/", 2)[0]] = true
			_, segment := get(t, origin, address)
			if entry.gap {
				marked++
				// A marked position is one HLS says a client MUST NOT load, so
				// what has to hold is that it really is absent — a gap on
				// something the origin serves is the other defect
				// (23-manual-verification-players-phase-6.md).
				if segment.Code != http.StatusNotFound {
					t.Errorf("%s carries EXT-X-GAP and answers %d, want 404", address, segment.Code)
				}
				continue
			}
			if segment.Code != http.StatusOK {
				t.Errorf("%s is listed unmarked and answers %d, want 200", address, segment.Code)
			}
		}
		for _, configuration := range []string{"1", "2"} {
			if !configurations[configuration] {
				t.Errorf("%s's playlist lists nothing from configuration %s:\n%s",
					track, configuration, playlist)
			}
		}
		if marked == 0 {
			t.Errorf("%s's playlist marks none of the outage, so the tail is being listed bare:\n%s",
				track, playlist)
		}

		// The media sequence is the grid position of the first segment listed
		// and the run has no hole in it, which is the pair of facts that keeps
		// it the grid position for every later one too (PKG-6).
		first := entries[0].position(t)
		if want := "#EXT-X-MEDIA-SEQUENCE:" + decimal(first); !strings.Contains(playlist, want) {
			t.Errorf("%s's playlist does not carry %s:\n%s", track, want, playlist)
		}
		for i, entry := range entries {
			if got, want := entry.position(t), first+int64(i); got != want {
				t.Fatalf("%s's media sequence %d names position %d:\n%s", track, want, got, playlist)
			}
		}

		if got, want := strings.Count(playlist, "#EXT-X-MAP:"), 2; got != want {
			t.Errorf("%s's playlist carries %d EXT-X-MAP tags, want %d:\n%s", track, got, want, playlist)
		}
		if got, want := strings.Count(playlist, "#EXT-X-DISCONTINUITY\n"), 1; got != want {
			t.Errorf("%s's playlist carries %d discontinuity tags, want %d:\n%s", track, got, want, playlist)
		}
	}
}

// TestEveryPositionStaysFetchableAsTheWindowSlidesPastTheBoundary is the same
// assertion over time rather than at one instant, which is the only way to make
// it about a boundary at all: the document changes shape three times as the
// window crosses one — the new Configuration having produced nothing, the two
// runs meeting, and the old one leaving — and each shape has its own way of
// naming a position nothing can serve.
func TestEveryPositionStaysFetchableAsTheWindowSlidesPastTheBoundary(t *testing.T) {
	origin, written := fixture(t)
	outage(t, written, firstSegment+3, firstSegment+7)
	reconfigure(t, written, originEpoch.Add(14*time.Second), firstSegment+7, 24)

	listedAt := map[int]int{}
	// From the first segment's completion: before it, nothing is listed and the
	// playlist is the 404 TestEveryDocumentIs404UntilItHasASegmentToList states.
	for step := 1; step < 40; step++ {
		at := originEpoch.Add(time.Duration(step) * 2 * time.Second)
		body, response := get(t, origin, "/channels/ch-a/hls/v720.m3u8?nowMS="+millis(at))
		if response.Code != http.StatusOK {
			t.Fatalf("GET v720.m3u8 at %s = %d: %s", at, response.Code, body)
		}
		playlist := string(body)

		entries := listedEntries(playlist)
		listedAt[step] = len(entries)
		for _, entry := range entries {
			if entry.gap {
				continue
			}
			address := "/channels/ch-a/" + strings.TrimPrefix(entry.uri, "../")
			if _, segment := get(t, origin, address); segment.Code != http.StatusOK {
				t.Errorf("at %s, %s is listed unmarked and answers %d, want 200",
					at, address, segment.Code)
			}
		}
	}

	// The premise: the window really did straddle the boundary rather than
	// jumping it, and it was never empty while it did.
	for step := 2; step < 40; step++ {
		if listedAt[step] == 0 {
			t.Errorf("the playlist was empty %d segment durations in — an empty level is what "+
				"hls.js escalates to a fatal error on a rendition with no alternate", step)
		}
	}
}

// outage records the missing span a Configuration ending mid-outage leaves
// behind: one row when the deadline backstop opens it, one amending it with the
// extent the Configuration's own ending settles (internal/packager's
// closeMissingSpan). Two rows is what a renderer reads as a closed span.
func outage(t *testing.T, written writtenChannel, from, to int64) {
	t.Helper()

	for _, track := range []api.TrackID{"a-main", "v720"} {
		for i, extent := range []int64{from + 1, to} {
			if err := written.writer.RecordMissing(api.SegmentsMissing{
				ConfigID: 1, Track: track, From: from, To: extent,
				Detected: originEpoch.Add(time.Duration(8+i) * time.Second),
			}); err != nil {
				t.Fatalf("RecordMissing: %v", err)
			}
		}
	}
}

// listedEntry is one line of a media playlist as the assertions above read it:
// the URI, and whether the tags before it told a client not to load it.
type listedEntry struct {
	uri string
	gap bool
}

// position is the grid position the URI names, which is its last path element
// (ARC-1: a URL, a store key and a grid position are one identifier).
func (e listedEntry) position(t *testing.T) int64 {
	t.Helper()

	name := strings.TrimSuffix(e.uri[strings.LastIndex(e.uri, "/")+1:], ".m4s")
	seg, err := strconv.ParseInt(name, 10, 64)
	if err != nil {
		t.Fatalf("the playlist lists %q, whose last element is not a position", e.uri)
	}
	return seg
}

// listedEntries is every segment a media playlist names, in document order, with
// the EXT-X-GAP that applies to it. Reading the document rather than recomputing
// the window is the point: a test that derived the addresses from the same
// arithmetic the renderer used would agree with a renderer that was wrong.
func listedEntries(playlist string) []listedEntry {
	var (
		out     []listedEntry
		pending bool
	)
	for _, line := range strings.Split(playlist, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "#EXT-X-GAP":
			pending = true
		case line == "" || strings.HasPrefix(line, "#"):
		case strings.HasSuffix(line, ".m4s"):
			out = append(out, listedEntry{uri: line, gap: pending})
			pending = false
		}
	}
	return out
}
