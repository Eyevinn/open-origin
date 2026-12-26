package ingest

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"slices"
	"syscall"
	"time"

	"github.com/Eyevinn/mp4ff/hevc"
	"github.com/Eyevinn/mp4ff/mp4"

	"github.com/Eyevinn/open-origin/internal/paramsets"
	"github.com/Eyevinn/open-origin/internal/timing"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The fragment reader the CMAF-Ingest door and hls-pull share (ING-14, ADR-0015's
// "one box reader"): boxes off a body, under bounds, into the access units of one
// track. It knows neither the request a fragment came in nor the playlist that
// listed it. cmafingest.go is the door and hlspull.go the puller; "this door" in
// the comments below is whichever of the two is reading.
//
// # The wire-learned timescale, and what it costs
//
// A CMAF track's timescale is in its init segment's mdhd and is known only from
// the wire. The anchoring stage holds **one** inbound timescale for the whole
// channel (timing.StageOptions.SourceTimescale, read at stage.go:816, :857,
// :997, :1104, :1505 and :1816 for every track of every input), and the tracks
// of one CMAF-Ingest input do not agree: ffmpeg's dash muxer over
// internal/channel/testdata/capture.ts declares mdhd timescale 90000 on the
// video track and 48000 on the audio track, measured 2026-09-15. So *some*
// track has to be converted whatever else is decided, and "carry the init's
// mdhd to the stage" cannot be the whole answer.
//
// **The decision: the receiver delivers every track in 90 kHz, which is the
// timescale ingest.SourceTimescale reports for this transport, and it converts
// each track's tfdt and trun durations from that track's own mdhd timescale
// into it.** The stage is unchanged, internal/timing and internal/channel are
// untouched, pkg/api is not widened (NFR-11), and no zero can reach the stage —
// SourceTimescale returns a non-zero constant for this transport and an init
// whose mdhd timescale is zero is refused by name.
//
// The rounding argument, which is the reason this is defensible rather than a
// shortcut:
//
//   - The conversion the task file warned about — 90000 → 240000, ×8/3, not
//     integer — is the *stage's output* conversion into the Configuration's
//     timescale (timing.VideoTimescale). It happens to every input on this node
//     already and this decision neither adds nor removes it.
//   - The inbound conversions this adds are exact on both feeders the lane runs.
//     Video arrives in 90000 and the conversion is the identity, so the video
//     tfdt reaches the stage **verbatim** — which is the half that matters,
//     because the anchor is taken from a video track and #159's tfdt/d is
//     computed there. Audio arrives in 48000 with 1024-sample AAC frames, and
//     1024 × 90000/48000 = 1920 exactly; every AAC frame boundary in 48 kHz is a
//     multiple of 8 and 90000/48000 = 15/8, so the whole track converts without
//     residue.
//   - More generally a fragment boundary converts exactly whenever the track's
//     timescale divides 90000 times the sample count, which holds for every
//     frame-rate-multiple timescale §6.3 item 2 recommends at 25, 30, 50 and 60
//     fps. Where it does not — 44.1 kHz audio, or 24000/1001 video — the residue
//     is the same one an MPEG-2 transport stream has imposed on this pipeline
//     since M1, because a TS timestamp is itself a 90 kHz quantisation of the
//     encoder's clock. A conversion that is not exact is counted and named once
//     (see rescaleTicks) rather than being silent.
//   - §6.3 item 4 ("Media tracks SHOULD use a timescale for video streams based
//     on the framerate and 44.1 KHz or 48 KHz for audio streams or any another
//     timescale that enables integer increments of the decode times of
//     fragments signaled in the 'tfdt' box based on this scale") is addressed to
//     the ingest *source*. The document says nothing about whether a receiving
//     entity may convert a timescale, so this decision rests on the arithmetic
//     above and not on a clause.
//
// A **mid-stream change** is refused rather than followed: a second CMAF header
// for a track that declares a different mdhd timescale is refused by name and
// counted, because the samples already delivered were converted under the old
// one and re-deriving them is re-timing this packager does not do (PKG-6).
//
// **What #159 must do with this.** The unit it reads carries DTS and PTS in
// 90 kHz and nothing else; its tfdt/d must therefore be computed in 90 kHz,
// against the channel's d expressed in 90 kHz, and it needs no per-track
// timescale to do it. If #159 decides it must have the encoder's own number
// instead — for a track whose timescale is not a divisor of 90000 — the lever is
// this file's rescaleTicks and the stage's one-value-per-channel constraint, in
// that order, and it is a change in internal/timing.
//
// # The grid, and the two refusals a channel on an inherited timeline needs
//
// A channel whose anchorSource is cmaf-ingest-tfdt takes its grid position from
// the fragment's own tfdt — the position is tfdt / d exactly, in the delivered
// timescale — and the encoder therefore owns the numbering (ING-14,
// m3-contribution AD-6). That buys two obligations on this door, both of them
// checks nothing downstream can make:
//
//  1. **A video fragment whose boundary is not a multiple of d is refused**
//     (RefusedOffGrid). No anchor can place it: timing.InheritedSegment is the
//     one division both this door and the anchor read, so a boundary this door
//     takes is one the anchor can place. Re-fragmenting it to fit would be
//     re-timing (PKG-6), so the fragment is dropped whole and the channel keeps
//     running. Audio is exempt by arithmetic and not by choice — an AAC frame
//     at 48 kHz never lands on a 2 s boundary (93.75 frames in), which is the
//     same fact TIME-4 states from the packaging side.
//  2. **A fragment whose first sample is not a sync sample is refused on a
//     video track** (RefusedNotSyncStart). On an inherited timeline the stage
//     estimates nothing, so it locks no IDR cadence — and PKG-6's checkGOP and
//     checkSegmentStart both return early on a zero cadence, which silently
//     disables the two checks that would otherwise catch a segment starting on
//     a non-random-access sample. This door is where that is checked instead.
//
// d arrives on CompositeOptions.SegmentDuration, set by internal/channel only
// for a channel that declared the inherited anchor. Zero states no grid, which
// is every arrival-time channel: neither check runs, an off-grid boundary costs
// nothing, and the anchor is snapped from an arrival instant as before.

// The reasons a CMAF header or a fragment is refused, whichever of the two
// callers handed it over. They are reason label values of
// open_origin_ingest_refusals_total beside the door's own (cmafingest.go), under
// the same contract: a closed set the code declares, and nothing off the wire in
// the label (MON-12, OPS-5).
const (
	// RefusedFragmentTooLarge is a fragment over the per-fragment byte budget,
	// however it got there: an mdat bigger than the whole budget, boxes that
	// together outgrow what the budget has left, or bytes read past it. A
	// request's declared Content-Length is not one of them (#553). This is
	// AD-9's bound, and it is one reason across all three shapes because it is the one an operator can act on — the fragment this
	// encoder is sending is bigger than this door accepts.
	RefusedFragmentTooLarge = "fragment-too-large"

	// RefusedBoxTooLarge is a box that is not an mdat and is bigger than
	// maxIngestMetadataBox.
	//
	// It is a separate reason from the fragment overrun because it is a
	// different fact about the peer: a megabyte of moof or moov is not a
	// fragment an encoder has produced too large, it is a box no encoder
	// produces at all — and it is the shape three of mp4ff v0.56.0's four
	// bounded allocations are reached through. An operator who sees this is
	// looking at a hostile or broken peer, not at their fragment duration.
	RefusedBoxTooLarge = "box-too-large"

	// RefusedFragmentMalformed is a fragment mp4ff could not decode, or one
	// whose boxes do not make a fragment.
	RefusedFragmentMalformed = "fragment-malformed"

	// RefusedNoInit is a fragment for a track whose CMAF header has not arrived.
	RefusedNoInit = "no-init"

	// RefusedInitUnpackageable is a codec this build packages, arriving with a
	// decoder configuration this build cannot turn into an init segment: one
	// carrying no parameter set at all, or one whose values internal/paramsets
	// refuses — an AudioSpecificConfig outside the audio M1 packages
	// (channel_configuration 0 or above stereo, HE-AAC, a sampling frequency
	// that does not fit an mp4a sample entry), or a codec string or coded size
	// it will not answer for.
	//
	// It is a separate reason from RefusedUnsupportedCodec because it is a
	// different fact about the peer and a different fix: that one is a codec
	// this build has no packager for at all, and this one is a codec it
	// packages whose parameters it cannot put in a manifest. An operator who
	// sees this one looks at what their encoder puts in the sequence header; an
	// operator who sees the other one changes codec.
	//
	// **Both reasons are the whole package's and not this door's** (#180). An
	// eRTMP sequence header internal/paramsets refuses is this reason too, and
	// was RefusedUnsupportedCodec until #180 — so an operator counting either
	// label across doors was adding two different failures together. Which door
	// met the fact is on the `transport` label; the reason is the fact. The
	// absent-parameter-set shapes below are this reason rather than the other
	// one for the same rule: a codec this build packages, carrying nothing it
	// can describe, is not a codec it cannot package.
	//
	// Nothing here separates "no parameter set" from "a parameter set out of
	// bounds", because the label is the class of refusal and the log line is
	// where the detail goes — the reader's own words travel into it unwrapped.
	//
	// An avcC or hvcC declaring NAL unit lengths other than 4 bytes is this
	// reason too (#408, refuseNALLengthSize): a conformant decoder configuration
	// this build cannot package, fixed on the encoder with the codec left alone.
	// It was fragment-malformed until then, by way of mp4ff's decoder.
	RefusedInitUnpackageable = "init-unpackageable"

	// RefusedUnsupportedCodec is a codec this build does not package, at any
	// door: a CMAF header whose sample entry names one, or an Enhanced RTMP
	// publisher that declares or sends one. The eRTMP door spelled it "fourcc"
	// until #180, after the field it reads it off — a transport's word for the
	// fact rather than the fact.
	RefusedUnsupportedCodec = "unsupported-codec"

	// RefusedTimescaleChanged is a second CMAF header for a track that declares
	// a different mdhd timescale.
	RefusedTimescaleChanged = "timescale-changed"

	// RefusedTimescaleUnusable is an init whose mdhd timescale is zero or
	// negative, which would reach the stage as "unknown" (timescale.go).
	RefusedTimescaleUnusable = "timescale-unusable"

	// RefusedBoxNotAllowed is a box this receiver refuses to let mp4ff decode
	// at all. See deniedIngestBoxes.
	RefusedBoxNotAllowed = "box-not-allowed"

	// RefusedTooManySamples is a fragment declaring more samples than
	// fragmentSamples allows.
	//
	// It is the bound the *byte* budget cannot express, and the fuzz target
	// found the gap: the cost of a fragment is not proportional to the bytes
	// it occupies. A moof inside the metadata bound can declare a quarter of a
	// million samples — mp4ff checks the count against the box size, and four
	// bytes of trun entry buy one — and each of those becomes an
	// api.MediaUnit, so a 16 MiB body of such fragments allocates hundreds of
	// megabytes and takes seconds. Measured: 11 fuzz workers reached 3.9 GiB
	// of resident memory and one was killed, with the engine reporting stalls
	// of several seconds per input on a single worker too.
	RefusedTooManySamples = "too-many-samples"

	// RefusedOffGrid is a *video* fragment whose boundary is not a multiple of
	// the channel's segment duration, on a channel that declared the inherited
	// anchor and therefore told this door what d is.
	//
	// It is the encoder's own numbering that is refused and not its media: the
	// position of a fragment on such a channel is tfdt / d (ING-14), so a
	// boundary between two positions is a fragment no anchor can place, and
	// re-fragmenting it is re-timing this packager does not do (PKG-6). The
	// fragment is dropped whole and the channel keeps running.
	//
	// Audio is not held to it, because it arithmetically cannot be: 2 s is
	// 96000 ticks of 48 kHz and an AAC frame is 1024 samples, so a boundary
	// falls 93.75 frames in and every audio fragment sits between two
	// positions (see cmafTrack.units).
	RefusedOffGrid = "off-grid"

	// RefusedTfdtNotWallclock is the *first* fragment of a session on an
	// inherited-timeline channel whose tfdt is nowhere near this door's own
	// clock.
	//
	// On that anchor the segment number is tfdt / d against a grid whose origin
	// is the Unix epoch, so an encoder that counts its timeline from **zero**
	// is exactly on the grid and refused by nothing else: the off-grid rule
	// does not fire, and place's 60 s plausibility clamp is deliberately off on
	// this path. The channel's live edge then lands in 1970, the packager's
	// deadline backstop fails the stage, and the only symptom an operator gets
	// is a restart every few seconds (runbook A25).
	RefusedTfdtNotWallclock = "tfdt-not-wallclock"

	// RefusedNotSyncStart is a video fragment whose first sample is not a sync
	// sample, on a channel that declared the inherited anchor.
	//
	// A segment can only start on a random-access point. On this path nothing
	// downstream checks that any more — the stage locks no IDR cadence, so
	// PKG-6's checkGOP and checkSegmentStart both return early on a zero
	// cadence — so it is checked here, where the fragment can still be refused
	// rather than packaged.
	RefusedNotSyncStart = "not-sync-start"
)

// errIngestRefused is what the read path returns when a rule refuses, carrying
// the reason the counter and the status are both derived from.
//
// A type rather than a sentinel per reason, because the reasons are a closed set
// of label values and a caller wants the one that applies rather than a chain of
// errors.Is: the handler counts it, answers ingestRefusalStatus and logs the
// detail.
type errIngestRefused struct {
	reason string
	detail string

	// counted says the refusal has already reached
	// open_origin_ingest_refusals_total. The door limiter counts its own three
	// (limits.go), so a handler that counted every refusal it answered would
	// double every rate refusal.
	counted bool

	// transport is the input that refused when it is not this door: an
	// hls-pull input's refusals name hls-pull (refusePull, #1248).
	transport string
}

func (e *errIngestRefused) Error() string {
	transport := e.transport
	if transport == "" {
		transport = TransportCMAFIngest
	}
	return fmt.Sprintf("ingest: %s refused %s: %s", transport, e.reason, e.detail)
}

func refuse(reason, format string, args ...any) error {
	return &errIngestRefused{reason: reason, detail: fmt.Sprintf(format, args...)}
}

// errIngestTruncated is a POST that ended in the middle of a box.
//
// It is the one error on this path that means "the connection dropped" rather
// than "the peer sent something wrong", and the difference is what separates a
// SourceLost from an ordinary end of request: a per-fragment POST ends cleanly
// thousands of times over a channel's life, and only a body that stopped
// mid-box says the encoder went away.
var errIngestTruncated = errors.New("ingest: a cmaf-ingest POST ended inside a box")

// errIngestIdle is a read deadline expiring under an open POST: the encoder
// holds its request and has sent nothing for as long as this receiver was
// prepared to wait.
//
// It is the second error on this path that is not the peer sending something
// wrong, and it was the last one that read as if it were. Every deadline a
// net.Conn enforces surfaces as os.ErrDeadlineExceeded, which arrives here out
// of mp4ff's box reader as an ordinary decode failure — so before #237 both of
// them, this door's own idle bound and the whole-request listeners.readTimeout,
// were logged and counted as RefusedFragmentMalformed with the detail "reading
// a box header: ... i/o timeout". An operator was being told their encoder sent
// garbage when this receiver's own clock had run out.
var errIngestIdle = errors.New("ingest: a cmaf-ingest POST delivered nothing before a read deadline")

// The per-fragment byte budget and the per-box bound (m3-contribution AD-9).
//
// The budget is 16 MiB, which is about 21 Mbps over the six-second fragment
// §6.3 item 3 gives as the upper end — generous for a contribution feed and
// four orders of magnitude below the allocation a single malformed length field
// asked for before mp4ff v0.56.0 bounded it. The metadata bound is 256 KiB
// (maxIngestMetadataBox) and applies to every top-level box that is not an
// mdat: a moof for a six-second fragment at 60 fps carries 360 sample entries
// and is a few kilobytes, a CMAF header is smaller, and a quarter megabyte of
// either is a box no encoder produces.
//
// Both are bounds on what is *read*, not checks on what was read. See
// budgetReader.
const (
	defaultFragmentBudget = 16 << 20

	// maxIngestMetadataBox is 256 KiB rather than a megabyte, and the reason is
	// the nesting rather than the width. mp4ff decodes a container's children
	// recursively, so the deepest nesting a box can ask for is its size over
	// eight bytes — 131 072 frames at a megabyte, which is stack exhaustion and
	// therefore the one failure `guard` cannot contain. 256 KiB caps it at
	// 32 768, and it still holds every real object by a wide margin: an ffmpeg
	// AVC CMAF header is 823 bytes, an HEVC one about a kilobyte, and the
	// largest legitimate moof this door accepts is a 4096-sample trun at 16
	// bytes an entry, which is 64 KiB.
	maxIngestMetadataBox = 256 << 10
)

// deniedIngestBoxes are the boxes this receiver refuses to hand to mp4ff, at
// any depth inside any object an encoder posts.
//
// **`sgpd` and `sbgp` are refused because mp4ff v0.56.0 amplified through one
// of them, and the fuzz target measured it.** go.mod now pins v0.61.0, whose
// `DecodeSgpdSR` bounds `descriptionLength` against the bytes left in the box
// (mp4/sgpd.go:64-72), so the refusal is defence in depth and no longer the
// only bound. At v0.56.0 `DecodeSgpdSR` read a
// per-entry `description_length` as a uint32 and never bounds it against the
// box it came out of, and `DecodeAlstSampleGroupEntry` then sizes two slices
// from `(description_length - mandatory) / 4`. A **478-byte** moof carrying one
// `alst` entry with `description_length` near 2^32 therefore allocates **4 GB**
// — measured with pprof: 99.85% of allocated space in that one function, and
// 96% of CPU, for seven seconds on one input.
//
// This is a *fifth* allocation of the class v0.56.0 bounded four of, and the
// v0.56.0 `alst` fix is the reason it is easy to miss: that fix stopped the
// *underflow* when the mandatory part is larger than the description, and left
// the case where the description is larger than the box. So the epic's premise
// that the four fixes are this decoder's whole hostile surface is not right, and
// the bound has to be ours.
//
// **Why a denylist and not an allowlist.** An allowlist of the boxes this
// receiver reads would close the whole class rather than one decoder, and it is
// the better bound — but the legitimate box set inside a CMAF header's `moov`
// is large (some thirty types before any codec-specific one), and an allowlist
// there would refuse conforming headers from encoders this door exists to
// serve. A denylist closes the hole that was measured, at the cost of not
// closing the next one, and that cost is stated rather than hidden: the class
// stays open for any other box until this receiver grows the allowlist.
//
// Nothing is lost by refusing these two. A sample-group description tells a
// reader which samples belong to which group; this packager reads none — not
// `traf.Sgpd`, not `stbl`'s — and CMAF requires neither in a fragment or a
// header. An encoder that sends one is told by name.
var deniedIngestBoxes = map[string]string{
	"sgpd": "a sample-group description, which this packager reads nowhere and " +
		"whose entry decoder allocates from a length field mp4ff does not bound",
	"sbgp": "a sample-to-group map, which is only meaningful beside the sgpd this door refuses",
}

// ingestContainers are the box types whose payload is a list of boxes, and
// therefore the only types scanIngestBoxes descends into.
//
// **The list mirrors mp4ff's own**, because a scan that descended anywhere mp4ff
// does not would read field bytes as box headers, and a scan that descended
// nowhere mp4ff does would miss what it is looking for. These are the types
// whose decoder in mp4ff v0.56.0 calls DecodeContainerChildren, plus the four
// sample-entry types this build can meet — a sample entry carries fields *and
// then* children (avcC, hvcC, esds, btrt), which is why they are here and why
// their fixed part is skipped before the walk.
//
// Getting this wrong the other way is what the first strict version of the scan
// did: it descended into every non-mdat box, read an ftyp's brand codes as a box
// header, and refused every well-formed stream in the suite. Seven tests said so
// at once, which is the cheapest possible way to learn it.
var ingestContainers = map[string]int{
	// The ISOBMFF containers, payload offset 0.
	"moov": 0, "trak": 0, "mdia": 0, "minf": 0, "stbl": 0, "mvex": 0,
	"moof": 0, "traf": 0, "edts": 0, "dinf": 0, "udta": 0, "sinf": 0,
	"schi": 0, "mfra": 0, "trgr": 0, "tref": 0, "trep": 0, "ilst": 0,
	"ludt": 0, "vexu": 0, "wvtt": 0,
	// The full boxes, whose version, flags and count precede their children.
	"stsd": 8, "dref": 8, "meta": 4,
	// The sample entries, whose fixed part precedes their children. A
	// SampleEntry is 8 bytes after the box header (reserved[6] plus
	// data_reference_index); a VisualSampleEntry adds 70 and an
	// AudioSampleEntry 20 (ISO/IEC 14496-12 12.1.3 and 12.2.3). So 78 and 28.
	//
	// These two numbers are the only arithmetic in this table and they are
	// therefore the only thing in it that can be wrong. 70 was wrong for the
	// visual one — the SampleEntry's own 8 bytes counted twice — and the walk
	// then landed on `depth` and `pre_defined`, read 0x0018/0xffff as a box
	// header, and refused every well-formed AVC header in the suite. Both are
	// pinned by TestAWellFormedHeaderPassesTheScanAndAHiddenSgpdDoesNot.
	"avc1": 78, "avc3": 78, "hvc1": 78, "hev1": 78,
	"mp4a": 28, "ac-3": 28, "ec-3": 28,
}

// maxIngestBoxDepth bounds the box tree this receiver walks before decoding.
//
// Eight is deeper than any object Interface 1 carries — moov/trak/mdia/minf/
// stbl/stsd/avc1/avcC is the deepest chain in a CMAF header, at eight — and it
// is what stops a peer from spending this node's stack on nesting alone.
const maxIngestBoxDepth = 8

// scanIngestBoxes walks a box's own bytes and refuses one that nests deeper
// than maxIngestBoxDepth, before mp4ff is asked to decode any of it.
//
// **The denial is not here.** It was, and the byte search in decodeScannedBox
// replaced it: that search runs over the whole payload this walk is handed a
// suffix of, and it runs first, so a denied name this walk could reach has
// already been refused by the time the walk starts. What is left here is the
// nesting bound.
//
// It walks headers only: four bytes of size, four of type, and a skip. It never
// looks at a payload, which is what makes it cheap enough to run on every box
// and honest enough to be a gate — there is nothing here to get wrong about a
// box's contents.
//
// **A box tree this function cannot walk is abandoned rather than refused**, and
// the round trip that arrived at that is worth the sentence. The first version
// returned without a refusal when a child's declared size did not fit what
// remained — on the reasoning that mp4ff would report the malformation itself —
// and the fuzz target went straight through the gap in one run: a 442-byte body
// whose `mfhd` declares 18 bytes instead of 16 desynchronises this walk from
// mp4ff's, the walk gives up, and mp4ff then reaches an `sgpd` the scan never
// looked at. Four point six gigabytes, same function as before. That made the
// walk strict; strict then refused well-formed streams in the suite the moment
// the container table was one offset out. The denial moved into
// decodeScannedBox's byte search, which does not depend on this walk tiling at
// all, and the leniency came back with it.
//
// So exactly two things here are refusals: a depth past the bound, and a
// container box declaring fewer bytes than its own fixed part. A size below a
// header and a size that does not fit return nil, which the comment inside that
// branch is what explains — the nesting bound is all that is left here, and a
// tree that does not tile does not nest.
func scanIngestBoxes(body []byte, depth int) error {
	if depth > maxIngestBoxDepth {
		return refuse(RefusedBoxNotAllowed,
			"an object nests boxes more than %d deep", maxIngestBoxDepth)
	}
	for at := 0; at+8 <= len(body); {
		size := int(binary.BigEndian.Uint32(body[at:]))
		name := string(body[at+4 : at+8])
		if size < 8 || at+size > len(body) {
			// Lenient again, and deliberately: a strict version of this refused
			// every well-formed stream in the suite the moment the container
			// table was one offset out, and the *denial* no longer depends on
			// this walk at all (see decodeScannedBox's byte search). What is
			// left here is the nesting bound, and a tree that does not tile
			// does not nest.
			return nil
		}
		if offset, container := ingestContainers[name]; container {
			if at+8+offset > at+size {
				return refuse(RefusedFragmentMalformed,
					"a %q box declares %d bytes, which is less than its own fixed part", name, size)
			}
			if err := scanIngestBoxes(body[at+8+offset:at+size], depth+1); err != nil {
				return err
			}
		}
		at += size
	}
	return nil
}

// fragmentSamples bounds what a fragment may cost in *units*, which is the
// cost the byte budget cannot see, on a reader that waits at most ceiling for a
// fragment (#2677; recommended, awaiting the user's decision).
//
// It is that ceiling times the fastest unit rate a reader takes: E-AC-3 at
// 48 kHz with one block per syncframe, 256 samples a unit (the shortest audio
// frame a door carries; timing's suspectBound states the same 256), 187.5
// units a second, above 60 fps video's 60. On the CMAF-Ingest door the ceiling
// is listeners.cmafIngest.sourceIdleTimeout, the bound past which the door
// takes a track to be gone, so a fragment it waits for is one it can take:
// 1500 at the default 8 s, and more for an operator who raised it for longer
// fragments, up to uncappedSamplesPerFragment from about 21.8 s (#2731 review
// r2 B4; recommended, awaiting the user's decision), so no sourceIdleTimeout
// reopens the amplification below.
//
// A reader nothing caps keeps uncappedSamplesPerFragment, the bound every
// reader had before: hls-pull, whose segment is one moof as long as the
// origin's EXTINF, and a CMAF-Ingest door with sourceIdleTimeout "0s".
//
// Each sits far below what a moof inside the metadata bound can declare —
// mp4ff validates a trun's sample count against the box size and four bytes of
// entry buy one sample, so a megabyte of moof can ask for a quarter of a
// million api.MediaUnits. It is checked before mp4ff is asked for the samples,
// for the same reason the box bound is checked before it is asked for a box.
func fragmentSamples(ceiling time.Duration) int {
	if ceiling <= 0 || ceiling >= uncappedSamplesPerFragment*eac3UnitSamples*time.Second/eac3SampleRate {
		return uncappedSamplesPerFragment
	}
	return int(int64(ceiling) * eac3SampleRate / eac3UnitSamples / int64(time.Second))
}

// uncappedSamplesPerFragment is fragmentSamples on a reader nothing caps:
// 4096, unchanged and with no source (#2677, owed).
const uncappedSamplesPerFragment = 4096

// eac3SampleRate and eac3UnitSamples are fragmentSamples' fastest unit rate.
const (
	eac3SampleRate  = 48000
	eac3UnitSamples = 256
)

// sourceIdleDefault is listeners.cmafIngest.sourceIdleTimeout's schema
// default, which sizes ingestUnitBuffer.
const sourceIdleDefault = 8 * time.Second

// budgetReader is the per-fragment byte budget, and it is the reader.
//
// This is the whole of AD-9's CMAF answer and the reason it is a type rather
// than a comparison: http.Request.Body on a chunked request yields bytes until
// the client stops and ContentLength is -1, so a budget applied *after* reading
// a fragment has already allocated it, and a decoder handed the body directly
// can be asked for as much memory as the peer feels like sending. This sits
// between the body and the box decoder, counts the fragment in progress, and
// refuses the moment the budget would be exceeded — so the decoder is never
// handed a reader that can outrun it.
//
// It also truncates the caller's buffer to what the budget leaves, which is
// what makes the refusal exact rather than approximate: mp4ff reads a box body
// with io.ReadFull, and a short read that then refuses is a refusal at the
// budget's byte rather than at the end of whatever block the kernel had ready.
//
// deliver is the door limiter's byte bound on the same bytes (limits.go), asked
// per read rather than per fragment because it is a rate and a fragment is a
// second or more of it.
type budgetReader struct {
	from      io.Reader
	budget    int64 // the per-fragment budget in force, which the refusal names
	remaining int64
	deliver   func(int) error

	// read is every byte this reader has taken off the body, across every
	// fragment. It is the assertion the budget's own test makes: a decoder
	// handed the body directly would read without bound, and this number is how
	// a test sees the difference.
	read int64

	// ended records that the body itself has run out.
	//
	// It is how a truncation is told from a malformation, and it has to be
	// recorded here because mp4ff does not pass one through: readBoxBody reads a
	// box payload with io.ReadAll over a LimitReader and reports a short body as
	// its own length mismatch rather than as io.ErrUnexpectedEOF (mp4/box.go:457
	// at v0.56.0). A receiver that read that message would be parsing an error
	// string; a receiver that asks the reader knows.
	ended bool

	// framed says the body's plain io.EOF is a framing met (Content-Length
	// reached, or the terminating zero chunk read), and a cut is the distinct
	// io.ErrUnexpectedEOF, as net/http's HTTP/1 server body reports them. Only
	// the CMAF-Ingest door knows that of its body; every other reader leaves it
	// false and a plain EOF stays the dropped connection the rule above says.
	framed bool
	// complete is that framed EOF having been seen.
	complete bool
	// gone is the input having gone away, whatever the box in hand was: the
	// peer reset the connection, or the door's body said so (errBodyGone).
	gone bool
}

// errBodyGone marks a CMAF-Ingest request body's read error as the input going
// away rather than the peer sending something wrong. See doorBody.
var errBodyGone = errors.New("ingest: the cmaf-ingest request body went away before it was complete")

func (r *budgetReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, refuse(RefusedFragmentTooLarge,
			"the fragment in progress reached the %d-byte budget", r.budget)
	}
	if int64(len(p)) > r.remaining {
		p = p[:r.remaining]
	}
	n, err := r.from.Read(p)
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		// io.ErrUnexpectedEOF is net/http's chunked reader reporting a body
		// cut inside a chunk: the same dropped connection as a plain EOF.
		r.ended = true
	}
	if r.framed && errors.Is(err, io.EOF) {
		r.complete = true
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, errBodyGone) {
		r.gone = true
	}
	r.remaining -= int64(n)
	r.read += int64(n)
	if n > 0 && r.deliver != nil {
		if refused := r.deliver(n); refused != nil {
			// The limiter has already counted this one under its own reason.
			// Zero bytes and not n: io.ReadFull, which mp4ff reads a header
			// with, drops an error that comes back with a full buffer, so a
			// refused read that filled it handed its bytes to the parser and
			// was counted again at every read after it (#492).
			return 0, &errIngestRefused{reason: RefusedBytes, detail: refused.Error(), counted: true}
		}
	}
	return n, err
}

