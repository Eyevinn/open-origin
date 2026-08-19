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
// It does not own the meaning of the bytes. Parsing PAT/PMT/PES, detecting a
// codec, and tracking parameter sets are internal/demux's; this package
// delivers a framed payload with its arrival time and no opinion about what is
// inside. It does not own the grid either: arrival wall-clock time rides on
// api.MediaUnit.ArrivalTS, and internal/timing decides what it means (TIME-8).
//
// null.go is a slot-holder, not a transport. It emits no media and one heartbeat
// event per configured interval from an injected clock, so the supervised slot,
// the context chain, the close discipline, and the clock seam are all exercised
// before there is media to blame when they are not. M1 demotes it to a test
// double when the first real transport lands; the supervisor does not change.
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
