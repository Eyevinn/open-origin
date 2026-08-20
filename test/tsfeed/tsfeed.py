#!/usr/bin/env python3
"""Paced TS-over-UDP feeder with deliberate, deterministic corruption.

Sends 7x188-byte datagrams at the file's own mux rate, applying a corruption
mode that changes over time according to --plan. Seeded, so a run that finds
something is a run someone else can repeat.

  ./tsfeed.py --file feed90.ts --host 127.0.0.1 --port 5000 \
      --plan clean:20,bitflip:20,clean:20
"""
import argparse, os, random, socket, sys, time

PKT = 188
DGRAM = 7 * PKT

MODES = ("clean", "bitflip", "syncloss", "header", "truncate",
         "garbage", "drop", "jumbo", "runt")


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
    ap.add_argument("--prob", type=float, default=0.30,
                    help="per-packet (or per-datagram) corruption probability")
    ap.add_argument("--muxrate", type=int, default=1_500_000, help="bits/sec")
    ap.add_argument("--seed", type=int, default=20260820)
    ap.add_argument("--loop", action="store_true")
    args = ap.parse_args()

    phases = []
    for part in args.plan.split(","):
        mode, _, secs = part.partition(":")
        if mode not in MODES:
            sys.exit(f"unknown mode {mode!r}; pick from {', '.join(MODES)}")
        phases.append((mode, float(secs or 10)))
    total = sum(d for _, d in phases)

    data = open(args.file, "rb").read()
    rng = random.Random(args.seed)
    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_SNDBUF, 1 << 20)
    dst = (args.host, args.port)

    byterate = args.muxrate / 8.0
    period = DGRAM / byterate
    t0 = time.monotonic()
    sent = dropped = 0
    pos = 0
    i = 0
    current = None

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
            print(f"[{elapsed:6.1f}s] -> {mode} (prob={args.prob})", file=sys.stderr, flush=True)
            current = mode

        if pos + DGRAM > len(data):
            if not args.loop:
                print(f"[{elapsed:6.1f}s] end of file", file=sys.stderr, flush=True)
                break
            pos = 0
        chunk = data[pos:pos + DGRAM]
        pos += DGRAM

        out = corrupt(mode, chunk, rng, args.prob)
        if out is None:
            dropped += 1
        else:
            try:
                sock.sendto(out, dst)
                sent += 1
            except OSError as e:
                print(f"send failed: {e}", file=sys.stderr, flush=True)

        i += 1
        target = t0 + i * period
        now = time.monotonic()
        if target > now:
            time.sleep(target - now)

    print(f"done: {sent} datagrams sent, {dropped} dropped, {time.monotonic()-t0:.1f}s",
          file=sys.stderr, flush=True)


if __name__ == "__main__":
    main()
