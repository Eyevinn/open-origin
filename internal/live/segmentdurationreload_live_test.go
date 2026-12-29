//go:build live

package live

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// This file is dev-559's lane: a running channel reloaded onto a larger
// segmentDuration. d is a restart field, so the reapply rebuilds the channel
// over the in-process log that survives it, and the rebuilt channel mints a
// Configuration on a new grid. Its predecessor's handover is a position on the
// old grid, and compared raw with a position on the new one it pushed the new
// Interval to 2083: the channel went on running and wrote nothing, filler
// included, until the process restarted. The only other lane that changes d is
// dev-602's spill lane, which reads only the Configuration its reload mints.
//
// It goes up and back down (dev-760): one window after the reload to 4 s it
// reloads to 2 s again, so the run holds an increase, a decrease and a
// three-Configuration chain, and from the first reload until one window after
// the second it holds every document to the grid retro's invariants I1–I3 every
// second (dev-720). The invariants and their exemptions are internal/testsupport's
// Checker, which internal/channel's unit matrix (dchangeinvariants_test.go)
// uses too, so the lane and the matrix cannot disagree about what a violation
// is.

// reloadedSegmentDuration is the d the lane reloads the ladder onto, twice
// ladderSegmentDuration so the feed's two-second GOP still puts an IDR on every
// boundary of the new grid.
const reloadedSegmentDuration = 2 * ladderSegmentDuration

// ladderWindow is the ladder scenario's window.
const ladderWindow = 20 * time.Second

var configuredTrackSegment = regexp.MustCompile(`/([0-9]+)/v720/([0-9]+)\.m4s$`)

// TestASegmentDurationReloadKeepsWritingNearTheWallClock reloads a live ladder
// from d = 2 s to 4 s with SIGHUP and requires the Configuration the rebuild
// mints to be anchored at the reload and to be written at the wall clock, as
// both renderers list it; one window later it reloads back to 2 s and requires
// the same of the third Configuration. Throughout, the documents hold I1–I3.
func TestASegmentDurationReloadKeepsWritingNearTheWallClock(t *testing.T) {
	t.Parallel()
	h := newHarness(t, "ladder")
	h.expectsDiscards("sink", "the reload restarts the channel on a new segment duration: units past "+
		"the old generation's stop boundary and below the new one's handover are dropped: 488 units in "+
		"the run that first counted it")
	waitForLive(t, h, "v1080", "v720", "v540", "a-main")
	// A running channel, not one that has only just opened: the first
	// Configuration has published segments before the reload, so the handover
	// the rebuild is pushed past is one a client has already been told about.
	h.WaitFor(20*time.Second, "v720.m3u8 listing the first Configuration", func() (bool, string, error) {
		positions, body, err := mediaPositions(h, "v720")
		return err == nil && len(positions) >= 3, body, err
	})
	h.expectsDiscards("timing", "the reload rebuilds the ladder, so the old pipeline's stage is cancelled with "+
		"media still held ahead of the clock, and the rebuilt one starts again on the live feed (dev-658)")
	h.expectsDiscards("ts-ingest", "the reload cancels the ladder's UDP branches with the feed running, so a "+
		"branch caught holding a datagram's units the trunk had not yet taken counts them on its door (dev-827)")

	sampler := startReloadSampler(t, h, ladderWindow)
	up := reloadSegmentDuration(t, h, ladderSegmentDuration, reloadedSegmentDuration, 1, 0)

	// One window on the new grid, until the retired Period has left the MPDs,
	// then back down.
	h.WaitFor(ladderWindow+4*reloadedSegmentDuration, "one window after the reload to 4 s",
		func() (bool, string, error) {
			return time.Since(up.ReloadedAt) > ladderWindow+2*reloadedSegmentDuration, "", nil
		})
	down := reloadSegmentDuration(t, h, reloadedSegmentDuration, ladderSegmentDuration, 2, up.ConfigID)
	h.WaitFor(ladderWindow+4*reloadedSegmentDuration, "one window after the reload back to 2 s",
		func() (bool, string, error) {
			return time.Since(down.ReloadedAt) > ladderWindow+2*reloadedSegmentDuration, "", nil
		})
	samples, violations, configs := sampler.finish()

	if samples < int(2*ladderWindow/time.Second) {
		t.Errorf("the invariants were checked %d times from the first reload to one window after the second; "+
			"want one a second", samples)
	}
	if len(configs) < 3 {
		t.Errorf("the documents described Configurations %v; an increase and a decrease are three", configs)
	}
	// The timed SIGHUP is meant to leave the Configuration the increase retires
	// a tail (dev-721); a stop that overran one old d wrote the cell instead, and
	// the run never reached the case.
	tail := 0
	for config, n := range sampler.checker.Tail {
		if config < uint64(up.ConfigID) {
			tail += n
		}
	}
	if tail == 0 {
		t.Errorf("no closed Period of a Configuration the reload to 4 s retired implied a position above what it "+
			"wrote (tail reads by Configuration: %v): the reload missed dev-721's tail, so this run did not test it",
			sampler.checker.Tail)
	}
	for i, violation := range violations {
		if i == 20 {
			t.Errorf("... and %d more", len(violations)-20)
			break
		}
		t.Errorf("%s", violation)
	}

	h.persistReport("segment-duration-reload", map[string]any{
		"up":         up,
		"down":       down,
		"samples":    samples,
		"configs":    configs,
		"tail":       sampler.checker.Tail,
		"violations": violations,
	})
	h.Close()
}

