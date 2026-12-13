package monitor

import (
	"github.com/prometheus/client_golang/prometheus"

	"github.com/Eyevinn/open-origin/internal/config"
	"github.com/Eyevinn/open-origin/internal/hub"
	"github.com/Eyevinn/open-origin/internal/schedule"
	"github.com/Eyevinn/open-origin/internal/timing"
)

// The per-channel series are generated on scrape from the hub's snapshot rather
// than pushed by the hub as state changes. Two things follow, both of which
// matter more than the small cost of a snapshot per scrape:
//
//   - A series cannot go stale. A channel that stops being reported stops
//     existing in the export, instead of freezing at its last pushed value.
//   - internal/hub never learns that Prometheus exists. It publishes state; this
//     package decides what to say about it, which is the same split /api/streams
//     is on.
type channelCollector struct {
	channels ChannelStates

	lifecycle    *prometheus.Desc
	restarts     *prometheus.Desc
	heartbeatAge *prometheus.Desc
}

func newChannelCollector(channels ChannelStates) *channelCollector {
	return &channelCollector{
		channels: channels,
		lifecycle: prometheus.NewDesc(
			"open_origin_channel_lifecycle",
			"1 for the channel's current supervision lifecycle, 0 for the others.",
			[]string{"channel", "lifecycle"}, nil,
		),
		restarts: prometheus.NewDesc(
			"open_origin_channel_restarts_total",
			"Supervised restarts of the channel since it was admitted. It stops moving when the channel reaches the restart-storm limit, which is what makes a flapping channel and a given-up one distinguishable.",
			[]string{"channel"}, nil,
		),
		heartbeatAge: prometheus.NewDesc(
			"open_origin_channel_heartbeat_age_seconds",
			"Time since the channel's source last reported that it is alive. Absent until the first heartbeat.",
			[]string{"channel"}, nil,
		),
	}
}

// Describe delegates to Collect (prometheus.DescribeByCollect), so the
// descriptor list cannot drift from what Collect actually emits.
func (c *channelCollector) Describe(out chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(c, out)
}

func (c *channelCollector) Collect(out chan<- prometheus.Metric) {
	for _, state := range c.channels.Snapshot() {
		channel := string(state.ID)

		// Every lifecycle value gets a series, not only the current one. A
		// dashboard or an alert can then ask "is anything failed" without the
		// query depending on whether that state has ever been reached — a
		// missing series and a zero are very different things to alert on.
		for _, lifecycle := range hub.Lifecycles() {
			value := 0.0
			if lifecycle == state.Lifecycle {
				value = 1.0
			}
			out <- prometheus.MustNewConstMetric(
				c.lifecycle, prometheus.GaugeValue, value, channel, string(lifecycle))
		}

		// A counter rather than a gauge, even though it is read from a snapshot:
		// what an alert asks is rate(restarts_total[15m]), and a gauge would make
		// that expression wrong for a reader who never looks at this file.
		out <- prometheus.MustNewConstMetric(
			c.restarts, prometheus.CounterValue, float64(state.Restarts), channel)

		if state.Beating() {
			out <- prometheus.MustNewConstMetric(
				c.heartbeatAge, prometheus.GaugeValue, state.HeartbeatAge.Seconds(), channel)
		}
	}
}

// The reason values open_origin_units_unanchorable_total is emitted under (#1640).
const (
	unanchorableOffMap     = "off-map"
	unanchorableGOPOffGrid = "gop-off-grid"
)

// nodeCollector turns the node's own capacity arithmetic into series (OPS-1).
// It is a third collector rather than fields on the per-channel one because what
// it reports is not per-channel: how full this node is, is one fact about the
// node, and the whole point of the budget is that it cannot be recovered by
// summing a per-channel series — the weights are not exported, and they are not
// going to be: the question an operator asks of them ("can another channel land
// here") is answered by two numbers and not by fifty. That is a judgement about
// what is worth exporting and not a cardinality rule; MON-12 would permit a
// channel-labelled units series exactly as it permits the ones channelCollector
// below already exports.
//
// Both series are generated on scrape from the hub's snapshot and the live
// configuration, for the reason the per-channel ones are: a pushed value would
// keep reporting the budget of a document SIGHUP replaced.
type nodeCollector struct {
	channels ChannelStates
	configs  *config.Store

	unitsUsed   *prometheus.Desc
	unitsBudget *prometheus.Desc
}

func newNodeCollector(channels ChannelStates, configs *config.Store) *nodeCollector {
	return &nodeCollector{
		channels: channels,
		configs:  configs,
		unitsUsed: prometheus.NewDesc(
			"open_origin_node_units_used",
			"What the channels this node has admitted weigh, in the units of the cost model (internal/hub/cost.go). A channel that was admitted holds its units whatever it has done since — a failed channel included — because the operator's fix is to repair it, not to have the node hand its capacity to another channel. A refused channel holds none. No labels: this is a node fact, and the per-channel weights behind it are deliberately not exported at all — two numbers answer whether another channel can land here, and fifty would not answer it better.",
			nil, nil,
		),
		unitsBudget: prometheus.NewDesc(
			"open_origin_node_units_budget",
			"This node's node.maxUnits, read from the live configuration at scrape time so it follows a SIGHUP. Read beside open_origin_node_units_used it is what says whether another channel can land here; a channel that does not fit is refused over_budget and stays visible in /api/streams rather than running badly.",
			nil, nil,
		),
	}
}

// Describe delegates to Collect (prometheus.DescribeByCollect), the rule every
// collector in this file is under.
func (c *nodeCollector) Describe(out chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(c, out)
}

func (c *nodeCollector) Collect(out chan<- prometheus.Metric) {
	// The gate's own arithmetic, not a second copy of it: hub.Occupancy is what
	// admission asks, so the gauge and the refusal agree about how full this
	// node is, but while Snapshot shows a running leftover's record in place
	// of a record that never started: the gauge then counts the leftover's
	// weight and the gate the record's, which differ when a restart changed
	// the weight (hub.Hub.Snapshot, #2663).
	_, used := hub.Occupancy(c.channels.Snapshot())
	cfg, _ := c.configs.Current()

	// Both are always present, and neither is conditional on anything having
	// happened. "How full is this node" is a question a node can answer from its
	// first scrape, and an absent series would be unalertable in exactly the
	// case that matters — a node whose budget is full and whose channels are
	// therefore all refused.
	out <- prometheus.MustNewConstMetric(c.unitsUsed, prometheus.GaugeValue, float64(used))
	out <- prometheus.MustNewConstMetric(c.unitsBudget, prometheus.GaugeValue, float64(cfg.Node.MaxUnits))
}

// scheduleCollector exports each channel's schedule age (MON-5, #1294): how long
// ago its planned schedule was last read good, asked of the same table and on
// the same clock /api/streams' programme block is. It is generated on scrape for
// the reason the per-channel series above are, over the channels the hub runs and
// the schedule the live configuration declares for each.
type scheduleCollector struct {
	channels  ChannelStates
	configs   *config.Store
	schedules *schedule.Schedules
	clock     timing.Clock

	age *prometheus.Desc
}

// RegisterSchedules installs the schedule-age gauge over the node's channel
// snapshot, its configuration store, the table of schedules the Programme
// producer reads, and the node's one clock. It is a separate call for the reason
// RegisterNode is: all four are built after the metrics.
func (m *Metrics) RegisterSchedules(
	channels ChannelStates, configs *config.Store, schedules *schedule.Schedules, clock timing.Clock,
) {
	m.registry.MustRegister(&scheduleCollector{
		channels:  channels,
		configs:   configs,
		schedules: schedules,
		clock:     clock,
		age: prometheus.NewDesc(
			"open_origin_schedule_age_seconds",
			"Seconds since the channel's planned schedule was last read good: when a rewrite of its XMLTV file was last read and parsed. 0 for the hourly default, which reads nothing. Absent for an XMLTV file not yet read good. /api/streams serves the programme block stale once this passes twice the file's refresh.",
			[]string{"channel"}, nil,
		),
	})
}

// Describe delegates to Collect (prometheus.DescribeByCollect).
func (c *scheduleCollector) Describe(out chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(c, out)
}

