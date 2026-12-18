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
The ordinary live check keeps the committed 52-second schedule. The dedicated soak defaults to a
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

`--pts-start SECONDS` moves every PES PTS and DTS by one shift, modulo 2³³, so the feed's first
PTS is `SECONDS` on the 90 kHz clock: a feed that crosses the 33-bit wrap without running 26.5
hours (#1061). 2³³ ticks is 95443.7 s, so `--pts-start 95420` wraps about 24 s in. The steps
between timestamps and every PTS − DTS are kept, a `--splice` file takes the same shift, and the
PCR is not touched — the node reads only its discontinuity bit. A `--loop` starts the file's
timeline again at `SECONDS`, which is a restart and not a wrap.

`--signal-at SECONDS:TICKS` is an encoder's signalled splice (#1062): it sets the
`discontinuity_indicator` on the first video PES-start packet `SECONDS` into the file (by its PTS)
that carries an adaptation field, so setting the bit moves no payload byte. It also moves every PES
PTS and DTS from that packet on, every stream's, by `TICKS` with `--pts-start`'s rewrite. Only the
file's first video PID is flagged on the wire. The node reads the indicator on the PMT's PCR PID
alone and latches it onto every declared track (#1124): a file whose PCR rides on that first video
PID, as an ffmpeg mux puts it, is signalled on every leg and the audio, and one whose PCR is on
another PID is not signalled at all. `9000` is a
100 ms step, inside the drift tolerance at d = 2 s: the node re-anchors on it because the encoder
said so, where the same step flagged only by loss is concealed. `--unsignalled` makes the same step
at the same packet and leaves the bit unset. `--off-pes-start` puts the bit, and the start of the
step, on the PCR PID's last packet before that video PES start, and after the video PES start before
it, that opens no PES: an adaptation-only packet, or a PES continuation carrying a PCR. Those are the
packets the node must latch the indicator from (#1124), since neither opens a unit to carry it, and
the video's next unit is still the one the default path flags. The rewrite is of the
file, so a `--loop` makes the splice again on every pass.

`--jitter MS` is an encoder stamping on a millisecond clock (#1255): every PES's PTS and DTS move by
one integer drawn uniformly from [−MS, +MS] milliseconds, the same draw for both, so PTS − DTS is
kept. The draw is clamped, never past ±MS, so each PID's decode stamp (DTS, else PTS) still moves
forward. It is seeded by `--seed` on a generator of its own, so the corruption plan draws what it
drew without it, and `--jitter 0`, the default, sends the file byte for byte. It is applied after
`--pts-start` and `--signal-at`, on stamps compared modulo 2³³, so it stacks with both and across
the wrap; `--ppm` changes only when datagrams leave, so it stacks with that too. Like the other
rewrites it is of the file: a `--loop` replays the same draws.

| Mode | What it damages |
|---|---|
| `clean` | nothing — the phase that proves recovery |
| `bitflip` | payload bits only: valid TS framing, rotten elementary stream |
| `pts` | one high bit of a PES header's PTS, framing and header intact — the one damage that passes the demuxer, so the timing stage and the packager see a corrupt timestamp rather than a dropped packet |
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
./open-origin serve -config examples/single-track.cue > server.log 2>&1 & echo $! > server.pid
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
which the channel is entitled to refuse to start on. A lane that wants separate encoders on
purpose, each leg with its own timestamp offset and its own `setts` jitter, uses the two-encoder
ladder in `internal/live/laddersenders_live_test.go` (#1255); its legs share the host clock, so it
makes constant offset and independent jitter, never independent drift.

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

## Splicing two encodes at the transport layer

A mid-stream bitrate change cannot be produced by one ffmpeg process. The CLI fixes `-b:v` for the
encoder's life, no filter or `sendcmd` path reaches an encoder parameter, and there is no libx264
`reconfig` on the far side of it. Worse, without `-x264-params nal-hrd=cbr` a bitrate change does not
alter the SPS **at all**: x264 writes `bit_rate_value_minus1` only inside `nal_hrd_parameters`, so an
encoder re-emitting its parameter sets on a rate adjustment emits the *same bytes* and there is
nothing for a packager to notice.

So the change is arranged at the transport layer instead. Two encodes of one source, identical in
size, frame rate, GOP structure, profile and level, differing only in bitrate — and therefore only
inside the SPS VUI — are spliced into one stream at a PAT boundary:

```bash
for br in 800 1100; do
  ffmpeg -hide_banner -loglevel error \
    -f lavfi -i "testsrc2=size=640x360:rate=25" \
    -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
    -t 120 -map 0:v -map 1:a \
    -c:v libx264 -pix_fmt yuv420p -profile:v high -level 3.1 -preset veryfast \
    -g 50 -keyint_min 50 -sc_threshold 0 \
    -x264-params nal-hrd=cbr \
    -b:v ${br}k -minrate ${br}k -maxrate ${br}k -bufsize $((br*2))k \
    -c:a aac -b:a 96k \
    -f mpegts -muxrate 1500000 -y "adoption-${br}.ts"
done

./hack/tsfeed/tsfeed.py --file adoption-800.ts --splice adoption-1100.ts \
  --splice-after 30 --plan clean:90 --host 127.0.0.1 --port 5000
```

Three of those flags are pins rather than taste, and each of them is a way the recipe silently stops
measuring what it claims to:

- **`-level 3.1`.** x264 picks a level from the resolution *and the bitrate*, and the level is in the
  codec string, which is init-defining. Unpinned, the two encodes differ in a field that really does
  open a boundary and the splice measures adoption where it meant to measure absorption.
- **`-pix_fmt yuv420p`.** x264 will not hold a profile across a pixel format, and the chroma format
  and bit depths are read and compared (`paramsets.Sampling`). Unpinned, the same trap one field
  along.
- **`-minrate`/`-maxrate`/`-bufsize` beside `-x264-params nal-hrd=cbr`.** `nal-hrd=cbr` on its own
  writes no `nal_hrd_parameters` at all — x264 emits them only when the VBV is configured — so
  without the three rate flags the two SPSs do not differ in the VUI and the splice changes nothing
  any comparison could see. This is the flag whose absence looks exactly like a working lane.

What the two encodes actually differ in, measured on the pair above: the SPS is 37 bytes at 800 kb/s
and 39 at 1100, byte-identical through `6764001facd940a02ff97011` — the same profile_idc 100, the
same level_idc 31 and the same 640x360 — and divergent from there, inside the VUI's
`nal_hrd_parameters`. That is a raw-byte comparison seeing a format change and a comparison of
init-defining fields seeing none.

The **init-defining** half of the lane is the same recipe with the variables swapped: both encodes at
`800k`, the second at `size=480x270`. One field of the SPS differs — the frame size — and it is one no
comparison may absorb, so the splice opens exactly one Configuration. A restarted encoder is the easy
way to produce that change and is what `adoption_live_test.go` did until #172: a restart also restarts
its timestamps, which breaks the anchor, and a Configuration opened on a *fresh* anchor is the one
shape that never carried #172's defect. The splice is the reading because it is the path an operator
changing resolution on a running encoder is actually on.

Nothing is rewritten. Two encodes of one source at the same rate and GOP give frame *k* the same
timestamps, so the file the bytes come from changes and the timeline does not; the splice point is
the first PAT at or after the position the first encode had reached, which is where a decoder can be
handed a complete stream. Measured over the spliced stream: exactly **one** DTS step above one frame
in the whole file, **+120 ms** at the splice — ffmpeg repeats its PSI every ~99 ms at this mux rate,
so the forward skip is bounded by the PAT interval. Against a `DriftTolerance` of d/2 that is far
inside the tolerance, so `anomalous`'s first half never fires and the splice cannot re-anchor.

The continuity counters *do* jump, because each file counted its own — 14 then 8 on the video PID at
the splice above. That raises `MediaUnit.Discontinuity`, and `internal/timing`'s `anomalous` says
that flag "on its own must not hold a unit up at all", which is the property the splice relies on.

**The splice does not survive an RTMP relay, and it fails in the shape that passes.** Relaying this
stream with `ffmpeg -c copy -f flv` to a `gortmplib` publish point was measured while closing #167:
148 frames crossed the splice and the sequence header was written exactly **once** on both paths (one
`VideoExSequenceStart` for HEVC, one legacy `VideoTypeConfig` for AVC), because ffmpeg's RTMP output
announces at connect and never mid-stream. So there is no out-of-band announcement for a receiver to
observe — and yet **3 of those 148 frames carried parameter sets inside the access unit**, under two
distinct SPS hashes, because x265 repeats its headers at each IDR and the FLV muxer keeps them. A
lane relaying this file would therefore open its Configuration, pass every assertion, and have
measured the *in-band* carriage while naming the other one (#187). The out-of-band door has a lane of
its own and a publisher of its own: `internal/live/ertmpadoption_live_test.go`.

The bitrates are chosen to fit under the mux rate the feeder paces at: `MUXRATE_BPS` is 1.5 Mbit/s,
so a file muxed above it would arrive at less than real time and read as a slow source clock rather
than as a format change. Both encodes are also generated rather than committed — a transport stream
long enough for the lane is tens of megabytes, and `silence-check`'s own rationale is that "a
committed asset nothing re-derives is a blob again within a release".

## Damaging one picture and nothing else

`--damage-idr FIRST:COUNT` rots the picture of COUNT consecutive H.264 IDR access units of `--file`,
from the FIRST-th (0-based, in file order), before anything is sent. It exists because no plan mode
can damage *one* picture: every mode rots random packets of every PID, so the demux drops and counts
what it hits, and a lane asserting that a bad IDR costs one blank thumbnail tile while every media
count stays where it was (#485) cannot be fed by any of them.

The rot is the second half of each IDR slice NAL, each byte inverted. Everything a demux or a
packager reads is kept: the TS and PES headers, every NAL header, the slice header, the parameter
sets, and every NAL boundary — a byte from 0xFC up is left alone, so no `00 00 0x` pattern can
appear. The packager carries the unit as it carries any other; a decoder of its picture fails
(measured on a 320x180 libx264 encode: the same 750 frames before and after, and ffmpeg's h264
decoder reporting CABAC errors in each damaged picture).

```bash
./hack/tsfeed/tsfeed.py --file feed.ts --damage-idr 15:5 --plan clean:120 --port 5000
```

The damaged units are named on stderr with their PTS. On a feed whose GOP is the segment duration,
COUNT consecutive IDRs are the heads of COUNT consecutive grid positions, which is how
`internal/live/thumbnail_live_test.go` damages exactly one tile position: k of them, one cadence.
With `--loop` every pass of the file carries the same damage.
