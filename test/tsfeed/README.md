# The corruption harness

Three scripts for the manual verification steps that need something other than one clean feed:
`tsfeed.py` sends a TS file over UDP or RTP at its own mux rate while deliberately damaging it,
`sample.py` watches what the node makes of that once a second, and `legrelay.py` forwards one leg
of a ladder so that leg's input can be cut without restarting the encoder behind it.

They are here rather than in a shell history for the same reason `docs/internal/ffmpeg-references.md` is:
a verification run nobody else can repeat is a verification run that proves nothing. An early M1
manual-verification run found two real defects with them, and the record of that run
(`fix(m1): an archive refusal drops the span, not the channel`,
`fix(m1): a section whose CRC does not match is not a PMT`) cites the exact invocation below.

Python 3 only — no packages, no virtualenv.

## The feed file

Generated, never committed. It is the baseline capture command from `docs/internal/ffmpeg-references.md`
with a longer `-t`, so it carries the same 2 s closed GOP at 25 fps the grid expects:

```bash
ffmpeg -y \
  -f lavfi -i "testsrc2=size=1280x720:rate=25:duration=90" \
  -f lavfi -i "sine=frequency=1000:sample_rate=48000:duration=90" \
  -c:v libx264 -preset veryfast -profile:v high -pix_fmt yuv420p \
  -b:v 1000k -maxrate 1000k -bufsize 2000k -g 50 -keyint_min 50 -sc_threshold 0 -bf 0 \
  -c:a aac -b:a 64k -ac 2 -ar 48000 \
  -f mpegts -muxrate 1500k -pcr_period 20 -pat_period 0.1 \
  -mpegts_flags +resend_headers \
  -streamid 0:0x100 -streamid 1:0x101 \
  -t 90 hack/tsfeed/feed90.ts
```

90 s is long enough for a burst with clean feed on both sides of it, which is what separates
"degraded while the input is bad" from "never came back".

## Feeding it

```bash
./hack/tsfeed/tsfeed.py --file hack/tsfeed/feed90.ts --port 5000 \
    --plan clean:20,bitflip:25,clean:25
```

`--plan` is a comma-separated `mode:seconds` schedule; the per-packet (or, for the whole-datagram
modes, per-datagram) probability that a mode applies is the fixed `CORRUPTION_PROB` (0.30) in
`tsfeed.py`. `--seed` defaults to a fixed
value, so a run that finds something is a run someone else can reproduce exactly — which matters
more here than variety, because whether a burst kills a channel turns out to depend on how many
times it happens to flip one field.

`--duration` scales every phase proportionally, including the clean recovery periods at both ends.
The ordinary live check keeps the original 48-second schedule. The dedicated soak defaults to a
real two-hour window and derives the Go test timeout from the same knob:

```bash
make live-corruption-soak                                  # 7200 seconds
make live-corruption-soak LIVE_CORRUPTION_SOAK_SECONDS=90 # short mechanism check
```

`--transport rtp` wraps each TS datagram in the RFC 3551 PT=33 fixed header. The deterministic
`--rtp-loss-every N` and `--rtp-reorder-every N` switches exercise sequence-gap accounting and the
bounded reorder window; `hack/live/rtp.cue.tmpl` is the committed live topology for that path.

```bash
./hack/tsfeed/tsfeed.py --file internal/channel/testdata/capture.ts --loop \
  --transport rtp --port 5000 --plan clean:30 \
  --rtp-loss-every 503 --rtp-reorder-every 11
```

| Mode | What it damages |
|---|---|
| `clean` | nothing — the phase that proves recovery |
| `bitflip` | payload bits only: valid TS framing, rotten elementary stream |
| `syncloss` | the 0x47 sync byte |
| `header` | PID, PUSI, scrambling control, adaptation field control, continuity counter |
| `truncate` | cuts the datagram short at a random offset |
| `garbage` | replaces the datagram with random bytes |
| `drop` | sends nothing, so the sequence has a hole |
| `jumbo` | pads the datagram to 8000 bytes |
| `runt` | cuts the wire datagram to under 12 bytes — shorter than an RTP header |

The last four are transport-shaped rather than TS-shaped, and they are the ones that exercise the
ingest bounds rather than the parsers. In RTP mode they apply after the RTP header is added, so a
`runt` really does reach the RTP depacketizer shorter than its fixed header.

The stdlib-only parser/framing/state tests run with `make tsfeed-check` and as part of `make check`.