func (c *scheduleCollector) Collect(out chan<- prometheus.Metric) {
	cfg, _ := c.configs.Current()
	at := c.clock.Now()
	for _, state := range c.channels.Snapshot() {
		_, _, observed, read := observedSchedule(c.schedules, cfg, state.ID, at)
		if !read {
			continue
		}
		out <- prometheus.MustNewConstMetric(
			c.age, prometheus.GaugeValue, at.Sub(observed).Seconds(), string(state.ID))
	}
}

// healthCollector turns the packager-health snapshot into series. It is a second
// collector rather than fields on the one above because the two read different
// sources: that one walks the hub's supervision snapshot, this one walks what the
// media stages reported (MON-11).
type healthCollector struct {
	health *Health

	doorRefusals  *prometheus.Desc
	recovered     *prometheus.Desc
	freshness     *prometheus.Desc
	state         *prometheus.Desc
	segments      *prometheus.Desc
	refused       *prometheus.Desc
	missing       *prometheus.Desc
	filled        *prometheus.Desc
	fillerStuck   *prometheus.Desc
	anchor        *prometheus.Desc
	dropped       *prometheus.Desc
	depth         *prometheus.Desc
	implausible   *prometheus.Desc
	dtsRepeats    *prometheus.Desc
	unanchorable  *prometheus.Desc
	missed        *prometheus.Desc
	reanchors     *prometheus.Desc
	thumbnails    *prometheus.Desc
	stateTime     *prometheus.Desc
	clockSkew     *prometheus.Desc
	avDrift       *prometheus.Desc
	trackOffset   *prometheus.Desc
	ingestJitter  *prometheus.Desc
	muxDelay      *prometheus.Desc
	inputActive   *prometheus.Desc
	ingestBitrate *prometheus.Desc
	ingestPackets *prometheus.Desc
	ingestRateAge *prometheus.Desc
	reordered     *prometheus.Desc
	recurrences   *prometheus.Desc
	dialRejected  *prometheus.Desc
	fetchFailed   *prometheus.Desc
	hedged        *prometheus.Desc
	srtLatency    *prometheus.Desc
	udpBuffer     *prometheus.Desc
	srtRTT        *prometheus.Desc
	srtDropped    *prometheus.Desc
	srtLost       *prometheus.Desc
	oneWay        *prometheus.Desc
	formatChanges *prometheus.Desc
	adoptions     *prometheus.Desc

	resident       *prometheus.Desc
	heldByCommit   *prometheus.Desc
	evictions      *prometheus.Desc
	timeShiftDepth *prometheus.Desc
	spillResident  *prometheus.Desc
	packs          *prometheus.Desc
	packsRefused   *prometheus.Desc
	spillReadFails *prometheus.Desc

	residual           *prometheus.Desc
	frameNoise         *prometheus.Desc
	jumpsWithinNoise   *prometheus.Desc
	identityViolations *prometheus.Desc

	invariantViolations *prometheus.Desc
}

