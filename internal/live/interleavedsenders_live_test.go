//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// dev-737: two transport streams on one UDP input.
//
// Before dev-737 every PAT moved the demux to the program it named, so a second
// sender interleaved on the input spliced itself into each track every PSI
// interval. The splice's IDRs missed the grid's boundaries, and once three
// segment starts in a row had missed (the channel's sapMissesForDefect), the
// channel failed on misalignedSegmentStart and stayed off air for as long as it
// was watched (4 of 6 runs in dev-732). Now the program the demux follows keeps
// the input until its PMT has been silent for MaxArrivalSilence (1 s), and a
// clean swap to another muxer is followed after that.

const (
	// overlapSegments is how long the second sender overlaps the first: the
	// three consecutive missed segment starts the channel's PKG-6 check takes
	// to give up, plus the two boundary segments a burst costs on its own
	// (internal/channel/defect.go), so a splice that held for the overlap was
	// one the old demux could not survive.
	overlapSegments = 3 + 2

	// interleavedPMTPID and interleavedStartPID are the second sender's PSI
	// and elementary PIDs, which no sender on the axis uses (ffmpeg and tsduck's
	// feed: 0x1000 and 0x100; GStreamer: 0x20 and 0x41), so it is a different
	// program on every cell.
	interleavedPMTPID   = 0x0800
	interleavedStartPID = 0x0810

	// samePMTStartPID is the second sender's elementary PIDs on the
	// ts-same-pmt-pid arms, where it announces them on the cell's own PMT PID
	// (dev-846): no sender on the axis uses it either.
	samePMTStartPID = 0x0200

	// interleavedSize differs from every cell's feed, so a track the second
	// sender reached would register as a format change.
	interleavedSize = "320x180"
)

// TestASecondSenderOnAUDPInputDoesNotTakeTheChannel is dev-737's claim, live, on
// UDP TS and every sender: a second transport stream interleaved on the input
// for overlapSegments·d leaves the first sender on air, every position from the
// overlap's start to d past its end real, no format change on either track,
// and the channel never STOPPED.
//
// The ts-same-pmt-pid arm is dev-846's: the second sender announces the cell's own
// PMT PID at version 1 with other elementary PIDs, which dev-737's rule, keyed on
// the PMT PID, never saw.
func TestASecondSenderOnAUDPInputDoesNotTakeTheChannel(t *testing.T) {
	cell := cellShape{transport: "udp", framing: "ts"}
	runCell(t, "ts", cell, false, 1, overlapArm(anotherProgram))
	runCell(t, "ts-same-pmt-pid", cell, false, 1, overlapArm(samePMTPID(1)))
}

// overlapArm is TestASecondSenderOnAUDPInputDoesNotTakeTheChannel's body, with
// the second sender announcing program.
func overlapArm(program func(sender string) interleavedProgram) func(t *testing.T, sender string) {
	return func(t *testing.T, sender string) {
		r := startMatrix(t, scenarioSpec{Transport: "udp", Framing: "ts"}, sender)
		r.startFeed(defaultMatrixFeed())
		waitForLive(t, r.Harness, r.tracks()...)
		waitForPublishedHLSPlaylists(t, r.Harness)
		time.Sleep(flapWindow)

		before := ParseMetrics(mustScrape(t, r.Harness))
		second := startInterleavedSender(t, r, program(sender))
		// Read once the second sender reports progress, which can take 5 s on
		// VideoToolbox, so that the window below runs from here to d past the
		// overlap's end rather than ending that much short of it.
		lastBefore := lastPosition(t, r.Harness, r.video)
		joined := time.Now()
		stopped := watchNotStopped(t, r, overlapSegments*matrixSegment)
		stopProcess(second)
		left := time.Now()
		stopped = append(stopped, watchNotStopped(t, r, 3*matrixSegment)...)
		after := ParseMetrics(mustScrape(t, r.Harness))

		// The rig's own account first (AGENTS.md rule 14): the second sender
		// sent for the overlap.
		if log := processText(second); !strings.Contains(log, "frame=") {
			t.Fatalf("the second sender reported no progress across the overlap:\n%s", log)
		}
		if len(stopped) != 0 {
			t.Errorf("the channel was STOPPED at %d poll(s) during or after the overlap; the node log says:\n%s",
				len(stopped), failedLines(r.Harness))
		}
		for _, track := range r.tracks() {
			key := fmt.Sprintf(`open_origin_format_changes_total{channel="ladder",track=%q}`, track)
			if changed := after[key] - before[key]; changed != 0 {
				t.Errorf("track %s changed format %.0f time(s) across the overlap: the second sender reached it",
					track, changed)
			}
		}
		positions, _, err := mediaPositions(r.Harness, r.video)
		if err != nil {
			t.Fatalf("reading the video playlist after the overlap: %v", err)
		}
		// Every position from the overlap's start to d past its end, by the
		// grid's own count of them.
		span := int64((left.Sub(joined) + matrixSegment) / matrixSegment)
		var window []Position
		for _, position := range positions {
			if position.Number > lastBefore && position.Number <= lastBefore+span {
				window = append(window, position)
			}
		}
		if int64(len(window)) < span {
			t.Errorf("the video playlist lists %d positions past %d, want the %d the overlap and d after it span",
				len(window), lastBefore, span)
		}
		for _, position := range window {
			if position.Gap {
				t.Errorf("position %d is EXT-X-GAP: the first sender went off air during the overlap", position.Number)
			}
		}
		report, err := ProbeAvailability(t.Context(), r.public, window)
		requireCompleteAvailability(t, "the video positions across the overlap", window, report, err)

		dir := r.persistReport("interleaved-senders", map[string]any{
			"sender": sender, "overlap": left.Sub(joined).String(), "span": span, "stoppedPolls": len(stopped),
			"second": program(sender).String(),
		})
		t.Logf("a %s sender overlapped by %s for %s stayed on air: %d positions real; evidence in %s",
			sender, program(sender), left.Sub(joined).Round(time.Millisecond), len(window), dir)
		r.Close()
	}
}

