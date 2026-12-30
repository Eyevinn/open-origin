// Package dash owns the DASH rendering of a timeline: MPD generation over
// dash-mpd in two modes, the SegmentTemplate $Number$ grid (api.ProtocolDASH)
// and the SegmentTimeline variant (ProtocolTimeline), the Periods whose span reaches
// into the advertised window (one per Configuration, or one per Interval under
// periodPolicy "interval"), and the tiled-thumbnail AdaptationSet (PKG-4, PKG-12).
//
// Owed, not written: nothing in this package emits LL-DASH signalling
// (availabilityTimeOffset, ServiceDescription, Resync: PKG-9), emsg carriage of
// cues (AD-3, PKG-11), or the Alternative-MPD form of an SGAI break (AD-5). An
// SCTE-35 cue is an Event of an MPD EventStream (AD-3, cue.go) and opens no Period
// (PKG-14). Two Period policies are built, and a
// channel's periodPolicy selects between them: "configuration" (the default,
// api.PeriodPerConfiguration) is one Period per Configuration, and "interval"
// (api.PeriodPerInterval) splits a Configuration's Period further at each
// later Interval that opened under that policy and moved the timing map
// (an Interval timing.SameMap finds on the same map does not split it:
// intervalPeriods). The SSAI-stitch multi-period
// fallback (AD-10) is not built.
//
// It reaches the rest of the system through one seam. api.RenderManifest is a
// dispatcher in a package that may not import this one, so this package
// registers its renderer from an init and is otherwise called by nobody: a
// manifest is a pure function of api.ManifestInput, and the same function serves
// the live tail and a catch-up window over the same Interval (ARC-3, ARC-4).
//
// It does not own when a boundary happens. internal/output's writer knows a
// period broke and appends the event; internal/timeline stores it; this package
// decides only what DASH makes of the events it is handed. It does not own HLS
// — the two renderer packages never import each other. What they do share is
// the timeline projection in internal/timing (which Configuration owns which
// grid positions, and the evidence corrections on a listed run): that is
// timeline arithmetic, not protocol policy, and one projection is what keeps
// the two documents from disagreeing about where a Configuration ends. A
// helper that tried to share the *protocol* rules — Period persistence,
// $Time$ versus $Number$, S runs versus EXT-X-GAP — would end up expressing
// neither manifest's, and those stay in each package. It does not own bytes
// (internal/store) and it must not read a clock: rendering time arrives as
// ManifestInput.NowMS, which is what makes the live and view paths
// byte-identical by construction (OUT-6, NFR-5).
//
// Governed by: PKG-3, PKG-4, PKG-9, PKG-11, PKG-13, PKG-14, AD-3, AD-5, AD-10,
// AD-12, ARC-3, ARC-4, OUT-6, SUB-7, DRM-3; ADR-0004, ADR-0006, ADR-0012.
//
// Vocabulary (CONTEXT.md): "period" is legitimate here and only here — it names
// a DASH *rendering* of a media Configuration. It is never a synonym for an
// "Interval", which is what the timeline holds, and a function that takes an
// Interval must not call its parameter a period. A "Configuration" is the media
// one (configID), never a "profile" or the operator's ChannelConfig — note that
// MPD@profiles is the manifest attribute and not this word. A "filler span" is
// never a "gap": DASH signals a missing segment by omitting it from a
// SegmentTimeline, which is a different thing from dead air that was filled.
// The cea- accessibility scheme tokens (urn:scte:dash:cc:cea-608:2015) are
// normative and must not be modernized to cta- (SUB-9).
package dash
