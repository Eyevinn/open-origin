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

This document is about the packager-health SLIs (MON-11), not about HTTP request metrics. Request
histograms stay green while a channel is silently dead; that is the whole reason MON-11 exists, and
it is why almost nothing below is a request rate.

---

## 1. Read this before you write a threshold

Four facts change what these series mean. Three of them will produce a rule that is silently wrong.

### The missed-deadline trap

**M2's first half changed what `fluxpackr_segments_missed_deadline_total` means, and the change
inverts the rule most people write first.**

Before GEN-4 the counter was the packager's own admission that a position had gone unwritten. Since
GEN-4 it counts only the positions **the filler could not cover**: an unfillable codec, a refused
generator, or a position older than the fill's backfill bound. On a fillable channel the fill runs
before the deadline backstop on the same tick — that ordering is the no-hole property, not an
accident — so the position is written before the backstop can give up on it.

The consequence is stark, and it is the single most important sentence in this document:

> **A rule that alerts on `fluxpackr_segments_missed_deadline_total` alone sees the first position
> of an outage on an AVC/AAC channel and nothing after it.** The counter moves by one per track when
> the input goes — the position the loss landed in holds real media, and the deadline backstop
> completes it short — and then stays flat for as long as the loss lasts, because every later
> position the input did not deliver is filled with slate. A ten-second outage and a ten-hour one
> read the same.

