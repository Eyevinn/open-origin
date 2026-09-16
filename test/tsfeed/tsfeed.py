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

MODES = ("clean", "bitflip", "syncloss", "header", "truncate",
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

    It bounds the lane's precision from below rather than above: time.sleep at
    this ~7 ms period accumulates its own error, so a lane asserting a
    correction count computes the ppm it *realised* from its own datagram count
    and elapsed time rather than from the number it asked for.
    """
    return DGRAM / (MUXRATE_BPS / 8.0) / (1.0 + ppm / 1_000_000.0)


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
    ap.add_argument("--rtp-loss-every", type=int, default=0,
                    help="in RTP mode, omit every Nth packet")
    ap.add_argument("--rtp-reorder-every", type=int, default=0,
                    help="in RTP mode, swap every Nth packet with its successor")
    args = ap.parse_args()

    if args.rtp_loss_every < 0 or args.rtp_reorder_every < 0:
        ap.error("RTP impairment intervals cannot be negative")
    if args.transport != "rtp" and (args.rtp_loss_every or args.rtp_reorder_every):
        ap.error("RTP impairment intervals require --transport rtp")

    try:
        phases = parse_plan(args.plan, args.duration)
    except ValueError as error:
        sys.exit(str(error))
    total = sum(d for _, d in phases)

    data = open(args.file, "rb").read()
    rng = random.Random(args.seed)
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 1 << 20)
    dst = (args.host, args.port)

    period = send_period(args.ppm)
    t0 = time.monotonic()
    sent = dropped = 0
    pos = 0
    i = 0
    current = None
    rtp = RTPImpairment(args.rtp_loss_every, args.rtp_reorder_every)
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
        if target > now:
            time.sleep(target - now)

    for packet in rtp.flush() if args.transport == "rtp" else []:
        sock.sendto(packet, dst)
        sent += 1
    print(f"done: {sent} datagrams sent, {dropped} dropped, {rtp.lost} RTP sequence holes, "
          f"{rtp.reordered} RTP packet pairs reordered, {time.monotonic()-t0:.1f}s",
          file=sys.stderr, flush=True)


if __name__ == "__main__":
    main()