// boundIngestBox refuses a box before mp4ff is asked to decode it.
//
// Three bounds and two reasons, and the split between the reasons is the fact
// an operator can act on rather than the shape of the check. A box that is not
// an mdat and is bigger than a megabyte is a box no encoder produces — it is
// the shape three of mp4ff v0.56.0's four bounded allocations are reached
// through, a *parameter set* inside a CMAF header rather than a moof/mdat pair —
// so it is named as the hostile box it is. The other two bounds are both the
// fragment being too big for this door, whether the excess is in one mdat or
// accumulates across the boxes of one fragment, and they share the reason an
// operator would look up: the fragment is larger than the budget.
//
// It is called with the remaining budget *after* DecodeHeader has taken the
// header's own bytes, so the comparison is against the payload.
func boundIngestBox(hdr mp4.BoxHeader, budget, remaining int64) error {
	payload := int64(hdr.Size) - int64(hdr.Hdrlen)
	switch {
	case hdr.Name != "mdat" && int64(hdr.Size) > maxIngestMetadataBox:
		return refuse(RefusedBoxTooLarge,
			"a %s box declares %d bytes and a box that is not an mdat may be %d",
			hdr.Name, hdr.Size, maxIngestMetadataBox)
	case int64(hdr.Size) > budget:
		return refuse(RefusedFragmentTooLarge,
			"a %s box declares %d bytes and the whole per-fragment budget is %d",
			hdr.Name, hdr.Size, budget)
	case payload > remaining:
		return refuse(RefusedFragmentTooLarge,
			"a %s box needs %d more bytes and the fragment budget has %d left",
			hdr.Name, payload, remaining)
	}
	return nil
}

