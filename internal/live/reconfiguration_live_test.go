//go:build live

package live

import (
	"bytes"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Eyevinn/dash-mpd/mpd"

	"github.com/Eyevinn/open-origin/internal/config"
)

// This file is the live resolution-change boundary scenario, and it is the one
// that found the Period-truncation defect this codebase's Phase 4 closing
// assessment describes: a Configuration's Period start snapped down by
// ADR-0002's grid rule, combined with a 500ms chunk duration, let two
// reconfigurations inside one 2s cell hand over at the same position and
// silently drop a Period a dynamic MPD had already published. The pattern is
// two directions at once: a resolution-change cycle run in both directions,
// with the DASH Period accumulation, HLS non-emptiness, discontinuity-sequence
// monotonicity, and Configuration-path routing asserted continuously by
// hlsContinuityMonitor rather than only at the boundary — a monitor that only
// sampled at hand-picked instants could miss exactly the window this defect
// lived in.

// reconfigureFirstSegmentBound is how long after its Period appears a new
// Configuration's first v1080 segment may take to be listed, at
// test/live/reconfigure.cue.tmpl's d = 2 s: the position it opens in completing
// (one d), a handover pushed one position past its predecessor's (one d), and
// a playlist refresh (one d), with two d of slack, because a deadline that is
// too short only reads as a red and is not the claim under test.
const reconfigureFirstSegmentBound = 5 * 2 * time.Second

var configPathPattern = regexp.MustCompile(`\.\./([0-9]+)/v1080/`)
var discontinuitySequencePattern = regexp.MustCompile(`#EXT-X-DISCONTINUITY-SEQUENCE:([0-9]+)`)
var periodIDPattern = regexp.MustCompile(`<Period[^>]+id="([^"]+)"`)

// newestPeriod is the last <Period> in an MPD — the one a reconfiguration just
// minted — and the only part of the document that can be evidence that *this*
// cycle's format has landed.
//
// The distinction is not pedantic, it is the whole correctness of the settle
// condition below. An MPD accumulates Periods by design: a resolution the
// channel carried three cycles ago is still described in the document, so
// "the MPD mentions 640x360" is a fact about the channel's whole history and
// not about its present. This test's own cycle 2 asks for exactly the ladder
// the harness's default feed already produced before cycle 1 — 640x360,
// 480x270, 320x180 (startFeedWithSizes' defaults) — so the retained first
// Period matches cycle 2's intended dimensions in full, and a whole-document
// check reports "settled" in the window after the feed restarted and before
// the new Configuration exists. Periods then have not accumulated and the
// boundary assertion below fails on a manifest that was simply read too early.
//
// Scoping to the newest Period makes the check say what it means: the ladder
// the channel is serving *now* has the intended format. Under -parallel that
// early window is wide enough to hit in an ordinary run; it was always
// reachable.
func newestPeriod(mpd []byte) string {
	last := bytes.LastIndex(mpd, []byte("<Period"))
	if last < 0 {
		return ""
	}
	return string(mpd[last:])
}

func mustURL(raw string) *url.URL { parsed, _ := url.Parse(raw); return parsed }
func firstError(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

type hlsContinuitySample struct {
	At                    time.Time `json:"at"`
	Cycle                 int       `json:"cycle"`
	Playlist              string    `json:"playlist"`
	Status                int       `json:"status"`
	Body                  string    `json:"body"`
	Positions             int       `json:"positions"`
	DiscontinuitySequence int64     `json:"discontinuitySequence"`
	Error                 string    `json:"error,omitempty"`
}

type hlsContinuityEvidence struct {
	Samples []hlsContinuitySample `json:"samples"`
	Errors  []string              `json:"errors"`
}

var mediaURIAttribute = regexp.MustCompile(`URI="([^"]+)"`)

func declaredHLSMediaPlaylists(masterURL *url.URL, body []byte) ([]string, error) {
	seen := map[string]bool{}
	var playlists []string
	add := func(raw string) error {
		reference, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			return err
		}
		resolved := masterURL.ResolveReference(reference).String()
		if !seen[resolved] {
			seen[resolved] = true
			playlists = append(playlists, resolved)
		}
		return nil
	}
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-MEDIA:") {
			if match := mediaURIAttribute.FindStringSubmatch(line); len(match) == 2 {
				if err := add(match[1]); err != nil {
					return nil, err
				}
			}
		} else if line != "" && !strings.HasPrefix(line, "#") {
			if err := add(line); err != nil {
				return nil, err
			}
		}
	}
	if len(playlists) == 0 {
		return nil, fmt.Errorf("master declares no media playlists")
	}
	return playlists, nil
}

