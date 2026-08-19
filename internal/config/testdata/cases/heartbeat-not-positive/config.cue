// A zero cadence panics time.NewTicker where the channel's source registers it,
// which the recover boundary turns into a restart storm ending in a terminal
// failed. CUE cannot compare duration strings, so the bound is asserted on the
// parsed value — and the error has to name the field the operator wrote, not the
// hidden assertion that caught it.
channels: news: heartbeatInterval: "0s"
