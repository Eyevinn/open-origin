//go:build live

package live

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/gortmplib"
	"github.com/bluenviron/gortmplib/pkg/codecs"
)

// The format-adoption lane for the Enhanced RTMP extended video path: what an
// **out-of-band announcement and nothing else** costs a running channel
// (m3-contribution AD-8, MEDIA-2, #187, #167, #164 criterion 6).
//
// It is the third adoption lane and it reads the same documents through the
// same sampler and the same assertions as the two over a transport stream. What
// differs is the door the change arrives by, and that is the whole point: every
// reading of the adoption chain in this repository before this lane was taken
// over a demuxed feed, where a parameter-set change is carried *in band* by
// construction — it is inside the access unit, and a producer that ignored
// every out-of-band announcement in existence would still have seen it.
//
// # Why the publisher is this file's and not ffmpeg's
//
// Measured while closing #167 and filed as #187: **ffmpeg's RTMP output writes
// the sequence header at connect and never re-announces it mid-stream.** A
// `ServerConn` probe fed by hack/tsfeed's own splice and relayed by `ffmpeg -c
// copy -f flv` carried 148 frames across the splice and exactly one sequence
// header on each path — one `VideoExSequenceStart` for HEVC, one legacy
// `VideoTypeConfig` for AVC. So an ffmpeg-driven lane here cannot exist: the
// announcement it would be built to observe is never written.
//
// And a lane built on one would have **passed anyway**, which is the trap this
// file is shaped to avoid. Of those 148 frames, 3 carried parameter sets inside
// the access unit under two distinct SPS hashes, because x265 repeats its
// headers at each IDR and the FLV muxer keeps them — so the in-band reading
// would have caught the change, the boundary would have appeared, and the lane
// would have reported that it had measured the extended sequence header while
// measuring the other carriage entirely. That is #172's defect in a different
// transport: a lane passing for a reason that is not the one it names.
//
// # What makes this lane the out-of-band path and not the in-band one
//
// The publisher below is the whole answer, and it is an answer by construction
// rather than by assertion. Every access unit it writes is **one coded-picture
// NAL** — an IDR_W_RADL at each GOP boundary and a TRAIL_R elsewhere — and it
// carries a parameter set in none of them. `ertmpAdoptionAccessUnit` counts any
// VPS, SPS or PPS it is ever asked to emit and the lane asserts that count is
// zero, so "there was no in-band copy" is evidence taken on the publisher's own
// side rather than an inference from the wire.
//
// The only carriage of the change is therefore `VideoExSequenceStart`, written
// mid-publish by a second `gortmplib.Writer` over the same connection — which
// is precisely what an OBS-class encoder that reconfigures sends. If this lane
// observes a boundary at all, the extended sequence header is the only thing
// that can have produced one; and reverting #167's `ertmpSequenceTap` makes it
// observe none, which is the mutation that proves it.
//
// # The change, and why a profile change rather than a resolution one
//
// Main to Main 10, at one frame size. The two triples are real captures —
// internal/demux/testdata's `capture-hevc.ts` and `capture-hevc-hdr10.ts`, both
// 640x360 — so the change alters the codec string and the bit depths and no
// picture dimension. Both are init-defining fields, so `describesTheSameInit`
// cannot absorb it; and a lane asserting the *size* would pass on a producer
// that had simply kept its opening epoch, which is the failure being tested
// for.

const (
	// ertmpAdoptionStep is the publisher's frame interval. 25 fps, and that is
	// this transport's arithmetic rather than a preference: Enhanced RTMP
	// counts in milliseconds, so 25 fps steps exactly 40 ms a frame and 1000/40
	// locks 25/1 on the exact path. rtmp.cue.tmpl's own comment is the longer
	// version.
	ertmpAdoptionStep = 40 * time.Millisecond

	// ertmpAdoptionGOP is the IDR cadence in frames — two seconds, which is
	// rtmp-adoption.cue.tmpl's segmentDuration, so a random-access point lands
	// on every grid position the template fixes.
	ertmpAdoptionGOP = 50

	// ertmpAdoptionFrames is how long the publish runs: past the splice, past
	// the retirement one window later, and a margin for the channel to have
	// gone live before the splice at all. adoptionFor() is the same arithmetic
	// for the spliced lanes; this is it in frames.
	ertmpAdoptionFrames = 2500
)

