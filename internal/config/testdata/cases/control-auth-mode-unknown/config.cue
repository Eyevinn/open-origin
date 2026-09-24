// The control listener is guarded by nothing or by a bearer token (MON-10).
// "basic" is the CMAF-Ingest door's vocabulary and not this listener's.
listeners: control: auth: mode: "basic"
