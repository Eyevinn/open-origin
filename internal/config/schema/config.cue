// The root of the configuration surface. MON-7's invariant is that no
// configuration exists outside this schema, so every later milestone adds a
// field to #Config and a file beside this one — CUE unifies a package's files
// natively, which is what keeps the growth additive instead of turning one
// monolith into a merge conflict.
//
// The definitions here carry constraints only. Built-in default *values* live in
// defaults.cue, which is the lowest layer of ADR-0011's precedence chain rather
// than part of the schema; see the loader for why the two are separate.
package schema

import "time"

#Config: {
	// SEC-1 is structural: two listeners, named separately, because they are two
	// ports with two route sets.
	listeners: #Listeners

	logging: #Logging

	node: #Node

	// templates are reusable ChannelConfigs (ADR-0011). A channel names one and
	// gets its fields underneath its own.
	templates: [string]: #ChannelTemplate

	// channels is the set the hub runs, keyed by the operator's channel id. The
	// key is the id: it appears in storage keys, in /api/streams, and in every
	// per-channel metric, so it is the name and not a label beside one.
	channels: [string]: #ChannelConfig
}

// #Duration is CUE's duration string ("30s", "1h30m"), so a timeout reads the
// same in the file, in the effective rendering, and in a log line.
#Duration: time.Duration

// #Bytes is a size with its unit spelt out ("50GiB", "512MiB"), so a quota reads
// the same in the file, in the effective rendering, and in a log line — the same
// bargain #Duration makes.
//
// The regexp is the whole schema-side check, because CUE has a time.ParseDuration
// builtin and no byte-size equivalent: the units are fixed here so a typo fails
// validation rather than reaching a parser, and the arithmetic is
// internal/config's. Binary units only, and no bare number: "50G" is ambiguous
// between two vendors' readings of it, and a bare 53687091200 is a number nobody
// checks.
#Bytes: string & =~"^[1-9][0-9]*(B|KiB|MiB|GiB|TiB)$"

// #SecretRef is the only way a secret enters the configuration: by reference,
// never as a literal (OPS-5, DRM-8). A literal in a #SecretRef position fails
// validation, so the effective-config rendering can show an operator where a
// secret comes from without the process ever having to redact its value.
#SecretRef: {env: string} | {file: string}