// decodeScannedBox reads one box's payload, refuses a denied box anywhere
// inside it, and only then hands it to mp4ff.
//
// The payload is read into memory first, which costs nothing this receiver was
// not already paying: every non-mdat box is inside maxIngestMetadataBox, and
// mp4ff's own decoders read a box body into a slice before parsing it. What the
// buffer buys is the order — the scan happens before any decoder runs, which is
// the only place a bound on a decoder's allocation can go.
func decodeScannedBox(at uint64, header mp4.BoxHeader, from io.Reader) (mp4.Box, error) {
	// The box's own type first. scanIngestBoxes walks a payload, so without
	// this a denied box at the top level of a POST would never be looked at —
	// which is exactly what the first run of this function's test measured:
	// seven seconds and four gigabytes for one 32-byte sgpd.
	if why, denied := deniedIngestBoxes[header.Name]; denied {
		return nil, refuse(RefusedBoxNotAllowed, "a %s box is %s", header.Name, why)
	}
	payload := make([]byte, header.Size-uint64(header.Hdrlen))
	if _, err := io.ReadFull(from, payload); err != nil {
		return nil, err
	}

	// **The denial is a byte search and not a tree walk, and that is the third
	// version of this check rather than the first.**
	//
	// Walking the tree cannot be made to agree with mp4ff, because the two
	// advance differently: this walk steps over a child's *declared* size and
	// mp4ff's container decode continues from what the child's decoder actually
	// *consumed*. So a box that declares more than it reads — a 117-byte `mfhd`
	// whose decoder takes 8 — hides everything in the difference from the walk
	// while leaving it perfectly visible to mp4ff. The fuzz target found that
	// in the run after the walk was fixed, for another 4.6 GiB in the same
	// function, and a fourth version of the walk would have been the third
	// wrong one.
	//
	// Searching the bytes has no such assumption: if the four bytes are
	// anywhere in this box, no decoder in this process is going to be handed
	// them. The cost is a false positive on a metadata box that happens to
	// contain the four bytes in a field, and the consequence of one is a named
	// refusal rather than four gigabytes — which is the right way round. mdat
	// is not searched, because media bytes contain everything eventually.
	for name, why := range deniedIngestBoxes {
		if bytes.Contains(payload, []byte(name)) {
			return nil, refuse(RefusedBoxNotAllowed, "this %s box carries a %s box, which is %s",
				header.Name, name, why)
		}
	}

	// The nesting bound, which is all the walk is still for. It is best-effort
	// by construction — a tree that does not tile is not walked — and a tree
	// that does not tile does not nest either, because mp4ff's own recursion
	// ends where its children stop making sense.
	if offset, container := ingestContainers[header.Name]; container && len(payload) >= offset {
		if err := scanIngestBoxes(payload[offset:], 1); err != nil {
			return nil, err
		}
	}
	if header.Name == "moov" {
		if err := refuseNALLengthSize(payload); err != nil {
			return nil, err
		}
	}
	return mp4.DecodeBoxBody(at, header, bytes.NewReader(payload))
}

// nalLengthOffsets are the two video decoder configuration records and the byte
// each keeps lengthSizeMinusOne in, as its low two bits (ISO/IEC 14496-15
// §5.3.2.1.2 for avcC, §8.3.2.1.2 for hvcC).
var nalLengthOffsets = map[string]int{"avcC": 4, "hvcC": 21}

