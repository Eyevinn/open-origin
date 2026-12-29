// A CMAF-Ingest door on every interface with auth left at its default, "none",
// is a door through which anyone who can reach it can POST media into a channel
// (dev-364). The loader refuses it by the rule the control listener starts under
// (MON-10): "none" is defensible only where the bind is loopback, and 0.0.0.0 is
// the most exposed bind there is. This is the door examples/contribution-doors.cue
// shipped before dev-364.
listeners: cmafIngest: {host: "0.0.0.0", port: 9000}
