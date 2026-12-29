package ingest

import "time"

// One-way latency from a sender's wall clock (MON-17, dev-1663).
//
// A transport-stream timestamp is the encoder's own clock, so arrival less a PCR
// gives jitter and drift but never the constant offset. A sender that stamps a
// packet with its wall clock gives that offset, under one assumption the node
// cannot check: both ends are NTP-synced (TIME-10's note). Two transports carry
// such a stamp: an RTCP sender report on RTP (RFC 3550 §6.4.1) and a prft box on
// CMAF ingest (ISO/IEC 14496-12 §8.16.5). The source label says which.
const (
	OneWayRTCPSR = "rtcp-sr"
	OneWayPRFT   = "prft"
)

// ntpEpochOffset is the seconds from NTP's epoch, 1900-01-01, to Unix's.
const ntpEpochOffset = 2208988800

// ntpTime is a 64-bit NTP timestamp (32 bits of seconds, 32 of fraction) as a
// time, and false for zero, which RFC 3550 §6.4.1 lets a sender with no
// wallclock send. A seconds field with its top bit clear is read in era 1, after
// 2036-02-07, as RFC 4330 §3 says: no sender in era 0 sends one now.
func ntpTime(ntp uint64) (time.Time, bool) {
	if ntp == 0 {
		return time.Time{}, false
	}
	seconds := int64(ntp >> 32)
	if seconds&0x80000000 == 0 {
		seconds += 1 << 32
	}
	fraction := int64(ntp&0xFFFFFFFF) * int64(time.Second) >> 32
	return time.Unix(seconds-ntpEpochOffset, fraction), true
}

// oneWayLatency is arrival less the sender's NTP stamp, and false where that is
// not a latency: no stamp, or a sender ahead of the arrival. A negative one-way
// latency is a clock that is not synced, and a wrong absolute value is worse
// than none (dev-1663's decision), so it is not reported.
func oneWayLatency(arrival time.Time, ntp uint64) (time.Duration, bool) {
	sent, stamped := ntpTime(ntp)
	if !stamped || arrival.Before(sent) {
		return 0, false
	}
	return arrival.Sub(sent), true
}