type hlsContinuityMonitor struct {
	t        *testing.T
	h        *Harness
	stop     chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	mu       sync.Mutex
	cycle    int
	evidence hlsContinuityEvidence
	lastDSeq map[string]int64
}

// startHLSContinuityMonitor begins sampling every declared media playlist at
// 25 ms and treats an HTTP 200 playlist with no positions as a failure. That
// assertion is only sound once every declared playlist has published something,
// so the precondition is established here rather than left to each caller: the
// monitor is the thing that enforces non-emptiness, so the monitor is the thing
// that owes the polled fact first. waitForPublishedHLSPlaylists carries the
// measurement that taught us this — the startup race where a-main.m3u8 was
// served empty ~0.3 s after waitForLive returned and failed cycle 1 before a
// reconfiguration existed. Nothing after this point is forgiven: an empty
// playlist once a track has published is exactly the regression this monitor is
// here to catch.
func startHLSContinuityMonitor(t *testing.T, h *Harness) *hlsContinuityMonitor {
	t.Helper()
	waitForPublishedHLSPlaylists(t, h)
	m := &hlsContinuityMonitor{t: t, h: h, stop: make(chan struct{}), done: make(chan struct{}), lastDSeq: map[string]int64{}}
	t.Cleanup(func() {
		evidence := m.stopAndSnapshot()
		if t.Failed() {
			h.persistReport("reconfiguration-hls-cleanup", evidence)
		}
	})
	go m.run()
	return m
}

func (m *hlsContinuityMonitor) setCycle(cycle int) {
	m.mu.Lock()
	m.cycle = cycle
	m.mu.Unlock()
}

func (m *hlsContinuityMonitor) run() {
	defer close(m.done)
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		m.sample()
		select {
		case <-m.stop:
			return
		case <-ticker.C:
		}
	}
}

func (m *hlsContinuityMonitor) record(observation hlsContinuitySample, failure string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	observation.Cycle = m.cycle
	if failure == "" && observation.Playlist != "master" {
		if previous, ok := m.lastDSeq[observation.Playlist]; ok && observation.DiscontinuitySequence < previous {
			failure = fmt.Sprintf("%s discontinuity sequence decreased %d -> %d", observation.Playlist, previous, observation.DiscontinuitySequence)
		}
		m.lastDSeq[observation.Playlist] = observation.DiscontinuitySequence
	}
	observation.Error = failure
	m.evidence.Samples = append(m.evidence.Samples, observation)
	if failure != "" {
		m.evidence.Errors = append(m.evidence.Errors, failure)
	}
}

