// An environment reference is named the way the environment names one. A
// lowercase name is a reference the node would fail to resolve at startup, and
// the cheapest place to catch that is the config boundary.
listeners: control: auth: {
	mode: "bearer"
	tokenRef: env: "open_origin_control_token"
}
