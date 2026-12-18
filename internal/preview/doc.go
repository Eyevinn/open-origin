// Package preview is MON-4's `/preview.jpg`: the single latest picture of a
// channel, decoded in-process from the access unit the packager just wrote.
//
// It exists because no metric can answer the question an operator actually has.
// "Playing correctly", "playing black" and "playing the wrong feed" produce
// identical series on every gauge this node exports — same bitrate, same segment
// cadence, same freshness, same LIVE verdict — so the only honest answer is a
// picture. That is the whole of the feature, and it is the small half of this
// package.
//
// It owns the hardened decode. `/preview.jpg` is the first place in open-origin
// where attacker-controlled bytes drive compute on the operator's own box, in
// the monitoring path, where a hang looks exactly like a healthy quiet node —
// so MON-4's four properties are the deliverable and each of them is structural
// here rather than advisory: a capacity-one permit, a one-slot Go chan held for
// each open-origin channel (not a mutex and a comment), means at most one decode
// per channel; a pixel budget read off the SPS *before* any slice is decoded
// means an oversized bitstream is refused rather than half-reconstructed; a
// deadline and a `recover` sit on the decoding goroutine's own boundary; and a
// failed decode marks *those bytes* tried, so a permanently malformed IDR costs
// exactly one decode for as long as it is the newest one — not one per request
// and not one per cadence tick.
//
// It owns the IDR cell, which is the tap AD-3 asks for: the latest access unit
// arrives from internal/channel's `deliver`, the same call the packager consumes,
// and never from the SegmentStore. Reading an init segment and a media segment
// back out of the store and reassembling them would let a monitoring feature
// influence delivery and eviction, and would couple this picture to whether the
// segment happened to be in RAM, on spill, or gone. The cell is single-slot and
// lossy on purpose — newest IDR wins — and its write is a lock-free pointer
// store, because a monitoring feature that can stall the media path is worse
// than no monitoring feature.
//
// It does not own the route, the credential, or the HTTP status codes: those are
// internal/monitor's, inside the guarded group (MON-10). It owns the picture
// half of PKG-12's scrub-bar tiles and not the thumbnail *track*: Image decodes a
// tile behind the same permit, budget, deadline and recover, Tile scales it with
// a box filter, and Sheet composes three into the JPEG a sheet carries (#479).
// Which positions are tiles, the queue, the counter and the writes belong to
// internal/channel's thumbnail stage (#481). It does not own transport, demux,
// packaging, or the grid; it never writes anything, and nothing it decodes can
// change a byte of a media segment or a manifest a client is served.
//
// Codec coverage follows ADR-0010 and ADR-0014 rather than ambition: AVC decodes
// in-process through hi264 and HEVC through hi265, while AV1 never gets an
// in-process path at all — hiav1 is generator-only — so an AV1 channel's preview
// is a named refusal and the channel is unaffected either way (OPS-2's
// graceful-degradation rule: the thumbnail degrades, the channel does not). AVC
// and HEVC are covered as far as their decoders reach and no further: hi264 and
// hi265 reconstruct 8-bit 4:2:0, so a 10-bit or a 4:2:2 channel of either codec,
// and an MBAFF-coded AVC channel, is the same named refusal, naming the depth,
// the chroma format or MBAFF rather than the codec.
//
// Governed by: MON-4, MON-10, MON-12, PKG-12, OPS-2; ADR-0010, ADR-0014.
//
// Vocabulary (CONTEXT.md): what this package serves is the monitor's single
// latest image — a "preview", never a "thumbnail", which is PKG-12's derived
// tiled image track. A "Configuration" is the media-plane packaging identity of
// ADR-0004 and never the operator's ChannelConfig. The bytes decoded here are one
// access unit of "Conditioned CMAF" media, taken from the media stream and never
// from the "Archive".
package preview
