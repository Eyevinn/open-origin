#!/usr/bin/env python3
"""Forward one UDP leg, so it can be cut without restarting the encoder.

Phase 3's item 3 kills one rendition's input while the others keep producing.
When the ladder's legs share an ffmpeg process — which is the configuration the
channel's IDR alignment depends on — killing a leg means killing every leg, and
the restart re-anchors all four tracks at once. That buries the thing being
measured under a different phenomenon, and it poisons the per-{configID,track}
high-water mark on the way past, so honest segments are refused afterwards.

The documented alternative is three separate encoders, one per leg. That works,
but three sources means three independent IDR phases, so the channel is entitled
to refuse to start — and re-rolling until all three happen to line up is not a
procedure.

Relaying one leg avoids both. The encoder is untouched, every leg's IDR phase is
untouched, and stopping this process stops exactly one input:

    ./hack/tsfeed/legrelay.py 6002 5002       # point the lo leg at :6002
    kill "$(pgrep -f 'legrelay.py 6002')"     # the lo leg's input is now dead

Measured on the ladder: the channel reaches DEGRADED with track_missing on that
rendition alone, and restarting the relay returns it to LIVE with zero restarts
and zero refusals, because the encoder's PTS never went backwards.

Python 3 only — no packages, no virtualenv.
"""
import socket
import sys

# One TS datagram is 1316 bytes (seven 188-byte packets) under the pkt_size the
# reference commands use. 2048 covers that and any RTP header in front of it.
DATAGRAM = 2048

# A relay that drops datagrams under a burst would be indistinguishable from the
# ingest edge dropping them, which is a thing these runs measure. The buffer is
# sized so the relay is not the lossy hop.
RCVBUF = 4 << 20


def main() -> int:
    if len(sys.argv) != 3:
        print(f"usage: {sys.argv[0]} LISTEN_PORT DEST_PORT", file=sys.stderr)
        return 2
    listen_port, dest_port = int(sys.argv[1]), int(sys.argv[2])

    src = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    src.setsockopt(socket.SOL_SOCKET, socket.SO_RCVBUF, RCVBUF)
    src.bind(("127.0.0.1", listen_port))

    out = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    dest = ("127.0.0.1", dest_port)
    print(f"relaying 127.0.0.1:{listen_port} -> 127.0.0.1:{dest_port}", file=sys.stderr)

    while True:
        out.sendto(src.recv(DATAGRAM), dest)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        pass
