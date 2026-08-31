// ADR-0011's channel layer: the operator-authored, control-plane description of
// a channel, and the templates channels are built from.
//
// The naming guard is normative here. This is a *ChannelConfig* — never
// "configuration" unqualified, never "profile", never "settings". A
// "Configuration" is the media-plane packaging identity of ADR-0004 (configID),
// derived from the stream at runtime, and it has no representation in this
// package at all.
package schema

#ChannelConfig: {
	// template names a #ChannelTemplate this channel is built from. The
	// template's fields are applied underneath the channel's own — the same
	// leaf-wise precedence the built-in/file/flag chain uses, one layer lower —
	// so a channel overrides exactly the fields it restates.
	//
	// Unresolved template names are a validation error rather than an empty
	// layer: a typo that silently produced a default-configured channel is the
	// failure mode ADR-0011's transactional apply exists to prevent.
	template?: string

	// heartbeatInterval is how often the channel's source reports that it is
	// alive. At M0 the null source has nothing else to report, so this is the
	// cadence /api/streams' heartbeat_age_ms and the per-channel Prometheus
	// gauge move at.
	//
	// The default lives here rather than in defaults.cue, for the same reason
	// #Postgres.leaseTTL's does: the built-in layer is a data document, and a
	// data document cannot carry a default for a field inside a map whose keys
	// only the operator knows.
	// A non-positive cadence panics time.NewTicker where the source registers
	// it, which the per-channel recover boundary turns into a restart storm
	// ending in a terminal failed — so a typo has to fail at load time instead.
	// CUE cannot compare duration strings, so the loader bounds every duration
	// field on the decoded value (see checkDurations).
	heartbeatInterval: *"5s" | #Duration

	// inputs are the single-program transport streams this channel binds, keyed by
	// a name the operator chooses (ADR-0012). A pre-encoded ABR ladder is N of
	// them; the simplest channel is one carrying video and audio.
	inputs: [string]: #Input

	// segmentDuration is the grid's d: segment N covers [d·N, d·(N+1)) since the
	// grid's origin (TIME-1). The default matches common broadcast GOP cadences —
	// 48@24, 50@25 and 60@30 all land exactly — and gives reasonable live latency
	// without low-latency delivery.
	//
	// Editing it is a new Configuration: a new grid, a new storage namespace, and a
	// restart through the existing reconcile path.
	segmentDuration: *"2s" | #Duration

	// chunkDuration is the CMAF chunk target: one moof plus mdat per chunk
	// (PKG-2). It is delivery-only — each chunk becomes readable at the live edge
	// the moment it is appended, and the store coalesces the chunks into one
	// stored fragment when the segment completes — so this is the edge-freshness
	// knob even before low-latency manifests exist.
	chunkDuration: *"500ms" | #Duration

	// window is the live window the manifests advertise: DASH's
	// timeShiftBufferDepth and the HLS sliding-window length are this same value.
	// It also sizes the RAM ring, so an operator sizes nothing else — ring size and
	// spill retention are derivable, and three numbers to keep mutually consistent
	// by hand is two too many.
	window: *"60s" | #Duration

	// startPolicy is what to do when a declared track's input never arrives at
	// channel start. strict rejects the channel naming the track, because the most
	// common cause at start is a config error — a typo'd group, a wrong port — and
	// surfacing that beats going on air with a silently thinner ladder.
	//
	// Mid-stream behaviour is not configurable: a track lost while running always
	// continues degraded on the rest (ADR-0012).
	startPolicy: *"strict" | "degraded"

	// anchorSource is how the channel establishes its PTS-to-grid map (ADR-0002).
	// The full hierarchy ships as vocabulary so a later source needs no schema
	// change, but M1 implements arrival-time only and declaring another is a
	// validation error rather than a silent fallback.
	anchorSource: *"arrival-time" | "cmaf-ingest-tfdt" | "temi" | "smpte-timecode" | "coordinated-external"

	// Positivity of the durations above, and the relation between chunkDuration
	// and segmentDuration — a chunk target longer than a segment can never be
	// met, because the segment closes first — are checked by the loader rather
	// than asserted here: CUE cannot compare duration strings without a hidden
	// assertion whose failure names the assertion instead of the field, and the
	// loader can say both things in the operator's words.
}

// #ChannelTemplate is a reusable ChannelConfig that channels are built from
// (ADR-0011) — the mechanism M6's FAST templates and fleet-wide channel
// definitions reuse.
//
// A template is not itself a channel: it names no template of its own. M0
// resolves exactly one layer, and a chain would need a cycle check that no
// requirement has asked for.
#ChannelTemplate: #ChannelConfig & {
	template?: _|_
}
