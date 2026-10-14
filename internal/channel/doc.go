// Package channel owns the generation: one media Configuration and everything
// scoped to it — the ConfigID, the fenced store write session, the timeline
// appender, the output writer, and the packager's per-track state. They are
// created together, torn down together, and never held for two Configurations at
// once, which is what makes a Configuration boundary a plain sequence — flush
// short, close, open — rather than an interleaving (MEDIA-4, ARC-3).
//
// It also owns the write chain's composition. A channel's sink runs the anchoring
// stage over the merged unit stream and pushes what comes out into the packager,
// inside the sink rather than as stages the hub supervises: the hub carries
// api.MediaUnit on every edge and knows nothing about grid positions, so the two
// halves of the trunk are composed by whoever owns the generation they write
// into.
//
// The ConfigID is a projection of the timeline, never a counter. internal/store
// outlives a channel restart and its per-{configID, track} cursor rejects a
// segment number at or below the highest already written, so a run that restarted
// at ConfigID 1 would write into a namespace that already has a high-water mark.
// A restart is usually not a new Configuration at all: two runs of content that
// differ only by an outage between them share one (ADR-0004).
//
// It owns the channel's content condition and the verdict on a stream that cannot
// be packaged as configured, and both for the same reason: each is a judgement over
// every declared track at once. Whether the channel is LIVE or DEGRADED is the
// question "is every declared track producing", which no single track can answer —
// neither the common case, one rendition behind its neighbours, nor the case that
// has no neighbours left to be behind (presence.go). An IDR cadence that does not divide d, a track set whose segment numbers
// would name two different instants, and a declared track whose input never arrived
// are all facts about the whole declaration, which is why they are decided here
// rather than in the per-input demux or the per-track packager. The verdict travels
// to the supervisor as hub.ErrPermanentDefect; the sentence an operator reads is
// this package's (PKG-6, ADR-0012).
//
// It owns the thumbnail stage (thumbnail.go): on a channel that declares
// thumbnails, which positions of the tile track are tiles, the queue they wait in,
// the sheet three of them make, its write under its last tile's position, and the
// failures counter. The image track is a derived track of the Configuration, so
// the sink that owns the generation derives it, and not the packager (PKG-12 (1),
// ADR-0010). internal/preview decodes, scales and composes the pictures; it does
// not know which positions are tiles.
//
// It does not own supervision. internal/hub decides what is admitted, what is
// restarted, and what is drained, and it decides which errors are retryable — this
// package hands it stages and gets a lifetime. It does not own transports or
// parsing (internal/ingest, internal/demux), the grid arithmetic or the anchor
// (internal/timing), the fMP4 bytes (internal/packager), where bytes live
// (internal/store), or what a manifest looks like (internal/dash, internal/hls).
// It does not own view time: a request states the instant it wants a manifest for
// and nothing here learns that request time exists (OUT-6, NFR-5).
//
// Governed by: MEDIA-4, TIME-8, PKG-6, PKG-12, OUT-4, OUT-7, ARC-1, ARC-3,
// MON-11, NFR-3, NFR-4; ADR-0002, ADR-0004, ADR-0008, ADR-0010, ADR-0012.
//
// Vocabulary (CONTEXT.md): a "Configuration" is the media-plane packaging
// identity of ADR-0004 — the configID — and never the operator's ChannelConfig,
// never a "profile", never a "format". An "Interval" is the span one timing
// anchor holds together; it is never a "period" (a period is a DASH rendering of a
// Configuration) and never a "session", which is what this package opens on the
// store. A segment's number is its position on the "wall-clock grid", never a
// "segment index" or a "sequence number". What the packager produces is
// "Conditioned CMAF".
package channel