// nalSampleEntries are the sample entries whose child is an avcC or an hvcC.
var nalSampleEntries = map[string]bool{"avc1": true, "avc3": true, "hvc1": true, "hev1": true}

const (
	// stsdPreamble is stsd's version, flags and entry_count, before its first
	// sample entry (ISO/IEC 14496-12 §8.5.2).
	stsdPreamble = 8
	// visualSampleEntryFields is a VisualSampleEntry's fixed fields before its
	// child boxes: SampleEntry's 8 bytes and VisualSampleEntry's 70
	// (ISO/IEC 14496-12 §12.1.3).
	visualSampleEntryFields = 78
)

// refuseNALLengthSize refuses a CMAF header whose avcC or hvcC declares a NAL
// unit length other than 4 bytes (#408).
//
// Every sample this door accepts is passed through as it arrives, and the
// packager declares lengthSizeMinusOne 3 on every init it writes
// (internal/packager's nalLengthPrefix) — so a header declaring 1 or 2 bytes,
// which ISO/IEC 14496-15 allows, would have its samples served under a 4-byte
// declaration and not one of them would decode.
//
// **It reads the byte itself and runs before mp4ff sees the moov.** mp4ff
// v0.56.0 refuses both records with ErrLengthSize while decoding, which reached
// the operator as fragment-malformed — a conformant header blamed as a broken
// one, and a guarantee that was a library's side effect: an mp4ff that learned
// to accept other sizes would have turned this refusal into mis-framed output
// with nothing here noticing.
//
// **It walks the tree and does not search the bytes**, unlike the denial in
// decodeScannedBox, because the two mistakes cost opposite things. A denial's
// false positive is a named refusal of a box no encoder sends; this check's
// would be a conformant 4-byte encoder refused for carrying the four bytes
// "avcC" in a udta string or a free box, which is an outage. So the byte is read
// only where a record lives — moov/trak/mdia/minf/stbl/stsd, a visual sample
// entry, its avcC or hvcC child — by declared sizes. What a walk can miss is a
// tree that does not tile, which mp4ff then decodes on its own terms: a header
// no encoder writes, and not the case this exists for.
func refuseNALLengthSize(moov []byte) error {
	return withinBoxes(moov, []string{"trak", "mdia", "minf", "stbl", "stsd"}, func(stsd []byte) error {
		if len(stsd) < stsdPreamble {
			return nil
		}
		return eachChildBox(stsd[stsdPreamble:], func(entry string, body []byte) error {
			if !nalSampleEntries[entry] || len(body) < visualSampleEntryFields {
				return nil
			}
			return eachChildBox(body[visualSampleEntryFields:], func(name string, record []byte) error {
				offset, isRecord := nalLengthOffsets[name]
				if !isRecord || len(record) <= offset || record[0] != 1 {
					// Not a record, or one too short or of a version mp4ff
					// refuses on its own grounds.
					return nil
				}
				length := int(record[offset]&0x03) + 1
				if length == 4 {
					return nil
				}
				standing := "the header is conformant"
				if length == 3 {
					standing = "a size ISO/IEC 14496-15 does not allow"
				}
				return refuse(RefusedInitUnpackageable,
					"the CMAF header's %s declares %d-byte NAL unit lengths (lengthSizeMinusOne %d): "+
						"%s, but this receiver accepts 4-byte NAL unit lengths only; configure the "+
						"encoder to write 4-byte lengths (lengthSizeMinusOne 3)",
					name, length, length-1, standing)
			})
		})
	})
}

// withinBoxes calls visit with the payload of every box reached from body along
// path, one box type per level.
func withinBoxes(body []byte, path []string, visit func([]byte) error) error {
	if len(path) == 0 {
		return visit(body)
	}
	return eachChildBox(body, func(name string, payload []byte) error {
		if name != path[0] {
			return nil
		}
		return withinBoxes(payload, path[1:], visit)
	})
}

// eachChildBox calls visit with each box laid end to end in body, by declared
// size, and stops at the first one that does not fit.
func eachChildBox(body []byte, visit func(name string, payload []byte) error) error {
	for len(body) >= 8 {
		size, header := uint64(binary.BigEndian.Uint32(body)), uint64(8)
		switch size {
		case 0: // to the end of the enclosing box
			size = uint64(len(body))
		case 1: // a 64-bit largesize follows the type
			if len(body) < 16 {
				return nil
			}
			size, header = binary.BigEndian.Uint64(body[8:16]), 16
		}
		if size < header || size > uint64(len(body)) {
			return nil
		}
		if err := visit(string(body[4:8]), body[header:size]); err != nil {
			return err
		}
		body = body[size:]
	}
	return nil
}

// ingestItem is one complete unit of work read off a POST: a CMAF header, or a
// fragment.
//
// The budget is per item and the item is what the encoder sends as a whole, so
// this is also the granularity the drain closes a connection at (see
// cmafSession.read): never mid-box, so the encoder's retry of §6.2 item 5
// starts where a fragment starts.
type ingestItem struct {
	// Init is a CMAF header — §6.2 item 2's "at least one CMAF header after
	// step 1 for each track" — and is nil on a fragment.
	Init *mp4.InitSegment

	// Fragment is a moof and its mdat, and is nil on a CMAF header.
	Fragment *mp4.Fragment

	// Bytes is what this item cost off the wire, for the log and for the byte
	// accounting a queue-depth reading would want.
	Bytes int64

	// Prft is the last prft box read since the item before, on a fragment: the
	// sender's wall clock the door reports a one-way latency from (MON-17).
	Prft *mp4.PrftBox
}

// readIngestBoxes is one POST's read loop: top-level boxes off the body, under
// the budget, assembled into items.
//
// It owns the moof/mdat pairing rather than leaving it to the caller, because
// the pairing *is* what "the fragment in progress" means and the budget is
// expressed in those terms. Everything else a stream can carry at the top level
// — styp, prft, emsg, sidx, free, the mfra of §6.2 item 7's deprecated stop
// signal — is read, bounded, and dropped: none of it is a fragment and none of
// it changes a sample.
//
// The budget and the position both reset at the start of each item, and the
// position resetting is what makes GetFullSamples arithmetic work on a
// long-running POST: mp4ff computes a sample's offset as
// moof.StartPos + trun.DataOffset - mdat.PayloadAbsoluteOffset(), which is
// invariant under a shift of all three, so decoding every fragment in
// fragment-local coordinates gives the same answer as decoding it at its true
// offset in a stream that has been running for an hour.
//
// A clean end of body between items is a successful return: that is a
// per-fragment POST finishing, which happens once per fragment forever. A body
// that ends inside an item is errIngestTruncated, which is the dropped
// connection.
func readIngestBoxes(
	body io.Reader, budget int64, deliver func(int) error, onItem func(ingestItem) error,
) error {
	return readBoxes(body, budget, deliver, onItem, false)
}

// readFramedIngestBoxes is readIngestBoxes for a body whose plain io.EOF means
// the framing was met (budgetReader.framed): the CMAF-Ingest door's. A body
// that is complete by its framing and still ends inside a box, a box header, or
// a moof is the peer's malformed fragment and not a dropped connection (#1787).
func readFramedIngestBoxes(
	body io.Reader, budget int64, deliver func(int) error, onItem func(ingestItem) error,
) error {
	return readBoxes(body, budget, deliver, onItem, true)
}

func readBoxes(
	body io.Reader, budget int64, deliver func(int) error, onItem func(ingestItem) error, framed bool,
) error {
	reader := &budgetReader{from: body, budget: budget, remaining: budget, deliver: deliver, framed: framed}

	var (
		moof *mp4.MoofBox
		prft *mp4.PrftBox
		at   uint64 // the next box's position in item-local coordinates
		// begun is a styp having opened a fragment that only prft and emsg
		// boxes have followed since: they reset at and leave it begun (#1951).
		begun bool
	)
	for {
		if moof == nil && at == 0 {
			reader.remaining = budget
		}
		boxStart := reader.read
		header, err := mp4.DecodeHeader(reader)
		switch {
		case errors.Is(err, io.EOF) && moof == nil && at == 0 && (!framed || reader.read == boxStart && !begun):
			// The body ended between items: a per-fragment POST completing, or
			// a long-running one the encoder closed at a fragment boundary.
			return nil
		case reader.complete && (errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)) &&
			(reader.read > boxStart || moof != nil):
			// The framing was met and the body still stops mid-header or after
			// a moof: the peer sent it that way.
			return refuse(RefusedFragmentMalformed,
				"the body ended after %d bytes of a box header, with a moof pending: %t",
				reader.read-boxStart, moof != nil)
		case reader.complete && errors.Is(err, io.EOF) && (at != 0 || begun):
			// The framing was met right after a styp, or after a styp and then
			// prft or emsg boxes: a fragment begun that never started its media,
			// the peer's as the cases above are (#1790 O-b; the styp-led prft and
			// emsg by the user's decision on #1951). Other boxes after a styp
			// end the item as before.
			return refuse(RefusedFragmentMalformed, "the body ended after a styp, with no moof or mdat")
		case errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF):
			return errIngestTruncated
		case err != nil:
			var refused *errIngestRefused
			if errors.As(err, &refused) {
				return err
			}
			if reader.gone {
				return errIngestTruncated
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return errIngestIdle
			}
			return refuse(RefusedFragmentMalformed, "reading a box header: %v", err)
		}
		if err := boundIngestBox(header, budget, reader.remaining); err != nil {
			return err
		}

		var box mp4.Box
		if header.Name == "mdat" {
			// Streamed, not buffered: an mdat is the big box and mp4ff reads
			// its payload into MdatBox.Data anyway, so buffering it here would
			// hold it twice. It carries no boxes to scan.
			box, err = mp4.DecodeBoxBody(at, header, reader)
		} else {
			box, err = decodeScannedBox(at, header, reader)
		}
		if err != nil {
			var refused *errIngestRefused
			if errors.As(err, &refused) {
				return err
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return errIngestIdle
			}
			if reader.gone {
				return errIngestTruncated
			}
			if reader.ended && !reader.complete && uint64(reader.read-boxStart) < header.Size {
				// The body ran out inside this box: the connection dropped
				// rather than the peer sending something wrong. A box whose
				// every byte arrived with the body's end is a malformed one.
				return errIngestTruncated
			}
			return refuse(RefusedFragmentMalformed, "decoding a %s box: %v", header.Name, err)
		}
		at += header.Size

		switch typed := box.(type) {
		case *mp4.MoovBox:
			// A CMAF header. ftyp is read for its brands and is not required:
			// what this receiver needs from a header is the moov, and an
			// encoder that omits the ftyp on a repeat header (§6.2 item 6
			// retransmits it after an error) has still told us everything.
			item := mp4.NewMP4Init()
			item.AddChild(typed)
			cost := int64(at)
			at = 0
			if err := onItem(ingestItem{Init: item, Bytes: cost}); err != nil {
				return err
			}
		case *mp4.MoofBox:
			if moof != nil {
				return refuse(RefusedFragmentMalformed,
					"a second moof arrived before the first one's mdat")
			}
			moof = typed
		case *mp4.MdatBox:
			if moof == nil {
				return refuse(RefusedFragmentMalformed, "an mdat arrived with no moof before it")
			}
			fragment := mp4.NewFragment()
			fragment.AddChild(moof)
			fragment.AddChild(typed)
			cost := int64(at)
			moof, at = nil, 0
			item := ingestItem{Fragment: fragment, Bytes: cost, Prft: prft}
			prft = nil
			if err := onItem(item); err != nil {
				return err
			}
		default:
			// styp, prft, emsg, sidx, free, skip, mfra, anything unknown. Read
			// under the same bounds and dropped: an item's meaning comes from
			// its moov or its moof/mdat pair. A prft is kept for the fragment
			// it stamps, which is the next one (ISO/IEC 14496-12 §8.16.5),
			// and only with flags 24, its time taken as the box was written:
			// any other flags time the encoder or another clock, not the
			// send, and a latency from them would be wrong, not absent (#1663).
			if p, ok := box.(*mp4.PrftBox); ok && p.Flags == 24 {
				prft = p
			}
			if moof == nil && header.Name != "styp" {
				// Not part of a fragment and not the brand box that opens one,
				// so it is an item of its own that is now complete. Resetting
				// hands the next item a full budget rather than letting a
				// stream of free boxes spend a fragment's.
				at = 0
			}
		}
		begun = moof == nil && (header.Name == "styp" || begun && (header.Name == "prft" || header.Name == "emsg"))
	}
}