func newHealthCollector(health *Health) *healthCollector {
	return &healthCollector{
		health: health,
		doorRefusals: prometheus.NewDesc(
			"open_origin_ingest_refusals_total",
			"Things a contribution door turned away, by transport and by reason, and what an hls-pull input refused of what it fetched. Ordinarily a connection: the two doors that answer one — ertmp and cmaf-ingest — refuse it outright. hls-pull has no door and no peer that pushed: the node fetched the object, so its refusals are a playlist or a segment the input would not use — a host its rule does not admit, a playlist over the byte or segment bound or one that does not parse, a selection the cap leaves without video, a first read that cannot bind or time the channel, a segment with no PDT (pdt-missing) or whose PDT is off the track's ticks or, on video, not within R of a whole segment duration (pdt-off-grid, judged per segment, steps between segments are not judged) on the hls-program-date-time anchor, a track the origin served nothing for three target durations (idle, once per silence; a refused segment was served, so it is not silence), and a segment refused for the door's own reasons. On the transport-stream transports (srt, udp, rtp) one reason is milder and says so in the runbook: unsupported-codec there is one elementary stream dropped for a codec this build cannot package, counted once per stream, with the input and its other tracks still on air (#191). It is the one refusal counter the contribution doors have, and it is node-level and not per-channel deliberately: a door is bound by the node, its refusals happen before, after and between the channels routed through it, and a connection refused at admission has usually not named a channel at all — a hostile one never will. The transport label is #Address's own vocabulary, so the series and the document use one word for the transport. The reason label is a closed set internal/ingest declares (MON-12); the shared door limiter contributes three of them — connections, when the door already holds as many as it may; attempts, when one source has tried too often inside the last minute; bytes, when one connection is delivering faster than it may before the demux — and each transport declares its own beside them in its own file. Neither label is ever a value the peer supplied: one attacker able to choose a label would be a thousand series. Absent until a door has refused something, so a node that refuses nothing exports nothing here rather than a wall of zeroes across a vocabulary that is mostly about other transports.",
			[]string{"transport", "reason"}, nil,
		),
		recovered: prometheus.NewDesc(
			"open_origin_spill_segments_recovered_total",
			"Whole segments the start-up sweep kept out of spill packs a previous run left with no commit footer, which it then committed (internal/store/reclaim.go, #2261). It moves once, at a start after a run that did not finish draining, and the WARN `a previous run left spill packs with no commit footer` beside it gives the packs and the bytes dropped. Node-level: a sweep knows directory names, not tracks. Absent until a sweep recovers a segment.",
			nil, nil,
		),
		freshness: prometheus.NewDesc(
			"open_origin_segment_freshness_seconds",
			"Time since the track last completed a segment. This is the primary liveness SLI: when an input goes away it moves within one segment duration of the last media the channel accepted, which a request histogram does not. Absent until the track's first segment.",
			[]string{"channel", "track"}, nil,
		),
		state: prometheus.NewDesc(
			"open_origin_channel_state",
			"1 for the channel's current content state, 0 for the others. Distinct from the supervision lifecycle: a channel can be running and producing nothing.",
			[]string{"channel", "state"}, nil,
		),
		segments: prometheus.NewDesc(
			"open_origin_segments_produced_total",
			"Segments the packager completed for the track, which a production-rate alert compares against the grid arithmetic.",
			[]string{"channel", "track"}, nil,
		),
		refused: prometheus.NewDesc(
			"open_origin_segments_refused_total",
			"Spans the archive would not take for the track, because the unit that opened them contradicted what the key already held. Non-zero means the input is producing timestamps the grid cannot honour — corruption upstream, not a fault here. The channel drops the span and keeps running (ING-12), so this counter is the only evidence it happened. Absent until the track's first refused span.",
			[]string{"channel", "track"}, nil,
		),
		missing: prometheus.NewDesc(
			"open_origin_track_missing",
			"1 while the track is declared and producing nothing, 0 while it is producing. The channel state says a ladder is degraded; this says which rendition, which is the next thing an operator needs and the one a channel-level gauge cannot carry.",
			[]string{"channel", "track"}, nil,
		),
		filled: prometheus.NewDesc(
			"open_origin_segments_filled_total",
			"Segments the slate generator produced for the track instead of the ingest (GEN-4). Read beside open_origin_segments_produced_total it is the share of a channel's output that was filler, per rendition — which is what a partial loss looks like from the outside: video's counter flat while audio's climbs. It is also the archive's expected shortfall, because a filler segment is never stored (ARC-2). Absent until the track's first filled segment.",
			[]string{"channel", "track"}, nil,
		),
		fillerStuck: prometheus.NewDesc(
			"open_origin_filler_max_duration_exceeded",
			"1 while the channel has been wholly on filler for longer than its configured maximum, 0 otherwise (GEN-7). This is the alarm an always-on channel needs and its own state cannot be: a channel serving slate is behaving correctly, and only the operator's threshold says when correct behaviour has gone on long enough to be a dead channel. Always present, so a channel that never reaches it is a zero rather than an absence.",
			[]string{"channel"}, nil,
		),
		anchor: prometheus.NewDesc(
			"open_origin_channel_anchor_nondeterministic",
			"1 while the channel's grid is pinned by an anchor source that is not reproducible on another node, 0 otherwise (ADR-0002). Arrival-time anchoring is the non-deterministic one: two NTP-synced nodes agree unless their arrival of the same IDR straddles a grid boundary, and then they differ by exactly one segment for the life of the anchor. Every other source in the hierarchy is in the stream and reads 0 — cmaf-ingest-tfdt numbers a fragment by its own tfdt over the segment duration (ING-14), which is a division of two integers the encoder chose, and hls-program-date-time numbers a pulled segment by its playlist's PDT, PDT − tfdt computed for every segment from the playlist and the segment's bytes alone, so two nodes pulling the same playlist compute the same positions (ADR-0015). So a 1 is the set of channels that cannot participate in byte-identical or dual-writer scenarios, and a 0 on a source that claims determinism is present rather than absent so that an alarm can compare it.",
			[]string{"channel", "source"}, nil,
		),
		dropped: prometheus.NewDesc(
			"open_origin_dropped_units_total",
			"Units lost on the edge. NFR-3 gives the two transport edges opposite policies: on ingest-demux a bounded window drops with gap accounting and a non-zero count is normal, and on demux-trunk dropping is forbidden and a non-zero count is a bug. Every other edge is one stage's deliberate discard, the cost of an event that has a signal of its own, and a climb with no such event beside it is worth a ticket (#658). Each of those eight stage edges is counted per track: one series for every track the channel declares, present at zero until something is dropped, and never one under track=\"\" (#768) but for ts-ingest's allowlist series, below. The two transport edges keep one series each, under track=\"\", because a datagram or a transport packet belongs to no track. A unit on a stage edge is one access unit of its track, so a track's count converts to seconds by that track's own frame duration: one over the frame rate for video (40 ms at 25 fps, 16.7 ms at 60 fps), and the codec's samples per frame over the sample rate for audio (21.3 ms for AAC's 1024 samples at 48 kHz). Summed over track, the count mixes those durations and reads as a trend rather than as seconds. A stage edge that moves in every five-minute window for half an hour is media being discarded continuously, which is a ticket (runbook A28). timing-reanchor is media the anchoring stage discarded at a re-anchor because no Interval could place it — what the pacer was holding ahead of the clock for the anchor it abandoned, units of the anchoring run ahead of its IDR, a closed Interval's tail arriving late, and audio mapping below the new anchor — so it moves with open_origin_reanchors_total, by up to about a segment of media each time, or with an audio track's own re-map (#233), which that counter does not count (#645), or with a late return, after a cut, a stall or a fill, whose IDR stays on the map in force (#1421), which opens no Interval and moves no re-anchor counter, and which drops the video ahead of the first IDR the return delivers: under a GOP when that IDR is the return's first, more when it was lost, and no audio. timing is what the same stage discarded outside a re-anchor: when a channel's pipeline ends — its input closing, or a stop, a reload that rebuilds it, or a node's shutdown cancelling it — what it still held (the pacer's media ahead of the clock, a held evidence run, and units waiting for a first anchor that never came); the leading partial GOP ahead of the first anchor; and any unit that maps below the first anchor before the channel's first re-anchor, which is mostly audio at a channel's start; and B-frames a timestamp step sent a position behind their own P frame, which it moved into the next position (#2019); a step back stays packager's. sink is a returning feed's media for a position the fill already wrote, media below a Configuration's handover, units past a graceful stop's boundary, and a track's units from a format epoch that cannot be packaged until one that can. packager is the rest of a position GEN-8 cut short at a hole or at a re-anchored IDR, and a position whose head was lost, each beside a segment.concealed row or a missing span, and, at a re-anchor, the new run's media, video and audio, for the position the closed Interval still holds (#765). packager also counts a unit for a position the track has already settled while a later one is open, logged once per position as a refusal (#869). cmaf-ingest is what a CMAF-Ingest session still held when it closed — its channel stopping or restarting, a restarted channel taking its route over (#556), or its input reported lost — with the rest of any fragment a POST was delivering into it. ertmp-ingest and ts-ingest are the same for the other doors, Enhanced RTMP and the transport-stream doors (UDP, RTP and SRT): the access units a branch had already taken from its transport and not yet forwarded when its channel stopped, restarted or was rebuilt by a reload, which a channel whose trunk was not reading at that instant leaves behind (#827), so each moves with one of those and never on its own. hls-pull is what an hls-pull input decoded and never offered: a segment whose fetch completed after its position's deadline, dropped whole, one whose deadline had passed before it was requested among them (#1286), a segment's units that repeat media its track already offered, after a backward PDT step (#1249) or an audio segment whose millisecond PDT rounds it early (#1314), and what its session still held when it closed; a segment the origin never served has no units and is counted on open_origin_pull_fetch_failures_total instead (#1248). ts-ingest also counts, under track=\"\" since a datagram is no track's, each datagram a UDP or RTP input with allowSources, unicast or multicast, receives from an address its list does not name (#826): that series moves on its own, with whoever sends to the port. On ingest-demux the unit is not uniform: the reorder window counts whole datagrams — a sequence number that never arrived, or one that arrived too late to be placed — and a datagram carries seven transport packets in the standard framing, while the demuxer below it counts one unusable transport packet, or one datagram that is not a transport stream at all, as one. A datagram that arrives after the reorder window has already declared its gap lost is counted twice, once as the gap and once as late. On RTP and SRT a datagram lost outright is also counted more than once: once as the gap, and once for each track whose frame in progress it tore, which the demuxer drops at the continuity break that follows (#2279). Which of the two is climbing depends on which failure is occurring, so read the magnitude as a trend rather than as a measurement of loss. On a plain UDP input this series is close to blind to the wire: UDP carries no sequence number, so the reorder window has nothing to detect loss by and what is left here is malformed datagrams, demux errors and the frames a continuity break tore. Packets the network dropped are found one layer down by the demuxer, by the continuity counter: the frame in progress on a PID whose counter jumps is dropped and counted here, one unit per break that tore a frame, beside one WARN for the datagram that showed it (#2279). That is a lower bound on frames lost: a lost packet that held a frame's start loses the frame held before it and the next one, and counts one, and on audio the frame is a PES, which can carry several AAC frames. On every transport-stream input, a silence of over a second within one session, which the demuxer finds by the gap in arrivals (#252) whether or not the counter reads unbroken across it, drops the frame each track held when it went quiet and counts it here when the input resumes, at most one unit per track, beside one WARN for that gap (#2286). A shorter cut that took a whole multiple of sixteen packets off a PID leaves that counter unbroken and counts nothing, so a zero here is not evidence of a clean UDP wire.",
			[]string{"channel", "edge", "track"}, nil,
		),
		depth: prometheus.NewDesc(
			"open_origin_queue_depth",
			"What the edge is currently holding, in the unit that edge queues: on ingest-demux, datagrams in the reorder window plus bytes held by a frame in progress. Both terms are per transport and a transport that has neither reports 0 rather than being absent, so the series never changes its meaning between two inputs of one channel: a plain UDP reader holds no reorder window, since UDP carries no sequence number to reorder by, and so contributes only the part-built frame; an access-unit transport — one whose wire format already frames access units rather than transport-stream datagrams — has neither, and reads 0 while it is delivering media perfectly well. On demux-trunk the unit is different again and is documented by the series' own reading: it is the number of forwarders blocked waiting for the write chain, so one per input is the trunk keeping up and N sustained is the write chain being the bottleneck rather than the network.",
			[]string{"channel", "edge"}, nil,
		),
		implausible: prometheus.NewDesc(
			"open_origin_pts_implausible_total",
			"Units the anchoring stage refused to place because their own timestamps are corrupt: a PTS implying a grid position too far from its wall-clock arrival to be jitter, a PTS a whole segment or more from its DTS either way, a lone unit whose timestamp left the timeline its neighbours agree on by more than the drift tolerance (#727), or a unit on the decode time its track placed last that opens no new parameter-set epoch, on any input but Enhanced RTMP (#1702, #1715, #1786). Non-zero means the track is receiving corrupt timestamps upstream; the unit is dropped and the channel keeps running (ING-12). Absent until the track's first refusal.",
			[]string{"channel", "track"}, nil,
		),
		dtsRepeats: prometheus.NewDesc(
			"open_origin_ingest_dts_repeats_total",
			"Units the anchoring stage passed on although their track had already placed that decode time, on an Enhanced RTMP input (#1786). FLV counts in milliseconds on one interleaved stream, and a muxer that keeps it monotonic, as GStreamer's flvmux does by default, clamps a late frame's stamp up to the last one it wrote on any track, so distinct frames share one stamp, most often audio after a re-publish. The packager cannot write two samples at one decode time: an audio repeat is dropped there and counted on open_origin_dropped_units_total{edge=\"packager\"}, and a video repeat ends its position early, the rest covered by the filler policy. On every other transport such a unit is refused here and counted on open_origin_pts_implausible_total. A reading of the sender, not a fault: nothing pages on it. Absent until the track's first.",
			[]string{"channel", "track"}, nil,
		),
		unanchorable: prometheus.NewDesc(
			"open_origin_units_unanchorable_total",
			"Units the anchoring stage dropped although their timestamps agree with each other, because the track they arrived on may not move the channel's map and could not be given a map of its own either: a corroborated timeline shift, or a video leg whose keyframes left the band. It is not open_origin_pts_implausible_total and the two must not be read as one series: that counter says a track's timestamps disagree with when they arrived, which is a fact about the feed, while this one says they agree with each other — ADR-0008 corroborated them over the channel's debounce — and this node dropped the media anyway, which is a fact about the node. Two shapes reach it. A video leg other than the channel's reference video whose timeline left the reference's map is refused by design, because only the reference moves the map (ADR-0012): an encoder restarted alone, or keyframes that, having opened the positions the map gives them, have not for a segment, more than half a frame early or a frame of the leg's own or more late; one WARN names the leg and it recovers, with one INFO, when its keyframes open their positions again. A track with no random-access point of its own — audio, always — is given a per-track anchor instead (#233) and reaches this only when that anchor cannot be built: a unit with no arrival stamp or a channel on an inherited timeline, a track with no settled offset of its own or from any video track, a zero shift, or a rescale residue past the A/V skew bound. That is a defect on this node, not an encoder to fix. The units are dropped, the channel keeps running, and the affected track's span is covered by the filler. Both shapes count under reason=\"off-map\". reason=\"gop-off-grid\" is another refusal, one per track whose measured keyframe cadence does not divide segmentDuration (TIME-9, #1640): it fails the channel at once (runbook A14) rather than dropping units, so it counts the refusal and not the media, and A26 does not read it. Absent until the track's first refusal of each reason.",
			[]string{"channel", "track", "reason"}, nil,
		),
		missed: prometheus.NewDesc(
			"open_origin_segments_missed_deadline_total",
			"Positions the deadline backstop gave up on: segments the packager completed short because nothing closed them the ordinary way — a timer that actually fired, not a statistic derived after the fact (PKG-5). Since GEN-4 that is only the set the filler could not cover — an unfillable codec, a refused generator, a position older than the fill's backfill bound — so on a fillable channel at the derived loss timeout it counts at most one position per track per outage, and often none (#1033) — the one the cut landed in, which holds real media the fill may not overwrite, when the backstop is what completes it — and nothing after it, because the fill writes every later position before the backstop can reach it. A lossTimeout raised above the backstop's grace of two positions hands it the band in between as well, so it counts roughly (lossTimeout / d - 2) more per track; measured at lossTimeout 10s on a 2s grid, three to four per track per outage. It is flat only in the sense that it does not track the length of the outage. The ordinary case is open_origin_segments_filled_total climbing per track, beside open_origin_channel_state and open_origin_filler_max_duration_exceeded (MON-11). Absent until the track's first missed position.",
			[]string{"channel", "track"}, nil,
		),
		reanchors: prometheus.NewDesc(
			"open_origin_reanchors_total",
			"Intervals the channel opened under a broken anchor (TIME-8), by the cause the anchoring stage decided it on (#759): rebind a session that followed a lost one and came back on its old timeline (#471); timeline every other corroborated break — an encoder restart whichever way its timestamps begin again, over a torn session or not, a PCR break, a switch to another encoder, a parameter-set epoch, a frame rate that settled anew. Every cause is exported from 0. Sum over cause for the channel's re-anchors.",
			[]string{"channel", "cause"}, nil,
		),
		thumbnails: prometheus.NewDesc(
			"open_origin_thumbnail_failures_total",
			"Blank tiles in a channel's thumbnail sheets, by reason. budget, panic, decode and unsupported are preview's own reasons for a tile's decode, which takes the same decoder and permit as /preview.jpg (open_origin_preview_failures_total counts no tile); queue is a tile the thumbnail stage had no room to queue because the decoder was behind; no_idr is a tile position whose first packaged unit was not a random access point, which a healthy feed and the slate never produce. Every reason is exported from 0 on a channel that declares thumbnails. A blank tile discards no media and its sheet is still written, so it is not open_origin_dropped_units_total; a position that was never packaged is blank and counted nowhere (#481).",
			[]string{"channel", "reason"}, nil,
		),
		stateTime: prometheus.NewDesc(
			"open_origin_channel_state_time_seconds",
			"Seconds continuously spent in the current content state. The active state advances against the channel clock; inactive states are zero.",
			[]string{"channel", "state"}, nil,
		),
		clockSkew: prometheus.NewDesc(
			"open_origin_ingest_clock_skew_seconds",
			"Signed difference between the track's PTS-derived grid time and wall-clock arrival time, measured by the timing stage. An instantaneous distance and not an average: the value is the last unit this track placed, unsmoothed, so it carries that one unit's arrival stamp — and an access unit is not a fixed number of datagrams, so on a 1.5 Mbit/s transport an IDR's stamp lands behind an inter picture's, measured at 58 ms peak to peak across one feed. Two scrapes of this gauge divided by the time between them are therefore not a rate, which is worth saying because the result reads like one: that 58 ms is 16 ppm over an hour and 39 ppm over twenty-five minutes, on a feed whose clock has not moved at all. A source clock that is merely fast or slow walks it steadily away from zero, and nothing in the node corrects that (ADR-0008's 2026-10-12 addendum). Ahead it stops at about 30 s: the pacer refuses a unit leading the channel's newest arrival by more than that before it is reported here, so a track reads past 30 s only by how far its own arrivals trail that one, and once the refusals span half a segment the stage re-anchors, skipping the media it held, and the gauge restarts near zero (#1045).",
			[]string{"channel", "track"}, nil,
		),
		adoptions: prometheus.NewDesc(
			"open_origin_format_adoptions_total",
			"What the channel did about each format change, per track and per outcome (ADR-0008's response set). outcome is closed at three values: \"absorbed\" is a parameter-set change carried inband that altered no init-defining field, so the Configuration and its init stand and no boundary opens; \"adopted\" is one that altered an init-defining field, so a Configuration and a new init are announced; \"rate\" is a frame rate that settled at a new value, which opens a Configuration for a change no parameter set carries. Read beside open_origin_format_changes_total, which counts the same changes at the ingest edge where the outcome is not yet decided: changes without adoptions are changes the channel is still assembling, and adoptions without changes are the rate, which the demux never sees. Absent until the track's first adoption.",
			[]string{"channel", "track", "outcome"}, nil,
		),
		avDrift: prometheus.NewDesc(
			"open_origin_av_drift_seconds",
			"Absolute difference between the latest signed grid-minus-arrival skew of the reference audio and video tracks, the audio's read on its PTS and the video's on its DTS so picture reorder is not drift; arrival-time anchors only.",
			[]string{"channel"}, nil,
		),
		trackOffset: prometheus.NewDesc(
			"open_origin_track_offset_seconds",
			"Signed distance the node placed the track off the channel's timing reference track, later positive; the reference reads 0. On an arrival-time anchor, how far the track's map (a map of its own, or its video's it follows) places a timestamp from the reference's; on the hls-program-date-time anchor, how far the node moved the track off its own PDT (a video onto a whole segment, an audio by its session's latest video move, and unmoved when its input declares no video) less how far it moved the reference off its. The node's own placement: a source whose tracks are apart before the node is not in it, and every move off the source reads, a correction included (a map the node gave a track whose timestamps stepped alone, or a follow of a video whose timestamps stepped). Absent on cmaf-ingest-tfdt, where the node does not move its tracks. Absent until the track places a unit on a stage that reports it, and dropped on a Configuration replace until the new stage places it.",
			[]string{"channel", "track"}, nil,
		),
		residual: prometheus.NewDesc(
			"open_origin_ingest_pts_residual_seconds",
			"Each placed video frame's distance from the nearest slot on the grid's frame lattice, measured by the timing stage: side=\"early\" for a frame stamped before that slot, side=\"late\" for one after it or on it, so a clean feed fills side=\"late\"'s first bucket and nothing else. The lattice is the anchoring keyframe's, so a feed jittered by J reads up to 2J. Video tracks only, present at zero for each declared one from the channel's start; no source gives audio a lattice. A report and never a decision (epic #1254 decision 15). Being the distance to the nearest slot, it never exceeds half a frame (20 ms at 25 fps, 10 ms at 50), so a step is not visible in it. On arrival-time, a step on the reference video opens an Interval, counted on open_origin_reanchors_total{cause=\"timeline\"}, and one on another leg is judged against the band and refused when outside it, counted on open_origin_units_unanchorable_total (#1262); on an inherited timeline the encoder's timestamps are the positions and no step is judged (ING-14). A residual past 1 ms is noisier than RTMP's millisecond stamps (docs/runbook.md, Reading the input's shape).",
			[]string{"channel", "track", "side"}, nil,
		),
		frameNoise: prometheus.NewDesc(
			"open_origin_ingest_frame_noise_seconds",
			"A video track's frame-to-frame timestamp noise σ, estimated from the moving range of its residuals (the root of an EWMA, weight 1/256, about ten seconds at 25 fps, of half the squared difference between consecutive residuals): a step moves it once and jitter on every frame. 0 before the first frame and on a clean feed. When 3σ reaches half a frame the cut rule can no longer tell jitter from a jump on the track, and the node logs a WARN as it does and another as it falls back; the alarm has no series of its own (#1259).",
			[]string{"channel", "track"}, nil,
		),
		jumpsWithinNoise: prometheus.NewDesc(
			"open_origin_ingest_jumps_within_noise_total",
			"Jumps the timing stage judged on a video track that its noise band, 3σ/√N over the N frames judged, would have absorbed (epic #1254 decision 15's shadow counter). Each such jump still opened its Interval and is on open_origin_reanchors_total{cause=\"timeline\"}; this counts the evidence for gating on the band without changing a decision.",
			[]string{"channel", "track"}, nil,
		),
		identityViolations: prometheus.NewDesc(
			"open_origin_output_identity_violations_total",
			"Positions the packager wrote that broke one of the output's identities with no timeline row recording why, each beside a WARN (#1259): identity=\"tfdt-chain\" is a position whose tfdt is not the previous position's plus its duration inside one Interval (TIME-3); identity=\"extinf-sum\" is a position whose media is more than one frame off the EXTINF its row states (RFC 8216 §4.3.2.1). A position GEN-8 completed short, padded or spliced, and a re-anchor, break the chain by design and are not counted. Every declared track, both identities, from zero; any increment is a packager defect.",
			[]string{"channel", "track", "identity"}, nil,
		),
		invariantViolations: prometheus.NewDesc(
			"open_origin_timing_invariant_violations_total",
			"Units after which, and channel stops at which, the timing stage's state broke one of its invariants: the stage judges itself after each unit it takes, and once when it stops (abandon); counted once per judgement and invariant, the first while one anchor is in force (the stage's view of an Interval) beside a WARN (#1678). invariant is the ID internal/timing/invariants.go judges, A1 to E2. Exported only by a node with node.timingInvariants on, as the live lanes and field trials run, and then from zero for every invariant; nothing else changes. Any increment is a timing-stage defect.",
			[]string{"channel", "invariant"}, nil,
		),
		inputActive: prometheus.NewDesc(
			"open_origin_input_active",
			"Which of a redundant group's inputs is currently carrying the channel: 1 for the leg being forwarded, 0 for a standby whose units the arbiter is discarding (ING-13). One series per declared input, so it is bounded by the input count and nothing about it is per switch (MON-12). Present only for a channel that declared a standby; a single-input channel and a ladder of actives construct no arbiter and export none of this. A switch moves two series at one scrape and is also a open_origin_reanchors_total increment and one interval.opened row, so this is which leg is live and not how often the channel moved — the loss that caused a switch is what A2 and A5 already page on.",
			[]string{"channel", "input"}, nil,
		),
		ingestJitter: prometheus.NewDesc(
			"open_origin_ingest_jitter_seconds",
			"RFC 3550 interarrival jitter estimate for an RTP input. Absent for plain UDP and before a second RTP packet.",
			[]string{"channel", "input"}, nil,
		),
		muxDelay: prometheus.NewDesc(
			"open_origin_ingest_mux_delay_seconds",
			"How far ahead of the program clock a transport-stream input (UDP, RTP, SRT) sends its video: each frame's PTS less the PCR last read before its PES start, measured at the demux (MON-17). ffmpeg sends an IDR at its -muxdelay, 0.7 s by default, and the frames right behind a large IDR lower. Buckets are 0.05 s from 0.1 to 2 s. A break of the program clock (a signalled discontinuity or a lost packet on the PCR PID, a silence, a new PCR PID) drops the reference, and a frame is never measured across it; a 33-bit wrap is not a break. A frame presented before its PCR is a negative sample. No alert reads it. Absent until the input's first measured frame, and for an input that carries no transport stream.",
			[]string{"channel", "input"}, nil,
		),
		ingestBitrate: prometheus.NewDesc(
			"open_origin_ingest_bitrate_bps",
			"What one input was delivering when its meter's window last closed, in bits per second, an RTP input's RTCP excluded. It is a reading and not a live rate: an input that goes silent publishes no further reading, so the series holds its last value and open_origin_ingest_rate_age_seconds beside it says how long ago that was. Absent until the input has delivered a full window.",
			[]string{"channel", "input"}, nil,
		),
		ingestPackets: prometheus.NewDesc(
			"open_origin_ingest_datagrams_per_second",
			"Datagrams arriving on one input over the same window open_origin_ingest_bitrate_bps is measured on. Counted off the wire, an RTP input's RTCP excluded, before an RTP header is stripped or a reorder window holds anything back, so it is what the kernel handed over and not what reached the demuxer. It is absent — not zero — on an input whose transport has no datagrams at all, which is any transport whose wire format frames access units rather than transport-stream datagrams: a reading nobody took is an absence, and a zero there would read as 'no datagrams arriving' on an input that is delivering media. The bitrate series beside it is absent with it, from the same meter, for the same reason.",
			[]string{"channel", "input"}, nil,
		),
		ingestRateAge: prometheus.NewDesc(
			"open_origin_ingest_rate_age_seconds",
			"How long ago the input's meter last closed a window, at scrape time. This is what separates an input arriving at zero bits per second from an input that is not arriving at all: the bitrate series alone cannot, because a silent input stops publishing rather than publishing a zero.",
			[]string{"channel", "input"}, nil,
		),
		reordered: prometheus.NewDesc(
			"open_origin_ingest_reordered_packets_total",
			"RTP packets held out of order and later released when the missing sequence arrived.",
			[]string{"channel", "input"}, nil,
		),
		recurrences: prometheus.NewDesc(
			"open_origin_ingest_dts_recurrences_total",
			"Readings that the key a redundant group's merge continues a same-clock switch by was not unique on this track (#1096). The merge continues a switch by DTS equality inside its window, which is a key only while each DTS occurs once per track inside it; this counts the two ways it did not, whether or not a switch followed: a unit forwarded at a DTS the trunk already carried inside the window, input being the leg that forwarded it, and a leg taking the channel over while holding two copies of the trunk's last unit, input being the leg taking over. It measures an assumption under stress and not a loss: the merge does nothing different for it and nothing is counted as dropped, but around such a switch it may have taken new media for a repeat, and an encoder restarted more than once to one timestamp base inside the window is the shape that does it. A takeover that changes the Configuration opens it on a video random-access unit whatever its DTS, so that unit, and what follows it at or after its DTS, is not compared against what the track carried before it; a DTS below the opening, an encoder restarted to its base, is. Present only for a channel that declared a standby, and absent until the first reading.",
			[]string{"channel", "input", "track"}, nil,
		),
		fetchFailed: prometheus.NewDesc(
			"open_origin_pull_fetch_failures_total",
			"Requests an hls-pull input made that the origin did not serve, by input, by object and by reason (ADR-0015). It is not open_origin_ingest_refusals_total and the two must not be summed: that series counts what this node turned away, this one what the origin failed to serve, and the fix is on the origin's side. object is playlist, for a master or a media playlist, or segment, for a media segment or the EXT-X-MAP header it needs. reason is a closed set: http-5xx for a 5xx answer, http-4xx for any other answer that is not a success, timeout for a request not done within its bound — a segment still in time has its position's deadline alone (#1325); a playlist has the whole within the target duration (#1327), and a segment already past its deadline has its response headers within half the target duration and the whole within it — and connect for no answer at all — DNS, a refused or reset connection, TLS. A segment is retried every half target duration until its position's deadline, so one segment the origin never serves moves it by one or more; one whose deadline passed before its first request is requested once and moves it by at most one (#1286). It counts every failed request but one: a segment lying wholly on media its track already offered, a backward PDT step's overlap, given up at its deadline is not counted for the attempt that gives it up, since its units would have been dropped as overlap anyway; its earlier failed attempts are (#1361). Absent until the input's first failed request.",
			[]string{"channel", "input", "object", "reason"}, nil,
		),
		hedged: prometheus.NewDesc(
			"open_origin_pull_hedges_total",
			"Requests an hls-pull input sent again on a new connection because the first had no response headers after half the target duration, by input, by object and by outcome, which of the two answered (ADR-0015). The first request keeps its own bound and the first of the two to succeed is used. object is playlist or segment; outcome is fresh (the new connection's), shared (the first, late) or neither (both failed, and the first one's failure is on open_origin_pull_fetch_failures_total). fresh climbing is requests hung on the shared connection that a new one served; neither climbing is the origin or the object, which a new connection does not help.",
			[]string{"channel", "input", "object", "outcome"}, nil,
		),
		dialRejected: prometheus.NewDesc(
			"open_origin_ingest_dial_rejections_total",
			"Dials this node made as an SRT caller that the peer answered with a rejection, by input and by reason (#272). It is not open_origin_ingest_refusals_total and the two must not be summed: that series is this node's doors turning a peer away, this one is a peer turning this node away, and the fix is on the other side of the link. The reason label is a closed set internal/ingest maps the protocol's reject codes onto (MON-12) — encryption when one end has a passphrase and the other has none, passphrase when both have one and they differ, and the rest by the class of the code — so the peer's own number never becomes a label; the log line beside each dial names the exact code. The branch redials once a second, so a peer that keeps refusing climbs by about one a second. Absent until the input's first rejected dial.",
			[]string{"channel", "input", "reason"}, nil,
		),
		srtLatency: prometheus.NewDesc(
			"open_origin_ingest_srt_latency_seconds",
			"The TSBPD delay an SRT input's most recent connection negotiated, caller or listener (#272). SRT settles on the larger of the two ends' values, so this is what the input is actually running at and can differ from the latency this node configured. It holds its value across a disconnect and is replaced at the next connection. Absent until the input's first connection.",
			[]string{"channel", "input"}, nil,
		),
		udpBuffer: prometheus.NewDesc(
			"open_origin_ingest_udp_receive_buffer_bytes",
			"The receive buffer a UDP or RTP input's socket holds, as the kernel read it back at the input's last bind (#2266). The node asks for 4 MiB. Linux caps the ask at net.core.rmem_max without an error and reports double what it took (socket(7)), so a full grant reads 8388608 there and a default rmem_max of 212992 reads 425984; macOS reports what it took. A grant below the ask is logged once per input as the WARN \"udp receive buffer smaller than requested\". Absent until the input's first bind, and on other transports.",
			[]string{"channel", "input"}, nil,
		),
		srtRTT: prometheus.NewDesc(
			"open_origin_ingest_srt_rtt_seconds",
			"The smoothed round-trip time an SRT input's live connection measures, read from the connection at each scrape (MON-17). No alert reads it. Absent while the input has no connection.",
			[]string{"channel", "input"}, nil,
		),
		srtDropped: prometheus.NewDesc(
			"open_origin_ingest_srt_recv_dropped_total",
			"Packets an SRT input's receiver gave up on because neither they nor a retransmission arrived in time for its latency window, so TSBPD skipped them (TLPKTDROP): the library's own count, summed over the input's connections and read at each scrape (MON-17). A late or duplicate copy of a packet that did arrive is not counted. open_origin_dropped_units_total on ingest-demux counts the same gaps as the sequence numbers the reader never saw, except a hole ahead of a connection's first delivered packet, which only this family counts, and packets the library had delivered but dropped from its full read queue, which only ingest-demux counts. Absent until the input's first connection.",
			[]string{"channel", "input"}, nil,
		),
		srtLost: prometheus.NewDesc(
			"open_origin_ingest_srt_recv_lost_total",
			"Packets an SRT input's receiver found missing, whether or not a retransmission then recovered them (libsrt's pktRcvLossTotal), summed over the input's connections and read at each scrape (MON-17). A loss that was recovered in time costs nothing downstream; one that was not is also in open_origin_ingest_srt_recv_dropped_total. Absent until the input's first connection.",
			[]string{"channel", "input"}, nil,
		),
		oneWay: prometheus.NewDesc(
			"open_origin_ingest_oneway_latency_seconds",
			"An input's last arrival less the sender's wall clock the packet carried (MON-17): source rtcp-sr is an RTP input's RTCP sender report, which must arrive on the media port; source prft is a CMAF-ingest fragment's prft box, read only when its flags are 24 (a prft with other flags is not read). Only as true as the two hosts' clocks: both ends must be NTP-synced (TIME-10), and a stamp ahead of the arrival is not reported. It holds its last value. No alert reads it. Absent for SRT, UDP and hls-pull, and until the sender's first stamp.",
			[]string{"channel", "input", "source"}, nil,
		),
		formatChanges: prometheus.NewDesc(
			"open_origin_format_changes_total",
			"Parameter-set changes detected after the track's opening epoch. A reconnect's restated opening epoch is not a change.",
			[]string{"channel", "track"}, nil,
		),
		resident: prometheus.NewDesc(
			"open_origin_partition_resident_segments",
			"Segments the RAM ring currently holds for the track — the janitor's own ring fill (internal/store/partition.go), reported once a sweep has run, and summed over the track's Configurations while a retired one still holds segments after a reconfiguration. With a spill tier configured this is the hot tail (two partitions) and does not follow window; without one it is the whole window. Absent before eviction is configured for the channel or before the first partition roll, and again once the store has released the track's last namespace — which a failed or stopped channel reaches a window later even while its Configuration still declares the track, so the series goes while the track's counters stay.",
			[]string{"channel", "track"}, nil,
		),
		heldByCommit: prometheus.NewDesc(
			"open_origin_partition_held_by_commit",
			"Partitions the RAM ring keeps for the track past its hot tail because their pack's commit to the disk spill tier has not settled (#2307, #2322), reported at each sweep and summed over the track's Configurations. It is 0 in steady state: a commit stalled in its fsync keeps its partition, and every one above it, in RAM until the commit settles, so it rises by one per partition roll the stall outlasts, and open_origin_partition_resident_segments grows with it. It returns to 0 at the first roll after the commit settles. Absent when no spill tier is configured, and otherwise when open_origin_partition_resident_segments is.",
			[]string{"channel", "track"}, nil,
		),
		evictions: prometheus.NewDesc(
			"open_origin_partition_evictions_total",
			"Segments the janitor has dropped from the RAM ring for the track by evicting a whole partition in one pass (ARC-2) — never a per-segment delete, never a refcount. This is a ring eviction and not a loss: with a spill tier configured the ring keeps only the hot tail, so this counter climbs continuously while the segments stay served from disk (open_origin_spill_resident_bytes). It is open_origin_spill_packs_refused_total that says depth is being lost. Absent until the first eviction, the same rule open_origin_segments_refused_total is under.",
			[]string{"channel", "track"}, nil,
		),
		spillResident: prometheus.NewDesc(
			"open_origin_spill_resident_bytes",
			"Bytes the disk spill tier currently holds for the track — every pack it has committed and not unlinked (internal/store/spill.go), summed over the track's Configurations. Zero once the tier has looked at the track at all; absent when no spill tier is configured, and once the store has released the track's last namespace, as for open_origin_partition_resident_segments.",
			[]string{"channel", "track"}, nil,
		),
		packs: prometheus.NewDesc(
			"open_origin_spill_packs_total",
			"Packs the disk spill tier has committed for the track — one per partition roll, which is two a minute at the 2s segment default, not one per segment (ADR-0009). Absent until the first roll.",
			[]string{"channel", "track"}, nil,
		),
		packsRefused: prometheus.NewDesc(
			"open_origin_spill_packs_refused_total",
			"Packs the disk spill tier did not write for the track — the quota was full, or the write failed. The channel keeps packaging and the RAM ring keeps serving its hot tail, so this is the series that says seekable depth is being lost. Absent until the first refusal.",
			[]string{"channel", "track"}, nil,
		),
		spillReadFails: prometheus.NewDesc(
			"open_origin_spill_read_failures_total",
			"Reads of the disk spill tier for the track that failed for a reason other than a miss — a committed pack that does not read back, or one the volume would not open (internal/store/spill.go, ErrPackCorrupt). The viewer is answered 404 as for an evicted position (ADR-0012), so this is the series that tells a failing volume from eviction; the node logs one WARN naming each such pack. Absent until the first failure.",
			[]string{"channel", "track"}, nil,
		),
		timeShiftDepth: prometheus.NewDesc(
			"open_origin_time_shift_depth_seconds",
			"The janitor's retention arithmetic for this channel — resident partitions times the effective partition size, derived from channel.window and the segment duration and never less than the window itself by the rounding margin residentPartitions banks. So it states the depth the node is keeping *to*, not the depth it has managed to keep: a pack the disk tier refused does not move it at all, and open_origin_spill_packs_refused_total is the series that says seekable depth is being lost. It is the node's figure and not the ring's: with a spill tier the ring holds two partitions while the rest of the window lives in packs. This is the series a SIGHUP that changes window is verified against, and it moves on the next partition roll rather than at the reapply, while the manifests re-render against the new window on their next refresh and clamp @timeShiftBufferDepth on their own terms. Absent until eviction is configured for the channel and the first partition has rolled.",
			[]string{"channel"}, nil,
		),
	}
}