## Watching it

```bash
./fluxpackr serve -config examples/single-track.cue > server.log 2>&1 & echo $! > server.pid
./hack/tsfeed/sample.py --pid "$(cat server.pid)" --duration 95 --tracks v720,a-main
```

One line a second: `channel_state`, `channel_restarts_total`, per-track
`segment_freshness_seconds`, summed `dropped_units_total` and `segments_refused_total`, the
process's RSS, its goroutine count, its open file descriptors, and the lifecycle/health pair from
`/api/streams`. `--tracks` takes the ladder's track names in whatever order you want them printed;
`--channel` scopes every series to one channel.

What each column is for: restarts must stay at zero (hostile input is not a stage failure),
freshness is the only signal that distinguishes a stalled track from a healthy one, refusals name
a track that went quiet with every lifecycle indicator still green, and RSS tracks the ring rather
than the corruption or something is amplifying. Goroutines and file descriptors are the two leaks
RSS is worst at showing: a socket or a segment file opened per outage and never closed moves RSS by
kilobytes and shows up in the fd column immediately. The fd count is read from `/proc/<pid>/fd`
where that exists and from `lsof -nP -p <pid>` where it does not; `-1` means neither answered, and
the soak lanes refuse a run whose fd column is `-1` rather than reading a column of `-1` as a flat
one. Add a new column **after** `fds`, never before it: `parseSamplerOutput` in
`internal/live/probe_test.go` reads these columns positionally and drops or mis-reads a shifted row
without complaining, which is what its committed-line unit test exists to stop.

## Cutting one leg of a ladder

The degradation scenario kills one rendition's input while the others keep producing. The ladder's legs
share one ffmpeg process, because that is what aligns their IDRs and the channel's alignment check
polices it — so killing a leg means killing every leg, and the restart re-anchors all four tracks
at once. Three separate encoders avoid that and introduce three independent IDR phases instead,
which the channel is entitled to refuse to start on.

`legrelay.py` avoids both. Point the leg under test at the relay's port instead of the node's, and
stopping the relay stops exactly one input while every encoder and every IDR phase stays as it was:

```bash
./hack/tsfeed/legrelay.py 6002 5002 &            # then feed :6002 instead of :5002
kill "$(pgrep -f 'legrelay.py 6002')"            # that rendition's input is now dead
```

Measured on `examples/abr-ladder.cue`: `channel_state` reaches `DEGRADED` within one segment
duration with `track_missing` set on that rendition alone, and restarting the relay returns the
channel to `LIVE` with zero restarts **and zero refusals** — the encoder's PTS never went
backwards, so nothing poisons the high-water mark the way a feed restart does.

## Feeding many channels from one encoder

A scale run asks what one node costs per channel. Twenty channels behind twenty ffmpegs answers a
different question — what twenty encoders cost on this machine — and on any laptop the encoders win.
So one encoder produces one leg and `legrelay.py` fans that leg out to every channel's input port:

```bash
ffmpeg -hide_banner -loglevel error -re \
  -f lavfi -i "testsrc2=size=640x360:rate=25" \
  -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
  -map 0:v -map 1:a -c:v libx264 -preset veryfast -tune zerolatency \
  -g 50 -keyint_min 50 -sc_threshold 0 -bf 0 -c:a aac -b:a 96k \
  -f mpegts "udp://127.0.0.1:6000?pkt_size=1316" &

./hack/tsfeed/legrelay.py 6000 \
  5000 5001 5002 5003 5004 5005 5006 5007 5008 5009 \
  5010 5011 5012 5013 5014 5015 5016 5017 5018 5019 &
```

Every channel then sees the same transport stream, with the same IDR phase, on its own port. That is
the point rather than a compromise: what is being measured is the node's per-channel cost, and
twenty channels carrying twenty different pictures would add a variable to it.

One further relay per channel is how a scale soak cuts a single channel's input without touching the
other nineteen — the same trick as the ladder leg above, one level down:

```bash
./hack/tsfeed/legrelay.py 6000 5000 5001 6019 &   # channel 19 is fed through its own relay
./hack/tsfeed/legrelay.py 6019 5019 &
kill "$(pgrep -f 'legrelay.py 6019')"             # channel 19, and only channel 19, loses its input
```

`make scale-soak` and `make scale-load` do exactly this from Go (`internal/live/scale_live_test.go`),
with the ports reserved rather than written down.