// ertmpAdoptionSpliceFrame is the frame the changed sets are announced before.
// It is adoptionSpliceAfter into the publish and a GOP boundary, so the new
// Configuration's first coded picture is a random-access point.
const ertmpAdoptionSpliceFrame = int(adoptionSpliceAfter / ertmpAdoptionStep)

// The two parameter-set triples, copied from internal/ingest's own eRTMP
// fixtures (ertmpfloor_test.go) with their provenance: capture-hevc.ts is Main
// and capture-hevc-hdr10.ts is Main 10, both 640x360. They are duplicated
// rather than exported because a test fixture crossing a package boundary would
// make one of the two packages' lanes depend on the other's, and the bytes are
// what both of them are about.
var (
	ertmpAdoptionVPS = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x94, 0x09,
	}
	ertmpAdoptionSPS = []byte{
		0x42, 0x01, 0x01, 0x01, 0x60, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x16,
		0x59, 0x59, 0x64, 0x93, 0x2B, 0xC0, 0x5A, 0x02, 0x00, 0x00, 0x03, 0x00,
		0x02, 0x00, 0x00, 0x03, 0x00, 0x32, 0x10,
	}
	ertmpAdoptionPPS = []byte{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40}

	ertmpAdoptionVPS10 = []byte{
		0x40, 0x01, 0x0C, 0x01, 0xFF, 0xFF, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00,
		0x90, 0x00, 0x00, 0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0x95, 0x98, 0x09,
	}
	ertmpAdoptionSPS10 = []byte{
		0x42, 0x01, 0x01, 0x02, 0x20, 0x00, 0x00, 0x03, 0x00, 0x90, 0x00, 0x00,
		0x03, 0x00, 0x00, 0x03, 0x00, 0x5D, 0xA0, 0x02, 0x80, 0x80, 0x2D, 0x13,
		0x65, 0x95, 0x9A, 0x49, 0x32, 0xBC, 0x05, 0xA8, 0x48, 0x80, 0x48, 0x20,
		0x00, 0x00, 0x03, 0x00, 0x20, 0x00, 0x00, 0x03, 0x03, 0x21,
	}
	ertmpAdoptionPPS10 = []byte{0x44, 0x01, 0xC1, 0x72, 0xB4, 0x62, 0x40}
)

// TestAnOutOfBandAnnouncementOverERTMPOpensExactlyOneBoundaryAndRetiresOneWindowLater
// is #164's criterion 6 read at the end of the chain, over the door it had only
// ever been read at the entrance of.
//
// The clause it discharges: a parameter-set change that alters an init-defining
// field opens exactly one Configuration, one init, one DASH Period and one
// EXT-X-DISCONTINUITY, announces the handover with a shortened
// @minimumUpdatePeriod, and retires its predecessor from both documents exactly
// one window later — **when the change arrives as an Enhanced RTMP out-of-band
// announcement and by no other carriage.**
func TestAnOutOfBandAnnouncementOverERTMPOpensExactlyOneBoundaryAndRetiresOneWindowLater(t *testing.T) {
	h := newHarness(t, "rtmp-adoption")
	// The lane ends when the publisher's run elapses, which is the ordinary way
	// down the spliced lanes take when their feeder's plan does.
	h.expectsWarning("input lost", "the lane ends by letting the publisher's run elapse")
	h.expectsWarning("channel has been on filler", "the lane ends by letting the publisher's run elapse")
	// Once per Configuration this lane opens, and it is a property of the
	// fixture rather than of the lane: both triples carry the PPS
	// 4401c172b46240, which is x265's at defaults, and it sets
	// weighted_pred_flag — so hi265 v0.5.0 can code no P-skip against it and
	// this channel is DEGRADED on input loss rather than filled
	// (docs/internal/archive/m3-codecs-hdr-verification.md, hevc_live_test.go's
	// assertTheFeedIsFillable). Nothing this lane measures is about filler, and
	// swapping the captures for a doctored PPS would trade a real capture for a
	// property the lane does not read.
	h.expectsWarning("slate: no filler for this track",
		"both captures' PPS sets weighted_pred_flag, which hi265 cannot code a P-skip against")

	publisher := startERTMPAdoptionPublish(t, h)
	waitForAdoptionLiveOn(t, h, "v1080")

	monitor := startAdoptionMonitor(t, h)

	// The publisher's own instant is the lane's zero, which is the one thing
	// this door gives that a feeder's log line cannot: the announcement is
	// written by this process, so the zero is the write rather than a line
	// about it.
	var announcedAt time.Time
	h.WaitFor(adoptionSpliceAfter+30*time.Second, "the publisher to announce the changed parameter sets",
		func() (bool, string, error) {
			at, ok := publisher.announced()
			announcedAt = at
			return ok, publisher.progress(), publisher.err()
		})
	t.Logf("the publisher announced the Main 10 sets out of band at %s (frame %d)",
		announcedAt.Format(time.RFC3339Nano), ertmpAdoptionSpliceFrame)

	settle := adoptionSettle()
	h.WaitFor(settle+30*time.Second, "one window past the announcement", func() (bool, string, error) {
		return time.Since(announcedAt) >= settle, fmt.Sprintf("%s of %s", time.Since(announcedAt), settle),
			publisher.err()
	})

	evidence := monitor.stop()
	dir := h.persistReport("adoption-rtmp", evidence)
	t.Logf("eRTMP adoption lane evidence in %s (%d samples)", dir, len(evidence.Samples))

	want := adoptionExpectation{
		newConfigurations: 1,
		newDiscontinuity:  true,
		newPeriod:         true,
		shortenedCadence:  true,
		retirement:        true,
		adoptedAdoptions:  1,
		sampleEntry:       "hvc1",
	}
	assertAdoptionReading(t, h, "rtmp-adoption", want, evidence)
	assertSampleEntry(t, h, "rtmp-adoption", want, evidence)

	// **The proof that this lane measured the out-of-band path.** The publisher
	// counts every parameter set it was ever asked to put inside an access
	// unit, and the count is zero by construction — so the boundary the
	// assertions above just read cannot have come from an in-band copy, because
	// there was none on the wire. Without this the lane would be the #187 trap
	// itself: an adoption chain observed, and the wrong door credited for it.
	if inband := publisher.inbandParamSets(); inband != 0 {
		t.Errorf("the publisher put %d parameter sets inside access units; this lane's whole"+
			" claim is that the announcement is out of band and nothing else (#187)", inband)
	}
	t.Logf("the publisher wrote %d access units and %d parameter sets in band",
		publisher.frames(), publisher.inbandParamSets())
	h.Close()
}

