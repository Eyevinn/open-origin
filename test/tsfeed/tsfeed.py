#!/usr/bin/env python3
"""Paced MPEG-TS-over-UDP/RTP feeder with deterministic corruption.

Sends 7x188-byte payloads at the file's own mux rate, applying a corruption mode
that changes over time according to --plan. RTP output uses payload type 33 and
can deterministically introduce sequence loss and adjacent-packet reordering.

  ./tsfeed.py --file feed90.ts --host 127.0.0.1 --port 5000 \
      --plan clean:20,bitflip:20,clean:20
"""
import argparse, os, random, socket, struct, sys, time

PKT = 188
DGRAM = 7 * PKT

MODES = ("clean", "bitflip", "pts", "syncloss", "header", "truncate",
         "garbage", "drop", "jumbo", "runt")
WIRE_MODES = frozenset(("garbage", "drop", "jumbo", "runt"))
RTP_PAYLOAD_TYPE_MP2T = 33


def parse_plan(plan, duration=None):
    phases = []
    for part in plan.split(","):
        mode, _, secs = part.partition(":")
        if mode not in MODES:
            raise ValueError(f"unknown mode {mode!r}; pick from {', '.join(MODES)}")
        try:
            seconds = float(secs or 10)
        except ValueError as error:
            raise ValueError(f"invalid duration in phase {part!r}") from error
        if seconds <= 0:
            raise ValueError(f"phase duration must be positive in {part!r}")
        phases.append((mode, seconds))
    if duration is not None:
        if duration <= 0:
            raise ValueError("--duration must be positive")
        scale = duration / sum(seconds for _, seconds in phases)
        phases = [(mode, seconds * scale) for mode, seconds in phases]
    return phases


# The PID and the flag a PAT packet is recognised by. A PAT is PID 0 with the
# payload-unit-start indicator set: PID 0 alone is not enough, because a PAT
# longer than one packet continues on PID 0 with the flag clear and a section
# continuation is not a place a decoder can be handed a stream.
PAT_PID = 0
PUSI = 0x40


def pat_offsets(data):
    """Byte offsets of every packet that opens a PAT, in order.

    188-aligned by construction rather than by assumption: the walk steps a
    packet at a time from the first sync byte, so an offset it returns is a
    packet boundary and a feeder may start sending from it without splitting
    one.
    """
    offsets = []
    for off in range(0, len(data) - PKT + 1, PKT):
        if data[off] != 0x47:
            continue
        pid = ((data[off + 1] & 0x1F) << 8) | data[off + 2]
        if pid == PAT_PID and data[off + 1] & PUSI:
            offsets.append(off)
    return offsets


def splice_offset(data, at_least):
    """Where a splice into `data` may begin: the first PAT at or after at_least.

    A PAT boundary and not an arbitrary byte, because that is what makes the
    switch a thing a decoder can follow. Everything the receiver needs to parse
    what comes next -- the program map, and through it the elementary stream
    PIDs -- is restated at every PAT, so a stream handed to it starting there is
    a complete stream from its first packet rather than a run of payload for a
    program it has not been told about.

    At or *after*, so the timeline only ever steps forward. ffmpeg's mpegts
    muxer repeats the PSI every 100 ms, which at this mux rate is a few
    datagrams -- so the step is a small fraction of a segment and far inside any
    drift tolerance, while a backward step would be a re-anchor.

    Returns None when the second file has no PAT that far in, which is a splice
    that cannot be made rather than one made somewhere else: wrapping to the
    file's first PAT would step the timeline back to the start of the media.
    """
    for off in pat_offsets(data):
        if off >= at_least:
            return off
    return None


def rtp_packet(payload, sequence, timestamp, ssrc):
    return struct.pack("!BBHII", 2 << 6, RTP_PAYLOAD_TYPE_MP2T, sequence & 0xFFFF,
                       timestamp & 0xFFFFFFFF, ssrc & 0xFFFFFFFF) + payload