func (m *hlsContinuityMonitor) sample() {
	masterURI := m.h.publicBase + "/channels/ladder/hls/index.m3u8"
	master, status, fetchErr := m.h.get(m.h.public, masterURI)
	masterObservation := hlsContinuitySample{At: time.Now(), Playlist: "master", Status: status, Body: string(master)}
	if fetchErr != nil || status != 200 {
		m.record(masterObservation, fmt.Sprintf("master status=%d fetch=%v", status, fetchErr))
		return
	}
	playlists, parseMasterErr := declaredHLSMediaPlaylists(mustURL(masterURI), master)
	if parseMasterErr != nil {
		m.record(masterObservation, fmt.Sprintf("master parse: %v", parseMasterErr))
		return
	}
	m.record(masterObservation, "")
	for _, uri := range playlists {
		body, mediaStatus, mediaErr := m.h.get(m.h.public, uri)
		observation := hlsContinuitySample{At: time.Now(), Playlist: uri, Status: mediaStatus, Body: string(body)}
		positions, parseErr := ParseMediaPlaylist(mustURL(uri), body)
		observation.Positions = len(positions)
		if match := discontinuitySequencePattern.FindSubmatch(body); len(match) == 2 {
			observation.DiscontinuitySequence, _ = strconv.ParseInt(string(match[1]), 10, 64)
		}
		failure := ""
		switch {
		case mediaErr != nil:
			failure = fmt.Sprintf("%s fetch: %v", uri, mediaErr)
		case mediaStatus != 200:
			failure = fmt.Sprintf("%s status=%d", uri, mediaStatus)
		case parseErr != nil:
			failure = fmt.Sprintf("%s parse: %v", uri, parseErr)
		case len(positions) == 0:
			failure = fmt.Sprintf("%s successful playlist is empty", uri)
		}
		m.record(observation, failure)
	}
}

func (m *hlsContinuityMonitor) stopAndSnapshot() hlsContinuityEvidence {
	m.stopOnce.Do(func() {
		close(m.stop)
		<-m.done
	})
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.evidence
}

func (m *hlsContinuityMonitor) snapshot() hlsContinuityEvidence {
	m.mu.Lock()
	defer m.mu.Unlock()
	return hlsContinuityEvidence{
		Samples: append([]hlsContinuitySample(nil), m.evidence.Samples...),
		Errors:  append([]string(nil), m.evidence.Errors...),
	}
}