// deliveredTimescale is the timescale this receiver delivers every CMAF-Ingest
// track's timestamps in, and it is what ingest.SourceTimescale reports for this
// transport (timescale.go).
//
// 90 kHz, and the argument for it is in this file's header: the stage holds one
// inbound timescale for a whole channel, a CMAF-Ingest input's tracks do not
// agree about theirs, so some track has to be converted whatever is decided —
// and converting into 90 kHz is the identity for a video track counted in
// 90 kHz (which is what ffmpeg's dash muxer produces) and exact for 48 kHz
// audio in 1024-sample frames.
const deliveredTimescale = timing.MPEG2TSTimescale

// rescaleTicks converts a tick count from one timescale into another and says
// whether it was exact.
//
// The exactness is returned rather than logged here because the caller knows
// which track and can say it once (cmafTrack.rescale).
//
// The whole quotient is scaled separately from the remainder rather than
// multiplying first, and that is not a micro-optimisation: a **wall-clock-based
// tfdt** is what a conforming contribution encoder for the inherited anchor
// produces (the position there is tfdt / d, so only a tfdt counted from the
// grid's own origin puts a channel at the live edge), and that is ~1.6e14 ticks
// at 90 kHz today. The one-line value × to form overflows an int64 at 48 kHz
// audio inside the next decade and at 240000 immediately. Splitting is exactly
// as exact: the remainder is below `from` by construction, so the residue test
// is the same test, and remainder × to stays below 2^32 × to.
//
// **What splitting does not bound is quotient × to** (#555), which grows with
// to/from: a value at maxIngestTicks from a 25 Hz track is 2^52 × 3600 ticks of
// 90 kHz, past an int64. A result that cannot be held is therefore returned as
// math.MaxInt64 and inexact rather than wrapped negative, and the caller's
// bound on the converted value (maxIngestTicks) refuses it.
func rescaleTicks(value, from, to int64) (int64, bool) {
	if from == to {
		return value, true
	}
	quotient, remainder := value/from, value%from
	if quotient > (math.MaxInt64-to)/to {
		return math.MaxInt64, false
	}
	scaled := remainder * to
	return quotient*to + scaled/from, scaled%from == 0
}

// wallclockPositions is how far from the clock its channel judges positions on
// (branch.judged) the first fragment of an inherited timeline may sit, counted
// in grid positions, on a channel whose packager's deadline backstop is
// backstop positions (CompositeOptions.DeadlineBackstop): the backstop itself,
// the window's positions as the channel was started (#2677; awaiting the
// user's decision), 30 at the defaults, 60 s. It was 10000 from the wall
// clock, 5.6 hours at d = 2 s, an order of magnitude inside a backstop of
// 100000. Zero, a session no channel built, bounds nothing.
//
// It is measured on the channel's clock and not the wall's because that is the
// clock the restart loop below runs on, and because a resumed
// hls-program-date-time channel's catch-up starts the window behind the
// origin's listed edge (D-2520-6), which is itself behind the wall: on the
// wall clock that first segment is past the window by the origin's latency,
// and on the held clock it is not.
//
// The failure it catches is a timeline that was never wall-clock: an encoder
// counting from zero is ~1.79e9 seconds away today, hundreds of millions of
// positions, so that shape is caught at any bound. The bound has to be *small
// enough to fire before the restart loop* and *large enough that nothing
// legitimate trips it*:
//
//   - Small enough: past the backstop the channel restarts every few seconds
//     with the restart loop as its only symptom (runbook A25). A feed k
//     positions behind leaves the packager about k less its deadline grace
//     overdue at once, so refusing past the backstop means the packager never
//     meets more than it resolves, and this refusal — named, counted, one
//     line — is what an operator meets instead.
//   - Large enough: a feed late by less than the window is one the inherited
//     anchor takes and counts late, and a resumed hls-pull channel's catch-up
//     fetches media up to the window behind the held clock from an origin that
//     still lists it (#2520); media further behind is past anything the
//     channel lists. A tenth of the backstop, the recommendation posted on
//     #2677, refused both.
//     A resumed encoder that was paused is checked against the *door's* clock
//     and not against its own last fragment, so a pause of any length is not
//     what this measures.
//
// It is a count of positions rather than a duration for the reason d reaches
// this door at all: the thing that breaks is `tfdt / d`, so the bound belongs
// in the units of that division and scales with the grid the operator chose.
func wallclockPositions(backstop int64) int64 {
	return backstop
}

// judgedAt is the instant a first fragment's distance is measured from: the
// clock the channel judges its positions on at arrival (branch.judged), or
// arrival itself on a track no channel's branch set up.
func (t *cmafTrack) judgedAt(arrival time.Time) time.Time {
	if t.judged == nil {
		return arrival
	}
	return t.judged(arrival)
}

// judged is the clock the channel judges its positions on at wall instant t,
// the one the packager's deadline backstop runs on, read through this input's
// views of the channel's clocks: t less the arrival clock's catch-up hold (an
// arrival-time catch-up; a view reads no socket queue's) and the frontier's
// lag (an hls-program-date-time channel's listings, and its catch-up,
// D-2520-6). The sink reads frontier.At(Arrivals.At(wall)) through a
// FrontierView, which also holds back for its pushed tracks, so this clock can
// run ahead of the sink's by that hold: the check is stricter than the sink's
// clock, never laxer. A CMAF-Ingest channel has no frontier and no
// catch-up, so there it is the wall clock.
func (b *branch) judged(t time.Time) time.Time {
	at := b.options.Arrivals.At(t)
	return at.Add(-b.options.Frontier.Lag(at))
}

// wallclock refuses a first fragment whose timeline is not this door's.
//
// The comparison is against the instant the POST arrived, which came off
// CompositeOptions.Clock (NFR-5) — the same clock the anchor would snap an
// arrival-time channel to, so a test scripts this refusal rather than waiting
// for a real one.
func (t *cmafTrack) wallclock(base int64, arrival time.Time) error {
	expected := arrival.Unix()*deliveredTimescale +
		int64(arrival.Nanosecond())*deliveredTimescale/int64(time.Second)
	delivered, _ := t.rescale(base)

	away := delivered - expected
	if away < 0 {
		away = -away
	}
	positions := wallclockPositions(t.backstop)
	if bound := positions * t.grid; positions > 0 && away > bound {
		return refuse(RefusedTfdtNotWallclock,
			"this channel numbers its segments tfdt/d against a grid that starts at the Unix "+
				"epoch, and the first fragment's tfdt is %d positions from this channel's clock "+
				"(bound %d): the encoder's timeline is not wall-clock, so the channel's live "+
				"edge would be at %s",
			away/t.grid, positions,
			time.Unix(delivered/deliveredTimescale, 0).UTC().Format(time.RFC3339))
	}
	return nil
}

// maxIngestTicks is the largest decode time this receiver accepts.
//
// 2^52 ticks, which is 1585 years at 90 kHz. A tfdt beyond it is refused rather
// than wrapped: api.MediaUnit.DTS is an int64, and a wrapped decode time would
// place a fragment before the epoch.
//
// It was 2^44 — 194 days at 90 kHz — on the argument that no live channel runs
// longer and that value × 90000 then stays inside an int64. The first half was
// true of a timeline that starts at zero and false of the one ING-14 needs: the
// inherited anchor numbers a fragment by tfdt / d against a grid whose origin is
// the Unix epoch, so an encoder that puts a channel at the live edge counts from
// that origin too and is at 2^47 ticks today — refused outright by the old
// bound. The second half is now rescaleTicks' own business, which divides before
// it multiplies and saturates a product it cannot hold, so this bound is about
// what a decode time can *mean* rather than about what an intermediate product
// can hold.
//
// It is a count of *delivered* ticks, 90 kHz, and it is applied to the tfdt
// after conversion (#555). Applied to the encoder's own number it held only for
// a timescale near 90000: from a 25 Hz track a tfdt inside 2^52 converts to
// 3600 times that, and the conversion wrapped an int64 negative.
//
// The bound is on the converted tfdt, not on every unit after it (#795). A
// fragment's later units can pass it by at most one fragment's span, at most
// fragmentSamples × (2^32 − 1) encoder ticks, and the metadata bound keeps the
// samples under a quarter million: under 4.1e18 delivered at an mdhd timescale
// of 25, which cannot wrap an int64. A negative PTS at tfdt 0 is legal (a
// signed trun version 1 composition offset), and the stage rebases it.
const maxIngestTicks = int64(1) << 52

// cmafTrack is one track's state across the POSTs that carry it: what its CMAF
// header said, and what the last fragment left behind.
//
// It lives for the life of the session and not for the life of a request,
// because §6.2 item 3's shape is one request per segment: the header arrives in
// its own POST and every fragment after it in another. A per-request state would
// refuse every fragment after the first under RefusedNoInit.
type cmafTrack struct {
	// id is the declared track this feeds.
	id api.TrackID

	// timescale is the mdhd timescale this track's header declared — the
	// encoder's own, before conversion. Zero means no header has arrived.
	timescale int64

	// trex is the track's defaults from the header's mvex, which a trun relies
	// on for any per-sample field it does not carry itself.
	trex *mp4.TrexBox

	// sets is the parameter-set epoch the header opened, and announced says it
	// has ridden out on a unit. api.MediaUnit's rule is that the sets ride on
	// the one unit that opens the epoch (media.go), and for this transport that
	// unit is the first sample of the first fragment after the header.
	sets      *api.ParamSets
	announced bool

	// hdr is the HDR SEI this track's samples carried, which a CMAF header
	// does not hold (hdrsei.go). What a unit announces is sets joined with
	// it, and sets alone is what a header is compared against.
	hdr hdrSEI

	// label is the group label of §6.3 item 12, empty when the header carried
	// none.
	label string

	// inexact records that a conversion into the delivered timescale left a
	// residue, so the warning is said once per track rather than per sample.
	inexact bool

	// grid is the channel's segment duration in the delivered timescale, or
	// zero when the channel stated none. Non-zero is a channel on the inherited
	// anchor, and it is what the two checks above are made against — see this
	// file's header and CompositeOptions.SegmentDuration.
	grid int64

	// backstop is CompositeOptions.DeadlineBackstop, which the wall-clock
	// bound is derived from (wallclockPositions), and judged the clock it is
	// measured on (branch.judged); nil measures on the arrival instant.
	backstop int64
	judged   func(time.Time) time.Time

	// ceiling is the longest this reader waits for a fragment, which the
	// sample bound is derived from (fragmentSamples): the CMAF-Ingest door's
	// sourceIdleTimeout, and zero for hls-pull, whose segments nothing caps.
	ceiling time.Duration

	// placed records that a fragment of this session has already been accepted,
	// so the wall-clock bound is checked on the first one and on the first
	// after a resume — a session is one bind, so the first fragment of a
	// session is both. Checking every fragment would refuse a stream whose
	// encoder drifts hours over a long run, which is not what the bound is
	// about.
	placed bool

	// video says this track's header declared a video codec, from
	// paramsets.KindOf rather than from a second reading of the codec list. The
	// sync-start rule is a video rule: an audio track opens no segment and has
	// no random-access points to lose.
	video bool

	// lastItem is when this track last had a complete item handed to it — a
	// CMAF header or a fragment — and zero until the first one. It is what the
	// door's idle bound is measured against (cmafSession.watchIdle), and it is
	// written under the session's writing lock like everything else here.
	lastItem time.Time

	// idled is the lastItem whose silence the door has already counted under
	// the idle bound, so one silence is counted once whichever of the door's
	// two clocks saw it first, and the next item re-arms the count.
	idled time.Time

	// editList says this track's header carried an edit list that displaces
	// its media (an elst entry with a positive media_time), and offsetRead
	// that the first fragment after that header has been read for the IDR
	// offset undisplacedOffset reports.
	editList, offsetRead bool

	// displacement is that edit list's media_time in delivered ticks, or zero:
	// how much earlier than its composition times the encoder says this
	// track's media presents. units applies it to audio on both anchors (#828)
	// and to video on the arrival anchor (#739).
	displacement int64

	// waiting is the end, in delivered ticks, of the position this track's
	// last fragment left open, and leftOpen says it left one: its last sample
	// ended short of that position's end, so the packager completes the
	// position only on this track's next unit (behind, #1266).
	waiting  int64
	leftOpen bool
}

