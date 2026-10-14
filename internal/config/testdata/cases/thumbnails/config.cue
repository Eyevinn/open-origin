// PKG-12's opt-in (O5): thumbnails is a per-channel bool, false by default, and a
// template can carry it like any other channel field. The three channels cover
// set directly, inherited from a template, and overridden against one; every
// other case's channels show the default.
templates: scrubbable: thumbnails: true

channels: {
	news: thumbnails: true
	sports: template: "scrubbable"
	weather: {
		template:   "scrubbable"
		thumbnails: false
	}
}
