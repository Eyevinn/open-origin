# fluxpackr — Alerting Runbook

What to alarm on, what number to alarm at, why that number, and what to do when it fires (MON-15).

The rules themselves are `deploy/alerts.yaml`. Every one of them carries a `runbook_url` annotation
pointing at its section here, and `internal/monitor/alerts_test.go` fails `make check` if any of
three things stops being true: an expression names a series no collector exports, a rule loses its
annotation, or an annotation points at a heading that no longer exists. That is deliberate. A rule
whose expression names a renamed series does not fail and does not warn — it evaluates to an empty
vector forever, which is indistinguishable from health. What the rules compute is checked beside
that: `make alerts-test`, also in `make check`, evaluates them with promtool against the cases in
`deploy/alerts_test.yaml` (section [12](#12-deploying-the-rules)).

The same test holds each A-section's copy of its rule to `deploy/alerts.yaml` (#800), so an
A-section is written to one format. Its first ` ```promql ` block quotes the rule's `expr`, and
comments are stripped and whitespace normalised before the two are compared. A block quoting one
rule is followed in the section by a line that starts `` `for: 2m`, **page**. `` or
``No `for:`, **ticket**.``: the rule's `for:` and its severity. A block quoting several rules gives
each its own comment instead: a line `# <AlertName>: for: 1h, ticket` over the expression, or a
trailing `# for: 10m, ticket` on a one-line expression, as in [A16](#a16-ingest-clock-skew). A threshold, window, `for:` or severity changed on one side alone
fails `make check`, naming the rule, the field and both values.

This document is about the packager-health SLIs (MON-11), not about HTTP request metrics. Request
histograms stay green while a channel is silently dead; that is the whole reason MON-11 exists, and
it is why almost nothing below is a request rate.

---

## 1. Read this before you write a threshold

Four facts change what these series mean. Three of them will produce a rule that is silently wrong.

### The missed-deadline trap

**`fluxpackr_segments_missed_deadline_total` counts only the positions the filler could not cover**
— an unfillable codec, a refused generator, or a position older than the fill's backfill bound —
and that inverts the rule most people write first. On a fillable channel the fill runs before the
deadline backstop on the same tick — that ordering is the no-hole property, not an accident — so the
position is written before the backstop can give up on it.

The consequence is stark, and it is the single most important sentence in this document:

> **A rule that alerts on `fluxpackr_segments_missed_deadline_total` alone sees at most the first
> position of an outage on an AVC/AAC channel and nothing after it.** The counter moves by at most one
> per track when the input goes, and often by none — the position the loss landed in holds real
> media, and when the deadline backstop is what completes it short, it counts it (#1033 measured one
> live outage in six counting it, and none of 104 unit-level outage shapes) — and then stays flat for
> as long as the loss lasts, because every later position the input did not deliver is filled with
> slate. A ten-second outage and a ten-hour one read the same.

The ordinary outage is watched on three series together:

```promql
# per track: the generator is producing this rendition instead of the ingest
rate(fluxpackr_segments_filled_total[5m]) > 0

# per channel: every declared track is on slate
fluxpackr_channel_state{state="FILLER"} == 1

# per channel: the operator's own dead-channel threshold has elapsed
fluxpackr_filler_max_duration_exceeded == 1
```

The missed-deadline counter keeps a job of its own — past that one step it is a *defect* signal
rather than an outage signal, and section [A6](#a6-unfillable-deadline-misses) says what it means
when it moves. Two entirely legitimate reasons for it to move are listed there, so read that section
before filing an issue against a channel that has it.

### The eviction trap

`fluxpackr_partition_evictions_total` climbs **continuously and harmlessly** on any node with a
spill tier configured. It counts segments the janitor dropped from the RAM ring by evicting a whole
partition, and with a disk tier underneath the ring only ever holds the hot tail — so the counter
advances on every partition roll, twice a minute at the default 2 s grid, while every one of those
segments stays served from disk. Alerting on it is a false-positive generator that fires on healthy
nodes and never stops.

`fluxpackr_spill_packs_refused_total` is the series that says depth is actually being lost, and
section [A11](#a11-spill-tier-refusing-packs) is its rule. `fluxpackr_partition_resident_segments`
is a memory graph, not an alarm.

### The 503 trap

`/readyz` answers **503 by design** — while the node is draining (NFR-13 fails readiness first, on
purpose, so the load balancer stops sending work before the process stops taking it) and while a
channel is holding readiness down. It is the only route on the control listener that produces one.
A control-plane error rule written as `code=~"5.."` therefore fires on every rolling deploy. The
rule in [A21](#a21-control-listener-errors) excludes 503 explicitly and says so in its own
annotation.

### The first-increment trap

Most of this node's per-track counters are **absent until their first increment**: a healthy
track must not grow a zero series that buries the one track that is losing spans
(`internal/monitor/reporter.go`). So such a counter first appears at 1, and `increase(x[w])`, which
counts differences between samples inside the window, reads a series that appears at 1 and stays
there as no increase at all. The first event of each kind per track in a process's life is
invisible to a rule written as `increase(x[w]) > 0`, and so is the first one after a restart
whenever the counter comes back no lower than it was. The same holds for a request counter whose
children are created by their first request: `fluxpackr_control_requests_total{code}` has no `500`
child until the first request answered 500.

[A6](#a6-unfillable-deadline-misses), [A7](#a7-spans-the-archive-refused),
[A8](#a8-implausible-timestamps), [A11](#a11-spill-tier-refusing-packs),
[A19](#a19-format-churn), [A21](#a21-control-listener-errors), [A22](#a22-thumbnail-decoder-panic)
and [A26](#a26-media-this-node-could-not-anchor) each carry a second reading of their counter for
this, over the rule's own window `w`:

```promql
x > 0
and count_over_time(x[w]) < on (instance, job) group_left sum_over_time(up[w])
```

The counter's own value, on a series the window saw fewer times than it saw the node answer a
scrape: a node that answered without the series had not counted anything yet, so everything the
series holds now was counted inside the window. Why this and not the obvious `x unless x offset w`:
a scrape the node did not answer drops the series, so `x offset w` reads every track whose counter
was ever non-zero as new for one scrape interval, ten minutes on, while `up` loses the same sample
`count_over_time(x[w])` does; and across a restart `x offset w` crosses the boundary one staleness
marker later than the window's range, so one evaluation sees neither reading and the alert
resolves and fires again. What the arm does not see: a first event in **every** successful scrape of
the window, which means one that landed before the node's first scrape after it started. It matches
on `instance` and `job`; a deployment that drops or rewrites either on the node's series and not on
`up` disarms it without an error.

The arm reads the counter's own value, an integer, and not an extrapolated one, so where a rule's
threshold is "more than N" its arm and its `increase()` reading are both spelled `>= N+1` (A8's
section says why). [A20](#a20-delivery-server-errors) has the same absent-until-first children and
deliberately no arm: its section says why.

### What the numbers below assume

Every `for:` duration and every absolute threshold in this document is written against:

| Assumption | Value | Where it comes from |
|---|---|---|
| Scrape interval | 15 s | deployment convention; nothing in the product depends on it |
| Rule evaluation interval | 1 m | deployment convention |
| Segment duration `d` | 2 s | `channel.segmentDuration`, schema default |
| Loss timeout | 4 s = 2·`d` | `filler.lossTimeout`, derived from the grid |
| Hysteresis | 5 s | `filler.hysteresis`, schema default |
| Live window | 60 s; 94 s with `thumbnails: true` | `channel.window`, schema default; on a thumbnails channel, the image playlist's minimum on the grid (121.6 s at `d` = 3.2 s; #1162) |
| Restart storm limit | 5 restarts in 10 m | `node.restart.maxIn` / `node.restart.window` |

Three thresholds are written in seconds and are functions of `d`: A5's 12 s is 6·`d`, and the
recording rule that computes availability uses the same number. A deployment on a 6 s grid must
multiply those by three. This is stated rather than derived because a Prometheus rule cannot read
the channel document — there is no series carrying a channel's configured segment duration, and
inventing one to make an alert self-tuning would be adding a metric to make a rule prettier.

---

## 2. Severity, and what each one means here

| Severity | Meaning | Response |
|---|---|---|
| `page` | The audience is affected now, or is about to be, and no automatic recovery is running | Wake someone |
| `ticket` | Something is degraded, wrong, or heading somewhere bad, and the channel is still serving | Next working hours |

There is no `info` tier. A signal nobody responds to is a dashboard panel, and section
[7](#7-watched-but-not-alarmed) lists the ones this document deliberately declines to alarm on.

---

## 3. Liveness: is the channel producing, and is it producing the programme?

### A0 node not scraped

```promql
up{job="fluxpackr"} == 0
```

`for: 2m`, **page**.

**Why 2 m.** Eight consecutive missed scrapes at 15 s. One missed scrape is a scrape; two is
probably a scrape; eight is the node.

**What it means.** Every other rule in this file is a statement about a series *this node exports*.
A node that stops exporting fires none of them, and a Prometheus with no data for a channel looks
exactly like a Prometheus with a healthy channel. This is the rule that makes silence loud, and it
is first for that reason.

**What to do.** Check the process, then the control listener's bind, then the network path from the
scraper. Note that `/healthz` deliberately stays 200 through a drain — a liveness probe that failed
during shutdown would get the process killed mid-drain — so a node that answers `/healthz` and not
`/metrics` is a listener problem, not a process one.

### A1 channel wholly on filler

```promql
fluxpackr_channel_state{state="FILLER"} == 1
```

`for: 2m`, **page**.

**Why 2 m.** The machine's own recovery arithmetic bounds how short a filler span can be and still
be real: `lossTimeout` (4 s) to enter, plus `hysteresis` (5 s) of sustained real media to leave, so
nothing under about 9 s ever reaches this state at all. On a CMAF-Ingest channel read 5 s rather
than 4 s for the entry: that transport delivers a whole segment at a time, so its silence threshold
is `2·d` longer than every other transport's (`docs/user-guide.md` 6.1). An hls-pull channel's is
`2·k·d` longer, with k = ceil(EXTINF / d) (ADR-0015, #1285): 9 s rather than 4 s for a 3.2 s source
on arrival-time's 2 s d, and the door's 5 s at k = 1. k is the first read's longest EXTINF, fixed
until the pulled half is edited, the channel is declared again or the node restarts. A CMAF-Ingest encoder that disconnects opens
filler on the report, in tens of milliseconds. What 2 m excludes is the next tier up — an encoder
restart, a contribution-path failover, an operator bouncing a mux — which resolve in tens of
seconds. What it includes is everything that is not going to fix itself. Two minutes of slate on a
24/7 channel is an incident; two minutes is also short enough that the page arrives while the
outage is still fresh.

**What it means.** The channel is behaving correctly. Every declared track is being fed by the
generator, the manifest is advancing, players are not stalling, and the audience is seeing slate.
The fault is upstream, at the encoder or on the contribution path.

**What to do.** Investigate upstream. **Do not restart the origin.** It is producing; a restart
drops the DVR window and buys nothing. If the feed demonstrably came back and the channel did not,
the number to look at is `hysteresis` — the fill ends a full window after real media resumes, by
design, and that is the price of not flapping the audience between two sources at the rate of the
fault.

**On slate since a reload or a switch-back restart.** A channel restart (a reload or API edit of any
field but the live ones (`window`, `hlsWindow`, `periodPolicy`, `schedule`), a `DELETE` then `PUT`, a
supervisor restart, or the restart that puts a `switchBack: "manual"` channel back on its active)
disconnects the encoder on the eRTMP, SRT
(listener mode) and CMAF-Ingest doors, and the encoder has to reconnect (`docs/user-guide.md` 7, "A
restart disconnects a door's encoder"). ffmpeg, `gst-launch-1.0` and `tsp` do not reconnect by
themselves. Nothing in the node's output names the restart as the cause: line the reapply's
`rebuilt=` log line, or the transaction's plan, up with the span's first `filler.opened`. Restart
the encoder, not the channel: the successor's route is waiting and admits the return with nothing
refused. This is the path of a channel that declares its format, which serves slate while it waits.
One that does not never pages here: it fails at its start deadline, five segments after the restart,
and pages as [A14](#a14-channel-given-up) (#756). UDP and RTP senders are not disconnected, and an
SRT input in caller mode is not measured (#919). (#792)

**How much of the night was slate.** Every switchover writes `filler.opened` and `filler.closed`
rows carrying the `configID` and a grid-boundary instant, so that question is answerable from the
timeline rather than from this gauge's history. Inside a span, a further `filler.opened` naming
`tracks` is those tracks joining it (#566), and a `filler.closed` naming `tracks` is those tracks
coming back while the span stays open for the others (#664); the span itself runs from its first
`filler.opened` to the `filler.closed` that names no track. With no timeline adapter attached the
node's log is that record:

```sh
grep 'msg="timeline event"' node.log | grep -E 'type=(filler\.|segment\.concealed)'
```

Each line carries `at=`, the grid boundary the row is about, beside the log's own timestamp, which is
when the channel decided; for a filler span the two are up to a loss timeout apart, because the fill
backdates the span to where the media stopped. A `segment.concealed` row beside them is a different
event — one damaged position on a channel whose input was live (`docs/user-guide.md` 6.7) — and
neither is an alert on its own. The detector's own edge is late by up to half a segment, because
the deadline check is polled twice a segment; nothing is lost by it, since the fill backfills from
where the media stopped rather than from the tick that noticed.

**What the overlay clock says.** The slate's `No input HH:MM:SS` counts from the start of the current
Configuration's filler span, not from the last good frame. After an encoder returns in a new format
and dies again, or after a node restart mid-outage on a channel that declares its format, it reads
`00:00:00` though the channel has been dark longer. Do not read the screen for the length of the
night. Within one run of the node, the timeline and the log lines above hold the full history.
After a restart only the log lines do: the new node starts from an empty timeline, and a filler
position from before the restart answers 404.

### A2 one rendition on filler

```promql
sum by (channel, track) (rate(fluxpackr_segments_filled_total[5m])) > 0
unless on (channel) fluxpackr_channel_state{state="FILLER"} == 1
```

`for: 10m`, **ticket**.

**Why 10 m, and why a ticket rather than a page.** Partial loss is what ADR-0012 was written for: a
player that cannot fetch one rendition falls back to another, so a thinner ladder is a quality
regression and not an outage. That earns it a longer fuse and a lower severity than A1. Ten minutes
is above the time a single leg's encoder takes to restart and below the time an operator would be
embarrassed to have not noticed.

**Why it excludes the wholly-filled channel.** Without the `unless`, every whole-channel outage
would also fire this rule once per rendition, so one incident would page once and ticket four times.
A1 is the whole-channel statement; this is the one that is only true when the channel as a whole is
still live.

**What it means.** One leg of the ladder lost its input and is being generated while the others
carry real programme. The channel-level state reads `DEGRADED`.

**What to do.** `fluxpackr_track_missing{channel=…}` names the rendition; fix that leg's encoder.
Note that `filler.maxDuration` **never** fires on a partial loss however long it lasts — the
dead-channel declaration measures the *wholly*-on-filler span, which is a deliberate reading of
GEN-7 and the one worth disagreeing with if your channels are audio-led.

### A3 channel declared dead

```promql
fluxpackr_filler_max_duration_exceeded == 1
```

No `for:`, **page**.

**Why no `for:`.** The threshold is already the operator's own. `filler.maxDuration` is a number
written in the channel document precisely to say when correct behaviour has gone on long enough to
be a dead channel, and a `for:` here would be a second number that has to be kept in step with the
first. The gauge was measured rising at 31.0 s and 31.1 s against a 30 s deadline — within one
evaluation tick — so the tick *is* the delay, and adding another is padding a number the operator
already chose.

**What it means.** Exactly what the operator asked to be told. Slate does not stop: the state stays
`FILLER`, because slate is still what is going out, and a channel does not stop serving media
because a threshold elapsed. There is no fifth channel state — this alarm is the whole of the
dead-channel declaration.

**What to do.** A1's investigation, escalated. If the channel has been dead long enough that slate
is worse than nothing, taking it off air is an operator act and not something the node will do.

### A4 on filler with no deadline

```promql
fluxpackr_channel_state_time_seconds{state="FILLER"} > 3600
unless on (channel) fluxpackr_filler_max_duration_exceeded == 1
```

No `for:`, **page**.

**Why this rule exists at all.** `filler.maxDuration` defaults to `"0s"`, which means *never* — the
right default for a 24/7 FAST channel, where an unattended slate beats dead air. But it means a
channel that never set one has no dead-channel declaration, and A3 can never fire on it. This is the
fallback for every channel on the default.

**Why one hour.** It has to be longer than everything that legitimately puts a channel on slate for
a while: a programme junction, a satellite rain fade, a contribution-path failover, a scheduled
encoder maintenance window. Those are minutes. It has to be shorter than a shift, so that a channel
that went to slate at 23:00 is not discovered at 07:00. An hour is the widest number that still
satisfies the second constraint, which is why it is an hour and not two.

**Why the `unless`.** A channel that configured a deadline and exceeded it fires A3. Without this
clause it would fire both, and the operator would be reading two pages about one channel.

**What to do.** A1's investigation. Then consider whether this channel should have a
`filler.maxDuration` of its own, which is the number this rule is standing in for.

### A5 a track stopped producing

```promql
fluxpackr_segment_freshness_seconds > 12
```

`for: 1m`, **page**.

**Why 12 s.** It is 6·`d`. Freshness is `now − the instant this track last completed a segment`, so
on a healthy track it sawtooths between 0 and `d` and is read at whatever phase the scrape lands on.
On a *filled* track it does the same thing, because a filled channel is still producing — that is
the point of filling. So the healthy ceiling is `d` plus scrape phase, and a scrape at 15 s samples
a 2 s sawtooth without ever seeing its true maximum. Six segment durations is far enough above that
sampling noise that a reading there is not a phase artefact, and it is still under the 60 s live
window, so the alert arrives before the channel's own manifest starts advertising positions it
cannot serve.

**Why `for: 1m` on top.** One scrape above the line could be a stalled scrape rather than a stalled
track. Four consecutive cannot. The page therefore arrives about seventy seconds into the stall,
which is on the order of one live window (60 s) — roughly the time a stalled channel's advertised
window takes to age out entirely. It could not usefully be faster: below 6·`d` the rule starts
reading the scrape's own phase.

**What it means, and this is the part that matters.** On a fillable channel the generator writes the
position whether or not the input is there. So freshness climbing does **not** mean the encoder
died — A1 is that alarm. It means the *packager* stopped: the fill did not run, or the store refused
the write, or the channel's stage chain is wedged. **This is the rule that fires when filler itself
is broken**, and it is the only one that does.

**What to do.** This is a node fault, not an upstream one. Check `/api/streams` for the channel's
lifecycle, check for a restart storm ([A13](#a13-restart-storm)), and check whether the channel's
codec is fillable at all. AVC, HEVC, AAC, AC-3 and E-AC-3 all have an in-process generator; **AV1
does not**, and neither does an interlaced HEVC channel — on those
this rule and [A6](#a6-unfillable-deadline-misses) fire together on an ordinary outage and mean
exactly what A1 means on an AVC channel.

---

## 4. Holes: positions the timeline cannot answer for

### A6 unfillable deadline misses

```promql
increase(fluxpackr_segments_missed_deadline_total[10m]) >= 2
or
fluxpackr_segments_missed_deadline_total >= 2
and count_over_time(fluxpackr_segments_missed_deadline_total[10m])
  < on (instance, job) group_left sum_over_time(up[10m])
or
(
  (
    increase(fluxpackr_segments_missed_deadline_total[10m]) > 0
    or
    fluxpackr_segments_missed_deadline_total
    and count_over_time(fluxpackr_segments_missed_deadline_total[10m])
      < on (instance, job) group_left sum_over_time(up[10m])
  )
  unless
  (
    (
      increase(fluxpackr_segments_filled_total[10m]) > 0
      or
      fluxpackr_segments_filled_total
      and count_over_time(fluxpackr_segments_filled_total[10m])
        < on (instance, job) group_left sum_over_time(up[10m])
    )
    unless increase(fluxpackr_segments_filled_total[1m] offset 10m) > 0
  )
)
```

`for: 1m`, **ticket**.

**Why one miss is forgiven, and only one.** Read section [1](#the-missed-deadline-trap) first if you
have not. Every unit of this counter but one per outage is a position the fill could not cover,
which means a position advertised `EXT-X-GAP` in HLS and absent from the DASH timeline, answering
404 to any player that asks for it anyway. The exception is the position an outage lands in: it
holds real media, and when the backstop completes it short it counts it and nothing marks it. It
comes at most once per track per outage, and often not at all (#1033: one live outage in six counted
it), whole or partial, within a segment of the fill's first position on that track.

So the rule forgives exactly that: one miss on a track whose fill *began* inside the same ten
minutes. `increase(fluxpackr_segments_filled_total[10m]) > 0` says the generator wrote for the track
in the window, and the `offset 10m` clause says it was not already writing in the minute before the
window opened — which ties the forgiveness to the transit rather than to the whole fill. The minute
is four scrapes at 15 s; a deployment that scrapes less often than every 30 s must widen it.

**Why that cannot hide a second miss.** Three readings fire, and between them they cover every miss
but the landed one: *two misses on a track inside one window*, whatever the fill is doing —
`increase()` never reads below the number of steps it saw, so one step reads a little above 1 and
two read at least 2, which is why the line is `>= 2` and not `> 1`; *one miss with no fill beside
it* — a flap shorter than the loss timeout, a hole on a live channel, every miss on a channel
nothing can fill; and *one miss beside a fill that did not begin in the window* — twenty minutes
into an hour's outage, or a few minutes after one ended. A fill that begins in the window has its
own landed step beside it, so a stray miss in that window makes two and fires on the first reading.
The one slack is the window's opening edge: when the landed step and the fill's first position fall
either side of it, a stray miss can stand beside the fill alone for one evaluation, and it stays in
the window for ten.

**What it does not forgive.** A track that goes down again within about ten minutes of its last fill
ending fires: either both landed steps are in the window, or the earlier fill was still running when
the window opened. That is a false positive the rule accepts rather than a hole it hides: telling a
second landed step from a stray miss would need a count of transits per track in the window, and
no series this node exports gives one.

**The first miss after a start or a restart.** Both counters are absent until their first
increment, so each is read twice: as `increase()`, and from its first appearance by the arm section
[1](#the-first-increment-trap) argues, whose value is the window's count. Everything above then
holds with "the count" for `increase()`, and a fill whose counter first appeared inside the window
began there, which is what forgives the landed step of the first outage a node has — such a fill is
often short enough to write all its positions between two scrapes, and its counter then appears
once and never moves, which `increase()` reads as no fill at all.

**Why 1 m.** The landed step and the fill's first position are within a segment of each other, but
nothing makes one scrape see both. When a scrape falls between them with the step first, the step
is visible for one evaluation before the fill that forgives it. One minute is the next evaluation,
and every miss this rule exists for stays in its window for ten.

**Why a ticket and not a page.** A hole is honestly marked and never unmarked; a player skips it or
falls back to another rendition. It is a quality defect, not an outage. It becomes a page when it
arrives together with A5 on a channel whose codec has no generator.

**Two entirely legitimate reasons it moves. Read these before filing an issue.**

1. **The channel cannot be filled.** The generator refuses by name rather than filling with
   something the live init cannot decode, so on such a channel *every* outage produces this
   counter, this rule is the outage alarm and A1 is not. Three channels are worth telling apart:
   a channel whose **`segmentDuration` does not fit the stream** (not a whole number of frames, of
   48 kHz audio ticks, or of 12.5 µs, #1239) never opens a Configuration at all — refused at load if it declares `frameRate`, stopped before going on air if it discovers
   the rate, naming the duration to type instead, so a channel that stops without ever reaching LIVE
   is worth checking against its `segmentDuration` first (`docs/user-guide.md` section 5, rule 1);
   **AV1**, which has no generator — nothing to do at the node (`docs/user-guide.md` section 2,
   `docs/internal/reuse-risks.md` R-2); and **an HEVC channel the slate encoder refuses by name** —
   interlaced, or with transquant bypass, PCM, or tiles and wavefront together — fixable at the
   encoder. Weighted prediction is no longer one of them since hi265 v0.6.0 (#111).
2. **`filler.lossTimeout` was written down above 2·`d`.** The deadline backstop rules a position
   missing once the clock is two positions past it, and the fill will not write below what the
   backstop has already judged. A longer timeout hands the positions in between to the backstop
   first: about `(lossTimeout − 2·d)/d` more per track per outage beside the landed one, three to
   four in all at `lossTimeout: "10s"` on a 2 s grid. Expect a burst per outage and raise the rule's
   `2` to one more than the burst, or return the timeout to its derived default.

**What to do otherwise.** On an AVC/AAC channel at the derived timeout, and outside the two outages
close together above, a firing is a defect: a second miss in one outage, or a miss with no transit
beside it. Capture the channel, the track, and the ten-minute window, and file it — the guarantee it
falsifies is that a fillable channel produces no holes.

### A7 spans the archive refused

```promql
increase(fluxpackr_segments_refused_total[15m]) > 0
or
fluxpackr_segments_refused_total > 0
and count_over_time(fluxpackr_segments_refused_total[15m])
  < on (instance, job) group_left sum_over_time(up[15m])
```

No `for:`, **ticket**. The second reading is the counter's first appearance, which `increase()`
cannot see: section [1](#the-first-increment-trap) argues it.

**Why zero tolerance.** The archive refused a span because the unit that opened it contradicted what
the storage key already held — a regressed segment number, or a rewrite of completed bytes with
different ones. That is corruption upstream, and it is not something a healthy input does at any
rate. The channel drops the span and keeps running (ING-12 forbids hostile input from restarting a
channel), so this counter and its log line are the only evidence the span existed. The line is
repeated at most once a minute per track while refusals continue, carrying `sinceLast` and `total`.

**What it is not.** A healthy feed returning from a filler span: a position the fill wrote is the
fill's and the returning media for it is dropped (user guide, section 6.1). Nor damage on the wire:
a torn datagram, a sync byte that is not `0x47`, a PSI section whose CRC does not match, a payload
the demuxer cannot read — all dropped at the ingest→demux edge before anything downstream sees a
unit, and counted on `fluxpackr_dropped_units_total{edge="ingest-demux"}`, which
[A10](#a10-sustained-ingest-loss) reads. A timestamp damaged inside a well-formed PES header passes
the demuxer and is refused by the timing stage's plausibility clamp if it stepped far
([A8](#a8-implausible-timestamps)) or by the packager's settled-position guard if it stepped back a
few seconds — `packager: refusing a unit for a position already settled`, a WARN and no counter.
What reaches this counter is a unit for the position the packager has *open* whose bytes the store
already holds. So during an input fault read A10 first and A8 second; a flat A7 while those climb is
the layering doing its job.

**One cause that is not corruption: a CMAF-Ingest encoder delivering too late for its own `tfdt`.**
On `anchorSource: "cmaf-ingest-tfdt"` a position is the fragment's `tfdt` over `d`, so the encoder's
delivery delay is not absorbed by the anchor. An encoder whose fragments arrive more than 2·`d` after
their `tfdt` has every audio position closed short at the packager's deadline; the real frames then
arrive and are refused here, for as long as the encoder runs, and every video position gets a
`missing` row. The door names it once per input: `a cmaf-ingest fragment arrived further behind the
wall clock than this channel's anchor allows`, with `lagMs` and `boundMs`. The fix is on the
encoder, either its clock or its lookahead; nothing on this node changes the bound.

**The arrival-anchored transports reach it by lateness only without a reconnect.** A source on
SRT, UDP or RTP whose session was lost and bound again, and which came back with its old timeline
more than a segment plus the drift tolerance later than those timestamps say, is not placed at that
lateness (#471). What the return costs instead depends on the track: on the channel's video, a new
Interval ([A18](#a18-re-anchor-churn)); on a ladder leg other than the channel's reference video, that
leg's media dropped under [A26](#a26-media-this-node-could-not-anchor) until its keyframes open their
positions again; on an
audio track, a re-map of that track alone with no Interval. A return whose timestamps ran on through
the outage keeps its anchor. The same lateness **inside one session** (a UDP or RTP sender that went
silent without its socket failing, an eRTMP or arrival-anchored CMAF-Ingest session that stalled and
resumed late) is not told apart from a continuing source: nothing stamps it, so it is placed on the
anchor it left, every unit its whole lateness behind its arrival, and once that is past the 2·`d`
deadline grace the positions it lands on are refused here for as long as it stays late. Measured live
on UDP at `d` = 2 s while an offset bound still re-anchored it 42 s to two minutes later, that cost
22 to 124 positions per track completed short and 22 to 62 audio segments refused here. #726
re-anchored such a return at the return, and #609's offset bound re-anchored it later; both were
removed (decided 2026-10-12, ADR-0008's addendum of that date), so the cost now lasts until the
channel re-anchors for another reason or restarts, and is accepted. `docs/developer-guide.md` §8.14 has the mechanism.

**Why 15 m.** Long enough that a single burst of corruption produces one alert rather than three.

**What to do.** Look at the source. This and [A8](#a8-implausible-timestamps) are the same reading
caught one layer apart: A8 is the timing stage refusing to place a unit, this is the store refusing
to take the span it opened.

### A8 implausible timestamps

```promql
increase(fluxpackr_pts_implausible_total[15m]) >= 11
or
fluxpackr_pts_implausible_total >= 11
and count_over_time(fluxpackr_pts_implausible_total[15m])
  < on (instance, job) group_left sum_over_time(up[15m])
```

No `for:`, **ticket**. The second reading is the counter's first appearance, which `increase()`
cannot see: section [1](#the-first-increment-trap) argues it.

**Why 10 and not 0**, when A7 next to it is zero-tolerance. The plausibility clamp is a hostile-input
guard and it is *supposed* to fire on corrupt packets — refusing one unit and letting the channel
run is the clamp working, not the channel failing. What is not ordinary is a *run* of them, and a
run is what the counter shows: it counts each unit the clamp, or the pacer's `MaxLead`, refuses, so a
real event — a burst of corrupt timestamps, tens of units in a row — is tens of units, not one. (A ladder leg whose encoder restarted alone is not this shape: its units are honest, and
[A26](#a26-media-this-node-could-not-anchor) counts them.) Ten in fifteen minutes
sits above the single-packet noise floor and below anything that could be called a run, and the rule
fires on more than ten: on the eleventh.

**Why "more than ten" is spelled `>= 11`.** `increase()` scales the rise it saw out to the window's
edges, and that factor is never below 1: exactly ten units read a little over ten, so `> 10` fired
on them, while eleven always read 11 or more. `> 10.5` would guard a downward error `increase()`
cannot make and give up half the upward room, which a Prometheus whose samples cover only the end of
the window — one that has just restarted, or a new replica — needs. A stated limit: while a
Prometheus has under about four minutes of a node's samples, exactly ten can still read 11 or more
and fire. [A18](#a18-re-anchor-churn) and [A19](#a19-format-churn) are spelled the same way.

**What it is not: damage on the wire.** As for [A7](#a7-spans-the-archive-refused): a packet the
demuxer cannot read never reaches the timing stage, so a lost sync byte or a torn datagram is a unit
on `fluxpackr_dropped_units_total{edge="ingest-demux"}` ([A10](#a10-sustained-ingest-loss)) and
nothing here. This counter is the stage refusing a unit whose framing was intact and whose timestamp
was not. Below the clamp's 60 s it counts two shapes as well (#727): a unit whose PTS and DTS are a
whole segment or more apart, either way, which no encoder writes (bound amended from [0, d) to
(−d, d) on 2026-10-07, since CMAF-Ingest's `trun` v1 and eRTMP's signed composition time carry a
reordered picture's PTS before its DTS legally); and, on a feed with one timestamp per unit, a lone
unit whose timestamp left the timeline its neighbours agree on by more than the drift tolerance
(half a segment), wherever the stage releases what it held, a re-anchor's among them (#820).
Each is dropped, so a flip of one PTS bit counts the units of the one PES it hit: one, on video.
Still placed uncounted, as before #820: such a flip on the first unit after a silence, which nothing
held yet tells from a source whose timeline ran on through it; one on the only unit of a track's run
a re-anchor releases, with no unit before it on the new anchor to judge it from (an AAC unit an
encoder restart left held alone); and one on that track's next unit, which, with nothing placed to
step from, is judged on its drift alone and placed as it arrives. Dropping a reference frame costs
the picture up to the rest of its GOP as a held frame, decoded cleanly, with the sound uninterrupted (measured: 0.2 s on a B-frame feed, 1.8 s on
one without), and the packager counts the rest of that position's media on
`fluxpackr_dropped_units_total{edge="packager"}`; keeping it would mean repairing its timestamp
from its neighbours, which TIME-8 forbids. What is still placed: a timestamp off by less than the
tolerance, or on a B-frame feed a PTS within a segment of its DTS either way, lands up to one
position off with its track held well under the deadline grace. Units re-delivered from behind the
last one placed (a relay or an SRT reconnect sending again what it sent), a stretch of them or one
on its own on a decode time among the track's last placed units (two segments of them, at least
256), are honest duplicates, not counted, and refused one layer
down by the packager's settled-position guard as a WARN line with no counter, as is a timestamp
stepped back inside the tolerance. So is a stretch whose own steps continue one another wherever it
sits: only a unit continuous with neither neighbour is counted.
A track whose own timeline moved is not here either: that has its own counter,
[A26](#a26-media-this-node-could-not-anchor), and an audio track whose timeline steps is repaired
rather than counted at all.

**What to do.** Identify the track. A run here means that track's timestamps are corrupt upstream:
look at the encoder or the feed's mux, or, on a channel anchored on arrival, for an encoder clock
running fast enough that the pacer's `MaxLead` refuses its units. A ladder leg whose encoder restarted alone is not counted
here; its units agree with each other and go to [A26](#a26-media-this-node-could-not-anchor), which
is where `DEGRADED` and a gap in that rendition's playlist are read.

---

## 5. Edges, storage and supervision

### A10 sustained ingest loss

```promql
rate(fluxpackr_dropped_units_total{edge="ingest-demux"}[5m]) > 3
```

`for: 15m`, **ticket**.

**Why not zero.** NFR-3 gives the two transport edges opposite policies. Below the merge,
`fluxpackr_dropped_units_total{edge="demux-trunk"}`, dropping is forbidden, and the merge keeps that
by blocking: nothing in this build counts a unit there, so the series reads 0 and no rule reads it.
This edge's policy is the opposite one: a bounded reorder window drops with gap accounting (ING-11),
so a non-zero count on a lossy network is normal operation. A zero-tolerance rule here would fire on
every deployment with a real network under it.

**Why 3 a second, and three caveats that matter more than the number.** This is the weakest
threshold in the document and the first one a deployment should retune. It is not derived from a
measurement or from a constant in the code, only from arithmetic:

1. **There is no counter of units received**, so this cannot be a loss *ratio*. It is a rate, and a
   rate has to be anchored to a bitrate. A 6 Mbit/s HD transport stream carried as 7-packet RTP
   datagrams is about 570 datagrams a second (7 × 188 × 8 = 10,528 bits each), so three a second is
   roughly half a percent of the stream. **A channel materially away from ~6 Mbit/s needs this
   recomputed** — at 1.5 Mbit/s it wants to be under one a second.
2. **The unit is not uniform.** A datagram lost in the reorder window counts once and takes seven
   transport packets with it; a transport packet the demux could not use counts once and takes one.
   The counter mixes two granularities that differ by a factor of seven, so its absolute value is a
   signal of trend rather than a measurement of loss. A datagram that arrives after the reorder
   window has already declared its gap lost is counted twice, once as the gap and once as late.
3. **On plain UDP this rule is close to blind.** UDP carries no sequence number, so the reorder
   window has nothing to detect loss *by* and counts nothing at all; what remains on a UDP channel
   is malformed datagrams and demux errors. Network loss on UDP shows up one layer down as
   continuity-counter errors, and eventually as concealment or a marked gap — not here.

**Why 15 m.** A burst of loss is weather. A quarter of an hour of it is a path.

**What to do.** Look at the contribution network, not at the node. `fluxpackr_ingest_jitter_seconds`
and `fluxpackr_ingest_reordered_packets_total` are the two series that say whether the loss is
bursty or steady, and whether reordering is recovering any of it. On a datagram transport
`fluxpackr_ingest_bitrate_bps` and `fluxpackr_ingest_datagrams_per_second` say whether the input is
delivering less than it was, which is the question this rule cannot ask on plain UDP (caveat 3); read
`fluxpackr_ingest_rate_age_seconds` beside them, because a silent input holds its last bitrate rather
than publishing a zero. Section [7](#7-watched-but-not-alarmed) has why none of the three is a rule.
A plain-UDP input that counts one stray datagram every 5 s or so, logged once as "not a whole number
of transport packets: 28 bytes", is receiving a neighbour's RTCP: an RTP sender sends its sender
reports to its own input's port + 1, and an RTP input ignores them but a UDP input cannot. Move one
of the two inputs (`docs/user-guide.md`, "Inputs and doors"). A datagram an input's `allowSources`
refused is not counted here: it is the door's refusal, on `ts-ingest` (#826, #827).

### A28 media discarded continuously

```promql
sum without (track) (
  increase(fluxpackr_dropped_units_total{edge=~"timing-reanchor|timing|sink|packager|cmaf-ingest|ertmp-ingest|ts-ingest|hls-pull"}[5m])
) > 0
```

`for: 30m`, **ticket**.

**What it is.** The eight stage edges each count one stage's deliberate discard, and each discard is
the cost of an event that has a signal of its own ([section 7](#7-watched-but-not-alarmed)): a
return from filler, a re-anchor, a stop, a hole in the input. Such an event discards a burst, a
segment or two of media at most, and the edge then stands still. An edge that moves in every
five-minute window for half an hour is not paying for an event: a stage is discarding media
continuously. Four shapes are known. A track whose format epoch cannot be packaged is quarantined on
the `sink` edge until an epoch that can arrives, and every unit it sends meanwhile is dropped. A
track a `degraded` start opened without has its units dropped on `sink` until its parameter sets
arrive, at that track's unit rate: about 47 a second for 48 kHz AAC (#764). A sender a UDP or RTP
input's `allowSources` does not name, still sending to its port, moves `ts-ingest`'s `track=""`
series at its datagram rate (#826): the rule tickets it, and the fix is that sender or the list.
An `hls-pull` audio track on `hls-program-date-time` whose segments are not a whole number of
milliseconds under a millisecond PDT drops about one frame per overlap on the `hls-pull` edge, in
every window: 75 per five minutes for 48 kHz AAC at d = 2 s, none for SVT's 48 kHz at 3.2 s
([below](#reading-an-hls-pull-inputs-refusals-and-failed-requests); user, O1 on #1314). That ticket stays firing for as
long as the channel runs, and nothing on the node clears it.

**Why every window for 30 m.** `for: 30m` on a five-minute `increase` holds only while every
evaluation's window saw the edge move. One return from filler or one re-anchor moves its edges for
the five minutes its step stays in the window, and then the condition clears and `for:` starts
again, so a burst never reaches thirty minutes. Two bursts more than five minutes apart do not
either.

**Why the sum over `track`.** The question is whether the edge is moving at all, and a stage edge
has a series for every declared track, at zero until something drops. The sum keeps the rule one
alert per channel and edge; the per-track series under it say which track
([below](#reading-a-stage-edge-per-track)).

**What else fires it.** Sustained loss on the input cuts a position short at every hole, so the
`packager` edge moves with [A10](#a10-sustained-ingest-loss); a contribution path that keeps
restarting moves `timing-reanchor` and `packager` with [A18](#a18-re-anchor-churn). Read those first: this rule then confirms that the path is costing
media, and what it costs.

**What to do.** Find the track: `sum by (track) (rate(fluxpackr_dropped_units_total{channel="<channel>",edge="<edge>"}[5m]))`,
and convert its rate to seconds of media lost per second by the track's frame duration. On `sink`,
a track at `fluxpackr_track_missing = 1` since the channel started is a degraded start's absent
track, and one that stopped producing while the channel ran is a quarantined epoch: look at the
parameter sets the encoder sends on that track. On any other edge with none of the rules above firing, file it, with the channel, the
edge, the track and the window.

### A11 spill tier refusing packs

```promql
increase(fluxpackr_spill_packs_refused_total[30m]) > 0
or
fluxpackr_spill_packs_refused_total > 0
and count_over_time(fluxpackr_spill_packs_refused_total[30m])
  < on (instance, job) group_left sum_over_time(up[30m])
```

No `for:`, **ticket**. The second reading is the counter's first appearance, which `increase()`
cannot see: section [1](#the-first-increment-trap) argues it.

**Why this series and not `fluxpackr_partition_evictions_total`.** Read section
[1](#the-eviction-trap). Evictions climb continuously and harmlessly on any node with a spill tier;
this is the series that says depth is being lost.

**Why zero tolerance.** Reaching the quota refuses the pack being written rather than evicting a
resident one — eviction order belongs to `window`, and a quota that evicted would be a second
retention policy competing with the first. So a refusal is not a tuning signal that arrives
gradually; it is the moment the tier stopped being able to do its job.

**Why 30 m.** Once the quota is full, refusals arrive on every partition roll. A long window turns a
continuous fault into one alert.

**What it means.** Liveness is unaffected and no player watching the live edge notices anything: the
RAM ring keeps serving its hot tail and the channel keeps packaging. What is being lost is **how far
back a viewer can seek**.

**What to do.** Raise `node.segdirQuota`, or shorten `channel.window`, or add volume. This counter
is the only place the degradation shows: [A12](#a12-time-shift-depth-below-the-window) is the
retention *policy* and does not move when a pack is refused.

### A12 time shift depth below the window

```promql
fluxpackr_time_shift_depth_seconds < 60
```

`for: 15m`, **ticket**.

**Read the name as the policy, not the servable depth.** The gauge is the retention arithmetic below,
not a measurement of what can be served; lost servable depth is
[A11](#a11-spill-tier-refusing-packs)'s. And it has a blind band: the depth is
`(ceil(W/S)+1)·S` for window `W` and partition size `S` = K·d, so at d = 2 s (S = 10 s) a window of
41–50 s reads 60 s and one of 51–59 s reads 70 s, and `< 60` never fires for them; at d ≥ 6 s it can
never fire. A window shorter than a minute is caught only where the arithmetic lands under 60.

**What this series is.** The janitor's own retention arithmetic, per channel: resident partitions
times the effective partition size, derived from `channel.window` and the grid's segment duration.
It is **at least** the configured window by construction — the rounding margin `residentPartitions`
banks, never less — so it states the depth the node is keeping *to*, not the depth it has managed to
keep.

**Why 60, and what a firing means.** 60 is `channel.window`'s schema default for a channel without
`thumbnails: true`, and this rule is a comparison against it. A thumbnails channel's default, and
its least window, is the image playlist's minimum (94 s at `d` = 2 s, above 60 on every grid;
#1162), so a firing is never a thumbnails channel's default. Since the series cannot read below the
configured window, the only way it goes under 60 is that the window itself is under 60: a reapply
that shortened it, or a deployment whose window was never a minute. **A deployment that changed
`window` must change this number with it** — the same limitation as A5's, and for the same reason:
there is no series carrying a channel's configured window. Read a firing as *the retention policy in
force is shorter than the minute this document assumes*, not as a measurement of history that went
missing.

**What it does not watch.** Not the bytes: a tier that stops holding what the policy promises does
not move this gauge at all, because resident partitions go on being computed from `window` whether
or not a pack reached the volume — that is why [A11](#a11-spill-tier-refusing-packs) alerts on the
refusal counter. And not the manifest: `@timeShiftBufferDepth` is clamped on its own terms, to the
retention floor while the oldest Period is the Configuration in force and to where the
Configuration's own numbering begins. A restart that **resumes** its namespace — `segdir`
configured, declaration unchanged — reads the committed positions off the packs, so this gauge and
the documents agree within one partition roll; a restart that **mints** — an edited declaration, a
cleared `segdir`, or no spill tier at all — inherits nothing, so this gauge reads the full window as
soon as a partition rolls while both manifests advertise only as far back as this Configuration has
run. That disagreement is legitimate and **no rule in this document sees it**; the restart is the
only clue, and the deployment that edited the declaration is the thing to correlate it with.

**Why 15 m.** The gauge moves on the next partition roll rather than at the moment a `SIGHUP`
changes `window`, while the manifests re-render against the new window on their next refresh, so
there is a legitimate window after a reapply during which the two disagree, and this fuse is longer
than it.

**What to do.** Compare the channel's configured `window` against this rule's 60. If a reapply
shortened it deliberately, retune the rule; if not, the config in force is not the one intended, and
one roll is how long it takes the gauge to follow a correction. Lost bytes are A11's fault and are
not visible here.

### A13 restart storm

```promql
increase(fluxpackr_channel_restarts_total[10m]) >= 3
```

No `for:`, **ticket**.

**Why 3 in 10 m.** Both numbers come from the supervisor's own policy rather than from taste.
`node.restart.window` is 10 m and `node.restart.maxIn` is 5, so this rule uses the supervisor's own
window and fires at three of the five restarts it allows — leaving two attempts of warning before
the channel is given up on for good. A rule at 5 would arrive at the same instant as
[A14](#a14-channel-given-up) and tell nobody anything new.

**Why the counter and not the gauge.** The counter *stops moving* when the channel reaches the storm
limit, which is exactly what makes a flapping channel and a given-up one distinguishable. That is
this rule's subject: a channel that is still retrying.

**What to do.** `/api/streams` carries the failure reason. A channel that restarts on a schedule is
usually a configuration fault — a wrong port, a typo'd multicast group — rather than a transient.
Expect the viewer reports to outlast the storm: an MSE player (hls.js, dash.js) that went fatal
during one of the restarts does not come back on its own, so someone who never reloaded the page is
still looking at a dead player after the channel is healthy again. A reload brings them back, and
`docs/developer-guide.md` §8.10 has why. This is a *channel* restart and not a process one, so the
DVR window the node advertises is unaffected; what each restart costs is the seconds of content
between the failure and the recovery, which arrive in the window as a gap the manifests mark
(`EXT-X-GAP`, a SegmentTimeline break) rather than as positions that 404, so a viewer seeking across
a storm skips and does not stall.

### A14 channel given up

```promql
fluxpackr_channel_lifecycle{lifecycle="failed"} == 1
```

No `for:`, **page**.

**Why a gauge here and a counter in A13.** `failed` is terminal. The channel exceeded its storm
limit, stopped retrying, and is off air; the restart counter has stopped moving, so nothing rate-
based can see this state. What an operator pages on is a channel that *is* failed, not one that once
restarted, and only the gauge says that.

**Why no `for:`.** The state is already the product of five restarts across ten minutes. The delay
has been served.

**The other way in: an input that cannot be packaged as configured.** Such a channel fails at once,
with no restart, because the same chain against the same input would fail the same way. One is a
keyframe interval that does not divide `segmentDuration` (TIME-9; the user guide's "Keyframe
interval" row), refused on the third keyframe of an unbroken feed. The channel's failure reason in
`/api/streams` (`reason`) names the track and both numbers, as in `track v720: GOP
3s does not divide segmentDuration 2s`; set the encoder's keyframe interval to a divisor of
`segmentDuration`, or `segmentDuration` to a multiple of it.

**What to do.** Recovery is an operator act, by design: a permanently misconfigured channel and a
transiently failing one have to look different in every signal, and retry-forever makes them
identical. Fix the cause, then `SIGHUP` to re-admit. A failed channel's window is released one
window after it fails, its segments, packs and quota share included, so a re-admit after that starts
with an empty store; a re-admit whose input is back inside the window resumes on what it held. A
`stopped` channel, one whose source closed and took its chain down with it while it stays
configured, is released the same way, one window after it stops (#785). A channel re-admitted
while that release runs keeps the pack it has opened since (#970). A failed or stopped channel keeps
its slate generator, which the next regeneration of a filler position in its window would rebuild
anyway; a channel a reapply removes or no longer admits drops it. A channel a reload or
transaction stopped, and every channel of a draining node, releases nothing this way.

### A15 readiness flapping

```promql
changes((max by (instance) (fluxpackr_channel_state{state="LIVE"}))[30m:1m]) > 4
```

No `for:`, **ticket**.

**What this expression is, and what it is not.** `/readyz` is an endpoint, not a series, so this is
the metric *shadow* of it: under the default `node` policy, readiness is the node having at least one
channel `LIVE` and inside `readiness.freshnessBound`, and `max by (instance)` over the live state is
the first half of that predicate. It is not a measurement of the endpoint. If your load balancer's
probe results are themselves scraped, those are the better signal and this is the fallback. The
half this expression leaves out — a channel wedged in `LIVE` while producing nothing — is
[A5](#a5-a-track-stopped-producing)'s.

**Why `FILLER` is not in the selector.** A channel serving slate is on the grid and answering for its
positions, and it is still not a channel to send viewers to: a node all-on-filler with dead inputs
must not report ready (MON-14). Readiness reads `LIVE` only under `node` and `strict`. The one policy
that would put `FILLER` back in this selector is `freshness`, which reads the grid and not the state
— if that is what `readiness.policy` says on these nodes, add it back and drop the state term
entirely.

**Why 4 in 30 m.** Each crossing moves the node in or out of the load balancer's pool and drains the
players on it, so the cost of a crossing is paid by the audience. The machine's own flap guard
already bounds transitions, so at the node level half an hour should contain zero or one crossing; a
flap that loses a video position's head costs one `DEGRADED`, which *is* a crossing here. Five is
well past anything the guard explains.

**Why a dip shorter than a minute is not a crossing.** The subquery reads the state once a minute,
at the minute marks, so a dip out of `LIVE` that begins and ends between two marks is not seen, and
that is the intent: a balancer takes a node out of its pool only after several failed probes in a
row, so a dip of under a minute is one its own probe will likely miss. A dip that spans a mark is
counted however short it is, so a sub-minute dip is sometimes counted, never always.

**What to do.** Find the channel whose production is intermittent. A node with one channel inherits
that channel's stability directly, which is worth knowing before concluding the node is at fault.

---

## 6. Timing and delivery

### A16 ingest clock skew

```promql
abs(fluxpackr_ingest_clock_skew_seconds) > 5     # for: 10m, ticket
fluxpackr_ingest_clock_skew_seconds < -30        # for: 2m,  page
```

**Where both numbers come from.** The timing stage's plausibility clamp refuses a unit whose PTS
implies a grid position more than **60 s** from its wall-clock arrival, and that constant carries its
own argument: ordinary encoder buffering, mux jitter and NTP-class clock skew all stay under a few
seconds in practice, so 60 s is two orders of magnitude past ordinary jitter. Both thresholds here
are derived from that one number rather than invented beside it.

- **5 s** is the first reading that is not explainable as ordinary jitter. `for: 10m` because a
  drifting clock drifts steadily and a momentary excursion is not drift, while what can put the
  gauge past 5 s briefly is a delivery stall or a burst, and those are seconds. Nothing corrects a
  drifting source clock (ADR-0008's 2026-10-12 addendum), so a clock's drift alone reaches 5 s in
  time: about 28 h at 50 ppm, 1.5 h at 900 ppm, 8 minutes at 1 %
  ([Reading the clock series](#reading-the-clock-series)). This ticket is the early warning both for
  an offset that is not drift and for a clock walking either way: towards the page below when it is
  slow, and towards the pacer's bound when it is fast, which has no page.
- **−30 s** is half the clamp, on the behind side. A slow encoder clock gets here on its own, and
  walks on to −60 s, where the clamp refuses its units and the stage re-anchors. Other offsets that
  get here: an encoder that started its timeline in the wrong place, or a feed being replayed.
  `for: 2m`, because at half the clamp the remaining margin is measured in minutes. That is the margin
  to the clamp, not to loss: a slow clock starts losing positions' tails at the packager's `2·d`
  grace, long before −30 s (11–22 h at 50 ppm; [section 7](#reading-the-clock-series)'s "A slow
  clock loses positions' tails"), and even the 5 s ticket arrives after that.
- **Ahead, nothing pages, because the gauge stops at about 30 s.** The gauge is the last unit the
  track *placed*, and on a channel anchored on arrival the pacer refuses a unit whose position leads
  the clock by more than 30 s (`defaultMaxLead`, counted as [A8](#a8-implausible-timestamps)) before
  it is reported. The clock is the channel's newest arrival on any track, so a fast encoder clock
  walks the gauge up to 30 s plus however far that track's own arrivals trail the newest one (on a
  transport stream, up to the mux's audio/video interleave), and no further. The output does
  not then stop: the refusals open a gap in the track's timestamps, and once it is half a segment
  wide (the drift tolerance, ADR-0008) the stage re-anchors on its own —
  `fluxpackr_reanchors_total{cause="timeline"}` moves, and the ~30 s of media the pacer was holding
  ahead of the clock is discarded on `fluxpackr_dropped_units_total{edge="timing-reanchor"}`. The
  gauge restarts near zero and the cycle repeats every 30 s of lead: about 8 h at +1000 ppm,
  50 minutes at +1 %. Each cycle skips about 30 s of the programme, which is accepted for now and to be
  solved later (#1045); the trigger to revisit it is this ticket firing on the ahead side for a real source. A
  rule on the gauge beside the refusals would be true for half a segment of media per cycle and
  could meet no `for:`; the ticket above fires for most of each cycle, from 5 s on, and is the
  ahead side's alarm.

**What to do.** Check NTP on this node and on the encoder — and read
`fluxpackr_node_clock_slew_ppm` before you decide which, because it is the series that says which of
the two is moving ([Reading the clock series](#reading-the-clock-series) in section 7). A reading
near 30 s ahead is a burst on [A8](#a8-implausible-timestamps)'s counter and a timeline re-anchor
away, after which the gauge reads near zero again and starts the next climb; one past −30 s does the
same at −60 s. A reading that climbs steadily is a drifting clock, and nothing in the node pulls it
back for good: fix the encoder's clock, then restart the channel to re-anchor it.

**NTP gives the position, not the frame.** The gauge reads arrival on this node's NTP-disciplined
clock, and the anchor snaps a keyframe's arrival on that clock to the grid. NTP is good to about a
millisecond (offsets of 19 µs and 140 µs measured on two machines for epic #1254's timing study,
2026-10-21), so it settles which position the anchoring keyframe opens and nothing finer: a reading
of a few milliseconds says nothing about a frame out of place. Where each frame sits against its
slot is the encoder's timestamps, read on
[Reading the input's shape](#reading-the-inputs-shape)'s series; the user guide's section 5, "Input
requirements", states what each anchor source promises.

**What it means on a channel whose anchor is the encoder's own timeline.** The 60 s clamp does not
apply to a channel running on `anchorSource: cmaf-ingest-tfdt` — its grid position is the
fragment's own `tfdt` over `d`, so there is no arrival-time claim for a unit to be implausible
against (ING-14). The gauge keeps reporting, but it is then measuring the encoder's **delivery
latency** and not its clock. Which channels those are is `timeline_inherited` on each input in
`/api/streams`, the channel's declared anchor rather than its transport: a CMAF-Ingest channel that
declared no `anchorSource` reads `false`, and everything above applies to it unchanged. On the
channels that read `true`, a large, steady reading is a contribution path with a deep buffer, not a
clock to fix; the units are not clamped, so it does not walk into A8 (a corrupt timestamp on this
path is refused by the door, as `reason="off-grid"`); and its rate is no measure of the encoder's
clock. To exclude them from this rule, scope it by the anchor series:

```promql
abs(fluxpackr_ingest_clock_skew_seconds)
  unless on (channel) fluxpackr_channel_anchor_nondeterministic{source="cmaf-ingest-tfdt"} == 0
```

The shipped rule is deliberately left unscoped: a delivery latency of thirty seconds is a problem of
its own, and a rule whose expression silently drops channels is worse than one whose page says what
it means where. [A25](#a25-anchor-not-deterministic) is the rule that reads that series as a
condition.

### Reading the input's shape

Four series, one paragraph each below, say what a video track's timestamps look like before they cost
anything. None of them is alarmed, and nothing in the node acts on them (epic #1254 decision 15).
No residual rule ships either (the user's decision on #1259, 2026-10-27). A rule at the 1 ms line
would fire on feeds the contract accepts, since an OBS-class sender's ±1 ms stamps read up to 2 ms
against its own keyframe. A step is not visible in the residual, which is a frame's distance to the
nearest frame slot and so never exceeds half a frame. A step shows elsewhere. On `arrival-time`, on
the reference video the cut rule re-anchors on it, so [A18](#a18-re-anchor-churn) counts it on
`fluxpackr_reanchors_total{cause="timeline"}`, and on another leg it is judged against the band and
refused when outside it, on [A26](#a26-media-this-node-could-not-anchor) (#1262). On an inherited
timeline the encoder's timestamps are the positions and no step is judged (ING-14), though the
series still fills. The noise's half-frame line depends on the channel's frame rate, which no series
carries. The line and the readings below are for a dashboard, or for a rule scoped to channels of
one rate.

**`fluxpackr_ingest_pts_residual_seconds{track,side}`** is each placed video frame's distance from
the nearest slot on the frame lattice. `side="early"` is a frame stamped before that slot. `side="late"`
is a frame after it or on it, so a clean feed fills `side="late"`'s `le="0.0005"` bucket and no
other. The lattice is the anchoring keyframe's, and that keyframe carries the input's jitter too, so
a feed jittered by ±J reads up to ±2J. The contract's line, with its source:

| Line | 25 fps | 29.97 fps | 50 fps | 59.94 fps | Source |
|---|---|---|---|---|---|
| RTMP's quantisation band, 1 ms | `le="0.001"` | `le="0.001"` | `le="0.001"` | `le="0.001"` | FLV v10.1 stamps in whole milliseconds, each up to 0.5 ms off its frame, and the anchoring keyframe's stamp is rounded too, so an RTMP sender's residual reaches just under 1 ms without jitter |

Half a frame is the series' ceiling, not a line in it: a frame more than half a frame after one slot
is nearer the next and reads as early against it, so no residual exceeds half a frame (a tie at
exactly half reads late). The 20 ms and 10 ms edges hold half a frame at 25 and 50 fps; at 29.97 and
59.94 fps it falls between edges and reads at the next one up (decision 6 on #1259). The share of a
track's frames past the 1 ms line:

```promql
1 - sum by (channel, track) (rate(fluxpackr_ingest_pts_residual_seconds_bucket{le="0.001"}[10m]))
  / sum by (channel, track) (rate(fluxpackr_ingest_pts_residual_seconds_count[10m]))
```

Past 1 ms on a feed that is not RTMP, the encoder stamps its frames on a clock coarser than the
frame, or a muxer between it and the node restamps them.

**`fluxpackr_ingest_frame_noise_seconds{track}`** is σ of the residuals from frame to frame. It is
estimated from the moving range of consecutive residuals, an EWMA with weight 1/256, about ten
seconds at 25 fps (the estimator decision 15's numbers were measured with). A step moves it once
and jitter moves it on every frame. It reads 0 on a clean feed, about 0.38 ms from OBS at 59.94 fps
over RTMP, and about 0.036 ms from a capture camera. When `3 × σ` reaches half a frame (20 ms at 25
fps, 16.68 ms at 29.97, 10 ms at 50, 8.34 ms at 59.94), the node logs `timing: the input's
frame-to-frame noise reached half a frame` with the track, σ and half a frame, and logs `fell back
below half a frame` when it drops back. Past that line the cut rule cannot tell this track's jitter
from a jump, so its keyframes open Intervals at random. Fix the encoder's timestamping. Nothing on
the node absorbs it.

**`fluxpackr_ingest_jumps_within_noise_total{track}`** counts the jumps the node judged that the
track's noise band, `3σ/√N` over the N frames judged, would have absorbed. Each one still opened its
Interval and is on A18's counter. Compare the two counters over a window. Most of a channel's
timeline re-anchors landing here means they are its jitter and not steps in its content. That is
the evidence for gating on the band, which no build does yet.

**`fluxpackr_output_identity_violations_total{track,identity}`** counts positions this node wrote
that break one of the output's two identities with no timeline row recording why. It sits beside a
WARN naming the track and the position. `identity="tfdt-chain"` is a position whose tfdt is not the
previous position's plus its duration within one Interval (TIME-3). `identity="extinf-sum"` is a
position whose media is more than one frame off the EXTINF its row states (RFC 8216 §4.3.2.1). GEN-8's
short, padded and spliced positions and every re-anchor break the chain by design and are not
counted. A padded or spliced position that opened late is listed at nominal and short by its head,
which is accepted and also not counted. The series is exported from zero for every track and stays
there. An increment is a packager defect, not an input fault: file an issue with the WARN line and
the position's segment.

### A17 audio video drift

```promql
fluxpackr_av_drift_seconds > 0.1
```

`for: 10m`, **ticket**.

**Why 100 ms, and why this is the weakest number in the document.** The broadcast reference for
audio/video sync is EBU R37: audio no more than about +40 ms ahead of video and −60 ms behind before
the error is perceptible. But this series is not a lipsync measurement — it is the absolute
difference between the *anchoring skews* of the reference audio and video tracks, i.e. how
differently the two tracks' PTS-versus-arrival relationship behaves at the grid. It is measured
where the packager places units, not where a viewer perceives them, and it is coarser than the
perceptual limits by an amount nobody here has quantified. So 100 ms is set deliberately **above**
the tighter perceptual limit rather than at it: at 40 ms this rule would alarm on its own
instrument's noise. A reading over 100 ms means the two tracks disagree about when they arrived by
more than any encoder pipeline should, which is where a lipsync fault would *start*.

**One offset the node leaves, and how large it gets.** When only the audio's timeline restarts, the
audio is re-mapped alone (#233), with no Interval, to the offset the audio itself took under this
Interval, or, where the audio has placed nothing under the anchor yet, to that of the first video
track by name that has one. On a drifting clock both tracks have moved on from that offset by the
drift the clock has run since the anchor, so the restored audio sits that far from its pictures
until the next channel re-anchor (#653): 150 ms fifty minutes into an Interval at 50 ppm, past EBU
R37's 40 ms early or 60 ms late, and 1.5 s at ±500 ppm. It takes an arrival-anchored channel (a
`cmaf-ingest-tfdt` channel never re-maps, since its positions are the encoder's own), a restart of
the audio's timeline alone, and a drifting encoder clock, and it grows with the time since the
anchor. The correction that held it to milliseconds read the clock-skew estimator's slope and was
removed with it (ADR-0008's 2026-10-12 addendum); this cost is accepted. `docs/developer-guide.md`
§8.15 has the mechanism.

**What to do.** Play the channel. If the picture and sound are in sync, the number to change is this
one, and changing it is a legitimate outcome.

### A18 re-anchor churn

```promql
sum without (cause) (increase(fluxpackr_reanchors_total[1h])) >= 7
```

Summed over `cause` (#759), so it counts every re-anchor of the channel as before the label; a
query or dashboard that reads the counter should sum it the same way, or read one cause on its
own: `rebind` (a session that followed a lost one, back on the
timeline the lost one was on, #471), `timeline` (every other break: an encoder restart, over a new
session or not, a PCR break, a switch to another encoder, a parameter-set epoch, a frame
rate that settled anew). A 33-bit PTS wrap is none of them: the stage carries a track's timeline
across it and the counter does not move (#1061). A cause is the verdict that opened the boundary, so an SRT, UDP or
RTP encoder killed and restarted is `timeline` although its new session followed a lost one.
A re-anchor that reaches the counter with no cause, which the stage never sends, is counted as
`timeline` and logged as an ERROR naming the channel and the track, "the anchoring stage opened an
Interval with no re-anchor cause": a bug to report.

No `for:`, **ticket**.

**Why 6 an hour.** A re-anchor is an Interval boundary — a timestamp discontinuity the anchor could
not absorb — and every one of them is a discontinuity that every player has to absorb, plus a
timeline event, plus a new Interval row. One an hour is a fact of life on a contribution path. Seven
is a path that is restarting, and the audience is paying for each one. "More than six" is spelled
`>= 7` for the reason [A8](#a8-implausible-timestamps) gives. The counter is exported from 0 for
every channel, so it needs no first-increment arm.

**The five things that are one.** `IntervalAnchorBroken` is the closing reason for all of them: an
**encoder restart**, a **PCR break** absorbed as a re-anchor rather than as a
reconfiguration, an **eRTMP republish** under `republish: "replace"` — the second publisher's
timestamps start where they like while its arrival stamps carry on — a **redundancy switch**
between two legs of a hot/standby pair fed by two encoders, since two encoders are two clocks
(section 6.9 of `docs/user-guide.md`), and a **late return**: a source back with the timeline it
left off on but later than those timestamps say, typically a relay replaying from a buffer, when
its SRT, UDP or RTP session was lost and bound again (#471). A drifting clock is not one of them:
nothing re-anchors it ([Reading the clock series](#reading-the-clock-series)), and nor is a 33-bit
PTS wrap, which the timing stage unwinds into the Interval in force (#1061). They are one
condition because from the grid's point of view they are one event: a timeline the anchor in force
no longer places. In four of them that is a new clock; in the late return it is the same clock,
arriving late. Two of the five are ordinary operator actions rather than
faults, which is what to hold in mind when this rule fires — a channel that failed over twice and
had its encoder swapped once has spent three of its six an hour, and none of them is a defect.

**More of them than before, on feeds the packager was already losing.** A re-anchor is also what the
stage does at the first key frame that lands off its position's boundary, after a hidden timestamp
step or an off-phase restart (#1079), and after a backward step of under a frame (#1101): `timeline`
cause, one `EXT-X-DISCONTINUITY`, one position (of d) lost as `EXT-X-GAP`, where the packager used to drop
every later video position. On a millisecond-clock feed with jitter the counter moves more often than
it did (10,629 against 6,820 in the measured set), on positions that were being lost anyway. A ladder
leg that steps alone is no longer a re-anchor of the channel (#1105, ADR-0012). The user guide's
"Known rough edges" says the issues deferred on 2026-10-16 are fixed (#1102, #1103, #1104, #1106). Audio
arriving well ahead of its video is an accepted known limit (#1109, user, 2026-10-28): the user guide's
"Known limits" under [Input requirements](user-guide.md#input-requirements) states it.

**A redundancy switch is not always a fault, and what it cost is not in this ticket.** What you see
is a `SourceSwitched` row, an Interval only when the two legs' timestamps never met, and, for some
pairs, an `EXT-X-GAP` where the switch lost a position. A pair whose timestamps match is continued
with no Interval, and a failover on it can publish drifted pictures until the new leg's next IDR
with nothing recorded. Which pair does which, and what each costs, is user guide section 6.9, "What
a switch costs". Under `switchBack: "preferred"` the move back to the active can lag its recovery
by up to one of its GOPs, since it is made on the active's IDR, and is immediate when it declares
no video; under `"manual"` the channel stays on the standby by design.

**What to do.** The encoder or the contribution link, unless the timeline says otherwise. Each
re-anchor is logged with its interval ID, so the timeline says exactly when they happened, whether
they are periodic, and — for the two operator-driven causes — whether a `SourceRepublished` or a
`SourceSwitched` sits beside them.

### A19 format churn

```promql
increase(fluxpackr_format_changes_total[1h]) >= 4
or
fluxpackr_format_changes_total >= 4
and count_over_time(fluxpackr_format_changes_total[1h])
  < on (instance, job) group_left sum_over_time(up[1h])
```

No `for:`, **ticket**. The second reading is the counter's first appearance, which `increase()`
cannot see: section [1](#the-first-increment-trap) argues it. Both readings are spelled `>= 4`, for
the reason [A8](#a8-implausible-timestamps) gives, and spelled alike so that they cannot come apart
by one.

**Why 3 an hour.** A parameter-set change after a track's opening epoch is an encoder reconfiguring
mid-stream. A reconnect's restated opening epoch is explicitly *not* counted, so every unit of this
counter is a genuine change. Some of them can be absorbed inband; the ones that cannot open a new
**Configuration**, which is a new grid, a new storage namespace, and a new `configID` in every URL.
Four an hour means the rendition's identity is not stable, and an unstable identity fragments the
archive.

**Which inputs it sees: the transport-stream doors only.** The counter is the TS demuxer's, so it
moves for UDP, RTP and SRT inputs alone. A CMAF-Ingest or Enhanced RTMP input whose format changes
moves nothing here, and on those channels this rule is silent however often that happens.

**What to do.** Pin the encoder's output format. This is nearly always a configuration problem at the
source rather than a fault.

### A25 anchor not deterministic

```promql
max_over_time(fluxpackr_channel_anchor_nondeterministic{source="cmaf-ingest-tfdt"}[5m]) > 0
```

No `for:`, **ticket**. (The number is the next free one; the rules are not renumbered, because every
`runbook_url` in `deploy/alerts.yaml` and every link in this file is an anchor built from it.)

**This rule cannot fire in this build**, and it is listed in
[section 8](#8-conditions-that-cannot-fire-in-this-build) with the reason. The rule and this section
stay because they are what a 1 will mean on the day an anchor source that can fall back ships.

**What a 1 here is.** The label is what the channel *declared* and the value is what this build is
*running on*, so a 1 under `cmaf-ingest-tfdt` is the one reading of this series that is a fault: a
channel that asked for the deterministic anchor and did not get it. It is numbering its segments from
the arrival of an IDR instead of from the encoder's own `tfdt`, which means two nodes serving that
channel can differ by exactly one segment for the life of the anchor (ADR-0002) — so the channel is
not byte-identical, and anything built on that being true is quietly wrong. `{source="arrival-time"}`
is constantly 1 by construction and means only "this channel uses the fallback", which is not a
condition; the rule therefore matches the deterministic source alone.

**The first thing to check is the encoder's timeline, and it is not what this series says.** On this
anchor a fragment's grid position *is* its own `tfdt` divided by `d`, against a grid whose origin is
the Unix epoch — so an encoder must count its decode times from that origin too, and one that starts
at zero puts the channel's live edge in **1970**. The CMAF-Ingest door refuses that at the source:
the first fragment of a session whose `tfdt` is more than 10 000 positions from this node's clock is
refused with `fluxpackr_ingest_refusals_total{transport="cmaf-ingest",reason="tfdt-not-wallclock"}`
and a WARN line naming the era, and the channel stays up on its other tracks. Only the *first*
fragment of each session is checked, so an encoder whose clock drifts over a long run is
[A16](#a16-ingest-clock-skew)'s business. On a channel on `arrival-time`, which does not care what
era the `tfdt` is in, the symptom is instead a channel that restarts every few seconds with
`packager: track …: the deadline backstop did not catch up to … in 100000 checks`. Either way the
fix is the same: point the encoder at a wall-clock-derived timeline, or use `arrival-time`.

**What to do about a 1 on a loaded channel.** `anchorSource: cmaf-ingest-tfdt` requires the whole
media format declared, and the loader refuses the channel outright if it is missing, so a *loaded*
channel reading 1 is not a configuration mistake: it is this build's translation of the declaration
failing, which is a defect and a ticket. The two door refusals that go with the anchor are the
companion evidence — `fluxpackr_ingest_refusals_total{transport="cmaf-ingest",reason="off-grid"}`
and `reason="not-sync-start"` — and an encoder producing either is honouring neither the grid nor
`startWithSAP`, which is a conversation with whoever runs the encoder.

**The other series that says a channel runs on an assumption** is
`fluxpackr_ingest_dts_recurrences_total`: a redundant pair's merge continuing a switch by DTS
equality where a DTS was not unique inside its window. It has no rule; see
[section 7](#7-watched-but-not-alarmed).

### A26 media this node could not anchor

```promql
increase(fluxpackr_units_unanchorable_total[5m]) > 0
or
fluxpackr_units_unanchorable_total > 0
and count_over_time(fluxpackr_units_unanchorable_total[5m])
  < on (instance, job) group_left sum_over_time(up[5m])
```

No `for:`, **ticket**. The second reading is the counter's first appearance, which `increase()`
cannot see: section [1](#the-first-increment-trap) argues it.

**What it says, and why it is not [A8](#a8-implausible-timestamps).** The anchoring stage dropped
units whose timestamps agree with each other: a run ADR-0008 corroborated — their steps agree frame
after frame, which is the one thing a corrupt timestamp essentially never reproduces — or a ladder leg
whose keyframes sit off the channel's map, each frame where the one before it said. A8 says *the
feed's timestamps are wrong*. This says *the feed is consistent and we could not use it*.

**Why zero tolerance and a five-minute window**, when A8 next to it allows ten in fifteen. Nothing
fires this counter singly: the stage reaches it after a run has been held to the evidence buffer's
bound, a whole buffer of 256 units — about five seconds of audio, or ten seconds of video at 25 fps —
or after a leg has sat outside the band for a whole segment, a segment of its frames at once and
every frame after it. There is no noise floor to clear, so any reading is the event, and five
minutes is short enough that the next segment has not yet been lost by the time the ticket is
written.

**The usual shape is a video track: a ladder leg other than the channel's reference video whose
timeline left the channel's map.** Only the reference video — the first video track the channel
declares, by input name — moves the map, on every node and across restarts (ADR-0012's note of
2026-10-28). Another leg whose encoder restarted alone, or whose keyframes, once they had opened
their positions, sit more than half a frame early or a frame of the leg's own or more late against
the map for a whole segment, does not move it: one WARN line,
`a rendition's keyframes do not open the positions the channel's map gives them`, names the leg and
the reference, and the offset when the leg's keyframes left the band (an encoder restarted alone is
on another timeline, and its line carries none), and the leg's media is refused and counted here
until its keyframes open their positions again, which one INFO line says. That is `DEGRADED` on the
channel, a gap in that rendition's playlist, and the filler covering it; its siblings lose nothing.
The media refused is what the packager would have dropped whole anyway, each unit in a position that
opened off a sync sample. What the leg places before the keyframe that shows it left goes to the
packager's edge once per departure, late at most ⌊offset / frame⌋ frames, early up to one position
(`fluxpackr_dropped_units_total{edge="packager"}`, [A28](#a28-media-discarded-continuously)): nothing before
that keyframe says the leg left. Only what follows is refused here. A rendition whose keyframes miss
the grid from its first segment is not this: the channel stops as a permanent defect, naming the
track (PKG-6). That is the design working, and the fix is upstream: the inputs of a channel must share the
reference's clock. The same holds when the reference itself moves the map and the other legs stay
where they were. A track with no random-access point of its
own — audio, always — does not reach this counter: it is given a map of its own onto the same grid
whenever its own timeline moves and the channel's does not, with no boundary and no other track
disturbed. An **audio** track on this series is therefore a finding rather than a diagnosis. It
is refused only when the per-track map cannot be built: a unit with no arrival stamp, or a channel
whose timeline is inherited (CMAF-Ingest, where arrival says nothing about position); a track with
no settled offset of its own or from any video track; a zero shift; or a residue no integer rescale
between two timescales could clear. None of these should happen on a running channel.

**What to do.** Identify the track from the label, and the WARN line for its offset. A video track
is a ladder leg off the reference's clock: look upstream at that encoder, or at the reference's, if
the reference stepped, and expect it to clear when the leg's keyframes open their positions again
(the INFO line). An audio track is a defect in this node: file it with the channel, the track and the
window.

### A20 delivery server errors

```promql
  sum by (instance) (rate(fluxpackr_delivery_requests_total{code=~"5.."}[5m]))
/ sum by (instance) (rate(fluxpackr_delivery_requests_total[5m]))
> 0.01
```

`for: 10m`, **page**.

**Why a ratio and not a rate.** The public listener's request volume varies with the audience by
orders of magnitude, so an absolute rate would be a different threshold at every hour of the day.

**Why 1 %.** A 5xx on the delivery listener is the origin failing a player outright — not a gap the
manifest warned about, not a fallback the player can make, a failure. One in a hundred is already
visible in a session's error rate, and the origin has no legitimate source of 5xx at all.

**Why 404 is not in it.** A position the manifest marked `EXT-X-GAP` answers 404 **by design** — the
marking is honest and is never withdrawn — so a 404 rate on media is a measure of how much of the
timeline is holed, not of how broken the origin is. [A6](#a6-unfillable-deadline-misses) is the rule
for that, measured at the source rather than inferred from the audience.

**Why it has no first-increment arm.** `fluxpackr_delivery_requests_total{kind, protocol, code}`
creates each child on the first request answered with it, so `rate()` loses the requests in each
child's first scrape. Here that is noise: the rule is a ratio held for ten minutes, and an origin
failing one request in a hundred keeps counting into its `5xx` child after the first scrape. A first
500 alone is not what this rule pages on; on the control listener it is, which is why A21 carries
the arm and this rule does not.

**What to do.** Look at the node, not upstream. Check the logs for the failing route class; the
`kind` label (`manifest` / `init` / `media` / `image`) narrows it immediately.

### A21 control listener errors

```promql
sum by (instance) (
  rate(fluxpackr_control_requests_total{code=~"5..", code!="503"}[15m]) > 0
  or
  fluxpackr_control_requests_total{code=~"5..", code!="503"} > 0
  and count_over_time(fluxpackr_control_requests_total{code=~"5..", code!="503"}[15m])
    < on (instance, job) group_left sum_over_time(up[15m])
) > 0
```

No `for:`, **ticket**. The second reading is a code's first appearance, which `rate()` cannot see:
each `code` child is created by the first request answered with it, so the first 500 of a process
appears at 1 and reads as no rate at all. Section [1](#the-first-increment-trap) argues the arm;
here it is written inside the sum, and the `rate()` beside it is filtered to `> 0`, because a child
that exists with a rate of 0 would otherwise stand for itself in the `or` and hide the arm's reading.

**Why 503 is excluded.** Read section [1](#the-503-trap). `/readyz` answers 503 by design while
draining and while a channel is holding readiness down; a rule that included it would fire on every
rolling deploy and would be silenced within a week, taking the real signal with it.

**Why zero tolerance on what is left.** The control listener registers sixteen handlers over
thirteen paths (`internal/monitor/handler.go`), and none of them has a legitimate 5xx. A mutating
route refuses a caller's mistake with a 4xx every time — 422 for a document that does not validate,
412 for a stale `If-Match`, 428 for an absent one, 404 for a delete of an id the document does not
declare, and 409 when the file on disk has changed since this node last read it. It reaches a 5xx
on seven paths, and six of them are the node failing at its own configuration document rather than
at the request: it has no document it may write (503), or it could not read, render, stage into or
write the one it has (500, `internal/monitor/transaction.go`) — a read-only filesystem, a full
disk, a permission that changed under a running node, each worth the ticket.

**The seventh is the one to read first if it ever fires.** `stage`'s `default:` arm answers 500 with
`"%q is not a transaction this node has"`, and it is reachable only from a handler asking for an
action the transaction does not implement. That is a programming fault, not an operator's and not a
disk's, and it means a route was added without its arm. What a 500 here never means is "the operator
sent something wrong".

**What to do.** The logs. This rule sees a preview-route 5xx without knowing it came from the
preview route; [A22](#a22-thumbnail-decoder-panic) is the specific one.

### A22 thumbnail decoder panic

```promql
increase(fluxpackr_preview_failures_total{reason="panic"}[1h]) > 0
or
fluxpackr_preview_failures_total{reason="panic"} > 0
and count_over_time(fluxpackr_preview_failures_total{reason="panic"}[1h])
  < on (instance, job) group_left sum_over_time(up[1h])
or
increase(fluxpackr_thumbnail_failures_total{reason="panic"}[1h]) > 0
or
fluxpackr_thumbnail_failures_total{reason="panic"} > 0
and count_over_time(fluxpackr_thumbnail_failures_total{reason="panic"}[1h])
  < on (instance, job) group_left sum_over_time(up[1h])
```

No `for:`, **ticket**. The second reading is the counter's first appearance, which `increase()`
cannot see: section [1](#the-first-increment-trap) argues it. The `panic` child is created by the
first panic, which is the one this rule exists for, and a second may never come. The third and fourth
readings are a tile's panic (#996), the same two over `fluxpackr_thumbnail_failures_total`'s `panic`
child. That child starts at zero at the channel's first Configuration open on a thumbnails channel,
but a first tile can panic before the scrape that would show it at zero, so `increase()` alone
would miss it. The alert they raise carries the `channel` label; the preview readings carry none.

**Why a contained panic still deserves a ticket.** It is contained — MON-4's decode runs on its own
goroutine behind a capacity-1 permit, the `recover` is on that goroutine, and a panic becomes a
counted failure and a 503 (AD-4, AD-5). Nothing downstream notices: not the packager, not delivery,
not the channel. That is exactly why it needs a rule. A fault whose blast radius is one thumbnail
produces no other symptom, so if this counter does not page a human, nobody ever learns that bytes
arriving off the wire can panic the in-process decoder.

**Why the other three reasons are not here.** The `reason` label is a closed set of four, and the
other three are statements about the *input or the configuration*:

| reason | What it is | Why it is not a rule |
|---|---|---|
| `unsupported` | a picture no decoder on this build can reconstruct: no decoder for the codec (AV1 — hiav1 is generator-only and this build runs no avcodec subprocess, ADR-0014) or none at that depth, chroma format or coding (AVC or HEVC above eight bits or off 4:2:0, or AVC coded MBAFF; hi264 and hi265 reconstruct 8-bit 4:2:0 only, ADR-0010, and hi264 no MBAFF, #1157). The body of the 422 says which | a **standing, correct** answer per channel; a rule on it would fire forever on a healthy node. The UI says so per channel (`Decoder.Status`), from the first refused decode on |
| `budget` | the decode deadline and the structural ceilings read off the parameter sets before any slice is touched: the pixel ceiling, an access unit declaring more than one picture, an HEVC picture parameter set declaring more tile columns or rows than Annex A allows, an HEVC sequence parameter set declaring a coding tree block outside Annex A's 16 to 64 | refusals rather than faults — a configuration mismatch that is permanent and per channel, or the budget doing its job under load. None is a node-level condition |
| `decode` | a bitstream the decoder rejected | rises with corruption on the feed, which [A10](#a10-sustained-ingest-loss) already alarms at the edge where it can be acted on. It can also rise on every IDR of a clean feed whose coding the parameter sets do not refuse and the decoder still cannot reconstruct; a field-coded (PAFF) AVC picture is the candidate no test has measured (#1157). That is a standing property of the channel, like `unsupported`, not a fault |

**What to do.** Find the panic's line in the log: one ERROR line per recovered panic, with the
`channel`, the `codec` and the recovered value as `error`. A `/preview.jpg` panic is
`the preview decoder panicked`, written once by the request that ran the decode and not by the
requests that read its cached answer. A tile's is `the thumbnail decoder panicked`, which adds the
tile's grid `position`. A decode that panics only after `preview.deadline` has fired was already
answered and counted as `budget`, so its panic reaches neither this counter nor the log. The same
holds for a decode that panics after its `/preview.jpg` request was cancelled: its panic is neither
counted as a failure nor logged, and the tried-mark keeps those bytes from being decoded again. An alert
carrying a `channel` label is a tile's: the bytes and what to capture are in the
`fluxpackr_thumbnail_failures_total` row of [section 7](#7-watched-but-not-alarmed); what follows
is the preview's. Take the bytes: the access unit that panicked is the newest IDR in that channel's
preview cell just before the line's timestamp (the line is written up to one `preview.deadline`
after the cell was read), and `internal/preview`'s fuzz corpus is where a reduced case belongs
once you have one. The preview stays broken for that channel only while those bytes are the newest —
the tried-mark means they cost exactly one decode, so a recovery needs no intervention and is not
evidence the defect is gone.

---

## 7. Watched but not alarmed

Series that belong on a dashboard and not in a rule, with the reason.

| Series | Why it is not a rule |
|---|---|
| `fluxpackr_partition_evictions_total` | Climbs continuously and harmlessly with a spill tier configured. Section [1](#the-eviction-trap). |
| `fluxpackr_partition_resident_segments` | A memory graph. With a spill tier it is the hot tail and does not follow `window`, so it has no fixed healthy value. |
| `fluxpackr_spill_packs_total` | One per partition roll, so it is a cadence, not a condition. Its *absence* of growth is what A11 catches. |
| `fluxpackr_spill_resident_bytes` | A capacity graph. The condition worth alarming on is the refusal, not the level. |
| `fluxpackr_spill_read_failures_total{channel,track}` | Reads of a committed spill pack that failed for a reason other than a miss: the pack does not read back, or the volume would not open it. The viewer gets the same 404 as for an evicted position, so this is the only series that tells a failing disk from eviction. It counts a read that errors: a damaged index, a file shorter than its index, a file the volume will not open. It does not see a damaged footer or a lost tail, which answer as an uncounted miss, nor a flipped media byte, which is served as a 200 with wrong bytes. It counts reads, not packs, so its rate follows traffic. Any increase is worth a look and no rate is a threshold yet: none has been measured. The node logs one WARN per such pack, `a spill pack does not read back`, with its `pack` path, or, when the track's directory will not list or search, one WARN per directory, `a spill directory does not read`, with its `dir` path; check that volume (`dmesg`, SMART) before you tune `window` or `segdirQuota`. |
| `fluxpackr_queue_depth` | Non-zero depth is the buffer doing its job. There is no bound to compare against that is not already expressed as a drop on the same edge. |
| `fluxpackr_channel_heartbeat_age_seconds` | The source's heartbeat carries no content signal; freshness (A5) is the liveness question, and this would be a second answer to it. |
| `fluxpackr_segments_produced_total` | A rate, useful beside `segments_filled_total` for "what share of today was slate". The liveness question it could answer is A5's, expressed better. |
| `fluxpackr_ingest_jitter_seconds`, `fluxpackr_ingest_reordered_packets_total` | Diagnostics for A10, not conditions. Both are absent for plain UDP. |
| `fluxpackr_ingest_bitrate_bps`, `fluxpackr_ingest_datagrams_per_second`, `fluxpackr_ingest_rate_age_seconds` | The arrival meter, counted off the wire. What an input *should* deliver is its encoder's business and differs by an order of magnitude across one ladder, so there is no healthy value to name; the condition arrives one layer later as [A5](#a5-a-track-stopped-producing) and [A2](#a2-one-rendition-on-filler). They are [A10](#a10-sustained-ingest-loss)'s other half, and on plain UDP its only half. Read the age gauge first: the bitrate is a held reading, so a silent input publishes no zero. All three are absent, not zero, on a transport that frames access units rather than datagrams. |
| `fluxpackr_format_adoptions_total{channel,track,outcome}` | What the channel *did* about each format change, where [A19](#a19-format-churn) counts only that one happened. `absorbed` is a change carried at no cost and alarming on it would page for the feature working; `adopted` is what A19's threshold already counts. Under a firing A19, adoptions with no changes beneath them are `rate`, a frame rate that settled at a new value. |
| `fluxpackr_ingest_refusals_total{transport,reason}` | A door reachable from the internet refuses things as its ordinary work, so the count is a dashboard fact and the *reason* is the diagnosis (ING-12). A refusal that takes a channel off air arrives as [A5](#a5-a-track-stopped-producing) or [A2](#a2-one-rendition-on-filler), and the memory and CPU the bounds protect as [A23](#a23-node-nearly-out-of-units). Read the reasons instead — see below. |
| `fluxpackr_pull_fetch_failures_total{channel,input,object,reason}` | Requests an `hls-pull` input made that the origin did not serve: the other direction from `ingest_refusals_total`, so never sum the two. A segment is retried every half target duration until its position's deadline, so one segment the origin never serves moves it by one or more; one whose deadline passed before its first request is requested once, its headers within half the target duration and the whole within it, and moves it by at most one (#1286); a segment lying wholly on media its track already offered, a backward PDT step's overlap, given up at its deadline is not counted for the attempt that gives it up, since its units would have been dropped as overlap anyway; its earlier failed attempts are (#1361); the position it cost reads as concealment or filler, which A2 and A5 already cover. See [below](#reading-an-hls-pull-inputs-refusals-and-failed-requests). |
| `fluxpackr_ingest_dial_rejections_total{channel,input,reason}` | An SRT caller's dials that the peer rejected: the other direction from `ingest_refusals_total`, so never sum the two. A peer that keeps rejecting takes the input off air, which arrives as [A5](#a5-a-track-stopped-producing) or [A2](#a2-one-rendition-on-filler); the reason says which side to fix. See [below](#reading-an-srt-callers-rejected-dials). |
| `fluxpackr_ingest_srt_latency_seconds{channel,input}` | The TSBPD delay an SRT input's latest connection negotiated, in either mode. SRT uses the larger of the two ends' values, so it can be higher than the `latency` you configured; it is a setting, not a health reading. `/api/streams` shows it as the input's `srt_latency_ms`. |
| `fluxpackr_input_active` | Which leg of a redundant group is carrying the channel (ING-13). A healthy failover is the feature working; the loss that caused it is [A2](#a2-one-rendition-on-filler)'s and [A5](#a5-a-track-stopped-producing)'s, and a switch also moves `fluxpackr_reanchors_total`, which [A18](#a18-re-anchor-churn) bounds. Present only for a channel that declared a standby. Under `switchBack: "manual"`, the default, a channel left on its standby stays there: once the active's encoder is delivering again, restart the channel (`DELETE` then `PUT` it, edit any field but the live ones (`window`, `hlsWindow`, `periodPolicy`, `schedule`), or restart the node) to put it back on the active. At a channel's start the active gets one `lossTimeout`: a channel started while its active is down comes up on its standby once the standby has delivered for one `lossTimeout` with the active silent, never sooner, and never on a standby that has delivered nothing (#554, #599). |
| `fluxpackr_ingest_dts_recurrences_total{channel,input,track}` | An assumption under stress, not a loss (#1096). A switch between the legs of a redundant pair on one clock continues the trunk by DTS equality inside the merge's window (5 s on a 2 s grid at the defaults, 10 s with a segment-granular door), which is a key only while each DTS occurs once per track inside it. This counts the two readings that it did not, whether or not a switch followed: a unit forwarded at a DTS the trunk already carried inside the window, `input` being the leg that forwarded it, and a leg taking the channel over while holding two copies of the trunk's last unit, `input` being the leg taking over. The merge does nothing different for either and counts nothing as dropped, but around that switch it may have skipped new media as a repeat; the shape that makes it is an encoder restarted more than once to one timestamp base inside the window. A takeover whose parameter sets differ from the trunk's opens its Configuration on a video random-access unit whatever its DTS. That unit, and the units after it at or past its DTS, are not compared against what the track carried before the opening, for one window: a real recurrence among them goes uncounted. A DTS below the opening, an encoder restarted to its base, is still counted. Present only for a channel that declared a standby, absent until the first reading, and expected to stay absent: no rule yet, by decision, until a trial reads it non-zero. **What to do when it moves:** read the encoder's restarts around the switch (`fluxpackr_reanchors_total`, its `interval.opened` timeline events), and check the segments either side of it for a skipped instant. It is [A25](#a25-anchor-not-deterministic)'s neighbour: both say a channel runs on an assumption. |
| `fluxpackr_preview_decodes_total` | A cadence, not a condition: bounded above by one decode per channel per cadence period by construction, so its value says how many channels have a viewer. Its *absence* of growth is not a fault either. |
| `fluxpackr_preview_decode_duration_milliseconds` | A capacity graph for the decode budget. The condition worth alarming on is the refusal — `reason="budget"` — not the distribution beneath it. Useful for choosing `preview.deadline`. |
| `fluxpackr_thumbnail_failures_total{channel,reason}` | Blank tiles in a channel's thumbnail sheets (#481), every reason from zero on a channel with `thumbnails: true`. A restart that keeps thumbnails keeps the counts, and the family leaves at the restart that turns them off (#1140). `budget`, `panic`, `decode` and `unsupported` mean what they mean in [A22](#a22-thumbnail-decoder-panic)'s table, for a tile's decode on the same decoder and permit; `fluxpackr_preview_failures_total` does not count tiles. `budget` is also what contention for the one permit gives a tile: a tile decode waits for the permit inside the same `preview.deadline` that bounds the decode, and one still waiting at the deadline fails as `budget`. `queue` is a tile the stage dropped because its positions arrived faster than it took them, a burst faster than real time or a `preview.deadline` longer than k·d; permit contention does not fill it, since the stage spends at most one deadline on a tile and a tile comes every k·d. `no_idr` is a tile position whose first packaged unit was not a random access point: its head was lost, or the encoder's GOP does not divide the segment, which [A10](#a10-sustained-ingest-loss) and the channel's own refusals already say. A blank tile costs one picture in a scrub bar: its sheet is still written, no media is discarded, and nothing a viewer plays changes, so no rate of it is a condition. A position never packaged, such as a restart's downtime, is blank and counted by nothing (user guide section 5, "Scrub-bar thumbnails"). **What to do when it moves:** `panic` is the fault A22 is about, on a tile's bytes, and A22's rule reads this counter's `panic` child too (#996), so a tile's panic raises A22's ticket for that channel. The node logs one ERROR line per such tile, `the thumbnail decoder panicked`, with the `channel`, the `codec`, the tile's grid `position` and the recovered value as `error` (A22). The bytes are the first sample of that position on the tile track, which the tile track's I-frame track serves on its own as `…/{configID}/{tile}-iframe/{n}.m4s`, with its init `…/{configID}/{tile}-iframe/init-{version}.mp4`, which holds the parameter sets under out-of-band carriage, while the position is in the window. `internal/preview`'s fuzz corpus is where a reduced case belongs. `unsupported` on every tile is a standing answer, a tile track this build cannot decode (AV1, ten bits, 4:2:2, or MBAFF AVC: A22's table): every sheet is black, and `thumbnails: false` stops the channel paying for it. `budget` climbing on many channels at once is a node with more thumbnail channels than its one decode permit serves, the demand [section 9](#what-a-channel-weighs) prices per channel; on one channel it follows `/preview.jpg` traffic or a slow decode, which `fluxpackr_preview_decode_duration_milliseconds` shows. `queue` is a feed delivering faster than real time, or a `preview.deadline` to shorten below k·d. `no_idr` is the encoder's to fix. |
| `fluxpackr_tls_renewal_failures_total` | A diagnostic for [A24](#a24-certificate-close-to-expiry), not a condition. certmagic retries, so one failure is a CA that was busy; a sustained one arrives as a certificate nobody replaced, which A24 already pages on. |
| `fluxpackr_dropped_units_total{edge="timing-reanchor"}` | The cost of a re-anchor that already happened, not a condition of its own (#645): media the anchoring stage discarded because no Interval could place it — what the pacer held ahead of the clock for the anchor it abandoned, units of the anchoring run ahead of its IDR, a closed Interval's tail arriving late, and audio mapping below the new anchor. It moves with `fluxpackr_reanchors_total`, by up to about one GOP of media plus the mux's audio lead each time, one segment on a feed whose GOP is the segment (#918; 0.26 s to 1.19 s of audio at an encoder restart, measured under #176), or with an audio track's own re-map (#233), which that counter does not count. One path measured past one position at a re-anchor, [below](#reading-a-stage-edge-per-track) (#889). A re-anchor that discarded nothing is the ordinary case on a feed delivered at its own pace; a climb without re-anchors to explain it is worth a ticket, and one that never stops is [A28](#a28-media-discarded-continuously)'s. The rule for re-anchors is [A18](#a18-re-anchor-churn). |
| `fluxpackr_dropped_units_total{edge="timing"}` | What the anchoring stage discarded outside a re-anchor (#658). Three things move it. When a channel's pipeline ends, whether its input closed or a stop, a reload that rebuilds the channel, or the node's shutdown cancelled it, it counts what the stage still held and could not emit: the pacer's media ahead of the clock, any held evidence run, and units waiting for a first anchor that never came. At the first anchor it counts the partial GOP ahead of that IDR. And until the channel's first re-anchor it counts any unit that maps below the first anchor, which is mostly audio the mux delivered ahead of the first IDR at a channel's start, but can be a late unit at any time before that re-anchor. After a re-anchor that last case counts on `timing-reanchor` instead. So it moves at a channel's start, at a stop or reload, and rarely otherwise; a climb while the channel runs with none of these is worth a ticket, which [A28](#a28-media-discarded-continuously) raises when the climb does not stop. |
| `fluxpackr_dropped_units_total{edge="sink"}` | What the channel's sink discarded (#658): a returning feed's media for a position the fill already wrote — the live-wins rule, at most two positions of media per return from filler, with one path measured past that [below](#reading-a-stage-edge-per-track) (#889) — media below a Configuration's handover, at a boundary whose handover was pushed, or at a channel restart (a reapply of any field but the live ones, `window`, `hlsWindow`, `periodPolicy` and `schedule`) whose returning feed lands in a position the stopped run already completed, which costs the positions it had completed, one or two (#923), units that arrived past a graceful stop's boundary, units still sent to the sink after its pipeline ended (a stop, a restart, a reload) that it never took (#885), which is less than one position of each track's media because the trunk is paced at the clock, a track's units from a format epoch no init can state until one that can arrives, what the channel held while it waited for every declared track to state its parameter sets when it is refused (`strict`) or its pipeline ends before the first Configuration opens, and, after a `degraded` start, every unit of the track it opened without, until that track's sets arrive (#764). Each moves with the event that explains it: a filler span closing, a `ConfigurationOpened` row, an `IntervalOpened` row, a stop, a corrupt parameter set on the input, a start refusal, or `fluxpackr_track_missing = 1` on the track a degraded start left out, beside which the count climbs at that track's unit rate. A climb with none of them is worth a ticket, which [A28](#a28-media-discarded-continuously) raises when the climb does not stop. |
| `fluxpackr_dropped_units_total{edge="packager"}` | What the packager discarded (#658): the rest of a position cut short at a hole in the input or at a re-anchored IDR (GEN-8), a position whose head was lost, and a unit for a position the deadline backstop had already concluded, which a paced feed returning from a silence can still deliver: the stage held it ahead of a clock the silence stopped (#818). Each is beside a `segment.concealed` row or a missing span on the timeline, and the count is the media that decision cost. At a re-anchor it also counts the new run's media for the position the closed Interval still holds, video and audio: the audio is what decodes behind the old run's last frame there (#264), which at a quick encoder restart is the restarted encoder's first 0.2 to 0.7 s of audio, never presented (#765). It also counts a unit for a position the track has already settled while a later one is open, which the node logs once per position as `packager: refusing a unit for a position already settled` (#869). Since #1474 it also counts an audio frame that decodes at exactly its predecessor's tick, a duplicated or re-delivered frame (for example an identical-tfdt CMAF pair, an SRT or relay re-delivery, a `COPYTS=1` relay restart, or a bridge's refetch), so it can read +1 for each such event; an `hls-pull` input drops such repeats on its own edge first. Two paths measured past one position at a re-anchor, [below](#reading-a-stage-edge-per-track) (#889). It moves with input loss and with re-anchors, so read it beside [A10](#a10-sustained-ingest-loss) and [A18](#a18-re-anchor-churn). |
| `fluxpackr_dropped_units_total{edge="cmaf-ingest"}` | What a CMAF-Ingest session had taken from the encoder and not handed to the channel when it closed (#658): the units in its buffer, which holds at most 1024; the rest of a batch the branch had already taken out of that buffer and not yet forwarded (#766); the rest of any fragment a POST was delivering into it; and, with no session close at all, a fragment read after the node began draining, discarded whole (#1147). So one stop can count more than 1024: up to a full buffer, plus a batch's unforwarded tail of up to about a buffer more, plus a fragment's remainder. That is the ceiling; at a pipeline end with the node up (a stop, a restart, a reload) what the live lanes hold this edge to is one position of each track's media, because a POST still open on the closed session delivers the encoder's next fragment into it, counted whole (#830), and a fragment is at most a segment. A session closes when its channel stops or restarts, when a restarted channel takes its route over (#556), or when its input is reported lost; the encoder's next POST reaches the successor, which asks for the header (412). On a redundant input it also counts the unit a leg's forwarder held at the cancel, and any the source still delivered before it closed (#887). On a redundant input it also counts, at a switch, what the leg taking over held and does not forward where the channel carried nothing for it: the media from the active's last unit to the switch when the legs' timestamps do not match or their sets differ, a cold start's pre-switch standby media, and a switch-back's video before the returning IDR (#920). It moves with one of those and never on its own. |
| `fluxpackr_dropped_units_total{edge="ertmp-ingest"}` | What an Enhanced RTMP publish had handed its branch and the branch had not yet forwarded when the channel stopped, restarted or was rebuilt by a reload (#827): the rest of a batch the cancelled forward abandoned, which is non-empty only when the channel's trunk was not reading at that instant. A read off the publish delivers one access unit, so a stop counts at most one. Counted per track. Not `ingest-demux`, which [A10](#a10-sustained-ingest-loss) pages on, because a stop is not ingest loss. On a redundant input it also counts the unit a leg's forwarder held at the cancel, and any the source still delivered before it closed (#887). On a redundant input it also counts, at a switch, what the leg taking over held and does not forward where the channel carried nothing for it: the media from the active's last unit to the switch when the legs' timestamps do not match or their sets differ, a cold start's pre-switch standby media, and a switch-back's video before the returning IDR (#920). It moves with one of those events and never on its own. |
| `fluxpackr_dropped_units_total{edge="hls-pull"}` | What an `hls-pull` input decoded and never offered (#1248): a segment whose fetch completed after its position's deadline, dropped whole, one whose deadline had passed before it was requested among them (#1286), a segment's units that repeat media its track already offered, after a backward PDT step (#1249) or an audio segment whose millisecond PDT rounds it early (#1314), and what its session still held when its channel stopped, restarted or was rebuilt. A segment the origin never served has no units and is counted on `fluxpackr_pull_fetch_failures_total` instead. Counted per track. A climb with the channel up is an origin, or a path to it, delivering segments later than the grace of two segment durations past their end, or a backward PDT step's overlap. On the `hls-program-date-time` anchor the grace is counted on the origin's own live edge, not the node's clock (ADR-0015's 2026-10-24 amendment, #1342), so an origin whose PDT runs behind the node's clock, or that stepped back, is late only once it stands more than min(3·T, window − 2·d) behind (12 s on SVT); past that, every segment is late and the channel stays on filler until the origin's PDT comes forward. |
| `fluxpackr_dropped_units_total{edge="ts-ingest"}` | The same on the transport-stream doors, UDP, RTP and SRT, which share one demux path (#827): the access units one datagram had demuxed into and the branch had not yet forwarded when the channel stopped, restarted or was rebuilt by a reload, which is non-empty only when the channel's trunk was not reading at that instant. A datagram of seven transport packets completes a unit or two, so a stop counts a few units at most. Counted per track. Not `ingest-demux`, which [A10](#a10-sustained-ingest-loss) pages on, because a stop is not ingest loss. On a redundant input it also counts the unit a leg's forwarder held at the cancel, and any the source still delivered before it closed (#887). On a redundant input it also counts, at a switch, what the leg taking over held and does not forward where the channel carried nothing for it: the media from the active's last unit to the switch when the legs' timestamps do not match or their sets differ, a cold start's pre-switch standby media, and a switch-back's video before the returning IDR (#920). Those per-track series move with one of those events and never on its own. Under `track=""` it also counts, one per datagram, each datagram a UDP or RTP input with `allowSources` receives from an address its list does not name (#826): the door's refusal, which belongs to no track and is not ingest loss, so it is not `ingest-demux` either (#827). That series moves on its own, at the rate a stranger sends to the port. |
| `fluxpackr_node_clock_slew_ppm` | This host's own clock discipline, and a time daemon doing its job is not a fault: a healthy machine sits in the tens of ppm and steps when it is corrected. It earns its place beside `fluxpackr_ingest_clock_skew_seconds` — the gauge's rate and this one together say whether an encoder is drifting or this node is ([Reading the clock series](#reading-the-clock-series)). |
| `fluxpackr_schedule_age_seconds{channel}` | Seconds since the channel's planned schedule was last read good: when a rewrite of its XMLTV file was last read and parsed (#1294). 0 for the hourly default, which reads nothing; absent for an XMLTV file never read good, whose WARN line says why, and for a channel that has not run, since the file is read by a poll loop that runs with its channel. The schedule's WARN lines, and when each is logged, are stated in the user guide (section 5, "The programme schedule"). A file that is read good but holds no programme for the channel's XMLTV id ages as a good read and serves no now/next, and logs `the channel's schedule file holds no programme for its XMLTV channel`: compare its `xmltvChannel` with the file's `<programme channel=…>`, and if they match, the file's only programme for it has no `stop`. Past twice the file's `refresh`, `/api/streams` serves the `programme` block `stale: true`; the converter that rewrites the file is outside the node, so a stale schedule on a `running` channel is that converter's fault and costs a stale now/next, not media. The file is read only while the channel runs (user guide section 5, "The programme schedule"), so read `lifecycle` before chasing the converter. That holds for a file that is missing, broken, or whose read is slow or never returns (a stalled mount): only the poll loop waits on the file, and segments, `/api/streams` and this scrape answer from the last good read, which ages (#1402). |
| `fluxpackr_delivery_manifest_holds_total{protocol,outcome}` | Manifest requests the origin held because the document had nothing to list yet — the first segment of a Configuration after a cold start or a restart without `segdir`. `listed` is the feature working; `expired` is a first segment later than the hold's bound, a stall that arrives as [A5](#a5-a-track-stopped-producing) anyway; `refused` means 1024 were already held. On a channel with `thumbnails: true`, `expired` with `protocol="hls"` also rises at a start with no sheet to list (a cold start, a restart without `segdir`, or a new tile track; a `segdir` resume whose inherited sheets are listed holds nothing): its image playlist has nothing to list until the first sheet is complete, up to 3k·d (about 30 s on the common grids), and each request for it in that span is held, expires and answers 404 (#994). That is the start-up window of a sheet, not a stall; an expired hold with no channel starting is still A5's to explain. A hold's latency is in `fluxpackr_delivery_request_duration_milliseconds`. |
| `fluxpackr_control_request_duration_milliseconds`, `fluxpackr_delivery_request_duration_milliseconds` | Latency histograms. Necessary for a dashboard and insufficient for an alarm — a request histogram stays green while a channel is silently dead, which is why MON-11 exists. |

### Reading a stage edge per track

The eight stage edges of `fluxpackr_dropped_units_total`, `timing-reanchor`, `timing`, `sink`,
`packager`, `cmaf-ingest`, `ertmp-ingest`, `ts-ingest` and `hls-pull`, carry a `track` label (#768): one series for every track the channel
declares, at zero until something is dropped. The two transport edges, `ingest-demux` and
`demux-trunk`, keep one series each under `track=""`, because a datagram or a transport packet
belongs to no track. So does `ts-ingest`'s count of datagrams `allowSources` refused (#826), beside
its per-track series, from the first one. The I-frame playlist's derived track has no series: the packager reports
nothing for it, and its parent's count covers its media.

A unit on a stage edge is one access unit of its track, so a track's count converts to seconds by
that track's own frame duration: one over the frame rate for video (40 ms at 25 fps, 16.7 ms at
60 fps), and the codec's samples per frame over the sample rate for audio (21.3 ms for AAC's 1024
samples at 48 kHz). The same two seconds lost at one return from filler reads 144 units summed over
a 25 fps video and a 48 kHz AAC track, and 50 and 94 per track, which is two seconds on each. A sum
over `track` mixes those durations: read it as a trend, and read seconds per track.

**A pipeline end costs one position** of each track's media on each of `sink` and `cmaf-ingest`
(decision, user, 2026-10-12): a channel stopped, restarted, rebuilt by a reload or removed with the
node up. On `sink` it is what the trunk still sends after the sink returned, which is less than the
position it is in, because the trunk is paced at the clock (#885). On `cmaf-ingest` it is the
encoder's next fragment, delivered whole into the closed session by a POST still open on it (#658,
#830), and a fragment is at most a segment. The live discard lanes size each pipeline end so
(`internal/live/discardbounds_test.go`).

**Three paths discard a little more than one event's figure** (#889). The figures above are counted
in positions of each track's media: on that 25 fps and 48 kHz pair one position is 50 and 95
units (94 frames start in it, and one more can run into it: a feed's first audio frame can present
ahead of its IDR, #933), 145 summed, and two are 190 of the audio. These three paths were measured
live past them. The cause was not root-caused, so read each as what one event measured there, not
as a bound:

- A CMAF-Ingest per-fragment encoder restart with B-frames, `packager`: 148 against one
  position's 145, all of the excess on the audio, 98 against 95, 3 frames (64 ms) past it.
- A chunked CMAF-Ingest return or restart, `timing-reanchor`: 147 to 149 against one position's
  145, up to 4 units past it.
- An audio track returning alone onto a channel with no video (#233), `sink`: 207 against two
  positions' 190 of audio, 17 frames (363 ms) past them.

### Reading a door's refusal reasons

`fluxpackr_ingest_refusals_total` is labelled by `transport` and `reason`, and the reasons fall into
three groups that want three different responses.

**The counter counts every refusal; the WARN beside it does not.** The SRT, Enhanced RTMP and
CMAF-Ingest doors log their refusals, the limiter's included, under one rule (#1153, decision
ING-Q2): the first refusal of each reason on each declared route is logged, so a second
misconfigured encoder is named even after a first. A route nothing declares is keyed by the most the
document does declare of it: one key per declared SRT channel, CMAF-Ingest publishing point or eRTMP
app, and one for everything else. After that a reason logs at most once a minute, carrying
`sinceLast` (its refusals since its last line) and `total`, and any line it logs, a first one on a
new route included, starts its minute again. A port scan is one line a minute, and the counter
carries the rest. The eRTMP door's `an rtmp
handshake did not complete` and `an rtmp connection was not accepted` lines follow the same rule
with no counter behind them, so their `total` is their count.

**The limiter's three bounds** — `connections`, `attempts`, `bytes` — are what an operator set, so a
count here is the bound doing its job. Every one of them is off until it is configured, so a
non-zero count means somebody chose a number: check it is still the right number before blaming the
source. `attempts` is the one to read first on a door that has just gone quiet, because a source
reconnecting in a loop refuses itself faster than it can be admitted — and that includes your own
encoder, which is refused exactly as a stranger is, so the fix is the encoder's uplink or a larger
number. The window is a rolling minute over the attempts that were *admitted*, so a refused source
stays refused until the oldest of those ages out, however long it goes on trying.

**A channel on FILLER whose loss line ends "on bytes" has a `bytesPerSecond` under its stream**
(#794). The `the input went away; rebinding` WARN's error ends `refused <n> bytes on bytes`, beside
one `reason="bytes"` count: the door cut the encoder for delivering past its bound, and a cut
encoder usually exits rather than reconnecting, so the channel stays on slate. Restart the encoder
and give the bound more margin over the encoder's peak rate (`docs/user-guide.md` 5, the shared
limiter's sizing per door). On CMAF-Ingest the sign is the door's refusal line instead, `a
cmaf-ingest request was refused` with `reason=bytes` and `status=429`.

**`idle` is the Enhanced RTMP door reaping a publisher that stopped sending without hanging up.**
The publish was admitted, routed and on air, and then the encoder went silent for
`listeners.rtmp.idleTimeout` (`5s` by default) and the door let go of it. A non-zero `idle` on
`ertmp` therefore means **the door is working and an encoder is wedged** — its disk, its capture
card, the machine under it — beside a `the rtmp door reaped a publisher that delivered nothing for
the door's idle timeout` WARN naming the peer, the app and the input; the outage itself reads as
[A2](#a2-one-rendition-on-filler) or [A5](#a5-a-track-stopped-producing) as usual. A count that
climbs steadily on a path whose encoder is *healthy* is an uplink that stalls for more than five
seconds at a time being reaped for being slow, and the answer is a larger `idleTimeout` — each
reaping costs that publisher a reconnect and the channel a re-anchor. `"0s"` switches the clock off.

**Two more door clocks end a connection, and neither is counted in this family.** They arrive only
as the error on `the input went away; rebinding`, and the outage as A2 or A5:

| the loss reads | what happened | where to look |
|---|---|---|
| `… delivered no payload for the srt door's readTimeout of 30s` (or `readHeaderTimeout of 10s`) | a connected SRT encoder sent no media for that long — after its last payload, or ever since admission. Its SRT stack was still alive, or the 5 s peer-idle timeout would have ended it first | the encoder's capture or its source, not the network. `"0s"` switches `readTimeout` off; raise it only for a sender that pauses its media on purpose |
| `the publisher read nothing for the rtmp door's writeTimeout of …` | an eRTMP publisher stopped reading what the door sends it, the acknowledgements included. `writeTimeout` is `"0s"` (off) unless somebody set it | the publisher's process or its receive path |

**What counts as one attempt is not the same at every door.** SRT and Enhanced RTMP carry a whole
publish on one connection, so a connection and an attempt are the same thing there. CMAF-Ingest
takes one request per track and, on the shape DASH-IF Interface 1 §6.2 item 3 describes, one per
fragment, so an attempt on that door is a source *turning up*: a request that does not reach a
session an encoder is already publishing into. A count that climbs there is a source arriving over
and over without ever being served — a wrong path, a credential that does not work, or a channel
that is not running — so check those before the bound. What is exempt is narrow: the request must
come from the address an encoder is already publishing from, name the publishing point that encoder
is publishing into, and carry a credential the door accepts. A second client behind the same NAT is
charged like a stranger, and nothing is exempt before it has authenticated — which is what stops the
*absence* of a 429 telling an unauthenticated peer which publishing points are live.

**The codec and format refusals** are a conversation with whoever runs the encoder rather than a
change here. Two reasons draw one distinction, and each means the same thing at every door that
emits it — the reason is what happened and the `transport` label is only where:

| reason | what arrived | what the operator changes |
|---|---|---|
| `unsupported-codec` | a codec this build does not package at all: `av01`, `vp09`, `Opus`, `fLaC` by name in an eRTMP publisher's connect list, any of those plus `.mp3`, `g711` and `lpcm` on air as an eRTMP track, a CMAF header whose sample entry is not `avc1`/`hvc1`/`mp4a`/`ac-3`/`ec-3`, or an elementary stream in an MPEG-TS feed this build has no parser for — MPEG-2 video, MPEG-1/2 audio, AV1, AC-4 | the **codec** their encoder produces |
| `init-unpackageable` | a codec this build *does* package, whose sequence header or CMAF header it cannot turn into an init segment — one carrying no parameter set at all, or one whose values `internal/paramsets` refuses: an audio layout outside mono and stereo, HE-AAC, a sampling frequency an `mp4a` sample entry cannot hold, a coded size or codec string it will not answer for. On CMAF-Ingest it is also a conformant `avcC` or `hvcC` that declares 1- or 2-byte NAL unit lengths: this build packages 4-byte lengths only | the encoder's **parameters** — audio layout, resolution, profile, NAL unit length size (4 bytes) — with the codec left alone |

Both are answered 415 on CMAF-Ingest and drop the publish on eRTMP; the WARN line beside the label
carries the FourCC, the gate that caught it (`gate=connect` for a codec an eRTMP publisher declared,
`gate=track` for one it sent), and the reader's own words for what it objected to. **`tracks` is the
eRTMP door's third format refusal**: a publish offering a second video or a second audio stream,
which Enhanced RTMP multitrack does not carry here, so the publish is dropped — one video and one
audio stream per publish. E-AC-3 cannot arrive on this door either, because the RTMP library this
build uses has no E-AC-3; an encoder that must send it uses another transport.

**The two transport-stream doors count `unsupported-codec` too, and it means something milder
there.** On SRT and UDP the media is MPEG-TS and an unpackageable codec is a PID with no parser
rather than a connection to refuse: the stream is detected, named once, and dropped, while the input
and every other track on it carry on. `internal/demux` logs `this build detects this codec and cannot
package it` with the track and the PID, and that line moves
`fluxpackr_ingest_refusals_total{transport="srt"|"udp"|"rtp",reason="unsupported-codec"}` — once per
elementary stream, not once per PMT. So on `ertmp` and `cmaf-ingest` the connection was refused; on
`srt`, `udp` and `rtp` one track was dropped and the channel is still on air, and the increment
arrives beside a track missing from the manifest, which is [A5](#a5-a-track-stopped-producing).
`off-grid` and `not-sync-start` sit beside them on CMAF-Ingest, and
[A25](#a25-anchor-not-deterministic) reads both as the companion evidence for a deterministic
anchor.

**Three CMAF-Ingest reasons are about this receiver's own clocks rather than about the encoder.**

| reason | what happened | what to do |
|---|---|---|
| `idle` | a track of a bound input delivered nothing for `listeners.cmafIngest.sourceIdleTimeout` (8 s by default), on an open POST or between two of them. It counts once per track per silence. When **every** track is past the bound the input is **reported gone** — this is what opens filler on a wedged encoder and on a per-fragment one that died. One track past it while another is still inside it is counted and logged (`... on one track; the input is not reported gone while another track is still inside the bound`) and nothing more: that track fills alone after the channel's `filler.lossTimeout`, the channel reads DEGRADED, and on a redundant pair the active leg stays active (#1271). **An accepted limit:** such a track keeps its session, so a sender that restarts that track alone with a header at a different timescale is refused 400 `reason="timescale-changed"` for as long as another track delivers, and its first fragment back skips the inherited anchor's wall-clock check, which runs once per session. To clear it, stop the whole encoder for longer than `sourceIdleTimeout` (every track idle); a restart faster than the bound keeps the session and its headers. A request still open is answered 408 | read it as an outage on that input or that track, not as a bad fragment; it moves on every ordinary encoder stop, so alarm on the channel state. If it moves on a channel that is working, the bound is under the encoder's fragment duration: raise it |
| `request-deadline` | `listeners.cmafIngest.readTimeout` ended a request that was still arriving. It is `http.Server`'s deadline on the *whole* request, so on this door it cuts a healthy chunked encoder on a timer. The request is answered 408 and **nothing is reported** | set `readTimeout: "0s"` on this door and use `sourceIdleTimeout` instead. A sustained count here is that misconfiguration and not an encoder fault |
| `rebinding` | a request arrived at a publishing point whose branch had reported a loss, waited for the branch to bind again, and was **still** waiting when the door's patience ran out — so it was answered 503 with a `Retry-After`. The ordinary case is held for the second the rebind takes and then served | nothing, unless it is frequent. A count that climbs means rebinds are taking longer than the door waits, which is worth reading beside the channel's own restarts |

**`route` means the connection reached a door with no input waiting for it, and there is one case
where that is not a typo.** The ordinary cause is a mismatched routing key: an SRT `streamid`, an
eRTMP app and stream key, or a CMAF-Ingest path that no channel declares. **Read the key the node is
actually waiting on off `/api/streams` rather than off the document** — every channel's `inputs`
block names each input's `transport` and the `endpoint` it is declared on, for a running channel and
for one that never started alike:

```sh
curl -s localhost:8080/api/streams |
  jq -r '.channels[] | .id as $c | .inputs[]? | "\($c)\t\(.name)\t\(.transport)\t\(.endpoint)"'
```

The endpoint never carries a credential, so the output is safe to paste into a ticket. The other
cause is a channel that gave up: a `startPolicy: "strict"` channel whose publisher is not connected
within the 10 s start deadline **fails, closes its branch, and withdraws its route from the door** —
after which every later publish on that key is refused `route` indefinitely, with no restart counter
moving, while the door itself goes on accepting connections. That is the start-policy contract
rather than a defect; a channel in `STOPPED` with `no input at … after 10s` in its log is this case.
The remedies are declaring the channel's format, so that it goes on air on slate and keeps its route
offered until the encoder arrives (user guide § 6.5), or restarting the channel once the encoder is
up. The eRTMP door folds both causes into `route`; the SRT door separates `stopped` from `channel`,
`input` and `transport`.

### Reading an hls-pull input's refusals and failed requests

An `hls-pull` input has no door and no peer that pushed: the node fetched every object it refuses.
Its refusals go on `fluxpackr_ingest_refusals_total{transport="hls-pull"}`, under the reasons below
and, for a segment, the CMAF-Ingest door's own (`fragment-too-large`, `fragment-malformed`,
`box-not-allowed`, `not-sync-start`, `timescale-changed`, `off-grid`, …), which mean what they mean
there. Each is logged beside the count as `an hls-pull object was refused`, with the track, the
reason and a detail, under the doors' once-a-minute rule.

| reason | what the node refused | what to do |
|---|---|---|
| `host-not-allowed` | a playlist, segment or redirect hop on a host other than the master's (on its scheme, at any port) and the input's `allowHosts` | add the host to `allowHosts` if the origin's CDN is meant to serve it |
| `playlist-too-large` | a playlist over the 16 MiB every fetched object is held to, or a media playlist listing more segments than the channel's `window` over its d, plus three | an origin listing a DVR-length window: a channel `window` that long, or an origin playlist that short |
| `playlist-malformed` | a playlist the parser refused, or a master where a media playlist was named (or the other way round), or a segment naming no `EXT-X-MAP` | the origin's packager |
| `no-rendition-under-cap` | a first read that leaves the input no declared video track at or under `maxBandwidth` | raise `maxBandwidth`, or declare a rendition under it |
| `rendition-unknown`, `rendition-ambiguous` | a declared track's `rendition` substring that matches no rendition of its kind in the master, or more than one | a longer substring |
| `extinf-unequal` | a first read whose selected video renditions list more than one `EXTINF` | the origin's segmenter: the source's segment duration is the channel's |
| `segment-duration-off-grid` | a written `segmentDuration` that does not divide the source's | leave `segmentDuration` to the source on `hls-program-date-time`, or write a divisor of it |
| `pdt-missing` | on `hls-program-date-time`, a segment listed with no `EXT-X-PROGRAM-DATE-TIME`, refused before it is requested; one per segment, and the timeline's `pdt.missing` once each time the PDT goes missing | the origin's packager: every segment must carry its PDT on this anchor |
| `pdt-off-grid` | on `hls-program-date-time`, each segment judged by itself (ADR-0015 behaviour 2, #1314): a PDT that is not a whole number of its track's ticks within the PDT text's printed resolution, or, on a video track, a PDT that is not within R (that resolution plus one tick) of a whole number of segment durations. Nothing is carried between segments, so a fault is refused for exactly as long as it lasts, and the first corrected segment plays. A refusal is served, so it never counts the track `idle`. A packager that restarted its `tfdt` under a continuous PDT is not refused: its PDT is still on the grid. **A PDT drifting against `tfdt` is a long video outage, not short gaps:** video is refused once the printed drift exceeds R, about 7.5 s into a drift of 0.2 ms/s with a PDT printed to the millisecond, and comes back only when the drift adds up to a whole segment duration, about 2.8 h later at d = 2 s and about 4.4 h at SVT's 3.2 s. It then plays for about 15 s, told as a `pdt.offset-changed` of +d, and goes out again. Audio is placed at its own PDT and plays throughout. A session started on a drifted origin has its video refused from its first segment (#1313). This series, absent until the first refusal, is the signal | the origin's PDT: fix its clock so PDT and `tfdt` keep one offset. A node restart does not help, since every node places every segment alike from the same playlist |
| `idle` | a track the origin served nothing at all for three target durations (12 s on a 4 s target; three request bounds, 24 s by default, before the first playlist load). A segment refused for any reason, `pdt-off-grid` included, was served. Counted once per silence, and the track joins its playlist again at the newest segment | the origin, or the path to it; when every track is idle the input is also reported lost |

The first-read reasons hold the channel at `awaiting_first_read` (section
[9](#9-capacity-the-two-gates-a-node-refuses-on)), and the read is retried, so a fixed origin needs
no restart. `rendition-unknown`, `rendition-ambiguous` and `no-rendition-under-cap` come before any
media playlist is read and are retried every second. `extinf-unequal` and
`segment-duration-off-grid` apply on `hls-program-date-time` only, where the source sets the
segment length, and are retried at half the target duration. So is a read the loader would refuse
for the channel, such as a source d its `window` does not hold or a standby left with part of its
actives' video set, which is logged as `the first read of an hls-pull channel failed` with the
loader's words.

What the origin failed to serve is not a refusal. It goes on
`fluxpackr_pull_fetch_failures_total{object,reason}`, one per failed request, beside the WARN `an
hls-pull request was not served by the origin`: `http-4xx` and `http-5xx` by the answer's class,
`timeout` for a segment still in time not done by its position's deadline, which is its only bound
however late its headers come (#1325), or for a playlist not done within the target duration
(#1327), or for a segment already past its deadline whose headers are not in within half the target duration or whose whole is not done within it, and
`connect` for no answer at all. A segment that failed is retried every half target duration until
its position's deadline and then given up, logged as `an hls-pull segment was given up at its
position's deadline`; its position is concealed or filled and nothing re-anchors. A segment
lying wholly on media its track already offered, a backward PDT step's overlap, is the exception:
given up at its deadline it is expected, so its giving-up attempt moves neither the counter nor
either WARN line; only its earlier failed attempts, if any, are counted and logged (#1361). A
segment that arrives after its deadline is decoded and dropped whole, counted on
`fluxpackr_dropped_units_total{edge="hls-pull"}`. One whose deadline passed before its first
request, behind a slow segment of the same load, on an origin whose PDT runs behind the node's
clock, or after a backward PDT step, is requested once, its headers within half the target
duration and the whole within it, and counted there the same way; only a failure of that one
request is counted as the origin's (#1286). It is requested after the load's segments still in
time, so none of those waits for it, but the next playlist load can start up to m times the
origin's time per request later, for m such segments in the load.

On `hls-program-date-time` a pulled segment is placed at its PDT, and a PDT that steps against the
media's `tfdt` by a whole number of segment durations is followed, never re-anchored on (ADR-0015,
behaviour 1). Each step is one timeline row per track, `pdt.offset-changed`, with its signed size and
the first position at the new offset, beside the WARN `an hls-pull track's PDT stepped against its
media`. A forward step of k segments leaves the k positions a track's media skipped to the filler: the
channel fills them under a filler span (`filler.opened`, `filler.closed`) as the track's media lands
at the stepped position, and counts them on `fluxpackr_segments_filled_total`. A position that holds
some of the track's media is never half filler, so an audio track whose segments are not a whole
number of d keeps the two positions the gap straddles concealed. Any other missing segment is the
packager's gap, as before. A backward one places media over positions
the track already offered: those units are dropped and counted on
`fluxpackr_dropped_units_total{edge="hls-pull"}`, logged as `an hls-pull segment repeats media the
track already offered`, until the media passes what was offered. Positions on this anchor are
judged on the origin's live edge (the newest listed PDT plus EXTINF), not the node's clock (ADR-0015's
2026-10-24 amendment, #1342). So a backward step of k costs only those k repeats: the channel's
clock stands still for the k·d they take, nothing is late, filled or reported DEGRADED, and the
channel then runs k·d behind the wall clock until the origin's PDT comes forward again. Its
playlists list what the channel has closed (#1343), so they freeze for those k·d and then resume, and
the DASH `manifest.mpd` is the SegmentTimeline document. A forward step after it fills its own length as any forward step
does. The channel runs at most min(3·T, window − 2·d) behind (12 s at SVT's T = 4 s): an origin
whose edge stands further behind, a step plus its listing delay, has every later segment counted late
on the same edge and the channel on filler until its PDT comes forward. An origin that lists nothing
new for that much plus 3·T returns the channel to the wall clock; one that comes back still behind
then costs that lag again in filler.

The same drop happens with no step on an audio track whose segments are not a whole number of
milliseconds under a millisecond PDT (ADR-0015's 2026-10-23 amendment, O1 on #1314). Audio is placed
at its own PDT, which the text rounds by up to half a millisecond. So two segments' placements can
differ by up to R, and a segment placed early overlaps the one before it, and its first frame is
dropped on the same edge with the same WARN. No `pdt.offset-changed` row accompanies it. For
1024-sample AAC that is about 75 frames in every five minutes at 48 kHz with d = 2 s, 64 to 65 at
44.1 kHz with 3.2 s, and 28 to 29 at 44.1 kHz with 2 s. It is none at SVT's 48 kHz with 3.2 s, whose
segments are 150 frames exactly. No five-minute window is empty on those shapes, so
[A28](#a28-media-discarded-continuously) raises a ticket 30 minutes after the channel starts and
stays firing. It is kept and documented, not a fault: the stage conceals each frame.

An origin that serves a track nothing for its idle timeout, three target durations, makes it idle (the
table above): that track goes to filler alone. When every track of the input is idle, the input is
reported `SourceLost` with the detail `playlist.unreachable`, logged as `every track of an hls-pull
input was served nothing for its idle timeout`, and the channel fills as for any lost
input. The first
track to deliver again reports `SourceReconnected` with `playlist.recovered`. The session is not torn
down for it, and a bind that fails, the master playlist unreachable, carries the same two names.

### Reading an SRT caller's rejected dials

When this node is the SRT **caller**, the peer can reject the handshake. SRT sends back a numeric
reject code. `fluxpackr_ingest_dial_rejections_total` groups those codes into one closed set of
reasons. Each dial also logs `the input went away; rebinding` with the exact code, for example
`the peer rejected the connection for encryption (SRT_REJ_UNSECURE, code 1011: …)`.

| reason | codes | what to change |
|---|---|---|
| `encryption` | 1011 `SRT_REJ_UNSECURE` | One end has a passphrase and the other has none. Add the input's `passphraseRef`, or remove the peer's passphrase. |
| `passphrase` | 1010 `SRT_REJ_BADSECRET` | Both ends have a passphrase and they differ. Check which secret the input's `passphraseRef` resolves to. |
| `handshake` | 1004 `SRT_REJ_ROGUE`, 1400 | The peer did not accept something in the handshake, usually the `streamid`. A fluxpackr door sends this code for a streamid it does not route. |
| `resource` | 1404–1406, 1415 | The peer's access control has nothing to serve under this `streamid` in this mode. Fix the streamid. |
| `refused` | 1002 `SRT_REJ_PEER`, 1401, 1403 | The peer's application refused this node without giving a more specific reason. Check the peer's access rules for this node's address. |
| `busy` | 1003, 1005, 1402, 1407, 1423 | The peer can't take the connection now: its backlog is full, it is overloaded, or another publisher already holds the resource. |
| `incompatible` | 1008, 1009, 1012–1015 | The two ends disagree on SRT version, message mode, congestion control, packet filter or group. Fix the peer's configuration, because this node sends gosrt's defaults. |
| `peer-error` | 1000, 1001, 1006, 1007, 1424, 1500 | The peer reported a fault on its own side. Look at the peer. |
| `other` | any other code | A code this build does not name. The log line has the number. |

Timeouts and other dial failures are not rejections and are not counted here. They appear only in
the same log line.

### Reading the clock series

`fluxpackr_ingest_clock_skew_seconds`, the series [A16](#a16-ingest-clock-skew) alarms on, is one
reading: how far this track's media time currently sits from its arrival time. It is a **distance
and an instantaneous one** — the last unit the track placed, unsmoothed. Do not turn two scrapes of
it into a rate: the jitter of one variable-size access unit reads as tens of ppm across an hour on
a feed whose clock has not moved. Read its rate as a trend over hours instead,
`deriv(fluxpackr_ingest_clock_skew_seconds[1h]) * 1e6` in ppm, positive for a source clock faster
than this node's. The node measures no slope of its own: the clock-skew estimator and its ppm series
were removed with drift correction (ADR-0008's 2026-10-12 addendum).

**Whose clock is it: the encoder's, or this node's own.** The gauge is a difference between two
clocks, and only one of them belongs to the feed. The node's end of it is **this host's wall
clock**, so `chronyd` or `ntpd` disciplining this machine moves it exactly as an encoder's clock
does. The two call for opposite actions, which is why the node exports
`fluxpackr_node_clock_slew_ppm`: how fast this host's wall clock runs against its monotonic clock,
signed, positive for a wall clock gaining, fitted over the last ten minutes of scrapes, without
labels (MON-12), and absent for the first minute of a node's life. The gauge's rate already carries
this node's slew with the sign flipped, so **add the two**:

```promql
deriv(fluxpackr_ingest_clock_skew_seconds[1h]) * 1e6 + on() group_left() fluxpackr_node_clock_slew_ppm
```

- The **sum is near zero** while the gauge's rate reads tens of ppm → the encoder's clock is fine and
  **this node's clock is the thing that is moving**. Fix `chronyd`/`ntpd` here; the feed needs
  nothing.
- The **sum stays at the gauge's rate** while `fluxpackr_node_clock_slew_ppm` sits near zero → **the
  encoder's clock is drifting**. NTP at the encoder is the fix; nothing in the node corrects it
  meanwhile (below).
- **Both are large** → both clocks are moving. This node's is the one you can fix in a minute, and
  fixing it makes the other reading mean something.

**What a wrong or stepped node clock does.** The node assumes this host is NTP-synced (TIME-10).
Its clock is the grid: a channel's anchor is the wall-clock arrival of a GOP-start IDR snapped to a
segment boundary (`internal/timing/anchor.go`), and segment N covers wall-clock `[d·N, d·(N+1))`
(user guide section 1). A host whose clock is wrong therefore publishes segments numbered for the
wrong time, while a DASH client takes its live edge from the MPD's `UTCTiming`
(`urn:mpeg:dash:utc:http-iso:2014`, `time.akamai.com`, `internal/dash/number.go`), so the two
disagree by the host's error: the client asks for numbers this node has not made, or has already
dropped. A clock stepped after the anchor was set moves arrival time against the anchor by the
step, which reads as a jump of that size in `fluxpackr_ingest_clock_skew_seconds` with
`fluxpackr_node_clock_slew_ppm` jumping beside it. Durations, timeouts and restart backoff run on
the monotonic clock (`internal/timing/clock.go`), so a step fires none of them. Beyond that no
test pins what a step does to a running channel (TIME-10 is unit-tested only for the split).

The two readings are over different windows that are not aligned, so read them as two lines on a
graph rather than as one instant's arithmetic; if `fluxpackr_node_clock_slew_ppm` is itself jumping
between scrapes, a node whose own clock is being stepped is a node to fix before reading anything
else here.

| seconds gauge | What it is |
|---|---|
| climbing tens of ms an hour | a free-running encoder clock — or this node's own NTP slew. Not corrected, and harmless for hours (below) |
| climbing seconds an hour | an encoder clock hundreds of ppm out or worse. Fix it now: a fast one skips about 30 s of the programme at a re-anchor each time its lead reaches 30 s (#1045), a slow one loses positions' tails past `2·d` |
| large, flat | a one-off offset, not drift: an encoder that started its timeline in the wrong place, or a feed being replayed |
| moving very fast | not a clock at all — a capture replayed faster than real time, or a post-stall burst |

**A drifting clock is not corrected, and what it costs.** The channel lets the encoder's clock lead
or lag frame by frame (TIME-5, ADR-0008): no frame is dropped or padded for drift and the grid does
not move. Until #560 the channel dropped a frame for each frame of drift on a fast clock and padded
one on a slow one; a dropped frame cut its position short, a `segment.concealed` row and a visible
jump every quarter of an hour at 50 ppm, and neither moved a position or a reading, so both were
removed with their counter. Until 2026-10-12 the channel re-anchored a drifting clock once its
accumulated offset passed one segment (#609) and, past ±1000 ppm, on its drift alone (#169); both
were removed with the estimator they read (ADR-0008's addendum of that date). What a drifting clock
moves is the distance between its timestamps and this node's clock, at its own rate — 50 ppm is
0.18 s an hour — and left alone it ends in lost content either way:

- **A fast clock skips the programme.** Its media waits longer in the pacer every hour, so the
  channel's latency grows by the clock's lead, until the lead passes 30 s (`defaultMaxLead`): about
  8 h after the anchor at +1000 ppm, 9 h at +900 ppm, and 50 minutes at +1 %. Then the pacer refuses
  half a segment of media ([A8](#a8-implausible-timestamps)), the stage re-anchors on the gap that
  leaves (`cause="timeline"`), and the ~30 s it was holding ahead of the clock is discarded on the
  `timing-reanchor` edge: the programme jumps about 30 s, and the cycle starts again (#1045). Only
  the seconds gauge shows it coming: [A16](#a16-ingest-clock-skew)'s 5 s ticket, which has no page
  on this side.
- **A slow clock loses positions' tails.** Its positions complete later every hour until the snap
  residual plus the lag passes the packager's deadline grace of `2·d`. From then on positions are
  completed at their deadline and their late tails refused (the [A7](#a7-spans-the-archive-refused)
  edge): at `d` = 2 s after 11 to 22 h at 50 ppm, and 37 to 74 minutes at 900 ppm.

**What to do.** Fix the encoder's clock: NTP at the encoder, after checking this node's own with
`fluxpackr_node_clock_slew_ppm`. Then restart the channel, or let the encoder restart: a re-anchor
starts the offset from zero again, and nothing else does. A channel on `anchorSource:
cmaf-ingest-tfdt`, or a feed with no GOP-start IDR, behaves the same way.

The same holds for a **lasting shift in arrival latency** — a route change, an SRT `latency` change,
a failover to an encoder further away. It reads as a step in the gauge, is not corrected either, and
a shift that takes the snap residual past the `2·d` grace misses every position's tail until the
channel re-anchors for another reason. Arrival jitter adds to the snap: on a feed whose arrivals
scatter by more than half a segment, positions around an anchor whose IDR arrived early can miss
their deadline with no drift at all (#704); what to do is the network or the receiver's buffer, not
this node.

**One clock per channel (#656).** Every track is placed on the channel's one map, so a track from
another encoder, such as audio on a second input or a ladder leg encoded separately, drifts against
its own arrival at its own clock's rate, and against the video at the difference between the two
clocks. Measured with the video exact for 93 minutes: audio at −900 ppm ended 5.6 s behind its
arrival, past the `2·d` deadline grace, and at +900 ppm 4.4 s ahead. Keeping it on the channel's map
keeps it in lip-sync with the pictures at the anchor, and ADR-0012 keeps every rendition of a channel
on one map. What to do is one encoder, or one reference clock, for every input of a channel.

### A dash.js viewer's image 400s

**`fluxpackr_delivery_requests_total{kind="image",code="400"}` rises with dash.js viewers on a
channel with `thumbnails: true`.** It is expected, accepted (#998) and watched by no alert:
`FluxpackrDeliveryServerErrors` counts `code=~"5.."` only, so these enter its denominator. A sheet is
listed once its last tile's position has ended and the sheet is written, up to (k−1)·d before its span ends (8 s on a 2 s
grid, none at k = 1), and dash.js holds a segment unavailable until its span ends. For that long after
each listing, a hover on any time in the newest listed sheet (3k·d, about 30 s) gets no thumbnail, and
the player requests `.../NaN.jpg`, which the origin answers 400 (`a sheet number must be a
non-negative integer`, from `serveSheet` in `internal/output/origin.go`). A hover on any time past the
newest listed sheet, which no sheet covers yet, gets the same answer, and is the steadier source of
these 400s. **What to do:** nothing. A reload does not help, and a sheet answers once its span ends. HLS viewers do not make these requests. See
`docs/user-guide.md`, "Scrub-bar thumbnails".

### Conditions the origin cannot observe

Not every complaint that reaches you has a series behind it. Three are worth writing down, because
they arrive as viewer reports and as nothing else.

**Black for some viewers, fine for others, nothing in the origin's logs.** Every series is green,
the channel is producing on the grid, the segments are being fetched — and a subset of viewers has
no picture. On an HDR channel this is the first thing to suspect: Safari refuses to decode PQ on an
SDR display rather than tone-mapping it, so an HDR-only channel plays for the viewers sitting at HDR
screens and fails for everyone else. The node cannot see it: the failure is in the client's decoder,
the fetches all succeed, and no metric this build exports moves. Establish whether the channel is
HDR first: `VIDEO-RANGE=PQ` or `VIDEO-RANGE=HLG` on the variants of the multivariant playlist says
it is, and `VIDEO-RANGE=SDR` on all of them rules this out; the attribute is always written, so its
absence means you are reading the wrong playlist. **What to do:** stand up the companion SDR channel
— an SDR encode of the same feed, as its own channel — and route between the two client-side on the
`(dynamic-range: high)` media query. See `docs/user-guide.md`, "HDR for Apple clients", for why an
SDR rendition inside the HDR channel is not the answer, and `docs/developer-guide.md` §8.3 for the
reasoning. There is nothing to change on this node: it signalled the colour it was fed, correctly.

**A DASH viewer stalls once, for about 2 s, in the first half-minute of a channel.** Ask which
document the player loads and when. A dash.js that loaded `manifest.mpd` within about 2 s of the
channel's first manifest can have chosen a 2 s live delay instead of 4 s, and can stall once. It is a
start-up window, not a fault, and no series moves; the one-segment depth in that window is
deliberate. A player that must not stall at a channel's start should load `timeline.mpd`. See
`docs/user-guide.md` section 2.

**A dash.js viewer sees no thumbnails, and an HLS viewer of the same channel does.** Ask when the
player loaded and whether the channel reconfigured since. dash.js 4.7.4 shows no thumbnails for a
whole Period after a reconfiguration, or after a load within up to 3k·d (about 30 s) of a channel's start,
until the page is reloaded: the image AdaptationSet is left out of a Period until its first sheet is
complete, and dash.js sets a Period's thumbnails up only when it first initialises it (#992, an
accepted limit). The sheets are there and no series moves. **What to do:** reload the player. A
second dash.js 4.7.4 gap looks the same and is accepted too: a player that loaded with more than one
Period in the DVR window shows none for a Period earlier than the one it started playing, because it
builds a Period's thumbnails when it activates the Period (#999). Whether seeking into it makes them
appear is not yet measured: #475's human check records it. Neither moves a series, and neither is a
fault of the node. See `docs/user-guide.md`, "Scrub-bar thumbnails".

---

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
| **Declared deterministic anchor not in force** ([A25](#a25-anchor-not-deterministic)) | Cannot fire. The rule and the series exist, but no path produces a 1 under `source="cmaf-ingest-tfdt"`. The value is the boolean the anchoring stage's bypass is switched by, and the label is the word that boolean was translated from, so the two can only disagree if a stage on the bypass anchors from an arrival. None does: its only anchor is a fragment's own `tfdt` over `d`, the arrival snap is reached through the rate lock and the re-anchor, and on this anchor the first is never called and the second never judged. That holds on every transport, on a standby input and across restarts, and a cold start on slate pins the grid's own identity map, which has no arrival in it either. | the first anchor source that can fall back to arrival at run time: ADR-0002's `temi`, `smpte-timecode` or `coordinated-external`, each refused by the loader today |

A row is deleted by the commit that makes it false rather than edited to point at the new rule, and
the direction this table cannot see is held by a test: `TestEveryExportedFamilyIsNamedByARuleOrByTheRunbook`
fails `make check` if a `fluxpackr_*` family is exported and named by no rule, no recording rule and
nowhere on this page. A series may still be deliberately unalarmed — most are — but it can no longer
be *undecided*, which is the state that looked identical to health from a dashboard and identical to
diligence from this file.

---

## 9. Capacity: the two gates a node refuses on

Admission answers one question — does this node run this channel — and it answers it before any
goroutine starts, so a refusal is a channel that never ran rather than a channel that ran badly
(OPS-1: rejection, not silent degradation). A refused channel stays visible in `/api/streams` with
`lifecycle: "rejected"` and a reason token, which is what makes "why isn't my channel running?"
answerable without reading a log. It is also the one lifecycle `/readyz` ignores: a channel this
node was never supposed to run must not hold it out of rotation.

There are three reasons it can answer with, and they are checked in this order. A fourth comes
before all three, and is not about capacity: `awaiting_first_read`.

| Token | Means | What an operator does |
|---|---|---|
| `role_does_not_run_channels` | This node's `node.role` is `view` or `worker`. Its `channels:` block is configuration for the fleet, not work for this node (ADR-0013). | Nothing, usually. If the channel belongs here, the role is wrong. |
| `at_capacity` | `node.maxChannels` channels are already admitted. | Raise `maxChannels` if the machine has the headroom, or move the channel to another packager node. |
| `over_budget` | The node has a slot free and cannot afford what would go in it: this channel's weight plus what is already admitted is more than `node.maxUnits`. | Raise `maxUnits` if the machine has the headroom, or move a *heavy* channel — the refusal carries which one is heavy. |
| `awaiting_first_read` | The channel has an `hls-pull` input and its first read of the origin's playlists has not been applied yet: until it has, its segment duration may be the source's to state and its tracks are the declared ones, not those `maxBandwidth` selects (ADR-0015, #1248). It reports no `configHash` and is weighed against nothing. Its hold-out is logged at INFO, since it is every such channel's ordinary start; every other rejection is a WARN. | Nothing while the origin answers: the node retries the read, applies it to the configuration it runs, held in memory, and starts the channel. A channel that stays here has its reason in the log line `the first read of an hls-pull channel failed`, and a refusal on `fluxpackr_ingest_refusals_total{transport="hls-pull"}` ([reading an hls-pull input](#reading-an-hls-pull-inputs-refusals-and-failed-requests)). |

The order is a contract. A view node that is also full says what it is, not what it is full of; a
node that is both at `maxChannels` and over `maxUnits` says the gate its operator configured first.

**`over_budget` carries its arithmetic.** The other two tokens are the whole answer; this one is
three numbers, and they are on the channel's own entry in `/api/streams`:

```json
{ "id": "sports", "lifecycle": "rejected", "reason": "over_budget",
  "budget": { "weight": 28, "used": 694, "budget": 700 } }
```

`weight` is what this channel costs, `used` is what the admitted channels weigh at the instant of
the refusal, and `budget` is `node.maxUnits`. All three, because each answers a different question
asked in the same minute: whether this channel is unusually expensive, whether the node is simply
full of ordinary ones, and what the document permits.

### What a channel weighs

A channel is not uniform. A four-rung ladder behind three inputs costs several times a single-track
channel behind one, and a node sized only by `maxChannels` admits either as one of fifty — which is
the lie `maxUnits` exists to correct. The weight is a pure function of the ChannelConfig: the floor
every channel pays, plus a term per declared track and a term per input.

**The anchor is measured; the ratios are not.** `make scale-load` measures channels of *one* shape
— the reference channel — so it can say what a reference channel costs and it cannot say whether a
large video track really costs four times a small one. Treat the numbers as an ordering over channel
shapes — a channel costing twice another one weighs about twice as much — and never as seconds,
bytes or cores. **Per-channel RSS is not linear in the channel count**, so a `maxUnits` sized from
a small measurement will be optimistic at the count you actually run, and the honest move is to
measure at the count you intend to operate at; CPU is the easy half, a small fraction of one core
for a whole node of reference channels.

The table is generated from `internal/hub/cost.go`, and
`TestTheRunbookCarriesTheTableTheConstantsRender` fails `make check` when the two disagree, so a
calibration that forgets this page cannot merge.

<!-- BEGIN GENERATED: internal/hub/cost_test.go weightTable -->
| Term | Constant in `internal/hub/cost.go` | Units |
|---|---|---|
| Every channel, before any track or input | `weightChannelBase` | 4 |
| Video track under 2.5 Mbit/s | `weightVideoSmall` | 4 |
| Video track from 2.5 up to 9 Mbit/s | `weightVideoMedium` | 8 |
| Video track at 9 Mbit/s and above | `weightVideoLarge` | 16 |
| Audio track | `weightAudio` | 1 |
| Track of any other kind | `weightTrackOther` | 1 |
| Channel with `thumbnails: true` — measured 2026-10-14 (`make calibrate-weights`) | `weightThumbnails` | 1 |
| Input over UDP | `weightInputUDP` | 1 |
| Input over RTP | `weightInputRTP` | 2 |
| Input over SRT — re-measured 2026-10-25 (`make calibrate-weights`, three sittings): RSS 1.0×, CPU 2.8–3.1× udp's, but on a twenty-channel arm losing media (#1352), so it stays 2 pending a re-sit | `weightInputSRT` | 2 |
| Input over eRTMP — measured 2026-10-25 (`make calibrate-weights`, three sittings): RSS 1.2×, CPU 0.7× udp's on the same media (#1347) | `weightInputRTMP` | 1 |
| Input over CMAF-Ingest — measured 2026-10-24 (`make calibrate-weights`, three sittings): RSS 1.2×, CPU 0.9× udp's on the same media (#1320) | `weightInputCMAFIngest` | 1 |
| Input over hls-pull — tracks CMAF-Ingest's (#1283); measured beside it 2026-10-24: RSS 1.2×, CPU 1.0× udp's (#1320) | `weightInputHLSPull` | 1 |
| **The reference channel**: HD video, one audio track, one UDP input | `ReferenceChannelUnits` | 14 |
<!-- END GENERATED -->

The three contribution inputs were calibrated by `make calibrate-weights`, each transport at one
channel and at twenty on one idle machine, and three readings belong here because they are what an
operator sizing a node needs: **SRT costs at least twice a UDP input's CPU and no more of its
memory** — encryption, the ARQ loop and the TSBPD queue are arithmetic on every packet and hold
almost nothing, so a node whose channels are all SRT reaches a CPU ceiling long before `maxUnits`
says so. How much more than twice is open: the 2026-10-25 sittings read 2.8 to 3.1 times, but
their twenty-channel SRT arm lost media throughout (#1352), so the weight stays 2 until it is
re-sat; **eRTMP costs about a fifth more memory than UDP and a third less CPU** on the same media
(three sittings, 2026-10-25, #1347), which this scale prices as one unit; **CMAF-Ingest costs
about a fifth more memory than UDP and a little less CPU** on the
same media (three sittings, 2026-10-24, #1320) — there is no transport-stream demux on that path,
and what it pays for is a long-running POST per track — which this scale prices as one unit.
Earlier sittings are in #1320, #1347 and `docs/internal/archive/m3-contribution-verification.md`.
`weightInputRTP`
is the one input term nobody has measured: every channel the scale lanes run is fed over UDP. An
hls-pull input is priced as a CMAF-Ingest one because it runs that door's decode path with its
per-track buffers, a request per object where the door has a POST, and the same sittings measured
it at the same ratio against UDP.

The video term is bucketed by the bandwidth the track declares, and deliberately not by its
resolution: `resolution` is read only by the cold start and is empty on almost every real channel,
so a weight bucketed on it would put almost every channel in the cheapest class. The bucket names
are bitrate bands, not resolution classes — a 1.8 Mbit/s 720p rendition lands in the small bucket,
which is right: what the node pays for is bytes through the packager, the store and the origin.
There is no per-channel term for the preview decoder: `preview` is node-scoped by design — one
decode permit for the whole process — so a per-channel budget would be N budgets over one resource.
Thumbnails take that same permit and still carry a per-channel term, because their demand is not
the preview's. `/preview.jpg` decodes only when someone asks, at most once per channel per
`preview.cadence`, so its cost follows viewers and the permit bounds it. A channel with
`thumbnails: true` asks for a decode every k·d (about 10 s) whether anyone watches or not, so the
demand on the one permit grows with every such channel admitted, and past what it serves the
excess turns into blank tiles counted as `budget` (section 7). The term is one unit, priced like an
input term: #485 measured a thumbnails channel at 0.465 of a UDP channel's memory and 0.279 of its
CPU, which rounds to one. In reference-channel units that memory would be about 6.5 of the 14, so
the term under-prices what thumbnails add to a channel's RSS about 6.5 times over: a node of
thumbnail channels is memory-bound before `maxUnits` says so, and is sized by its memory, measured
at the count you intend to run.

### What the node exports about itself

Two gauges, both node-level and both without labels (MON-12 asks for bounded cardinality and a
naming contract, and this satisfies it). There is deliberately no per-channel units series: the
question an operator asks here, can another channel land on this node, is answered by two numbers,
and fifty labelled ones would answer nothing they do not.

```promql
fluxpackr_node_units_used     # what the admitted channels weigh, right now
fluxpackr_node_units_budget   # node.maxUnits, read from the live configuration
```

Both are generated on scrape, from the same snapshot admission reads and the same arithmetic it
uses, so the gauge and the refusal cannot disagree about how full the node is. `used` counts every
channel that was admitted, whatever it has done since — a failed channel included, because the fix
is to repair it and not to have the node hand its capacity away — and counts nothing for a refused
one. `budget` follows a SIGHUP that changes `maxUnits`, on the next scrape. Neither is ever absent:
a node whose budget is full and whose channels are therefore all refused is exactly the case an
alarm has to be able to see.

### A23 node nearly out of units

```promql
fluxpackr_node_units_used / fluxpackr_node_units_budget > 0.95
```

`for: 15m`, severity **ticket**.

**Why this number.** It is a warning ahead of a refusal, not a report of one. At 95% the node has
less than a twentieth of its budget left — thirty-five units on a default-sized node, which is two
reference channels or one modest ladder — so the next few channels an operator adds, or the next
rungs they add to a ladder, are refused `over_budget`. Firing at 100% would be a rule that arrives
with the incident rather than before it, and firing lower would fire on every node that is simply
being used.

**Why fifteen minutes.** Occupancy moves only when an operator reapplies a document or a channel is
admitted or refused, so this series does not flap on its own. The `for` is there to keep a reapply
that briefly stops one channel and starts another from paging anybody.

**What to do.** First read `fluxpackr_node_units_used` beside `node.maxChannels`: a node at 95% of
its budget with slots to spare is carrying heavier channels than its sizing assumed, which is the
condition this gate exists to expose. Then either raise `maxUnits`, if the machine's CPU and RSS say
it has the headroom — the weights are an ordering and not a measurement, so the machine's own
numbers win — or move a heavy channel to another packager node (ADR-0013). `/api/streams` is where
the heavy channels are: a refusal carries `budget.weight`, and the weight of anything already
running is what the table above prices its ladder and inputs at.

**What not to do.** Do not raise `maxChannels` in response to this. The count gate is not the one
refusing, and raising it makes the node admit more channels it cannot afford — which is the failure
`maxUnits` was added to stop.

**Sizing.** `node.maxUnits` defaults to fifty reference channels: one HD video rendition, one audio
track, one UDP input, fourteen units each, seven hundred in total. So a node of that shape reaches
`maxChannels` and `maxUnits` at the same channel, and a node of heavier channels reaches the budget
first. That is the intended behaviour: the count is the sizing an operator states, and the budget is
what stops the count from being a lie.

---

## 10. Security posture

State this plainly, because the rules above assume a scrape reaches `/metrics` and that assumption
has a shape.

**The control listener is separate, and that is structural.** SEC-1 is expressed as a type: a node
has a public delivery listener and a control listener, and there is no way to write a configuration
that gives them one port — the loader refuses it (#506). `/metrics`, `/healthz`, `/readyz` and
`/api/*` are mounted on control and nowhere else, enforced by handing each server its own handler
and asserted by a negative test. The public listener on `:8081` serves players and nothing else.

**Every port a node may open**, and what guards each. No two of them share a port on one interface:
the loader refuses the document, naming the second field. An empty `host` binds every interface, so
it collides with every host on its port, and so do `0.0.0.0` and `::`; two distinct addresses do
not, and `localhost` is `127.0.0.1`. The SRT door is UDP, so it alone may take a TCP listener's port
number. A `udp` or `rtp` input binds UDP too, and is checked against the SRT door alone
(#524): on one port and interface the second bind fails at start, or, for a door on the empty host
bound after an input on `0.0.0.0`, the input takes every IPv4 datagram and the door answers no
caller. A multicast input binds the group's port on every interface before it joins the group, so
it collides with the door on that port whatever the door's host (#529). Inputs still share ports
among themselves (ING-3). **A document that loaded before with two listeners on one port and
interface, with a udp or rtp input on the SRT door's port and interface (a multicast one on any
interface), or with a listener on an ACME listener's
challenge port — 80 when `challengePort` is unset — now fails at load** rather than at bind, or, for the challenge port, rather than at issuance: certmagic reads a
port already taken as something else answering the challenge, and nothing here does.

| Socket | Field | Default | Protocol | What guards it |
|---|---|---|---|---|
| Delivery origin | `listeners.public` | every interface, `8081` | TCP; TLS if `tls` is set | nothing: it serves players, and nothing else is mounted on it |
| Control | `listeners.control` | `127.0.0.1:8080` | TCP; TLS if `tls` is set | a bearer token (`auth.tokenRef`), which a bind off loopback requires at startup (MON-10) |
| SRT door | `listeners.srt` | absent | UDP | a passphrase, the door's `passphraseRef` or each listener input's; off loopback an input without one is refused at load (#509) |
| Enhanced RTMP door | `listeners.rtmp` | absent | TCP; RTMPS if `tls` is set | a stream key, each input's `streamKeyRef` or the door's; an input with neither is refused at load |
| CMAF-Ingest door | `listeners.cmafIngest` | absent | TCP; TLS if `tls` is set | `auth` bearer or basic with a `credentialRef`; `"none"` only on loopback (#364). The credential is door-wide: it admits a publisher to every channel's path on the door (#558) |
| ACME HTTP-01 solver | `tls.challengePort` of any listener in `mode: "acme"` | every interface, `80`; bound only while a certificate is issued or renewed | TCP | nothing: it answers the CA's challenge tokens and no other route. Listeners that name one `challengePort` share one solver |
| UDP or RTP input | `channels.<id>.inputs.<name>.address`, `transport: "udp"` or `"rtp"` | absent | UDP | nothing, unless `allowSources`; anyone who reaches a unicast port feeds it, and a unicast input off loopback with no `allowSources` is a startup warning naming that field (#826). The list drops a datagram from any other address, counted on `ts-ingest` under `track=""`, on a unicast input and on a multicast group alike, and passes a forged source address. It filters after the kernel has queued the datagram, so a flooding sender can still fill the input's receive buffer and starve the encoder. On a multicast group the list is also the source-specific join, and the read's filter also compares a unicast datagram sent to the group's port, which is bound on every interface; the filter compares the source address only, so it does not keep out a datagram another group sends to the same port. On Linux the socket keeps those out itself: a multicast input receives only the group it joined (`IP_MULTICAST_ALL` off, #845), whatever its list. A reload that leaves such a unicast input open warns again |

The doors are also behind the shared limiter (user guide, section 5, "Inputs and doors"), which
bounds and counts connections; it authenticates nothing.

**No door writes a peer-chosen string it does not declare** (OPS-5, #734). A refused SRT `streamid`,
CMAF-Ingest path or eRTMP app is logged by the parts your document declares, and by a placeholder
such as `(not a declared route)` for the rest, because an encoder carries credentials in all three.

**A door-wide credential makes its door single-tenant.** The CMAF-Ingest door has one credential and
no input declares its own, so an encoder holding it may POST to any channel's publishing point on
that door, not only its own. The SRT door's `passphraseRef` has the same property for every
listener input that declares no `passphraseRef` of its own. On a node that carries channels for more
than one tenant, an encoder given the shared secret can publish into another tenant's channel. A
node has one CMAF-Ingest door, so separating tenants there takes a node per tenant; on SRT, a
`passphraseRef` on each listener input separates them on one door. The eRTMP door's
`listeners.rtmp.streamKeyRef` is the same for every input without a `streamKeyRef` of its own, and
there the `app` is the other half of what routes a publish: two inputs sharing an app and one key
value hold one routing pair, which reaches only the first. The node refuses such a document — at
load when the two keys are one reference, at start and in an edit that makes the pair when they are
two references holding one value — and warns that the next start will refuse it when the pair comes
from a value rotated behind unchanged references (#733). Give each input its own app or its own
`streamKeyRef`.

**The control listener has bearer authentication** (MON-10), and a bearer token is a machine
credential, which decides how the UI is reached. `Bearer` is not a scheme any browser prompts for,
and this node has no login page, no session cookie and no `?token=` fallback, so on a node with a
token configured, typing the address into a browser returns 401 for the page, for `/ui.css` and for
the `<img src="/preview.jpg">` inside it. There are exactly two supported ways to open MON-3's UI:
**behind a proxy that authenticates the human** and sets `Authorization` on the way through, which
is where a login belongs — a session is a human-facing concern with its own lifetime, its own CSRF
surface and its own audit trail, and putting one inside a media node would add all three to the
process that packages the stream; or **on a node whose control listener has no token** — the
loopback default, reached directly or over a port-forward from a management host, which is why the
default bind is loopback rather than all-interfaces. A second credential path just for the browser
was rejected because AD-1's guarantee is that **one** middleware guards the whole control router but
its two probes, and a route-tree walk proves it.

**Probe readiness on `/readyz` with no header** (#798). A load balancer's health check or a
Kubernetes `readinessProbe` (`httpGet`, path `/readyz`, port 8080) needs no token, so the token never
goes into a probe definition or a Deployment manifest. Anyone who reaches the control port gets the
status code and one bare word: `200 ready`, `503 not ready` or `503 draining`. That is the status, one of
three words, which is what a node has to tell whatever routes traffic to it; no channel or track is named. The reason after
`not ready:`, which names the channels holding readiness down, is the node's inventory and is written
only for the token: `curl -H "Authorization: Bearer $TOKEN" http://<node>:8080/readyz`, or read
`/api/streams`. A wrong token is treated as none (the bare body, never a 401), so a probe cannot fail
on a credential; it is logged as `control request rejected` with route `/readyz`, which is the trace a
misconfigured probe or a guess leaves. A probe with no `Authorization` header is not logged. A loopback
node with no token configured gives every caller the reason, as it gives every caller every route.
`/healthz` is unchanged: liveness, open to anyone, `200 ok` through a drain.

**The UI's forms are inside that same guard, and the proxy is what makes them a CSRF surface.** A
proxy that authenticates the human holds a session cookie the browser sends with *any* request to
that origin, so a cross-site POST from a page the operator happens to have open arrives here with the
`Authorization` header on it exactly as a real submission does. The defence is the one the
transaction already required: every form carries a hidden `if_match` holding the current `ETag`, and
a transaction without a matching one is refused — an attacker who cannot read the page cannot know
the tag. `Sec-Fetch-Site` is checked as a second lock rather than the first: the browser computes it
from the two origins itself, so a proxy in the middle cannot make it lie, and a script cannot set it.
**`Origin` is deliberately not compared against `Host`**: behind a proxy, `Host` is not this node's
identity — rewriting it to the upstream address is `proxy_pass`'s default — so the two differ on
every legitimate save, and comparing them refuses the deployment the check exists to protect.

The 401 says all of this in its body. That body is a constant, identical for a missing header and a
wrong token alike, because a 401 that varies with what was presented is an oracle.

**A contribution door with no credential is admitted only on loopback.** It is the control
listener's rule (MON-10), judged by the same loopback test, so no two listeners disagree about which
binds make an open one defensible: a loopback address or `localhost`, and never an empty host, which
binds every interface, or any other name, which is not resolved. CMAF-Ingest with `auth.mode:
"none"` off loopback is refused at load (#364). So is an SRT door with no `passphraseRef` off
loopback (#509), unless every listener-mode SRT input routed through it declares a `passphraseRef`
of its own, because then no route admits an unencrypted connection. The refusal names
`listeners.srt.passphraseRef` and each input without a key. **A document that loaded before with
an open SRT door on `0.0.0.0` now fails at load**: give the door a key, give each listener input
one, or bind the door on `127.0.0.1`. `allowSources` is not a way out: it narrows which addresses
may connect, and it encrypts nothing.

**TLS is what keeps an eRTMP stream key or a CMAF-Ingest credential off the wire.** Without a `tls`
block the eRTMP door is RTMP, and its publish carries the stream key in the clear; the CMAF-Ingest
door is HTTP, and every POST carries the bearer token or the basic credential in the clear. Anyone on
the path can read it and publish with it. An eRTMP door, or a CMAF-Ingest door in `bearer` or
`basic` mode, bound off loopback with no `tls` is a startup warning naming `listeners.rtmp.tls` or
`listeners.cmafIngest.tls` (#826). The SRT door is not: its passphrase keys the handshake and never
crosses the wire.

**A door answers a wrong key as fast as one is sent, so make every key random.** Over loopback one
address tried thousands of keys a second on each door (#732), so a key that is a channel name or a
word falls in seconds. Every eRTMP stream key (an input's `streamKeyRef` or the door's
`listeners.rtmp.streamKeyRef`) and the CMAF-Ingest `listeners.cmafIngest.auth.credentialRef` (in
`basic` mode the whole `user:password`) must be at least 10 bytes, the SRT passphrase's floor: a
start refuses a shorter one, naming the field and the reference and saying `shorter than 10 bytes`,
and an edit follows the rule below (#774). Length is not randomness: `live-stream-key` passes the
floor and is guessed first. Make each key with

```sh
umask 077
openssl rand -hex 16 > /etc/fluxpackr/rtmp-stream-key
```

which is 32 hex characters, 128 random bits, safe in a URL and a stream key; base64 can produce `+`
and `/`, which an RTMP URL or a request path may need percent-encoded. `limits.attemptsPerMinute`
bounds how often one address may try, and it is 0, no bound, by default: a door bound off loopback
with 0 is a startup warning, one line per door naming `listeners.<door>.limits.attemptsPerMinute`
(#774). The examples set 60. On the CMAF-Ingest door a bound must be at least 2, because each track
of a source is one attempt (#514). The bound is per address, so it slows a guesser and does not
stop one with many addresses; the key's randomness is what does.

**An edit that adds or changes a credential the node cannot read is refused, live as at a start;
one the edit leaves alone is a warning** (#608, #641, #648). Every reference a start reads stops it
when it cannot be read: an eRTMP `streamKeyRef` (an input's or the door's, which must also be at
least 10 bytes), an SRT `passphraseRef` (an input's, or the door's
`listeners.srt.passphraseRef`; either must also be 10 to 79 bytes), the CMAF-Ingest door's
`listeners.cmafIngest.auth.credentialRef` (which must also be at least 10 bytes), the control token
`listeners.control.auth.tokenRef`, and the static TLS pair of every listener that has one (its
`tls.cert` must be readable, its `tls.keyRef` too, and the two must match).

- **The edit adds or changes the reference** — a new input or listener carrying it, a different env
  variable, file, certificate path or `keyRef`, or an eRTMP input moving between its own
  `streamKeyRef` and the door's `listeners.rtmp.streamKeyRef`, in either direction — and it is
  broken: a `SIGHUP`, a control-API transaction and `POST /api/config/validate` refuse it. The
  transaction and the dry run answer 422, and the reload logs `configuration rejected` and `keeping
  the current configuration`.
- **The edit leaves the reference as the running generation declares it**, and it has gone bad on
  disk since (a key file being replaced, a certificate rotated one file at a time): the edit is
  applied. A transaction and a reload log `the edit left unchanged something the next start will
  refuse` at WARN with the `path`, and the `problem` says what (here, the reference that cannot be
  read; for #733's rotated eRTMP pair, the two inputs); the dry run applies nothing and logs
  nothing, and only answers. The transaction's and the dry run's answers carry the warning under
  `warnings`. The node holds the warnings of the generation it runs, however it arrived (a form
  save, a transaction, a reload): `GET /api/config` returns them under `warnings` and the operator
  page shows them in a banner, until a generation applied without any replaces them (#671). The
  held list names three kinds (#775): these warnings; a window the tier the node started with
  cannot hold, at `channels.<id>.window` on a RAM-only node or `node.segdirQuota` on a spilling
  one, which the reconcile also logs; and, under `takes_effect_on_restart` beside them, each field
  only a restart applies that the generation sets differently from what the node started with.
  The dry run answers all three for its candidate. A
  broken door-wide `listeners.rtmp.streamKeyRef` is one warning at that path, naming every input
  that falls back to it. An SRT input key and an eRTMP stream key keep the value the
  node last read successfully, so those encoders stay admitted; nothing else live reads these
  references. A generation that drops `listeners.rtmp` while the door bound at start still serves
  keeps the last good stream keys the same way.
- **The reference is as the node started with it, and the value behind it was rotated**
  (the file rewritten, the variable changed): a reload installs the new SRT input keys and eRTMP
  stream keys, and ends every session admitted with the old key (#781): the input's SRT connection
  or eRTMP publish is closed, so every encoder on a rotated input reconnects once, and must
  reconnect with the new key. An input whose key did not change is untouched. Rotating the door-wide
  `listeners.rtmp.streamKeyRef`, which applies on reload too, ends the publish of every input that
  falls back to it, and of no input with a `streamKeyRef` of its own. A reload and a
  transaction log `key rotated, session closed` at WARN with the input's `path`, as a line of its
  own and not as a `the edit left unchanged …` warning, and the generation's `warnings` name the input with it. A dry run closes
  nothing and answers `key rotated: applying this would close the session` instead. This is how
  a leaked SRT input key or eRTMP stream key is revoked live: rewrite it, send `SIGHUP`, give the
  encoder the new key. The SRT door's `listeners.srt.passphraseRef`, the CMAF-Ingest
  `listeners.cmafIngest.auth.credentialRef`, the control `listeners.control.auth.tokenRef` and a
  static TLS pair keep the value they were bound with until a restart (#669). The node names each
  such reference (a TLS pair by its `listeners.<name>.tls` block) under `takes_effect_on_restart`
  and in the `takes effect on restart` WARN line, as it names a changed listener field. To rotate one
  of these, a leaked credential included, rewrite it and restart the node: a `SIGHUP` alone leaves
  the old value admitted.

Every refusal and warning names the field and the reference, never the value. **The warning is a
deadline, not a pass**: the next start reads the reference again and refuses to start, every channel
off air, until it is readable again or removed. Fix it before the next deploy, restart or reschedule.
Refusing every unrelated edit until then fixes nothing (the file is already broken) and blocked a
rotation done one file at a time, which is why #648 replaced #608's rule that refused them all.

**It terminates TLS, and which of three ways is a per-listener choice** (MON-8). The public origin
and the control listener each take a `tls` block of their own, and neither inherits the other's —
an origin terminating at a CDN while the control listener terminates its own is a normal deployment.
The Enhanced RTMP and CMAF-Ingest doors take one on the same terms. The SRT door is the one listener
that does not: it is UDP, its encryption is the passphrase its handshake negotiates, and a `tls`
block on it is refused at load.

| `tls` | What the node does | What it is for |
|---|---|---|
| absent | Binds plaintext, exactly as it did before the block existed | A delivery origin behind a CDN or a load balancer that terminates. The common case, not a degraded one. |
| `mode: "static"` | Loads `cert` and `keyRef` once, at bind | A certificate the deployment already manages. The key is named by reference and never appears in the document, in `/api/config`, or in an error (OPS-5). |
| `mode: "acme"` | Obtains and renews its own certificate through certmagic | A node facing the internet directly. Needs `domains`, `storage` and `email`; the loader refuses a document missing any of them. |

**TLS does not make the token optional.** SEC-1's credential is about who may call the control
plane and the handshake is about who may read the wire; a listener that terminates its own
certificate and has no `tokenRef` is still an unauthenticated control plane, and the node still
refuses to start with one on a non-loopback address — at startup and not in the loader, because a
bind address is a property of the socket about to be opened rather than of the document.

**Minimum version is TLS 1.2, and HTTP/2 is negotiated rather than lost.** The one `*tls.Config`
that wraps the socket is also the one `http.Server` is given, and it lists `h2` — `http.Server`
configures HTTP/2 for a non-nil TLS configuration only when `h2` is in `NextProtos`, so a listener
built without that line would silently speak HTTP/1.1 to every client that asked for h2.

**The cipher policy is Go's defaults, and that is a decision rather than an omission.** No listener
sets `CipherSuites`, `static` and `acme` alike, so a node offers the default suites of the Go
toolchain it was built with, which go.mod's `go` line floors at 1.26: no RSA key exchange and no
3DES, the ECDHE suites with AES-GCM, ChaCha20-Poly1305 and AES-CBC-SHA on TLS 1.2, and TLS 1.3's
three suites, which are not configurable at all. Those defaults move with each Go release, and that
is the point of taking them. `GODEBUG=tlsrsakex=1` or `tls3des=1` in the node's environment would
put the excluded suites back without a code change, so check the environment your supervisor hands
the process.

**`email` is not optional, and the reason is not the obvious one.** It is the address the CA warns
about expiry at, which is this alarm's out-of-band half — but it is *refused* rather than merely
recommended because of what certmagic does without one: with no contact and no account in storage,
its synchronous obtain prompts for an address on **stdin**, and under a supervisor stdin is closed,
so the prompt reads end-of-file and certmagic carries on with an account that has **no contact at
all**, and the CA has nowhere to send the expiry warning.

**Storage is not optional under `acme`, and the reason is a rate limit.** `tls.storage` is where the
ACME account key and the issued certificate persist. A node without it writes both under whatever
directory the process started in, finds neither on the next deploy, and **orders a new certificate**
— so the symptom is not a failed start, it is a CA that stops answering weeks later. A restart of a
node with storage places **no order**: the certificate is read from disk, and orders are what a rate
limit counts.

**The ACME fields, and the two that are only sometimes needed.** A node that obtains its own
certificate writes four:

```cue
listeners: public: {
    host: "0.0.0.0"
    port: 443
    tls: {
        mode:    "acme"
        domains: ["origin.example.com"]
        email:   "ops@example.com"
        storage: "/var/lib/fluxpackr/acme"
    }
}
```

`domains` must be resolvable to this node and the challenge is HTTP-01 only, so the CA dials port 80;
if something in front forwards 80 to a port an unprivileged process can take, name that port in
`challengePort`. `challenge` accepts only `"http-01"` and changes nothing: it records the one
challenge the node answers, and TLS-ALPN is switched off whatever it says. `directory` points the
node at a different ACME directory — a staging endpoint while you work out a rate-limit budget, or a
private CA. A private CA whose root no public root signs also needs `trustedRoots`: an absolute path
to a PEM bundle the node trusts when it talks to `directory`, and for nothing else. Unset is the
platform's trust store. `storage` must be absolute, for the reason above.

**A control listener with no `tls` block still assumes a trusted management network, or a
TLS-terminating proxy in front of it.** That is a deployment requirement, not a nice-to-have:
binding `:8080` to an interface reachable from anywhere untrusted exposes the token and the
effective configuration to anyone on the path. Bind it to a management interface —
`listeners.control.host` takes one — put a terminating proxy in front and let the node bind
loopback, or give the listener its own `tls` block.

### A24 certificate close to expiry

```promql
fluxpackr_tls_certificate_expiry_seconds - time() < 7 * 86400
```

`for: 1h`, severity **page**.

**Why this number.** It is the gap between "renewal should have happened by now" and "the handshake
starts failing", and seven days is where that gap is widest for the certificate almost every
deployment has. certmagic begins renewing at a third of the lifetime remaining, which on a 90-day
certificate is 30 days out — so a certificate seven days from expiry is one whose renewal has been
failing for three weeks, and there is no reading of that which is not an incident. Firing earlier
would fire on the normal renewal window; firing later leaves no working day to fix it in.

**Change it if your certificates are short-lived.** The threshold is stated in absolute time because
this node does not export the issued lifetime, and a six-day certificate would sit permanently under
seven days. If you issue anything shorter than about three weeks, set this to a third of the
lifetime, which is the renewal window certmagic is actually working to. A `static` listener is the
other direction: a certificate the deployment renews out of band has no renewal window here at all,
and seven days is simply notice. The gauge is exported for every terminating listener, `static` and
`acme` alike, because a static certificate expires too, and the process that was supposed to replace
it is not this one — which is the case where nobody is watching.

**What to do.** Read `fluxpackr_tls_renewal_failures_total{listener}` first: it is the leading
indicator, and its value separates the two shapes of this incident. Non-zero and climbing means the
node is asking and the CA is refusing — check the HTTP-01 path, which is the CA dialling port 80 on
each of `tls.domains` and reaching this node's challenge port, and read certmagic's own lines in the
node's stderr for the CA's reason. Zero means nothing is even trying: on `acme` that is a node that
has not restarted since the certificate was issued and whose maintenance goroutine is gone, and on
`static` it is a deployment that stopped renewing. Either way the last resort is the same — obtain a
certificate out of band and restart the node with `mode: "static"` pointing at it, which costs one
drain and no CA round trip.

**What a rotation costs.** A restart of the node, as for any listener edit that only a restart
applies (`internal/config/restart.go`). What that costs every channel on the node, and why it is
accepted until Milestone HA, is the user guide's section 7, "TLS: three modes".

**What not to do.** Do not delete `tls.storage` to "start fresh". A node with an empty storage
directory asks the CA for a new certificate and a new account, which is the request most likely to
be the one the rate limit refuses, and it discards the certificate that is still valid for seven
more days.

Prometheus scrapes the control listener, so the scrape carries the token and inherits all of the
above.

---

## 11. SLOs

Three objectives, each with the window it is measured over and the error budget that follows from
it. All three are stated for a **single-node standalone deployment** — multi-node HA is Milestone
HA, and the availability number in particular is one a second node would change substantially. The
measurement window is **28 days, rolling**, for all three: four whole weeks, so a weekly maintenance
pattern contributes the same number of events to every evaluation of the window — a calendar month
does not have that property, and an SLO whose value depends on which month it is measured in is an
SLO nobody trusts.

### SLO 1 — channel availability

**A channel is available at an evaluation instant if every declared track's worst freshness over the
preceding five minutes stayed under 12 s** — the same 6·`d` bound [A5](#a5-a-track-stopped-producing)
pages on. Slate counts as available: the manifest advances, the player does not stall, and the
audience is being served, and an outage upstream is not this node failing. Rules evaluate once a
minute, so 28 days is 40,320 evaluations. Measured from the recording rule in `deploy/alerts.yaml`:

```promql
channel:fluxpackr_available:min5m
  = min by (channel) (max_over_time(fluxpackr_segment_freshness_seconds[5m]) < bool 12)
```

| | |
|---|---|
| **Target** | 99.9 % of evaluations over 28 days |
| **Window** | 28 days, rolling |
| **Error budget** | 40 minutes 19 seconds — 40 bad evaluations out of 40,320 |

**Why 99.9 % and not 99.99 %.** Broadcast playout contracts are routinely written at four nines
(≈52 minutes a year). This node cannot honestly promise that on one node, and the reason is
arithmetic rather than modesty: there is no second node. A rolling deploy on a standalone node costs
the drain plus process start. Budget the drain at its deadline (`listeners.drainTimeout`, 30 s by
default) rather than at what it usually takes — the drain itself is milliseconds when nothing is in
flight and is bounded by the slowest delivery response still going out — so roughly 45 seconds of
budget per deploy at the pessimistic end. Forty minutes affords about **53 deploys in 28 days**,
which is a real release cadence with room left for one genuine incident. At four nines the same
budget would be four minutes and a single deploy would spend a tenth of it. Promise 99.99 % when
Milestone HA lands a second node and a deploy costs nothing.

### SLO 2 — segment-availability latency

**How long after a segment's nominal end on the wall-clock grid the origin will answer 200 for it.**
It reads the same series SLO 1 does, at a tighter bar, and the pair is deliberate: 12 s asks *is this
channel producing at all*, 4 s asks *is it producing on time*. A channel can miss this objective for
a week without missing the one above it — a late origin and a dead one are different incidents with
different responses.

| | |
|---|---|
| **Target** | 99 % of five-minute windows with `max_over_time(freshness) ≤ 4 s` (2·`d`) |
| **Window** | 28 days, rolling |
| **Error budget** | 1 % of windows — 80 bad five-minute windows out of 8,064 |

**Why 2·`d` is the outer bound.** It is not a number chosen for the SLO. `timing.DeadlineGraceSegments`
gives a position two segment durations of grace before the deadline backstop rules it missing, and
that same constant is what stops a gap ever being advertised over bytes the origin serves. So a
position not readable at 2·`d` is, by the product's own definition, late — the SLO adopts the
product's threshold rather than inventing a competing one.

**Why 99 % and not more, and the honest caveat about the instrument.** `fluxpackr_segment_freshness_seconds`
is a gauge read at scrape time, and a 15 s scrape samples a 2 s sawtooth roughly every seventh cycle.
`max_over_time` over a five-minute window sees about twenty samples of it, which **underestimates the
true maximum**: this SLI cannot see a single late segment, only a stretch of them. It is the right
instrument for "is this channel late" and the wrong one for "was that one segment late". A stricter
definition — time from a segment's nominal end to the moment it is first readable — needs a series
that does not exist.

### SLO 3 — time to recover to slate

**From the last real media unit on a track to the first published filler segment standing in for
it.** This is the objective that says how quickly a dead input stops being a dead channel.

| | |
|---|---|
| **Target** | 99 % of filler spans open within 6 s (3·`d`) |
| **Window** | 28 days, rolling |
| **Error budget** | 1 % of spans |

**Why 3·`d`.** The machine's own arithmetic is `lossTimeout` (2·`d`) plus up to one detector tick,
and the detector polls twice a segment, so the worst case is 2.5·`d` = 5 s. Three segment durations
leaves half a segment of headroom over that worst case, and is still well inside a player's buffer.

**What this SLO does not mean.** It is about how fast the *signal* recovers, not about whether
anything was lost. Nothing is: the fill backfills from where the media stopped rather than from the
tick that noticed, so the timeline span is dated at the loss instant, and at the derived loss
timeout the published output contains no hole at all. A breach of this SLO is a slow detector, not a
gap.

**How it is measured, and this is a real limitation.** Not from Prometheus. `channel_state` reaching
`FILLER` is a scrape-quantised edge and the objective is finer than the scrape interval. The
measurement is the timeline: `filler.opened` carries a grid-boundary instant, the last real unit is
recoverable from the preceding `segments_produced` cadence, and the difference is the number. **This
objective cannot be turned into an alerting rule from the metric surface**, which is why no rule
above claims to protect it. [A1](#a1-channel-wholly-on-filler) protects the outcome — a channel that
did not recover to slate reads `DEGRADED` and trips [A5](#a5-a-track-stopped-producing) — but not the
latency.

---

## 12. Deploying the rules

```bash
promtool check rules deploy/alerts.yaml     # syntax and PromQL, offline
```

`make check` runs two gates over this file. The tests in `internal/monitor/alerts_test.go` are
about names and quotes: every series a rule reads is exported, every rule reaches its section here,
and that section quotes the rule's expression, `for:` and severity as written (#800; the format is
in the preamble). `make alerts-test` is about arithmetic: it runs
`promtool test rules deploy/alerts_test.yaml`, which evaluates the rules over synthetic series and
fails when a rule fires where a case says it must not, or stays silent where a case says it must
fire. A change to a rule's expression, threshold or `for:` owes a case there that goes red without
it. The promtool it runs is built from the Prometheus module the Makefile pins, once per user rather
than per clone, so the gate still needs nothing beside the Go toolchain; the Makefile's comment on
the target says where the binary lives and why.

Point Prometheus at the control listener, and remember that the scrape carries the bearer token:

```yaml
scrape_configs:
  - job_name: fluxpackr          # the job label A0 matches on
    scrape_interval: 15s
    authorization:
      credentials_file: /etc/fluxpackr/control-token
    static_configs:
      - targets: ["fluxpackr-1.internal:8080"]
```

The `job_name` matters to exactly one rule: [A0](#a0-node-not-scraped) matches `up{job="fluxpackr"}`.
Change it and change that rule. Eight more read `up` without naming the job, matching it to the
node's series on `instance` and `job` (section [1](#the-first-increment-trap)), so a relabelling
must leave those two labels the same on both.

---

## 13. Draining a node

A drain is what a rolling deploy does instead of a kill, and the user guide's section on restarting
a node is the deploy decision it belongs to. This section is the phases, what each one waits for,
and what an overrun costs. A drain is three phases inside one `listeners.drainTimeout`, and the
order is what makes it watchable rather than merely fast:

| Phase | What finishes | Log |
|---|---|---|
| 1 delivery | the segment responses already going out | `readiness failing; draining` opens the window |
| 2 channels | each channel finishes the position it is writing, then stops | `timeline event … interval.closed reason=channel-stopped` |
| 3 control | the control listener itself | `drained`, or `drain deadline expired` |

**Phase 2 waits, and it is meant to.** A channel is asked to finish the segment it has in flight
before it is cancelled (NFR-13), so the phase takes **up to one segment duration** — plus however
far the media is behind the wall clock, which on a live encoder is a fraction of a second. The phase
is however much of the position was left when the signal landed, and on a real deploy a signal
lands anywhere in one, so two deploys that timed their drains are not comparing the same quantity,
and neither is a fault. Channels wait in parallel, so a node with fifty of them takes no longer than
a node with one. If the media was a whole segment or more behind the wall clock when the boundary
completed, the closing run records one `segments.missing` row per track for the grid cell the clock
had already moved into; on an encoder that keeps up it records none, and the restart that resumes
marks the seconds it was down as a gap of its own either way (the user guide's section on
restarting a node).

**SIGHUP is not SIGTERM here.** Only the node drain waits for a boundary. A config reapply stops the
channels it removes, and the ones it rebuilds ahead of a start, restart or reject, **at once**, with
the in-flight position concluded short: a rebuild is a new Configuration whose media is already
arriving, so waiting would delay it by up to a segment on a channel that is staying on air, and a
removed channel has nobody to finish the position for. So a rolling deploy ends its channels on
whole segments; an operator edit does not. A reapply stops its channels in parallel, each within the
whole `listeners.drainTimeout`, and a control-API edit keeps draining them if its client
disconnects before the answer.

**A step that says `did not finish stopping`.** A reapply's stop that runs out of
`listeners.drainTimeout` is marked on that channel's step of the plan: `"unfinished": "did not
finish stopping"` in the control-API answer, `news=stop(did not finish stopping)` in the audit
line's `plan`, and `did_not_finish_stopping=news` on the `channels reconciled` line a SIGHUP logs,
after a WARN `channel did not finish draining`. It means a stage of the old pipeline could not hear
the stop, and the usual reason is a write blocked on the spill volume (a network disk, a stalled or
full `segdir`): check that volume (`dmesg`, `iostat`) before anything else. The edit was applied,
and a restarted channel's replacement starts only once the old pipeline has ended, or one more
`drainTimeout` later; only a stop stuck past both can still start the new Period before positions
the old one listed (#971, until Milestone HA). The node keeps the old one on its books until it ends, then logs `channel finished stopping after its reapply had moved on`; a
removed channel leaves `/readyz` and the scrape only then. A drain that begins first waits for it
inside the same `drainTimeout` and, if it is still stuck, names it in `drain deadline expired
phase=channels` and leaves the open packs unsealed (#771). The control routes keep the connection
open past the reconcile, so this answer arrives even at `writeTimeout` = `drainTimeout`.

**Change `segmentDuration` in a maintenance window.** The reapply applies it like any channel edit,
but for an HLS client it is a stream restart: the media sequence jumps and the playlist restarts at
one segment. A change of the rounded figure, in either direction, also changes
`EXT-X-TARGETDURATION`. Expect HLS players to stall or reload at the
handover; DASH carries on in a new Period, and `manifest.mpd` implies the gap before the handover
by `$Number$` and answers it 404, on which dash.js 4.7.4 can stall (a player limit, #788): give
dash.js `timeline.mpd`. What each document does, and why, is the user guide's section 5 (#538).

**Raise `hlsWindow` in a maintenance window.** A reload applies it with no restart, but a raise makes
the HLS media and I-frame playlists list up to (new − old) ÷ `segmentDuration` older segments at
once, as many as the store still holds (the new value counts as at most `window`), and
`EXT-X-MEDIA-SEQUENCE` moves back by as many. RFC 8216 §6.2.2 does not allow that, and a player may
stall or reload (#1161). Lowering it is safe. What the row says is the user guide's `hlsWindow` row.

**Size `drainTimeout` for the seal, not only for the exit.** Phase 2 is only longer than a segment
duration when a channel cannot reach a boundary: a track whose input has died is concluded by the
deadline backstop instead, up to three segment durations after the position began, and
`drainTimeout` is the only bound the stop has. A deadline shorter than a segment duration gets the
old behaviour back — the position is cancelled mid-write and concluded short — and the node still
exits on time. What it does not get back is the seal: a channels phase that overruns skips
`sealOpenPacks` altogether, so this run's open packs stay footerless, the next start's sweep reclaims
them, and the last partition's positions come back as gaps inside the window the resumed run
advertises — still counted in the depth, no longer served. A drain too short for phase 2 is closer
to a kill than to a drain. The schema default is 30 s against segment durations of a few seconds,
so the default has room.

**The control listener is drained last, and that is a promise you can use.** `/readyz`, `/metrics`
and `/api/streams` keep answering through phases 1 and 2, so a draining node can be *polled* rather
than inferred from its disappearance. Readiness is still *advice to a load balancer* rather than
something to watch a deploy by.

**The deadline starts at the signal, and nothing else gets one of its own.** Readiness fails the
moment SIGTERM arrives, even while a SIGHUP reapply is still converging, and a reconcile still
running then (a reapply's or a control-API edit's) is cut at the same `listeners.drainTimeout`
rather than at a fresh one (#577). So a pod's termination grace period sized at `drainTimeout`
plus a few seconds holds whatever the node was doing when it was told to stop.

**A draining node takes no configuration change.** Every mutating control route, and the page's
forms, answers `503` with a refusal naming the drain, and the audit line records it; the dry run
(`POST /api/config/validate`) still answers, because it changes nothing. An edit that was already
in flight when the signal landed finishes first: phase 2 stops the channels only once it has, so it
stops what that edit installed rather than having the edit start them again behind it (#573). The
wait comes out of the same deadline, and a wait that spends it is reported as `phase=channels`.
A SIGHUP is refused the same way, including one that was waiting behind that edit and one that
arrives during the drain: the node logs `reload refused: this node is draining` and applies nothing
(#606, #772). Send the edit to the node that replaces this one.

**A signal sent while the node starts is held until it can act on it** (#772). A SIGHUP is the
first reapply once the node is up, so it re-reads the file. A SIGTERM or SIGINT fails readiness at
once, so the node never answers ready, and ends the start. One that arrives before the `segdir`
reclaim has finished (the last step before anything binds) waits for the reclaim, for at most
`drainTimeout` from when that wait sees the signal, then logs `the start was interrupted before anything was serving` and exits zero;
a reclaim that outlasts `drainTimeout` is left behind with a `WARN`, and the next start reclaims
again. One that arrives later starts no channel that has not started yet, logs
`the start was interrupted; draining what it had started`, and drains as above. Signals are taken from the moment `serve` starts. A signal sent in the process's
first ~10 ms (exec, the Go runtime's start and package initialization, before `serve` runs) still
ends it, as it would any Go program: measured on a Mac, every signal sent 8 ms or less after exec
killed the process (#870).

**When the deadline expires, read the phase.** The overrun is a `WARN`, not a failure — the process
still exits zero, because a busy shutdown that exited non-zero would look like a crash to every
supervisor — and it names which of the three spent the deadline:

```text
level=WARN msg="drain deadline expired" phase=control error="…" deadline=6s elapsed=6.001s
```

- `phase=delivery` — a client is reading a segment response very slowly, or not at all, and the
  public listener's `writeTimeout` defaults to `0s` on purpose: LL delivery holds a response open
  by design, so nothing cuts a stalled reader off before the deadline does. Raising `drainTimeout`
  buys that reader more time and the deploy less; it is a trade, not a fix.
- `phase=channels` — a channel did not finish the position it was writing inside the deadline. The
  usual cause is a track whose input died during the drain, which waits on the deadline backstop
  rather than on media; check [A13](#a13-restart-storm) and [A14](#a14-channel-given-up) on the node
  that is going away, and compare `drainTimeout` against the channel's segment duration. Nothing is
  lost by the overrun itself. Expect the log to end mid-teardown, though — fewer `segment.concealed`
  rows than tracks and no `interval.closed` line for that channel is what a too-short deadline looks
  like, not a second fault.
- `phase=control` — an operator's own client is mid-request against the control listener, most
  often a stalled `PUT /api/config`. Harmless, and the shortest thing to fix.

Without the phase the only available reading is "raise `drainTimeout`", and in two of the three
cases that is the wrong move.