// undisplacedOffset is the IDR composition offset the packager normalises away
// on this channel with nothing in the encoder's own header to say it should
// (#317), or zero.
//
// On the inherited anchor the packager writes every video position's offsets
// less its IDR's, so the IDR presents at d·N (internal/packager's normOf, the
// user decision of 2026-09-24). A writer that gives its IDR a positive offset
// and carries an elst of it on video means exactly that, and loses nothing.
// One that carries no elst meant its first picture that much later against its
// audio, and is now shown that much earlier. Only the encoder's header can tell
// the two apart, and the door is the one place that reads it.
//
// It reads the first fragment after a header and no other, because that is the
// encoder's stated shape; the caller says it once per track either way.
func (t *cmafTrack) undisplacedOffset(units []api.MediaUnit) time.Duration {
	if t.offsetRead || !t.video || t.grid == 0 || len(units) == 0 {
		return 0
	}
	t.offsetRead = true
	if first := units[0]; !t.editList && first.RandomAccess && first.PTS > first.DTS {
		return time.Duration((first.PTS - first.DTS) * int64(time.Second) / deliveredTimescale)
	}
	return 0
}

// behind is how far a fragment arrived after the end of the earliest position
// it completes, and the bound it is past, or zeros when it is within it (#346).
//
// On the inherited anchor a position is tfdt / d with no arrival residual, and
// the packager's deadline backstop closes position N at d·(N+1) plus
// timing.DeadlineGraceSegments·d on the wall clock. The packager completes a
// position on the sample whose stated end reaches the next one (#1266), so a
// fragment is in time when it arrives no more than that grace after the end of
// the position its first sample falls in — for a whole-segment fragment, its
// own end. One exception: when this track's last fragment left a position
// open, this fragment's first unit is what completes it, and that position's
// end is the earlier one to be in time for — unless the fragment starts past
// that end: the track was quiet, the backstop closed the open position in the
// gap, and the fragment is measured against its own (#1275). The arrival
// anchors absorb an encoder's delivery delay in the anchor; this one cannot,
// so an encoder running further behind than the grace loses the channel for
// as long as it runs. Behaviour is not changed for it — the user's decision on
// #346 is to name it.
func (t *cmafTrack) behind(units []api.MediaUnit, arrival time.Time) (lag, bound time.Duration) {
	if t.grid == 0 || len(units) == 0 {
		return 0, 0
	}
	ends := (units[0].DTS/t.grid + 1) * t.grid
	if t.leftOpen && units[0].DTS <= t.waiting {
		ends = min(ends, t.waiting)
	}
	last := units[len(units)-1]
	t.waiting = (last.DTS/t.grid + 1) * t.grid
	t.leftOpen = last.DTS+last.Duration < t.waiting

	now := arrival.Unix()*deliveredTimescale +
		int64(arrival.Nanosecond())*deliveredTimescale/int64(time.Second)
	ticks, limit := now-ends, timing.DeadlineGraceSegments*t.grid
	if ticks <= limit {
		return 0, 0
	}
	return time.Duration(ticks * int64(time.Second) / deliveredTimescale),
		time.Duration(limit * int64(time.Second) / deliveredTimescale)
}

// displacesMedia is how far a track's edit list moves its presentation, in the
// track's timescale: the media_time of its first entry whose media_time is
// positive, or zero. An empty edit, media_time -1, and an identity one,
// media_time 0, move nothing.
func displacesMedia(trak *mp4.TrakBox) int64 {
	if trak.Edts == nil {
		return 0
	}
	for _, elst := range trak.Edts.Elst {
		for _, entry := range elst.Entries {
			if entry.MediaTime > 0 {
				return entry.MediaTime
			}
		}
	}
	return 0
}

// readInitSegment is what a CMAF header tells this receiver about a track.
//
// It reads four things and refuses rather than guessing about any of them: the
// mdhd timescale (§6.3 item 4's number, and the one the conversion is from), the
// mvex defaults a trun leans on, the decoder configuration the parameter-set
// epoch is built from, and the labl of §6.3 item 12.
//
// No mp4ff type reaches pkg/api through it (NFR-10): what crosses out is an
// api.ParamSets of raw records, an int64 and two strings, which is the same rule
// internal/paramsets states for the parse half of the wrap.
func readInitSegment(init *mp4.InitSegment) (timescale int64, trex *mp4.TrexBox,
	sets *api.ParamSets, label string, err error) {

	if init.Moov == nil {
		return 0, nil, nil, "", refuse(RefusedFragmentMalformed, "a CMAF header carries no moov")
	}
	if len(init.Moov.Traks) != 1 {
		// §6.2 item 8 has one track per connection, and a header with two
		// tracks does not say which one this POST is for. Refused rather than
		// resolved by taking the first, which would silently package one track
		// as another.
		return 0, nil, nil, "", refuse(RefusedFragmentMalformed,
			"a CMAF header carries %d tracks and Interface 1 posts one track per connection",
			len(init.Moov.Traks))
	}
	// Every box on the way to the two things this reads is checked, including
	// tkhd — which is not there for symmetry. A trak with no tkhd panicked
	// this function on the trex lookup below, found by FuzzCMAFIngestFragment
	// in three and a half minutes on an input whose whole moov is the letter
	// "0" repeated with valid box headers around it. A malformed CMAF header
	// is the *ordinary* case on a door reachable from the internet (ING-12),
	// so every one of these is a named refusal and not a nil dereference.
	trak := init.Moov.Traks[0]
	if trak.Tkhd == nil || trak.Mdia == nil || trak.Mdia.Mdhd == nil || trak.Mdia.Minf == nil ||
		trak.Mdia.Minf.Stbl == nil || trak.Mdia.Minf.Stbl.Stsd == nil {
		return 0, nil, nil, "", refuse(RefusedFragmentMalformed,
			"a CMAF header's track is missing a box this receiver reads: "+
				"tkhd, mdia, mdhd, minf, stbl or stsd")
	}
	if declared := trak.Mdia.Mdhd.Timescale; declared == 0 {
		return 0, nil, nil, "", refuse(RefusedTimescaleUnusable,
			"a CMAF header declares an mdhd timescale of 0, so no decode time it carries has a unit")
	}
	timescale = int64(trak.Mdia.Mdhd.Timescale)

	if init.Moov.Mvex != nil {
		for _, candidate := range init.Moov.Mvex.Trexs {
			if candidate.TrackID == trak.Tkhd.TrackID {
				trex = candidate
				break
			}
		}
	}

	sets, err = paramSetsFromStsd(trak.Mdia.Minf.Stbl.Stsd)
	if err != nil {
		return 0, nil, nil, "", err
	}
	if err := describable(*sets); err != nil {
		return 0, nil, nil, "", err
	}
	return timescale, trex, sets, groupLabel(trak), nil
}

// describable asks the packager's own reader whether it can describe this epoch,
// and refuses the header at the door if it cannot (#178).
//
// **Why the door and not two packages later.** internal/paramsets is what turns
// an epoch into the things a manifest and an init segment need — a codec
// string, a coded size, a channel count — and it bounds what it will answer
// for: an AudioSpecificConfig outside the audio M1 packages is refused by name
// (boundedAACConfig), as is a coded size that does not fit its fields
// (boundedDimensions). Until this call existed, this receiver never asked. Such
// an epoch was accepted here, reached internal/channel, failed in
// describeTrack → InitSegment → describeAudio, and the sink's answer was
// s.unpackageable: **that track's units were dropped silently**, with no
// counter and no log at that site. The channel ran without its audio and
// nothing said why.
//
// Asking here changes nothing about the media — those units were never going to
// be packaged — and everything about the operator: one counter under a closed
// reason, one log line naming the reader's own objection, one 415, and the
// channel carrying on with its other tracks.
//
// It asks exactly what the packager asks and nothing more. The video half is
// the codec string and the dimensions; the audio half is the codec string,
// which is where the channel count and the sampling frequency are bounded. A
// check of this package's own invention would be a second opinion to keep equal
// with the first, which is the failure this call exists to remove.
func describable(sets api.ParamSets) error {
	if paramsets.KindOf(sets) == paramsets.KindAudio {
		if _, _, _, err := paramsets.AudioCodecString(sets); err != nil {
			return refuse(RefusedInitUnpackageable,
				"this packager cannot describe the CMAF header's audio: %v", err)
		}
		return nil
	}
	if _, err := paramsets.VideoCodecString(sets); err != nil {
		return refuse(RefusedInitUnpackageable,
			"this packager cannot describe the CMAF header's video: %v", err)
	}
	if _, _, err := paramsets.VideoDimensions(sets); err != nil {
		return refuse(RefusedInitUnpackageable,
			"this packager cannot describe the CMAF header's coded size: %v", err)
	}
	return nil
}

// paramSetsFromStsd builds the parameter-set epoch from a CMAF header's decoder
// configuration.
//
// The records are the ones internal/packager's mux half expects to read back —
// raw SPS/PPS/VPS NAL units for the two video codecs, the AudioSpecificConfig
// for AAC, and the whole encoded dac3 or dec3 box for the two Dolby codecs,
// which is the shape internal/demux/es already produces for each
// (internal/demux/es/avc.go, adts.go, ac3.go). Reading them off a CMAF header
// rather than out of the samples is the one asymmetry with the transport-stream
// path, and it is what §6.3 item 8 permits: "avc1/hvc1 MAY be used (parameter
// sets in the CMAF header)".
//
// A codec this build does not package is refused by name with 415, which is
// §5.3 item 5b's own code for it. A codec it *does* package whose decoder
// configuration carries no parameter set earns RefusedInitUnpackageable and the
// same 415: the four shapes below are a sequence header this build cannot turn
// into an init segment, which is that reason's fact and not this one's (#180).
func paramSetsFromStsd(stsd *mp4.StsdBox) (*api.ParamSets, error) {
	switch {
	case stsd.AvcX != nil && stsd.AvcX.AvcC != nil:
		records := append([][]byte{}, stsd.AvcX.AvcC.SPSnalus...)
		records = append(records, stsd.AvcX.AvcC.PPSnalus...)
		if len(stsd.AvcX.AvcC.SPSnalus) == 0 || len(stsd.AvcX.AvcC.PPSnalus) == 0 {
			// internal/paramsets.SplitAVC refuses the same shape one stage
			// later, and refusing it here names the CMAF header rather than
			// the packager.
			return nil, refuse(RefusedInitUnpackageable,
				"an avcC carries %d SPS and %d PPS records, and an avc track needs at least one of each",
				len(stsd.AvcX.AvcC.SPSnalus), len(stsd.AvcX.AvcC.PPSnalus))
		}
		return &api.ParamSets{Codec: api.CodecAVC, Records: records}, nil

	case stsd.HvcX != nil && stsd.HvcX.HvcC != nil:
		var records [][]byte
		for _, kind := range []hevc.NaluType{hevc.NALU_VPS, hevc.NALU_SPS, hevc.NALU_PPS} {
			records = append(records, stsd.HvcX.HvcC.GetNalusForType(kind)...)
		}
		if len(records) == 0 {
			return nil, refuse(RefusedInitUnpackageable, "an hvcC carries no parameter sets")
		}
		return &api.ParamSets{Codec: api.CodecHEVC, Records: records}, nil

	case stsd.Mp4a != nil:
		if stsd.Mp4a.Esds == nil || stsd.Mp4a.Esds.DecConfigDescriptor == nil ||
			stsd.Mp4a.Esds.DecConfigDescriptor.DecSpecificInfo == nil {
			return nil, refuse(RefusedInitUnpackageable,
				"an mp4a sample entry carries no AudioSpecificConfig")
		}
		config := stsd.Mp4a.Esds.DecConfigDescriptor.DecSpecificInfo.DecConfig
		if len(config) == 0 {
			return nil, refuse(RefusedInitUnpackageable,
				"an mp4a sample entry carries an empty AudioSpecificConfig")
		}
		return &api.ParamSets{Codec: api.CodecAAC, Records: [][]byte{bytes.Clone(config)}}, nil

	case stsd.AC3 != nil && stsd.AC3.Dac3 != nil:
		record, err := encodeIngestBox(stsd.AC3.Dac3)
		if err != nil {
			return nil, err
		}
		return &api.ParamSets{Codec: api.CodecAC3, Records: [][]byte{record}}, nil

	case stsd.EC3 != nil && stsd.EC3.Dec3 != nil:
		record, err := encodeIngestBox(stsd.EC3.Dec3)
		if err != nil {
			return nil, err
		}
		return &api.ParamSets{Codec: api.CodecEAC3, Records: [][]byte{record}}, nil
	}
	return nil, refuse(RefusedUnsupportedCodec,
		"a CMAF header's sample entry is for a codec this build does not package")
}