// TestACleanSwapToAnotherMuxerOnAUDPInputCostsOnePosition is the other half: a
// UDP input whose sender stops while a muxer with other PIDs sends in its place
// is followed, at the cost of at most one EXT-X-GAP position, as before dev-737.
//
// One position because the demux follows the new program once the old PMT has
// been silent for MaxArrivalSilence (1 s, under d), and the new sender's media
// then opens a Configuration at its first IDR, which -g 50 puts within d.
//
// The ts-same-pmt-pid arm is dev-846's: the new muxer announces the cell's own PMT
// PID at the cell's own version 0 with other elementary PIDs, which a demux that
// read only the version took for a repeat and never followed.
func TestACleanSwapToAnotherMuxerOnAUDPInputCostsOnePosition(t *testing.T) {
	cell := cellShape{transport: "udp", framing: "ts"}
	runCell(t, "ts", cell, false, 1, cleanSwapArm(anotherProgram))
	runCell(t, "ts-same-pmt-pid", cell, false, 1, cleanSwapArm(samePMTPID(0)))
}

// cleanSwapArm is TestACleanSwapToAnotherMuxerOnAUDPInputCostsOnePosition's
// body, with the new muxer announcing program.
func cleanSwapArm(program func(sender string) interleavedProgram) func(t *testing.T, sender string) {
	return func(t *testing.T, sender string) {
		r := startMatrix(t, scenarioSpec{Transport: "udp", Framing: "ts"}, sender)
		r.declareOutageNoise()
		r.expectsTruncationDiscards(boundedByEvents, "the second muxer's first IDR can land inside the position the "+
			"first one left open, which is that re-anchor's cut")
		r.expectsReanchorDiscards(boundedByEvents, "the second muxer's media is a new Configuration, and its units ahead of its "+
			"first IDR have no Interval to be placed in (dev-645)")
		r.startFeed(defaultMatrixFeed())
		waitForLive(t, r.Harness, r.tracks()...)
		waitForPublishedHLSPlaylists(t, r.Harness)
		time.Sleep(flapWindow)

		// The second muxer is sending before the first stops, so the swap is the
		// node's and not the second encoder's start-up (5 s on VideoToolbox):
		// while both send, the first keeps the input, as the overlap lane shows.
		second := startInterleavedSender(t, r, program(sender))
		lastBefore := lastPosition(t, r.Harness, r.video)
		r.stopFeed()
		before := ParseMetrics(mustScrape(t, r.Harness))
		stopped := watchNotStopped(t, r, 4*matrixSegment)
		after := ParseMetrics(mustScrape(t, r.Harness))

		if log := processText(second); !strings.Contains(log, "frame=") {
			t.Fatalf("the second muxer reported no progress after the swap:\n%s", log)
		}
		if len(stopped) != 0 {
			t.Errorf("the channel was STOPPED at %d poll(s) after the swap; the node log says:\n%s",
				len(stopped), failedLines(r.Harness))
		}
		if realSegments(after, r.video) <= realSegments(before, r.video) {
			t.Errorf("the video produced no real segment in the %s after the swap", 4*matrixSegment)
		}
		positions, _, err := mediaPositions(r.Harness, r.video)
		if err != nil {
			t.Fatalf("reading the video playlist after the swap: %v", err)
		}
		var gaps []int64
		for _, position := range positions {
			if position.Number > lastBefore && position.Gap {
				gaps = append(gaps, position.Number)
			}
		}
		if len(gaps) > 1 {
			t.Errorf("the swap cost %d EXT-X-GAP positions %v, want at most one", len(gaps), gaps)
		}
		dir := r.persistReport("clean-swap", map[string]any{
			"sender": sender, "gaps": gaps, "second": program(sender).String(),
		})
		t.Logf("a %s sender swapped for %s cost %d GAP position(s); evidence in %s",
			sender, program(sender), len(gaps), dir)
		stopProcess(second)
		r.Close()
	}
}

