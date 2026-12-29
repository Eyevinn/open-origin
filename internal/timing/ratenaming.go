package timing

import "github.com/Eyevinn/open-origin/pkg/api"

// aacFrameSamples is an AAC frame's length in samples (ISO/IEC 14496-3), the
// audio TIME-2 keeps at AudioTimescale: 21.3 ms, so 1.56 frames to a 29.97 fps
// picture and 1.96 to a 23.976 one.
const aacFrameSamples = 1024

// ac3FrameSamples is an AC-3 frame's length in samples (ATSC A/52): 32 ms at
// 48 kHz, so 1.30 frames to a 23.976 fps picture.
const ac3FrameSamples = 1536

// audioFrameLCM is the least length both audio frames divide, so heldToName
// sums their frames to a picture in integers.
const audioFrameLCM = 3072

// HeldToNameRate is how many units a stage on sourceTimescale holds before it
// can name the slowest broadcast rate that clock cannot name in two agreeing
// steps, and that rate, for a channel carrying video video tracks, aac AAC
// tracks and ac3 AC-3 tracks; ok is false on a clock that names every
// broadcast rate in two.
//
// Such a rate's frame is no whole number of ticks, so observeRate waits
// maxRateSteps frames for it, and the stage holds every unit until then: r
// units a frame, one per video track and, per audio track, its audio frames
// in one picture. The slowest rate has the most audio frames to a picture, so it
// is the rate a channel that declared none has to fit at. Past MaxHeld the
// stage stops with no rate, so such a channel never starts (dev-1873;
// TestHeldToNameRateIsWhereTheStageStops holds the two together).
func HeldToNameRate(sourceTimescale int64, video, aac, ac3 int) (held int64, rate api.Rational, ok bool) {
	for _, candidate := range broadcastRates {
		if sourceTimescale*candidate.Den%candidate.Num == 0 {
			continue // a whole step: two agreeing steps name it
		}
		if !ok || candidate.Num*rate.Den < rate.Num*candidate.Den {
			rate, ok = candidate, true
		}
	}
	if !ok {
		return 0, api.Rational{}, false
	}
	return heldToName(rate, video, aac, ac3), rate, true
}

// heldToName is maxRateSteps frames of rate at r units a frame, rounded up. A
// picture lasts Den/Num s and an audio frame of n samples n/AudioTimescale s,
// so r = video + Σ AudioTimescale·Den/(n·Num), kept in integers over
// audioFrameLCM.
func heldToName(rate api.Rational, video, aac, ac3 int) int64 {
	den := audioFrameLCM * rate.Num
	frames := int64(aac)*(audioFrameLCM/aacFrameSamples) + int64(ac3)*(audioFrameLCM/ac3FrameSamples)
	perFrame := int64(video)*den + frames*AudioTimescale*rate.Den
	return (maxRateSteps*perFrame + den - 1) / den
}
