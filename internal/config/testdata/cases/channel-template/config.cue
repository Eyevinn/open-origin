// ADR-0011's template layer: a ChannelConfig is a template with the channel's
// own fields on top. The three channels below cover the three outcomes —
// inherit, override, and use neither.
templates: {
	fast: heartbeatInterval: "2s"
}

channels: {
	// Inherits the template's cadence.
	news: template: "fast"

	// Overrides one field of the template it is built from. This is the case
	// that would be a conflict rather than an override under CUE unification,
	// and it is the one operators write most.
	sports: {
		template:          "fast"
		heartbeatInterval: "500ms"
	}

	// Names no template, so it takes #ChannelConfig's built-in cadence.
	weather: {}
}
