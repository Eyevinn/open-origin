//go:build live

package live

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The programme-schedule epic's lane (#1295, PRD programme-schedule SC-1): a
// channel shows the same Programmes whichever ingest carries it, because its
// schedule is the channel's and no input's (#1294).
//
// Each cell writes its own two-programme XMLTV file, so each arm's rows are
// compared with its own fixture: the boundary is an instant of that cell's run,
// and From, To and the ProgrammeID move with it. The titles are the same on
// every arm.

// The fixture's two titles, the same on every arm.
const (
	programmeBeforeTitle = "Before the Boundary"
	programmeAfterTitle  = "After the Boundary"
)

// programmeFixture is one cell's schedule: a Programme on air at the start
// and the one that follows it at boundary.
type programmeFixture struct {
	before, after api.ProgrammeEntry
	boundary      time.Time
	xmltv         string
}

// writeProgrammeFixture writes the cell's XMLTV file and returns its path.
//
// It is written before the node starts, since the schedule is polled once per
// 30 s and a file that appears after the first poll is read up to 30 s late
// (schedule.PollInterval). The boundary is the write plus waitForLive's bound
// plus one segment, rounded up to the whole second XMLTV carries (decision on
// #1295): after LIVE whenever the start is within waitForLive's own patience,
// and after the first segment completion that records the first Programme.
func writeProgrammeFixture(t *testing.T) (string, programmeFixture) {
	t.Helper()
	written := time.Now().UTC()
	boundary := written.Add(waitForLiveBound + matrixSegment).Truncate(time.Second).Add(time.Second)
	entry := func(from time.Time, title string) api.ProgrammeEntry {
		return api.ProgrammeEntry{ProgrammeID: api.ProgrammeID("ladder/" + from.Format(time.RFC3339)),
			From: from, To: from.Add(time.Hour), Title: title}
	}
	fx := programmeFixture{before: entry(boundary.Add(-time.Hour), programmeBeforeTitle),
		after: entry(boundary, programmeAfterTitle), boundary: boundary}
	const layout = "20060102150405 -0700"
	fx.xmltv = "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<tv>\n"
	for _, p := range []api.ProgrammeEntry{fx.before, fx.after} {
		fx.xmltv += fmt.Sprintf("  <programme channel=%q start=%q stop=%q><title>%s</title></programme>\n",
			matrixXMLTVChannel, p.From.Format(layout), p.To.Format(layout), p.Title)
	}
	fx.xmltv += "</tv>\n"
	file := filepath.Join(t.TempDir(), "programmes.xml")
	if err := os.WriteFile(file, []byte(fx.xmltv), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Logf("fixture written at %s with its boundary at %s", written.Format(time.RFC3339Nano),
		boundary.Format(time.RFC3339))
	return file, fx
}

// TestTheSameProgrammesOnEveryTransport is #1295: on every transport, with
// every sender that can carry it, and on hls-pull, the timeline holds the
// fixture's two ProgrammeEntry rows, the second appended within one segment of
// its boundary, and /api/streams' programme.now flips at the boundary within
// one segment.
func TestTheSameProgrammesOnEveryTransport(t *testing.T) {
	t.Parallel()
	for _, arm := range matrixOutageArms() {
		runCell(t, arm.name, arm.cell(), arm.feed.chunked, 1, func(t *testing.T, sender string) {
			// The poster is built before the fixture is written, so its build
			// is not spent out of the boundary's margin.
			poster := ""
			if arm.feed.chunked {
				poster = filepath.Join(t.TempDir(), "cmafposter")
				build := exec.Command("go", "build", "-o", poster, filepath.Join("..", "..", "hack", "cmafposter"))
				if out, err := build.CombinedOutput(); err != nil {
					t.Fatalf("building hack/cmafposter: %v\n%s", err, out)
				}
			}
			file, fx := writeProgrammeFixture(t)
			r := startMatrix(t, scenarioSpec{Transport: arm.transport, Framing: arm.framing,
				Passphrase: arm.transport == "srt", Schedule: file}, sender)
			r.poster = poster
			r.startFeed(arm.feed)
			waitForLive(t, r.Harness, r.tracks()...)
			theProgrammesFollowTheFixture(t, r.Harness, arm.name, fx, r.tracks()...)
			r.Close()
		})
	}
	// hls-pull has no sender: the node pulls the poster's HLS origin on the
	// hls-program-date-time anchor, as the 24 h trial's svt1 does, so the arm
	// runs once (decision, user, 2026-10-26, #1295). Its d is not the matrix's:
	// pullDocument leaves it to the source, the poster's 2 s EXTINF
	// (hack/cmafposter), which equals matrixSegment, so the fixture and the
	// bounds below read matrixSegment on this arm too.
	t.Run("hls-pull", func(t *testing.T) {
		t.Parallel()
		master := startHLSOrigin(t)
		file, fx := writeProgrammeFixture(t)
		h := pullHarness(t, fmt.Appendf(pullDocument(master, map[string]int{"ladder": 0}),
			"channels: ladder: %s\n", scheduleField(file)))
		tracks := []string{"v4000", "v2000", "v1000", "a0", "a1"}
		waitForLive(t, h, tracks...)
		theProgrammesFollowTheFixture(t, h, "hls-pull", fx, tracks...)
		h.Close()
	})
}

// theProgrammesFollowTheFixture holds a LIVE channel to its fixture across the
// boundary: now/next on /api/streams, then the timeline's rows.
func theProgrammesFollowTheFixture(t *testing.T, h *Harness, arm string, fx programmeFixture, tracks ...string) {
	t.Helper()
	live := time.Now()
	if !live.Before(fx.boundary) {
		t.Fatalf("%s: the channel was LIVE at %s, not before the fixture's boundary %s; the start took "+
			"longer than waitForLive's %s plus one segment", arm, live.Format(time.RFC3339Nano),
			fx.boundary.Format(time.RFC3339), waitForLiveBound)
	}
	t.Logf("%s: LIVE %s before the boundary", arm, fx.boundary.Sub(live))

	// Criterion 2. /api/streams asks the schedule at the request's instant, so
	// a response sent before the boundary may say either programme and one
	// answered before it must say the first; the flip is the first response
	// that says the second, held to one segment past the boundary.
	before := 0
	var flipped time.Time
	h.WaitFor(time.Until(fx.boundary)+matrixSegment, "programme.now to flip at the boundary",
		func() (bool, string, error) {
			asked := time.Now()
			readout, body, err := streamsChannel(h, "ladder")
			answered := time.Now()
			if err != nil {
				return false, body, err
			}
			block := readout.Programme
			if block == nil || block.Now == nil || block.Stale {
				t.Fatalf("%s: /api/streams has no fresh programme.now at %s:\n%s", arm,
					answered.Format(time.RFC3339Nano), body)
			}
			switch block.Now.Title {
			case fx.before.Title:
				if !asked.Before(fx.boundary) {
					t.Fatalf("%s: programme.now is still %q in a request sent %s after the boundary",
						arm, block.Now.Title, asked.Sub(fx.boundary))
				}
				if block.Next == nil || block.Next.Title != fx.after.Title ||
					block.Next.Start != fx.after.From.Format(time.RFC3339) {
					t.Fatalf("%s: programme.next is %+v, want %q from %s", arm, block.Next,
						fx.after.Title, fx.after.From.Format(time.RFC3339))
				}
				before++
				return false, body, nil
			case fx.after.Title:
				if answered.Before(fx.boundary) {
					t.Fatalf("%s: programme.now is %q in a response received %s before the boundary",
						arm, block.Now.Title, fx.boundary.Sub(answered))
				}
				flipped = answered
				return true, body, nil
			}
			t.Fatalf("%s: programme.now is %q, which the fixture does not hold", arm, block.Now.Title)
			return false, body, nil
		})
	if before == 0 {
		t.Errorf("%s: no response before the boundary said %q", arm, fx.before.Title)
	}
	flip := flipped.Sub(fx.boundary)
	if flip > matrixSegment {
		t.Errorf("%s: programme.now flipped %s after the boundary, more than one segment (%s)", arm, flip, matrixSegment)
	}
	t.Logf("%s: programme.now said %q in %d responses and flipped %s after the boundary",
		arm, fx.before.Title, before, flip)

	// Criterion 1. The second row is appended at the first segment completion
	// at or past its From, so it is logged within one segment of it. The wait
	// is a segment longer than that, so a late row is measured, not timed out.
	// The rows are counted only once every track has completed a position after
	// the second row was seen: a duplicate of it would be appended at a later
	// completion, which the writer's Complete does before the packager counts
	// it, so the wait lands off the producer and not off the wall clock.
	h.WaitFor(time.Until(fx.boundary.Add(2*matrixSegment)), "the second Programme's row",
		func() (bool, string, error) {
			rows := recordsOfType(timelineRecords(t, h), "programme.entry")
			return len(rows) >= 2, fmt.Sprintf("%d programme.entry rows", len(rows)), nil
		})
	everyTrackCompletesAPosition(t, h, tracks)
	rows := recordsOfType(timelineRecords(t, h), "programme.entry")
	want := []api.ProgrammeEntry{fx.before, fx.after}
	if len(rows) != len(want) {
		t.Fatalf("%s: the timeline holds %d programme.entry rows, want the fixture's %d: %+v",
			arm, len(rows), len(want), rows)
	}
	for i, row := range rows {
		got := api.ProgrammeEntry{From: payloadInstant(t, row, "from"), To: payloadInstant(t, row, "to")}
		id, _ := row.Payload["programmeID"].(string)
		got.ProgrammeID = api.ProgrammeID(id)
		got.Title, _ = row.Payload["title"].(string)
		if got.ProgrammeID != want[i].ProgrammeID || !got.From.Equal(want[i].From) ||
			!got.To.Equal(want[i].To) || got.Title != want[i].Title || !row.At.Equal(want[i].From) {
			t.Errorf("%s: row %d is %+v at %s, want %+v at its From", arm, i, got,
				row.At.Format(time.RFC3339), want[i])
		}
	}
	if !rows[0].Logged.Before(fx.boundary) {
		t.Errorf("%s: the first Programme's row was logged at %s, not before the boundary %s", arm,
			rows[0].Logged.Format(time.RFC3339Nano), fx.boundary.Format(time.RFC3339))
	}
	late := rows[1].Logged.Sub(fx.boundary)
	if late < 0 || late > matrixSegment {
		t.Errorf("%s: the second Programme's row was logged %s after its From, want within [0, %s]",
			arm, late, matrixSegment)
	}
	dir := h.persistReport("programme-"+arm, map[string]any{
		"live": live, "boundary": fx.boundary, "flip": flip.String(), "rowLate": late.String(),
		"responsesBefore": before, "rows": rows, "xmltv": fx.xmltv,
	})
	t.Logf("%s: both Programmes recorded, the second %s after its From; evidence in %s", arm, late, dir)
}

// everyTrackCompletesAPosition waits until each of tracks has completed a
// position since the call, on the packager's own counter. A track completes one
// every segment, so the wait is two: one, and a segment of margin.
func everyTrackCompletesAPosition(t *testing.T, h *Harness, tracks []string) {
	t.Helper()
	held := map[string]float64{}
	for _, track := range tracks {
		key := fmt.Sprintf(`fluxpackr_segments_produced_total{channel="ladder",track=%q}`, track)
		value, ok, body, err := h.metric(key)
		if err != nil || !ok {
			t.Fatalf("reading %s: %v\n%s", key, err, body)
		}
		held[key] = value
	}
	h.WaitFor(2*matrixSegment, "every track to complete a position", func() (bool, string, error) {
		for key, was := range held {
			value, _, _, err := h.metric(key)
			if err != nil || value <= was {
				return false, fmt.Sprintf("%s = %v, held at %v", key, value, was), err
			}
		}
		return true, "", nil
	})
}
