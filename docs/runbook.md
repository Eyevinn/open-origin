# open-origin — Alerting Runbook

What to alarm on, at what number, why, and what to do when it fires (MON-15).

The rules are `deploy/alerts.yaml`. Each carries a `runbook_url` to its section here, and
`internal/monitor/alerts_test.go` fails `make check` when an expression names a series no collector
exports, a rule loses its annotation or points at a missing heading, or an A-section's quoted rule
disagrees with the file. An A-section's first ` ```promql ` block quotes the rule's `expr`
(comments stripped, whitespace normalised), followed by a line starting `` `for: 2m`, **page**. ``
or ``No `for:`, **ticket**.``; a block quoting several rules gives each a `# for: 10m, ticket`
comment instead, as in [A16](#a16-ingest-clock-skew). `make alerts-test` evaluates the rules against
`deploy/alerts_test.yaml` (section [12](#12-deploying-the-rules)).

This document is about the packager-health SLIs (MON-11). Request histograms stay green while a
channel is silently dead, so almost nothing below is a request rate.

---

## 1. Read this before you write a threshold

Four facts change what these series mean. Three of them will produce a rule that is silently wrong.

### The missed-deadline trap

**`open_origin_segments_missed_deadline_total` counts only the positions the filler could not cover**:
an unfillable codec, a refused generator, or a position older than the fill's backfill bound. On a
fillable channel the fill runs before the deadline backstop on the same tick, so an outage moves it
by at most one per track (the position the loss landed in) and then never again. A ten-second outage
and a ten-hour one read the same. Watch the ordinary outage on three series together:

```promql
rate(open_origin_segments_filled_total[5m]) > 0          # per track: on slate
open_origin_channel_state{state="FILLER"} == 1           # per channel: every track on slate
open_origin_filler_max_duration_exceeded == 1            # per channel: the dead-channel threshold passed
```

The missed-deadline counter is a defect signal: [A6](#a6-unfillable-deadline-misses).

### The eviction trap

`open_origin_partition_evictions_total` climbs continuously and harmlessly on any node with a spill
tier: the RAM ring holds only the hot tail, so every partition roll evicts while the segments stay
served from disk. Never alarm on it. `open_origin_spill_packs_refused_total` is the series that says
depth is being lost ([A11](#a11-spill-tier-refusing-packs));
`open_origin_partition_resident_segments` is a memory graph.

### The 503 trap

`/readyz` answers 503 by design while the node drains and while a channel holds readiness down, and it
is the only control route that does. A rule on `code=~"5.."` fires on every rolling deploy;
[A21](#a21-control-listener-errors) excludes 503.

### The first-increment trap

Most per-track counters are absent until their first increment, so they first appear at 1 and
`increase(x[w])` reads no increase: the first event per track in a process's life is invisible to
`increase(x[w]) > 0`. `open_origin_control_requests_total{code}` has the same shape per code. The
rules that care (A6, A7, A8, A11, A19, A21, A22, A26) add a second reading over the rule's window `w`:

```promql
x > 0
and count_over_time(x[w]) < on (instance, job) group_left sum_over_time(up[w])
```

A series the window saw fewer times than the node answered a scrape was born inside the window, so
its whole value counts. `x unless x offset w` misfires across missed scrapes and restarts. The arm
misses an event that landed before the node's first scrape, and a deployment that rewrites
`instance` or `job` on the node's series but not on `up` disarms it silently. "More than N" is
spelled `>= N+1`, because `increase()` extrapolates upward and the arm reads an integer.

### What the numbers below assume

| Assumption | Value | Where it comes from |
|---|---|---|
| Scrape interval | 15 s | deployment convention |
| Rule evaluation interval | 1 m | deployment convention |
| Segment duration `d` | 2 s | `channel.segmentDuration`, schema default |
| Loss timeout | 4 s = 2·`d` | `filler.lossTimeout`, derived from the grid |
| Hysteresis | 5 s | `filler.hysteresis`, schema default |
| Live window | 60 s; 94 s with `thumbnails: true`; 4 h on a node started with `node.segdir` | `channel.window`, schema default |
| Restart storm limit | 5 restarts in 10 m | `node.restart.maxIn` / `node.restart.window` |

A5's 12 s and the availability recording rule are 6·`d`: on a 6 s grid multiply them by three. No
series carries a channel's segment duration, so a rule cannot derive it.

---

## 2. Severity, and what each one means here

| Severity | Meaning | Response |
|---|---|---|
| `page` | The audience is affected now, or is about to be, and no automatic recovery is running | Wake someone |
| `ticket` | Something is degraded or heading somewhere bad, and the channel is still serving | Next working hours |

There is no `info` tier; section [7](#7-watched-but-not-alarmed) lists what is deliberately left to
dashboards.

---

## 3. Liveness: is the channel producing, and is it producing the programme?

### A0 node not scraped

```promql
up{job="open-origin"} == 0
```

`for: 2m`, **page**.

Eight missed scrapes at 15 s is the node, not the scrape. A node that stops exporting fires no other
rule, so this is the one that makes silence loud. **What to do:** the process, then the control
listener's bind, then the network path. `/healthz` stays 200 through a drain, so a node that answers
`/healthz` and not `/metrics` is a listener problem.

### A1 channel wholly on filler

```promql
open_origin_channel_state{state="FILLER"} == 1
```

`for: 2m`, **page**.

Nothing under about 9 s (`lossTimeout` in, `hysteresis` out) reaches this state, and 2 m excludes
encoder restarts and failovers that resolve in tens of seconds. CMAF-Ingest and hls-pull channels
enter later (user guide 6.1). **What it means:** the channel is working; the audience sees slate and
the fault is upstream. **What to do:** investigate the encoder or the contribution path. Do not
restart the origin: that drops the DVR window. If the feed came back and the channel did not, the
fill ends a full `hysteresis` after real media resumes.

A channel restart (a reload, an API edit, a switch-back) disconnects the encoder on the eRTMP, SRT
listener and CMAF-Ingest doors, and ffmpeg, `gst-launch-1.0` and `tsp` do not reconnect by
themselves: match the reapply's `rebuilt=` line to the span's first `filler.opened` and restart the
encoder.

How long it was on slate is on the timeline (`filler.opened` / `filler.closed`, each with `at=`, the
grid boundary), or in the log without a timeline adapter:

```sh
grep 'msg="timeline event"' node.log | grep -E 'type=(filler\.|segment\.concealed)'
```

The slate's `No input HH:MM:SS` counts from the current Configuration's span and resets on a format
change or a node restart, so do not read the screen for the length of the night.

### A2 one rendition on filler

```promql
sum by (channel, track) (rate(open_origin_segments_filled_total[5m])) > 0
unless on (channel) open_origin_channel_state{state="FILLER"} == 1
```

`for: 10m`, **ticket**.

Partial loss (ADR-0012): a player falls back to another rendition, so this is a quality ticket. The
`unless` keeps a whole-channel outage from ticketing once per rendition. **What to do:**
`open_origin_track_missing` names the rendition; fix that leg's encoder. `filler.maxDuration` never
fires on a partial loss.

### A3 channel declared dead

```promql
open_origin_filler_max_duration_exceeded == 1
```

No `for:`, **page**.

The threshold is the operator's own `filler.maxDuration`, so no `for:` is added to it. Slate keeps
going out and the state stays `FILLER`; this alarm is the whole dead-channel declaration. **What to
do:** A1's investigation, escalated. Taking the channel off air is an operator act.

### A4 on filler with no deadline

```promql
open_origin_channel_state_time_seconds{state="FILLER"} > 3600
unless on (channel) open_origin_filler_max_duration_exceeded == 1
```

No `for:`, **page**.

`filler.maxDuration` defaults to never, so a channel on the default has no A3: this is its fallback.
An hour is longer than a junction, a rain fade or a maintenance window, and shorter than a shift.
**What to do:** A1's investigation, then give the channel a `filler.maxDuration` of its own.

### A5 a track stopped producing

```promql
open_origin_segment_freshness_seconds > 12
```

`for: 1m`, **page**.

12 s is 6·`d`: freshness sawtooths between 0 and `d` on a healthy *or filled* track, and six segment
durations is clear of scrape-phase noise while still under the live window. **What it means:** the
packager stopped, not the encoder: the fill did not run, the store refused the write, or the stage
chain is wedged. This is the only rule that fires when filler itself is broken. **What to do:**
`/api/streams` for the lifecycle, [A13](#a13-restart-storm) for a storm, and whether the codec is
fillable: AV1 and interlaced HEVC are not, and on those this rule and
[A6](#a6-unfillable-deadline-misses) fire on an ordinary outage.

## 4. Holes: positions the timeline cannot answer for

### A6 unfillable deadline misses

```promql
increase(open_origin_segments_missed_deadline_total[10m]) >= 2
or
open_origin_segments_missed_deadline_total >= 2
and count_over_time(open_origin_segments_missed_deadline_total[10m])
  < on (instance, job) group_left sum_over_time(up[10m])
or
(
  (
    increase(open_origin_segments_missed_deadline_total[10m]) > 0
    or
    open_origin_segments_missed_deadline_total
    and count_over_time(open_origin_segments_missed_deadline_total[10m])
      < on (instance, job) group_left sum_over_time(up[10m])
  )
  unless
  (
    (
      increase(open_origin_segments_filled_total[10m]) > 0
      or
      open_origin_segments_filled_total
      and count_over_time(open_origin_segments_filled_total[10m])
        < on (instance, job) group_left sum_over_time(up[10m])
    )
    unless increase(open_origin_segments_filled_total[1m] offset 10m) > 0
  )
)
```

`for: 1m`, **ticket**.

Every miss but one per outage is a position the fill could not cover: `EXT-X-GAP` in HLS, absent
from DASH, 404 to a player. The exception is the position an outage lands in, counted at most once
per track and often not at all. The rule forgives exactly one miss on a track whose fill *began*
inside the same ten minutes (the `offset 10m` clause) and fires on two misses, on a miss with no fill
beside it, and on a miss beside a fill that began earlier. A track that goes down again within about
ten minutes of its last fill fires: a false positive the rule accepts, since no series counts
transits. The `for: 1m` covers a scrape that sees the step before the fill that forgives it. It is a
ticket: a hole is honestly marked.

**Two legitimate reasons it moves.**

1. **The channel cannot be filled**, so every outage moves it and this, not A1, is the outage alarm:
   a `segmentDuration` that does not fit the stream (not a whole number of frames, of 48 kHz audio
   ticks, or of 12.5 µs; the channel never opens a Configuration, user guide section 5), AV1, or an
   HEVC stream the slate encoder refuses by name (interlaced, transquant bypass, PCM, or tiles and
   wavefront together).
2. **`filler.lossTimeout` was written above 2·`d`.** The positions between the backstop's 2·`d` and
   the timeout go to the backstop: about `(lossTimeout − 2·d)/d` per track per outage. Raise the
   rule's `2` above the burst or return the timeout to its default.

**What to do otherwise.** On a fillable channel at the default timeout a firing is a defect: file the
channel, the track and the window.

### A7 spans the archive refused

```promql
increase(open_origin_segments_refused_total[15m]) > 0
or
open_origin_segments_refused_total > 0
and count_over_time(open_origin_segments_refused_total[15m])
  < on (instance, job) group_left sum_over_time(up[15m])
```

No `for:`, **ticket**.

The archive refused a span whose opening unit contradicted what the storage key already held (a
regressed number, or different bytes for a completed position): corruption upstream. The channel
drops the span and runs on (ING-12); this counter and a once-a-minute WARN with `sinceLast` and
`total` are the only evidence. Wire damage is [A10](#a10-sustained-ingest-loss)'s
(`edge="ingest-demux"`), a far-stepped timestamp is [A8](#a8-implausible-timestamps)'s, and a small
step back is the packager's `refusing a unit for a position already settled` WARN. B-frames a step
sent a position behind their own P frame are `edge="timing"`'s, with no log line (#2019). During an
input fault read A10, then A8.

**Lateness also reaches it.** A CMAF-Ingest encoder on `cmaf-ingest-tfdt` delivering more than 2·`d`
after its `tfdt` has its late audio refused here for as long as it runs; the door logs `a cmaf-ingest
fragment arrived further behind the wall clock than this channel's anchor allows` with `lagMs` and
`boundMs`; fix the encoder's clock or lookahead. An arrival-anchored source that returns late within
one session (a UDP or RTP sender gone silent, a stalled eRTMP or CMAF-Ingest session) is placed on
the anchor it left, and past the 2·`d` grace its positions' tails are refused here until the channel
re-anchors for another reason or restarts. Measured on UDP at `d` = 2 s over 42 s to two minutes of
lateness: 22 to 124 positions per track completed short, 22 to 62 audio segments refused. This is
accepted (ADR-0008's addendum of 2026-10-12). A return on a new session re-anchors instead
([A18](#a18-re-anchor-churn), or [A26](#a26-media-this-node-could-not-anchor) on a non-reference leg).

**What to do.** Look at the source.

### A8 implausible timestamps

```promql
increase(open_origin_pts_implausible_total[15m]) >= 11
or
open_origin_pts_implausible_total >= 11
and count_over_time(open_origin_pts_implausible_total[15m])
  < on (instance, job) group_left sum_over_time(up[15m])
```

No `for:`, **ticket**.

The plausibility clamp, and the pacer's `MaxLead`, refuse one unit at a time; a corrupt burst is tens
of units, so ten in fifteen minutes is above single-packet noise. "More than ten" is `>= 11` because
`increase()` extrapolates upward (a Prometheus with under about four minutes of samples can still read
ten as 11). Below the 60 s clamp it also counts three more: a unit whose PTS and DTS are a segment
or more apart; a lone unit that left its neighbours' timeline by more than half a segment; and a
unit on the decode time its track placed last, unless it opens a new parameter-set epoch, as a
redundancy switch's IDR does (#1702; the user's decision of 2026-11-09 on #1715). Each is dropped,
and a dropped reference frame holds the picture to the end of its GOP. On an eRTMP input that last
one is not refused here: it is passed on and counted on `open_origin_ingest_dts_repeats_total`, and
the packager drops an audio repeat on `open_origin_dropped_units_total{edge="packager"}` and ends a
video repeat's position early, the rest concealed (#1786; the user's decision of 2026-11-10).
Still placed uncounted: a flip on the first unit after a silence, on the only unit a re-anchor
releases, or on that track's next unit; duplicates re-delivered from behind the last unit placed
go to the packager's settled-position WARN.
A ladder leg whose encoder restarted alone is [A26](#a26-media-this-node-could-not-anchor)'s, not
this.

**What to do.** Identify the track: its timestamps are corrupt upstream, or, on an arrival-anchored
channel, its encoder clock runs fast enough for `MaxLead` to refuse it ([A16](#a16-ingest-clock-skew)).

## 5. Edges, storage and supervision

### A10 sustained ingest loss

```promql
rate(open_origin_dropped_units_total{edge="ingest-demux"}[5m]) > 3
```

`for: 15m`, **ticket**.

The ingest→demux edge drops by policy (ING-11), so a lossy network moves it. The edge below the
merge, `open_origin_dropped_units_total{edge="demux-trunk"}`, blocks instead and always reads 0. On RTP
and SRT a lost datagram counts once as the gap, and once more for each track whose frame in progress
it tore, which the demuxer drops at the continuity break that follows (#2279). So each loss counts
at least twice, and three a second is roughly a quarter of a percent of a 6 Mbit/s stream in
7-packet datagrams, or less when a datagram tears a video and an audio frame: recompute it for other
bitrates, and read the value as a trend. **On plain UDP this rule is close to blind**: UDP has no
sequence number, so network loss shows only where a continuity break tears a frame, one count per
break, beside the WARN `a continuity-counter break on this input dropped the frame in progress`.
That is a lower bound on frames lost: a lost packet that held a frame's start loses the frame held
before it and the next one, and counts one; on audio the frame is a PES, which can carry several AAC
frames. On every transport-stream input, a silence of over a second within one session (a UDP or RTP
feed that stops and resumes, or an SRT connection that stays open) drops the frame each track held
when it went quiet, at most one per track, and counts them when the input resumes, beside the WARN
`an arrival gap on this input dropped the frame in progress` (#2286). So every such loss of over a
second moves this edge. A shorter cut the counter cannot see counts nothing, and shows as concealment
instead.

**What to do.** The contribution network. `open_origin_ingest_jitter_seconds`,
`open_origin_ingest_reordered_packets_total`, `open_origin_ingest_bitrate_bps`,
`open_origin_ingest_datagrams_per_second` and `open_origin_ingest_rate_age_seconds` say whether the input
is bursty, reordering or delivering less. One stray 28-byte datagram every 5 s on a UDP input is a
neighbouring RTP input's RTCP on port + 1: move one input.

**SRT inputs on many channels.** Every SRT connection shares the door's one UDP socket, and a socket
too small for the door's traffic loses media on every channel at once, with the network clean
(#1359). The door asks for 12,288,000 bytes, libsrt's default, and the OS clamps the ask to its cap.
The INFO line `the srt door bound its socket` at start gives `receive_buffer_asked_bytes` and
`receive_buffer_granted_bytes`. Linux doubles what it took, as its allowance for overhead, and
reports that, so a default `net.core.rmem_max` of 212,992 reads as 425,984; macOS caps at
`kern.ipc.maxsockbuf` (8,388,608 by default). A grant below the ask is the cap: raise
`net.core.rmem_max` (Linux) or `kern.ipc.maxsockbuf` (macOS) and restart the node. On a host that
drops, `netstat -su` counts the drops as receive buffer errors (Linux) or "dropped due to full
socket buffers" (macOS).

**UDP and RTP inputs.** Each input asks for a 4 MiB receive buffer at bind. A grant below the ask
logs one WARN per input, `udp receive buffer smaller than requested`, with `requested_bytes`,
`granted_bytes` and `sysctl=net.core.rmem_max` (#2266), and
`open_origin_ingest_udp_receive_buffer_bytes{channel,input}` holds the read-back. Both carry the
figure as the kernel reports it, doubled on Linux as above, so a full grant there reads 8,388,608
and the default cap 425,984. Raise `net.core.rmem_max` to at least 4,194,304 and restart the node.
A takeover's hand-off connection asks for the same 4 MiB send buffer per forwarded input; a grant
below the ask logs one WARN, `hand-off send buffer smaller than requested`, with
`sysctl=net.core.wmem_max` (#2314). Raise `net.core.wmem_max` beside `rmem_max`; macOS grants two
inputs' 8 MiB and caps a third at `kern.ipc.maxsockbuf`.

**SRT loss before the first packet.** On an SRT input `ingest-demux` counts the sequence numbers
skipped between one delivered packet and the next. A hole ahead of a connection's first delivered
packet, such as loss in a burst at connect, is not counted, because gosrt v0.15.0 keeps the
connection's initial sequence number private. Until gosrt exposes it (#1359, criterion 3, owed; #1745), the
count starts at the first delivered packet and undercounts a bad start.
gosrt's own count of the holes its receiver skipped, `PktRecvLost`, does include that hole: with a
connection's first data packet withheld it read 1 where `ingest-demux` read 0, in 3 runs of 3
(#2249; gosrt v0.15.0 `congestion/live/receive.go:105`, `:612-614`). So
`open_origin_ingest_srt_recv_dropped_total`, which reads `PktRecvLost`, counts a start hole that
`open_origin_dropped_units_total{edge="ingest-demux"}` does not.

**SRT latency on a long path.** An SRT input's negotiated latency (`srt_latency_ms` in
`/api/streams`) is the whole window in which a lost packet can be retransmitted, so it has to cover
the path. Haivision's SRT guide sizes it as a multiple of the round trip: about 4 × RTT on a network
with little loss, and more as loss grows
(<https://doc.haivision.com/SRT/1.5.3/Haivision/rtt-multiplier>). Since gosrt v0.13.0 (#1359), the
node holds a packet exactly that latency past its arrival, as libsrt does. Before it, the two modes
were off in opposite directions. The listener door held each packet for the sender's handshake time
on top of the latency, at least one round trip, so a latency sized below the path was partly
covered. A caller held it for less than the latency, by about two round trips (measured against a
gosrt peer), so on a long path it had little or no window at all. A latency too short for the path
shows here as holes on `edge="ingest-demux"` while the input stays connected and the path loses
packets. Raise `listeners.srt.latency`, the input's `address.latency` for a caller, or the sender's
own, towards 4 × RTT: the larger end wins.

A higher latency also holds more packets. Since gosrt v0.15.0 a connection holds at most 8192 between
arrival and delivery, libsrt's default, which at the usual 1316 bytes a packet is 86 Mbit: 43 Mbit/s
at a latency of 2 s, 10 Mbit/s at 8 s. A packet past that is dropped, and one no retransmission
replaces in time shows as the same holes. A latency above 65.535 s, the most an SRT handshake
carries, is refused when the door binds or the caller dials.

### A28 media discarded continuously

```promql
sum without (track) (
  increase(open_origin_dropped_units_total{edge=~"timing-reanchor|timing|sink|packager|cmaf-ingest|ertmp-ingest|ts-ingest|hls-pull"}[5m])
) > 0
```

`for: 30m`, **ticket**.

Each stage edge counts one stage's deliberate discard, and an event costs one burst and stops. An
edge that moves in every five-minute window for half an hour is a stage discarding continuously.
Known shapes:
- on `sink`: a quarantined format epoch, or a track a `degraded` start opened without (about 47 units
  a second for 48 kHz AAC);
- on `ts-ingest`, `track=""`: a sender `allowSources` does not name;
- on `hls-pull`: an audio track whose segments are not a whole number of milliseconds under a
  millisecond PDT. That one stays firing for as long as the channel runs.

[A10](#a10-sustained-ingest-loss) and [A18](#a18-re-anchor-churn) move `packager` and
`timing-reanchor` too: read them first. A `packager` climb at a hole has one `packager: a hole
inside a position` WARN per track and position beside it, naming the position. An input whose late
returns keep staying on the map in force (#1421) moves `timing-reanchor` with neither: the metrics
table's row for it describes that return.

**What to do.** `sum by (track) (rate(open_origin_dropped_units_total{channel="<channel>",edge="<edge>"}[5m]))`
names the track. On any other edge, with no other rule firing, file the channel, edge, track and
window.

### A11 spill tier refusing packs

```promql
increase(open_origin_spill_packs_refused_total[30m]) > 0
or
open_origin_spill_packs_refused_total > 0
and count_over_time(open_origin_spill_packs_refused_total[30m])
  < on (instance, job) group_left sum_over_time(up[30m])
```

No `for:`, **ticket**.

At its quota the spill tier refuses the pack being written rather than evicting (eviction belongs to
`window`), so the first refusal is the tier failing, and refusals then arrive on every roll. Liveness
is unaffected; what is lost is how far back a viewer can seek. **What to do:** raise
`node.segdirQuota`, shorten `channel.window`, or add volume. [A12](#a12-time-shift-depth-below-the-window)
does not move when a pack is refused.

**If the node is killed while this has fired.** A refused position stays in the RAM ring, which
serves it, and is logged as a closed missing span when the ring lets it go, two partitions later, or
at the node's last commit (a clean stop's or a takeover's). A SIGKILL or a crash has no last commit,
so the refused positions still in the ring, up to two partitions per track, are listed by the next
start with no gap mark (the start's own mark covers one position per track). After it, a request for
a start-over or catch-up segment the manifest lists answers 404, with nothing on the spill
read-failure counter. Neither stop keeps the media, but both keep its gap mark: while this alert
fires, end the node with SIGTERM (its `drainTimeout` sized as [§13](#13-draining-a-node) says, or the
supervisor's SIGKILL undoes it) or hand over with `--takeover` (the new process refuses on the same
full volume).

### A12 time shift depth below the window

```promql
open_origin_time_shift_depth_seconds < 60
```

`for: 15m`, **ticket**.

The gauge is the janitor's retention arithmetic, `(ceil(W/S)+1)·S` for window `W` and partition
`S` = K·d. It is never below the configured window, so a firing means the window in force is under
a minute (a reapply shortened it, or it was never 60). It is not the servable depth: refused packs
are A11's, and a minted restart's manifests advertise less than this gauge reads with no rule to see
it. At `d` = 2 s a window of 41–59 s reads 60 or 70 and never fires. A deployment that changed
`window` must change this 60. **What to do:** compare the configured `window` with 60, and retune or
correct.

### A13 restart storm

```promql
increase(open_origin_channel_restarts_total[10m]) >= 3
```

No `for:`, **ticket**.

The supervisor's own window and three of the five restarts it allows: two attempts of warning
before [A14](#a14-channel-given-up). **What to do:** `/api/streams` carries the failure reason; a
scheduled-looking storm is usually configuration (a wrong port or group). `the deadline backstop did
not catch up` is one tick finding more of a track's positions overdue than `window` holds (⌈`window`
÷ `d`⌉ with the `window` the channel started with, 30 at the defaults): the process stalled for longer
than the window. An MSE player that went
fatal mid-storm stays dead until reloaded. Each restart costs the seconds between failure and
recovery, marked as a gap.

### A14 channel given up

```promql
open_origin_channel_lifecycle{lifecycle="failed"} == 1
```

No `for:`, **page**.

`failed` is terminal and the restart counter has stopped, so only the gauge sees it. A channel also
fails at once, with no restart, on an input it cannot package as configured, such as a keyframe
interval that does not divide `segmentDuration` (TIME-9; `reason` names the track and both numbers),
counted once per refused track on `open_origin_units_unanchorable_total{reason="gop-off-grid"}`, so a
GOP refusal can be counted apart from a restart storm. **What to do:** fix the cause, then `SIGHUP`
to re-admit. A failed or stopped channel's store is released one window after it fails, so a later
re-admit starts empty.

### A15 readiness flapping

```promql
changes((max by (instance) (open_origin_channel_state{state="LIVE"}))[30m:1m]) > 4
```

No `for:`, **ticket**.

The metric shadow of `/readyz` under the default `node` policy: some channel `LIVE`. If your
balancer's probe results are scraped, prefer them. `FILLER` is not ready (MON-14); under
`readiness.policy: freshness` change the selector. Five crossings in thirty minutes is past anything
the flap guard explains, and each crossing moves the node in or out of the pool. A dip between two
minute marks is not counted. **What to do:** find the channel whose production is intermittent.

## 6. Timing and delivery

### A16 ingest clock skew

```promql
abs(open_origin_ingest_clock_skew_seconds) > 5     # for: 10m, ticket
open_origin_ingest_clock_skew_seconds < -30        # for: 2m,  page
```

Both numbers come from the timing stage's 60 s plausibility clamp. **5 s** is the first reading
ordinary jitter does not explain, held 10 m so a stall or burst does not trip it; nothing corrects a
drifting clock (ADR-0008's 2026-10-12 addendum), so drift alone gets here in time. **−30 s** is half
the clamp on the behind side: a slow clock walks on to −60 s, where units are refused and the stage
re-anchors. A slow clock already loses positions' tails at the 2·`d` grace, long before either
alarm. **Ahead, nothing pages:** the pacer refuses units leading the clock by more than 30 s
(`defaultMaxLead`, counted on [A8](#a8-implausible-timestamps)), so the gauge stops near 30 s, the
stage re-anchors (`open_origin_reanchors_total{cause="timeline"}`), the held media is discarded on
`open_origin_dropped_units_total{edge="timing-reanchor"}`, and the programme skips about 30 s every
30 s of lead. That skip is accepted (ADR-0008's note of 2026-10-16); the 5 s ticket on the ahead side
for a real source is the trigger to revisit it.

**What to do.** Read `open_origin_node_clock_slew_ppm` to tell the encoder's clock from this node's
([Reading the clock series](#reading-the-clock-series)), fix NTP on the one that moves, then restart
the channel to re-anchor. NTP settles which position the anchoring keyframe opens, not where a frame
sits within it (that is [Reading the input's shape](#reading-the-inputs-shape)).

On `anchorSource: cmaf-ingest-tfdt` the clamp does not apply and the gauge reads delivery latency,
not the clock; `timeline_inherited` in `/api/streams` says which inputs those are. To exclude them:

```promql
abs(open_origin_ingest_clock_skew_seconds)
  unless on (channel) open_origin_channel_anchor_nondeterministic{source="cmaf-ingest-tfdt"} == 0
```

### Reading the input's shape

Four series say what a video track's timestamps look like before they cost anything, and a fifth
what any track's do on eRTMP. One is alarmed, [A29](#a29-pts-residual-past-2-ms), and the node acts
on none. A step does not show here: on the reference video it is an [A18](#a18-re-anchor-churn)
re-anchor, and on another leg an [A26](#a26-media-this-node-could-not-anchor) refusal. The
half-frame line depends on the frame rate, which no series carries, so scope any rule to channels
of one rate.

- **`open_origin_ingest_pts_residual_seconds{track,side}`**: each frame's distance from the nearest
  lattice slot, at most half a frame; a clean feed fills `side="late"`'s `le="0.0005"` bucket only.
  RTMP's whole-millisecond stamps reach just under 1 ms. The residual is the frame's stamp against
  the anchoring keyframe's, so stamps each up to 1 ms off either way reach 2 ms. Past 2 ms, the
  stamps are coarser than the millisecond-stamp line's 1 ms, or the rate is off the declared one
  over a long GOP; up to half a frame that is still inside the jitter clause:
  [A29](#a29-pts-residual-past-2-ms).
  On an inherited timeline (`hls-program-date-time`, `cmaf-ingest-tfdt`) it is kept, though no cut
  rule reads it there: it is the encoder's own stamps against the declared rate's lattice, so a
  clean feed reads 0, filling `side="late"`'s first bucket with one sample per frame (about
  180,000 an hour per track at 50 fps), and a residual there says the stamps are coarse or the
  rate is off the declared one.
- **`open_origin_ingest_frame_noise_seconds{track}`**: σ of the residuals frame to frame. When 3σ
  reaches half a frame the node logs `timing: the input's frame-to-frame noise reached half a frame`
  (and `fell back below half a frame`); past it the cut rule cannot tell jitter from a jump. Fix the
  encoder's timestamping. No rule reads it: half a frame is 20 ms at 25 fps and 8.3 ms at 60 fps,
  and without a rate on the series one threshold is wrong for every rate but one. The WARN is the
  signal; on a fleet of one rate, alarm on `3 * open_origin_ingest_frame_noise_seconds` reaching half
  its frame.
- **`open_origin_ingest_jumps_within_noise_total{track}`**: jumps the noise band would have absorbed;
  each still opened an Interval. Most of A18's count landing here means the re-anchors are jitter.
- **`open_origin_ingest_dts_repeats_total{track}`**: units an eRTMP input sent on the decode time its
  track sent last, passed on by the anchoring stage (#1786). The sender's muxer clamped a late
  frame's stamp to the last one it wrote, as GStreamer's `flvmux` does after a re-publish; on another
  transport the unit is refused on [A8](#a8-implausible-timestamps). The packager cannot write two
  samples at one decode time: an audio repeat is dropped on `open_origin_dropped_units_total{edge="packager"}`,
  and a video repeat conceals the rest of its position. The sender is lawful and there is nothing to
  do on the node.
- **`open_origin_output_identity_violations_total{track,identity}`**: positions this node wrote that
  break `tfdt-chain` (TIME-3) or `extinf-sum` (RFC 8216 §4.3.2.1) with no timeline row explaining
  them. Always 0; an increment is a packager defect: file it with the WARN line and the segment.

With no `frameRate` declared, a channel on a quantised clock (millisecond stamps on a finer one, such
as an RTMP publish remuxed to TS) whose anchoring track's first 60 steps after its IDR fit no
broadcast rate logs `timing: the anchoring track's steps fit no broadcast frame rate` once and locks
the rate nearest their mean, so its grid is approximate. When `segmentDuration` is not whole frames
at that rate, no grid is built: this line is not logged, the refusal `the rate is not adopted` names
the rate and a duration that fits, and the channel fails once it holds MaxHeld units. Declare
`frameRate`, or fix the encoder's timestamping.

### A17 audio video drift

```promql
open_origin_av_drift_seconds > 0.1
```

`for: 10m`, **ticket**.

The series is the difference between the reference audio's and video's anchoring skews, not a
perceived lip-sync error, so 100 ms is set above EBU R37's 40/60 ms to stay clear of its own noise.
The video's skew is read on its decode time, so B-frame reorder does not count. For the same reason
the gauge cannot see a video-only composition offset: pictures whose PTS moves later while their
DTS stays put read as reorder, not drift.
It exists on `arrival-time` channels only. On an inherited timeline (`hls-program-date-time`,
`cmaf-ingest-tfdt`) every unit of an object carries the instant the whole object came in, so the
difference would be the phase between the audio and video objects plus how far apart the two
tracks' latest units sit within them (a 0.39 s median on one hls-pull trial channel), not lip-sync.
The node reports none there, a restart onto such an anchor drops the last reading, and the
console's A/V drift trend for such a channel holds no point.
One offset is accepted: on an arrival-anchored channel whose audio timeline alone restarts on a
drifting clock, the re-mapped audio sits the drift since the anchor off its pictures until the next
channel re-anchor (150 ms after fifty minutes at 50 ppm; developer guide §8.15). **What to do:** play
the channel. If it is in sync, change this number.

Beside it, with no alert, `open_origin_track_offset_seconds{channel,track}` reads where the node put
each track against the channel's timing reference track, later positive, with no arrival noise: on
`arrival-time`, how far the track's map places a timestamp from the reference's; on
`hls-program-date-time`, how far the node moved the track off its own PDT (a video onto a whole
segment, an audio by its session's latest video move, unmoved when its input declares no video)
less how far it moved the reference off its. The reference reads 0.
It reports every move the node made off the source's own timing, corrections included: a track
whose timestamps stepped alone, or an audio that follows its video across a step, reads the
correction, and a track the node put out of lip sync reads that too (#2355). Play the channel to
tell a correction from a fault. A source whose tracks are apart before the node is not in it. On
`cmaf-ingest-tfdt` the gauge is absent: the node does not move its tracks.

### A18 re-anchor churn

```promql
sum without (cause) (increase(open_origin_reanchors_total[1h])) >= 7
```

No `for:`, **ticket**.

Summed over `cause`: `rebind` (a new session back on the lost one's timeline) and `timeline` (every
other break). A re-anchor with no cause is counted `timeline` and logged as an ERROR, "the anchoring
stage opened an Interval with no re-anchor cause": report it. A 33-bit PTS wrap is not a re-anchor.
"More than six" is `>= 7` (see A8); the counter starts at 0, so there is no first-increment arm.

Each re-anchor is a discontinuity every player absorbs. The causes are an encoder restart, a PCR
break, an eRTMP republish under `republish: "replace"`, a redundancy switch between two encoders, a
late return on a new session, and a key frame landing off its position's boundary after a hidden
step (one position lost as `EXT-X-GAP`). Two of them are operator actions. A ladder leg that steps
alone is not one (ADR-0012). The accepted limits are the user guide's
[Input requirements](user-guide.md#input-requirements).

**What to do.** The encoder or the contribution link. Each re-anchor is logged with its interval ID;
look for a `SourceRepublished` or `SourceSwitched` beside it. What a switch costs is user guide 6.9.

### A19 format churn

```promql
increase(open_origin_format_changes_total[1h]) >= 4
or
open_origin_format_changes_total >= 4
and count_over_time(open_origin_format_changes_total[1h])
  < on (instance, job) group_left sum_over_time(up[1h])
```

No `for:`, **ticket**.

A parameter-set change after the opening epoch is an encoder reconfiguring mid-stream; a reconnect's
restated epoch is not counted. Changes that cannot be absorbed open a new Configuration, a new
`configID` in every URL. The counter is the TS demuxer's, so CMAF-Ingest and eRTMP channels never
fire it. **What to do:** pin the encoder's output format.

### A25 anchor not deterministic

```promql
max_over_time(open_origin_channel_anchor_nondeterministic{source="cmaf-ingest-tfdt"}[5m]) > 0
```

No `for:`, **ticket**.

**This rule cannot fire in this build** ([section 8](#8-conditions-that-cannot-fire-in-this-build)).
A 1 under `cmaf-ingest-tfdt` would mean a channel that declared the deterministic anchor numbers its
segments from an IDR's arrival instead, so two nodes can differ by one segment (ADR-0002).
`{source="arrival-time"}` is constantly 1 and is not a condition. (The number is the next free one;
rules are never renumbered, because every `runbook_url` is built from it.)

**Check the encoder's timeline first.** On this anchor a position is `tfdt / d` from the Unix epoch,
so an encoder counting from zero is refused at its first fragment with
`open_origin_ingest_refusals_total{transport="cmaf-ingest",reason="tfdt-not-wallclock"}`. Its
companions are `reason="off-grid"` and `reason="not-sync-start"`. On `arrival-time` the same
encoder shows as a channel restarting with `the deadline backstop did not catch up`. The fix is a
wall-clock-derived timeline. `open_origin_ingest_dts_recurrences_total` is the other series that says
a channel runs on an assumption (section 7).

### A26 media this node could not anchor

```promql
increase(open_origin_units_unanchorable_total{reason!="gop-off-grid"}[5m]) > 0
or
open_origin_units_unanchorable_total{reason!="gop-off-grid"} > 0
and count_over_time(open_origin_units_unanchorable_total{reason!="gop-off-grid"}[5m])
  < on (instance, job) group_left sum_over_time(up[5m])
```

No `for:`, **ticket**.

Units whose timestamps agree with each other and still could not be used: a corroborated run held to
the evidence buffer's bound (256 units, or the units the track carries over two segments plus the
debounce where that is more) or still held when the input ends, a ladder leg's held run the
reference's re-anchor leaves off the new map too, or a ladder leg outside the band for a whole
segment. A8 says the timestamps are wrong; this says they are consistent and off the map. Nothing
fires it singly, so any reading is the event. All of these count under `reason="off-map"`; the series' other reason,
`gop-off-grid`, is a channel failed on its keyframe interval, which is A14's and not read here.

**Usually a video leg other than the reference video** (the first declared video track, by input
name), whose encoder restarted alone or whose keyframes sit more than half a frame early or a frame
late against the map. The WARN `a rendition's keyframes do not open the positions the channel's map
gives them` names the leg and the offset, the leg's media is refused here until its keyframes open
their positions again (an INFO line), and the channel reads `DEGRADED` with that rendition gapped.
Its siblings lose nothing. A rendition off the grid from its first segment stops the channel instead
(PKG-6). **An audio track here is a defect**: audio is re-mapped on its own, and is refused only when
no per-track map can be built.

**Media delivered faster than real time** is another cause: a burst that crosses the reference's
re-anchor refuses the lower leg, from about 5 s when it starts at the feed's start, and the count
depends on where the burst sits; a burst that ends before the reference's first keyframe, and paced
delivery, refuse none (figures: `docs/internal/reanchor-burst-refusal-2026-11-12.md`). It is a known
limit (#1872); a replayed capture or a post-stall burst is the usual source, as in the "faster than
real time" readings of the metric tables below.

**What to do.** For video, look at that leg's encoder (or the reference's, if the reference stepped):
every input of a channel must share the reference's clock. For audio, file the channel, track and
window.

### A29 PTS residual past 2 ms

```promql
1 - sum without (side, le) (rate(open_origin_ingest_pts_residual_seconds_bucket{le="0.002"}[10m]))
  / sum without (side) (rate(open_origin_ingest_pts_residual_seconds_count[10m]))
  > 0
```

`for: 10m`, **ticket**.

A know-your-input ticket, tighter than the contract: any share of a video track's frames more than
2 ms off their lattice slot ([Reading the input's shape](#reading-the-inputs-shape)). Stamps up to
half a frame off (20 ms at 25 fps) are inside the contract's jitter clause
([user guide](user-guide.md#input-requirements); ADR-0008's 2026-10-28 addendum), and the node
absorbs them. **Why 2 ms, and why any share:** the line is the millisecond-stamp row's 1 ms read
twice, because the residual is the difference of two stamps, the frame's and the anchoring
keyframe's. A feed whose stamps stay within that row puts none past 2 ms: the residual lane's ±1 ms
jitter arm (`TestTheResidualHistogramReadsTheInput`, at `9e2f087e`) put 17.9 % of its residuals past
1 ms and none past 2 ms, and its clean arm none past 0.5 ms. So the share is `> 0`, and no rate is
tuned on a rig. `for: 10m` and the ticket are [A16](#a16-ingest-clock-skew)'s and
[A17](#a17-audio-video-drift)'s: the node acts on no residual and the channel is still serving. One
stray frame does not ticket: it holds the share above 0 for less than the 10 m window, and so for
less than the `for:`.

**What to do.** Read the track's buckets and `open_origin_ingest_frame_noise_seconds` to see how far
out the frames sit. Two causes reach here. An encoder or a muxer stamping on a clock coarser than
1 ms: fix its timestamping. Or a frame rate off the channel's declared one (accepted, TIME-5) over a
long GOP, whose residual walks away from each keyframe: 29.97 fps into a channel declared 30 reached
1.97 ms at GOP 60, and by the same arithmetic reaches about 4 ms at GOP 120; declare the rate the
encoder sends. The re-anchors such a feed causes show on [A18](#a18-re-anchor-churn), and
`open_origin_ingest_jumps_within_noise_total` says how many of them were jitter.

### A20 delivery server errors

```promql
  sum by (instance) (rate(open_origin_delivery_requests_total{code=~"5.."}[5m]))
/ sum by (instance) (rate(open_origin_delivery_requests_total[5m]))
> 0.01
```

`for: 10m`, **page**.

A ratio, because the audience volume swings by orders of magnitude, and 1 % is already visible to
viewers; the origin has no legitimate 5xx. 404 is excluded: a position marked `EXT-X-GAP` answers 404
by design, and [A6](#a6-unfillable-deadline-misses) measures holes at the source. No first-increment
arm: a ratio held ten minutes keeps counting after a child's first scrape. **What to do:** the node's
logs, narrowed by `kind` (`manifest`, `init`, `media`, `image`, `programmes`).

### A21 control listener errors

```promql
sum by (instance) (
  rate(open_origin_control_requests_total{code=~"5..", code!="503"}[15m]) > 0
  or
  open_origin_control_requests_total{code=~"5..", code!="503"} > 0
  and count_over_time(open_origin_control_requests_total{code=~"5..", code!="503"}[15m])
    < on (instance, job) group_left sum_over_time(up[15m])
) > 0
```

No `for:`, **ticket**.

The arm sits inside the sum because `code` children are born on their first request, and the `rate()`
is filtered to `> 0` so an idle child does not hide it. 503 is excluded (section
[1](#the-503-trap)). No control handler has a legitimate 5xx: caller mistakes are 4xx, and the
console's trends routes answer a Prometheus that is down, slow or too young as a 200 with the
reason, so an open console raises nothing while Prometheus is down. The 5xx paths include the node
failing at its own configuration document (read, render, stage or write failing, 500): a read-only
or full disk, or a changed permission; the timeline unreadable (500 on the events and catch-up
routes); a programming fault, such as a route added without its transaction arm, `"%q is not a
transaction this node has"`, or a response that cannot be encoded (`internal error`, `evaluated: …`);
and a 5xx the delivery origin answers under `/origin/*`, which counts here as on its own listener. **What to do:** the logs; for an origin 5xx, follow
[A20](#a20-delivery-server-errors); [A22](#a22-thumbnail-decoder-panic) is the preview-specific
rule.

### A22 thumbnail decoder panic

```promql
increase(open_origin_preview_failures_total{reason="panic"}[1h]) > 0
or
open_origin_preview_failures_total{reason="panic"} > 0
and count_over_time(open_origin_preview_failures_total{reason="panic"}[1h])
  < on (instance, job) group_left sum_over_time(up[1h])
or
increase(open_origin_thumbnail_failures_total{reason="panic"}[1h]) > 0
or
open_origin_thumbnail_failures_total{reason="panic"} > 0
and count_over_time(open_origin_thumbnail_failures_total{reason="panic"}[1h])
  < on (instance, job) group_left sum_over_time(up[1h])
```

No `for:`, **ticket**.

A decoder panic is contained (its own goroutine, a `recover`, a counted failure and a 503; AD-4,
AD-5) and has no other symptom, which is why it needs a rule. The tile and preview readings both carry
`channel` (#1604), so the alert names the channel. The other `reason` values are standing properties of a channel, not faults:
`unsupported` (no decoder for the codec, depth or coding, ADR-0010/0014), `budget` (the deadline or a
structural ceiling) and `decode` (a bitstream the decoder rejected, which rises with corruption;
[A10](#a10-sustained-ingest-loss)).

**What to do.** Find the ERROR line: `the preview decoder panicked` or `the thumbnail decoder panicked`,
with `channel`, `codec`, `error` and, for a tile, `position`. Capture the newest IDR in that
channel's preview cell before the line's timestamp and reduce it into `internal/preview`'s fuzz
corpus. The tried-mark means the bytes cost one decode, so recovery is not evidence the defect is
gone.

## 7. Watched but not alarmed

Series for a dashboard, not a rule, and why.

| Series | Why it is not a rule |
|---|---|
| `open_origin_partition_evictions_total` | Climbs harmlessly with a spill tier (section [1](#the-eviction-trap)). |
| `open_origin_partition_resident_segments`, `open_origin_spill_resident_bytes` | Memory and capacity graphs; the condition is the refusal (A11). |
| `open_origin_partition_held_by_commit{channel,track}` | Partitions the RAM ring keeps past its hot tail because their pack's commit has not settled. 0 in steady state; above 0 is a commit stalled in its fsync, and it names why `open_origin_partition_resident_segments` is climbing. It returns to 0 at the first partition roll after the commit settles. A commit that then fails counts on `open_origin_spill_packs_refused_total` (A11). |
| `open_origin_spill_packs_total` | One per partition roll: a cadence. |
| `open_origin_spill_read_failures_total{channel,track}` | Reads of a committed pack that failed (a damaged index, a short file, a volume that will not open it). The viewer sees the same 404 as eviction, so this is the only series that tells a failing disk apart. Any increase is worth a look; the WARN `a spill pack does not read back` (or `a spill directory does not read`) names the path: check the volume (`dmesg`, SMART). |
| `open_origin_spill_segments_recovered_total` | Whole segments the start-up sweep kept out of the packs a previous run left with no commit footer, then committed. It moves once, at a start after a run that did not finish draining (killed, crashed, or a volume that refused a footer), and holds; nothing is left to act on. The WARN `a previous run left spill packs with no commit footer` beside it gives `segments_recovered` and `bytes_dropped`. |
| `open_origin_queue_depth` | Non-zero is the buffer working; its bound is a drop on the same edge. |
| `open_origin_channel_heartbeat_age_seconds` | Carries no content signal; A5 is the liveness question. |
| `open_origin_segments_produced_total` | Beside `segments_filled_total`, the share of a day on slate. |
| `open_origin_ingest_jitter_seconds`, `open_origin_ingest_reordered_packets_total` | A10's diagnostics; absent on plain UDP. |
| `open_origin_ingest_mux_delay_seconds{channel,input}` | MON-17: how far ahead of its PCR a transport-stream input sends each video frame (PTS − PCR at the PES start), a histogram the console shows as p95 per input. The sender's choice (ffmpeg's `-muxdelay`, 0.7 s by default; the frames behind a large IDR read lower), so no healthy value to name. A PCR break or wrap is not measured across. UDP, RTP and SRT only. |
| `open_origin_ingest_bitrate_bps`, `open_origin_ingest_datagrams_per_second`, `open_origin_ingest_rate_age_seconds` | The arrival meter on datagram transports; no healthy value to name. Read the age first: the bitrate holds its last reading on a silent input. |
| `open_origin_ingest_udp_receive_buffer_bytes{channel,input}` | A UDP or RTP input's socket receive buffer as the kernel read it back at bind: a setting of the host, doubled on Linux ([A10](#a10-sustained-ingest-loss)); below the ask, the input's WARN names the sysctl. |
| `open_origin_format_adoptions_total{channel,track,outcome}` | What the channel did about each format change: `absorbed` costs nothing, `adopted` is what A19 counts, `rate` is a frame rate that settled anew. |
| `open_origin_ingest_refusals_total{transport,reason}` | A door's ordinary work; the reason is the diagnosis ([below](#reading-a-doors-refusal-reasons)). |
| `open_origin_pull_fetch_failures_total{channel,input,object,reason}` | Requests an `hls-pull` origin did not serve, the other direction from refusals: never sum the two ([below](#reading-an-hls-pull-inputs-refusals-and-failed-requests)). |
| `open_origin_pull_hedges_total{channel,input,object,outcome}` | `hls-pull` requests with no headers after T/2, sent again on a new connection; `outcome` is `fresh`, `shared` or `neither` ([below](#reading-an-hls-pull-inputs-refusals-and-failed-requests)). |
| `open_origin_ingest_dial_rejections_total{channel,input,reason}` | An SRT caller's dials the peer rejected ([below](#reading-an-srt-callers-rejected-dials)). |
| `open_origin_ingest_srt_latency_seconds{channel,input}` | The TSBPD delay negotiated (the larger end wins): a setting, shown in `/api/streams` as `srt_latency_ms`. |
| `open_origin_ingest_srt_rtt_seconds{channel,input}`, `open_origin_ingest_srt_recv_dropped_total`, `open_origin_ingest_srt_recv_lost_total` | MON-17: an SRT connection's own RTT, read at each scrape, and its receiver's drops (too late for the latency window) and losses (missing, recovered or not), summed across reconnects. The console shows the RTT per input. A link property with no healthy value to name; a loss that is recovered costs nothing, a drop is also an `ingest-demux` gap. |
| `open_origin_ingest_oneway_latency_seconds{channel,input,source}` | MON-17: arrival less the sender's wall clock, from an RTP input's RTCP sender report (`rtcp-sr`) or a CMAF-ingest `prft` (`prft`), shown on the console per input. Only as true as both hosts' NTP sync (TIME-10), so no threshold; absent for a sender that stamps nothing. |
| `open_origin_input_active` | Which leg of a redundant group carries the channel (ING-13). Under `switchBack: "manual"` a channel stays on its standby until restarted. |
| `open_origin_ingest_dts_recurrences_total{channel,input,track}` | A redundant pair's DTS-equality merge seeing a DTS twice in its window: an assumption under stress, expected to stay absent. If it moves, read the encoder's restarts around the switch and check the segments either side for a skipped instant. |
| `open_origin_preview_decodes_total`, `open_origin_preview_decode_duration_milliseconds` | A cadence and a capacity graph; the condition is `reason="budget"`. |
| `open_origin_thumbnail_failures_total{channel,reason}` | Blank tiles. `panic` raises A22. `unsupported` on every tile is a codec the decoder cannot read (`thumbnails: false` stops the cost); `budget` is the tile's own decode overrunning the deadline, or the channel's own decode permit held past it by its preview or another of its tiles (#1604); `queue` is a feed faster than real time; `no_idr` is the encoder's GOP. A blank tile changes nothing a viewer plays. |
| `open_origin_tls_renewal_failures_total` | A24's diagnostic; certmagic retries. |
| `open_origin_timing_invariant_violations_total{channel,invariant}` | Exported only by a node with `node.timingInvariants: true`, as every live lane and field trial runs; absent on a release node. Units after which, and channel stops at which (each judged once), the timing stage's state broke an invariant (`A1` to `E2`, each stated in `internal/timing/invariants.go`); the first while one anchor is in force logs `timing: the stage's state breaks a timing invariant`. Nothing is refused. Always 0; an increment is a timing-stage defect: file it with the WARN line. A rule waits for one on a release node (#1678). |
| `open_origin_dropped_units_total{edge="timing-reanchor"}` | The cost of a re-anchor (up to about a GOP plus the mux's audio lead), of an audio re-map, or of a late return, after a cut, a stall or a fill, whose IDR stays on the map in force (#1421): that drops the video ahead of the first IDR the return delivers, under a GOP when that IDR is the return's first, more when it was lost, never audio, and moves no re-anchor counter, so frames here with `open_origin_reanchors_total` flat are that return, not a climb with no event. |
| `open_origin_dropped_units_total{edge="timing"}` | What the stage held at a pipeline end, the partial GOP before the first anchor, early audio below it, and B-frames a step sent a position behind their own P frame (#2019). A step back stays `packager`'s. |
| `open_origin_dropped_units_total{edge="sink"}` | Media for positions the fill wrote (at most two per return), media below a handover or past a stop (a takeover abandons the position it was writing, #2770), a restarted run's media for a position the volume already holds (once per restart, #2271), and a quarantined or not-yet-stated track's units. Each moves with its event; a climb with none is A28's. |
| `open_origin_dropped_units_total{edge="packager"}` | The rest of a position cut at a hole or a re-anchored IDR (GEN-8), a lost head, units for a settled position, and audio duplicates at one tick. Read it beside A10 and A18. |
| `open_origin_dropped_units_total{edge="cmaf-ingest"}`, `open_origin_dropped_units_total{edge="ertmp-ingest"}`, `open_origin_dropped_units_total{edge="ts-ingest"}` | What a door held when its session closed or its channel stopped, about one position at most; on a redundant input, also what a leg held at a cancel or switch. `ts-ingest`'s `track=""` series is datagrams `allowSources` refused. |
| `open_origin_dropped_units_total{edge="hls-pull"}` | Segments delivered past their deadline, and units that repeat media already offered. |
| `open_origin_node_clock_slew_ppm` | This host's clock discipline, read beside the skew gauge ([Reading the clock series](#reading-the-clock-series)). |
| `open_origin_schedule_age_seconds{channel}` | Seconds since the XMLTV file was last read good. Past twice `refresh`, `/api/streams` marks the programme `stale: true`: the external converter's fault, costing a stale now/next, not media. A file with no programme for the channel's id logs `the channel's schedule file holds no programme for its XMLTV channel`. |
| `open_origin_delivery_manifest_holds_total{protocol,outcome}` | Manifest requests held while nothing was listable yet. `expired` is a late first segment (A5); on a thumbnails channel it also rises at a start, for up to one sheet's span. `refused` is a request that met 1024 already held at once: it is answered the nothing-listed 404 immediately, with no hold. |
| `open_origin_control_request_duration_milliseconds`, `open_origin_delivery_request_duration_milliseconds` | Latency histograms: green while a channel is dead (MON-11). |

### Reading a stage edge per track

The eight stage edges carry a `track` label, one zero series per declared track; `ingest-demux` and
`demux-trunk` have one `track=""` series each. A unit is one access unit of its track, so convert
per track by its frame duration (40 ms at 25 fps video, 21.3 ms for 48 kHz AAC) and treat a sum over
`track` as a trend. A pipeline end costs about one position of each track's media on `sink` and on
`cmaf-ingest` (`internal/live/discardbounds_test.go`).

### Reading a door's refusal reasons

`open_origin_ingest_refusals_total{transport,reason}` counts every refusal. The WARN beside it logs the
first refusal of each reason per declared route, then at most once a minute with `sinceLast` and
`total`.

**The limiter's bounds**, `connections`, `attempts` and `bytes`, are off until configured, so a count
means somebody chose a number: check it before blaming the source. Read `attempts` first on a door
that went quiet: your own encoder reconnecting in a loop is refused like a stranger until its oldest
admitted attempt is a minute old. On SRT and eRTMP an attempt is a connection; on CMAF-Ingest it is a
source *turning up* (user guide 5, "The shared limiter"). A loss line ending `refused <n> bytes on
bytes` (on CMAF-Ingest, `a cmaf-ingest request was refused` with `reason=bytes`, `status=429`) is a
`bytesPerSecond` under the encoder's peak; a cut encoder usually exits, so restart it and size the
bound per door as the user guide says.

**Door clocks.** `idle` on `ertmp` is the door reaping a publisher silent for
`listeners.rtmp.idleTimeout` (5 s): an encoder wedged, or an uplink stalling longer than that (raise
the timeout). Two more clocks end a connection uncounted, visible only on `the input went away;
rebinding`: SRT's `readTimeout` (the channel's `lossTimeout` with no payload unless the door writes one; the encoder's source) and eRTMP's
`writeTimeout` (a publisher that stopped reading; off by default).

**`draining`** on any door is a new session that arrived while the node drains (503 on CMAF-Ingest);
the live ones are kept until their channel stops. Nothing to do: point the encoder at another node.

**Codec and format refusals** are a conversation with whoever runs the encoder:

| reason | what arrived | what to change |
|---|---|---|
| `unsupported-codec` | a codec this build does not package (AV1, VP9, Opus, FLAC, MP3, G.711, LPCM, MPEG-2 video, MPEG-1/2 audio, AAC in LATM, AC-4, or a CMAF sample entry other than `avc1`/`hvc1`/`mp4a`/`ac-3`/`ec-3`) | the codec |
| `init-unpackageable` | a packaged codec whose header cannot become an init: no parameter set, a layout outside mono and stereo, an AudioSpecificConfig naming HE-AAC (object type 5 or 29, on eRTMP's opening sequence header, CMAF-Ingest or HLS pull), an unholdable rate or size, or 1- or 2-byte NAL lengths on CMAF-Ingest | the encoder's parameters |
| `tracks` (eRTMP) | a second video or audio stream in one publish | one of each per publish |

They are 415 on CMAF-Ingest and drop the publish on eRTMP; the WARN carries the FourCC and the
`gate`. On SRT, UDP and RTP `unsupported-codec` drops one elementary stream, not the input: the
channel stays on air with that track missing ([A5](#a5-a-track-stopped-producing)). E-AC-3 cannot
arrive over eRTMP in this build. HE-AAC in ADTS over SRT, UDP and RTP is not refused: an ADTS header
cannot name it, so it is packaged as AAC-LC at the core rate, half the output rate, and gets no
slate (`slate: no filler for this track`, as 44.1 kHz does); a player whose decoder ignores SBR
plays only that core. Set the encoder to LC.

**CMAF-Ingest's own clocks:**

| reason | what happened | what to do |
|---|---|---|
| `idle` | a track silent for `sourceIdleTimeout` (8 s); every track past it reports the input gone | an outage, alarm on channel state; if the channel works, raise the bound above the fragment duration. A track idle alone keeps its session, so restarting it alone at a new timescale is refused `timescale-changed` until the whole encoder stops past the bound |
| `request-deadline` | `readTimeout` cut a request still arriving (408, nothing reported) | set `readTimeout: "0s"` on this door |
| `rebinding` | a request outwaited a rebind (503 with `Retry-After`) | nothing unless frequent |

**CMAF-Ingest's request reasons** are about the encoder's URL, credential or verb:

| reason | what happened | what to do |
|---|---|---|
| `path-empty` | the path is empty or the bare root, so it names no publishing point (400) | the encoder's publishing URL |
| `path-too-long` | a path over 1024 bytes, or with more segments after the input's prefix than the interface produces (400) | the publishing URL: a wrong or doubled one |
| `path-traversal` | a path with a `.` or `..` segment (400); refused so that two implementations cannot match one path two ways | the publishing URL |
| `path-unknown-channel` | no declared input's prefix matches the path (404) | the URL against the endpoints in the query under `route` below |
| `path-unknown-track` | the prefix matched and the object names no track the input declares (403) | the track name in the URL, against the input's declared tracks |
| `path-transport` | the prefix matched an input that is not `cmaf-ingest` (403); the composition root cannot produce it | nothing at the encoder: a defect to report |
| `unauthorized` | a missing, malformed or wrong credential (401); neither the credential nor which half was wrong is logged | the encoder's credential for this input |
| `method` | a request that is not a POST or a PUT (405) | the encoder's HTTP verb |
| `not-bound` | the input is declared and its channel has not bound yet: a node still starting, or a channel that is stopped (404) | start the channel, or retry once the node is up |

**CMAF-Ingest's segment reasons** (an `hls-pull` input counts them too). `fragment-too-large` and
`fragment-malformed` are in the hls-pull table below and mean the same here. The first three rows
are refused on a channel that declared the inherited anchor and so told the door what d is; the
fragment is dropped whole and the channel keeps running:

| reason | what happened | what to do |
|---|---|---|
| `off-grid` | a video fragment whose boundary is not a multiple of the segment duration (400); audio is not held to it | fragment on whole multiples of d at the encoder |
| `tfdt-not-wallclock` | the first fragment of a session has a `tfdt` more than ⌈`window` ÷ `d`⌉ positions (the `window` the channel started with; 30, 60 s, at the defaults) from the clock the channel judges positions on, which is this node's clock less what an `hls-pull` catch-up or listing holds it back by (400; on `hls-pull` a WARN `an hls-pull object was refused` and the segment's position lost): an encoder counting from zero, or media older than anything the channel lists | a wall-clock-derived timeline ([A25](#a25-anchor-not-deterministic)) |
| `not-sync-start` | a video fragment whose first sample is not a sync sample (400) | start every video fragment on an IDR |
| `no-init` | a fragment for a track whose CMAF header has not arrived (412) | send the track's CMAF header before its fragments |
| `timescale-unusable` | an init whose `mdhd` timescale is zero or negative (400) | the encoder's init |
| `box-too-large` | a box that is not an `mdat` and is over 256 KiB (400): a `moof` or `moov` no encoder produces | a broken or hostile peer, not the fragment duration: find what is posting |
| `box-not-allowed` | a box the door refuses to decode, at the top level or inside another, or boxes nested more than 8 deep (400); the WARN names the box, except for nesting, where it gives only the depth | the encoder's muxer |
| `too-many-samples` | a fragment declaring more samples than `sourceIdleTimeout` of E-AC-3 at 48 kHz, 187.5 a second (400), whatever its size in bytes: 1500 at the default 8 s, at most 4096: 4096 from about 22 s, with `sourceIdleTimeout: "0s"`, and on `hls-pull` | shorter fragments, or a `sourceIdleTimeout` above the longest fragment (fragments of more than 4096 samples are refused at any) |

**SRT and eRTMP door reasons**, beside `route`, `idle`, `draining`, `tracks`, `stopped`, `channel`,
`input` and `transport`:

| reason | what happened | what to do |
|---|---|---|
| `streamid` | SRT: a streamid that is no route: empty, too long, with a control character, or not shaped like one | the caller's streamid |
| `encryption` | SRT: a connection to an input with a passphrase made without encryption, refused before any key comparison; also a passphrase that did not apply | the encoder's passphrase |
| `peer` | SRT: a peer the input's source allowlist does not name | the allowlist, or the encoder's address |
| `republish` | SRT and eRTMP: a second connection for a route that already has one; the incumbent keeps the input, so a stolen key cannot take a live channel off air | stop the second sender; a reconnecting encoder of your own waits for its old connection to go (on eRTMP, `idle` reaps a silent one), or on eRTMP set the input's `republish: "replace"`, under which the new connection takes over instead of being refused |
| `stream-key` | eRTMP: a publish whose stream key matches no declared input on the app it named | the encoder's app and key |
| `play` | eRTMP: a player on a contribution door; delivery is the output's | point the player at the output: a misconfigured client, not a viewer |

**`route`** is a routing key no channel waits on. Read the keys the node actually waits on:

```sh
curl -s localhost:8080/api/streams |
  jq -r '.channels[] | .id as $c | .inputs[]? | "\($c)\t\(.name)\t\(.transport)\t\(.endpoint)"'
```

The other cause is a `strict` channel that missed its start deadline (five segments, 10 s at the default 2 s segment): it withdraws its
route,
and every later publish is refused `route` with no restart counted. Declare the channel's format
(user guide 6.5) or restart it once the encoder is up. The SRT door splits this into `stopped`,
`channel`, `input` and `transport`.

### Reading an hls-pull input's refusals and failed requests

An `hls-pull` input's refusals are `open_origin_ingest_refusals_total{transport="hls-pull"}`, under
the CMAF-Ingest segment reasons and these, each logged as `an hls-pull object was refused`. An
object that panicked under guard is counted `fragment-malformed` and logged at ERROR as `an hls-pull
object panicked under guard`, with the stack: a defect to report. A segment costs only itself; an init
is fetched again before each next segment, and its track carries no media while it keeps panicking.

| reason | what was refused | what to do |
|---|---|---|
| `host-not-allowed` | an object on a host other than the master's and `allowHosts` | add the host |
| `playlist-too-large` | over 16 MiB, or more segments than `window`/d plus three; while d is unread (no `segmentDuration` written) it counts as 1 s | a shorter origin window or a longer `window` |
| `playlist-malformed` | unparsable, the wrong kind, or no `EXT-X-MAP` | the origin's packager |
| `fragment-too-large` | a segment over the door's 16 MiB object budget | the origin's segmenter |
| `fragment-malformed` | a segment that ends inside a box or does not decode; an object that panicked under guard is logged at ERROR instead | the origin's segmenter; a panic is a defect to report |
| `no-rendition-under-cap` | no declared video at or under `maxBandwidth` | raise it, or declare a rendition under it |
| `rendition-unknown`, `rendition-ambiguous` | a `rendition` substring matching none, or several | a longer substring |
| `extinf-unequal` | selected renditions with more than one `EXTINF` | the origin's segmenter |
| `segment-duration-off-grid` | a written `segmentDuration` that does not divide the source's | leave it unset on `hls-program-date-time` |
| `pdt-missing` | a segment with no `EXT-X-PROGRAM-DATE-TIME` and no stamped segment before it in the same playlist read | the origin must print a PDT on the first segment it lists |
| `pdt-off-grid` | a PDT off its track's ticks, or a video PDT more than R (print resolution plus a tick, and for a derived PDT its EXTINF slack, the whole R capped at d/2) off the grid; or a video rendition moved onto the grid otherwise than another at the same position, the detail naming the other rendition and both moves (the audio follows one move; ADR-0015, 2026-11-25 amendment); judged per segment (ADR-0015 behaviour 2). A PDT drifting against `tfdt` is a long video outage: refused once the drift passes R, back only when it adds up to a whole segment | the origin's clock; a node restart does not help |
| `idle` | nothing served for three target durations; before the target duration is read, 3 × 8 s, whatever a CMAF-Ingest door declares | the origin or the path; all tracks idle reports the input lost |

First-read refusals hold the channel at `awaiting_first_read` and retry, so a fixed origin needs no
restart. While a read fails, the channel's `reason` in `/api/streams` and the console is
`awaiting_first_read: ` and the last failure's sentence, cut at 64 characters: a refusal's reason and
the start of its detail, or which fetch failed and how (`connect`, `timeout`, `http-4xx`, `http-5xx`),
the URL itself usually cut off. The whole sentence, with the failed request, is in the WARN `the
first read of an hls-pull channel failed`. A request is named by its URI relative to the URL the
master was read from after redirects, then the configured master: `GET video1/30.m4s (master
<url>) answered 404`, or `url=`/`object=` with a `master=` key. A token a CDN carries in the
redirected master's path (the URL it was read from after its redirects) is never logged; one in the
path of another host a playlist names is (user guide). What the origin failed to serve is
`open_origin_pull_fetch_failures_total{object,reason}`
(`http-4xx`, `http-5xx`, `timeout`, `connect`), with the WARN `an hls-pull request was not served by
the origin`. A segment is retried until its position's deadline, then given up (logged); one that
arrives late is dropped on `open_origin_dropped_units_total{edge="hls-pull"}`. A request with no
headers after T/2 is sent again on a new connection, counted on
`open_origin_pull_hedges_total{object,outcome}` with an info line: `fresh` climbing is requests hung
on the shared connection that a new one served, `neither` is the origin or the object, and only
`neither` also counts a failure.

On `hls-program-date-time` a PDT step of whole segments is followed, not re-anchored (ADR-0015): a
`pdt.offset-changed` row and the WARN `an hls-pull track's PDT stepped against its media`. A forward
step fills the skipped positions. A backward step drops the repeated units on the `hls-pull` edge,
and the channel then runs that far behind the wall clock, at most min(3·T, window − 2·d). Positions
are judged on the origin's live edge (ADR-0015's 2026-10-24 amendment). An audio track whose
segments are not a whole number of milliseconds under a millisecond PDT drops about one frame per
overlap (75 per five minutes for 48 kHz AAC at 2 s, none at 48 kHz and 3.2 s): kept and documented,
and it keeps [A28](#a28-media-discarded-continuously) firing. When every track is idle the input
reports `SourceLost` with `playlist.unreachable`, and `SourceReconnected` with `playlist.recovered`.

### Reading an SRT caller's rejected dials

`open_origin_ingest_dial_rejections_total` groups the peer's reject codes; the `the input went away;
rebinding` line carries the exact code.

| reason | codes | what to change |
|---|---|---|
| `encryption` | 1011 | one end has a passphrase and the other none |
| `passphrase` | 1010 | the passphrases differ: check what `passphraseRef` resolves to |
| `handshake` | 1004, 1400 | usually the `streamid`; a open-origin door sends this for one it does not route |
| `resource` | 1404–1406, 1415 | nothing is served under this `streamid` in this mode |
| `refused` | 1002, 1401, 1403 | the peer's access rules for this node's address |
| `busy` | 1003, 1005, 1402, 1407, 1423 | the peer is full or the resource is held |
| `incompatible` | 1008, 1009, 1012–1015 | the peer's configuration; this node sends gosrt's defaults |
| `peer-error` | 1000, 1001, 1006, 1007, 1424, 1500 | the peer |
| `other` | any other | the log line has the number |

Timeouts are not rejections and appear only in the log line.

### Reading the clock series

`open_origin_ingest_clock_skew_seconds` is the instantaneous distance between a track's media time and
its arrival. Never take a rate of two scrapes; read `deriv(open_origin_ingest_clock_skew_seconds[1h]) * 1e6`
as a trend in ppm (positive: the source is fast). The node's end of the difference is this host's
wall clock, so add the host's own slew, `open_origin_node_clock_slew_ppm` (wall against monotonic,
fitted over ten minutes, absent for the first minute):

```promql
deriv(open_origin_ingest_clock_skew_seconds[1h]) * 1e6 + on() group_left() open_origin_node_clock_slew_ppm
```

A sum near zero means this node's clock moves: fix its NTP. A sum at the gauge's rate with the slew
near zero means the encoder's clock drifts: fix NTP at the encoder. If both are large, fix this node's
first. A wrong or stepped node clock numbers segments for the wrong time, and shows as a jump in both
series (TIME-10). DASH clients take their time from the node (`UTCTiming`: a HEAD of the manifest, else
the instant written in it), so they follow its clock, a step at their next full sync (dash.js: every
2 s to 600 s). The node sends `Access-Control-Expose-Headers: Date`, so a player on another origin
reads the HEAD's `Date`; a front that strips it sends that player to the instant in the manifest.

| seconds gauge | What it is |
|---|---|
| climbing tens of ms an hour | a free-running encoder clock, or this node's slew |
| climbing seconds an hour | an encoder hundreds of ppm out: fix it now |
| large, flat | a one-off offset: a timeline started in the wrong place, or a replay |
| moving very fast | a capture replayed faster than real time, or a post-stall burst |

**A drifting clock is not corrected** (TIME-5; ADR-0008's addendum of 2026-10-12). 50 ppm is 0.18 s
an hour, 5 s in about 28 h. **A fast clock skips the programme**: its lead reaches the pacer's 30 s
cap (about 8 h at +1000 ppm, 50 minutes at +1 %), the stage re-anchors, and about 30 s is skipped,
over and over. **A slow clock loses positions' tails** once its lag passes the 2·`d` grace: at
`d` = 2 s after 11 to 22 h at 50 ppm. **What to do:** fix the encoder's clock, then restart the
channel; only a re-anchor resets the offset. A lasting shift in arrival latency, or arrival jitter
wider than half a segment, costs the same tails. Every track rides the channel's one map, so a
second encoder's clock drifts against the video at the difference between the clocks: use one
encoder or one reference clock per channel.

### A dash.js viewer's image 400s

`open_origin_delivery_requests_total{kind="image",code="400"}` rises with dash.js viewers on a
thumbnails channel: dash.js requests `.../NaN.jpg` for the newest listed sheet until its span ends.
It is accepted, and A20 counts only 5xx. **What to do:** nothing.

### Conditions the origin cannot observe

Three viewer reports with no series behind them.

- **Black for some viewers on an HDR channel.** Safari refuses PQ on an SDR display. Check
  `VIDEO-RANGE` on the multivariant playlist; the fix is the companion SDR channel (user guide, "HDR
  for Apple clients").
- **A DASH viewer stalls once, about 2 s, at a channel's start**: dash.js loaded `manifest.mpd` in
  the first ~2 s. Use `timeline.mpd`.
- **dash.js shows no thumbnails where HLS does**: after a reconfiguration, within ~30 s of the
  channel's start, or for a Period earlier than the one it started in. These are accepted dash.js
  4.7.4 limits; reload the player.

## 8. Conditions that cannot fire in this build

MON-15 names conditions this build cannot express. They are listed rather than omitted, because
an absent rule and a rule that cannot fire look identical from a dashboard, and the next person to
read this file needs to know which of the two they are looking at. It is this build's list, not one
milestone's: a row leaves the table on the commit that makes it expressible, whichever milestone
that commit belongs to.

| Condition | Status | Lands with |
|---|---|---|
| **DRM key-fetch failure** | Cannot fire. M2 shipped no DRM at all — Clear Key (DRM-5) was deferred to M4 to land beside CPIX and cbcs — so there is no key provider that can fail and no CPIX/SPEKE fetch, and DRM-10's fail-closed behaviour has nothing to fail closed on. | **M4** (DRM-1..5, DRM-10) |
| **DRM key-rotation failure** | Cannot fire. Key periods are per-Interval by ADR-0005 and the rotation orchestration does not exist. | **M7** (DRM-6) |
| **OCR subprocess crash-loop** | Cannot fire. There is no OCR subprocess; DVB-subtitle OCR is a plugin that does not exist yet. | **M6** (SUB-4) |
| **Transcode subprocess crash-loop** | Cannot fire. There is no transcoder; the ABR ladder is pre-encoded and packaged, never generated here. TRANS-2 — the ffmpeg subprocess an AV1 channel would have filled from — was deferred past M3 with AV1 slate itself (R-2). | **M9** (TRANS-1/2) |
| **Subprocess supervision generally** | Cannot fire. M2 supervises goroutines, not processes, and M3 did not change that: OPS-2's supervisor existed to run the ffmpeg fallback for AV1 slate, and both were deferred past M3 when `hiav1` was still unpublished (`docs/internal/reuse-risks.md` R-2). | **deferred past M3** (OPS-2) |
| **Declared deterministic anchor not in force** ([A25](#a25-anchor-not-deterministic)) | Cannot fire. No path produces a 1 under `source="cmaf-ingest-tfdt"`: on that anchor the stage's only anchor is a fragment's own `tfdt` over `d`, never an arrival, on every transport, on a standby input, across restarts and on a cold start. | the first anchor source that can fall back to arrival at run time: ADR-0002's `temi`, `smpte-timecode` or `coordinated-external`, each refused by the loader today |

A row is deleted by the commit that makes it false rather than edited to point at the new rule, and
the direction this table cannot see is held by a test: `TestEveryExportedFamilyIsNamedByARuleOrByTheRunbook`
fails `make check` if a `open_origin_*` family is exported and named by no rule, no recording rule and
nowhere on this page. A series may still be deliberately unalarmed — most are — but it can no longer
be *undecided*, which is the state that looked identical to health from a dashboard and identical to
diligence from this file.

---

## 9. Capacity: the two gates a node refuses on

Admission decides before any goroutine starts, so a refusal is a channel that never ran (OPS-1). A
refused channel stays in `/api/streams` with `lifecycle: "rejected"` and a reason, and `/readyz`
ignores it. While a reapply's old pipeline still runs under its id, it has no row on `/api/streams`
or `/channels` until that pipeline ends, and nothing bounds when that is (#2663). Reasons, checked in this order after `awaiting_first_read`:

| Token | Means | What to do |
|---|---|---|
| `role_does_not_run_channels` | `node.role` is `view` or `worker` (ADR-0013) | usually nothing |
| `at_capacity` | `node.maxChannels` already admitted | raise it, or move the channel |
| `over_budget` | this channel's weight would take the node past `node.maxUnits` | raise it, or move a heavy channel |
| `awaiting_first_read` | an `hls-pull` channel whose first playlist read is not applied yet (ADR-0015); INFO, not WARN. While a read fails, `/api/streams` writes the last failure after it: `awaiting_first_read: <sentence>` (section 7) | nothing while the origin answers; otherwise read the sentence, and for the failed request the WARN `the first read of an hls-pull channel failed` |

`over_budget` carries its arithmetic on the channel's entry:

```json
{ "id": "sports", "lifecycle": "rejected", "reason": "over_budget",
  "budget": { "weight": 28, "used": 694, "budget": 700 } }
```

### What a channel weighs

A channel's weight is a pure function of its ChannelConfig: a base, a term per track and a term per
input. `make scale-load` measures only the reference channel, so read the weights as an ordering of
channel shapes, never as seconds, bytes or cores. Per-channel RSS is not linear in the channel count:
measure at the count you will run. The table is generated from `internal/hub/cost.go` and held by
`TestTheRunbookCarriesTheTableTheConstantsRender`.

<!-- BEGIN GENERATED: internal/hub/cost_test.go weightTable -->
| Term | Constant in `internal/hub/cost.go` | Units |
|---|---|---|
| Every channel, before any track or input | `weightChannelBase` | 4 |
| Video track under 2.5 Mbit/s | `weightVideoSmall` | 4 |
| Video track from 2.5 up to 9 Mbit/s | `weightVideoMedium` | 8 |
| Video track at 9 Mbit/s and above | `weightVideoLarge` | 16 |
| Audio track | `weightAudio` | 1 |
| Channel with `thumbnails: true` — measured 2026-10-14 (`make calibrate-weights`) | `weightThumbnails` | 1 |
| Input over UDP | `weightInputUDP` | 1 |
| Input over RTP | `weightInputRTP` | 2 |
| Input over SRT — re-sat 2026-11-09 on the Linux gate box at the sized door (`make calibrate-weights`, three sittings, #1359): RSS 0.9–1.1×, CPU 1.5× udp's with no media lost, so the rule reads 2, as the user decided on 2026-11-10 (#1359), with the caveats that the box-wide `Udp RcvbufErrors` moved in every twenty-channel arm while no sequence was skipped at read, and that the grant was measured with `rmem_max` raised, not on a default Linux | `weightInputSRT` | 2 |
| Input over eRTMP — measured 2026-10-25 (`make calibrate-weights`, three sittings): RSS 1.2×, CPU 0.7× udp's on the same media (#1347) | `weightInputRTMP` | 1 |
| Input over CMAF-Ingest — measured 2026-10-24 (`make calibrate-weights`, three sittings): RSS 1.2×, CPU 0.9× udp's on the same media (#1320) | `weightInputCMAFIngest` | 1 |
| Input over hls-pull — tracks CMAF-Ingest's (#1283); measured beside it 2026-10-24: RSS 1.2×, CPU 1.0× udp's (#1320) | `weightInputHLSPull` | 1 |
| **The reference channel**: HD video, one audio track, one UDP input | `ReferenceChannelUnits` | 14 |
<!-- END GENERATED -->

SRT costs about one and a half times UDP's CPU and no more memory, so an all-SRT node hits a CPU
ceiling before `maxUnits` says so. `weightInputRTP` is unmeasured: the scale lanes feed UDP. Video
is bucketed by declared bandwidth, not resolution, because `resolution` is usually empty. The
preview decoder has one permit per channel (#1604), which holds a channel to one decode at a time,
but the cost model has no term for the decoder: its decode work grows with the channel count,
bounded per channel by `preview.cadence` and `preview.deadline`. `thumbnails: true` costs one unit,
which under-prices its memory about 6.5 times: a node of thumbnail channels is memory-bound before
`maxUnits` says so. Earlier sittings are in `docs/internal/archive/m3-contribution-verification.md`.

**A takeover's memory while it waits.** `serve --takeover` holds every pack it cuts from its own
start, not from its answer or from the WARN `the running node has not confirmed the takeover`, and
keeps a copy of each in memory until the running node's end ('E') or its connection's end lets it
write them. The hold has no bound (the user, 2026-12-10, #2691), so the new process's memory grows at
the summed bitrate of the channels it packages, until that 'E' or the connection's end: 10
channels of 10 Mbit/s are 12.5 MB/s, about 45 GB an hour, on top of the ring's own copy, which stays
bounded. The new process serves no `/metrics` until the wait ends, so watch its memory on the host.
Size the host's memory for the wait you will allow, and end the running node's process, as that WARN
says, rather than leaving the wait open.

### What the node exports about itself

```promql
open_origin_node_units_used     # what the admitted channels weigh, right now
open_origin_node_units_budget   # node.maxUnits, read from the live configuration
```

Both are node-level, unlabelled (MON-12), computed at scrape from the snapshot admission reads, and
never absent. `used` counts every admitted channel, failed ones included.

### A23 node nearly out of units

```promql
open_origin_node_units_used / open_origin_node_units_budget > 0.95
```

`for: 15m`, severity **ticket**.

95 % leaves about two reference channels on a default node: a warning before `over_budget`, not a
report of it. Occupancy moves only on reapply, so the `for:` just rides out a swap. **What to do:**
compare with `node.maxChannels`; a node at 95 % with slots to spare carries heavier channels than
sized. Raise `maxUnits` if CPU and RSS have headroom, or move a heavy channel (ADR-0013). Do not raise
`maxChannels`. The default `maxUnits` is fifty reference channels of 14 units, 700 in total.

## 10. Security posture

**The control listener is separate by type (SEC-1).** No configuration gives the public and control
listeners one port; `/metrics`, `/healthz`, `/readyz` and `/api/*` exist only on control, and a
negative test holds it. The public listener serves players and viewer pages: the media, the
programme lists and `/channels`, each channel's id, state and now/next (OUT-13), with no credential
and nothing else from the control plane. The control listener also serves
the delivery origin under `/origin/*`, for the console's player and its programme list, behind the
same guard as the rest of it; those requests count in the delivery metrics like any viewer's,
except `/channels`, which is not counted yet on either listener (OUT-13).

**Every port a node may open.** No two share a port on one interface: the loader refuses the second.
An empty host, `0.0.0.0` and `::` collide with every host on their port, and `localhost` is
`127.0.0.1`. The SRT door is UDP, so it alone may share a TCP listener's port number. A `udp` or
`rtp` input is checked against the SRT door, and a multicast input collides with the door on its
port on any interface. Inputs share ports among themselves (ING-3). An ACME listener's challenge
port (80 unless `challengePort` is set) is checked too.

| Socket | Field | Default | Protocol | What guards it |
|---|---|---|---|---|
| Delivery origin | `listeners.public` | every interface, `8081` | TCP; TLS if `tls` is set | nothing; it serves players and viewer pages (media, programme lists, `/channels`). The control listener serves the same origin under `/origin/*`, behind the control listener's guard |
| Control | `listeners.control` | `127.0.0.1:8080` | TCP; TLS if `tls` is set | a bearer token (`auth.tokenRef`), required off loopback (MON-10) |
| SRT door | `listeners.srt` | absent | UDP | a passphrase, the door's or each listener input's; required off loopback |
| Enhanced RTMP door | `listeners.rtmp` | absent | TCP; RTMPS if `tls` is set | a stream key, each input's `streamKeyRef` or the door's |
| CMAF-Ingest door | `listeners.cmafIngest` | absent | TCP; TLS if `tls` is set | `auth` bearer or basic with a `credentialRef`, door-wide; `"none"` only on loopback |
| ACME HTTP-01 solver | `tls.challengePort` | every interface, `80`, only while issuing | TCP | nothing; it answers challenge tokens only |
| UDP or RTP input | `channels.<id>.inputs.<name>.address` | absent | UDP | nothing unless `allowSources`, which drops other source addresses after the kernel queued them and passes a forged one; a unicast input off loopback without it is a startup warning. On Linux a multicast input receives only its own group |

The doors are behind the shared limiter, which counts and bounds but authenticates nothing. A
refused route is logged by its declared parts only, with `(not a declared route)` for the rest
(OPS-5), because encoders carry credentials in routes.

**A door-wide credential makes its door single-tenant.** The CMAF-Ingest credential, the SRT door's
`passphraseRef` and the eRTMP door's `streamKeyRef` admit any input that has no credential of its
own. Separate tenants with per-input SRT keys, per-input eRTMP keys or apps, and a node per tenant on
CMAF-Ingest. Two eRTMP inputs on one app with one key value are refused.

**Reaching the UI.** The control token is a bearer token: no browser prompts for it, and there is no
login page, cookie or `?token=`. Open the UI behind a proxy that authenticates the human and sets
`Authorization`, or on a tokenless loopback node over a port-forward. One middleware guards the whole
router but its two probes (AD-1). The console edits only through the `PUT` and `DELETE`
transactions, each with the current `ETag` in an `If-Match` header: a cross-site page cannot send
either without a CORS preflight, which the node never answers, and cannot know the tag. `Origin` is
not compared with `Host`, which a proxy rewrites. The 401 body is a constant.

**Probe `/readyz` with no header.** Anyone gets `200 ready`, `503 not ready` or `503 draining`; the
reason naming channels needs the token. A wrong token is treated as none and logged as `control
request rejected`. `/healthz` is open and stays `200 ok` through a drain.

**A contribution door with no credential is admitted only on loopback.** A CMAF-Ingest door with
`auth.mode: "none"` off loopback is refused at load. So is an SRT door with no `passphraseRef`, unless
every listener input routed through it has its own; `allowSources` encrypts nothing. Without `tls`
an eRTMP stream key and a CMAF-Ingest credential cross the wire in the clear, and an off-loopback
door without `tls` is a startup warning. The SRT passphrase never crosses the wire.

**Make every key random.** A door answers a wrong key as fast as one is sent. Every eRTMP stream key
and the CMAF-Ingest credential must be at least 10 bytes (the SRT passphrase 10 to 79), and length is
not randomness:

```sh
umask 077
openssl rand -hex 16 > /etc/open-origin/rtmp-stream-key
```

Hex is safe in a URL; base64's `+` and `/` may need encoding. `limits.attemptsPerMinute` is 0 (no
bound) by default and a startup warning off loopback; the examples set 60, and CMAF-Ingest needs at
least 2. It slows one address; randomness stops many.

**A credential edit.** A start refuses any reference it cannot read. An edit that adds or changes one
that is broken is refused (422; the reload logs `configuration rejected` and `keeping the current
configuration`). An edit that leaves a reference that has since gone bad on disk is applied with a
WARN, `the edit left unchanged something the next start will refuse`, held under `warnings` in
`GET /api/config` and in the console's banner: **a deadline, not a pass**, since the next start refuses
it. SRT input keys and eRTMP stream keys rotated behind an unchanged reference apply on reload and
close the old sessions (`key rotated, session closed`): that is how a leaked key is revoked live.
The SRT door's passphrase, the CMAF-Ingest credential, the control token and a static TLS pair apply
only on restart (`takes_effect_on_restart`): rewrite and restart to rotate one. Every message names
the field, never the value.

**TLS is per listener** (MON-8): public, control, eRTMP and CMAF-Ingest each take their own `tls`
block; the SRT door refuses one.

| `tls` | What the node does | What it is for |
|---|---|---|
| absent | binds plaintext | behind a terminating CDN or load balancer: the common case |
| `mode: "static"` | loads `cert` and `keyRef` once, at bind | a certificate the deployment manages; the key never appears in output (OPS-5) |
| `mode: "acme"` | obtains and renews through certmagic | a node facing the internet; needs `domains`, `storage` and `email` |

TLS does not make the token optional. The minimum is TLS 1.2, HTTP/2 is offered (`h2`), and the
cipher suites are the Go toolchain's defaults; `GODEBUG=tlsrsakex=1` or `tls3des=1` in the
environment would re-enable excluded suites. Under `acme`, `email` is required (without it certmagic
registers no contact) and `storage` must be an absolute path that persists (without it every deploy
orders a new certificate until the CA's rate limit refuses).

```cue
listeners: public: {
    host: "0.0.0.0"
    port: 443
    tls: {
        mode:    "acme"
        domains: ["origin.example.com"]
        email:   "ops@example.com"
        storage: "/var/lib/open-origin/acme"
    }
}
```

The challenge is HTTP-01 only: the CA dials port 80, or `challengePort` if something forwards it.
`directory` points at another ACME directory, and `trustedRoots` names a PEM bundle for a private
CA. A control listener without `tls` assumes a trusted management network: bind it to a management
interface, or behind a terminating proxy.

### A24 certificate close to expiry

```promql
open_origin_tls_certificate_expiry_seconds - time() < 7 * 86400
```

`for: 1h`, severity **page**.

certmagic renews at a third of the lifetime left (30 days on a 90-day certificate), so seven days out
means renewal has failed for three weeks. For certificates shorter than about three weeks, set this
to a third of the lifetime. The gauge covers `static` listeners too, whose renewal is not this
node's.

**What to do.** Read `open_origin_tls_renewal_failures_total{listener}`. Climbing: the CA refuses; check
the HTTP-01 path to the challenge port and certmagic's lines in stderr. Zero: nothing is renewing.
The last resort is a certificate obtained out of band and a restart with `mode: "static"`. A
rotation costs a node restart (user guide 7, "TLS: three modes"). Do not delete `tls.storage`: it
orders anew, against the rate limit, and discards a valid certificate.

## 11. SLOs

All three are for a single standalone node, over a 28-day rolling window (four whole weeks).

### SLO 1 — channel availability

Available at an evaluation if every track's worst freshness over five minutes stayed under 12 s
(A5's 6·`d`); slate counts as available.

```promql
channel:open_origin_available:min5m
  = min by (channel) (max_over_time(open_origin_segment_freshness_seconds[5m]) < bool 12)
```

| | |
|---|---|
| **Target** | 99.9 % of evaluations over 28 days |
| **Window** | 28 days, rolling |
| **Error budget** | 40 minutes 19 seconds — 40 bad evaluations out of 40,320 |

Not four nines: one node has no second, and a deploy costs about 45 s at the drain's default
deadline, so the budget affords about 53 deploys in 28 days. Raise it when Milestone HA adds a node.

### SLO 2 — segment-availability latency

| | |
|---|---|
| **Target** | 99 % of five-minute windows with `max_over_time(freshness) ≤ 4 s` (2·`d`) |
| **Window** | 28 days, rolling |
| **Error budget** | 1 % of windows — 80 bad five-minute windows out of 8,064 |

2·`d` is `timing.DeadlineGraceSegments`, the product's own definition of late. A 15 s scrape
under-samples the sawtooth, so this sees a stretch of late segments, not one.

### SLO 3 — time to recover to slate

| | |
|---|---|
| **Target** | 99 % of filler spans open within 6 s (3·`d`) |
| **Window** | 28 days, rolling |
| **Error budget** | 1 % of spans |

The worst case is `lossTimeout` plus a detector tick, 2.5·`d`. A breach is a slow detector, not a
gap: the fill backdates to the loss. It is measured from the timeline (`filler.opened` against the
last real unit), not Prometheus, so no rule protects it.

## 12. Deploying the rules

```bash
promtool check rules deploy/alerts.yaml     # syntax and PromQL, offline
```

`make check` runs `internal/monitor/alerts_test.go` (names and quotes; the preamble has the format)
and `make alerts-test` (`promtool test rules deploy/alerts_test.yaml`). A change to a rule's
expression, threshold or `for:` owes a case there that goes red without it.

```yaml
scrape_configs:
  - job_name: open-origin          # the job label A0 matches on
    scrape_interval: 15s
    authorization:
      credentials_file: /etc/open-origin/control-token
    static_configs:
      - targets: ["open-origin-1.internal:8080"]
```

[A0](#a0-node-not-scraped) matches `job="open-origin"`; eight more rules match `up` on `instance` and
`job`, so relabel both alike.

---

## 13. Draining a node

A drain is a rolling deploy's stop: four phases, three of which spend the one `listeners.drainTimeout`
(delivery, channels and control; the overrun line names the one that ran out). The contribution doors
refuse new sessions as `draining` from the start, and close in phase 3, which takes no time of the
deadline.

| Phase | What finishes | Log |
|---|---|---|
| 1 delivery | the segment responses already going out | `readiness failing; draining` opens the window |
| 2 channels | each channel finishes the position it is writing, then stops | `timeline event … interval.closed reason=channel-stopped` |
| 3 contribution doors | the doors close, after the channels have finished on their feeds | none |
| 4 control | the control listener itself | `drained`, or `drain deadline expired` |

Phase 2 takes up to one segment duration (NFR-13), channels in parallel. A `SIGHUP` stops what it
removes or rebuilds at once, short, so only a deploy ends on whole segments. A reapply stop that runs
out of `drainTimeout` is marked `did not finish stopping` (in the API answer, the audit line and the
`channels reconciled` line), after `channel did not finish draining`: usually a write blocked on the
spill volume, so check it (`dmesg`, `iostat`). Change `segmentDuration` and raise `hlsWindow` in a
maintenance window: both disturb HLS clients (user guide section 5).

**Size `drainTimeout` for the seal.** A dead input's position is concluded by the backstop, up to
three segment durations in; a channels phase that overruns skips `sealOpenPacks`, and the last
partition comes back as gaps. Any overrun, in the delivery or the channels phase, abandons the
position each channel was building: it is a gap on the next start, and the log has no
`interval.closed` or STOPPED row for that stop (#2318). The 30 s default has room. The seal, once the
channels have stopped, has a bound of its own, not what is left of the deadline: the slowest of
each track's latest pack commit times the packs to seal (open ones not refused, and rolls still committing; a refused pack has nothing to commit), never below
`drainTimeout`, so a drain can run that much past the deadline: size a supervisor's stop timeout above
it. Its line names `bound`, `commit_cost`, `packs_to_seal` and `drain_timeout` (#2359);
`commit_cost` is replaced by that track's next pack commit that the fence
does not refuse, a roll's or a seal's, so a stall is forgotten then (#2409). A seal cut short loses
no whole segment: the next start recovers the packs it left (#2261). The control listener drains
last, so a
draining node can be polled. The deadline starts at the signal and covers any reconcile in flight. A
draining node refuses every configuration change with 503 (`reload refused: this node is draining`
for a SIGHUP); the dry run still answers. A signal during startup is held until it can act.

**When the deadline expires, read the phase** (a WARN, exit 0):

```text
level=WARN msg="drain deadline expired" phase=control error="…" deadline=6s elapsed=6.001s
```

- `phase=delivery`: a slow reader; the public `writeTimeout` is `0s` on purpose. Raising
  `drainTimeout` is a trade, not a fix.
- `phase=channels`: usually a track whose input died during the drain; compare `drainTimeout` with
  the segment duration.
- `phase=control`: an operator's own request, often a stalled `PUT /api/config`.
