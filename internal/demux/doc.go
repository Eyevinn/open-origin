// Package demux owns what the bytes mean: PAT/PMT/PES reconstruction and
// continuity checking, codec detection by stream type refined by descriptors,
// the parameter-set state machine for AVC, HEVC, and AV1, PCR/PTS/DTS wrap-aware
// arithmetic, audio frame parsing, and the routing of everything that is not
// video or audio — SCTE-35 sections, SDT and EIT, teletext and DVB-sub PES,
// CTA-608/708 payloads, SMPTE-2038 VANC (DEMUX-1..14).
//
// It also owns the *detection* of discontinuity: a PCR discontinuity indicator, a
// PMT version change, a continuity-counter break, a resolution or framerate
// change, or a PTS step that is not a wrap is detected and reported on the unit
// that carries it (DEMUX-10, ADR-0008).
//
// It does not own classification. Which of ADR-0008's four responses an anomaly
// becomes — conceal in-segment, re-anchor into a new Interval, start a new
// Configuration, absorb inband — is a per-channel decision over every track at
// once, so it belongs to internal/timing, which holds the anchor the verdict
// changes. This package runs per input: N sessions, one per single-program
// transport stream, and from inside one of them a resolution change on one
// rendition of a pre-encoded ladder and a reconfiguration of the whole ladder are
// indistinguishable. The first is a PKG-6 alignment violation and the second is a
// new Configuration, so a verdict reached here would be a verdict reached without
// the evidence. Keeping detection and classification apart is also what lets the
// thresholds ride in the Timing lock so two nodes classify identically (HA-4).
//
// It does not own the response either: re-anchoring is internal/timing's, opening
// a Configuration is a boundary internal/output writes and internal/timeline
// stores, and concealment is internal/packager's. It does not own the transport
// (internal/ingest), and this edge may not drop: on overflow the demux-to-packager
// edge blocks or switches to filler, never discards (NFR-3, GEN-8).
//
// Input is adversarial here in the same way it is one stage upstream: every
// length field is bounds-checked, a descriptor loop cannot allocate without
// limit, and a malformed packet must neither panic the process nor amplify
// memory (ING-12).
//
// The work is layered so that every hardening target ING-12 asks for is one
// exported step over one byte slice: psi reassembles and reads sections, pes
// accumulates a packetized elementary stream across transport packets — the piece
// gots does not provide — and es turns one payload into access units. A crasher's
// seed should be the smallest input that reproduces it, and each of those layers
// has its own fuzz target and its own committed corpus for that reason.
//
// null.go is a slot-holder, not a demuxer: it forwards nothing and closes the
// channel it created when its input closes, which is the single-owner rule as a
// compile-time fact. Now that session.go exists it is reached only from
// internal/hub's own supervision topology, and it goes away with the last of
// those.
//
// Governed by: DEMUX-1..14, ING-12, MEDIA-1, MEDIA-4, TIME-5, TIME-8, NFR-3,
// NFR-4, GEN-8, AD-1, SUB-9, HA-4; ADR-0004, ADR-0008, ADR-0012, ADR-0014.
//
// Vocabulary (CONTEXT.md): a timestamp break that this package classifies opens
// a new "Interval" — never a "period" and never a "session" — while an
// init-requiring change opens a new "Configuration" (configID), never a
// "profile", a "format" unqualified, or the operator's ChannelConfig.
// CTA-608/708 is the spelling for the caption standard; the exceptions are
// legacy library API names and the normative cea- manifest scheme tokens
// (DEMUX-9, SUB-9).
package demux