// encodeIngestBox serialises one box, which is the record shape the packager
// decodes back for the two Dolby codecs — the whole box rather than its payload,
// so the record says what it is (internal/demux/es/ac3.go's encodeBox).
func encodeIngestBox(box mp4.Box) ([]byte, error) {
	var out bytes.Buffer
	if err := box.Encode(&out); err != nil {
		return nil, refuse(RefusedFragmentMalformed, "re-encoding a %s record: %v", box.Type(), err)
	}
	return out.Bytes(), nil
}

// groupLabel is the track's label, per §6.3 item 12 and the NOTE under it.
//
// The clause is a SHOULD and its NOTE is specific about which of several labels
// is the name: "For localized names (e.g. labels in different languages)
// multiple 'labl' boxes need to be used as well as a single group label. In this
// case the group label will be set as the 'NAME' attribute in HLS, and the other
// labels will be included in a localization dictionary." So the group label is
// the one to report and the per-language ones are not.
//
// A header with exactly one labl and no group flag is read as that label, which
// is the single-language case the same clause admits ("Multiple 'labl' boxes MAY
// be present"). A header with several labls and no group label is a header this
// receiver cannot pick a name out of, and it reports none rather than picking
// the first — the caller says so once.
//
// It never renames anything. §6.3 item 12's own fallback is that "the receiving
// entity MAY derive a label from other available track metadata, or the output
// label field remains unset", and in this pipeline the track's name is a
// storage-key component declared by the operator (input.cue #Track.name): it
// appears in every segment URL and every store key, so a label off the wire
// cannot become it.
func groupLabel(trak *mp4.TrakBox) string {
	if trak.Udta == nil || len(trak.Udta.Labls) == 0 {
		return ""
	}
	for _, labl := range trak.Udta.Labls {
		if labl.IsGroupLabel() {
			return labl.Label
		}
	}
	if len(trak.Udta.Labls) == 1 {
		return trak.Udta.Labls[0].Label
	}
	return ""
}

// header applies one CMAF header to this track's state.
//
// A repeat of the same header is not an event: §6.2 item 6 has an ingest source
// retransmit the CMAF header after any error response, and §3's own definition
// of a CMAFstream says "because of retransmission of fragments and headers"
// such a stream "may not fully conform to a CMAF track file" and that "the
// receiving entity can filter out retransmitted fragments and headers". So an
// identical header is absorbed silently, and a header whose parameter sets
// differ opens a new epoch — which is ADR-0004's rule, reached here through the
// same comparison the transport-stream path makes on records.
//
// A header that changes the *timescale* is refused by name, because the samples
// already delivered were converted under the old one and re-deriving them would
// be re-timing this packager does not do (PKG-6).
func (t *cmafTrack) header(init *mp4.InitSegment) (opened bool, label string, err error) {
	timescale, trex, sets, labl, err := readInitSegment(init)
	if err != nil {
		return false, "", err
	}
	if t.timescale != 0 && timescale != t.timescale {
		return false, "", refuse(RefusedTimescaleChanged,
			"a second CMAF header declares an mdhd timescale of %d and this track has been counting in %d",
			timescale, t.timescale)
	}
	// The edit list moves every unit's times, so its media_time meets the bound
	// a tfdt meets (maxIngestTicks), on the delivered value for the same reason
	// (#555); a conversion that saturates is past it. Unbounded, a version 1
	// elst of 2^62 put every unit that far before the epoch (#955).
	mediaTime := displacesMedia(init.Moov.Traks[0])
	displacement, exact := rescaleTicks(mediaTime, timescale, deliveredTimescale)
	if displacement > maxIngestTicks {
		return false, "", refuse(RefusedFragmentMalformed,
			"a CMAF header's edit list declares a media_time of %d at timescale %d, past the %d "+
				"ticks of %d Hz this receiver counts to", mediaTime, timescale, maxIngestTicks,
			deliveredTimescale)
	}
	t.timescale, t.trex, t.label = timescale, trex, labl
	t.displacement, t.editList, t.offsetRead = displacement, mediaTime > 0, false
	t.inexact = t.inexact || !exact
	// The kind, from the codec identity the header declared, because the
	// sync-start rule below is a video rule (paramsets.KindOf is the one place
	// "AAC is audio" lives).
	t.video = sets != nil && paramsets.KindOf(*sets) == paramsets.KindVideo
	if t.sets != nil && sameParamSets(t.sets, sets) {
		return false, labl, nil
	}
	// The HDR SEI in force ends here when the new SPS is not HDR (#557); the
	// first sample after this header is observed after it, so its own SEI
	// still joins the epoch.
	t.hdr.renew(sets, t.sets)
	t.sets, t.announced = sets, false
	return true, labl, nil
}

// sameParamSets is the epoch comparison, and it is the same one
// internal/demux/es makes: two epochs are the same epoch when their codec
// matches and their records are equal as an *ordered* sequence of byte strings
// (api.ParamSets' own rule), so a header that re-sent the same sets in a
// different order would open a Configuration for nothing.
//
// It is one function for both producer doors rather than one each. A CMAF
// header and an Enhanced RTMP sequence header are the same event — a track
// re-declaring its parameter sets — and the rule that decides whether one of
// them opens a Configuration is ADR-0004's, not the transport's. Two copies of
// it could drift, and a copy that loosened on one door would open an epoch the
// other door would have absorbed.
//
// nil is a track that has no sets yet, so two of them are the same epoch and a
// declared one never matches an undeclared one.
func sameParamSets(a, b *api.ParamSets) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Codec == b.Codec && slices.EqualFunc(a.Records, b.Records, bytes.Equal)
}

// rescale converts one of this track's tick counts into the delivered
// timescale and records that a conversion left a residue, so the caller can say
// it once per track rather than once per sample.
func (t *cmafTrack) rescale(value int64) (int64, bool) {
	converted, exact := rescaleTicks(value, t.timescale, deliveredTimescale)
	if !exact {
		t.inexact = true
	}
	return converted, exact
}

