package ingest

import (
	"log/slog"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib/pkg/codecs"
	"github.com/bluenviron/gortmplib/pkg/message"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// TestAnUnreadableAnnouncementMidPublishIsADropOnTheBranchesEdge is the eRTMP
// branch's four Reporter.Dropped calls, each driven by the one thing that
// reaches it (onAC3's one call twice, so five rows): a sequence header, an AAC
// config or an AC-3 syncframe this door cannot read, arriving mid-publish where
// the door's refusal is no longer available. The
// announcement is dropped so the channel stays on air under the init it already
// has, and the drop is the only trace of it on the SLI — the log line beside it
// is said once per branch. No committed fixture sends an unreadable in-band
// header, and the M3 close-out audit's probe A4 removed the first of these calls
// with every test green.
//
// A recording Reporter, the one srt_test.go's gap test reads, behind a branch
// built the way Composite builds one, so the edge label is the one the channel
// hands down and not a literal this test chose.
func TestAnUnreadableAnnouncementMidPublishIsADropOnTheBranchesEdge(t *testing.T) {
	for name, announce := range map[string]func(*ertmpProducer){
		// A legacy FLV sequence header is an access unit of parameter sets: this
		// one's SPS is a plausible NAL of type 7 that no reader can size a
		// picture from (the fourth fuzz seed).
		"an in-band AVC sequence header whose SPS cannot be read": func(p *ertmpProducer) {
			p.onVideo(0, 0, [][]byte{{0x67, 0x00, 0x00}, ertmpTestPPS})
		},
		// An Enhanced RTMP sequence start for a codec this track was not bound
		// with, which is a Configuration this door cannot mint.
		"an extended sequence start that cannot be read": func(p *ertmpProducer) {
			p.onSequenceStart(&message.VideoExSequenceStart{FourCC: message.FourCCHEVC})
		},
		// The first AC-3 syncframe is where the audio epoch's dac3 is read from,
		// and three bytes carry no sync information to read it out of.
		"a first AC-3 syncframe that cannot be read": func(p *ertmpProducer) {
			p.onAC3(0, []byte{0x0b, 0x77, 0x00})
		},
		// Mid-publish, with an epoch in force, the same frame is dropped too.
		"an AC-3 syncframe that cannot be read after a readable one": func(p *ertmpProducer) {
			frame := make([]byte, 768)
			copy(frame, []byte{0x0B, 0x77, 0x00, 0x00, 0x14, 0x40, 0x40})
			p.onAC3(0, frame)
			p.queue, p.pendingAudio = nil, nil
			p.onAC3(0, []byte{0x0b, 0x77, 0x00})
		},
		"an AAC config that cannot be read": func(p *ertmpProducer) {
			p.audioEpoch, _ = ertmpAACEpoch(&codecs.MPEG4Audio{Config: ertmpTestASC()})
			p.onAudioConfig(nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			counting := &countingReport{}
			b := newBranch(CompositeOptions{
				Channel: "one", Clock: timing.NewScriptedClock(epoch), Heartbeat: time.Hour,
				Report: counting, Edge: "ingest-demux",
			}, InputSpec{
				Name:    "main",
				Address: Address{Transport: TransportERTMP, App: "live"},
				Tracks: []demux.TrackBinding{
					{ID: videoTrack, Kind: demux.KindVideo},
					{ID: audioTrack, Kind: demux.KindAudio},
				},
			}, slog.New(slog.DiscardHandler), dialERTMP)
			producer := &ertmpProducer{
				branch: b, clock: b.options.Clock,
				video: videoTrack, audio: audioTrack, videoCodec: api.CodecAVC,
			}

			announce(producer)

			if got := counting.dropped["ingest-demux"]; got != 1 {
				t.Errorf("the branch reported %d dropped units on its edge, want the 1 announcement it dropped "+
					"(everything reported: %v)", got, counting.dropped)
			}
			if len(producer.queue) != 0 || producer.pendingVideo != nil || producer.pendingAudio != nil {
				t.Errorf("the unreadable announcement left %d queued units and pending epochs %v/%v; "+
					"a dropped announcement opens nothing", len(producer.queue), producer.pendingVideo, producer.pendingAudio)
			}
		})
	}
}
