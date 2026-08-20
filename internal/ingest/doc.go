// Package ingest owns the wire: every api.IngestSource implementation — TS over
// UDP and multicast, RTP, SRT, Enhanced RTMP, DASH-IF CMAF-Ingest, later MoQ —
// together with the per-source jitter and reorder window, input redundancy and
// failover between two sources for one program, and the hardening that treats
// every byte as adversarial (ING-1..14).
//
// Two contracts are this package's alone to keep:
//
//   - The events channel is not optional. A transport reports loss, reconnect,
//     republish, and source switch at runtime, not only by returning an error
//     from Start — filler switchover, redundancy failover, and the freshness
//     SLIs are all driven from it (ING-8, MEDIA-2).
//   - This edge may drop. The ingest-to-demux edge has a bounded window and, on
//     overflow, drops with gap accounting rather than blocking the read. It is
//     the only edge in the pipeline where loss is permitted, and the next one
//     down must not (NFR-3, ING-11).
//
// It also owns the composition of a channel's source. One branch per input reads
// its socket and runs its own demux session, and a merge goroutine fans the
// branches into the single access-unit stream internal/hub supervises. That is
// this package's because api.MediaUnit — an access unit — is the only currency on
// a hub edge, so a hub-level demux transform would have to smuggle transport bytes
// through a payload field. It is also where the blast radius is set: a branch that
// loses its group redials without touching anything shared, so a dropped input
// leaves the channel running degraded on its remaining tracks rather than
// restarting it (ADR-0012).
//
// It does not own the meaning of the bytes. Parsing PAT/PMT/PES, detecting a
// codec, and tracking parameter sets are internal/demux's; this package binds the
// socket, recovers datagram order, and stamps arrival time. It does not own the
// grid either: arrival wall-clock time rides on api.MediaUnit.ArrivalTS, and
// internal/timing decides what it means (TIME-8). It does not own classification:
// a branch reports what its transport lost and its demuxer detected, and the
// verdict is a channel-level fact one branch cannot see (DEMUX-10).
//
// null.go is a slot-holder, not a transport. It emits no media and one heartbeat
// event per configured interval from an injected clock. Now that composite.go
// exists it is reached only from internal/hub's own supervision topology, which is
// its whole remaining purpose; it goes away with the last of those.
//
// Governed by: ING-1..14, MEDIA-1, MEDIA-2, MEDIA-3, NFR-3, NFR-4, NFR-6,
// NFR-13, MON-11; ADR-0002, ADR-0012, ADR-0013.
//
// Vocabulary (CONTEXT.md): arrival time is not media time — ArrivalTS is the
// wall clock at which a unit reached this node and is what a "Timing anchor" is
// eventually snapped from; it is never a "start offset" or a "sync point". An
// input outage becomes a "filler span" downstream, never a "gap". A source is
// bound by the operator's "ChannelConfig" — never a "profile" or "settings", and
// never a media "Configuration", which is derived from the stream this package
// carries rather than from the document that configured it.
package ingest
