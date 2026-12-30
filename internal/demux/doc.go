// Package demux owns what the bytes mean: PAT/PMT/PES reconstruction and
// continuity checking, codec detection by stream type refined by descriptors,
// the parameter-set state machine for AVC and HEVC, PTS/DTS read on their
// 33-bit modulus, audio frame parsing, and the routing of everything that is
// not video or audio — SCTE-35 sections, SDT and EIT, teletext and DVB-sub
// PES, CTA-608/708 payloads, SMPTE-2038 VANC (DEMUX-1..14). A timestamp wrap
// is not unwound here: internal/timing unwinds it per track and continues the
// Interval across it (see stage.go's unwrap), the one consumer that needs
// unwrapped timestamps. The PCR's value is not kept at all — the grid anchors
// on arrival time, so only its discontinuity bit is read.
//
// Of that last group it reads two rather than merely routing them. The SDT and
// the EIT present/following table are the only tables outside the PAT/PMT pair
// this package parses, because a service name is the answer to "which service
// is this?" — and only the PAT can pose that question, so only something
// holding the PAT can pick this program's row out of a table that describes the
// whole multiplex (DEMUX-6, serviceinfo.go). The EIT is picked out the same way
// and then read by nothing: in-band EIT is not an EPG source, now/next is the
// channel's planned schedule's (internal/schedule; DEMUX-12, dev-1291), and the
// decode stays, unread (dev-1294). An SCTE-35 section is delivered whole and
// unparsed, on the next video unit (DEMUX-7, cue.go); what it says is
// internal/ads's. It stops there: the instant of the SDT's
// observation travels with it and how old is too old is internal/monitor's
// rule, decided at the surface that renders it.
//
// It also owns the *detection* of discontinuity (DEMUX-10, ADR-0008). Exactly
// three of the five sources reach api.MediaUnit.Discontinuity from here: a
// signalled PCR discontinuity indicator, a continuity-counter break, and a gap in
// the input's own arrivals. The last two are reported on the next unit the
// affected PID completes. The first is the discontinuity_indicator on the PCR
// PID, latched from whichever of its packets carries it, adaptation-only ones
// included, and reported on the next unit every declared track opens, since a
// time base is the program's (dev-1124). It is also reported alone, on
// api.MediaUnit.SignalledDiscontinuity: it is the encoder's word that its
// timeline broke, where the other two are evidence of loss, so the stage can
// re-anchor a small step on it without re-anchoring on every lost datagram
// (dev-1062). The indicator on any other PID reaches no unit: ISO/IEC 13818-1
// gives it only the meaning that the packet's continuity counter may jump, so
// the counter check accepts that jump and nothing else follows from it.
//
// The third is not a refinement of the second, it is there because the second
// cannot stand alone. The continuity counter is four bits wide, so a cut losing
// an exact multiple of sixteen payload packets on a PID advances it exactly as
// an unbroken stream would — measured, that hid two of every three cuts on a
// video PID while hiding none on audio or PSI, because a video PID carries the
// most packets per second and so lands on a multiple of sixteen most often
// (dev-252). A gap in arrivals is the receiver's own observation and owes the
// stream nothing, so it survives that; it is per input rather than per PID, and
// it is an absolute threshold rather than one scaled to the input's measured
// pacing, so that a capture replayed at socket speed — which arrives faster than
// real time, not slower — cannot trip it. session.go's MaxArrivalSilence carries
// the argument for the value.
//
// Being precise about the other three is load-bearing rather than pedantic — this
// comment used to name all five as though the flag carried them, and a reader who
// takes it that way builds an evidence buffer on a signal that does not carry the
// case it exists for:
//
//   - A resolution or framerate change arrives as api.MediaUnit.ParamSets, not as
//     this flag. It is a *description* rather than a break: out-of-band parameter
//     sets (PKG-1) make the new epoch definitive the instant it is seen, and the
//     product makes it a boundary at once (internal/timing/classify.go). That is
//     a departure, not ADR-0008's reading: its Debounce section asks for a
//     reconfiguration to be corroborated (a PMT-version bump and an actual
//     parameter-set or track change) and sustained for N frames before it is a
//     boundary. The departure is accepted, not owed work: a parameter-set change
//     is a boundary at once, and a corrupted SPS that still builds an init
//     costs two (the damaged set, then the intact one); one that does not parse
//     is refused here and costs none, as REQUIREMENTS.md's DEMUX-10 note and
//     ADR-0008's 2026-10-16 note and correction say (dev-1065).
//   - A PTS step that is not a wrap belongs to internal/timing, and cannot be
//     detected here at all. The reason is the one that keeps classification out of
//     this package too: a step is only a break relative to an anchor, and this
//     package runs per input while an anchor is per channel. From inside one
//     transport stream, a PTS reset and a catch-up burst after a network stall are
//     the same bytes.
//   - A PMT version change is detected and logged, and deliberately does not reach
//     the flag. The two shapes it takes are both already handled: a remap moves a
//     track to a PID with no accumulated state, which is a fresh start rather than
//     a break in the middle of anything, and a PID whose classification changed
//     loses its parser — this build parses AVC, HEVC, AAC-ADTS and AC-3/E-AC-3
//     and nothing else — so it emits no further unit that could carry a flag.
//     Marking it would be dead code standing in for a claim.
//
// So this flag is a *transport* fact. internal/timing does hold an evidence run
// open on it, but it says nothing about timing by itself: ordinary datagram loss
// raises it on a feed whose timestamps never moved, which is why the run is
// concluded by the next unit that continues the timeline.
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
// There is no slot-holder demuxer. This paragraph described a null.go that
// forwards nothing and closes the channel it created when its input closes, and
// there is no such file in the package and no reference to a demux.Null anywhere
// in the tree — the charter named a file a reader could not open. It also named
// a shape this package does not have: Session is fed one packet at a time and
// appends to the caller's slice (Feed, Flush), so nothing here owns a channel it
// could close. The one demuxer is session.go's Session, built per
// single-program transport stream by demux.New, and an input it can make nothing
// of yields no units rather than stand-in ones.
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
