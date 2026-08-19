// A typo in a template name must be a validation error, not an empty layer: a
// channel that silently came up with default settings is exactly what ADR-0011's
// transactional apply exists to prevent.
templates: {
	fast: heartbeatInterval: "2s"
}

channels: news: template: "fastt"