class RTPImpairment:
    def __init__(self, loss_every=0, reorder_every=0):
        self.loss_every = loss_every
        self.reorder_every = reorder_every
        self.held = None
        self.reordered = 0
        self.lost = 0

    def push(self, sequence, packet):
        ordinal = sequence + 1
        # Resolve an earlier reorder first, even when this packet is scheduled
        # for loss; a collision must not carry the held packet any farther.
        held, self.held = self.held, None
        if self.loss_every and ordinal % self.loss_every == 0:
            self.lost += 1
            return [held] if held is not None else []
        if held is not None:
            return [packet, held]
        if self.reorder_every and ordinal % self.reorder_every == 0:
            self.held = packet
            self.reordered += 1
            return []
        return [packet]

    def flush(self):
        if self.held is None:
            return []
        held, self.held = self.held, None
        return [held]


# The pacing rate and per-packet corruption probability every caller uses --
# they were flags once, and nothing ever passed them.
MUXRATE_BPS = 1_500_000
CORRUPTION_PROB = 0.30


def send_period(ppm=0.0):
    """Seconds between datagrams, at a requested source-clock skew.

    The file's own mux rate is what a datagram is worth in source time; ppm
    scales how long the feeder waits before sending the next one. Positive ppm
    is a *fast source clock*: the same timestamps leave sooner in wall time, so
    the media runs ahead of the node's clock.

    That is the only way a clock skew can be reproduced against this packager
    at all. Drift is measured against arrival — internal/timing's drift
    compares a unit's PTS-implied grid position against the instant
    internal/ingest stamped it with as it read the socket — so a fast source
    clock is the same file delivered sooner and never a rewritten PTS, which
    TIME-8 forbids anyway.

    The loop sleeps to an *absolute* target -- t0 + i*period -- so the error
    does not accumulate the way a chain of relative sleeps would: a late
    iteration skips the sleeps until it is back on the schedule. A lane still
    computes the ppm it *realised* from its own datagram count and fitted send
    rate (SendRate) rather than from the number it asked for, since a host too
    busy to keep the schedule falls behind for good. Measured from the wall
    elapsed, which reads a few ppm short (SendRate): a 1500 s lane asked for 0
    ppm realised +0.91, and one asked for 500 realised +501.58.

    The clock both of those are on is `time.monotonic`, which on macOS is
    `mach_absolute_time` and is never slewed. The node's reading is not: it
    stamps arrivals from the wall clock, which NTP disciplines, and the two
    differ by tens of ppm as a matter of course -- measured at a steady +21 ppm
    with excursions to +120 on the machine that settled dev-182. A lane comparing
    this feeder's realised ppm against the node's must account for that
    difference rather than read it as an instrument error, which is what dev-182
    was.
    """
    return DGRAM / (MUXRATE_BPS / 8.0) / (1.0 + ppm / 1_000_000.0)


class SendRate:
    """The period the datagrams actually left at: the least-squares slope of
    each one's send time on its index.

    The run's wall elapsed is not that. It ends on the last sleep's overshoot,
    1.5 to 3 ms on a macOS host, which over a 660 s run read 2.3 to 4.4 ppm
    short of the rate the absolute schedule kept (dev-1420). A fit over every send
    carries each one's lateness alike, so a stationary lateness moves its
    intercept and not its slope.
    """

    def __init__(self):
        self.n = self.si = self.st = self.sii = self.sit = 0.0

    def add(self, i, t):
        self.n += 1
        self.si += i
        self.st += t
        self.sii += i * i
        self.sit += i * t

    def elapsed(self):
        """Seconds the sends took at the fitted period, one period each."""
        if self.n < 2:
            return 0.0
        slope = (self.n * self.sit - self.si * self.st) / (self.n * self.sii - self.si * self.si)
        return slope * self.n


