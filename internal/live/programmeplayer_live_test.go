//go:build live

package live

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The viewer-page epic's player lane (#1505, PRD SC-1, SC-2): hls.js and dash.js
// each play a programme from its start to its end through the programme's own
// documents (/channels/{channel}/programmes/{from}/…), a recorded one and the
// airing one, and stop with `ended` within half a segment of its length and with
// no media past it (#1532). The live channel is the other TestPlayers* lanes',
// unchanged (criterion 3).
//
// The channel's schedule is a run of short programmes, so within one lane a
// programme ends and the next airs. The driver picks each attempt's programme
// off the origin's programme list (hack/player/assertions.mjs, pickProgramme)
// and loads the page with programme=<from>.

// programmeLength is the fixture's programme length (decision, user,
// 2026-10-30, #1505): 4 × segmentDuration, the shortest span that holds a whole
// GOP chain and keeps the lane under a minute per player.
const programmeLength = 4 * matrixSegment

// programmeLaneWindow is the scenario's window, which the ladder template's 20 s
// cannot be: a programme's documents are served only while its From is inside
// the window (internal/output/programmes.go), and an attempt holds one until
// the player ends it. It is the age of the oldest programme the driver picks
// plus the longest an attempt then takes, each from drive.mjs and
// assertions.mjs:
//
//   - 2 × programmeLength + 2 × d: the newest recorded programme closed two
//     segments (pickProgramme) began at most that long ago;
//   - harnessWait and playerStartup, 30 s and 20 s: the page's harness surface
//     and both players' startup (drive.mjs's waitForFunction and
//     waitForPlaybackStarted);
//   - programmeLength + 4 × d: evaluateProgrammeEnded's timeout.
const programmeLaneWindow = 3*programmeLength + 6*matrixSegment + harnessWait + playerStartup

// harnessWait is the page's harness-surface wait, drive.mjs's waitForFunction
// ({ timeout: 30000 }); playerStartup is both players' startup wait.
const (
	harnessWait   = 30 * time.Second
	playerStartup = 20 * time.Second
)

// dashBufferAtTopQuality is dash.js's streaming.buffer.bufferTimeAtTopQuality
// default, 30 s in 4.7.4 and 5.2.1: the most media it asks for ahead of its
// playhead on a programme shorter than its long-form threshold (600 s).
const dashBufferAtTopQuality = 30 * time.Second

// behindProgrammeLength is the behind-the-edge lane's programme (#1532). Its
// player starts between four and two segments before To (pickProgramme's
// "behind"), so plays at least behindProgrammeLength − 4·d behind the live
// edge. That is dash.js's buffer plus 6·d: 2·d of the dynamic document after
// To, one @minimumUpdatePeriod (d) to refresh into the static one,
// a segment's request granularity, and two segments the player has then not
// asked for. A dash.js that reads the static document is cut at least a
// segment short, which evaluateProgrammeEnded fails.
const behindProgrammeLength = dashBufferAtTopQuality + 10*matrixSegment

// behindLaneWindow is programmeLaneWindow's sum for that lane: its programme
// began at most behindProgrammeLength − 2·d before the attempt, plus the
// startup waits and evaluateProgrammeEnded's timeout.
const behindLaneWindow = 2*behindProgrammeLength + 2*matrixSegment + harnessWait + playerStartup

// offGridOffset is how far past the grid the off-grid lane's programmes start
// and end (#1577): half a segment, whole seconds as XMLTV spells them.
const offGridOffset = matrixSegment / 2