// ertmpAdoptionPublish is the lane's publisher: gortmplib's client, one hvc1
// track, real-time paced, announcing out of band and nowhere else.
type ertmpAdoptionPublish struct {
	mu          sync.Mutex
	at          time.Time
	written     int
	inband      int
	failure     error
	announcedOK bool
}

func (p *ertmpAdoptionPublish) announced() (time.Time, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.at, p.announcedOK
}

func (p *ertmpAdoptionPublish) frames() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.written
}

func (p *ertmpAdoptionPublish) inbandParamSets() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.inband
}

// err is the publisher's own failure, surfaced through every WaitFor predicate
// so that a lane whose publisher died reports *that* rather than timing out on
// a document that stopped moving for a reason it never names.
func (p *ertmpAdoptionPublish) err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failure
}

func (p *ertmpAdoptionPublish) progress() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return fmt.Sprintf("%d of %d access units written, announcement=%v",
		p.written, ertmpAdoptionFrames, p.announcedOK)
}

// startERTMPAdoptionPublish publishes to the node's own RTMP door once the node
// has said which address it took, and returns at once — the publish runs for
// ertmpAdoptionFrames and the lane reads its progress.
//
// The wait on the node's log line is startRTMPFeed's, for its reason: the node
// is the side that binds here, so there is nothing to publish to until it is
// up, and its own line is a stronger readiness signal than the two seconds an
// operator at a terminal would give it.
func startERTMPAdoptionPublish(t *testing.T, h *Harness) *ertmpAdoptionPublish {
	t.Helper()

	h.WaitFor(15*time.Second, "the node's rtmp door to name the address it bound",
		func() (bool, string, error) {
			log := processText(h.node)
			return strings.Contains(log, fmt.Sprintf("rtmp=127.0.0.1:%d", h.ports.RTMP)), log, nil
		})

	target, err := url.Parse(fmt.Sprintf("rtmp://127.0.0.1:%d/%s#%s",
		h.ports.RTMP, rtmpLaneApp, rtmpLaneStreamKey))
	if err != nil {
		t.Fatalf("building the publish URL: %v", err)
	}

	publish := &ertmpAdoptionPublish{}
	stop := make(chan struct{})
	done := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		<-done
	})
	go func() {
		defer close(done)
		if err := publish.run(t.Context(), target, stop); err != nil {
			publish.mu.Lock()
			publish.failure = err
			publish.mu.Unlock()
		}
	}()
	return publish
}

