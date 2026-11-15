package ingest

import (
	"strings"
	"testing"
	"time"

	"github.com/Eyevinn/mp4ff/mp4"
)

// audioSamples is n sync samples of each ticks, the first first ticks longer.
func audioSamples(n int, each, first uint32) []mp4.Sample {
	samples := make([]mp4.Sample, n)
	for i := range samples {
		samples[i] = mp4.Sample{Flags: syncSample, Dur: each}
	}
	samples[0].Dur += first
	return samples
}

// pulledAudio delivers body as media sequence n under base + n seconds printed
// to the millisecond, and returns the DTS of the units it offered.
func (p *pdtSession) pulledAudio(n int64, body []byte) []int64 {
	p.t.Helper()
	p.f.deliver(body, pulled{sequence: uint64(n), pdt: p.base.Add(time.Duration(n) * time.Second), pdtDigits: 3},
		time.Now().Add(time.Hour))
	var offered []int64
	for len(p.f.s.units) > 0 {
		offered = append(offered, (<-p.f.s.units).DTS)
	}
	return offered
}

// TestTheFragmentsAfterASegmentsFirstKeepTheirTfdtSpacing is ADR-0015's
// placement inside a segment (#1336, the coverage audit's gap 6): a segment of
// two fragments is placed by its first, and the second is moved by the same
// offset, so its units follow the first's at their tfdt spacing rather than
// being placed on the segment's PDT again. It is audio's: the door refuses a
// video fragment boundary off the channel's grid, so a video segment of d
// holds one fragment.
func TestTheFragmentsAfterASegmentsFirstKeepTheirTfdtSpacing(t *testing.T) {
	p := newPDTSession(t)
	p.audio(48000)
	for n := range int64(3) {
		tfdt := uint64(n) * 48000
		body := append(testFragment(t, uint32(2*n+1), tfdt, audioSamples(24, 1000, 0), 8),
			testFragment(t, uint32(2*n+2), tfdt+24000, audioSamples(24, 1000, 0), 8)...)
		offered := p.pulledAudio(n, body)
		if len(offered) != 48 || offered[0] != p.at(n, 0) {
			t.Fatalf("segment %d of two fragments offered %d units from %v, want 48 from %d",
				n, len(offered), offered, p.at(n, 0))
		}
		for i := 1; i < len(offered); i++ {
			if offered[i]-offered[i-1] != 1875 { // 1000 ticks of 48 kHz in delivered ticks
				t.Errorf("segment %d's unit %d is %d ticks after the one before it, want its tfdt spacing of 1875",
					n, i, offered[i]-offered[i-1])
			}
		}
	}
	if len(p.refusals.byWho) != 0 {
		t.Errorf("segments of two fragments were refused: %v", p.refusals.byWho)
	}
}

// TestAudioWhosePDTIsPrintedEarlyDropsTheOneUnitItRepeats is ADR-0015's O1
// (#1336, the coverage audit's gap 11): a 44.1 kHz audio segment of 44118
// ticks ends 0.4 ms past the next one's PDT printed to the millisecond, so the
// next segment, placed at its own PDT, begins 0.4 ms inside media the track
// already offered. Its first unit is the repeat: dropped, counted on the
// hls-pull edge and told as one, and the other 47 are offered.
func TestAudioWhosePDTIsPrintedEarlyDropsTheOneUnitItRepeats(t *testing.T) {
	p := newPDTSession(t)
	p.audio(44100)
	if got := p.pulledAudio(0, testFragment(t, 1, 0, audioSamples(48, 919, 6), 8)); len(got) != 48 {
		t.Fatalf("the first segment, 44118 ticks, offered %d units, want 48", len(got))
	}
	if got := p.pulledAudio(1, testFragment(t, 2, 44118, audioSamples(48, 918, 36), 8)); len(got) != 47 {
		t.Errorf("the segment 0.4 ms inside offered media offered %d units, want 47", len(got))
	}
	p.reporter.mu.Lock()
	dropped := p.reporter.drops[HLSPullEdge]
	p.reporter.mu.Unlock()
	if dropped != 1 {
		t.Errorf("the hls-pull edge counted %d dropped units, want the one repeat", dropped)
	}
	if !strings.Contains(p.logged.String(), "repeats media") {
		t.Errorf("the repeat was not told; the log holds:\n%s", p.logged)
	}
	if len(p.refusals.byWho) != 0 {
		t.Errorf("the audio was refused: %v", p.refusals.byWho)
	}
}