# The PTS bits a `pts` flip may touch: 2**18 ticks is 2.9 s at 90 kHz and 2**31 is
# 6.6 h. The floor is past the drift tolerance (half a segment) of any channel
# up to d = 5.8 s, so the damaged unit is a corrupt timestamp rather than
# jitter; the ceiling keeps the top bit alone so the value stays inside 33 bits
# and the flip is a step and not a wrap. On a PES carrying a PTS alone, as every
# PES of the committed capture and every audio PES does, a flip either way of any
# bit here is refused by the timing stage and counted on pts_implausible_total
# (dev-727): the unit's step leaves the timeline its neighbours agree on. On one
# carrying a DTS as well it is refused only when PTS - DTS leaves (-d, d). A
# bit-18 flip moves PTS - DTS by 2.91 s, so from d = 2.92 s (a little sooner for
# a flip toward an intact DTS the PTS already led) it stays inside (-d, d) and is
# placed, not refused, and from 5.83 s so does bit 19: the within-bound edge
# dev-727 accepted. Before dev-727 only the
# 60 s plausibility clamp and a paced stage's 30 s lead saw it, so upward it was
# counted from bit 22 (paced) or 23 (unpaced) and downward by a few seconds it
# landed on a position the store had already completed and was refused there
# (segments_refused_total). Which bit is the rng's, so no two consecutive flips
# corroborate each other into a re-anchor (dev-223).
PTS_BITS = range(18, 32)


def pts_offset(buf, base):
    """Offset of the PTS field in the PES header the packet at `base` opens, or None.

    Only a packet with payload_unit_start_indicator set opens a PES header, and
    only a payload that begins with the 00 00 01 start code is one -- a PSI
    section starts with a pointer field instead. The header's own flags then
    say whether a PTS is there at all.
    """
    if buf[base] != 0x47 or not buf[base + 1] & PUSI:
        return None
    off = pes_payload_start(buf, base)
    if off is None or off + 14 > base + PKT:
        return None
    if buf[off:off + 3] != b"\x00\x00\x01" or not buf[off + 7] & 0x80:
        return None
    return off + 9


# --pts-start: a feed that crosses the 33-bit PTS wrap in seconds rather than in
# 26.5 hours (dev-1061). Every PES timestamp moves by one shift, modulo 2**33, so the
# file's own steps and its PTS - DTS are kept and only where it sits on the clock
# changes; the PCR is left alone, because the node reads only its discontinuity
# bit (internal/demux/doc.go).
PTS_WRAP = 1 << 33


def read_pts(buf, off):
    """The 33-bit timestamp whose five PES header bytes start at `off`."""
    b = buf[off:off + 5]
    return (((b[0] >> 1) & 0x7) << 30 | b[1] << 22 | (b[2] >> 1) << 15
            | b[3] << 7 | (b[4] >> 1))


def write_pts(buf, off, value):
    """Store `value` modulo 2**33 at `off`, keeping the field's prefix nibble and markers."""
    value %= PTS_WRAP
    buf[off:off + 5] = bytes([(buf[off] & 0xF0) | ((value >> 29) & 0x0E) | 1,
                              (value >> 22) & 0xFF, ((value >> 14) & 0xFE) | 1,
                              (value >> 7) & 0xFF, ((value << 1) & 0xFE) | 1])


def pes_stamps(buf):
    """Each PES timestamp field in the file, PTS and DTS alike, as offsets, in file order."""
    for base in range(0, len(buf) - PKT + 1, PKT):
        off = pts_offset(buf, base)
        if off is None:
            continue
        yield off
        if buf[off - 2] & 0x40 and off + 10 <= base + PKT:
            yield off + 5


def rebase_pts(data, start, shift=None):
    """`data` with every PES PTS and DTS moved by one shift, modulo 2**33, and the shift.

    The shift puts the file's first PTS at `start` ticks unless one is given, which is
    how a --splice file keeps the timeline of the file it takes over from.
    """
    buf = bytearray(data)
    for off in pes_stamps(buf):
        if shift is None:
            shift = start - read_pts(buf, off)
        write_pts(buf, off, read_pts(buf, off) + shift)
    return bytes(buf), shift