// interleavedProgram is the PSI a second sender announces.
type interleavedProgram struct {
	pmtPID, startPID, version int
}

func (p interleavedProgram) String() string {
	return fmt.Sprintf("a muxer on PMT 0x%x version %d, elementary PIDs from 0x%x", p.pmtPID, p.version, p.startPID)
}

// anotherProgram is dev-737's second sender: a program no sender on the axis
// announces.
func anotherProgram(string) interleavedProgram {
	return interleavedProgram{pmtPID: interleavedPMTPID, startPID: interleavedStartPID}
}

// samePMTPID is dev-846's second sender at version: the cell's own PMT PID, read
// off the sender (GStreamer's mpegtsmux announces 0x20, ffmpeg and tsduck's
// ffmpeg-written feed 0x1000), with elementary PIDs none of them uses.
func samePMTPID(version int) func(sender string) interleavedProgram {
	return func(sender string) interleavedProgram {
		pmtPID := 0x1000
		if sender == "gstreamer" {
			pmtPID = 0x20
		}
		return interleavedProgram{pmtPID: pmtPID, startPID: samePMTStartPID, version: version}
	}
}

// startInterleavedSender starts the second sender on the arm's relay port and
// returns once it reports progress: ffmpeg announcing program at its coded size.
func startInterleavedSender(t *testing.T, r *matrixRun, program interleavedProgram) *Process {
	t.Helper()
	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", fmt.Sprintf("testsrc2=size=%s:rate=25", interleavedSize),
		"-f", "lavfi", "-i", "sine=frequency=500:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p"}
	args = append(args, r.videoEncoder()...)
	args = append(args, "-g", "50", "-c:a", "aac", "-b:a", "128k", "-ac", "1",
		"-f", "mpegts",
		"-mpegts_pmt_start_pid", fmt.Sprint(program.pmtPID), "-mpegts_start_pid", fmt.Sprint(program.startPID),
		"-tables_version", fmt.Sprint(program.version),
		fmt.Sprintf("udp://127.0.0.1:%d?pkt_size=1316", r.ports.RelayHi),
		"-progress", "pipe:1", "-nostats")
	second := startProcess(t, "second sender", "ffmpeg", args...)
	t.Cleanup(func() { stopProcess(second) })
	r.WaitFor(60*time.Second, "the second sender's progress", func() (bool, string, error) {
		log := processText(second)
		return strings.Contains(log, "frame="), log, nil
	})
	return second
}

// watchNotStopped polls the channel's STOPPED state once a second for span and
// returns the instants it read it set.
func watchNotStopped(t *testing.T, r *matrixRun, span time.Duration) []time.Time {
	t.Helper()
	var stopped []time.Time
	for end := time.Now().Add(span); time.Now().Before(end); time.Sleep(time.Second) {
		state, present, _, err := r.metric(`open_origin_channel_state{channel="ladder",state="STOPPED"}`)
		if err != nil {
			t.Fatalf("scraping channel_state: %v", err)
		}
		if present && state != 0 {
			stopped = append(stopped, time.Now())
		}
	}
	return stopped
}

// lastPosition is the last position the track's playlist lists now.
func lastPosition(t *testing.T, h *Harness, track string) int64 {
	t.Helper()
	positions, _, err := mediaPositions(h, track)
	if err != nil || len(positions) == 0 {
		t.Fatalf("reading the %s playlist: %d positions, %v", track, len(positions), err)
	}
	return positions[len(positions)-1].Number
}

// failedLines is the node's lifecycle failures, which name the defect.
func failedLines(h *Harness) string {
	var lines []string
	for _, line := range strings.Split(processText(h.node), "\n") {
		if strings.Contains(line, "detail=failed") || strings.Contains(line, `detail="failed`) {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}
