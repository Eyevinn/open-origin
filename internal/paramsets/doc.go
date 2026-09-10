// Package paramsets derives the facts a parameter-set epoch implies: the kind a
// codec identity maps to, RFC 6381 codec strings, the coded picture size an SPS
// declares, the colour a sequence parameter set's video usability information
// describes, the static HDR metadata an epoch's SEI records carry, and the
// sampling rate and channel count an audio record states. That is everything a
// manifest says about a track which is derivable from api.ParamSets, plus the
// two boxes internal/packager writes beside the codec configuration, and it is
// derived at render time rather than stored, which is the api.InitRef charter's
// argument honored one package down: storing a derivation instead of its input
// would mean a renderer improvement could not be applied to an archived
// Configuration.
//
// This package owns the parse half of the mp4ff wrap. Records go in as bytes and
// facts come out as plain strings and integers; a parsed mp4ff type never
// crosses this boundary, which is why an upstream rename cannot reach a
// renderer (NFR-10). internal/packager owns the mux half of the same wrap, and
// the two halves share their splitters rather than their decoded boxes — the
// packager re-decodes the one record it has to hand to mp4ff, after this package
// has vouched for its shape.
//
// It does not own muxing, rendering, or codec policy. Which codecs are packaged
// at all is DEMUX-2's decision and internal/packager's refusal; which of these
// facts an AdaptationSet or an EXT-X-STREAM-INF states is internal/dash's and
// internal/hls's. This package only describes what it is handed, and refuses by
// name what it cannot describe — which is how an AV1 track is stopped at the
// manifest with a sentence rather than rendered with numbers nobody parsed.
//
// Governed by: DEMUX-13 (the VUI colour description and the mastering-display
// and content-light-level SEI are read here, once, for the colr/mdcv/clli boxes
// and the manifest signalling alike), MEDIA-3 (per-track codec metadata feeds
// AdaptationSets and rendition groups), PKG-7 (a multi-rendition ladder needs a
// per-track description, and the two protocols must not disagree about it),
// DEMUX-2
// (detection is broader than support, so a codec with no reader is refused by
// name), HA-4 (every derivation here is a pure function of the records, so two
// nodes state the same facts about the same track), NFR-10 (mp4ff stays
// wrapped); ADR-0014.
//
// Vocabulary (CONTEXT.md): the records these functions read belong to a media
// "Configuration" (configID), never a "profile" or a "version" — and what the
// packager builds from the same records is "Conditioned CMAF", never "our
// fMP4". A "track kind" is video or audio, never a "stream type", which names
// the MPEG-TS field the demux read to get here.
package paramsets