# --jitter: sub-frame timestamp jitter, an encoder stamping on a millisecond clock
# (FLV's integer milliseconds; ±1 ms measured on an RTMP camera, dev-1255). Every PES
# draws one integer from [-ms, +ms] and its PTS and DTS both move by it, so PTS -
# DTS is kept. The draw is clamped, never past ±ms, so each PID's decode stamp
# (DTS, else PTS) still moves forward: a stream whose own steps exceed 2 ms never
# needs it. Pacing is untouched, and stamps are compared modulo 2**33, so it
# stacks with --pts-start across the wrap and with --ppm.
def jitter_pts(data, ms, rng):
    """`data` with every PES's PTS and DTS moved by one draw of whole milliseconds."""
    buf = bytearray(data)
    last = {}
    for base in range(0, len(buf) - PKT + 1, PKT):
        off = pts_offset(buf, base)
        if off is None:
            continue
        pid = ((buf[base + 1] & 0x1F) << 8) | buf[base + 2]
        dts = off + 5 if buf[off - 2] & 0x40 and off + 10 <= base + PKT else None
        decode = read_pts(buf, dts if dts is not None else off)
        draw = rng.randint(-ms, ms)
        if pid in last:
            # The decode stamp's step from this PID's last one, signed, and the
            # smallest draw that keeps it positive.
            step = (decode - last[pid] + PTS_WRAP // 2) % PTS_WRAP - PTS_WRAP // 2
            draw = min(max(draw, -step // 90 + 1), ms)
        for at in (off, dts) if dts is not None else (off,):
            write_pts(buf, at, read_pts(buf, at) + draw * 90)
        last[pid] = (decode + draw * 90) % PTS_WRAP
    return bytes(buf)


# --signal-at: an encoder's signalled splice (dev-1062). The discontinuity_indicator
# goes on one video PES-start packet, the encoder's word that its timeline breaks
# there, and every PES timestamp from that packet on moves by one step, which
# reuses --pts-start's rewrite. A step inside the drift tolerance is concealed
# when only loss flags it; signalled and not one frame, it re-anchors.
def signal_at(data, seconds, ticks, signalled=True, off_pes_start=False):
    """`data` with a signalled splice SECONDS into its first video stream, and where.

    The indicator is set on the first PES-start packet of the first video stream
    whose PTS is SECONDS or more past that stream's first PTS and which carries
    an adaptation field with a flags byte: setting the bit then moves no byte of
    the payload. Every PES PTS and DTS in the file from that packet on, every
    stream's, moves by TICKS modulo 2**33. Unsignalled, the step is made at the
    same packet and the indicator is left alone. Off the PES start, the packet
    is instead the PCR PID's last one before that video PES start, and after
    the video PES start before it, that opens no PES (pcr_packet): the next
    video PES start is then the one the instant names, as on the default path.
    Returns (data, byte offset, PTS of that video PES start), or (data, None,
    None) when no packet qualifies.
    """
    buf = bytearray(data)
    pid = first = previous = None
    for base in range(0, len(buf) - PKT + 1, PKT):
        off = pts_offset(buf, base)
        if off is None or not 0xE0 <= buf[off - 6] <= 0xEF:
            continue
        this = ((buf[base + 1] & 0x1F) << 8) | buf[base + 2]
        pid = this if pid is None else pid
        pts = read_pts(buf, off)
        first = pts if first is None else first
        if this != pid:
            continue
        if (pts - first) % PTS_WRAP < seconds * 90000:
            previous = base
            continue
        if off_pes_start:
            base = pcr_packet(buf, previous, base)
            if base is None:
                break
        elif not buf[base + 3] & 0x20 or buf[base + 4] == 0:
            continue
        if signalled:
            buf[base + 5] |= 0x80
        tail, _ = rebase_pts(bytes(buf[base:]), 0, ticks)
        return bytes(buf[:base]) + tail, base, pts
    return data, None, None


def pcr_packet(buf, after, before):
    """Offset of the PCR PID's last packet between `after` and `before` that opens no PES, or None.

    `after` may be None, for the file's start. The PCR PID is the first one a
    PCR rides on. The packet carries an adaptation field with a flags byte and
    is either adaptation-only or a PES continuation carrying a PCR: the two
    shapes on which the node must latch the indicator for the next PES start of
    every track, since neither opens one (dev-1124).
    """
    pcr = found = None
    for base in range(0, before, PKT):
        if buf[base] != 0x47 or not buf[base + 3] & 0x20 or buf[base + 4] == 0:
            continue
        this = ((buf[base + 1] & 0x1F) << 8) | buf[base + 2]
        carries_pcr = bool(buf[base + 5] & 0x10)
        pcr = this if pcr is None and carries_pcr else pcr
        if (after is not None and base <= after) or this != pcr or buf[base + 1] & PUSI:
            continue
        if not buf[base + 3] & 0x10 or carries_pcr:
            found = base
    return found


def flip_pts_bit(buf, off, bit):
    """XOR one bit of the 33-bit PTS whose five bytes start at `off`.

    The field interleaves marker bits with the value (ISO 13818-1 2.4.3.7), so
    the bit's byte and position are looked up rather than computed on a flat
    integer; the markers are never touched, which is what keeps the header a
    header the demuxer will parse.
    """
    if bit >= 30:
        byte, shift = 0, bit - 30 + 1
    elif bit >= 22:
        byte, shift = 1, bit - 22
    elif bit >= 15:
        byte, shift = 2, bit - 15 + 1
    elif bit >= 7:
        byte, shift = 3, bit - 7
    else:
        byte, shift = 4, bit + 1
    buf[off + byte] ^= 1 << shift


# --damage-idr: a picture the decoder cannot read, in bytes nothing else reads.
#
# Every plan mode above damages random packets of every PID, so the demux drops
# and counts what it hits, and no plan can damage *one* picture: what a decoder
# of IDRs (the thumbnail stage, /preview.jpg) sees fail while every media count
# stays where it was (dev-485). This rots the second half of each H.264 IDR slice
# (nal_unit_type 5) of chosen access units in place. The TS and PES headers, the
# NAL headers, the slice header and the parameter sets are untouched, and no
# byte becomes 0x00 to 0x03, so no start code or emulation-prevention pattern
# appears and every NAL boundary stays where it was: the packager carries the
# unit as it carries any other, and only a decode of its picture fails. A byte
# from 0xFC up is left alone, because inverting it would give one of those four.
H264_IDR_SLICE = 5


def pes_payload_start(buf, base):
    """Offset of a packet's payload, or None when it carries none."""
    afc = (buf[base + 3] >> 4) & 0x3
    if not afc & 0x1:
        return None
    off = base + 4
    if afc & 0x2:
        off += 1 + buf[base + 4]
    return off if off < base + PKT else None


def video_pes(buf):
    """Each PES of the first video stream, in file order, as (pts, chunks).

    chunks are (file offset, length) runs of elementary-stream bytes, the PES
    header left out, so a byte of the access unit is found where it sits in the
    file however many packets it was split across. pts is the 90 kHz PTS the PES
    header carries, or None.
    """
    pid = None
    current = None
    for base in range(0, len(buf) - PKT + 1, PKT):
        if buf[base] != 0x47:
            continue
        this = ((buf[base + 1] & 0x1F) << 8) | buf[base + 2]
        start = pes_payload_start(buf, base)
        if start is None:
            continue
        opens = buf[base + 1] & PUSI and buf[start:start + 3] == b"\x00\x00\x01"
        if pid is None and opens and 0xE0 <= buf[start + 3] <= 0xEF:
            pid = this
        if this != pid:
            continue
        if opens:
            if current is not None:
                yield current
            off = pts_offset(buf, base)
            pts = read_pts(buf, off) if off is not None else None
            header = 9 + buf[start + 8]
            current = (pts, [(start + header, base + PKT - start - header)])
        elif current is not None:
            current[1].append((start, base + PKT - start))
    if current is not None:
        yield current


def idr_slices(es):
    """(header, end) of each IDR slice NAL in an Annex-B access unit."""
    starts = []
    i = es.find(b"\x00\x00\x01")
    while i >= 0:
        starts.append(i + 3)
        i = es.find(b"\x00\x00\x01", i + 3)
    slices = []
    for n, header in enumerate(starts):
        end = starts[n + 1] - 3 if n + 1 < len(starts) else len(es)
        while end > header and es[end - 1] == 0:
            end -= 1
        if end > header and es[header] & 0x1F == H264_IDR_SLICE:
            slices.append((header, end))
    return slices


def damage_idrs(data, first, count):
    """data with IDR access units first .. first+count-1 (0-based, in file order)
    rotted, and a (index, pts, bytes rotted) line per damaged unit."""
    buf = bytearray(data)
    damaged = []
    index = -1
    for pts, chunks in video_pes(buf):
        es = b"".join(bytes(buf[o:o + n]) for o, n in chunks)
        slices = idr_slices(es)
        if not slices:
            continue
        index += 1
        if index < first:
            continue
        if index >= first + count:
            break
        where = [o + k for o, n in chunks for k in range(n)]
        rotted = 0
        for header, end in slices:
            for at in range(header + (end - header) // 2, end):
                if buf[where[at]] < 0xFC:
                    buf[where[at]] ^= 0xFF
                    rotted += 1
        damaged.append((index, pts, rotted))
    return bytes(buf), damaged


def corrupt(mode, data, rng, prob):
    if mode == "clean":
        return data
    if mode == "garbage":
        return os.urandom(len(data))
    if mode == "drop":
        return None if rng.random() < prob else data
    if mode == "truncate":
        return data[:rng.randrange(1, len(data))] if rng.random() < prob else data
    if mode == "jumbo":
        return (data + os.urandom(8000 - len(data))) if rng.random() < prob else data
    if mode == "runt":
        return data[:rng.randrange(1, 12)] if rng.random() < prob else data

    buf = bytearray(data)
    for base in range(0, len(buf), PKT):
        if rng.random() >= prob:
            continue
        if mode == "bitflip":            # payload bits only: valid framing, rotten ES
            for _ in range(4):
                off = base + rng.randrange(4, PKT)
                buf[off] ^= 1 << rng.randrange(8)
        elif mode == "pts":              # one high PTS bit; framing and header intact
            off = pts_offset(buf, base)
            if off is not None:
                flip_pts_bit(buf, off, rng.choice(PTS_BITS))
        elif mode == "syncloss":         # the 0x47 itself
            buf[base] = rng.randrange(0, 256)
            if buf[base] == 0x47:
                buf[base] = 0x00
        elif mode == "header":           # PID / PUSI / scrambling / AFC / CC
            for off in range(base + 1, base + 4):
                buf[off] = rng.randrange(0, 256)
    return bytes(buf)


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--file", required=True)
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=5000)
    ap.add_argument("--plan", default="clean:30",
                    help="comma-separated mode:seconds, e.g. clean:20,bitflip:20,clean:20")
    ap.add_argument("--duration", type=float,
                    help="scale the complete plan to this many seconds")
    ap.add_argument("--seed", type=int, default=20260820)
    ap.add_argument("--loop", action="store_true")
    ap.add_argument("--transport", choices=("udp", "rtp"), default="udp")
    ap.add_argument("--ppm", type=float, default=0.0,
                    help="source-clock skew in parts per million; positive is a fast "
                         "source clock, so datagrams leave sooner than the file's own "
                         "mux rate (default 0)")
    ap.add_argument("--splice", metavar="FILE",
                    help="after --splice-after seconds, switch to this transport stream "
                         "at its next PAT boundary, with no PTS rewriting: the continuity "
                         "counters jump and the timeline does not")
    ap.add_argument("--splice-after", type=float, default=30.0,
                    help="when to switch to --splice, in seconds (default 30)")
    ap.add_argument("--rtp-loss-every", type=int, default=0,
                    help="in RTP mode, omit every Nth packet")
    ap.add_argument("--rtp-reorder-every", type=int, default=0,
                    help="in RTP mode, swap every Nth packet with its successor")
    ap.add_argument("--damage-idr", metavar="FIRST:COUNT",
                    help="rot the picture of COUNT consecutive H.264 IDR access units of "
                         "--file, from the FIRST-th (0-based), with every header and NAL "
                         "boundary kept: a decode of them fails and nothing else changes")
    ap.add_argument("--pts-start", type=float, metavar="SECONDS",
                    help="rewrite every PES PTS and DTS modulo 2**33 so the feed's first "
                         "PTS is SECONDS on the 90 kHz clock; 2**33 ticks is 95443.7 s, so "
                         "95420 crosses the wrap about 24 s in")
    ap.add_argument("--signal-at", metavar="SECONDS:TICKS",
                    help="set the discontinuity_indicator on the first video PES-start "
                         "packet SECONDS into the file that carries an adaptation field, "
                         "and move every PES PTS and DTS from it on by TICKS of 90 kHz: "
                         "an encoder's signalled splice (9000 is a 100 ms step)")
    ap.add_argument("--unsignalled", action="store_true",
                    help="with --signal-at, make the same step and leave the "
                         "discontinuity_indicator unset: nothing on the wire says so")
    ap.add_argument("--off-pes-start", action="store_true",
                    help="with --signal-at, set the indicator on, and step from, the PCR "
                         "PID's last packet before that video PES start, and after the one "
                         "before it, that opens no PES: adaptation-only, or a continuation "
                         "carrying a PCR")
    ap.add_argument("--jitter", type=int, default=0, metavar="MS",
                    help="move every PES's PTS and DTS by one integer drawn uniformly from "
                         "[-MS, +MS] milliseconds, seeded by --seed and clamped so decode "
                         "order stays monotonic; applied after --pts-start and --signal-at "
                         "(default 0: the file's stamps, byte for byte)")
    args = ap.parse_args()

    if args.rtp_loss_every < 0 or args.rtp_reorder_every < 0:
        ap.error("RTP impairment intervals cannot be negative")
    if args.transport != "rtp" and (args.rtp_loss_every or args.rtp_reorder_every):
        ap.error("RTP impairment intervals require --transport rtp")
    if args.splice and args.splice_after <= 0:
        ap.error("--splice-after must be positive")

    try:
        phases = parse_plan(args.plan, args.duration)
    except ValueError as error:
        sys.exit(str(error))
    total = sum(d for _, d in phases)

    data = open(args.file, "rb").read()
    if args.damage_idr:
        try:
            first, count = (int(v) for v in args.damage_idr.split(":"))
        except ValueError:
            ap.error("--damage-idr takes FIRST:COUNT")
        if first < 0 or count < 1:
            ap.error("--damage-idr takes FIRST >= 0 and COUNT >= 1")
        data, damaged = damage_idrs(data, first, count)
        if len(damaged) != count:
            sys.exit(f"--damage-idr {args.damage_idr}: {args.file} holds only "
                     f"{first + len(damaged)} IDR access units")
        for index, pts, rotted in damaged:
            print(f"damaged IDR access unit {index} (PTS {pts}): {rotted} slice bytes rotted",
                  file=sys.stderr, flush=True)
    # The second encode, read up front so the switch itself costs no I/O: a
    # splice that stalled the pacing loop would look like a feed that stopped.
    spliced_data = open(args.splice, "rb").read() if args.splice else None
    if args.pts_start is not None:
        data, shift = rebase_pts(data, round(args.pts_start * 90000))
        if shift is None:
            sys.exit(f"--pts-start: {args.file} carries no PES timestamp")
        if spliced_data is not None:
            spliced_data, _ = rebase_pts(spliced_data, 0, shift)
        print(f"pts shifted by {shift} ticks", file=sys.stderr, flush=True)
    if args.unsignalled and not args.signal_at:
        ap.error("--unsignalled requires --signal-at")
    if args.off_pes_start and not args.signal_at:
        ap.error("--off-pes-start requires --signal-at")
    if args.signal_at:
        try:
            seconds, ticks = args.signal_at.split(":")
            seconds, ticks = float(seconds), int(ticks)
        except ValueError:
            ap.error("--signal-at takes SECONDS:TICKS")
        data, at, pts = signal_at(data, seconds, ticks, not args.unsignalled, args.off_pes_start)
        where = "PCR packet opening no PES" if args.off_pes_start else "video PES start"
        if at is None:
            sys.exit(f"--signal-at {args.signal_at}: {args.file} has no {where} with an "
                     f"adaptation field {seconds} s in")
        what = "stepped, unsignalled," if args.unsignalled else "signalled a discontinuity"
        print(f"{what} on the {where} at byte {at} (video PTS {pts}); every PES timestamp from "
              f"it on moved by {ticks} ticks", file=sys.stderr, flush=True)
    if args.jitter < 0:
        ap.error("--jitter cannot be negative")
    if args.jitter:
        # Its own generator, so the corruption plan draws what it drew before.
        jitter = random.Random(args.seed)
        data = jitter_pts(data, args.jitter, jitter)
        if spliced_data is not None:
            spliced_data = jitter_pts(spliced_data, args.jitter, jitter)
        print(f"jittered every PES timestamp by up to ±{args.jitter} ms (seed {args.seed})",
              file=sys.stderr, flush=True)
    rng = random.Random(args.seed)
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 1 << 20)
    dst = (args.host, args.port)

    period = send_period(args.ppm)
    rate = SendRate()
    t0 = time.monotonic()
    sent = dropped = 0
    pos = 0
    i = 0
    current = None
    rtp = RTPImpairment(args.rtp_loss_every, args.rtp_reorder_every)
    spliced = False
    reported_reorder = False
    reported_loss = False
    ssrc = rng.randrange(1 << 32)

    print(f"transport={args.transport} duration={total:.1f}s ppm={args.ppm:+.1f}"
          f" rtp_loss_every={args.rtp_loss_every} rtp_reorder_every={args.rtp_reorder_every}",
          file=sys.stderr, flush=True)

    while True:
        elapsed = time.monotonic() - t0
        if elapsed >= total:
            break
        acc, mode = 0.0, phases[-1][0]
        for m, d in phases:
            acc += d
            if elapsed < acc:
                mode = m
                break
        if mode != current:
            print(f"[{elapsed:6.1f}s] -> {mode} (prob={CORRUPTION_PROB})", file=sys.stderr, flush=True)
            current = mode

        # The splice: the second encode takes over mid-stream, at a PAT
        # boundary, with nothing rewritten. No PTS rewriting, because there is
        # nothing to rewrite -- two encodes of one source at the same size, rate
        # and GOP structure give frame k the same timestamps, so the file the
        # bytes come from changes and the timeline does not. The continuity
        # counters *do* jump, because each file counted its own: that raises
        # MediaUnit.Discontinuity, and internal/timing's `anomalous` says that
        # flag "on its own must not hold a unit up at all", so the splice does
        # not re-anchor.
        if spliced_data is not None and not spliced and elapsed >= args.splice_after:
            offset = splice_offset(spliced_data, pos)
            if offset is None:
                print(f"[{elapsed:6.1f}s] no PAT at or after byte {pos} in {args.splice}:"
                      f" not splicing", file=sys.stderr, flush=True)
                spliced = True
            else:
                print(f"[{elapsed:6.1f}s] splicing to {args.splice} at byte {offset}"
                      f" (a PAT boundary; byte {pos} of the first encode)",
                      file=sys.stderr, flush=True)
                data, pos, spliced = spliced_data, offset, True

        if pos + DGRAM > len(data):
            if not args.loop:
                print(f"[{elapsed:6.1f}s] end of file", file=sys.stderr, flush=True)
                break
            pos = 0
        chunk = data[pos:pos + DGRAM]
        pos += DGRAM

        out = corrupt("clean" if mode in WIRE_MODES else mode, chunk, rng, CORRUPTION_PROB)
        if args.transport == "rtp":
            rtp_timestamp = round(i * 90000 * period)
            out = rtp_packet(out, i, rtp_timestamp, ssrc)
        if mode in WIRE_MODES:
            out = corrupt(mode, out, rng, CORRUPTION_PROB)

        if out is None:
            dropped += 1
        else:
            packets = [out]
            if args.transport == "rtp":
                packets = rtp.push(i, out)
                if rtp.reordered and not reported_reorder:
                    print("RTP reordered a packet pair", file=sys.stderr, flush=True)
                    reported_reorder = True
                if rtp.lost and not reported_loss:
                    print("RTP omitted a packet and advanced its sequence", file=sys.stderr, flush=True)
                    reported_loss = True
            try:
                for packet in packets:
                    sock.sendto(packet, dst)
                    sent += 1
                if not packets:
                    dropped += 1
            except OSError as e:
                print(f"send failed: {e}", file=sys.stderr, flush=True)

        i += 1
        target = t0 + i * period
        now = time.monotonic()
        rate.add(i - 1, now - t0)
        if target > now:
            time.sleep(target - now)

    for packet in rtp.flush() if args.transport == "rtp" else []:
        sock.sendto(packet, dst)
        sent += 1
    print(f"done: {sent} datagrams sent, {dropped} dropped, {rtp.lost} RTP sequence holes, "
          f"{rtp.reordered} RTP packet pairs reordered, {time.monotonic()-t0:.3f}s wall, "
          f"{rate.elapsed():.6f}s at the fitted send rate",
          file=sys.stderr, flush=True)


if __name__ == "__main__":
    main()