// units is one fragment's samples as access units.
//
// The two facts this exists for:
//
//   - **The tfdt is the first unit's decode time, verbatim.** Not the first
//     sample's accumulated position, not a value derived from arrival, and not
//     rescaled when the track counts in 90 kHz — which is what ffmpeg's dash
//     muxer produces and therefore what the lane measures. mp4ff's
//     GetFullSamples accumulates from the tfdt's baseMediaDecodeTime and adds
//     each trun sample duration in turn, so the first sample's DecodeTime *is*
//     the tfdt and the rest are the trun's durations, which is exactly what
//     AD-6's anchor needs.
//   - **RandomAccess comes off the sample flags and nothing else.** A sample is
//     a random-access point when it is not marked non-sync, which is the
//     ISOBMFF meaning and is true of every AAC frame and of a video IDR.
//     mp4ff's own Sample.IsSync additionally demands sample_depends_on == 2,
//     which an encoder that leaves the dependency field unset does not set —
//     and a video track whose IDRs all read as non-sync is a channel that can
//     never start a segment (PKG-6's checkSegmentStart).
//
// ArrivalTS is arrival for every sample of this fragment, taken off
// CompositeOptions.Clock by the caller once the fragment is complete: on the
// CMAF-Ingest door when the read loop has its mdat, not when the POST carrying it
// began; on hls-pull once per fetched object, after the fetch (DS1). A receiver
// that knows when the bytes showed up has a better instant than the one the parse
// happens to reach, which is the case unitSession.produce's doc comment describes
// (seam.go).
//
// The parameter sets ride on the first unit of the first fragment after a
// header opened an epoch, and on no other unit (api.MediaUnit's rule).
func (t *cmafTrack) units(
	fragment *mp4.Fragment, arrival time.Time, out *[]api.MediaUnit,
) (int, error) {

	if t.timescale == 0 {
		return 0, refuse(RefusedNoInit,
			"a fragment arrived for a track whose CMAF header has not")
	}
	if fragment.Moof == nil || fragment.Moof.Traf == nil ||
		fragment.Moof.Traf.Tfdt == nil || fragment.Moof.Traf.Tfhd == nil {
		// tfhd for the same reason as tkhd above: mp4ff's GetFullSamples reads
		// traf.Tfhd without checking it, so a traf with a tfdt and no tfhd is
		// a nil dereference one call down.
		return 0, refuse(RefusedFragmentMalformed, "a fragment carries no tfdt or no tfhd")
	}
	// The bound is on the delivered value and not on the encoder's (#555): a
	// raw tfdt inside 2^52 of a 25 Hz track is 3600 times that in 90 kHz.
	base := int64(fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime())
	if delivered, _ := rescaleTicks(base, t.timescale, deliveredTimescale); base < 0 ||
		delivered > maxIngestTicks {
		return 0, refuse(RefusedFragmentMalformed,
			"a fragment declares a baseMediaDecodeTime of %d at timescale %d, past the %d "+
				"ticks of %d Hz this receiver counts to",
			fragment.Moof.Traf.Tfdt.BaseMediaDecodeTime(), t.timescale, maxIngestTicks,
			deliveredTimescale)
	}

	// **The first fragment of a session, on a channel that inherits its
	// timeline: is this timeline wall-clock at all?**
	//
	// This is the one thing about an inherited timeline that nothing else in
	// the pipeline can refuse. tfdt / d is a position on a grid whose origin is
	// the Unix epoch, so an encoder counting from zero is *on* the grid — the
	// off-grid rule below is satisfied — and place's 60 s plausibility clamp is
	// deliberately off on this path, because on this anchor the encoder's
	// number is the answer rather than a claim to sanity-check. The channel's
	// live edge then sits in 1970 and the only symptom is the packager's
	// deadline backstop failing the stage and the channel restarting every few
	// seconds, over and over, with nothing naming the cause.
	//
	// Every track, not only video: on this anchor every track's tfdt *is* the
	// timeline. The off-grid rule below is video-only for an arithmetic reason
	// that does not apply here (an audio boundary can never be a multiple of
	// d), and nothing about wall-clock proximity is codec-specific.
	//
	// First fragment only. A bound applied to every fragment would refuse a
	// stream whose encoder clock has drifted hours over a long run, which is
	// drift and is #160's business; what this catches is a timeline that was
	// never wall-clock to begin with, and that is decided by the first fragment
	// the session sees.
	if t.grid > 0 && !t.placed {
		if err := t.wallclock(base, t.judgedAt(arrival)); err != nil {
			return 0, err
		}
	}

	// The boundary, on a video track of a channel that told this door its grid:
	// the position is tfdt / d and timing.InheritedSegment is the division the
	// anchor makes, so what is accepted here is exactly what the anchor can
	// place. Before GetFullSamples, because a fragment that cannot be placed is
	// not a fragment to allocate samples for.
	//
	// **Video only, and that is arithmetic rather than a policy choice.** An
	// audio fragment boundary cannot be a multiple of d at all: a 2 s segment
	// is 96000 ticks of 48 kHz and an AAC frame is 1024 samples, so a boundary
	// falls 93.75 frames in and every audio fragment an encoder produces sits
	// between two positions. TIME-4 is the same fact from the other side — an
	// audio segment starts at the first frame at or past the boundary, not on
	// it. The anchor is taken from a video track (ADR-0002), so video is where
	// the grid can be honoured and where refusing costs the channel nothing it
	// should have had.
	//
	// The boundary is judged once converted into delivered ticks, which
	// rescaleTicks floors (#795). So from a track counting above 90 kHz, a
	// boundary less than one delivered tick (11 µs) past N·d is on the grid and
	// is delivered exactly on N·d; one any amount before N·d is refused.
	if t.grid > 0 && t.video {
		boundary, _ := t.rescale(base)
		if _, err := timing.InheritedSegment(boundary, t.grid); err != nil {
			return 0, refuse(RefusedOffGrid,
				"a video fragment boundary is not on the channel's grid: %v", err)
		}
	}

	t.placed = true

	// Before GetFullSamples, which allocates a FullSample per declared sample
	// and whose result this turns into one api.MediaUnit each.
	declared := 0
	for _, trun := range fragment.Moof.Traf.Truns {
		declared += int(trun.SampleCount())
	}
	if bound := fragmentSamples(t.ceiling); declared > bound {
		return 0, refuse(RefusedTooManySamples,
			"a fragment declares %d samples and this door accepts %d",
			declared, bound)
	}

	samples, err := fragment.GetFullSamples(t.trex)
	if err != nil {
		return 0, refuse(RefusedFragmentMalformed, "reading a fragment's samples: %v", err)
	}
	if len(samples) == 0 {
		return 0, refuse(RefusedFragmentMalformed, "a fragment carries no samples")
	}
	// A segment can only start on a random-access point, and on a channel whose
	// grid this door knows nothing downstream is left to say so: the stage
	// estimates no IDR cadence on an inherited timeline, so PKG-6's two checks
	// see a zero cadence and return early. See this file's header.
	if t.grid > 0 && t.video &&
		mp4.DecodeSampleFlags(samples[0].Flags).SampleIsNonSync {
		return 0, refuse(RefusedNotSyncStart,
			"a video fragment at tfdt %d opens on a sample marked non-sync, so no segment can "+
				"start on it", base)
	}

	inexact := 0
	for i := range samples {
		decode, exact := t.rescale(int64(samples[i].DecodeTime))
		if !exact {
			inexact++
		}
		presentation, exact := t.rescale(samples[i].PresentationTime())
		if !exact {
			inexact++
		}
		// Rescaled as the next sample's decode time will be, so the two agree
		// to the tick (api.MediaUnit.Duration, #1266).
		end, _ := rescaleTicks(int64(samples[i].DecodeTime)+int64(samples[i].Dur), t.timescale, deliveredTimescale)
		duration := end - decode
		// **A video edit list, on the arrival anchor (#739).** An encoder that
		// reorders gives its IDR a composition offset and its video an elst
		// of the same: present the IDR at its decode time, which is where its
		// audio's composition times put it. The anchor snaps the IDR's PTS to
		// the grid and maps the audio by the same offset, so a PTS kept
		// verbatim showed the video the elst's span late. Both times move, as
		// the elst moves the whole media timeline, so the offsets stay the
		// encoder's. Not on the inherited anchor: there the tfdt is the
		// timeline, and the packager's normOf lands the IDR at d·N instead.
		//
		// **An audio edit list, on both anchors (#828).** An AAC encoder
		// starts with a priming frame and an elst that skips it: every sample
		// presents the elst's media_time earlier than its composition time,
		// one AAC frame (21.3 ms at 48 kHz). Nothing downstream normalises audio
		// the way normOf does video, so the door moves it on either anchor,
		// or the audio plays that frame late against the video.
		if !t.video || t.grid == 0 {
			decode, presentation = decode-t.displacement, presentation-t.displacement
		}
		unit := api.MediaUnit{
			TrackID:      t.id,
			Payload:      samples[i].Data,
			DTS:          decode,
			PTS:          presentation,
			ArrivalTS:    arrival,
			RandomAccess: !mp4.DecodeSampleFlags(samples[i].Flags).SampleIsNonSync,
			Duration:     duration,
		}
		// The HDR SEI rides in the samples and not in the header (hdrsei.go),
		// so it is read here: it joins the epoch the header opened before that
		// epoch is announced, and a change to it later announces a new one on
		// the unit that carried it, as the transport stream path does.
		changed := t.video && t.hdr.observe(t.sets.Codec, lengthPrefixedNALs(unit.Payload))
		if !t.announced && i == 0 || changed {
			// The one unit that opens the epoch.
			unit.ParamSets = t.hdr.epoch(t.sets)
			t.announced = true
		}
		*out = append(*out, unit)
	}
	return inexact, nil
}

// ingestUnitBuffer is how many access units a session holds before a POST's
// read blocks.
//
// It blocks rather than drops, which is the opposite of the datagram
// transports' policy and is right for this one: TCP has flow control, so a
// receiver that stops reading is a receiver that tells the encoder to slow down
// — and NFR-3 permits loss on the ingest edge only where the transport cannot
// be asked to wait. It is two of the largest fragments a door at the default
// sourceIdleTimeout takes (fragmentSamples, 1500 each) before back-pressure
// reaches the socket; a larger fragment, on a door raised past the default or
// on hls-pull, which shares it, only reaches the block sooner.
var ingestUnitBuffer = 2 * fragmentSamples(sourceIdleDefault)

// decodeItem is the decode path the CMAF-Ingest door and hls-pull share
// (ING-14, ADR-0015's "one box reader"): one item off the wire, a CMAF header
// or a fragment, against its track's state, out as the units the caller offers.
// A header returns no units.
//
// It is the door's session half lifted off the session, so a second caller
// meets the same refusals, the same grid and the same warnings. What it leaves
// to the caller is the order lock and the offer, whose dropped-units edge is
// the caller's own. named is the transport as the log lines name it ("a
// cmaf-ingest", "an hls-pull").
func decodeItem(b *branch, tracks map[api.TrackID]*cmafTrack, named string,
	track api.TrackID, item ingestItem, arrival time.Time) ([]api.MediaUnit, error) {

	state, declared := tracks[track]
	if !declared {
		// Unreachable through routeIngestPath, which resolves a track name
		// against this input's declared set before anything reaches here.
		return nil, refuse(RefusedPathUnknownTrack, "track %s is not this input's", track)
	}
	// The idle bound is re-armed here and not at the end, because an item the
	// door went on to refuse is still an encoder that is sending: what the
	// bound is about is silence, and a refused fragment is the opposite of it.
	state.lastItem = arrival

	if item.Init != nil {
		opened, label, err := state.header(item.Init)
		if err != nil {
			return nil, err
		}
		// **The channel's grid reaches the track here, and until #173 nothing
		// took it off CompositeOptions at all** — so every inherited-timeline
		// rule in this file read a zero and did nothing in production, while
		// their unit tests set the field by hand and passed.
		//
		// **d is in the delivered timescale and never in the track's own**
		// (#551). Every rule that reads it — the off-grid boundary, the
		// wall-clock bound, the deadline grace — reads it against a tfdt or a
		// DTS already converted into deliveredTimescale, so a grid in the
		// encoder's mdhd timescale agreed with them only when that timescale
		// was 90000: at 12800 it refused on-grid fragments, and at 1000 it took
		// one half a segment off the grid.
		//
		// gridTicks errors rather than rounding, and CompositeOptions.validate
		// has already refused such a channel at construction, so the error is
		// unreachable from a started channel — refused by name rather than
		// ignored, because an unreachable branch that silently accepted would
		// be a door enforcing a rounded grid.
		grid, err := b.options.gridTicks(deliveredTimescale)
		if err != nil {
			return nil, refuse(RefusedFragmentMalformed,
				"this channel's segment duration is not a whole number of the %d ticks this "+
					"door delivers in: %v", deliveredTimescale, err)
		}
		state.grid, state.backstop, state.judged = grid, b.options.DeadlineBackstop, b.judged
		if opened {
			b.log.Info(named+" track declared its format",
				"track", string(track), "timescale", state.timescale,
				"codec", string(state.sets.Codec), "grid", grid)
		}
		labelled(b, named, track, label)
		return nil, nil
	}

	var units []api.MediaUnit
	inexact, err := state.units(item.Fragment, arrival, &units)
	if err != nil {
		return nil, err
	}
	if inexact > 0 {
		b.once("cmaf-timescale-residue",
			named+" track's decode times do not convert exactly into the delivered "+
				"timescale, so they are rounded — the same residue an MPEG-2 transport stream "+
				"imposes on this pipeline",
			"track", string(track),
			"encoderTimescale", state.timescale,
			"deliveredTimescale", deliveredTimescale)
	}
	if offset := state.undisplacedOffset(units); offset > 0 {
		b.once("cmaf-undisplaced-offset-"+string(track),
			named+" video track's IDR presents after it decodes and its CMAF header carries "+
				"no edit list; this channel's anchor lands every IDR at its grid start, so the video "+
				"is presented that much earlier against the audio than the encoder stamped it — "+
				"enable the encoder's edit list (elst) to keep its A/V sync",
			"track", string(track),
			"offsetMs", offset.Milliseconds())
	}
	// Not on hls-pull: its positions are judged on the origin's own edge there
	// (Frontier, #1342), and its follower says a segment is late against the
	// deadline that clock gives it.
	if lag, bound := state.behind(units, arrival); lag > 0 && named != hlsPullNamed {
		b.once("cmaf-tfdt-behind",
			named+" fragment arrived further behind the wall clock than this channel's anchor "+
				"allows; its positions pass their deadline before its media arrives, so every audio "+
				"position is closed short and its frames refused and every video position is reported "+
				"missing — the encoder's clock or latency must be within the bound",
			"track", string(track),
			"lagMs", lag.Milliseconds(),
			"boundMs", bound.Milliseconds())
	}
	return units, nil
}

// labelled says once what a track's labl called it, and says once when that
// disagrees with the declared name.
//
// It is a warning with both names and never a rename. §6.3 item 12's own
// fallback is that a receiver "MAY derive a label from other available track
// metadata, or the output label field remains unset", and in this pipeline the
// declared track name is a storage-key component (input.cue #Track.name): it
// appears in every segment URL and every store key for the track, so a label
// off the wire cannot become it. An operator who sees this line knows their
// encoder and their document disagree, and which one the URLs follow.
func labelled(b *branch, named string, track api.TrackID, label string) {
	if label == "" {
		return
	}
	if label == string(track) {
		b.once("cmaf-labl-"+string(track), named+" track carries a labl",
			"track", string(track), "label", label)
		return
	}
	b.once("cmaf-labl-"+string(track),
		named+" track's labl disagrees with its declared name; the declared name is what "+
			"every segment URL and store key for this track uses, and the label is not applied",
		"track", string(track), "declared", string(track), "label", label)
}

// errIngestSessionClosed is the session going away under a POST still being
// read: the channel stopped, or the node is shutting down. It is not a refusal.
// The units it cost are counted on CMAFIngestEdge, by deliver and Close.
var errIngestSessionClosed = errors.New("ingest: the cmaf-ingest session is closed")
