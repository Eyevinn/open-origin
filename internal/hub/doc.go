// Package hub owns the running channel set: the per-channel pipeline and its
// goroutine ownership rules, the supervision and restart policy, the admission
// gate and the cost model it spends (cost.go — what a ChannelConfig weighs is
// this package's arithmetic, because admission is where it is answered), and
// the reconcile that converges the running channels on a new configuration
// generation (NFR-4, MON-9, OPS-1, ADR-0011, ADR-0013).
//
// It does not own any stage. The pipeline is two function types — Source and
// Sink — and the supervisor never learns what a demuxer is: M1 swaps
// implementations by changing the arguments to buildPipeline, and nothing here
// moves. It does not own the configuration either (internal/config validates and
// stamps it; this package reacts to a snapshot), nor what the node says about
// itself (internal/monitor reads the state this package publishes and never
// mutates it).
//
// Two properties are load-bearing and easy to lose:
//
//   - Every chan MediaUnit has exactly one owner that closes it. The stage
//     signatures make that a compile-time fact rather than a convention: a stage
//     creates and closes the channel it returns, and can close nothing else
//     because it received its input as receive-only.
//   - Nothing here reads a clock it was not given. Restart backoff, heartbeat
//     cadence, and state timestamps all come from the injected timing.Scheduler,
//     which is what lets a restart trace and a heartbeat trace be golden fixtures
//     with no time.Sleep anywhere (NFR-5).
//
// Governed by: NFR-2, NFR-4, NFR-5, NFR-13, MON-6, MON-9, MON-14, OPS-1, HA-1;
// ADR-0011, ADR-0012, ADR-0013.
//
// Vocabulary (CONTEXT.md): what this package runs is a channel described by a
// "ChannelConfig" — never a "session", and never a media "Configuration"
// (configID, ADR-0004, derived from the stream). Channel state has two
// orthogonal axes: "lifecycle" is supervision's, "health" is content's, and a
// field, metric, or log key must not blur them — a channel can be running and
// degraded, and collapsing that is the reinterpretation ADR-0012's filler
// switchover would force.
package hub