// Describe delegates to Collect (prometheus.DescribeByCollect) — the
// hand-kept 23-descriptor list this replaces had to match Collect by eye.
func (c *healthCollector) Describe(out chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(c, out)
}

func (c *healthCollector) Collect(out chan<- prometheus.Metric) {
	now := c.health.clk.Now()

	c.health.mu.RLock()
	defer c.health.mu.RUnlock()

	// The node-level series first, and outside the per-channel loop, because a
	// door's refusals belong to no channel: see Health.DoorRefused.
	for cell, count := range c.health.doorRefusals {
		out <- prometheus.MustNewConstMetric(
			c.doorRefusals, prometheus.CounterValue, float64(count), cell.transport, cell.reason)
	}
	if c.health.segmentsRecovered > 0 {
		out <- prometheus.MustNewConstMetric(c.recovered, prometheus.CounterValue, float64(c.health.segmentsRecovered))
	}

	for id, channel := range c.health.channels {
		name := string(id)

		// Every state gets a series, so "is anything degraded" is a query that
		// does not depend on whether the state has ever been reached.
		for _, state := range AllChannelStates() {
			value := 0.0
			if state == channel.state {
				value = 1.0
			}
			out <- prometheus.MustNewConstMetric(
				c.state, prometheus.GaugeValue, value, name, string(state))
			seconds := 0.0
			if state == channel.state {
				seconds = now.Sub(channel.stateSince).Seconds()
			}
			out <- prometheus.MustNewConstMetric(
				c.stateTime, prometheus.GaugeValue, seconds, name, string(state))
		}

		for track, at := range channel.produced {
			// Computed here rather than stored, and against the injected clock:
			// the age of the last segment is a question about now, and a stored
			// answer would be stale by exactly the scrape interval.
			out <- prometheus.MustNewConstMetric(
				c.freshness, prometheus.GaugeValue, now.Sub(at).Seconds(), name, string(track))
		}
		for track, count := range channel.segments {
			out <- prometheus.MustNewConstMetric(
				c.segments, prometheus.CounterValue, float64(count), name, string(track))
		}
		for track, count := range channel.refused {
			out <- prometheus.MustNewConstMetric(
				c.refused, prometheus.CounterValue, float64(count), name, string(track))
		}
		for track, absent := range channel.missing {
			value := 0.0
			if absent {
				value = 1.0
			}
			out <- prometheus.MustNewConstMetric(
				c.missing, prometheus.GaugeValue, value, name, string(track))
		}

		for track, count := range channel.filled {
			out <- prometheus.MustNewConstMetric(
				c.filled, prometheus.CounterValue, float64(count), name, string(track))
		}

		stuck := 0.0
		if channel.fillerExceeded {
			stuck = 1.0
		}
		out <- prometheus.MustNewConstMetric(
			c.fillerStuck, prometheus.GaugeValue, stuck, name)

		// Only once a generation has opened: before that the channel has no
		// anchor, and a series describing one would be a claim about arithmetic
		// that has not happened yet.
		//
		// The label is what the channel declared and the value is what the build
		// is doing about it, which is the whole point of the pair: arrival-time
		// is the one source in ADR-0002's hierarchy that is not reproducible on
		// another node (config.AnchorArrivalTime says why), and cmaf-ingest-tfdt
		// numbers a fragment by its own tfdt over d (ING-14,
		// m3-contribution AD-6) and reads 0.
		//
		// Present at 0 rather than absent, so an alarm can compare it — and a 1
		// under a source that claims determinism is then the reading that is a
		// fault: a channel that asked for the deterministic anchor and is not
		// running on it (docs/runbook.md A25).
		if channel.anchor != "" {
			nondeterministic := 1.0
			if channel.anchorDeterministic {
				nondeterministic = 0.0
			}
			out <- prometheus.MustNewConstMetric(
				c.anchor, prometheus.GaugeValue, nondeterministic, name, channel.anchor)
		}

		// Every declared edge, always. "Nothing has been dropped below the merge"
		// is the claim NFR-3 makes, and a series that appeared only once something
		// had been dropped could not be alerted on.
		// A stage edge's series is one per declared track (#768), and a
		// transport edge's is one, under track="".
		for _, edge := range AllEdges() {
			for track, count := range channel.dropped[edge] {
				out <- prometheus.MustNewConstMetric(
					c.dropped, prometheus.CounterValue, float64(count), name, edge, string(track))
			}
			out <- prometheus.MustNewConstMetric(
				c.depth, prometheus.GaugeValue, float64(channel.depth[edge]), name, edge)
		}

		for track, count := range channel.implausible {
			out <- prometheus.MustNewConstMetric(
				c.implausible, prometheus.CounterValue, float64(count), name, string(track))
		}
		for track, count := range channel.dtsRepeats {
			out <- prometheus.MustNewConstMetric(
				c.dtsRepeats, prometheus.CounterValue, float64(count), name, string(track))
		}
		for track, count := range channel.unanchorable {
			out <- prometheus.MustNewConstMetric(
				c.unanchorable, prometheus.CounterValue, float64(count), name, string(track), unanchorableOffMap)
		}
		for track, count := range channel.gopOffGrid {
			out <- prometheus.MustNewConstMetric(
				c.unanchorable, prometheus.CounterValue, float64(count), name, string(track), unanchorableGOPOffGrid)
		}
		for track, count := range channel.missed {
			out <- prometheus.MustNewConstMetric(
				c.missed, prometheus.CounterValue, float64(count), name, string(track))
		}
		for cause, count := range channel.reanchors {
			out <- prometheus.MustNewConstMetric(
				c.reanchors, prometheus.CounterValue, float64(count), name, string(cause))
		}
		for reason, count := range channel.thumbnailFailures {
			out <- prometheus.MustNewConstMetric(
				c.thumbnails, prometheus.CounterValue, float64(count), name, reason)
		}
		for track, skew := range channel.clockSkew {
			out <- prometheus.MustNewConstMetric(c.clockSkew, prometheus.GaugeValue, skew.Seconds(), name, string(track))
		}
		for track, outcomes := range channel.adoptions {
			for outcome, count := range outcomes {
				out <- prometheus.MustNewConstMetric(c.adoptions, prometheus.CounterValue,
					float64(count), name, string(track), string(outcome))
			}
		}
		if channel.hasAVDrift {
			out <- prometheus.MustNewConstMetric(c.avDrift, prometheus.GaugeValue, channel.avDrift.Seconds(), name)
		}
		for track, offset := range channel.trackOffset {
			out <- prometheus.MustNewConstMetric(c.trackOffset, prometheus.GaugeValue, offset.Seconds(), name, string(track))
		}
		for track, histogram := range channel.residuals {
			for side, label := range residualSides {
				count, sum, buckets := histogram.side(side)
				out <- prometheus.MustNewConstHistogram(c.residual, count, sum, buckets, name, string(track), label)
			}
		}
		for track, sigma := range channel.frameNoise {
			out <- prometheus.MustNewConstMetric(c.frameNoise, prometheus.GaugeValue, sigma.Seconds(), name, string(track))
		}
		for track, count := range channel.jumpsWithinNoise {
			out <- prometheus.MustNewConstMetric(
				c.jumpsWithinNoise, prometheus.CounterValue, float64(count), name, string(track))
		}
		for track, identities := range channel.identityViolations {
			for identity, count := range identities {
				out <- prometheus.MustNewConstMetric(
					c.identityViolations, prometheus.CounterValue, float64(count), name, string(track), identity)
			}
		}
		for invariant, count := range channel.invariantViolations {
			out <- prometheus.MustNewConstMetric(
				c.invariantViolations, prometheus.CounterValue, float64(count), name, invariant)
		}
		for input, rate := range channel.ingestRate {
			out <- prometheus.MustNewConstMetric(c.ingestBitrate, prometheus.GaugeValue, rate.Bits, name, input)
			out <- prometheus.MustNewConstMetric(c.ingestPackets, prometheus.GaugeValue, rate.Packets, name, input)
			out <- prometheus.MustNewConstMetric(c.ingestRateAge, prometheus.GaugeValue,
				now.Sub(rate.At).Seconds(), name, input)
		}
		for input, active := range channel.inputActive {
			value := 0.0
			if active {
				value = 1
			}
			out <- prometheus.MustNewConstMetric(c.inputActive, prometheus.GaugeValue, value, name, input)
		}
		for input, jitter := range channel.ingestJitter {
			out <- prometheus.MustNewConstMetric(c.ingestJitter, prometheus.GaugeValue, jitter.Seconds(), name, input)
		}
		for input, histogram := range channel.muxDelays {
			count, sum, buckets := histogram.cumulative()
			out <- prometheus.MustNewConstHistogram(c.muxDelay, count, sum, buckets, name, input)
		}
		for input, count := range channel.reordered {
			out <- prometheus.MustNewConstMetric(c.reordered, prometheus.CounterValue, float64(count), name, input)
		}
		for input, byTrack := range channel.dtsRecurrences {
			for track, count := range byTrack {
				out <- prometheus.MustNewConstMetric(c.recurrences, prometheus.CounterValue,
					float64(count), name, input, string(track))
			}
		}
		for input, reasons := range channel.dialRejections {
			for reason, count := range reasons {
				out <- prometheus.MustNewConstMetric(c.dialRejected, prometheus.CounterValue,
					float64(count), name, input, reason)
			}
		}
		for input, failures := range channel.fetchFailures {
			for failure, count := range failures {
				out <- prometheus.MustNewConstMetric(c.fetchFailed, prometheus.CounterValue,
					float64(count), name, input, failure.object, failure.reason)
			}
		}
		for input, hedges := range channel.hedges {
			for outcome, count := range hedges {
				out <- prometheus.MustNewConstMetric(c.hedged, prometheus.CounterValue,
					float64(count), name, input, outcome.object, outcome.outcome)
			}
		}
		for input, latency := range channel.srtLatency {
			out <- prometheus.MustNewConstMetric(c.srtLatency, prometheus.GaugeValue, latency.Seconds(), name, input)
		}
		for input, granted := range channel.udpBuffer {
			out <- prometheus.MustNewConstMetric(c.udpBuffer, prometheus.GaugeValue, float64(granted), name, input)
		}
		// Read here, at the scrape (#1663's decision). SRTConnection swaps a
		// read under the write lock this read lock excludes, and a read that
		// outlives its connection's close still answers.
		for input, reading := range channel.srt {
			stats, live := reading.now()
			if live {
				out <- prometheus.MustNewConstMetric(c.srtRTT, prometheus.GaugeValue, stats.RTT.Seconds(), name, input)
			}
			out <- prometheus.MustNewConstMetric(c.srtDropped, prometheus.CounterValue, float64(stats.Dropped), name, input)
			out <- prometheus.MustNewConstMetric(c.srtLost, prometheus.CounterValue, float64(stats.Lost), name, input)
		}
		for input, sources := range channel.oneWay {
			for source, latency := range sources {
				out <- prometheus.MustNewConstMetric(c.oneWay, prometheus.GaugeValue, latency.Seconds(), name, input, source)
			}
		}
		for track, count := range channel.formatChanges {
			out <- prometheus.MustNewConstMetric(
				c.formatChanges, prometheus.CounterValue, float64(count), name, string(track))
		}

		for track, byConfig := range channel.resident {
			out <- prometheus.MustNewConstMetric(
				c.resident, prometheus.GaugeValue, float64(sumOf(byConfig)), name, string(track))
		}
		for track, byConfig := range channel.heldByCommit {
			out <- prometheus.MustNewConstMetric(
				c.heldByCommit, prometheus.GaugeValue, float64(sumOf(byConfig)), name, string(track))
		}
		for track, count := range channel.evictions {
			out <- prometheus.MustNewConstMetric(
				c.evictions, prometheus.CounterValue, float64(count), name, string(track))
		}
		for track, byConfig := range channel.spillResident {
			out <- prometheus.MustNewConstMetric(
				c.spillResident, prometheus.GaugeValue, float64(sumOf(byConfig)), name, string(track))
		}
		for track, count := range channel.packs {
			out <- prometheus.MustNewConstMetric(
				c.packs, prometheus.CounterValue, float64(count), name, string(track))
		}
		for track, count := range channel.packsRefused {
			out <- prometheus.MustNewConstMetric(
				c.packsRefused, prometheus.CounterValue, float64(count), name, string(track))
		}
		for track, count := range channel.spillReadFailures {
			out <- prometheus.MustNewConstMetric(
				c.spillReadFails, prometheus.CounterValue, float64(count), name, string(track))
		}
		// Absent rather than zero until the janitor has actually run for this
		// channel: a depth of 0 would read as "no time-shift at all", which is
		// a claim about a ring that has not been asked to say anything yet.
		if channel.hasTimeShiftDepth {
			out <- prometheus.MustNewConstMetric(
				c.timeShiftDepth, prometheus.GaugeValue, channel.timeShiftDepth.Seconds(), name)
		}
	}
}

// sumOf is a per-Configuration gauge's one exported figure: the sum over the
// track's namespaces (#786).
func sumOf[K comparable](values map[K]int64) (total int64) {
	for _, value := range values {
		total += value
	}
	return total
}
