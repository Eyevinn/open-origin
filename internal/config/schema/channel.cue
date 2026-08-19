// ADR-0011's channel layer: the operator-authored, control-plane description of
// a channel, and the templates channels are built from.
//
// The naming guard is normative here. This is a *ChannelConfig* — never
// "configuration" unqualified, never "profile", never "settings". A
// "Configuration" is the media-plane packaging identity of ADR-0004 (configID),
// derived from the stream at runtime, and it has no representation in this
// package at all.
package schema

import "time"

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
	heartbeatInterval: *"5s" | #Duration

	// A non-positive cadence panics time.NewTicker where the source registers
	// it, which the per-channel recover boundary turns into a restart storm
	// ending in a terminal failed — so a typo has to fail here instead. CUE
	// cannot compare duration strings, so the bound is asserted on the parsed
	// value in a hidden field; see the loader for how it is reported.
	_heartbeatIntervalPositive: time.ParseDuration(heartbeatInterval) & >0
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
