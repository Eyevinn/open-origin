// Package media owns the internal media model — the shapes that several
// components share but that pkg/api deliberately does not freeze: Track and its
// rendition/track-group binding (MEDIA-3), the canonical subtitle cue model
// every source of text converges on (SUB-2), and the descriptor and
// codec-identity helpers that read an api.CodecID without parsing a bitstream.
//
// The rule that decides whether a type belongs here or in pkg/api is the
// audience. pkg/api is what an external adapter compiles against, so it carries
// the minimum that crosses a component boundary and is frozen (MediaUnit,
// ParamSets, CodecID, TrackID). Everything the pipeline shares among itself
// lives here, where it can change in a milestone without being a breaking
// change to anyone's build.
//
// It does not own parsing. A cue arrives here already decoded — internal/demux
// and internal/subs do that work — and nothing in this package reads a transport
// container, a NAL unit, or an OBU. It does not own the grid either: a Track
// knows its timescale, never its segment number (internal/timing). And it must
// not grow behaviour. A model package that starts making decisions becomes a
// package every other package imports and none can change.
//
// Governed by: MEDIA-1, MEDIA-3, SUB-2, DEMUX-3, DEMUX-9, PKG-7, PKG-8;
// ADR-0004, ADR-0012.
//
// Vocabulary (CONTEXT.md): a "Configuration" named here is the media one — the
// packaging identity carried by ConfigID (ADR-0004) — never a "profile", a
// "format", or the operator's ChannelConfig. A span of one Configuration is an
// "Interval", never a "period" (a period is a DASH rendering) and never a
// "session". CTA-608/708 is the spelling for the caption standard throughout;
// the exceptions are legacy library API names and the normative cea- manifest
// scheme tokens, which must not be modernized (DEMUX-9, SUB-9).
package media