func TestAResolutionChangeKeepsBothProtocolsContinuous(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "reconfigure")
	h.expectsDiscards("sink", "the resolution change opens a Configuration whose handover can be pushed "+
		"past its predecessor's, and the media below it is dropped: 57 units in the run that first counted it")
	h.expectsReanchorDiscards(boundedByEvents, "the resolution change opens a Configuration on a new anchor, and the retired encode's "+
		"tail and what maps below the new IDR are discarded: 2 units in the run that first "+
		"counted it (#645)")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	var initialMPD []byte
	var initialPositions []Position
	var initialHLS string
	h.WaitFor(15*time.Second, "initial Period IDs, Configuration paths, and HLS positions", func() (bool, string, error) {
		mpd, dashStatus, dashErr := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
		positions, playlist, hlsErr := mediaPositions(h, "v1080")
		initialMPD, initialPositions, initialHLS = mpd, positions, playlist
		ready := dashStatus == 200 && strings.Count(string(mpd), "<Period") > 0 && len(configPathPattern.FindAllStringSubmatch(playlist, -1)) > 0 && len(positions) > 0
		return dashErr == nil && hlsErr == nil && ready, fmt.Sprintf("dash=%d periods=%d configs=%d positions=%d\nMPD:\n%s\nHLS:\n%s", dashStatus, strings.Count(string(mpd), "<Period"), len(configPathPattern.FindAllStringSubmatch(playlist, -1)), len(positions), mpd, playlist), firstError(dashErr, hlsErr)
	})
	lastSequence := int64(-1)
	lastDiscontinuitySequence := int64(-1)
	lastPeriods := strings.Count(string(initialMPD), "<Period")
	retainedPeriods := map[string]bool{}
	seenConfigs := map[string]bool{}
	configSegments := map[string]Position{}
	for _, match := range periodIDPattern.FindAllSubmatch(initialMPD, -1) {
		retainedPeriods[string(match[1])] = true
	}
	for _, match := range configPathPattern.FindAllStringSubmatch(initialHLS, -1) {
		seenConfigs[match[1]] = true
	}
	for _, position := range initialPositions {
		for configID := range seenConfigs {
			if strings.Contains(position.URI, "/"+configID+"/v1080/") {
				configSegments[configID] = position
			}
		}
	}
	if lastPeriods == 0 || len(retainedPeriods) == 0 || len(seenConfigs) == 0 || len(configSegments) == 0 {
		t.Fatalf("initial Period IDs and Configuration paths absent: periods=%v configs=%v segments=%v", retainedPeriods, seenConfigs, configSegments)
	}
	hlsMonitor := startHLSContinuityMonitor(t, h)
	h.expectsDiscards("ingest-demux", feedRestartedOnItsSession)
	for cycle, sizes := range [][3]string{{"800x450", "640x360", "400x224"}, {"640x360", "480x270", "320x180"}} {
		hlsMonitor.setCycle(cycle + 1)
		h.stopFeed()
		h.startFeedWithSizes(sizes[0], sizes[1], sizes[2])
		h.WaitFor(15*time.Second, "changed-resolution ffmpeg progress", func() (bool, string, error) {
			log := processText(h.feed)
			return strings.Contains(log, "frame="), log, nil
		})
		waitForLive(t, h, "v1080", "v720", "v540", "a-main")
		var settledMPD, settledHLS []byte
		h.WaitFor(30*time.Second, fmt.Sprintf("complete intended ladder format after resolution cycle %d", cycle+1), func() (bool, string, error) {
			mpd, dashStatus, dashErr := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
			playlist, hlsStatus, hlsErr := h.get(h.public, h.publicBase+"/channels/ladder/hls/v1080.m3u8")
			periods := strings.Count(string(mpd), "<Period")
			positions, parseErr := ParseMediaPlaylist(mustURL(h.publicBase+"/channels/ladder/hls/v1080.m3u8"), playlist)
			if hlsErr == nil && hlsStatus == 200 && parseErr == nil && len(positions) == 0 {
				t.Fatalf("cycle %d observed an empty HLS playlist while polling the boundary\n%s", cycle+1, playlist)
			}
			wantDimensions := []string{`width="` + strings.Split(sizes[0], "x")[0] + `" height="` + strings.Split(sizes[0], "x")[1] + `"`, `width="` + strings.Split(sizes[1], "x")[0] + `" height="` + strings.Split(sizes[1], "x")[1] + `"`, `width="` + strings.Split(sizes[2], "x")[0] + `" height="` + strings.Split(sizes[2], "x")[1] + `"`}
			// Against the newest Period only — see newestPeriod for why the
			// accumulated document cannot answer this question.
			current := newestPeriod(mpd)
			complete := true
			for _, dimension := range wantDimensions {
				complete = complete && strings.Contains(current, dimension)
			}
			observation := fmt.Sprintf("dash=%d periods=%d hls=%d positions=%d\nMPD:\n%s\nHLS:\n%s", dashStatus, periods, hlsStatus, len(positions), mpd, playlist)
			if complete && dashStatus == 200 && hlsStatus == 200 && len(positions) > 0 {
				settledMPD, settledHLS = mpd, playlist
			}
			return dashErr == nil && hlsErr == nil && parseErr == nil && complete && dashStatus == 200 && hlsStatus == 200 && len(positions) > 0, observation, firstError(dashErr, hlsErr, parseErr)
		})
		hlsEvidence := hlsMonitor.snapshot()
		if len(hlsEvidence.Errors) > 0 {
			dir := h.persistReport("reconfiguration-hls-continuity-failure", map[string]any{"cycle": cycle + 1, "hlsSamples": hlsEvidence, "mpd": string(settledMPD)})
			t.Fatalf("cycle %d HLS continuity failed: %v; evidence in %s", cycle+1, hlsEvidence.Errors, dir)
		}
		periods := strings.Count(string(settledMPD), "<Period")
		currentPeriods := map[string]bool{}
		for _, match := range periodIDPattern.FindAllSubmatch(settledMPD, -1) {
			currentPeriods[string(match[1])] = true
		}
		for id := range retainedPeriods {
			if !currentPeriods[id] {
				dir := h.persistReport("reconfiguration-prior-period-missing", map[string]any{"cycle": cycle + 1, "missingPeriodID": id, "previousPeriodIDs": retainedPeriods, "currentPeriodIDs": currentPeriods, "mpd": string(settledMPD), "hlsSamples": hlsEvidence, "settledHLS": string(settledHLS)})
				t.Fatalf("cycle %d dropped prior DASH Period id %s; evidence in %s", cycle+1, id, dir)
			}
		}
		retainedPeriods = currentPeriods
		configs := configPathPattern.FindAllSubmatch(settledHLS, -1)
		if periods <= lastPeriods || len(configs) == 0 {
			dir := h.persistReport("reconfiguration-boundary-mismatch", map[string]any{"cycle": cycle + 1, "mpd": string(settledMPD), "hls": string(settledHLS), "periodsBefore": lastPeriods, "periodsAfter": periods})
			t.Fatalf("cycle %d DASH periods did not accumulate %d -> %d or config path absent; evidence in %s", cycle+1, lastPeriods, periods, dir)
		}
		lastPeriods = periods
		dseq := int64(0)
		if match := discontinuitySequencePattern.FindSubmatch(settledHLS); len(match) == 2 {
			dseq, _ = strconv.ParseInt(string(match[1]), 10, 64)
		}
		if dseq < lastDiscontinuitySequence {
			t.Fatalf("discontinuity sequence decreased %d -> %d", lastDiscontinuitySequence, dseq)
		}
		lastDiscontinuitySequence = dseq
		// The new Configuration is the MPD's newest Period, the one the settle
		// condition read the new format off. Not the playlist's last path: the
		// $Number$ MPD carries a Configuration's Period from the instant it
		// opens, and HLS lists it only once its first segment is packaged, so
		// at the settle instant the playlist still names the old one (#1173's
		// review: 82 of 82 persisted cycles).
		periodIDs := periodIDPattern.FindAllSubmatch(settledMPD, -1)
		latestConfig := strings.TrimPrefix(string(periodIDs[len(periodIDs)-1][1]), "cfg-")
		seenConfigs[latestConfig] = true
		initURI := h.publicBase + "/channels/ladder/" + latestConfig + "/v1080/init-1.mp4"
		initBody, initStatus, initErr := h.get(h.public, initURI)
		if initErr != nil || initStatus != 200 || len(initBody) == 0 {
			t.Fatalf("cycle %d new config %s init status=%d err=%v", cycle+1, latestConfig, initStatus, initErr)
		}
		var positions []Position
		h.WaitFor(reconfigureFirstSegmentBound, fmt.Sprintf("cycle %d: a v1080 segment listed under new Configuration %s", cycle+1, latestConfig), func() (bool, string, error) {
			listed, playlist, err := mediaPositions(h, "v1080")
			positions = listed
			under := false
			for _, position := range listed {
				under = under || (!position.Gap && strings.Contains(position.URI, "/"+latestConfig+"/v1080/"))
			}
			return err == nil && under, playlist, err
		})
		if len(positions) == 0 {
			t.Fatalf("cycle %d: the v1080 playlist lists no position", cycle+1)
		}
		if positions[0].Number < lastSequence {
			t.Fatalf("media sequence decreased %d -> %d", lastSequence, positions[0].Number)
		}
		lastSequence = positions[0].Number
		report, err := ProbeAvailability(t.Context(), h.public, positions)
		requireCompleteAvailability(t, fmt.Sprintf("reconfiguration cycle %d", cycle+1), positions, report, err)
		newConfigSegment := false
		for _, position := range positions {
			if !position.Gap && strings.Contains(position.URI, "/"+latestConfig+"/v1080/") {
				newConfigSegment = true
				configSegments[latestConfig] = position
			}
		}
		if !newConfigSegment {
			t.Fatalf("cycle %d advertised no segment under new Configuration %s", cycle+1, latestConfig)
		}
		assertPresentationTimeOffset(t, h, cycle+1, settledMPD, latestConfig, configSegments[latestConfig])
		for configID := range seenConfigs {
			init, status, fetchErr := h.get(h.public, h.publicBase+"/channels/ladder/"+configID+"/v1080/init-1.mp4")
			if fetchErr != nil || status != 200 || len(init) == 0 {
				t.Fatalf("cycle %d retained config %s init status=%d err=%v", cycle+1, configID, status, fetchErr)
			}
			segment, present := configSegments[configID]
			if !present {
				t.Fatalf("cycle %d retained config %s has no captured segment path", cycle+1, configID)
			}
			segmentBody, segmentStatus, segmentErr := h.get(h.public, segment.URI)
			if segmentErr != nil || segmentStatus != 200 || len(segmentBody) == 0 {
				t.Fatalf("cycle %d retained config %s segment %s status=%d err=%v", cycle+1, configID, segment.URI, segmentStatus, segmentErr)
			}
		}
		h.persistReport("reconfiguration-boundary", map[string]any{"cycle": cycle + 1, "configID": latestConfig, "periods": periods, "discontinuitySequence": dseq, "mpd": string(settledMPD), "hls": string(settledHLS), "hlsSamples": hlsEvidence, "availability": report})
	}
	hlsEvidence := hlsMonitor.stopAndSnapshot()
	if len(hlsEvidence.Errors) > 0 {
		dir := h.persistReport("reconfiguration-hls-continuity-failure", hlsEvidence)
		t.Fatalf("HLS continuity failed across the two reconfiguration boundaries: %v; evidence in %s", hlsEvidence.Errors, dir)
	}
	h.Close()
}

