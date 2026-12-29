package ingest

import (
	"testing"

	"github.com/Eyevinn/open-origin/internal/timing"
)

// Every transport this build reads is MPEG-2 transport stream, so every one of
// them counts in 90 kHz — and the point of asserting it is what happens to the
// ones that are not. An unimplemented transport reports zero rather than the
// 90 kHz default, because a caller that could not tell "unknown" from "the
// usual" would count an Enhanced RTMP input's milliseconds as 90 kHz ticks.
func TestATransportStreamInputCountsItsTimestampsAt90kHz(t *testing.T) {
	for _, transport := range []string{TransportUDP, TransportRTP, TransportSRT} {
		if got := SourceTimescale(transport); got != timing.MPEG2TSTimescale {
			t.Errorf("SourceTimescale(%q) = %d, want %d", transport, got, timing.MPEG2TSTimescale)
		}
	}
	// CMAF-Ingest reports the same 90 kHz and for a different reason: it is not
	// a transport stream, it is a receiver that *converts* into 90 kHz because
	// the stage holds one inbound timescale for a channel whose CMAF tracks
	// declare two (see cmafread.go's deliveredTimescale).
	if got := SourceTimescale(TransportCMAFIngest); got != deliveredTimescale {
		t.Errorf("SourceTimescale(%q) = %d, want the timescale the receiver delivers in, %d",
			TransportCMAFIngest, got, deliveredTimescale)
	}
	// Zero is still reachable and still means unknown: the one thing that must
	// never reach the stage as "the usual" is a transport nothing reads.
	if got := SourceTimescale("carrier-pigeon"); got != 0 {
		t.Errorf("SourceTimescale of a transport with no reader = %d, want 0 for unknown", got)
	}
}

// An Enhanced RTMP input counts in milliseconds, and 1000 is the one value that
// works for both of its tracks: the stage holds a single SourceTimescale for the
// whole channel, so converting video to 240000 and audio to 48000 on the way in
// would give one stage two of them. 1000 divides both of TIME-2's timescales
// exactly — ×240 and ×48 — so every later conversion is integer.
//
// The frame rate is what makes it concrete rather than arithmetic nobody
// checked: at 1000 ticks a second a 25 fps publisher steps 40 ticks a frame, and
// 1000/40 reduces to exactly 25/1. That is the lock RateFromStep produces, and
// it is why the eRTMP lane runs at 25 fps and not at 29.97 — at 1000 ticks a
// second a 30000/1001 publisher's steps alternate 33 and 34 ms, so observeRate's
// two-consecutive-equal-steps rule is structurally never satisfied. The tolerant
// fit that does reach such a feed is dev-160's and the 29.97 fps assertion over
// this door is dev-164's; neither is claimed here.
func TestAnEnhancedRTMPInputCountsInMillisecondsAndLocks25fpsExactly(t *testing.T) {
	if got := SourceTimescale(TransportERTMP); got != ERTMPTimescale {
		t.Fatalf("SourceTimescale(%q) = %d, want %d", TransportERTMP, got, ERTMPTimescale)
	}
	if ERTMPTimescale != 1000 {
		t.Fatalf("the eRTMP timescale is %d, want 1000 milliseconds", ERTMPTimescale)
	}

	// Exact in both directions, which is the whole reason 1000 was chosen.
	for _, want := range []struct {
		to    int64
		ratio int64
	}{
		{to: timing.VideoTimescale, ratio: 240},
		{to: timing.AudioTimescale, ratio: 48},
	} {
		if want.to%ERTMPTimescale != 0 {
			t.Errorf("%d does not divide %d exactly", ERTMPTimescale, want.to)
		}
		if got := want.to / ERTMPTimescale; got != want.ratio {
			t.Errorf("%d/%d = %d, want %d", want.to, ERTMPTimescale, got, want.ratio)
		}
	}

	rate, err := timing.RateFromStep(ERTMPTimescale, 40)
	if err != nil {
		t.Fatalf("RateFromStep(%d, 40): %v", ERTMPTimescale, err)
	}
	if rate.Num != 25 || rate.Den != 1 {
		t.Fatalf("a 40 ms step at %d ticks a second locks %d/%d, want exactly 25/1",
			ERTMPTimescale, rate.Num, rate.Den)
	}
}

// The spec carries the timescale so that the one construction site fills it and
// every reader downstream takes it off the input rather than deriving it again.
// The three TS framings are the 33-bit ones and nothing else is, whatever
// timescale it reports: CMAF-Ingest and hls-pull share their 90 kHz.
func TestOnlyATransportStreamFramingCarriesThirtyThreeBitTimestamps(t *testing.T) {
	for transport, want := range map[string]bool{
		TransportUDP: true, TransportRTP: true, TransportSRT: true,
		TransportCMAFIngest: false, TransportHLSPull: false, TransportERTMP: false, "carrier-pigeon": false,
	} {
		if got := TSFramed(transport); got != want {
			t.Errorf("TSFramed(%q) = %t, want %t", transport, got, want)
		}
	}
}

func TestAnInputSpecCarriesTheTimescaleItsTransportCountsIn(t *testing.T) {
	spec := InputSpec{Name: "hi", Address: Address{Transport: TransportUDP}}
	spec.Timescale = SourceTimescale(spec.Address.Transport)
	if spec.Timescale != timing.MPEG2TSTimescale {
		t.Fatalf("spec timescale = %d, want %d", spec.Timescale, timing.MPEG2TSTimescale)
	}
}