// reloadOutcome is what one reload's assertions read.
type reloadOutcome struct {
	ReloadedAt   time.Time
	ConfigID     int64
	AnchoredAt   time.Time
	HLSListed    int
	HLSNewest    time.Time
	DASHFetched  string
	Availability any
}

// reloadSegmentDuration edits the scenario from one d to another, signals the
// node, waits for the n-th rebuild, and holds the Configuration the rebuild
// mints above previous to dev-559's assertions: anchored near the reload, listed
// and served by HLS up to the wall clock, and its newest MPD Period served one d
// behind it.
func reloadSegmentDuration(t *testing.T, h *Harness, from, to time.Duration, n int, previous int64) reloadOutcome {
	t.Helper()

	before, err := os.ReadFile(h.configPath)
	if err != nil {
		t.Fatalf("reading the scenario document: %v", err)
	}
	stated := fmt.Sprintf("segmentDuration: %q", from.String())
	if !bytes.Contains(before, []byte(stated)) {
		t.Fatalf("the ladder scenario no longer declares %s; this lane edits that field:\n%s", stated, before)
	}
	reloaded := bytes.ReplaceAll(before, []byte(stated), []byte(fmt.Sprintf("segmentDuration: %q", to.String())))
	if err := os.WriteFile(h.configPath, reloaded, 0o600); err != nil {
		t.Fatal(err)
	}
	if to > from {
		// An increase is signalled just after the boundary that opens the second
		// old cell of a new one, so the old Configuration stops before anything
		// reaches that cell and dev-611 pushes the new one to the next new
		// boundary: the cell between is the predecessor's to rule and nobody
		// writes it, which is dev-721's case. Signalled at a random phase it is
		// that case about one reload in two, and a lane that only sometimes
		// reaches the defect it guards is not a guard. The lane asserts the
		// tail was there: a stop slower than one old d still misses it.
		phase := time.Duration(time.Now().UnixNano()) % to
		time.Sleep((from + 10*time.Millisecond - phase + to) % to)
	}
	if err := h.node.cmd.Process.Signal(syscall.SIGHUP); err != nil {
		t.Fatalf("signalling the node: %v", err)
	}
	reloadedAt := time.Now()
	h.WaitFor(30*time.Second, "a reapply that rebuilds the ladder", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Count(log, "rebuilt=1") >= n, tail(log), nil
	})

	// The Configuration on the new grid, and where its numbering took over. The
	// stream puts the anchor at the cell the rebuilt channel's first unit
	// arrived in, and nothing on the log is in front of it to push it past.
	ticks := to.Nanoseconds() * 240000 / int64(time.Second)
	var configID int64
	var anchored time.Time
	h.WaitFor(30*time.Second, "a Configuration on the reloaded grid with an Interval", func() (bool, string, error) {
		records := timelineRecords(t, h)
		configID = 0
		for _, record := range recordsOfType(records, "configuration.opened") {
			grid, _ := record.Payload["grid"].(map[string]any)
			id, _ := record.Payload["configID"].(float64)
			if d, _ := grid["segmentDuration"].(float64); int64(d) == ticks && int64(id) > previous {
				configID = int64(id)
			}
		}
		for _, record := range recordsOfType(records, "interval.opened") {
			if id, _ := record.Payload["configID"].(float64); configID != 0 && int64(id) == configID {
				anchor, _ := record.Payload["anchor"].(map[string]any)
				raw, _ := anchor["at"].(string)
				if at, parseErr := time.Parse(time.RFC3339Nano, raw); parseErr == nil {
					anchored = at
					return true, raw, nil
				}
			}
		}
		return false, fmt.Sprintf("configID=%d", configID), nil
	})
	if lag := anchored.Sub(reloadedAt); lag < -2*to || lag > 3*to {
		t.Fatalf("Configuration %d's Interval anchored at %s, %s from the reload at %s; want within a few %s",
			configID, anchored.UTC().Format(time.RFC3339), lag, reloadedAt.UTC().Format(time.RFC3339), to)
	}

	// HLS: the media playlist lists the new Configuration's segments up to the
	// wall clock, and every one it lists is served.
	var listed []Position
	var newest time.Time
	h.WaitFor(6*to, "v720.m3u8 listing the reloaded Configuration near the wall clock",
		func() (bool, string, error) {
			positions, body, err := mediaPositions(h, "v720")
			if err != nil {
				return false, body, err
			}
			listed = listed[:0]
			newest = time.Time{}
			for _, position := range positions {
				id, number, ok := configuredSegment(position.URI)
				if !ok || id != configID || position.Gap {
					continue
				}
				listed = append(listed, position)
				newest = time.Unix(0, 0).Add(time.Duration(number) * to)
			}
			return len(listed) >= 2 && time.Since(newest) < 3*to,
				fmt.Sprintf("configID=%d listed=%d newest=%s\n%s", configID, len(listed), newest, body), nil
		})
	report, err := ProbeAvailability(t.Context(), h.public, listed)
	requireCompleteAvailability(t, "reloaded v720", listed, report, err)

	// DASH: the newest Period is the new Configuration's, on the new d, and the
	// segment its template puts one whole d behind the wall clock is served.
	mpdURL := h.publicBase + "/channels/ladder/dash/manifest.mpd"
	template := fmt.Sprintf(`media="../%d/v720/$Number$.m4s"`, configID)
	duration := fmt.Sprintf(`duration="%d"`, ticks)
	var fetched string
	var document []byte
	h.WaitFor(6*to, "the MPD's newest Period on the reloaded grid, served at the wall clock",
		func() (bool, string, error) {
			body, status, err := h.get(h.public, mpdURL)
			if err != nil || status != 200 {
				return false, fmt.Sprintf("status=%d\n%s", status, body), err
			}
			document = body
			period := newestPeriod(body)
			if !strings.Contains(period, fmt.Sprintf(`id="cfg-%d"`, configID)) ||
				!strings.Contains(period, template) || !strings.Contains(period, duration) {
				return false, period, nil
			}
			number := time.Since(time.Unix(0, 0))/to - 2
			segment := mustURL(mpdURL).ResolveReference(mustURL(fmt.Sprintf("../%d/v720/%d.m4s", configID, number)))
			fetched = segment.String()
			_, status, err = h.get(h.public, fetched)
			return err == nil && status == 200, fmt.Sprintf("GET %s = %d\n%s", fetched, status, period), err
		})
	// TIME-1: a new d is a new grid on the same origin, so the document whose
	// newest Period is on it still counts from the epoch (dev-980).
	if attribute := availabilityStartTimeAttribute.FindString(string(document)); attribute != epochGridAvailabilityStartTime {
		t.Fatalf("the MPD describing Configuration %d on d=%s states %s, want the epoch literal %s\n%s",
			configID, to, attribute, epochGridAvailabilityStartTime, document)
	}

	return reloadOutcome{
		ReloadedAt: reloadedAt, ConfigID: configID, AnchoredAt: anchored,
		HLSListed: len(listed), HLSNewest: newest, DASHFetched: fetched, Availability: report,
	}
}