This was measured, not deduced. M2's verification record has it at three runs of three, and it turned
an M1 regression test red on the way (`docs/internal/m2-verification.md`, "PKG-5's missed-deadline SLI
no longer moves on an ordinary outage"); the input-loss verification of 2026-09-15 saw the
one-per-track step in seven outages of seven at the schema's defaults.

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
when it moves.
Two entirely legitimate reasons for it to move are listed there, so read that section before filing
an issue against a channel that has it.

### The eviction trap

`fluxpackr_partition_evictions_total` climbs **continuously and harmlessly** on any node with a
spill tier configured. It counts segments the janitor dropped from the RAM ring by evicting a whole
partition, and with a disk tier underneath the ring only ever holds the hot tail — so the counter
advances on every partition roll, twice a minute at the default 2 s grid, while every one of those
segments stays served from disk.

Alerting on it is a false-positive generator that fires on healthy nodes and never stops.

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
whenever the counter comes back no lower than it was: a reset is only an increase to `increase()`
when the value falls (#391).

The same holds for a request counter whose children are created by their first request: the
control listener's `fluxpackr_control_requests_total{code}` has no `500` child until the first
request answered 500 (`observe`, `internal/monitor/prometheus.go`), so the first 500 of a process
appears at 1 (#404).

[A6](#a6-unfillable-deadline-misses), [A7](#a7-spans-the-archive-refused),
[A8](#a8-implausible-timestamps), [A11](#a11-spill-tier-refusing-packs),
[A19](#a19-format-churn), [A21](#a21-control-listener-errors), [A22](#a22-thumbnail-decoder-panic)
and [A26](#a26-media-this-node-could-not-anchor) each carry a second reading of their counter for
this, over the rule's own window `w` (#391, #397, #404):

```promql
x > 0
and count_over_time(x[w]) < on (instance, job) group_left sum_over_time(up[w])
```

The counter's own value, on a series the window saw fewer times than it saw the node answer a
scrape. A node that answered without the series had not counted anything yet, so everything the
series holds now was counted inside the window, and its value is the window's count. Why this and
not the obvious `x unless x offset w`:

- **A failed scrape is not a new series.** A scrape the node did not answer drops the series and
  writes a staleness marker, so `x offset w` finds nothing for one scrape interval, ten minutes on,
  and every track whose counter was ever non-zero reads as new. `up` is 0 on that scrape, so
  `sum_over_time(up[w])` loses the same sample `count_over_time(x[w])` does. A Prometheus that was
  not scraping at all writes neither.
- **A restart hands over without a gap.** After a restart the pre-restart samples are still in the
  window, and `increase()` counts the reset only until they leave it. The instant `x offset w`
  crosses the restart one staleness marker later than the window's range does, so an evaluation in
  that one scrape interval sees neither reading and the alert resolves and fires again. The
  restarted node's scrapes that did not carry the series are in the window from the start, so this
  arm is already true when the pre-restart samples leave.

What it does not see, stated rather than hidden: a first event that is in **every** successful
scrape of the window, which means one that landed before the node's first scrape after it started.
That needs a start and an event inside one scrape interval; after a restart it still fires through
`increase()` whenever the counter comes back lower than it was. The arm matches on `instance` and `job`, which a scrape target always
carries; a deployment that drops or rewrites either on the node's series and not on `up` disarms it
without an error.

The arm reads the counter's own value, an integer, and not an extrapolated one, so where a rule's
threshold is "more than N" its arm and its `increase()` reading are both spelled `>= N+1` (A8's
section says why the `increase()` reading must be, #403). [A20](#a20-delivery-server-errors) has the
same absent-until-first children and deliberately no arm: its section says why.

### What the numbers below assume

Every `for:` duration and every absolute threshold in this document is written against:

| Assumption | Value | Where it comes from |
|---|---|---|
| Scrape interval | 15 s | deployment convention; nothing in the product depends on it |
| Rule evaluation interval | 1 m | deployment convention |
| Segment duration `d` | 2 s | `channel.segmentDuration`, schema default |
| Loss timeout | 4 s = 2·`d` | `filler.lossTimeout`, derived from the grid |
| Hysteresis | 5 s | `filler.hysteresis`, schema default |
| Live window | 60 s | `channel.window`, schema default |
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
is `2·d` longer than every other transport's and it is the floor a shorter `lossTimeout` cannot get
under (`docs/user-guide.md` 6.1). It applies only to an encoder that wedges with its connection
open; one that disconnects opens filler on the report, in tens of milliseconds. What 2 m excludes is the next tier up — an
encoder restart, a contribution-path failover, an operator bouncing a mux — which resolve in tens of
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

**How much of the night was slate.** Every switchover writes `filler.opened` and `filler.closed`
rows carrying the `configID` and a grid-boundary instant, so that question is answerable from the
timeline rather than from this gauge's history. A pair whose two instants are equal is a span that
held no position: the channel read FILLER, but the feed came back inside the position its old run
was still writing, so no slate went out (#279). Its `filler.opened` is dated up to a segment
*after* the log line, not before it. With no timeline adapter attached the node's log is
that record:

```sh
grep 'msg="timeline event"' node.log | grep -E 'type=(filler\.|segment\.concealed)'
```

Each line carries `at=`, the grid boundary the row is about, beside the log's own timestamp, which is
when the channel decided; for a filler span the two are up to a loss timeout apart, because the fill
backdates the span to where the media stopped. A `segment.concealed` row beside them is a different
event — one damaged position on a channel whose input was live (`docs/user-guide.md` 6.7) — and a
lone one on the audio track at a `configuration.opened` is a third thing again: the retired encode's
last frames, dropped rather than published seconds from where they belong (`docs/user-guide.md`
section 7, "Resolution change"; mechanism in `docs/developer-guide.md` §8.12). None of the three is
an alert on its own.

The detector's own edge is late by up to half a segment: `channel_state` was measured reaching
FILLER at 4.09, 4.22, 4.24, 4.31 and 5.03 s against a 2·`d` of 4 s, because the deadline check is
polled twice a segment. **Nothing is lost by it** — the fill backfills from where the media stopped
rather than from the tick that noticed — so the lateness is in the metric's edge, not in the output.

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
window takes to age out entirely. It is not faster than that, and it could not usefully be: below
6·`d` the rule starts reading the scrape's own phase.

**What it means, and this is the part that matters.** On a fillable channel the generator writes the
position whether or not the input is there. So freshness climbing does **not** mean the encoder
died — A1 is that alarm. It means the *packager* stopped: the fill did not run, or the store refused
the write, or the channel's stage chain is wedged. **This is the rule that fires when filler itself
is broken**, and it is the only one that does.

**What to do.** This is a node fault, not an upstream one. Check `/api/streams` for the channel's
lifecycle, check for a restart storm ([A13](#a13-restart-storm)), and check whether the channel's
codec is fillable at all. AVC, HEVC, AAC, AC-3 and E-AC-3 all have an in-process generator; **AV1
does not**, and neither does an HEVC channel whose encoder left weighted prediction on (#111) — on
those this rule and [A6](#a6-unfillable-deadline-misses) fire together on an ordinary outage and mean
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
have not. Since GEN-4 every unit of this counter but one per outage is a position the fill could not
cover, which means a position advertised `EXT-X-GAP` in HLS and absent from the DASH timeline,
answering 404 to any player that asks for it anyway. The exception is the position an outage lands
in: it holds real media, the backstop completes it short and counts it, and nothing marks it. It
comes once per track per outage, whole or partial, within a segment of the fill's first position on
that track. Until #386 this rule tolerated nothing, so it opened a ticket on every ordinary outage.

So the rule forgives exactly that: one miss on a track whose fill *began* inside the same ten
minutes. `increase(fluxpackr_segments_filled_total[10m]) > 0` says the generator wrote for the track
in the window, and the `offset 10m` clause says it was not already writing in the minute before the
window opened. That clause is what ties the forgiveness to the transit rather than to the whole
fill. The minute is four scrapes at 15 s; a deployment that scrapes less often than every 30 s must
widen it.

**Why that cannot hide a second miss.** Three readings fire, and between them they cover every miss
but the landed one:

- *Two misses on a track inside one window*, whatever the fill is doing. `increase()` extrapolates
  to the window's edges but never reads below the number of steps it saw, so one step reads a little
  above 1 (1.03 over a full window at a 15 s scrape) and two read at least 2. That is why the line
  is `>= 2` and not `> 1`: `> 1` fires on every ordinary outage, which is the false positive this
  rule was changed to end. A second miss in the same outage is this reading for as long as the
  landed one is in the window.
- *One miss with no fill beside it*: a flap shorter than the loss timeout, a hole on a live
  channel, every miss on a channel nothing can fill.
- *One miss beside a fill that did not begin in the window*: twenty minutes into an hour's outage,
  or a few minutes after one ended. A fill that is already running is not a transit, so the miss
  beside it is not a landed position.

A fill that begins in the window has its own landed step beside it, so a stray miss in that window
makes two and fires on the first reading. The one slack is the window's opening edge: when the
landed step and the fill's first position fall either side of it, a stray miss can stand beside the
fill alone for one evaluation, and it stays in the window for ten.

**What it does not forgive.** A track that goes down again within about ten minutes of its last fill
ending fires: either both landed steps are in the window, or the earlier fill was still running when
the window opened. That is a false positive the rule accepts rather than a hole it hides: telling a
second landed step from a stray miss would need a count of transits per track in the window, and
no series this node exports gives one.

**The first miss after a start or a restart.** Both counters are absent until their first
increment, so each is read twice: as `increase()`, and from its first appearance by the arm
section [1](#the-first-increment-trap) argues, whose value is the window's count. Everything above
then holds as written with "the count" for `increase()`: two misses on a fresh counter fire, one
fires unless the fill began beside it, and a fill whose counter first appeared inside the window
began there, which is what forgives the landed step of the first outage a node has. That last one
matters because such a fill is often short enough to write all its positions between two scrapes,
and its counter then appears once and never moves, which `increase()` reads as no fill at all.
Until #391 the first miss on a track was invisible to this rule and to the one it replaced.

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
   counter, this rule is the outage alarm and A1 is not. Two channels reach it, and a third no
   longer does; they need different answers:

   - **A channel whose `segmentDuration` is not a whole number of frames**, which at the
     1001-denominator rates is not the same as a whole number of seconds: a 30000/1001 frame is 8008
     of the grid's 240000 units and a 2 s segment is 480000, so 29.97 fps on the default grid is
     59.94 frames and has no frame position to fill. **Since #189 this one does not reach this
     counter at all**, because it never opens a Configuration to fill: a document that declares its
     `frameRate` is refused at load before the node runs, and a channel that discovers the rate from
     the stream warns `timing: the frame rate the stream states needs a segment duration this
     channel does not have, so no grid is built and the rate is not adopted` — the arithmetic and
     the duration to type instead are on that line under `refused=` — and then stops with `timing:
     held N units after refusing the grid the stream's frame rate names`, having never gone on air.
     So a channel that stops without ever reaching LIVE is worth checking against its
     `segmentDuration` first. This is a change to the channel's document (`"2.002s"`, `"4.004s"`,
     `"6.006s"` at those rates) and it is the one of the three that costs no encoder change. See
     `docs/user-guide.md` section 5.
   - **AV1**, which has no generator and is not getting one in this build: `hiav1` is unpublished
     (re-verified 2026-09-09), AV1 slate (GEN-9) was deferred past M3 and the ffmpeg subprocess
     that was to stand in for it was deferred with it. Nothing to do at the node;
     `docs/internal/reuse-risks.md` R-2 holds the decision.
   - **An HEVC channel whose encoder left weighted prediction on.** hi265 v0.5.0 writes no
     `pred_weight_table`, so it codes no P-skip against such a picture parameter set (#111) and
     the whole video track is unfillable — while an HEVC channel from an encoder configured
     `weightp=0` fills exactly as an AVC one does. Like the grid above it is fixable, but at
     the encoder rather than at the node. x265 turns weighted prediction on
     from the `veryfast` preset upward, so ffmpeg's own default `medium` has it set and only
     `ultrafast` escapes — an HEVC channel that has never
     been filled is far more likely to be this than a fault. See `docs/user-guide.md` section 6.5.
2. **`filler.lossTimeout` was written down above 2·`d`.** The deadline backstop rules a position
   missing once the clock is two positions past it, and the fill will not write below what the
   backstop has already judged. A longer timeout hands the positions in between to the backstop
   first: about `(lossTimeout − 2·d)/d` more per track per outage beside the landed one. The
   series' own help text gives three to four per track per outage in all at `lossTimeout: "10s"` on
   a 2 s grid. `TestAGapIsNeverTakenBackAtAnyLossTimeout` logs how many positions it saw marked there
   and does not assert the number. If your channel has a written-down timeout, expect a burst per
   outage and raise the rule's `2` to one more than the burst, or return the timeout to its derived
   default.

**What to do otherwise.** On an AVC/AAC channel at the derived timeout, and outside the two outages
close together above, a firing is a defect: a second miss in one outage, or a miss with no transit
beside it.
Capture the channel, the track, and the ten-minute window, and file it — the guarantee it falsifies
is that a fillable channel produces no holes.

### A7 spans the archive refused

```promql
increase(fluxpackr_segments_refused_total[15m]) > 0
or
fluxpackr_segments_refused_total > 0
and count_over_time(fluxpackr_segments_refused_total[15m])
  < on (instance, job) group_left sum_over_time(up[15m])
```

No `for:`, **ticket**.

The second reading is the counter's first appearance, which `increase()` cannot see: section
[1](#the-first-increment-trap) argues it (#391).

**Why zero tolerance.** The archive refused a span because the unit that opened it contradicted what
the storage key already held — a regressed segment number, or a rewrite of completed bytes with
different ones. That is corruption upstream, and it is not something a healthy input does at any
rate. The channel drops the span and keeps running (ING-12 forbids hostile input from restarting a
channel), so this counter and its log line are the only evidence the span existed. The line is
repeated at most once a minute per track while refusals continue, carrying `sinceLast` and `total`,
so the log states the scale the counter shows rather than announcing the first refusal and no other.

**What it is not, since #79.** A healthy feed returning from a filler span. Until 2026-09-07 every
recovery refused one or two positions per track — the fill had already written the position the feed
came back into — so an always-on channel ticketed here once per outage with no upstream cause and
nothing to do. A position the fill wrote is now the fill's and the returning media for it is dropped
(user guide, section 6.1), so a count here means what the paragraph above says.

**What it is not either: damage on the wire.** A datagram that is not a whole number of transport
packets, a sync byte that is not `0x47`, a PSI section whose CRC does not match, a payload the
demuxer cannot read — everything the committed corruption plan (`hack/tsfeed/corruption-plan.txt`)
does to bytes except its `pts` phase — is dropped at the ingest→demux edge before anything
downstream sees a unit, and counted on `fluxpackr_dropped_units_total{edge="ingest-demux"}`, which
[A10](#a10-sustained-ingest-loss) reads. Measured on 2026-09-21: the plan's eight wire-shaped phases
moved that series by 1759 and this one not at all, over UDP and through an SRT relay alike (#223).
This counter is the **store** refusing a span, and the store is the last line, not the first. A
timestamp damaged inside a well-formed PES header — the plan's `pts` phase, or an encoder's own
fault — passes the demuxer, and is then refused by the timing stage's plausibility clamp if it
stepped far ([A8](#a8-implausible-timestamps)) or by the packager's settled-position guard if it
stepped back a few seconds: `packager: refusing a unit for a position already settled`, a WARN and
no counter, because the same guard refuses a retired encoder's trailing audio at a resolution change
(#186) and a counter there would ticket here on healthy operation. What reaches this counter is a
unit for the position the packager has *open* whose bytes the store already holds — under the plan,
only when the deadline backstop's re-arm admits a stepped-back unit — three runs in seven. So during an
input fault read A10 first and A8 second; a flat A7 while those climb is the layering doing its job,
not corruption going uncounted.

**One cause that is not corruption: a CMAF-Ingest encoder delivering too late for its own `tfdt`.**
On `anchorSource: "cmaf-ingest-tfdt"` a position is the fragment's `tfdt` over `d`, so the encoder's
delivery delay is not absorbed by the anchor. An encoder whose fragments arrive more than 2·`d` after
their `tfdt` has every audio position closed short at the packager's deadline. The real frames for
that position then arrive and are refused here. This counter climbs on the audio tracks for as long
as the encoder runs, and every video position gets a `missing` row. The door names it once per input:
`a cmaf-ingest fragment arrived further behind the wall clock than this channel's anchor allows`,
with `lagMs` and `boundMs` (#346). The fix is on the encoder, either its clock or its lookahead;
nothing on this node changes the bound.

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

No `for:`, **ticket**.

The second reading is the counter's first appearance, which `increase()` cannot see: section
[1](#the-first-increment-trap) argues it (#391).

**Why 10 and not 0**, when A7 next to it is zero-tolerance. The plausibility clamp is a hostile-input
guard and it is *supposed* to fire on corrupt packets — refusing one unit and letting the channel
run is the clamp working, not the channel failing. What is not ordinary is a *run* of them, and a
run is what the counter shows: when the timing stage refuses a corroborated run it counts every unit
in it, so a real event — one ladder leg whose encoder restarted alone, its units mapping onto grid
positions this Configuration has already written — is tens of units, not one. Ten in fifteen minutes
sits above the single-packet noise floor and below anything that could be called a run, and the rule
fires on more than ten: on the eleventh.

**Why "more than ten" is spelled `>= 11` (#403).** `increase()` takes the rise between the samples
inside its window and scales it out to the window's edges: its range is open at the start, so the
first sample is up to a scrape interval inside it, and the rise is multiplied by the span to the
edges over the span the samples cover (`extrapolatedRate`, `promql/functions.go` in the pinned
Prometheus). That factor is never below 1. So exactly ten units read as a little over ten — 10.17
on a 15 s scrape — and `> 10` fired on them, while eleven always read 11 or more. At `>= 11` a
counter the window saw for most of its length reads ten as at most 10.34 (the two gaps at the ends,
30 s in 15 m), and stays silent. Why not `> 10.5`, halfway between: it guards a downward error
`increase()` cannot make and gives up half the upward room. Where the room is used is a Prometheus
whose samples cover only the end of the window, one that has just restarted or a new replica: it
extrapolates half a scrape interval towards a window start its samples do not reach, so exactly
ten seen in its first ninety seconds read 10.83, which `> 10.5` fires on and `>= 11` does not
(`deploy/alerts_test.yaml` A8 6). A stated limit: while a Prometheus has under about four minutes
of a node's samples, exactly ten can still read 11 or more and fire (11.02 with 3 m 44 s of samples,
evaluated 14 s after the last scrape), and `> 10.5` would fire on ten for twice as long, to 7 m 14 s.
[A18](#a18-re-anchor-churn) and [A19](#a19-format-churn) are spelled the same way; their limits are
about two minutes and one.

**What it is not: damage on the wire.** As for [A7](#a7-spans-the-archive-refused): a packet the
demuxer cannot read never reaches the timing stage, so a lost sync byte, a torn datagram or a damaged
header is a unit on `fluxpackr_dropped_units_total{edge="ingest-demux"}` ([A10](#a10-sustained-ingest-loss))
and nothing here. This counter is the stage refusing a unit whose framing was intact and whose
timestamp was not. The committed plan's `pts` phase produces exactly that — 14 units a run, the same
14 in seven runs on 2026-09-21; its `bitflip` phase, whose flips land where they land, produced one
such unit on 2026-09-07 and none on 2026-09-21 under the same seed (#223) — which is why the plan
carries `pts` and this rule is not measured by `bitflip`. A timestamp that steps *back* by a few
seconds is not here either: it is inside the clamp's tolerance and is refused one layer down by the
packager's settled-position guard, as a WARN line with no counter (see A7 for why).

**What to do.** Identify the track. A single leg is the common shape, and it means that leg's encoder
restarted without the others; the leg produces nothing until it re-anchors, which shows as `DEGRADED`
and as a gap in that rendition's playlist.

**What it is not, since #233: a track whose own timeline moved.** That used to land here and it was
the wrong reading twice over — the timestamps were sound, and what refused them was this node. It
has its own counter now, [A26](#a26-media-this-node-could-not-anchor), and an audio track whose
timeline steps is repaired rather than counted at all. So a run on this series is what its name says:
timestamps that do not agree with when they arrived.

---

## 5. Edges, storage and supervision

### A9 units dropped below the merge

```promql
increase(fluxpackr_dropped_units_total{edge="demux-trunk"}[15m]) > 0
```

No `for:`, **page**.

**Why zero tolerance.** NFR-3 gives the two pipeline edges opposite policies, and this one's policy
is that dropping is forbidden: the demux-to-packager edge must block or switch to filler, never
discard. The series exists to make that assertion checkable. **A non-zero reading is a defect in
this node**, not a network fault and not an upstream problem, and the threshold is zero because the
promise is absolute.

**What to do.** File it, with the channel and the window. Then look at whether the consumer below
the merge is wedged — the drop is the symptom of something downstream not taking units.

### A10 sustained ingest loss

```promql
rate(fluxpackr_dropped_units_total{edge="ingest-demux"}[5m]) > 3
```

`for: 15m`, **ticket**.

**Why not zero, unlike A9.** This is the other edge, and its policy is the opposite one: a bounded
reorder window drops with gap accounting (ING-11), so a non-zero count on a lossy network is normal
operation. A zero-tolerance rule here would fire on every deployment with a real network under it.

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
   signal of trend rather than a measurement of loss.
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

### A11 spill tier refusing packs

```promql
increase(fluxpackr_spill_packs_refused_total[30m]) > 0
or
fluxpackr_spill_packs_refused_total > 0
and count_over_time(fluxpackr_spill_packs_refused_total[30m])
  < on (instance, job) group_left sum_over_time(up[30m])
```

No `for:`, **ticket**.

The second reading is the counter's first appearance, which `increase()` cannot see: section
[1](#the-first-increment-trap) argues it (#391).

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

**What this series is.** The janitor's own retention arithmetic, per channel: resident partitions
times the effective partition size, derived from `channel.window` and the grid's segment duration.
It is **at least** the configured window by construction — the rounding margin `residentPartitions`
banks, never less — so it states the depth the node is keeping *to*, not the depth it has managed to
keep.

**Why 60, and what a firing means.** 60 is `channel.window`'s schema default, and this rule is a
comparison against it. Since the series cannot read below the configured window, the only way it
goes under 60 is that the window itself is under 60: a reapply that shortened it, or a deployment
whose window was never a minute. **A deployment that changed `window` must change this number with
it** — the same limitation as A5's, and for the same reason: there is no series carrying a channel's
configured window. Read a firing as *the retention policy in force is shorter than the minute this
document assumes*, not as a measurement of history that went missing.

**What it does not watch.** Not the bytes: a tier that stops holding what the policy promises does
not move this gauge at all, because resident partitions go on being computed from `window` whether
or not a pack reached the volume. That is why [A11](#a11-spill-tier-refusing-packs) alerts on the
refusal counter — the degradation is visible there and nowhere else. And not the manifest:
`@timeShiftBufferDepth` is clamped on its own terms, to the retention floor while the oldest Period
is the Configuration in force and, since #39, to where the Configuration's own numbering begins.

**The gap after a restart, and which restarts still have one.** A restart that **resumes** its
namespace — `segdir` configured, declaration unchanged — now reads the committed positions off the
packs and hands its numbering over where they begin (#119), so the manifests advertise the window
the volume holds and this gauge and the documents agree within one partition roll, as they do on a
node that never restarted. A restart that **mints** — an edited declaration, a cleared `segdir`, or
no spill tier at all — inherits nothing: this gauge reads the full window as soon as a partition
rolls and stays quiet, while both manifests advertise only as far back as this Configuration has
run, climbing towards the configured window as it ages. That disagreement is legitimate and **no
rule in this document sees it**; the restart is the only clue — [A13](#a13-restart-storm), or the
process's own uptime — and the deployment that edited the declaration is the thing to correlate it
with.

**Why 15 m.** The gauge moves on the next partition roll rather than at the moment a `SIGHUP`
changes `window`, while the manifests re-render against the new window on their next refresh. So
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
`docs/developer-guide.md` §8.10 has why.

**What a storm does to the advertised window.** This is a *channel* restart and not a process one,
so the node is up throughout and the DVR window it advertises is unaffected — the window rebuilt
from the volume (#119) is a process-restart mechanism and has nothing to do here. What each channel
restart does cost is the seconds of content between the failure and the recovery, which arrive in
the window as a gap the manifests mark (`EXT-X-GAP`, a SegmentTimeline break) rather than as
positions that 404. A viewer seeking across a storm therefore skips, and does not stall.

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

**What to do.** Recovery is an operator act, by design: a permanently misconfigured channel and a
transiently failing one have to look different in every signal, and retry-forever makes them
identical. Fix the cause, then `SIGHUP` to re-admit.

### A15 readiness flapping

```promql
changes((max by (instance) (fluxpackr_channel_state{state="LIVE"}))[30m:1m]) > 4
```

No `for:`, **ticket**.

**What this expression is, and what it is not.** `/readyz` is an endpoint, not a series, so this is
the metric *shadow* of it: under the default `node` policy, readiness is the node having at least one
channel `LIVE` and inside `readiness.freshnessBound`, and `max by (instance)` over the live state is
the first half of that predicate. It is not a measurement of the endpoint. If your load balancer's
probe results are themselves scraped, those are the better signal and this is the fallback.

**Why `FILLER` is not in the selector.** A channel serving slate is on the grid and answering for its
positions, and it is still not a channel to send viewers to: a node all-on-filler with dead inputs
must not report ready (MON-14). Readiness reads `LIVE` only under `node` and `strict`. The one policy
that would put `FILLER` back in this selector is `freshness`, which reads the grid and not the state
— if that is what `readiness.policy` says on these nodes, add it back and drop the state term
entirely.

**The half this expression leaves out.** The bound catches a channel wedged in `LIVE` while producing
nothing, which the state alone cannot see. Alert on it directly rather than folding it in here:
`max by (instance, channel) (fluxpackr_segment_freshness_seconds) > 10` for a node on the built-in
10s bound — see [A5](#a5-a-track-stopped-producing), which is that rule at its own threshold.

**Why 4 in 30 m.** Each crossing moves the node in or out of the load balancer's pool and drains the
players on it, so the cost of a crossing is paid by the audience. The machine's own flap guard
already bounds transitions — M2's flap criterion is at most six for a 500 ms input toggle over 30 s,
and the measured results were 0 transitions on a healthy input and 2 on a filling one — so at the
node level, half an hour should contain zero or one crossing. Those counts are of `FILLER`. A flap
that loses a video position's head costs one `DEGRADED`, which *is* a crossing here: 0 or 1 per
12 s UDP flap, measured over 20 runs (#372). Before #372 it was 0–4, with `LIVE` in between. Five
is well past anything the guard explains.

**Why a dip shorter than a minute is not a crossing (#405).** The subquery reads the state once a
minute, at the minute marks, so a dip out of `LIVE` that begins and ends between two marks is not
seen, and that is the intent rather than an accident of the step. What a crossing costs is the
balancer taking the node out of its pool, and a balancer does that only after several failed probes
in a row — a Kubernetes readiness probe, at its defaults, after three failures ten seconds apart — so
a dip of under a minute is one the balancer's own probe will likely miss. `deploy/alerts_test.yaml`
A15 3 pins it: four minute-long crossings and one 30 s dip between two marks stay silent, and at
`[30m:15s]` the same series is six crossings and fires. A dip that spans a mark is counted however
short it is, so a sub-minute dip is sometimes counted, never always.

**What to do.** Find the channel whose production is intermittent. A node with one channel inherits
that channel's stability directly, which is worth knowing before concluding the node is at fault.

---

## 6. Timing and delivery

### A16 ingest clock skew

```promql
abs(fluxpackr_ingest_clock_skew_seconds) > 5     # for: 10m, ticket
abs(fluxpackr_ingest_clock_skew_seconds) > 30    # for: 2m,  page
```

**Where both numbers come from.** The timing stage's plausibility clamp refuses a unit whose PTS
implies a grid position more than **60 s** from its wall-clock arrival, and that constant carries its
own argument: ordinary encoder buffering, mux jitter and NTP-class clock skew all stay under a few
seconds in practice, so 60 s is two orders of magnitude past ordinary jitter. Both thresholds here
are derived from that one number rather than invented beside it.

- **5 s** is the first reading that is not explainable as ordinary jitter. `for: 10m` because a
  drifting clock drifts steadily and a momentary excursion is not drift — and since M3 that is a
  measured property rather than an argument from the word "drift". Two one-hour lanes at ±50 ppm,
  the magnitude the criterion names, moved this gauge by **0.0971 s** and **0.2017 s** respectively
  (`make drift-soak`, m3-contribution #160). At that slope a real clock needs **25 to 50 hours** to
  walk the gauge to 5 s, so `for: 10m` spends under a thousandth of the warning it is given. The
  other end of the bracket is what a *momentary* excursion of this gauge can be worth, and that is
  small: the gauge is the arrival stamp of one variable-size access unit, measured at **58 ms peak to
  peak** on a 1.5 Mbit/s feed (#182), two orders of magnitude inside the threshold. What can put it
  past 5 s briefly is a delivery stall or a burst, and those are seconds. Anything between about two
  minutes and an hour would do.

  What ten minutes will **not** buy you is corroboration from the ppm series beside it. One estimator
  window is 655 s at 25 fps and the series does not appear until 696 s of the track's media have
  passed, so a `for: 10m` alert can fire before `fluxpackr_ingest_clock_skew_ppm` has published
  anything, and fires inside a single window of it in any case. This paragraph said the window was
  41 s and that ten minutes was fourteen of them, and closed on the rule that a `for:` shorter than
  one estimator window would not do — that was the estimator's first version, the window is sixteen
  times longer now, and the rule as stated would refuse the alert it was written to defend.
- **30 s** is half the clamp: the last point at which an operator can act before units start being
  refused outright and content starts being dropped. `for: 2m`, because at half the clamp the
  remaining margin is measured in minutes.

**What to do.** Check NTP on this node and on the encoder — and read
`fluxpackr_node_clock_slew_ppm` before you decide which, because it is the series that says which of
the two is moving (see "Whose clock is it" below). This node first when
`fluxpackr_ingest_clock_skew_ppm` is reading in the tens and that gauge is not near zero: the tens
are the range this host's own clock discipline moves in, measured (#182). If the skew is already
climbing past 30 s, expect [A8](#a8-implausible-timestamps) next, and expect the affected track to
go missing when it fires.

**What it means on a channel whose anchor is the encoder's own timeline.** Both thresholds above are
derived from the 60 s plausibility clamp, and that clamp does not apply to a channel running on
`anchorSource: cmaf-ingest-tfdt` — such a channel's grid position is the fragment's own `tfdt` over
`d`, so there is no arrival-time claim for a unit to be implausible against (ING-14,
m3-contribution AD-6). The gauge keeps reporting, because a CMAF-Ingest unit does carry the instant
its POST was read, but it is then measuring the encoder's **delivery latency** — how far behind the
grid its bytes are arriving — and not its clock.

**Which channels those are** is `timeline_inherited` on each input in `/api/streams`, and it is the
channel's declared anchor rather than its transport: a CMAF-Ingest channel that declared no
`anchorSource` is on the arrival-time anchor, reads `false`, and everything above applies to it
unchanged. Reading the transport's name instead is what sent #233's investigation to the wrong
stage, and until #248 that is what the field did. So on the channels that do read `true`:

- a large, steady reading is a contribution path with a deep buffer, not a clock to fix;
- it does **not** walk into [A8](#a8-implausible-timestamps): the units are not clamped, and what
  refuses a corrupt timestamp on this path is the door, as `reason="off-grid"`;
- the ppm series below is still a clock reading, and is still the one to look at for drift.

To exclude them from this rule, scope it by the anchor series:

```promql
abs(fluxpackr_ingest_clock_skew_seconds)
  unless on (channel) fluxpackr_channel_anchor_nondeterministic{source="cmaf-ingest-tfdt"} == 0
```

The shipped rule is deliberately left unscoped: the reading is still worth a ticket on a
contribution channel — a delivery latency of thirty seconds is a problem of its own — and a rule
whose expression silently drops channels is worse than one whose page says what it means where.
[A25](#a25-anchor-not-deterministic) is the rule that reads that series as a condition.

**The rate beside the distance.** `fluxpackr_ingest_clock_skew_seconds` is one reading: how far this
track's media time currently sits from its arrival time. It is a **distance and an instantaneous
one** — the last unit the track placed, unsmoothed — so it carries that unit's own arrival stamp,
measured at 58 ms peak to peak on a 1.5 Mbit/s feed. Do not turn two scrapes of it into a rate: that
58 ms is 16 ppm read across an hour and 39 ppm across twenty-five minutes, on a feed whose clock has
not moved, and reading it as a rate is what made three lanes disagree with their own feeder by a
factor of three (#182). The rule above argues that "a drifting clock drifts steadily", which is a
statement about the *slope* — and the slope is a different series, with no alert rule of its own on
purpose:

`fluxpackr_ingest_clock_skew_ppm{channel,track}` is signed, positive for a source clock faster than
this node's, and measured over a bounded window of 16384 inter-frame steps — **655 s at 25 fps**,
273 s at 60. It is published only when a window closes, so it is **absent for the first 696 s** of a
track's media and refreshes once per window after that, holding the last window's reading in
between. **Video tracks only**: a multiplexed audio track has no reading at all, because its arrival
stamps are the mux's interleaving — measured between 11 000 and 38 000 ppm on a feed whose clock was
50 ppm fast.

**Whose clock is it: the encoder's, or this node's own.** The series above is a difference between
two clocks, and only one of them belongs to the feed. The node's end of it is **this host's wall
clock** — the grid differences a unit's arrival stamp against an `AvailabilityStart` that carries no
monotonic reading, so the arithmetic behind every drift reading this node publishes is wall-clock
arithmetic, and `chronyd` or `ntpd` disciplining this machine moves it exactly as an encoder's clock
does. The two call for opposite actions: one is fixed at the encoder, the other is fixed here and has
nothing to do with the feed.

```promql
fluxpackr_node_clock_slew_ppm   # how fast this host's wall clock runs against its monotonic clock
```

Signed, positive for a wall clock **gaining** on monotonic time, fitted over the last ten minutes of
scrapes, and without labels — one host has one clock (MON-12). Absent for the first minute of a
node's life, because a rate over a shorter span than that is the last correction the time daemon made
rather than a slew.

**How to tell the two apart.** `fluxpackr_ingest_clock_skew_ppm` already carries this node's slew,
with the sign flipped, so **add the two**:

```promql
fluxpackr_ingest_clock_skew_ppm + on() group_left() fluxpackr_node_clock_slew_ppm
```

- The **sum is near zero** while `clock_skew_ppm` reads tens of ppm → the encoder's clock is fine and
  **this node's clock is the thing that is moving**. Fix `chronyd`/`ntpd` on this node; the feed needs
  nothing. Do not send anyone to the encoder.
- The **sum stays at what `clock_skew_ppm` reads** while `fluxpackr_node_clock_slew_ppm` sits near
  zero → **the encoder's clock is drifting**. This node is keeping good time; NTP at the encoder is
  the fix, and the channel is absorbing the drift in content meanwhile (`drift_corrections_total`).
- **Both are large** → both clocks are moving. This node's is the one you can fix in a minute, and
  fixing it makes the other reading mean something.

**Sizes, so that neither reading is dismissed.** Measured across four 1500 s lanes on one developer
machine (#182): a background slew of **+9 to +27 ppm**, with hundred-second excursions to **+83**,
**+155**, **+185** and **−621**. That is 20 to 44 % of the ±50 ppm a drifting encoder is worth, and
one of those lanes averaged **−21.45 ppm** over its run while reading **+31.76** over the window
`clock_skew_ppm` reported — a swing of 53 ppm and a change of sign, inside one run, with nothing
about the source clock moving. A historical reading of `clock_skew_ppm` at **+72.22 ppm** on a feed
delivering **+50.82** needed its window to have slewed **−21.4 ppm** to make sense, and that is what
a whole run on this machine was later measured doing.

**What the sum does not do.** The two readings are over different windows and the windows are not
aligned: `clock_skew_ppm` is one estimator window that closed at some point in the last 655 s (at
25 fps) and is held until the next one closes, while the slew is fitted over the last ten minutes of
scrapes. Read them as two lines on a graph rather than as one instant's arithmetic. If
`fluxpackr_node_clock_slew_ppm` is itself jumping between scrapes, no sum taken across that period
means anything — and that is already the answer: a node whose own clock is being stepped is a node to
fix before reading anything else here.

**What it is deliberately not wired into.** Nothing on this node corrects itself with this gauge. The
±1000 ppm re-anchor gate ([A18](#a18-re-anchor-churn), `clockPastCorrection`) still decides against
the node's grid clock, which *is* the wall clock — so a node whose own clock is badly disciplined can
take re-anchors its feed never earned, and this series is how an operator sees that rather than
something that prevents it.

**When to distrust a reading.** The estimator throws its filter and its open window away and starts
again whenever a track's decode timestamps stop being comparable — a repeated or backwards one, and
a re-anchor — and the window that follows a restart is a **biased first window**. Measured on a
deterministic clock-free fixture: a zero-skew feed reads **+20.87 ppm** in its first published
window, and a feed with a realistic 74 ms access-unit sawtooth is biased **+19 ppm**, where every
later window is clean to ±0.3 ppm. So a track that restarts often enough never leaves that regime,
and what you are shown looks exactly like a drifting clock (#194).

`fluxpackr_ingest_clock_skew_restarts_total{channel,track}` counts the restarts that were **not** a
re-anchor, and is absent until a track has one. A re-anchor is left out because it drops the
estimator whole, with the anchor those readings were measured under, and because
`fluxpackr_reanchors_total` already counts it once for the channel — so read the two together:

```promql
increase(fluxpackr_ingest_clock_skew_restarts_total[1h])
```

climbing while `fluxpackr_reanchors_total` stays flat is a feed whose decode timestamps are going
backwards or repeating, and every ppm reading it published in the window after one is provisional.
There is no alarm rule for it and no expected rate, and that is a decision rather than an omission:
what a real feed does is the open question the series exists to answer, and no live lane in this
tree has been observed incrementing it. `internal/timing`'s restart lane trips it deliberately, with
a backwards decode timestamp, which proves the mechanism and says nothing about the rate. Treat a
first non-zero reading as something to report rather than as a threshold that was crossed; section
[7](#7-watched-but-not-alarmed) carries the rest of that argument and what would have to be measured
before a rule is written.

Its precision is better than "trend" suggests — two 1500 s lanes put it within **1.3 and 1.9 ppm** of
an independently measured reference (#182). What to be careful of is not its noise but its *subject*:
the node's end of this reading is **this host's wall clock, which NTP slews**. Measured on one
machine during those lanes, the slew sat at a steady **+21 ppm** with excursions to **+120 ppm**
while the time daemon corrected — the same order as the tens of ppm a real encoder drifts by. A
reading of a few tens of ppm on an otherwise healthy channel is therefore as likely to be NTP *here*
as a clock *there*, which is why **what to do**, above, is to check this node first.

Read the two together:

| seconds | ppm | What it is |
|---|---|---|
| climbing | steady, inside a few tens | a free-running encoder clock — or this node's own NTP slew. Expected, absorbed, and not a ticket — see below |
| climbing | climbing with it | the encoder's clock is not merely fast but coming loose. NTP on the encoder |
| large, flat | ~0 | a one-off offset, not drift: an encoder that started its timeline in the wrong place, or a feed being replayed |
| moving | very large (10⁴ and up) | not a clock at all — a capture being replayed faster than real time, or a post-stall catch-up. On a live channel, a reading this large is instead an encoder whose clock is broken, and the channel re-anchors periodically rather than drifting (below) |

**A drifting clock costs content, not boundaries.** Within ±1000 ppm the channel absorbs the drift
one frame at a time rather than moving the grid (TIME-5, ADR-0008): it drops a frame when the source
clock is fast and pads one when it is slow, counted per track and per direction as

```promql
rate(fluxpackr_drift_corrections_total[1h])
```

One correction is owed per frame of accumulated drift, so the count over a window is that window's
seconds times the ppm above times the frame rate — 50 ppm on a 25 fps channel is about four and a
half corrections an hour. A count climbing faster than that arithmetic is not drift. `direction` is
closed at `drop` and `pad`.

Every declared track is corrected, audio included, at *its own* frame duration — so an audio track
takes roughly twice a 25 fps video track's count, because a 1024-sample AAC frame is 21 ms against
40. Audio has no ppm reading of its own (above), and does not need one: the clock being corrected
for is the input's, read off the anchoring video track.

What the corrections buy is that **nothing else moves**: `fluxpackr_reanchors_total` stays flat, no
`EXT-X-DISCONTINUITY` or DASH Period appears, no position is concealed, and
`fluxpackr_segments_refused_total` and `fluxpackr_pts_implausible_total` stay at zero. So a
`drift_corrections_total` that climbs while those stay flat is the channel working, and needs no
action. What needs action is the seconds gauge above reaching 5 s, which no amount of correction
prevents — a correction changes the content, not the encoder's timestamps.

**Past ±1000 ppm the channel re-anchors instead.** Nothing is corrected there, because a clock that
far out is not a clock the correction can keep up with: one correction pays for one frame, and an
order of magnitude past that bound the drift outruns the frames available to pay with. What such a
channel does instead is open an Interval each time the accumulated drift passes a segment plus the
drift tolerance — a measured slope past the band is evidence in its own right, and the channel
re-establishes where the encoder's timeline sits rather than letting it walk into the clamp. So on a
live channel whose clock is that far out:

- `fluxpackr_reanchors_total` climbs steadily, one per clock-skew estimator window: the slope is
  published when a window closes and a re-anchor restarts the estimator, so the cadence is one per
  `DriftCorrectionWarmUp` of that channel's media — about 700 s at 25 fps, 290 s at 60;
- the seconds gauge **sawtooths** rather than climbing: it resets at each re-anchor and can stand no
  higher than one window's worth of drift, which at +1 % is ~7 s. A reading that climbs past that
  and keeps going on a live channel is not this case, and is worth the ticket the 5 s rule raises;
- each re-anchor is an `EXT-X-DISCONTINUITY` or a DASH Period, and the media the pacer was holding
  for the old anchor goes with it — so the channel stays on air, at the cost of a visible boundary
  every few minutes and the positions around it;
- `fluxpackr_pts_implausible_total` stays at zero, which is the difference from what this used to
  do. Until #169 nothing corrected or re-anchored such a feed at all, and its drift grew without
  bound until the 60 s clamp began refusing units — an hour and a half at +1 %, and the channel
  never recovered on its own.

**What to do** is unchanged and more urgent than for an in-band clock: NTP on the encoder. A source
this far out is a broken encoder rather than drift, and every boundary it opens is a discontinuity
every player downstream has to handle.

### A17 audio video drift

```promql
fluxpackr_av_drift_seconds > 0.1
```

`for: 10m`, **ticket**.

**Why 100 ms, and why this is the weakest number in the document.** The broadcast reference for
audio/video sync is EBU R37 / ITU-R BT.1359: audio no more than about +40 ms ahead of video and
−60 ms behind before the error is perceptible. But this series is not a lipsync measurement — it is
the absolute difference between the *anchoring skews* of the reference audio and video tracks, i.e.
how differently the two tracks' PTS-versus-arrival relationship behaves at the grid. It is measured
where the packager places units, not where a viewer perceives them, and it is coarser than the
perceptual limits by an amount nobody here has quantified.

So 100 ms is set deliberately **above** the tighter perceptual limit rather than at it: at 40 ms this
rule would alarm on its own instrument's noise. A reading over 100 ms means the two tracks disagree
about when they arrived by more than any encoder pipeline should, which is where a lipsync fault
would *start*. Confirming one needs a player, and this rule's job is to tell you to go look.

**What to do.** Play the channel. If the picture and sound are in sync, the number to change is this
one, and changing it is a legitimate outcome.

### A18 re-anchor churn

```promql
increase(fluxpackr_reanchors_total[1h]) >= 7
```

No `for:`, **ticket**.

**Why 6 an hour.** A re-anchor is an Interval boundary — a timestamp discontinuity the anchor could
not absorb — and every one of them is a discontinuity that every player has to absorb, plus a
timeline event, plus a new Interval row. One an hour is a fact of life on a contribution path. Seven
is a path that is restarting, and the audience is paying for each one. "More than six" is spelled
`>= 7` for the reason [A8](#a8-implausible-timestamps) gives (#403): exactly six re-anchors in an
hour read as 6.03 through `increase()`, and `> 6` fired on them. The counter is exported from 0 for
every channel, so it needs no first-increment arm.

**The five things that are one.** `IntervalAnchorBroken` is the closing reason for all of them, and
M3 added two to the three the reason was written around:

1. an **encoder restart**,
2. a **PTS wrap**,
3. a **PCR break** absorbed as a re-anchor rather than as a reconfiguration,
4. an **eRTMP republish** under `republish: "replace"` — the second publisher's timestamps start
   where they like while its arrival stamps carry on, so the anchor cannot absorb them, and
5. a **redundancy switch** between two legs of a hot/standby pair fed by two encoders — two
   encoders are two clocks (section 6.9 of `docs/user-guide.md`).

They are one condition because from the grid's point of view they are one event: a new clock. Two of
the five are ordinary operator actions rather than faults, which is what to hold in mind when this
rule fires — a channel that failed over twice and had its encoder swapped once has spent three of
its six, and none of them is a defect. `pkg/api`'s own doc comment on the reason still enumerates
the first three; the interface is frozen, so this list is the current one.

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

No `for:`, **ticket**.

The second reading is the counter's first appearance, which `increase()` cannot see: section
[1](#the-first-increment-trap) argues it (#397). `channel.formatChanges` writes a track's counter at
its first change, so before this arm a track whose counter first appeared at 4 read as no churn at
all. Both readings are spelled `>= 4`, for the reason [A8](#a8-implausible-timestamps) gives (#403):
`increase()` reads exactly three changes as 3.01, which `> 3` fired on. The arm reads the counter's
own integer value, where `> 3` and `>= 4` are one test, and a fresh counter at 3 is under it; the
two are spelled alike so that they cannot come apart by one again.

**Why 3 an hour.** A parameter-set change after a track's opening epoch is an encoder reconfiguring
mid-stream. A reconnect's restated opening epoch is explicitly *not* counted, so every unit of this
counter is a genuine change. Some of them can be absorbed inband; the ones that cannot open a new
**Configuration**, which is a new grid, a new storage namespace, and a new `configID` in every URL.
Four an hour means the rendition's identity is not stable, and an unstable identity fragments the
archive.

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
not byte-identical, and anything built on that being true is quietly wrong: an active/active pair, a
restart that expects to resume the same numbering, an archive compared across nodes.

**Why this is not the whole series.** `{source="arrival-time"}` is constantly 1 by construction and
means only "this channel uses the fallback", which is most channels and is not a condition; it is
[section 7](#7-watched-but-not-alarmed)'s kind of reading with the scoping done in the expression
instead. The rule therefore matches the deterministic source alone, and grows one matcher per source
as ADR-0002's hierarchy lands.

**The first thing to check is the encoder's timeline, and it is not what this series says.** On this
anchor a fragment's grid position *is* its own `tfdt` divided by `d`, against a grid whose origin is
the Unix epoch — so an encoder must count its decode times from that origin too. One that starts at
zero puts the channel's live edge in **1970**, and what an operator sees then is not this series at
all: the channel restarts every few seconds with
`packager: track …: the deadline backstop did not catch up to … in 100000 checks`, because the
packager is trying to resolve every overdue position between 1970 and now.

**The CMAF-Ingest door now refuses this at the source**, so on that transport the restart loop is no
longer how you find out: the first fragment of a session whose `tfdt` is more than 10 000 positions
from this node's clock is refused with
`fluxpackr_ingest_refusals_total{transport="cmaf-ingest",reason="tfdt-not-wallclock"}` and a WARN
line naming the era the encoder's timeline would put the live edge in. The channel stays up on its
other tracks. It is the *first* fragment of each session that is checked, so an encoder whose clock
drifts over a long run is not refused for it — that is drift, and [A16](#a16-ingest-clock-skew) is
its rule.

The refusal cannot be made on every transport: it is the inherited anchor that makes a `tfdt` the
timeline, so a channel on `arrival-time` is numbered from arrival and does not care what era the
`tfdt` is in. On such a channel, and on any transport with no such door, the restart loop above is
still the symptom. Either way the fix is the same: point the encoder at a wall-clock-derived
timeline, or use `arrival-time`.

**What to do about a 1 on a loaded channel.** Read the channel's document. `anchorSource:
cmaf-ingest-tfdt` requires the whole media format declared — `frameRate` and every track's `resolution` or `channels` — and the loader
refuses the channel outright if it is missing, so a *loaded* channel reading 1 is not a
configuration mistake: it is this build's translation of the declaration failing, which is a defect
and a ticket. The two door refusals that go with the anchor are the companion evidence —
`fluxpackr_ingest_refusals_total{transport="cmaf-ingest",reason="off-grid"}` and
`reason="not-sync-start"` — and an encoder producing either is honouring neither the grid nor
`startWithSAP`, which is a conversation with whoever runs the encoder.

### A26 media this node could not anchor

```promql
increase(fluxpackr_units_unanchorable_total[5m]) > 0
or
fluxpackr_units_unanchorable_total > 0
and count_over_time(fluxpackr_units_unanchorable_total[5m])
  < on (instance, job) group_left sum_over_time(up[5m])
```

No `for:`, **ticket**.

The second reading is the counter's first appearance, which `increase()` cannot see: section
[1](#the-first-increment-trap) argues it (#391).

**What it says, and why it is not [A8](#a8-implausible-timestamps).** The anchoring stage held a run
of units, ADR-0008 corroborated them — their steps agree with each other, frame after frame, which is
the one thing a corrupt timestamp essentially never reproduces — and this node dropped them anyway.
A8 says *the feed's timestamps are wrong*. This says *the feed is fine and we could not use it*. They
were one series until #233, and reading them as one sent an operator to look at a working encoder.

**Why zero tolerance and a five-minute window**, when A8 next to it allows ten in fifteen. A8's floor
exists because the plausibility clamp is a hostile-input guard that is *supposed* to fire on single
corrupt packets. Nothing fires this counter singly: the stage only reaches it after a run has been
held to the evidence buffer's bound, so the smallest reading it can produce is a whole buffer of 256
units — about five seconds of audio, or ten seconds of video at 25 fps. There is no noise floor to
clear, so any reading is the event, and five minutes is short enough that the second buffer has not
yet been lost by the time the ticket is written.

**One shape reaches it, and it is a video track every time: one leg of a pre-encoded ladder whose
encoder restarted while its siblings did not.** ADR-0012 will not let one leg move the grid under
renditions that are still numbering correctly against it, so that leg produces nothing until it
re-anchors — `DEGRADED` on the channel, a gap in that rendition's playlist, and the filler covering
it. That is the design working, and the fix is upstream: restart the ladder, or find why one encoder
restarted alone.

**A track with no random-access point of its own — audio, always — no longer reaches this counter at
all.** It used to be the other half of this alert, and it was the larger half by volume. Since #233
such a track is given a map of its own onto the same grid whenever its own timeline moves and the
channel's does not: no boundary, no other track disturbed, and the track keeps its media. It does not
need a video track to be placing for that to be correct, because what it is restored to is the offset
its own Interval established for it rather than another track's reading. If you see an **audio** track
on this series, that is a finding rather than a diagnosis — the two remaining ways to reach it are a
unit that carries no arrival stamp and a residue no integer rescale between two timescales could
clear, and neither should happen on a running channel.

**What to do.** Identify the track from the label. A video track is one ladder leg restarting alone:
look upstream at that encoder, and expect it to clear when the leg re-anchors. An audio track is a
defect in this node: file it with the channel, the track and the window.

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

**Why it has no first-increment arm (#404).** `fluxpackr_delivery_requests_total{kind, protocol, code}`
creates each child on the first request answered with it, as [A21](#a21-control-listener-errors)'s
counter does, so `rate()` loses the requests in each child's first scrape. Here that is noise. The
rule is a ratio held for ten minutes: an origin failing one request in a hundred keeps counting into
its `5xx` child after the first scrape, and the denominator's children lose their first scrape the
same way. A first 500 alone is not what this rule pages on; on the control listener it is, which is
why A21 carries the arm and this rule does not.

**What to do.** Look at the node, not upstream. Check the logs for the failing route class; the
`kind` label (`manifest` / `init` / `media`) narrows it immediately.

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

No `for:`, **ticket**.

The second reading is a code's first appearance, which `rate()` cannot see: each `code` child is
created by the first request answered with it, so the first 500 of a process appears at 1 and reads
as no rate at all (#404). Section [1](#the-first-increment-trap) argues the arm; here it is written
inside the sum, and the `rate()` beside it is filtered to `> 0`, because a child that exists with a
rate of 0 would otherwise stand for itself in the `or` and hide the arm's reading of it. The
collector keeps its absent-until-first design, and a single 500 is the case this rule is for (below).

**Why 503 is excluded.** Read section [1](#the-503-trap). `/readyz` answers 503 by design while
draining and while a channel is holding readiness down; a rule that included it would fire on every
rolling deploy and would be silenced within a week, taking the real signal with it.

**Why zero tolerance on what is left.** The control listener registers sixteen handlers over
thirteen paths — the two probes, `/metrics`, the operator page with its stylesheet and its
thumbnails, the three reading `/api` routes, the five mutating ones and the page's own two forms
(`internal/monitor/handler.go`; the enumeration sums to sixteen, and it is meant to). The count in this paragraph said *five* until 2026-09-14 and was
already wrong before this epic opened; it is corrected here rather than quietly, because a rule that
claims to cover a listener has to know how wide the listener is.

None of them has a legitimate 5xx, and the routes that write a file do not change that. A mutating
route refuses a caller's mistake with a 4xx every time — 422 for a document that does not validate,
412 for a stale `If-Match`, 428 for an absent one, 404 for a delete of an id the document does not
declare, and 409 when the file on disk has changed since this node last read it, so the transaction
would render over somebody else's edit.

It reaches a 5xx on seven paths, and six of them are the node failing at its own configuration
document rather than at the request: it has no document it may write (503), or it could not read,
render, stage into or write the one it has (500, five paths, `internal/monitor/transaction.go`). Each is a real
fault with an operator fix behind it — a read-only filesystem, a full disk, a permission that changed
under a running node — and each is worth the ticket this rule raises.

**The seventh is the one to read first if it ever fires.** `stage`'s `default:` arm answers 500 with
`"%q is not a transaction this node has"`, and it is reachable only from a handler asking for an
action the transaction does not implement. That is a programming fault, not an operator's and not a
disk's, and it means a route was added without its arm. Nothing else on this listener produces it.

What a 500 here never means is "the operator sent something wrong".

**What to do.** The logs. This rule sees a preview-route 5xx without knowing it came from the
preview route; [A22](#a22-thumbnail-decoder-panic) is the specific one.

---

### A22 thumbnail decoder panic

```promql
increase(fluxpackr_preview_failures_total{reason="panic"}[1h]) > 0
or
fluxpackr_preview_failures_total{reason="panic"} > 0
and count_over_time(fluxpackr_preview_failures_total{reason="panic"}[1h])
  < on (instance, job) group_left sum_over_time(up[1h])
```

No `for:`, **ticket**.

The second reading is the counter's first appearance, which `increase()` cannot see: section
[1](#the-first-increment-trap) argues it (#397). The `panic` child is created by the first panic
(`internal/preview/decoder.go`), so before this arm the first panic in a process's life, which is
the one this rule exists for, read as no panic; a second may never come.

**Why a contained panic still deserves a ticket.** It is contained — MON-4's decode runs on its own
goroutine behind a capacity-1 permit, the `recover` is on that goroutine, and a panic becomes a
counted failure and a 503 (AD-4, AD-5). Nothing downstream notices: not the packager, not delivery,
not the channel. That is exactly why it needs a rule. A fault whose blast radius is one thumbnail
produces no other symptom, so if this counter does not page a human, nobody ever learns that bytes
arriving off the wire can panic the in-process decoder — and the next reader of the incident is
whoever ships a second caller of that decoder.

**Why the other three reasons are not here.** The `reason` label is a closed set of four, and the
other three are statements about the *input or the configuration*, each with a better home:

- `unsupported` — a picture no decoder on this build can reconstruct. Two different channels reach
  it, and the body of the 501 tells you which, because the two need different answers. **No decoder
  for the codec:** AV1, which has none and is not getting one — hiav1 is generator-only, so
  ADR-0014's answer is the external avcodec subprocess and this build does not run it. **No decoder
  at that depth or chroma format:** an HEVC channel above eight bits or off 4:2:0, which decodes as
  a codec and not as a stream, because hi265 reconstructs 8-bit 4:2:0 only (ADR-0010). Either way it
  is a **standing, correct** answer, and a rule on it would fire forever on a healthy node. The UI
  says so per channel, which is what `Decoder.Status` exists for — with one honest limit: `Status`
  reads the codec and takes no permit, so a 10-bit HEVC channel is reported decodable until the
  first decode has actually been refused, and the page explains it from the render after that.
- `budget` — the decode deadline and the structural ceilings read off the parameter sets before any
  slice is touched, all refusals rather than faults. A picture that exceeds the pixel ceiling is a
  configuration mismatch that is permanent and per channel; a deadline overrun under load is the
  budget doing its job. The rest are bounds on what a *malformed* set can make a decoder allocate —
  an access unit declaring more than one picture, and an HEVC picture parameter set declaring more
  than Annex A's twenty tile columns or twenty-two rows, which hi265 would otherwise turn into a
  slice per column. Those name the parameter set in the 503 body. None is a node-level condition.
- `decode` — a bitstream the decoder rejected. On a corrupt contribution feed this rises with the
  corruption, which [A9](#a9-units-dropped-below-the-merge) and [A10](#a10-sustained-ingest-loss)
  already alarm at the edge where it can be acted on. A second alarm here would page for the same
  cause with less information.

**What to do.** The panic is in the log at the moment it was recovered, with the reason label and
the channel. Take the bytes: the access unit that panicked is the newest IDR in that channel's
preview cell at that instant, and `internal/preview`'s fuzz corpus is where a reduced case belongs
once you have one. One shape is already in it — an HEVC sequence parameter set whose coding tree
block size derives to zero, which makes hi265 divide by it — so reducing a new panic is also how you
find out whether it is that shape arriving off the wire or a second one. The preview stays broken for that channel only while those bytes are the newest —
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
| `fluxpackr_queue_depth` | Non-zero depth is the buffer doing its job. There is no bound to compare against that is not already expressed as a drop on the same edge. |
| `fluxpackr_channel_heartbeat_age_seconds` | At M0/M1 the source's heartbeat carries no content signal; freshness (A5) is the liveness question, and this would be a second answer to it. |
| `fluxpackr_segments_produced_total` | A rate, useful beside `segments_filled_total` for "what share of today was slate". The liveness question it could answer is A5's, expressed better. |
| `fluxpackr_ingest_jitter_seconds`, `fluxpackr_ingest_reordered_packets_total` | Diagnostics for A10, not conditions. Both are absent for plain UDP. |
| `fluxpackr_ingest_bitrate_bps`, `fluxpackr_ingest_datagrams_per_second`, `fluxpackr_ingest_rate_age_seconds` | The arrival meter, counted off the wire before an RTP header is stripped or a reorder window holds anything back. What an input *should* be delivering is its encoder's business and differs by an order of magnitude across one ladder, so there is no healthy value this document could name and any threshold would have to be written per channel — and the condition it would be reaching for arrives one layer later as [A5](#a5-a-track-stopped-producing) and [A2](#a2-one-rendition-on-filler). They earn their place as [A10](#a10-sustained-ingest-loss)'s other half, and on plain UDP as its only half: A10 is close to blind there (caveat 3), and an input delivering half of what it was is visible here and nowhere else. Read the age gauge first — the bitrate is a held reading and not a live rate, so an input that has gone silent publishes no zero, and only the age says how old the number you are looking at is. All three are absent, not zero, on a transport that frames access units rather than datagrams: they come from one meter, and a transport with no datagrams builds none. |
| `fluxpackr_format_adoptions_total{channel,track,outcome}` | What the channel *did* about each format change, where [A19](#a19-format-churn) counts only that one happened. The diagnosis and not the condition: `absorbed` is a change the channel carried at no cost — same **Configuration**, same init, no boundary — and alarming on it would page for the feature working, while the outcome that does cost, `adopted`, is the one A19's threshold is already counting at the ingest edge. Read the split under a firing A19: changes running ahead of adoptions is a channel still assembling them, and adoptions with no changes beneath them are `rate`, a frame rate that settled at a new value, which the demux never sees. |
| `fluxpackr_ingest_refusals_total{transport,reason}` | A door reachable from the internet refuses things as its ordinary work, so the count is a dashboard fact and the *reason* is the diagnosis (ING-12). There is no threshold here that is not already somebody else's condition: a refusal that takes a channel off air arrives as [A5](#a5-a-track-stopped-producing) or [A2](#a2-one-rendition-on-filler), and the memory and CPU the bounds protect arrive as [A23](#a23-node-nearly-out-of-units) and the node's own RSS. Alarming on the family would page for the feature working. Read the reasons instead — see below. |
| `fluxpackr_ingest_dial_rejections_total{channel,input,reason}` | An SRT caller's dials that the peer rejected (#272): the other direction from `ingest_refusals_total`, so never sum the two. A peer that keeps rejecting takes the input off air, and that arrives as [A5](#a5-a-track-stopped-producing) or [A2](#a2-one-rendition-on-filler). The branch redials once a second, so the rate says the rejection is still happening, and the reason says which side to fix. See [below](#reading-an-srt-callers-rejected-dials). |
| `fluxpackr_ingest_srt_latency_seconds{channel,input}` | The TSBPD delay an SRT input's latest connection negotiated, in either mode (#272). SRT uses the larger of the two ends' values, so this can be higher than the `latency` you configured, and it is the delay the input actually runs at. It is a setting, not a health reading, so it has no threshold. Compare it with the configured value when a channel's latency to air is higher than you planned. The INFO line `the srt connection negotiated its latency` logs both values once per connection, and `/api/streams` shows the negotiated value as the input's `srt_latency_ms`. |
| `fluxpackr_input_active` | Which leg of a redundant group is carrying the channel (ING-13). A dashboard fact: a healthy failover is the feature working, so alarming on the switch would page for a success. The condition worth paging on is the loss that caused it, which [A2](#a2-one-rendition-on-filler) and [A5](#a5-a-track-stopped-producing) already carry — and a switch also moves `fluxpackr_reanchors_total`, which [A18](#a18-re-anchor-churn) bounds. Present only for a channel that declared a standby. |
| `fluxpackr_preview_decodes_total` | A cadence, not a condition. It is bounded above by one decode per channel per cadence period by construction, so its value says how many channels have a viewer, not whether anything is wrong. Its *absence* of growth is not a fault either: nobody looking at the UI is the normal state. |
| `fluxpackr_preview_decode_duration_milliseconds` | A capacity graph for the decode budget. The condition worth alarming on is the refusal — counted as `reason="budget"` — and not the distribution beneath it. Useful for choosing `preview.deadline`, which is what it is for. |
| `fluxpackr_tls_renewal_failures_total` | A diagnostic for [A24](#a24-certificate-close-to-expiry), not a condition. certmagic retries, so one failure is a CA that was busy; a sustained one arrives as a certificate nobody replaced, which A24 already pages on. Alarming on the first increment would page for an outcome that fixes itself twenty minutes later. |
| `fluxpackr_node_clock_slew_ppm` | This host's own clock discipline, and a time daemon doing its job is not a fault: a healthy machine sits in the tens of ppm and steps when it is corrected, so any threshold here would page for NTP working. It earns its place beside `fluxpackr_ingest_clock_skew_ppm` and not on its own — the sum of the two is what says whether an encoder is drifting or this node is ([A16](#a16-ingest-clock-skew)). A node whose clock is genuinely broken arrives there, and as [A0](#a0-node-not-scraped) if it is far enough out to break scraping. |
| `fluxpackr_ingest_clock_skew_restarts_total{channel,track}` | A qualifier on another series' reading rather than a condition of its own: a restart makes the *next* `fluxpackr_ingest_clock_skew_ppm` window a **biased first window**, so an increment says treat the ppm published around it as provisional — see [A16](#a16-ingest-clock-skew), which is where this is read. **There is no threshold here and none is invented.** What is measured is the bias and the mechanism: on a deterministic clock-free fixture a zero-skew feed reads +20.87 ppm in its first published window and a feed with a realistic 74 ms access-unit sawtooth is biased +19 ppm, where every later window is clean to ±0.3 ppm (#194), and `internal/timing`'s restart lane trips the counter with a backwards decode timestamp and asserts it is counted once. What is **not** measured is the rate a real feed produces — no live lane in this tree has been observed incrementing it — and that rate is exactly the number a threshold would have to be chosen against. So a first non-zero reading is something to report, with the ppm readings around it, rather than a bound that was crossed; the day a deployment has a rate for it, that is what turns this row into a rule. |
| `fluxpackr_delivery_manifest_holds_total{protocol,outcome}` | Manifest requests the origin held because the document had nothing to list yet — the first segment of a Configuration after a cold start or a restart without `segdir` (#338). A diagnostic, not a condition: holds happen at every start by design, and `listed` is the feature working. `expired` is a first segment later than one and a half segments plus half a second (3.5 s at `d` = 2 s), which is a stall that arrives as [A5](#a5-a-track-stopped-producing) anyway; `refused` means 1024 were already held, and that client got the `404` at once, as it would with no hold. A hold's latency is in `fluxpackr_delivery_request_duration_milliseconds`. |
| `fluxpackr_control_request_duration_milliseconds`, `fluxpackr_delivery_request_duration_milliseconds` | Latency histograms. Necessary for a dashboard and insufficient for an alarm — a request histogram stays green while a channel is silently dead, which is why MON-11 exists. |

### Reading a door's refusal reasons

`fluxpackr_ingest_refusals_total` is labelled by `transport` and `reason`, and the reasons fall into
three groups that want three different responses.

**The limiter's three bounds** — `connections`, `attempts`, `bytes` — are what an operator set, so a
count here is the bound doing its job. Every one of them is off until it is configured, so a
non-zero count means somebody chose a number: check it is still the right number before blaming the
source. `attempts` is the one to read first on a door that has just gone quiet, because a source
reconnecting in a loop refuses itself faster than it can be admitted — and that includes your own
encoder. A door counts every attempt it admits, from whoever, and a legitimate source that flaps is
refused exactly as a stranger is; the bound is doing what it was set to do, so the fix is the
encoder's uplink or a larger number, not a suspicion about the door. The window is a rolling minute
over the attempts that were *admitted*, so a refused source stays refused until the oldest of those
ages out, however long it goes on trying.

**`idle` is the Enhanced RTMP door reaping a publisher that stopped sending without hanging up.**
It is the one reason in this family that is not a connection turned away: the publish was admitted,
routed and on air, and then the encoder went silent for `listeners.rtmp.idleTimeout` (`5s` by
default) and the door let go of it. That is what a process frozen on a full disk or a stalled
capture card looks like on the wire, and before #236 nothing on this door had an opinion about it —
the channel starved through the whole of its own `filler.lossTimeout` and the connection slot stayed
spent for as long as the encoder's process lived, with `attempts` never seeing it because a source
that wedges never reconnects.

A non-zero `idle` on `ertmp` therefore means **the door is working and an encoder is wedged**, and
the encoder is where to look — its disk, its capture card, the machine under it — not this node. It
arrives beside a `the rtmp door reaped a publisher that delivered nothing for the door's idle
timeout` WARN naming the peer, the app and the input, and beside the ordinary `the input went away;
rebinding` that any reported loss produces; the outage itself reads as
[A2](#a2-one-rendition-on-filler) or [A5](#a5-a-track-stopped-producing) as usual. A count that
climbs steadily on a path whose encoder is *healthy* is the other reading: an uplink that stalls for
more than five seconds at a time is being reaped for being slow, and the answer is a larger
`idleTimeout` — each reaping costs that publisher a reconnect and the channel a re-anchor. `"0s"`
switches the clock off entirely and restores the behaviour this door had before it existed.

**Two more door clocks end a connection, and neither is counted in this family.** They arrive only
as the error on `the input went away; rebinding`, and the outage as A2 or A5:

| the loss reads | what happened | where to look |
|---|---|---|
| `… delivered no payload for the srt door's readTimeout of 30s` (or `readHeaderTimeout of 10s`) | a connected SRT encoder sent no media for that long — after its last payload, or ever since admission. On the default clocks its SRT stack was still alive, or the 5 s peer-idle timeout would have ended it first | the encoder's capture or its source, not the network. `"0s"` switches `readTimeout` off; raise it only for a sender that pauses its media on purpose |
| `the publisher read nothing for the rtmp door's writeTimeout of …` | an eRTMP publisher stopped reading what the door sends it, the acknowledgements included. `writeTimeout` is `"0s"` (off) unless somebody set it | the publisher's process or its receive path |

**What counts as one attempt is not the same at every door, and on CMAF-Ingest it changed in #249.**
SRT and Enhanced RTMP carry a whole publish on one connection, so a connection and an attempt are
the same thing there. CMAF-Ingest takes one request per track and, on the shape DASH-IF Interface 1
§6.2 item 3 describes, one per fragment — so counting each request made a two-track encoder spend
its budget on itself, and the symptom was a channel running on one track with the other refused
under `attempts` until its feeder gave up. An attempt on that door is now a source *turning up*: a
request that does not reach a session an encoder is already publishing into. A count that climbs
there is a source arriving over and over without ever being served, which is a wrong path, a
credential that does not work, or a channel that is not running — check those before the bound.

**What is exempt is narrow, and worth knowing before you read a flat counter as "nothing is
arriving".** Three things must all hold: the request comes from the address an encoder is already
publishing from, it names the publishing point that encoder is publishing into, and it carries a
credential the door accepts. Anything else is charged. So a second client behind the same NAT as a
publisher is charged like a stranger unless it is already being served on that same publishing
point, and nothing at all is exempt before it has authenticated — which is what stops the *absence*
of a 429 telling an unauthenticated peer which publishing points are live.

**The codec and format refusals** are a conversation with whoever runs the encoder rather than a
change here. Two reasons draw one distinction, and **each of them means the same thing at every door
that emits it** — so the reason is what happened and the `transport` label is only where:

| reason | what arrived | what the operator changes |
|---|---|---|
| `unsupported-codec` | a codec this build does not package at all: `av01`, `vp09`, `Opus`, `fLaC` by name in an eRTMP publisher's connect list, any of those plus `.mp3`, `g711` and `lpcm` on air as an eRTMP track, a CMAF header whose sample entry is for something other than `avc1`/`hvc1`/`mp4a`/`ac-3`/`ec-3`, or an elementary stream in an MPEG-TS feed this build has no parser for — MPEG-2 video, MPEG-1/2 audio, AV1, AC-4 | the **codec** their encoder produces |
| `init-unpackageable` | a codec this build *does* package, whose sequence header or CMAF header it cannot turn into an init segment — one carrying no parameter set at all, or one whose values `internal/paramsets` refuses: an audio layout outside mono and stereo, HE-AAC, a sampling frequency an `mp4a` sample entry cannot hold, a coded size or codec string it will not answer for. On CMAF-Ingest it is also a conformant `avcC` or `hvcC` that declares 1- or 2-byte NAL unit lengths: this build packages 4-byte lengths only, and the WARN line names the box and the size (it was `fragment-malformed` before #408) | the encoder's **parameters** — audio layout, resolution, profile, NAL unit length size (4 bytes) — with the codec left alone |

Both are answered 415 on CMAF-Ingest and drop the publish on eRTMP. The label is the class and the
WARN line beside it carries what the label deliberately does not: the FourCC, the gate that caught it
(`gate=connect` for a codec an eRTMP publisher declared, `gate=track` for one it sent), and the
reader's own words for what it objected to.

**`tracks` is the eRTMP door's third format refusal**: a publish offering a second video or a second
audio stream. Enhanced RTMP multitrack is not built, so the publish is dropped, beside a WARN that
names the kind and the FourCC. The fix is on the encoder: one video and one audio stream per
publish. E-AC-3 cannot arrive on this door either, because the RTMP library this build uses has no
E-AC-3; an encoder that must send it uses another transport.

The eRTMP door spelled the first of these `fourcc` and the second `unsupported-codec` until #180 —
which is to say `unsupported-codec` meant opposite things at the two doors, and a dashboard adding
that label across transports was adding two different failures together. A query or a saved panel
that still names `fourcc`, or that reads `unsupported-codec` on eRTMP as a parameter problem, is on
the old vocabulary.

**The two transport-stream doors count `unsupported-codec` too, and it means something milder
there.** On SRT and UDP the media is MPEG-TS and an unpackageable codec is a PID with no parser
rather than a connection to refuse: the stream is detected, named once, and dropped, while the input
and every other track on it carry on. `internal/demux` logs `this build detects this codec and cannot
package it` with the track and the PID, and since #191 that line also moves
`fluxpackr_ingest_refusals_total{transport="srt"|"udp"|"rtp",reason="unsupported-codec"}` — **once
per elementary stream, not once per PMT**, so the counter is a count of streams this build could not
carry and never a rate of program-information sections.

So the reason answers the same question at all four doors — did something arrive here this build
cannot package — and the `transport` label says what the answer costs. On `ertmp` and `cmaf-ingest`
the connection was refused; on `srt`, `udp` and `rtp` one track was dropped and the channel is still
on air. An increment on a transport-stream door therefore arrives beside a track missing from the
manifest, which is [A5](#a5-a-track-stopped-producing); on the other two it arrives beside no
channel at all. It was a log line and no counter until #191, so a dashboard that read a flat count on
those transports as "no such refusals" was reading a route that did not count them.

`off-grid` and `not-sync-start` sit beside them on CMAF-Ingest, and
[A25](#a25-anchor-not-deterministic) reads both as the companion evidence for a deterministic
anchor.

**Three CMAF-Ingest reasons are about this receiver's own clocks rather than about the encoder, and
all three were something else until #232 and #237.**

| reason | what happened | what to do |
|---|---|---|
| `idle` | a bound input delivered nothing for `listeners.cmafIngest.sourceIdleTimeout` (8 s by default), either on an open POST or between two of them. The input is **reported gone** — this is what opens filler on a wedged encoder and on a per-fragment one that died — and a request still open is answered 408, which releases the connection it was holding | read it as an outage on that input, not as a bad fragment. It moves on every ordinary encoder stop, so alarm on the channel state rather than on this counter. If it moves on a channel that is working, the bound is under the encoder's fragment duration: raise it |
| `request-deadline` | `listeners.cmafIngest.readTimeout` ended a request that was still arriving. It is `http.Server`'s deadline on the *whole* request, measured from the instant it started, so on this door it cuts a healthy chunked encoder on a timer. The request is answered 408 and **nothing is reported**: a request getting old is not a source that stopped sending | set `readTimeout: "0s"` on this door and use `sourceIdleTimeout` instead. A sustained count here is that misconfiguration and not an encoder fault |
| `rebinding` | a request arrived at a publishing point whose branch had reported a loss, waited for the branch to bind again, and was **still** waiting when the door's patience ran out — so it was answered 503 with a `Retry-After`. The ordinary case does not appear here at all: such a request is held for the second the rebind takes and then served, because a status the encoder may retry is worth nothing when the encoder does not | nothing, unless it is frequent. A count that climbs means rebinds are taking longer than the door waits, which is worth reading beside the channel's own restarts |

Before those three, an idle deadline was counted as `fragment-malformed` — so a receiver-side timeout
read as "your encoder sent garbage", under the same label a genuinely bad fragment earns — and a
rebind window as `path-unknown-channel`, so that label moved on every recovery and an alert on it
could not mean "somebody is posting to the wrong place". A dashboard or alert built on either of
those two labels before #232/#237 was counting this node's own recoveries.

**`route` means the connection reached a door with no input waiting for it, and there is one case
where that is not a typo.** The ordinary cause is a mismatched routing key: an SRT `streamid`, an
eRTMP app and stream key, or a CMAF-Ingest path that no channel declares. **Read the key the node is
actually waiting on off `/api/streams` rather than off the document** — every channel's `inputs`
block names each input's `transport` and the `endpoint` it is declared on, for a running channel and
for one that never started alike, so a refusal is settled by comparing two strings rather than by
re-reading CUE on a node that may not be running the document you are looking at:

```sh
curl -s localhost:8080/api/streams |
  jq -r '.channels[] | .id as $c | .inputs[]? | "\($c)\t\(.name)\t\(.transport)\t\(.endpoint)"'
```

The endpoint never carries a credential, so the output is safe to paste into a ticket: an SRT
passphrase and an eRTMP stream key are secret references the node resolves for the door and are not
part of what any input renders. The other cause is a channel that gave up: a `startPolicy: "strict"`
channel whose publisher is not connected within the 10 s start deadline **fails, closes its branch,
and withdraws its route from the door** — after which every later publish on that key is refused
`route` indefinitely, with no restart counter moving, while the door itself goes on accepting
connections. That is the start-policy contract rather than a defect, and it is far more visible on a
contribution door than on UDP, because a refusal that reads "no bound input is waiting on this
routing pair" reads as a misconfiguration. Tell them apart by the channel: a channel in `STOPPED`
with `no input at …  after 10s` in its log is the second case. The remedies are declaring the
channel's format, so that it goes on air on slate and keeps its route offered until the encoder
arrives (user guide § 6.5), or restarting the channel once the encoder is up.
`startPolicy: "degraded"` is not one: it opens a channel on which *some* declared tracks arrived,
and one on which none did fails at the deadline under either policy. (The eRTMP door folds both causes into `route`;
the SRT door separates `stopped` from `channel`, `input` and `transport`. Giving eRTMP a reason of
its own is filed as #168.)

### Reading an SRT caller's rejected dials

When this node is the SRT **caller**, the peer can reject the handshake. SRT sends back a numeric
reject code. `fluxpackr_ingest_dial_rejections_total` groups those codes into one closed set of
reasons (#272). Each dial also logs `the input went away; rebinding` with the exact code, for
example `the peer rejected the connection for encryption (SRT_REJ_UNSECURE, code 1011: …)`. Before
#272 that line said only `REJECT (vj)`, which is the same code written in base 32.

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

### Conditions the origin cannot observe

Not every complaint that reaches you has a series behind it. Two are worth writing down, because
they arrive as viewer reports and as nothing else.

**Black for some viewers, fine for others, nothing in the origin's logs.** Every series is green,
the channel is producing on the grid, the segments are being fetched — and a subset of viewers has
no picture. On an HDR channel this is the first thing to suspect: Safari refuses to decode PQ on an
SDR display rather than tone-mapping it — measured on Safari 26.6, macOS — so an HDR-only channel
plays for the viewers sitting at HDR screens and fails for everyone else. The node cannot see it:
the failure is in the client's decoder, the fetches all succeed, and no metric this build exports
moves.

**Establish whether the channel is HDR before anything else.** `VIDEO-RANGE=PQ` or `VIDEO-RANGE=HLG`
on the variants of the multivariant playlist says it is; `VIDEO-RANGE=SDR` on all of them rules this
out and sends you looking elsewhere. The attribute is always written, so its absence means you are
reading the wrong playlist.

**What to do.** Stand up the companion SDR channel — an SDR encode of the same feed, as its own
channel — and route between the two client-side on the `(dynamic-range: high)` media query. See
`docs/user-guide.md`, "HDR for Apple clients", for why an SDR rendition inside the HDR channel is not
the answer, and `docs/developer-guide.md` §8.3 for the measurement. There is nothing to change on this node: it signalled the
colour it was fed, and it signalled it correctly.

**A DASH viewer stalls once, for about 2 s, in the first half-minute of a channel.** Ask which
document the player loads and when. A dash.js that loaded `manifest.mpd` within about 2 s of the
channel's first manifest can have chosen a 2 s live delay instead of 4 s, and can stall once (2 of 6
early loads, #360). It is a start-up window, not a fault, and no series moves. There is nothing to
change on this node either: the one-segment depth in that window is deliberate (#39). A player that
must not stall at a channel's start should load `timeline.mpd`. See `docs/user-guide.md` section 2.

---

## 8. Conditions that cannot fire in this build

MON-15 names conditions this build cannot express. They are listed rather than omitted, because
an absent rule and a rule that cannot fire look identical from a dashboard, and the next person to
read this file needs to know which of the two they are looking at.

It is this build's list, not one milestone's: a row leaves the table on the commit that makes it
expressible, whichever milestone that commit belongs to.

| Condition | Status | Lands with |
|---|---|---|
| **DRM key-fetch failure** | Cannot fire. M2 shipped no DRM at all — Clear Key (DRM-5) was deferred to M4 to land beside CPIX and cbcs — so there is no key provider that can fail and no CPIX/SPEKE fetch, and DRM-10's fail-closed behaviour has nothing to fail closed on. | **M4** (DRM-1..5, DRM-10) |
| **DRM key-rotation failure** | Cannot fire. Key periods are per-Interval by ADR-0005 and the rotation orchestration does not exist. | **M7** (DRM-6) |
| **OCR subprocess crash-loop** | Cannot fire. There is no OCR subprocess; DVB-subtitle OCR is a plugin that does not exist yet. | **M6** (SUB-4) |
| **Transcode subprocess crash-loop** | Cannot fire. There is no transcoder; the ABR ladder is pre-encoded and packaged, never generated here. TRANS-2 — the ffmpeg subprocess an AV1 channel would have filled from — was deferred past M3 with AV1 slate itself (R-2). | **M9** (TRANS-1/2) |
| **Subprocess supervision generally** | Cannot fire. M2 supervises goroutines, not processes, and M3 did not change that: OPS-2's supervisor existed to run the ffmpeg fallback for AV1 slate, and both were deferred past M3 when `hiav1` was still unpublished on 2026-09-09 (`docs/internal/reuse-risks.md` R-2). | **deferred past M3** (OPS-2) |
| **Declared deterministic anchor not in force** ([A25](#a25-anchor-not-deterministic)) | Cannot fire. The rule and the series exist, but no path produces a 1 under `source="cmaf-ingest-tfdt"`. The value is the boolean the anchoring stage's bypass is switched by, and the label is the word that boolean was translated from, so the two can only disagree if a stage on the bypass anchors from an arrival. None does. Its only anchor is a fragment's own `tfdt` over `d`. The arrival snap is reached through the rate lock and the re-anchor, and on this anchor the first is never called and the second never judged. A feed that never offers an on-grid fragment is held, never snapped, until the channel fails. That holds on every transport, on a standby input and across restarts, and a cold start on slate pins the grid's own identity map, which has no arrival in it either. `TestADeclaredTfdtAnchorIsNeverAnArrivalSoItsGaugeReadsZero` fails if that changes (#365). | the first anchor source that can fall back to arrival at run time: ADR-0002's `temi`, `smpte-timecode` or `coordinated-external`, each refused by the loader today |

**Two rows have left, and each was deleted by the commit that made it false** rather than edited to
point at the new rule: certificate renewal when MON-8 landed TLS on both listeners, now
section [10](#10-security-posture) and [A24](#a24-certificate-close-to-expiry); and the thumbnail
decoder, now [A22](#a22-thumbnail-decoder-panic) with its other three reasons in
section [7](#7-watched-but-not-alarmed). The thumbnail row is the argument for the table: it sat here
saying "not expressible today" for an entire epic *after* #32 had shipped the counter, because every
test over this file read only in the direction that could not see it (#67;
`docs/internal/m2-operability-verification.md` has the round).

The lesson is kept as an assertion rather than as a sentence:
`TestEveryExportedFamilyIsNamedByARuleOrByTheRunbook` now fails `make check` if a `fluxpackr_*`
family is exported and named by no rule, no recording rule and nowhere on this page. A series may
still be deliberately unalarmed — most are — but it can no longer be *undecided*, which is the state
that looked identical to health from a dashboard and identical to diligence from this file.

---

## 9. Capacity: the two gates a node refuses on

Admission answers one question — does this node run this channel — and it answers it before any
goroutine starts, so a refusal is a channel that never ran rather than a channel that ran badly
(OPS-1: rejection, not silent degradation). A refused channel stays visible in `/api/streams` with
`lifecycle: "rejected"` and a reason token, which is what makes "why isn't my channel running?"
answerable without reading a log. It is also the one lifecycle `/readyz` ignores: a channel this
node was never supposed to run must not hold it out of rotation.

There are three reasons it can answer with, and they are checked in this order.

| Token | Means | What an operator does |
|---|---|---|
| `role_does_not_run_channels` | This node's `node.role` is `view` or `worker`. Its `channels:` block is configuration for the fleet, not work for this node (ADR-0013). | Nothing, usually. If the channel belongs here, the role is wrong. |
| `at_capacity` | `node.maxChannels` channels are already admitted. | Raise `maxChannels` if the machine has the headroom, or move the channel to another packager node. |
| `over_budget` | The node has a slot free and cannot afford what would go in it: this channel's weight plus what is already admitted is more than `node.maxUnits`. | Raise `maxUnits` if the machine has the headroom, or move a *heavy* channel — the refusal carries which one is heavy. |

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

**The anchor is measured; the ratios are not.** `make scale-load` was run at the epic tip on
2026-09-14 and measured fifty channels of *one* shape — the reference channel — so it can say what a
reference channel costs and it cannot say whether a large video track really costs four times a small
one. The ratios below are therefore unchanged from the provisional set that shipped with the gate,
and they are unchanged deliberately: a ratio moved without evidence is worse than one that is honest
about being a considered guess. Treat the numbers as an ordering over channel shapes — what they have
to get right is that a channel costing twice another one weighs about twice as much — and never as
seconds, bytes or cores.

**What the measurement does tell you when you size a node.** On an arm64 Mac, twenty reference
channels settled at 275.2 MB RSS and fifty reached 730.6 MB — and the fifty-channel figure is a
**floor**, because the lane's eight-minute settle budget ran out before the reading ever came back
below its own peak, where twenty channels settled comfortably. Read "floor" as the settle rule of the
day rather than as the node: that rule could not end a wait on a process which stops growing *at* its
peak and hands no pages back, and **#150** has since given it a second exit — twenty-four consecutive
flat steps — and a twelve-minute budget.

**The re-run has been done, 2026-09-16, and 730.6 MB was a climb that then turned over.** Under the
new rule fifty channels **settled at 673.9 MB after 3m0s** — eight consecutive flat steps *and* a
reading back below the 714.6 MB peak the wait saw, which is the descending exit the old rule had no
way to reach. So the number to size against is 673.9 MB rather than 730.6, it is a settled reading
rather than a floor, and the sampler's own series agrees: 72.6 → 711.6 MB with the last quarter
(704.0) below the settled quarter (714.4). Twenty channels in the same run settled at 296.1 MB.
Per-channel RSS is still not linear — 296.1/20 is 14.8 MB and 673.9/50 is 13.5, against a positive
intercept — so the paragraph's own advice stands. Per-channel RSS is not linear in the channel count: the
fifty-channel point sits above the line through the twenty-channel point and a positive intercept.
So a `maxUnits` sized from a small measurement will be optimistic at the count you actually run, and
the honest move is to measure at the count you intend to operate at. CPU is the easy half — under
four thousandths of a core per channel at fifty, about a fifth of one core for the whole node.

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
| Input over UDP | `weightInputUDP` | 1 |
| Input over RTP | `weightInputRTP` | 2 |
| Input over SRT — measured 2026-09-16 (`make calibrate-weights`) | `weightInputSRT` | 2 |
| Input over eRTMP — measured 2026-09-16 (`make calibrate-weights`) | `weightInputRTMP` | 1 |
| Input over CMAF-Ingest — measured 2026-09-16 (`make calibrate-weights`) | `weightInputCMAFIngest` | 2 |
| **The reference channel**: HD video, one audio track, one UDP input | `ReferenceChannelUnits` | 14 |
<!-- END GENERATED -->

**Three of those eleven terms are measurements and one is still a guess.** The three contribution
inputs were calibrated on 2026-09-16 by `make calibrate-weights` — eight arms, each transport at one
channel and at twenty, one machine, one sitting, nothing else running — and all three moved off the
numbers they shipped with (SRT 3 → **2**, eRTMP 3 → **1**, CMAF-Ingest 2 → 2). The arithmetic and the
machine are in `internal/hub/cost.go`'s own comment; two readings belong here, because they are what
an operator sizing a node needs:

- **SRT costs about 2.2 times a UDP input's CPU and only 1.1 times its memory.** Encryption, the ARQ
  loop and the TSBPD queue are arithmetic on every packet and hold almost nothing. A node whose
  channels are all SRT will reach a CPU ceiling long before `maxUnits` says so.
- **CMAF-Ingest is the mirror image: about 2.4 times the memory and under a *third* of the CPU** —
  the cheapest transport this node has, on processor time. There is no transport-stream demux on
  that path at all; what it pays for instead is a long-running POST per track. A node of
  CMAF-Ingest channels is memory-bound.

`weightInputRTP` is the one input term nobody has measured: every channel the scale lanes run is fed
over UDP, so the RTP term has never been priced against it on any node. It is now the only guess in
the table.

The video term is bucketed by the bandwidth the track declares, and deliberately not by its
resolution: `resolution` is read only by the cold start and is empty on almost every real channel,
so a weight bucketed on it would put almost every channel in the cheapest class and understate
exactly the nodes this gate exists to protect. The bucket names are bitrate bands, not resolution
classes — a 1.8 Mbit/s 720p rendition of a ladder lands in the small bucket, which is right: what
the node pays for is bytes through the packager, the store and the origin.

There is no per-channel term for the preview decoder. `preview` is node-scoped by design — there is
one decode permit for the whole process — so a per-channel budget would be N budgets over one
resource, and there is no per-channel switch to read.

### What the node exports about itself

Two gauges, both node-level and both without labels. MON-12 asks for bounded cardinality and a
naming contract rather than for no labels at all, so this satisfies it without being what it
demands.
There is deliberately no per-channel units series either — that part is a design choice rather than
MON-12's doing, since a bounded per-channel series would satisfy it. The question an operator asks
here, can another channel land on this node, is answered by two numbers; fifty labelled ones would
answer nothing they do not.

```promql
fluxpackr_node_units_used     # what the admitted channels weigh, right now
fluxpackr_node_units_budget   # node.maxUnits, read from the live configuration
```

Both are generated on scrape, from the same snapshot admission reads and the same arithmetic it
uses, so the gauge and the refusal cannot disagree about how full the node is. `used` counts every
channel that was admitted, whatever it has done since — a failed channel included, because the fix
is to repair it and not to have the node hand its capacity away — and counts nothing for a refused
one. `budget` follows a SIGHUP that changes `maxUnits`, on the next scrape.

Neither is ever absent. A node whose budget is full and whose channels are therefore all refused is
exactly the case an alarm has to be able to see, and an absent series cannot be alerted on.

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
first. That is the intended behaviour and not a coincidence to be tuned away: the count is the
sizing an operator states, and the budget is what stops the count from being a lie.

---

## 10. Security posture

State this plainly, because the rules above assume a scrape reaches `/metrics` and that assumption
has a shape.

**The control listener is separate, and that is structural.** SEC-1 is expressed as a type: a node
has a public delivery listener and a control listener, and there is no way to write a configuration
that gives them one port. `/metrics`, `/healthz`, `/readyz` and `/api/*` are mounted on control and
nowhere else, enforced by handing each server its own handler and asserted by a negative test. The
public listener on `:8081` serves players and nothing else.

**The control listener has bearer authentication** as of MON-10 (#29).

**A bearer token is a machine credential, and that decides how the UI is reached.** `Bearer` is not
a scheme any browser prompts for — only `Basic` and `Digest` are — and this node has no login page,
no session cookie and no `?token=` fallback. So on a node with a token configured, typing the
address into a browser returns 401 for the page, for `/ui.css` and for the `<img src="/preview.jpg">`
inside it. There are exactly two supported ways to open MON-3's UI, and they are the two this
section already required for everything else:

1. **Behind a proxy that authenticates the human** and sets `Authorization` on the way through. This
   is the same proxy MON-8's first mode terminates TLS on, and it is where a login belongs: a session is a
   human-facing concern with its own lifetime, its own CSRF surface and its own audit trail, and
   putting one inside a media node would add all three to the process that packages the stream.
2. **On a node whose control listener has no token** — the loopback default (#44), reached directly
   or over a port-forward from a management host. This is the developer and single-operator case,
   and it is why the default bind is loopback rather than all-interfaces.

This was decided rather than inherited (#68). The alternative — a second credential path just for
the browser — was rejected because AD-1's guarantee is that **one** middleware guards the whole
control router and a route-tree walk proves it; a second scheme is a second thing that walk would
have to prove, on the node that must never stop packaging while someone is logging in.

**The UI's forms are inside that same guard, and the first way of reaching it is what makes them a
CSRF surface.** A proxy that authenticates the human holds a session cookie the browser sends with
*any* request to that origin, so a cross-site POST from a page the operator happens to have open
arrives here with the `Authorization` header on it exactly as a real submission does. The defence is
the one the transaction already required: every form carries a hidden `if_match` holding the current
`ETag`, and a transaction without a matching one is refused — an attacker who cannot read the page
cannot know the tag. `Sec-Fetch-Site` is checked as a second lock rather than the first — the
browser computes it from the two origins itself, so a proxy in the middle cannot make it lie, and a
script cannot set it.

**`Origin` is deliberately not compared against `Host`, and it is worth knowing why before somebody
adds the check back.** Behind a proxy, `Host` is not this node's identity: rewriting it to the
upstream address is `proxy_pass`'s default, so the browser sends `Origin: https://operator.example`
while the node reads `Host: 127.0.0.1:8080`. The two differ on every legitimate save, and comparing
them refuses the deployment the check exists to protect. This node has no configured public origin
to compare against instead. There is still no in-node session either, for the reason above: a
session would add a third thing to defend rather than replace any of these.

The 401 says all of this in its body. That body is a constant, identical for a missing header and a
wrong token alike, because a 401 that varies with what was presented is an oracle.

**It terminates TLS, and which of three ways is a per-listener choice** (MON-8). The public origin
and the control listener each take a `tls` block of their own, and neither inherits the other's —
an origin terminating at a CDN while the control listener terminates its own is a normal deployment
rather than an exception. The Enhanced RTMP and CMAF-Ingest doors take one on the same terms. The SRT
door is the one listener that does not: it is UDP, its encryption is the passphrase its handshake
negotiates, and a `tls` block on it is refused at load. It is also bound apart from the other four,
by the node's startup code rather than beside them, and before them, so a node that cannot take its
SRT port fails its start before anything else is serving.

| `tls` | What the node does | What it is for |
|---|---|---|
| absent | Binds plaintext, exactly as it did before the block existed | A delivery origin behind a CDN or a load balancer that terminates. The common case, not a degraded one. |
| `mode: "static"` | Loads `cert` and `keyRef` once, at bind | A certificate the deployment already manages. The key is named by reference and never appears in the document, in `/api/config`, or in an error (OPS-5). |
| `mode: "acme"` | Obtains and renews its own certificate through certmagic | A node facing the internet directly. Needs `domains`, `storage` and `email`; the loader refuses a document missing any of them. |

**TLS does not make the token optional.** SEC-1's credential is about who may call the control
plane and the handshake is about who may read the wire; a listener that terminates its own
certificate and has no `tokenRef` is still an unauthenticated control plane, and the node still
refuses to start with one on a non-loopback address — at startup and not in the loader, because a
bind address is a property of the socket about to be opened rather than of the document. Nothing
above changes the two ways the UI is reached.

**Minimum version is TLS 1.2, and HTTP/2 is negotiated rather than lost.** The one `*tls.Config`
that wraps the socket is also the one `http.Server` is given, and it lists `h2` — `http.Server`
configures HTTP/2 for a *nil* TLS configuration and, for a non-nil one, only when `h2` is in
`NextProtos`, so a listener built without that line would handshake, serve, and silently speak
HTTP/1.1 to every client that asked for h2.

**The cipher policy is Go's defaults, and that is a decision rather than an omission** (#367). No
listener sets `CipherSuites`, `static` and `acme` alike — certmagic's configuration sets none either —
so a node offers the default suites of the Go toolchain it was built with, which go.mod's `go` line
floors at 1.26. Those defaults move with each Go release, and that is the point of taking them. At Go
1.26 there is no RSA key exchange and no 3DES: TLS 1.2 keeps the ECDHE suites with AES-GCM,
ChaCha20-Poly1305 and AES-CBC-SHA, and TLS 1.3's three suites are not configurable at all. Two
settings would put the excluded suites back without a code change: `GODEBUG=tlsrsakex=1` or
`tls3des=1` in the node's environment, or a `godebug` line in go.mod. go.mod carries none, and no
source file carries a `//go:debug` directive, so check the environment your supervisor hands the
process. A handshake test pins the policy on both kinds of listener: a TLS 1.2 client offering only
an RSA key exchange, or only 3DES, is refused, and one offering ECDHE is served.

**`email` is not optional either, and the reason is not the obvious one.** It is the address the CA
warns about expiry at, which is this alarm's out-of-band half — but it is *refused* rather than
merely recommended because of what certmagic does without one. With no contact and no account in
storage, its synchronous obtain prompts for an address on **stdin**. Under a supervisor stdin is
closed, so the prompt reads end-of-file and certmagic carries on with an account that has **no
contact at all**: the first start succeeds, and the CA has nowhere to send the expiry warning, which
nothing on the node reports. Run from a terminal, the same prompt waits for someone to type.

**Storage is not optional under `acme`, and the reason is a rate limit.** `tls.storage` is where the
ACME account key and the issued certificate persist. A node without it writes both under whatever
directory the process started in, finds neither on the next deploy, and **orders a new certificate**
— so the symptom is not a failed start, it is a CA that stops answering weeks later. A restart of a
node with storage places **no order**: the certificate is read from disk, and orders are what a rate
limit counts. It is not silent towards the CA — ARI and OCSP stapling are left on, so a restart may
still fetch an OCSP staple and ask for renewal information — but neither of those is rate-limited
the way issuance is.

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
and seven days is simply notice.

**The gauge is exported for every terminating listener, `static` and `acme` alike.** That is
deliberate. A static certificate expires too, and the process that was supposed to replace it is not
this one — which is the case where nobody is watching.

**What to do.** Read `fluxpackr_tls_renewal_failures_total{listener}` first: it is the leading
indicator, and its value separates the two shapes of this incident. Non-zero and climbing means the
node is asking and the CA is refusing — check the HTTP-01 path, which is the CA dialling port 80 on
each of `tls.domains` and reaching this node's challenge port, and read certmagic's own lines in the
node's stderr for the CA's reason. Zero means nothing is even trying: on `acme` that is a node that
has not restarted since the certificate was issued and whose maintenance goroutine is gone, and on
`static` it is a deployment that stopped renewing. Either way the last resort is the same — obtain a
certificate out of band and restart the node with `mode: "static"` pointing at it, which costs one
drain and no CA round trip.

**What not to do.** Do not delete `tls.storage` to "start fresh". A node with an empty storage
directory asks the CA for a new certificate and a new account, which is the request most likely to
be the one the rate limit refuses, and it discards the certificate that is still valid for seven
more days.

Prometheus scrapes the control listener, so the scrape carries the token and inherits all of the
above.

---

## 11. SLOs

Three objectives, each with the window it is measured over and the error budget that follows from
it. All three are stated for a **single-node standalone deployment**, which is M2's only profile —
multi-node HA is Milestone HA, and the availability number in particular is one a second node would
change substantially.

The measurement window is **28 days, rolling**, for all three. Twenty-eight days is four whole weeks,
so a weekly maintenance pattern contributes the same number of events to every evaluation of the
window — a calendar month does not have that property, and an SLO whose value depends on which month
it is measured in is an SLO nobody trusts.

### SLO 1 — channel availability

**A channel is available at an evaluation instant if every declared track's worst freshness over the
preceding five minutes stayed under 12 s** — the same 6·`d` bound [A5](#a5-a-track-stopped-producing)
pages on. Slate counts as available: the manifest advances, the player does not stall, and the
audience is being served, and an outage upstream is not this node failing. Rules evaluate once a
minute, so 28 days is 40,320 evaluations.

Measured from the recording rule in `deploy/alerts.yaml`:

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
(≈52 minutes a year). This node cannot honestly promise that in M2, and the reason is arithmetic
rather than modesty: there is no second node. A rolling deploy on a standalone node costs the drain
plus process start — a cold start to a channel in FILLER with both tracks filling was measured at
11 s from the process starting. Budget the drain at its deadline (`listeners.drainTimeout`, 30 s by
default) rather than at what it usually takes: the drain itself is milliseconds when nothing is in
flight and is bounded by the slowest delivery response still going out, so a node with one stalled
reader spends the whole deadline and a node with none spends none of it. That is roughly 45 seconds
of budget per deploy at the pessimistic end. Forty minutes affords about **53 deploys in 28 days**, which is a real release cadence with room left for one genuine
incident. At four nines the same budget would be four minutes and a single deploy would spend a
tenth of it. Promise 99.99 % when Milestone HA lands a second node and a deploy costs nothing.

### SLO 2 — segment-availability latency

**How long after a segment's nominal end on the wall-clock grid the origin will answer 200 for it.**

It reads the same series SLO 1 does, at a tighter bar, and the pair is deliberate: 12 s asks *is this
channel producing at all*, 4 s asks *is it producing on time*. A channel can miss this objective for
a week without missing the one above it, and that is exactly the distinction — a late origin and a
dead one are different incidents with different responses.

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
that does not exist, and adding one is MON-11's business, not this task's.

### SLO 3 — time to recover to slate

**From the last real media unit on a track to the first published filler segment standing in for
it.** This is the objective that says how quickly a dead input stops being a dead channel.

| | |
|---|---|
| **Target** | 99 % of filler spans open within 6 s (3·`d`) |
| **Window** | 28 days, rolling |
| **Error budget** | 1 % of spans |

**Why 3·`d`.** The machine's own arithmetic is `lossTimeout` (2·`d`) plus up to one detector tick,
and the detector polls twice a segment, so the worst case is 2.5·`d` = 5 s. That is not a
derivation from first principles — it was measured, at 4.09, 4.22, 4.24, 4.31 and 5.03 s against a
2·`d` of 4 s, and the 5.03 s reading is 2.5·`d` almost exactly. Three segment durations leaves half a
segment of headroom over the worst measured reading, and is still well inside a player's buffer.

**What this SLO does not mean.** It is about how fast the *signal* recovers, not about whether
anything was lost. Nothing is: the fill backfills from where the media stopped rather than from the
tick that noticed, so the timeline span is dated at the loss instant — measured 4.04 s to 4.91 s
*before* the decision that opened it — and at the derived loss timeout the published output contains
no hole at all. A breach of this SLO is a slow detector, not a gap.

**How it is measured, and this is a real limitation.** Not from Prometheus. `channel_state` reaching
`FILLER` is a scrape-quantised edge and the objective is finer than the scrape interval. The
measurement is the timeline: `filler.opened` carries a grid-boundary instant, the last real unit is
recoverable from the preceding `segments_produced` cadence, and the difference is the number. **This
objective cannot be turned into an alerting rule from the M2 metric surface**, which is why no rule
above claims to protect it. [A1](#a1-channel-wholly-on-filler) protects the outcome — a channel that
did not recover to slate reads `DEGRADED` and trips [A5](#a5-a-track-stopped-producing) — but not the
latency.

---

## 12. Deploying the rules

```bash
promtool check rules deploy/alerts.yaml     # syntax and PromQL, offline
```

`make check` runs two gates over this file. The name-check tests in
`internal/monitor/alerts_test.go` are about names: every series a rule reads is exported, and every
rule reaches its section here. `make alerts-test` is about arithmetic: it runs
`promtool test rules deploy/alerts_test.yaml`, which evaluates the rules over synthetic series and
fails when a rule fires where a case says it must not, or stays silent where a case says it must
fire (#394). A change to a rule's expression, threshold or `for:` owes a case there that goes red
without it. The promtool it runs is built from the Prometheus module the Makefile pins, once per
user rather than per clone, so the gate still needs nothing beside the Go toolchain; the Makefile's
comment on the target says where the binary lives and why.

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

A drain is what a rolling deploy does instead of a kill, and `docs/user-guide.md` section 9 is the
deploy decision it belongs to. This section is the phases, what each one waits for, and what an
overrun costs.

A drain is three phases inside one `listeners.drainTimeout`, and the order is what makes it
watchable rather than merely fast:

| Phase | What finishes | Log |
|---|---|---|
| 1 delivery | the segment responses already going out | `readiness failing; draining` opens the window |
| 2 channels | each channel finishes the position it is writing, then stops | `timeline event … interval.closed reason=channel-stopped` |
| 3 control | the control listener itself | `drained`, or `drain deadline expired` |

**Phase 2 waits, and it is meant to.** A channel is asked to finish the segment it has in flight
before it is cancelled (NFR-13, #52), so the phase takes **up to one segment duration** — plus
however far the media is behind the wall clock, which on a live encoder is a fraction of a second —
rather than the microseconds a cancellation took. What it is *not* bounded below by is a segment
duration's half: **the phase is however much of the position was left when the signal landed, and on
a real deploy a signal lands anywhere in one.** Measured on the two-second fixture across two
encoders: 0.5–2.8 s, every one of them a completed position. So a deploy that timed one drain and a
deploy that timed the next are not comparing the same quantity, and neither is a fault.

The one place that spread is not a spread is the live lane, because it chooses where its signal
lands — and *which instrument it chooses with* is the whole of the difference. Aimed at the live
edge of an LL-HLS playlist, ten consecutive runs came in at 0.46–1.06 s: a playlist lists the
position being *written*, and the packager is 242–880 ms behind the wall clock before the playlist
is a further 0.12–1.23 s behind it. Aimed at `fluxpackr_segments_produced_total`, which the packager
moves at the instant it completes a position, ten consecutive runs came in at **2.409–2.436 s**. The
lane now holds the phase between one second and two segments. Channels wait in parallel, so a node
with fifty of them takes no longer than a node with one.

One row the wait *can* leave behind: if the media was a whole segment or more behind the wall clock
when the boundary completed, the closing run records one `segments.missing` row per track for the
grid cell the clock had already moved into — a cell nothing wrote and nothing will. On an encoder
that keeps up it records none, and that is the ordinary deploy; the restart that resumes marks the
seconds it was down as a gap of its own either way (user guide §9.3).

**SIGHUP is not SIGTERM here.** Only the node drain waits for a boundary. A config reapply stops the
channels it removes, and the ones it rebuilds ahead of a start, restart or reject, **at once** — the
cancellation that was always there, with the in-flight position concluded short. That is deliberate
and it is the same argument a reconfiguration makes: a rebuild is a new Configuration whose media is
already arriving, so waiting would delay it by up to a segment on a channel that is staying on air,
and a removed channel has nobody to finish the position for. It is also what keeps a reapply quick —
those stops run one after another, inside the same `drainTimeout` the whole node has, so a boundary
wait would cost a segment duration per edited channel and then spend what was left failing the rest.
So: a rolling deploy ends its channels on whole segments; an operator edit does not, and neither
takes longer than it did before.

Phase 2 is only longer than a segment duration when a channel cannot reach a boundary: a track whose
input has died is concluded by the deadline backstop instead, up to three segment durations after the
position began, and a channel in that state may still be stopping when `drainTimeout` expires. That
is the overrun below, with `phase=channels` — and it is bounded, because the deadline still cancels.
**`drainTimeout` is the only bound the stop has.** There is no graceful-stop duration of its own
beside it — nothing caps phase 2 at a segment and some slack — so the backstop and the drain deadline
are the two things that end a channel that cannot reach its boundary.

**Size `drainTimeout` against that**, not against the old behaviour: a deadline shorter than a
segment duration simply gets the old one back — the position is cancelled mid-write and concluded
short — and the node still exits on time. What it does not get back is the seal: a channels phase
that overruns skips `sealOpenPacks` altogether, so this run's open packs stay footerless, the next
start's sweep reclaims them, and the last partition's positions come back as gaps inside the window
the resumed run advertises — `EXT-X-GAP` in HLS, a break in the DASH timeline — still counted in
the depth, no longer served. A drain too short for phase 2 is closer to a kill than to a drain. The
schema default is 30 s against segment durations of a few seconds, so the default has room; the live
fixture runs 6 s against `d = 2 s`.

**The control listener is drained last, and that is a promise you can use.** `/readyz`, `/metrics`
and `/api/streams` keep answering through phases 1 and 2, so a draining node can be *polled* rather
than inferred from its disappearance — and phase 2 is now long enough to poll during. Readiness is
still *advice to a load balancer* rather than something to watch a deploy by.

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
  lost by the overrun itself: the position is concluded short exactly as a cancelled one always was.
  Expect the log to end mid-teardown, though — the process does not wait for the cancelled channel
  past the deadline, so fewer `segment.concealed` rows than tracks and no `interval.closed` line for
  that channel is what a too-short deadline looks like, not a second fault.
- `phase=control` — an operator's own client is mid-request against the control listener, most
  often a stalled `POST /api/config`. Harmless, and the shortest thing to fix.

Without the phase the only available reading is "raise `drainTimeout`", and in two of the three
cases that is the wrong move.

**Size `drainTimeout` for the seal, not only for the exit.** A deadline too short for the channels
phase skips the pack seal, so the run's last partition comes back footerless, the next
start's sweep reclaims it, and its positions come back as gaps inside the window the resumed node
advertises — a drain that overruns keeps less than one that finishes.
