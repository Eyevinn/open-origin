//go:build live

package live

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// This file is dev-373's lane: dev-371's declared channel joined by the same
// libx264, over the two doors whose samples carry no parameter sets.
//
// libx264 -preset ultrafast at 640x360 describes the same init as the declared
// generator, so its epoch used to be absorbed and the init kept hi264's SPS.
// Over UDP that is harmless, because libx264's SPS rides in every IDR and a
// decoder takes it from there (dev-371's lane). Over eRTMP it rides only in the FLV
// sequence header, and with an avc1 sample entry over CMAF-Ingest only in the
// avcC, so a decoder had nothing but the init's SPS, pic_order_cnt_type 0, for
// frames coded with type 2. Measured before the fix: `absorbed` = 1, one
// Configuration, and every one of the encoder's positions decoded 2 to 4 of its
// 50 frames with dev-371's signatures — 10 of 10 over eRTMP and 12 of 12 over
// CMAF-Ingest (measured for dev-373).
//
// Now such a join is adopted: one Configuration boundary, and an init holding
// the encoder's own sets. What this lane reads is the served bytes of the
// encoder's positions through ffmpeg's decoder, from the init a player loads,
// which is the reading that failed; the boundary is asserted after it.

// TestAnEncoderWhoseSamplesCarryNoSetsDecodesFromItsOwnInit is dev-373.
func TestAnEncoderWhoseSamplesCarryNoSetsDecodesFromItsOwnInit(t *testing.T) {
	t.Parallel()
	for _, door := range []struct {
		name, template, video, audio string
	}{
		{"ertmp", "rtmp-declared", "v720", "a-main"},
		{"cmaf-ingest", "cmaf-ingest-declared", "stream0", "stream1"},
	} {
		t.Run(door.name, func(t *testing.T) {
			t.Parallel()
			h := newHarnessWith(t, door.template, feedChoice{videoEncoder: encoderX264, coldStart: true})
			// Bounded and not required on eRTMP, for the cold-start lane's
			// reason: whether the join binds in a position the fill wrote is
			// a phase its rows do not record (dev-933).
			adoption := requiredAtEvents
			if door.name == "ertmp" {
				adoption = boundedByEvents
			}
			h.expectsFillerReturnDiscards(adoption, "the channel starts on slate, and the encoder that joins it arrives into positions the "+
				"fill already wrote: 144 units in the run that first counted it")
			tracks := []string{door.video, door.audio}
			// The lane ends by closing the harness under a publishing encoder.
			h.expectsWarning("the input went away", "the lane ends with the encoder still publishing")

			waitForFillerState(t, h)
			waitForFilledSegments(t, h, tracks...)

			h.startSetlessFeed(door.name)
			waitForLive(t, h, tracks...)
			// Three positions of the encoder's own media, watched rather than
			// slept through.
			if live := observeAcrossSpan(t, h, 3*2*time.Second, tracks...); live.gaps != 0 {
				t.Errorf("%d of %d polls read an EXT-X-GAP with libx264 live: %s",
					live.gaps, live.polls, live.gappedTracks())
			}

			positions, playlist, err := mediaPositions(h, door.video)
			if err != nil {
				t.Fatalf("reading the %s playlist: %v\n%s", door.video, err, playlist)
			}
			if len(positions) < 3 {
				t.Fatalf("the %s playlist lists %d positions, want at least 3:\n%s", door.video, len(positions), playlist)
			}
			for _, position := range positions[len(positions)-3:] {
				if complaint := decodeServed(t, h, "ffmpeg", position); complaint != "" {
					t.Errorf("ffmpeg decoding the encoder's position %d from its init (%s) complained — its "+
						"frames were decoded against parameter sets they were not coded for (dev-373):\n%s",
						position.Number, position.Init, firstLines(complaint, 12))
					continue
				}
				t.Logf("position %d decoded cleanly from %s", position.Number, position.Init)
			}

			adopted := fmt.Sprintf(`open_origin_format_adoptions_total{channel="ladder",outcome="adopted",track=%q}`,
				door.video)
			if value, present, body, err := h.metric(adopted); err != nil || !present || value != 1 {
				t.Errorf("%s = %v (present=%t, err=%v), want 1: the join opened no boundary of its own\n%s",
					adopted, value, present, err, body)
			}
			if opened := recordsOfType(timelineRecords(t, h), "configuration.opened"); len(opened) != 2 {
				t.Errorf("%d Configurations opened, want the declared one and the encoder's (dev-373)", len(opened))
			}

			dir := h.persistReport("absorbed-out-of-band-"+door.name, map[string]any{"positions": len(positions)})
			t.Logf("declared channel → libx264 over %s; evidence in %s", door.name, dir)
			h.Close()
		})
	}
}

// startSetlessFeed publishes libx264 at the declared size and rate, with mono
// audio, through the door the scenario binds: FLV over RTMP, or ffmpeg's dash
// muxer posting avc1 CMAF over HTTP. Neither writes a parameter set into a
// sample, which is the lane's whole subject.
func (h *Harness) startSetlessFeed(door string) {
	h.t.Helper()

	marker, url := fmt.Sprintf("rtmp=127.0.0.1:%d", h.ports.RTMP), h.rtmpURL()
	if door == "cmaf-ingest" {
		marker, url = fmt.Sprintf("cmafIngest=127.0.0.1:%d", h.ports.CMAFIngest), h.cmafIngestURL()+"/manifest.mpd"
	}
	h.WaitFor(15*time.Second, "the node's "+door+" door to name the address it bound", func() (bool, string, error) {
		log := processText(h.node)
		return strings.Contains(log, marker), log, nil
	})

	args := []string{"-hide_banner", "-loglevel", "error", "-re",
		"-f", "lavfi", "-i", "testsrc2=size=" + declaredRestartSize + ":rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-map", "0:v", "-map", "1:a", "-pix_fmt", "yuv420p"}
	args = append(args, h.videoEncoder()...)
	args = append(args, "-c:a", "aac", "-b:a", "96k", "-ac", "1")
	if door == "cmaf-ingest" {
		args = append(args, "-f", "dash", "-seg_duration", "2", "-use_template", "1", "-use_timeline", "0",
			"-method", "POST", "-streaming", "1", "-http_persistent", "1",
			"-init_seg_name", "stream$RepresentationID$/init.cmf",
			"-media_seg_name", "stream$RepresentationID$/$Number%04d$.cmf")
	} else {
		args = append(args, "-f", "flv")
	}
	h.feed = startProcess(h.t, "ffmpeg "+door+" publish", "ffmpeg", append(args, url, "-progress", "pipe:1", "-nostats")...)
	h.WaitFor(30*time.Second, door+" feed progress", func() (bool, string, error) {
		log := processText(h.feed)
		return strings.Contains(log, "frame="), log, nil
	})
}

// firstLines keeps a decoder's complaint readable: it repeats itself hundreds of
// times per position.
func firstLines(text string, n int) string {
	lines := strings.Split(text, "\n")
	if len(lines) <= n {
		return text
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n… %d more lines", len(lines)-n)
}