// writeShortProgrammes writes the lane's XMLTV schedule: back-to-back programmes
// of programmeLength from the write, for the hour matrixScheduleRefresh holds a
// schedule fresh, which outlasts any run. XMLTV instants are absolute, so the
// file is written per run and before the node starts: the schedule is polled
// once per 30 s, and a file that appears after the first poll is read up to
// 30 s late (as writeProgrammeFixture). The schedule starts offset past the
// epoch-aligned grid, so with offset 0 every From and To falls on a position
// boundary (#1527), and with offGridOffset every one is off it (#1577). The
// position holding an off-grid To completes after To, so no dynamic MPD before
// To lists the last position either way, which #1525 needs.
func writeShortProgrammes(t *testing.T, programmeLength, offset time.Duration) string {
	t.Helper()
	const layout = "20060102150405 -0700"
	start := time.Now().UTC().Truncate(matrixSegment).Add(offset)
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<tv>\n")
	for i, from := 0, start; from.Before(start.Add(time.Hour)); i, from = i+1, from.Add(programmeLength) {
		fmt.Fprintf(&b, "  <programme channel=%q start=%q stop=%q><title>Programme %d</title></programme>\n",
			matrixXMLTVChannel, from.Format(layout), from.Add(programmeLength).Format(layout), i)
	}
	b.WriteString("</tv>\n")
	file := filepath.Join(t.TempDir(), "programmes.xml")
	if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

// newProgrammeHarness is newHarness on the ladder template with the lane's
// window written over the template's and a schedule of programmeLength
// programmes, offset past the grid, appended.
func newProgrammeHarness(t *testing.T, programmeLength, offset, window time.Duration) *Harness {
	t.Helper()
	body, err := os.ReadFile(filepath.Join("..", "..", "hack", "live", "ladder.cue.tmpl"))
	if err != nil {
		t.Fatal(err)
	}
	templateWindow := []byte(`window: "20s"`)
	if n := bytes.Count(body, templateWindow); n != 1 {
		t.Fatalf("the ladder template declares %s %d times, want once", templateWindow, n)
	}
	body = bytes.Replace(body, templateWindow, fmt.Appendf(nil, "window: %q", window), 1)
	body = fmt.Appendf(body, "\nchannels: ladder: %s\n", scheduleField(writeShortProgrammes(t, programmeLength, offset)))
	return newHarnessFromBody(t, "ladder", body, feedChoice{})
}

// listedProgramme is one row of GET /channels/{channel}/programmes.
type listedProgramme struct {
	From     string `json:"from"`
	To       string `json:"to"`
	State    string `json:"state"`
	Playable bool   `json:"playable"`
}

// waitForAWholeRecordedProgramme is play-programme's precondition: a recorded
// programme that began once the channel was LIVE, so all of it was packaged,
// and closed two segments, as the driver picks it. The first programme to begin
// after live ends within two programme lengths, and is closed two segments
// after; one more segment covers its row, appended at the first segment
// completion at or past its From.
func waitForAWholeRecordedProgramme(t *testing.T, h *Harness, live time.Time) {
	t.Helper()
	h.WaitFor(time.Until(live.Add(2*programmeLength+3*matrixSegment)), "a recorded programme packaged whole",
		func() (bool, string, error) {
			body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/programmes")
			if err != nil || status != 200 {
				return false, string(body), err
			}
			var list []listedProgramme
			if err := json.Unmarshal(body, &list); err != nil {
				return false, string(body), err
			}
			for _, p := range list {
				from, fromErr := time.Parse(time.RFC3339, p.From)
				to, toErr := time.Parse(time.RFC3339, p.To)
				if fromErr == nil && toErr == nil && p.State == "recorded" && p.Playable &&
					!from.Before(live) && !to.After(time.Now().Add(-2*matrixSegment)) {
					return true, string(body), nil
				}
			}
			return false, string(body), nil
		})
}

// waitForAProgrammeAiringSinceLive is start-over-behind's precondition: the
// airing programme began once the channel was LIVE, so the one the driver picks
// near its end was packaged from its start. A programme airing at live is
// short of its first positions, and dash.js then starts at its first listed one
// rather than at 0. The first programme to begin after live does so within
// programmeLength, and one more segment covers its row.
func waitForAProgrammeAiringSinceLive(t *testing.T, h *Harness, live time.Time, programmeLength time.Duration) {
	t.Helper()
	h.WaitFor(time.Until(live.Add(programmeLength+2*matrixSegment)), "a programme airing since live",
		func() (bool, string, error) {
			body, status, err := h.get(h.public, h.publicBase+"/channels/ladder/programmes")
			if err != nil || status != 200 {
				return false, string(body), err
			}
			var list []listedProgramme
			if err := json.Unmarshal(body, &list); err != nil {
				return false, string(body), err
			}
			for _, p := range list {
				from, err := time.Parse(time.RFC3339, p.From)
				if err == nil && p.State == "airing" && p.Playable && !from.Before(live) {
					return true, string(body), nil
				}
			}
			return false, string(body), nil
		})
}

// TestPlayersPlayAProgramme is #1505 criterion 1: hls.js and dash.js each play a
// recorded programme from 0 to its length and fire `ended`, three times.
func TestPlayersPlayAProgramme(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	playAProgramme(t, "play-programme")
}

// TestPlayersStartOverAProgramme is #1505 criterion 2: each plays the airing
// programme from its start, still playing past its To, and reaches its end once
// the document closes, three times.
func TestPlayersStartOverAProgramme(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	playAProgramme(t, "start-over")
}

// TestPlayersStartOverAProgrammeBehindTheLiveEdge is #1532 criterion 2: each
// plays the airing programme from its start, begun between four and two
// segments before its To and so further behind the live edge than dash.js
// buffers (behindProgrammeLength), and fires `ended` within half a segment of
// its length with no media past it, on manifest.mpd and on timeline.mpd, three
// times each.
func TestPlayersStartOverAProgrammeBehindTheLiveEdge(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	h := newProgrammeHarness(t, behindProgrammeLength, 0, behindLaneWindow)
	tracks := []string{"v1080", "v720", "v540", "a-main"}
	waitForLive(t, h, tracks...)
	live := time.Now()
	waitForPlayableWindow(t, h, tracks...)
	waitForAProgrammeAiringSinceLive(t, h, live, behindProgrammeLength)
	proxyBase, proxy := startPlayerProxy(t, h)

	// Three attempts, each waiting up to a programme for its pick and then
	// playing one, plus the startup waits.
	timeout := 3 * (2*behindProgrammeLength + harnessWait + playerStartup + 4*matrixSegment)
	failed := false
	for _, mpd := range []string{"manifest", "timeline"} {
		scenario := "start-over-behind-" + mpd
		run := runDriver(t, timeout, driveArgs(proxyBase, "start-over-behind", "--dash-mpd", mpd))
		dir := h.persistReport("player-"+scenario, map[string]any{"driver": run, "proxyLog": processText(proxy)})
		if run.Overall != "passed" {
			t.Errorf("%s: overall verdict %q, want passed; evidence in %s\nstderr:\n%s", scenario, run.Overall, dir, run.Stderr)
			failed = true
			continue
		}
		t.Logf("%s: overall passed x3; evidence in %s", scenario, dir)
	}
	if !failed {
		h.Close()
	}
}

// TestPlayersPlayAProgrammeOffTheGrid is #1577's lane: every programme starts
// and ends half a segment past the grid, so its documents start at the
// position holding From and end on the position holding To, trimmed at To
// (decisions, user, 2026-11-02). hls.js and dash.js each play a recorded one
// and start over the airing one to its end, dash.js on both MPDs, and fire
// `ended` within half a segment of what the documents state, To less the start
// of From's position (pickProgramme), with no media past it and none stopping a
// quarter segment short of it, three times each. The last is what sees #1577:
// ending at the grid position before To is half a segment short here, which
// the half-segment bound on currentTime admits (evaluateProgrammeEnded).
// Its window is programmeLaneWindow plus the offset, which that length adds to
// evaluateProgrammeEnded's timeout.
func TestPlayersPlayAProgrammeOffTheGrid(t *testing.T) {
	t.Parallel()
	requirePlayerDriver(t)
	h := newProgrammeHarness(t, programmeLength, offGridOffset, programmeLaneWindow+offGridOffset)
	tracks := []string{"v1080", "v720", "v540", "a-main"}
	waitForLive(t, h, tracks...)
	live := time.Now()
	waitForPlayableWindow(t, h, tracks...)
	waitForAWholeRecordedProgramme(t, h, live)
	proxyBase, proxy := startPlayerProxy(t, h)

	failed := false
	for _, c := range []struct {
		scenario string
		extra    []string
	}{
		{"play-programme", nil},
		{"play-programme", []string{"--player", "dash", "--dash-mpd", "manifest"}},
		{"start-over", nil},
		{"start-over", []string{"--player", "dash", "--dash-mpd", "manifest"}},
	} {
		scenario := c.scenario + "-off-grid"
		if c.extra != nil {
			scenario += "-manifest"
		}
		run := runDriver(t, 6*time.Minute, driveArgs(proxyBase, c.scenario, c.extra...))
		dir := h.persistReport("player-"+scenario, map[string]any{"driver": run, "proxyLog": processText(proxy)})
		if run.Overall != "passed" {
			t.Errorf("%s: overall verdict %q, want passed; evidence in %s\nstderr:\n%s", scenario, run.Overall, dir, run.Stderr)
			failed = true
			continue
		}
		t.Logf("%s: overall passed x3; evidence in %s", scenario, dir)
	}
	if !failed {
		h.Close()
	}
}

func playAProgramme(t *testing.T, scenario string) {
	t.Helper()
	h := newProgrammeHarness(t, programmeLength, 0, programmeLaneWindow)
	tracks := []string{"v1080", "v720", "v540", "a-main"}
	waitForLive(t, h, tracks...)
	live := time.Now()
	waitForPlayableWindow(t, h, tracks...)
	if scenario == "play-programme" {
		waitForAWholeRecordedProgramme(t, h, live)
	}
	proxyBase, proxy := startPlayerProxy(t, h)

	run := runDriver(t, 6*time.Minute, driveArgs(proxyBase, scenario))
	dir := h.persistReport("player-"+scenario, map[string]any{"driver": run, "proxyLog": processText(proxy)})
	if run.Overall != "passed" {
		t.Fatalf("%s: overall verdict %q, want passed; evidence in %s\nstderr:\n%s", scenario, run.Overall, dir, run.Stderr)
	}
	t.Logf("%s: overall passed x3; evidence in %s", scenario, dir)
	h.Close()
}
