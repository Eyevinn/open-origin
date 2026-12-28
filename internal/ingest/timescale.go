package ingest

import (
	"time"

	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The timescale an input's timestamps arrive counted in — a static property of
// the transport, not of the stream.
//
// timing.StageOptions.SourceTimescale has existed since M1 and nothing has ever
// set it, because every transport this build reads is MPEG-2 transport stream on
// a 90 kHz clock and 90 kHz is the field's own default. That stops being true the
// moment a non-TS producer lands: Enhanced RTMP counts in milliseconds, and
// CMAF-Ingest counts in whatever its init mdhd declares. So the value is plumbed
// here, once, statically, while every answer is still the default one and the
// plumbing can be proved to change nothing.
//
// It is per *transport* rather than per stream because the stage holds one value
// for the whole channel, which is what makes a channel whose inputs disagree a
// load-time refusal rather than a runtime surprise (internal/config's
// checkTimescales). A timescale learned from the wire — CMAF-Ingest's — is a
// different problem on top of this one, either late-bound before the first unit
// or rescaled, and it is not this function's.

// SourceTimescale is the timescale a transport's timestamps are counted in, or
// zero for a transport this build has no reader for.
//
// Zero is "unknown" and not "default": a caller that cannot tell the two apart
// would silently count an eRTMP input's milliseconds as 90 kHz ticks, which is
// the one failure the plumbing exists to prevent. The loader refuses an
// unimplemented transport long before it reaches here, so zero is reachable only
// from a test or from a caller that skipped validation.
func SourceTimescale(transport string) int64 {
	switch transport {
	case TransportUDP, TransportRTP, TransportSRT:
		// All three are MPEG-2 transport stream. RTP's own 90 kHz timestamp is
		// not this number by coincidence — it is the same clock — but it is also
		// not what this reports: what a branch hands the stage is the PTS the
		// demuxer read out of the PES, and the RTP header's timestamp is carried
		// and never used as media time (TIME-8). SRT is the same statement once
		// more: TSBPD holds a packet against its own timestamp to deliver it in
		// order, and what reaches the stage is still the PES's PTS.
		return timing.MPEG2TSTimescale
	case TransportCMAFIngest, TransportHLSPull:
		// hls-pull is the door's decode path, so the door's delivered timescale
		// (ADR-0015: one box reader). CMAF-Ingest learns each track's timescale
		// from its own init segment's mdhd, and the tracks of one input do not
		// agree: ffmpeg's dash muxer over this repository's own capture declares
		// 90000 on the video track and 48000 on the audio one. The stage holds one value for the whole
		// channel, so *some* track has to be converted whatever is decided —
		// and 90 kHz is the value that makes the conversion the identity for
		// the video track, which is the one the anchor is taken from and the
		// one #159's tfdt/d is computed on. The whole argument, with the
		// arithmetic and what it costs a 44.1 kHz track, is in cmafread.go's
		// header beside deliveredTimescale.
		return timing.MPEG2TSTimescale
	case TransportERTMP:
		// Enhanced RTMP counts in milliseconds and the stage holds one value
		// for the whole channel, so the producer keeps them rather than
		// converting video to 240000 and audio to 48000 on the way in — which
		// would give one stage two source timescales. 1000 divides both of
		// TIME-2's timescales exactly (×240 and ×48), so every later
		// conversion is integer (see ertmp.go's header).
		return ERTMPTimescale
	default:
		return 0
	}
}

// TSFramed is whether a transport carries MPEG-2 transport stream, whose PTS and
// DTS are 33 bits and so wrap at 2^33 (DEMUX-4). CMAF-Ingest and hls-pull report
// the same 90 kHz timescale above with a 64-bit tfdt that does not wrap, which is
// why the stage's unwrap is decided by this and not by the timescale (DS2, #1954).
func TSFramed(transport string) bool {
	return transport == TransportUDP || transport == TransportRTP || transport == TransportSRT
}

// UnitEnd is where a pulled unit's media ends on the wall clock: its decode time
// plus its duration, on the epoch the hls-program-date-time anchor shifts every
// pulled tfdt onto, in the timescale an hls-pull input delivers in.
func UnitEnd(unit api.MediaUnit) time.Time {
	end := unit.DTS + unit.Duration
	return time.Unix(end/deliveredTimescale, (end%deliveredTimescale)*int64(time.Second)/deliveredTimescale)
}
