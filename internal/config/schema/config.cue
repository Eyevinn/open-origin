// The root of the configuration surface. MON-7's invariant is that no
// configuration exists outside this schema, so every later feature adds a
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

	// readiness is what /readyz answers under (MON-14). It is beside node rather
	// than inside it because it is a statement about what is in front of the
	// node — the load balancer's question — and not about the node's own sizing.
	readiness: #Readiness

	// preview is MON-4's decode budget for /preview.jpg. It is node-scoped
	// because it is one rule every channel's decodes keep: each channel has its
	// own decode permit (dev-1604), and the node's one decoder applies the same
	// cadence and deadline to all of them.
	preview: #Preview

	// prometheus is the server the operator console draws a channel's trends
	// from (MON-16). It is node-scoped for preview's reason, and optional:
	// absent, the console's trends panel says no server is configured.
	prometheus?: #Prometheus

	// templates are reusable ChannelConfigs (ADR-0011). A channel names one and
	// gets its fields underneath its own.
	templates: [string]: #ChannelTemplate

	// channels is the set the hub runs, keyed by the operator's channel id. The
	// key is the id: it appears in storage keys, in /api/streams, and in every
	// per-channel metric, so it is the name and not a label beside one.
	channels: [string]: #ChannelConfig
}

#Prometheus: {
	// url is the server's base, an absolute http or https URL with a host and
	// no user or password in it: GET /api/config shows the effective document,
	// so a credential here would leave the node. The loader refuses any other
	// without repeating it (checkPrometheus). A reload applies it.
	url: string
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
// secret comes from without the process ever having to redact its value — and
// the loader's message for that failure never echoes the offending value, which
// is by construction the credential the operator has just pasted. Nor does its
// message for a value that fails a branch's pattern, {env: "s3cr3t"} or
// {file: "s3cr3t"}: that is the same paste one level down, and the loader names
// the rule instead (dev-507).
//
// Both branches are constrained, not merely typed, because a reference the node
// cannot resolve is a startup failure and the cheapest place to catch it is
// here. An environment variable is named the way the environment names one, and
// a file reference is absolute: a relative path resolves against whatever
// directory the process happened to be started in, which is not a property any
// deployment manifest states.
#SecretRef: {env: =~"^[A-Z_][A-Z0-9_]*$"} | {file: =~"^/"}
