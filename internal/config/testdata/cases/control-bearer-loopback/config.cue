// The guarded control listener as an operator writes it (MON-10). The effective
// rendering carries the reference and never a value, which is what lets
// GET /api/config show where the token comes from with nothing to redact
// (OPS-5).
listeners: control: {
	host: "127.0.0.1"
	auth: {
		mode: "bearer"
		tokenRef: file: "/run/secrets/open-origin-control-token"
	}
}