func (p *ertmpAdoptionPublish) run(ctx context.Context, target *url.URL, stop <-chan struct{}) error {
	client := &gortmplib.Client{URL: target, Publish: true}
	dial, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := client.Initialize(dial); err != nil {
		return fmt.Errorf("publishing to the door: %w", err)
	}
	defer client.Close()

	track := &gortmplib.Track{Codec: &codecs.H265{
		VPS: ertmpAdoptionVPS, SPS: ertmpAdoptionSPS, PPS: ertmpAdoptionPPS,
	}}
	writer := &gortmplib.Writer{Conn: client, Tracks: []*gortmplib.Track{track}}
	if err := writer.Initialize(); err != nil {
		return fmt.Errorf("announcing the opening parameter sets: %w", err)
	}

	begin := time.Now()
	for frame := 0; frame < ertmpAdoptionFrames; frame++ {
		select {
		case <-stop:
			return nil
		case <-ctx.Done():
			return nil
		default:
		}
		at := time.Duration(frame) * ertmpAdoptionStep

		// The announcement, and the only carriage this lane's change has.
		// gortmplib's Writer has no "re-announce" call, so an announcement is a
		// second Writer over the same connection — which is exactly what an
		// encoder that reconfigures sends: one more VideoExSequenceStart on a
		// publish already in flight.
		if frame == ertmpAdoptionSpliceFrame {
			track = &gortmplib.Track{Codec: &codecs.H265{
				VPS: ertmpAdoptionVPS10, SPS: ertmpAdoptionSPS10, PPS: ertmpAdoptionPPS10,
			}}
			writer = &gortmplib.Writer{Conn: client, Tracks: []*gortmplib.Track{track}}
			if err := writer.Initialize(); err != nil {
				return fmt.Errorf("announcing the changed parameter sets: %w", err)
			}
			p.mu.Lock()
			p.at, p.announcedOK = time.Now(), true
			p.mu.Unlock()
		}

		// Paced to the wall clock, because everything this lane reads is a
		// document at an instant: a publisher writing as fast as it can would
		// deliver the whole run before the first manifest refresh.
		if wait := time.Until(begin.Add(at)); wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-stop:
				timer.Stop()
				return nil
			case <-ctx.Done():
				timer.Stop()
				return nil
			}
		}

		au := p.accessUnit(frame)
		if err := writer.WriteH265(track, at, at, au); err != nil {
			// A write that fails after the lane has taken its readings is the
			// harness tearing the node down, which is the ordinary way out.
			return fmt.Errorf("writing access unit %d: %w", frame, err)
		}
		p.mu.Lock()
		p.written++
		p.mu.Unlock()
	}
	return nil
}

// accessUnit is one coded picture and nothing else: IDR_W_RADL at a GOP
// boundary, TRAIL_R elsewhere.
//
// It counts any parameter set it emits, which is this lane's in-band control.
// The count is zero by construction and stays zero unless somebody adds a NAL
// here — at which point the lane stops being about the out-of-band door and
// says so, rather than passing for the other carriage's reason (#187).
func (p *ertmpAdoptionPublish) accessUnit(frame int) [][]byte {
	nal := ertmpAdoptionNAL(0x02, byte(frame)) // TRAIL_R
	if frame%ertmpAdoptionGOP == 0 {
		nal = ertmpAdoptionNAL(0x26, byte(frame)) // IDR_W_RADL
	}
	au := [][]byte{nal}
	for _, unit := range au {
		switch (unit[0] >> 1) & 0x3F {
		case 32, 33, 34: // VPS_NUT, SPS_NUT, PPS_NUT
			p.mu.Lock()
			p.inband++
			p.mu.Unlock()
		}
	}
	return au
}

// ertmpAdoptionNAL is one HEVC NAL unit: the two-byte header the type names,
// and a payload no decoder is asked to make sense of. What is packaged from
// these bytes is their length and their type, which is all the grid, the
// segment boundaries and the parameter-set door read.
func ertmpAdoptionNAL(header byte, fill byte) []byte {
	unit := make([]byte, 26)
	unit[0], unit[1] = header, 0x01
	for i := 2; i < len(unit); i++ {
		unit[i] = fill
	}
	return unit
}