// TestAnInputLostThenResumedAtANewFormatSlatesTheOldConfigurationThenOpensANew
// is the resolution lane's change with the input lost between its two feeds
// (#1648, criterion 3; decision (b) on #1648, 2026-11-11): the loss, the slate
// served under the Configuration in force when the input went, then on resume a
// Configuration of the new format. The resolution lane restarts its encoder at
// once and never reads a slate. Sender: one ffmpeg lavfi process, three legs
// over UDP (startFeedWithSizes), stopped and started at other sizes.
func TestAnInputLostThenResumedAtANewFormatSlatesTheOldConfigurationThenOpensANew(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "reconfigure")
	h.expectsDiscards("sink", "the resolution change opens a Configuration whose handover can be pushed "+
		"past its predecessor's, and the media below it is dropped")
	h.expectsReanchorDiscards(boundedByEvents, "the encoder that returns at the new format is re-anchored on")
	h.expectsFillerReturnDiscards(anyAmount, "the input comes back into positions the fill wrote over its loss")
	tracks := []string{"v1080", "v720", "v540", "a-main"}
	waitForLive(t, h, tracks...)
	old := configIDInForce(t, h, "v1080")
	cfg, err := config.Load(config.FromFile(h.configPath))
	if err != nil {
		t.Fatalf("loading the scenario's own document %s: %v", h.configPath, err)
	}
	d := cfg.Channels["ladder"].SegmentDuration.Duration()

	h.expectsDiscards("ingest-demux", "the feed resumes after a fill, more than a second of silence on the same "+
		"session, and the arrival gap drops the frame each track still held from the old run (#2286)")
	h.stopFeed()
	waitForFilledSegments(t, h, tracks...)
	// The slate is told from media by the node's own row (developer guide §6,
	// "assert the kind"): the loss's filler.opened names the Configuration whose
	// grid the fill continues, and v1080's slate is the whole positions from the
	// From of the first row naming v1080. The span's opening row names only the
	// tracks whose fill starts there; one whose ingest wrote that position is
	// named by a later join, dated at its own first slate (internal/channel
	// fill.go, #692). A position read off the playlist before the stop can still
	// be followed by media under the old Configuration.
	records := timelineRecords(t, h)
	spans := recordsOfType(withoutFillerJoins(records), "filler.opened")
	if len(spans) != 1 {
		t.Fatalf("the loss opened %d filler spans, want 1:\n%s", len(spans), processText(h.node))
	}
	if filled := fmt.Sprint(spans[0].Payload["configID"]); filled != old {
		t.Fatalf("the loss's filler span continues Configuration %s, not the one in force at the loss, %s", filled, old)
	}
	var named *timelineRecord
	for _, row := range recordsOfType(records, "filler.opened") {
		if tracks, _ := row.Payload["tracks"].([]any); slices.Contains(tracks, any("v1080")) {
			named = &row
			break
		}
	}
	if named == nil {
		t.Fatalf("no filler.opened row names v1080:\n%s", processText(h.node))
	}
	from := payloadInstant(t, *named, "from")
	firstSlate := gridPositionAt(from.Add(d-1), d)
	var slate []Position
	h.WaitFor(reconfigureFirstSegmentBound, fmt.Sprintf("two v1080 positions from the fill's first, %d, served "+
		"under Configuration %s", firstSlate, old), func() (bool, string, error) {
		positions, playlist, err := mediaPositions(h, "v1080")
		slate = slate[:0]
		for _, position := range positions {
			if position.Number >= firstSlate && !position.Gap {
				slate = append(slate, position)
			}
		}
		return err == nil && len(slate) >= 2, playlist, err
	})
	for _, position := range slate {
		if !strings.Contains(position.URI, "/"+old+"/v1080/") {
			t.Fatalf("slate position %d is served at %s, not under the Configuration in force at the loss, %s",
				position.Number, position.URI, old)
		}
	}
	report, err := ProbeAvailability(t.Context(), h.public, slate)
	requireCompleteAvailability(t, "the old Configuration's slate", slate, report, err)
	lastSlate := slate[len(slate)-1].Number

	sizes := [3]string{"800x450", "640x360", "400x224"}
	h.startFeedWithSizes(sizes[0], sizes[1], sizes[2])
	waitForLive(t, h, tracks...)
	var latest string
	h.WaitFor(30*time.Second, "a newest Period carrying the resumed feed's frame size", func() (bool, string, error) {
		document, status, err := h.get(h.public, h.publicBase+"/channels/ladder/dash/manifest.mpd")
		ids := periodIDPattern.FindAllSubmatch(document, -1)
		width, height, _ := strings.Cut(sizes[0], "x")
		landed := status == 200 && len(ids) > 0 &&
			strings.Contains(newestPeriod(document), `width="`+width+`" height="`+height+`"`)
		if landed {
			latest = strings.TrimPrefix(string(ids[len(ids)-1][1]), "cfg-")
		}
		return err == nil && landed, string(document), err
	})
	if latest == old {
		t.Fatalf("the resumed feed's Period names Configuration %s, the one the slate was served under", old)
	}
	h.WaitFor(reconfigureFirstSegmentBound, fmt.Sprintf("a v1080 position under Configuration %s above the slate", latest),
		func() (bool, string, error) {
			positions, playlist, err := mediaPositions(h, "v1080")
			for _, position := range positions {
				if !position.Gap && strings.Contains(position.URI, "/"+latest+"/v1080/") {
					if position.Number <= lastSlate {
						return false, playlist, fmt.Errorf("position %d under %s is at or below the slate's last, %d",
							position.Number, latest, lastSlate)
					}
					return true, playlist, err
				}
			}
			return false, playlist, err
		})
	t.Logf("input lost at %s, slate under %s from %d to %d at least, resumed under %s",
		from.Format(time.RFC3339Nano), old, firstSlate, lastSlate, latest)
	h.Close()
}

