// Package ingest owns the wire: every api.IngestSource implementation — TS over
// UDP and multicast, RTP, SRT, Enhanced RTMP, DASH-IF CMAF-Ingest, HLS pull, later MoQ —
// together with the per-source jitter and reorder window, input redundancy and
// failover between two sources for one program, and the hardening that treats
// every byte as adversarial (ING-1..16).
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
// It also owns the composition of a channel's source. One branch per input is
// one api.IngestSource — the shared lifecycle around a small producer seam with
// two shapes, a datagram reader whose payloads go to a demux session and an
// access-unit producer with no transport stream in the path (seam.go) — and a
// merge goroutine fans the branches into the single access-unit stream
// internal/hub supervises. That is this package's because api.MediaUnit — an
// access unit — is the only currency on a hub edge, so a hub-level demux
// transform would have to smuggle transport bytes through a payload field. It is
// also where the blast radius is set: a branch that loses its group redials
// without touching anything shared, so a dropped input leaves the channel
// running degraded on its remaining tracks rather than restarting it (ADR-0012).
//
// The seam is also where the transports are enumerated, and they are enumerated
// once: each transport's own file registers its constructor, and a document that
// declares a transport no constructor has registered is refused at load rather
// than accepted and silently unserved ("declared, not built").
//
// It also hosts the takeover hand-off (ADR-0017; handoff.go, takeover.go), the
// running node's half of replacing it without a stop: over a Unix socket under
// segdir it passes its listening sockets, as descriptors, and each channel's
// anchor; forwards the datagrams it reads, which the taker packages in step;
// digests each position it packages and compares it with the taker's (the
// same-cut gate); and, once every pack it has open is committed, seals and hands
// over each channel's writer term. Each end is a process of the same user on the
// same segdir, so what the other sends is trusted (ING-12's carve-out). The
// sequence's rules are the ADR's; this package keeps them at the wire.
//
// It does not own the meaning of the bytes. Parsing PAT/PMT/PES, detecting a
// codec, and tracking parameter sets are internal/demux's; this package binds the
// socket, recovers datagram order, and stamps arrival time. It does not own the
// grid either: arrival wall-clock time rides on api.MediaUnit.ArrivalTS, and
// internal/timing decides what it means (TIME-8). It keeps two clocks of its
// own. Frontier is the origin-edge clock an hls-program-date-time channel judges
// its positions on in place of the wall clock (ADR-0015, #1342). It is read from
// the pulled playlists, which only this package sees, and the follower's
// deadline, the packager's backstop, the fill and the silence clauses all read
// it; it says when a position is due and never where it lies, which stays PDT
// over d. Every other channel has none. Arrivals is the wall clock less the age
// of the oldest datagram still waiting in an input's socket queue, which only
// this package can ask (#2265); the same verdicts read it on every channel, and
// it moves no renderer. It does not own classification:
// a branch reports what its transport lost and its demuxer detected, and the
// verdict is a channel-level fact one branch cannot see (DEMUX-10).
//
// There is no slot-holder transport. This paragraph described a null.go that
// emits no media and one heartbeat per interval, and there is no such file in
// the package and no reference to an ingest.Null anywhere in the tree — the
// charter named a file a reader could not open. What a channel with no inputs
// gets is not a null transport but a composite with no branches, which carries
// nothing and says so: the honest state of a node being set up rather than a
// channel that looks alive and carries no media (see CompositeOptions.Inputs).
//
// Governed by: ING-1..16, MEDIA-1, MEDIA-2, MEDIA-3, NFR-3, NFR-4, NFR-6,
// NFR-13, MON-11; ADR-0002, ADR-0012, ADR-0013, ADR-0015.
//
// Vocabulary (CONTEXT.md): arrival time is not media time — ArrivalTS is the
// wall clock at which a unit reached this node and is what a "Timing anchor" is
// eventually snapped from; it is never a "start offset" or a "sync point". An
// input outage becomes a "filler span" downstream, never a "gap". A source is
// bound by the operator's "ChannelConfig" — never a "profile" or "settings", and
// never a media "Configuration", which is derived from the stream this package
// carries rather than from the document that configured it.
package ingest