// configuredSegment reads the Configuration and the grid position out of a
// v720 segment URI.
func configuredSegment(uri string) (configID, number int64, ok bool) {
	parsed, err := url.Parse(uri)
	if err != nil {
		return 0, 0, false
	}
	match := configuredTrackSegment.FindStringSubmatch(parsed.Path)
	if match == nil {
		return 0, 0, false
	}
	configID, _ = strconv.ParseInt(match[1], 10, 64)
	number, _ = strconv.ParseInt(match[2], 10, 64)
	return configID, number, true
}

// --- the invariants, live -----------------------------------------------------

// reloadSampler reads every document once a second on its own goroutine and
// holds it to I1–I3 through testsupport.Checker — the same checker
// internal/channel's unit matrix uses — collecting what it finds for the lane
// to report. Only that goroutine touches the fields below stop, and finish
// reads them after halt has seen it exit, so no lock is held across a sample's
// requests and none is needed.
type reloadSampler struct {
	h       *Harness
	stop    chan struct{}
	done    chan struct{}
	stopped sync.Once

	checker    *testsupport.Checker
	samples    int
	violations []string
	configs    map[uint64]bool
}

// startReloadSampler starts the sampler, and stops it when the test ends
// whatever ends it: a lane that fails before finish must not leave a goroutine
// polling a node the harness has torn down.
func startReloadSampler(t *testing.T, h *Harness, window time.Duration) *reloadSampler {
	s := &reloadSampler{h: h, stop: make(chan struct{}), done: make(chan struct{}), configs: map[uint64]bool{}}
	s.checker = &testsupport.Checker{Base: "/channels/ladder/", Window: window,
		Fail: func(invariant string, at time.Time, message string) {
			s.violations = append(s.violations, fmt.Sprintf("%s at %s: %s", invariant,
				at.UTC().Format("15:04:05.000"), message))
		}}
	t.Cleanup(s.halt)
	go func() {
		defer close(s.done)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			s.sample()
			select {
			case <-s.stop:
				return
			case <-ticker.C:
			}
		}
	}()
	return s
}