// assertPresentationTimeOffset is DEMUX-10's DASH signal at a Configuration
// boundary (#1173, criterion 4), read off the Period the boundary minted. In
// every media template of it @presentationTimeOffset is @startNumber·@duration,
// and both restate Period@start in the template's timescale
// (internal/dash/reconfigure_test.go's relation). Then a segment of the new
// Configuration, fetched: its tfdt, less the offset, lands (n − startNumber)·d
// into the Period, the instant the grid puts position n at. A wrong offset
// shifts every sample of the Period by the difference.
func assertPresentationTimeOffset(t *testing.T, h *Harness, cycle int, document []byte, configID string,
	segment Position,
) {
	t.Helper()

	parsed, err := mpd.MPDFromBytes(document)
	if err != nil || len(parsed.Periods) == 0 {
		t.Fatalf("cycle %d: the MPD does not parse: %v\n%s", cycle, err, document)
	}
	period := parsed.Periods[len(parsed.Periods)-1]
	if period.Id != "cfg-"+configID {
		t.Fatalf("cycle %d: the newest Period is %q, want the new Configuration's cfg-%s", cycle, period.Id, configID)
	}
	start, ok := newestPeriodStart(string(document))
	if !ok {
		t.Fatalf("cycle %d: the newest Period's @start does not parse:\n%s", cycle, document)
	}
	video := false
	for _, set := range period.AdaptationSets {
		for _, representation := range set.Representations {
			template := representation.SegmentTemplate
			if template == nil {
				template = set.SegmentTemplate
			}
			if template == nil || template.StartNumber == nil || template.Duration == nil || template.Timescale == nil {
				t.Errorf("cycle %d: %s's SegmentTemplate states no @startNumber, @duration or @timescale",
					cycle, representation.Id)
				continue
			}
			number, duration := uint64(*template.StartNumber), uint64(*template.Duration)
			timescale := uint64(*template.Timescale)
			offset := uint64(0)
			if template.PresentationTimeOffset != nil {
				offset = *template.PresentationTimeOffset
			}
			if offset != number*duration {
				t.Errorf("cycle %d: %s's @presentationTimeOffset is %d, want @startNumber %d × @duration %d = %d",
					cycle, representation.Id, offset, number, duration, number*duration)
			}
			if at := time.Duration(offset/timescale)*time.Second +
				time.Duration(offset%timescale)*time.Second/time.Duration(timescale); at != start {
				t.Errorf("cycle %d: %s's @presentationTimeOffset %d at timescale %d is %s, and its Period starts at %s",
					cycle, representation.Id, offset, timescale, at, start)
			}
			if representation.Id != "v1080" {
				continue
			}
			video = true
			body, status, err := h.get(h.public, segment.URI)
			if err != nil || status != 200 {
				t.Fatalf("cycle %d: %s status=%d err=%v", cycle, segment.URI, status, err)
			}
			tfdt := videoTfdt(t, segmentKey{configID: configID, track: "v1080", number: segment.Number}, body)
			if into, want := int64(tfdt)-int64(offset), (segment.Number-int64(number))*int64(duration); into != want {
				t.Errorf("cycle %d: segment %d's tfdt %d less @presentationTimeOffset %d is %d ticks into the Period,"+
					" want (%d − @startNumber %d) × %d = %d", cycle, segment.Number, tfdt, offset, into,
					segment.Number, number, duration, want)
			}
		}
	}
	if !video {
		t.Errorf("cycle %d: the newest Period describes no v1080 Representation", cycle)
	}
}

func TestDeclaredHLSMediaPlaylistsIncludesVariantsAndRenditions(t *testing.T) {
	t.Parallel()
	master := []byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"audio\",URI=\"a-main.m3u8\"\n#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO=\"audio\"\nv1080.m3u8\n#EXT-X-STREAM-INF:BANDWIDTH=2,AUDIO=\"audio\"\nsub/v720.m3u8\n")
	playlists, err := declaredHLSMediaPlaylists(mustURL("http://example.test/live/index.m3u8"), master)
	want := []string{"http://example.test/live/a-main.m3u8", "http://example.test/live/v1080.m3u8", "http://example.test/live/sub/v720.m3u8"}
	if err != nil || fmt.Sprint(playlists) != fmt.Sprint(want) {
		t.Fatalf("declared playlists = %v, %v; want %v", playlists, err, want)
	}
}