// halt stops the sampler and waits for it; it may be called more than once.
func (s *reloadSampler) halt() {
	s.stopped.Do(func() { close(s.stop) })
	<-s.done
}

// finish stops the sampler and returns what it saw.
func (s *reloadSampler) finish() (int, []string, []uint64) {
	s.halt()
	configs := make([]uint64, 0, len(s.configs))
	for id := range s.configs {
		configs = append(configs, id)
	}
	slices.Sort(configs)
	return s.samples, s.violations, configs
}

// sample reads every document at one instant and checks it.
func (s *reloadSampler) sample() {
	before := time.Now()
	documents := map[string][]byte{}
	get := func(path string) []byte {
		if body, read := documents[path]; read {
			return body
		}
		body, status, err := s.h.get(s.h.public, s.h.publicBase+path)
		if err != nil || status != 200 {
			body = nil
		}
		documents[path] = body
		return body
	}
	// Every document first, so the node renders them all close to one instant
	// and after says when the last was rendered.
	index := get(s.checker.Base + "hls/index.m3u8")
	for _, name := range testsupport.MediaPlaylists(index) {
		get(s.checker.Base + "hls/" + name)
	}
	if index == nil || get(s.checker.Base+"dash/timeline.mpd") == nil || get(s.checker.Base+"dash/manifest.mpd") == nil {
		return
	}
	after := time.Now()
	s.samples++
	current := s.checker.Check(before, after, testsupport.Node{
		Get: get,
		Status: func(path string) int {
			response, err := s.h.public.Head(s.h.publicBase + path)
			if err != nil {
				return 0
			}
			_ = response.Body.Close()
			return response.StatusCode
		},
		Missing: func() []testsupport.MissingSpan { return missingSpans(s.h) },
	})
	for listing := range current {
		s.configs[listing.Config] = true
	}
}

// missingSpans is the node's segments.missing rows, read off its log the way
// timelineRecords reads them but skipping a line that does not parse, because
// the sampler runs off the test's goroutine and may not stop the test.
func missingSpans(h *Harness) []testsupport.MissingSpan {
	var spans []testsupport.MissingSpan
	for _, line := range strings.Split(processText(h.node), "\n") {
		fields := timelineLine.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if fields == nil || fields[5] != "segments.missing" {
			continue
		}
		payload, err := strconv.Unquote(fields[6])
		var row struct {
			ConfigID uint64 `json:"configID"`
			Track    string `json:"track"`
			From     int64  `json:"from"`
			To       int64  `json:"to"`
		}
		if err != nil || json.Unmarshal([]byte(payload), &row) != nil {
			continue
		}
		spans = append(spans, testsupport.MissingSpan{Config: row.ConfigID, Track: row.Track, From: row.From, To: row.To})
	}
	return spans
}
