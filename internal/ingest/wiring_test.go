package ingest

import (
	"testing"

	"github.com/Eyevinn/open-origin/internal/testsupport"
)

// This file is dev-212 at the package the issue named first: the four doors, and
// the branch every one of them produces through.
//
// What the walk found here, and it is worth stating because it is not what the
// issue predicted: under the `Options` suffix rule alone this package assembles
// exactly **one** option struct — `demux.Options` in composite.go — and it is
// already complete. The wiring that matters in internal/ingest is not in
// Options structs at all; it is in the door and branch values the constructors
// return, and reaching it is entirely `AlsoWired`'s job. So the suffix rule
// under-reaches here the way it under-reached at the composition root (dev-188's
// `alsoWired`), rather than over-reaching the way it did one level up (dev-205's
// `notWiring`).
//
// **No dropped wire was found.** Every one of the eight literals below sets
// every dependency it is handed; the thirty fields the first run named are all
// zero on purpose, and each is written down under deliberatelyZero with the
// reason. That is the measurement, not a disappointment: what this file buys is
// the ninth field, the day someone adds a `report` to a door and wires it at one
// of the two call sites.
//
// **The selection rule for alsoWired**, because a list of every struct the
// package constructs would be a guard over nothing. A type is here when it
// bundles values that came from *outside* its constructor — a clock, a reporter,
// a logger, a limiter, a transport seam — so that dropping one is silent at
// compile time and silent in the gate. Types whose fields are their own working
// state are not: `RTPPacket`, `SRTRoute`, `ingestRoute` and `leg` are parsed or
// derived values, and a completeness rule over them would assert that a parser
// fills in every field of every message, which is what the parser's own tests
// are for.
//
// The limits of the walk are in testsupport.Wiring's header and are not
// re-derived here. One of them bites in this package hard enough to be worth
// naming at the point of use: it sees composite literals only, so a field the
// constructor assigns two statements below the literal is invisible to it and
// has to be written down here to keep the run green. Four of `ertmpProducer`'s
// entries and `ertmpDoor.handle` are exactly that, and their sentences say so
// rather than claiming a zero that is not one.

// alsoWired names the wiring-shaped literals this package builds that do not
// carry the Options suffix. See the selection rule above.
var alsoWired = map[string]bool{
	"branch":         true,
	"arbiter":        true,
	"datagramSocket": true,
	"Limiter":        true,
	"SRTDoor":        true,
	"ertmpDoor":      true,
	"ertmpProducer":  true,
	"CMAFIngestDoor": true,
	"cmafSession":    true,
}

// mustBeWired is the vacuity guard. All nine are named: discovery finding none
// of them means the walk stopped working, not that this package stopped
// building doors.
var mustBeWired = []string{
	"demux.Options",
	"branch",
	"arbiter",
	"datagramSocket",
	"Limiter",
	"SRTDoor",
	"ertmpDoor",
	"ertmpProducer",
	"CMAFIngestDoor",
	"cmafSession",
}

// deliberatelyZero are the fields these literals are not required to set, each
// with the reason. Three kinds, and the distinction is the whole content of the
// list: a lock or counter whose zero value *is* its initial state; a piece of
// per-session state that is empty until the session produces some; and — the
// one that is not a zero at all — a field the constructor assigns after the
// literal, where what is written down is the walk's own blind spot rather than
// a claim about the field.
var deliberatelyZero = map[string]string{
	// --- branch (composite.go): every door's producer ------------------------

	"branch.starting": "a sync.Once's zero value is an Once that has not run. Start is idempotent " +
		"because of it, and a branch handed a used Once would be a branch that never starts.",
	"branch.stopping": "a sync.Once's zero value, on starting's footing: Close has to be idempotent " +
		"because more than one teardown reaches it.",
	"branch.ending": "a sync.Mutex's zero value is an unlocked mutex.",
	"branch.endCurrent": "nil is \"no session yet\", and endSession ends nothing then. run assigns " +
		"each session's cancel before the session starts; there is no session to end until it does.",
	"branch.stop": "not zero for long, and not zero by the time anything reads it: Start assigns it " +
		"the cancel of the context it derives. It is out of the literal because there is no context " +
		"to cancel until Start is called, and it is listed here because the walk sees composite " +
		"literals only.",
	"branch.bound": "false is \"this branch has not had a session\", which is what makes the first " +
		"bind report SourceConnected and the second SourceReconnected. A branch constructed as " +
		"bound would skip the event a channel comes up on.",
	"branch.reportedUnsupported": "zero is \"none of this session's dropped codecs has reached the " +
		"door counter yet\", which is true of a branch with no session.",
	"branch.reportedContinuityDrops": "zero is \"none of this session's continuity-break drops has " +
		"reached the edge yet\", which is true of a branch with no session (dev-2279).",
	"branch.reportedTearDrops": "zero is \"none of this session's arrival-gap drops has reached the " +
		"edge yet\", which is true of a branch with no session (dev-2286).",
	"branch.reportedService": "the zero instant is \"no service information has been forwarded\", " +
		"which is what makes the first SDT forwarded rather than deduplicated against a fact that " +
		"does not exist.",

	// --- arbiter (redundancy.go): the standby group --------------------------

	"arbiter.mu": "a sync.Mutex's zero value is an unlocked mutex.",
	"arbiter.onStandby": "the empty string is \"the actives are carrying the channel\", which the " +
		"field's own doc calls the whole of the arbiter's state. An arbiter constructed onto a " +
		"standby would report a switch that never happened on open_origin_input_active.",
	"arbiter.silent": "empty is \"the pair has told the channel no active is lost\", which is true of a " +
		"new arbiter: it has said nothing, and only voice sets it (dev-1723, dev-1992).",
	"arbiter.back": "false is \"the last switch was not a switch-back made on an opening unit\", " +
		"which is true of a new arbiter: it has made no switch, and only reassess sets it (dev-763).",

	// --- datagramSocket (udp.go): the UDP and RTP session --------------------

	"datagramSocket.rate": "rateMeter's zero value is a window that has not opened: observe takes " +
		"its start from the first datagram's arrival, off the injected clock. The meter is per " +
		"session on purpose — a redial builds a new socket, and a half-open window is not a " +
		"reading about the new one — so a socket constructed with one would carry the dead " +
		"session's bytes into the new input's first MON-3 sample.",
	"datagramSocket@dialSocket.since": "an atomic, which a literal cannot set: dialSocket stores the bind's " +
		"instant into it on the next line, before the socket is handed to anything that reads it (dev-2265).",
	"datagramSocket.stamp": "the newest read's kernel stamp, which next sets on every read; no read " +
		"has been made when the socket is built (dev-2264).",
	"datagramSocket@dialSocket.queue": "an atomic pointer, which a literal cannot set: dialSocket " +
		"stores queuedFor's queue on the next line (dev-2264).",
	"SRTDoor@NewSRTDoor.bindMu": "a mutex, whose zero value is the unlocked one (dev-2264).",
	"SRTDoor@NewSRTDoor.listener": "Bind sets it, on the next lines unless BindLater, else once the " +
		"running node's door has closed (dev-2264).",
	"SRTDoor@NewSRTDoor.log": "set on the line after the literal, once Addr names the address the door " +
		"took (dev-2264).",
	"datagramSocket@dialSocket.withdraw": "Arrivals.Await's answer to the socket's own waiting method, so " +
		"it is set on the line after the literal that builds the socket; Close calls it (dev-2265).",
	"datagramSocket@dialSocket.last": "the latest arrival receive handed out, and none has been: zero bounds " +
		"no arrival. It is not seeded at the bind because an inherited socket's queue can hold datagrams " +
		"that arrived before it (dev-2290).",

	// --- Limiter (limits.go): every door's admission bound -------------------

	"Limiter.mu": "a sync.Mutex's zero value is an unlocked mutex.",
	"Limiter.held": "zero connections held, which is what a door that has admitted none has. It is " +
		"the counter Connection.Close decrements, so a non-zero start would be a permanent debit " +
		"against Limits.Connections.",

	// --- SRTDoor (srt.go) ----------------------------------------------------

	"SRTDoor.mu": "a sync.Mutex's zero value is an unlocked mutex. It guards routes, which the " +
		"literal does build.",
	"SRTDoor.handover": "a test hook, nil in every built door: admit runs it only when a test has set " +
		"it, to install a rotated key between Accept and the locked handover (dev-1149).",
	"SRTDoor.draining": "an atomic.Bool's zero value is false, which is a door that is not " +
		"draining. Drain is what sets it, and a door built draining would refuse its first connection.",

	// --- ertmpDoor (ertmp.go) ------------------------------------------------

	"ertmpDoor.handle": "not zero: assigned on the next statement, as `door.handle = door.serve`, " +
		"because the value is a method of the struct being built. It is here because the walk sees " +
		"composite literals only (testsupport.Wiring's header), and this is one of the two places " +
		"in this package where that limit bites.",

	// --- ertmpProducer (ertmp.go): one accepted publish ----------------------

	"ertmpProducer.reader": "not zero: assigned below the literal, and it could not be in it — the " +
		"reader is built on the connection only after AcceptAction, which is the order gortmplib " +
		"forces and the reason gate two is on air.",
	"ertmpProducer.video": "not zero for a declared video track: bind assigns it from the tracks " +
		"the publisher sent, which are not known until Reader.Initialize has returned. The empty " +
		"string is also the correct standing value for an input that declares no video.",
	"ertmpProducer.audio": "video's footing exactly: assigned by bind, empty for an input that " +
		"declares no audio.",
	"ertmpProducer.videoCodec": "assigned by bind with the track, from the epoch the publisher " +
		"announced. There is no codec identity to state before the publish has said what it sends.",
	"ertmpProducer.pendingVideo": "nil is \"no epoch is waiting to be stamped\", which is true " +
		"before the first parameter sets arrive. api.MediaUnit's rule is that the sets ride on the " +
		"one unit that opens the epoch, so a producer built with a pending epoch would stamp the " +
		"first unit with sets nobody sent.",
	"ertmpProducer.pendingAudio": "pendingVideo's footing exactly.",
	"ertmpProducer.videoEpoch": "nil is \"no sets are in force\", which is what makes the first " +
		"announcement open an epoch rather than being read as an in-band repeat of itself " +
		"(ADR-0004).",
	"ertmpProducer.audioEpoch": "videoEpoch's footing exactly.",
	"ertmpProducer.videoSets": "videoEpoch's footing: nil until bind reads the sequence header, " +
		"which is the first place the publisher's parameter sets exist.",
	"ertmpProducer.hdr": "an hdrSEI's zero value is \"no HDR SEI seen\", which is true until an " +
		"access unit carries one; a producer built with records in it would put HDR metadata into " +
		"an epoch its encoder never described (dev-381).",
	"ertmpProducer.queue": "nil is an empty queue, which is what a producer that has had no " +
		"callback fire has. Produce takes what the callbacks appended since the last call.",

	// --- CMAFIngestDoor (cmafingest.go) --------------------------------------

	"CMAFIngestDoor.draining": "an atomic.Bool's zero value is false, which is a door that is not " +
		"draining. Drain is what sets it, and a door built draining would refuse its first source.",
	"CMAFIngestDoor.mu": "a sync.Mutex's zero value is an unlocked mutex.",
	"CMAFIngestDoor.routes": "a nil slice is \"no input has bound to this door\", which is true of " +
		"a door the branches have not reached yet. attach appends under mu, and it is attach that " +
		"refuses a prefix another input already holds — a table pre-filled at construction would " +
		"be routes with no branch behind them.",

	// --- cmafSession (cmafingest.go): one input's POSTs ----------------------

	"cmafSession.writing": "a sync.Mutex's zero value is an unlocked mutex. It is what serialises " +
		"two parallel POSTs into one unit order (§6.2 item 8).",
	"cmafSession.connecting": "a sync.Once's zero value is an Once that has not run; it closes the " +
		"connected channel the literal does build.",
	"cmafSession.closing": "connecting's footing exactly, over closed.",
	"cmafSession.publisher": "a nil pointer is \"no encoder has turned up on this session yet\", " +
		"which is what a session between attach and its first request is — and it is exactly the " +
		"state in which the door limiter must charge the next request an attempt (dev-249). arrived " +
		"assigns it inside the same sync.Once opened is assigned in.",
	"cmafSession.opened": "the zero instant is \"no POST has been routed to this session yet\", " +
		"which is what a session between attach and its first request is. arrived assigns it " +
		"inside the same sync.Once that starts the idle watchdog, so the watchdog never reads a " +
		"zero — and it is out of the literal because attach happens when the branch binds, while " +
		"the instant this bound is measured from is when the encoder turns up.",
}

// TestTheDoorsWireEveryFieldOfEveryOptionStructTheyBuild is dev-212 over
// internal/ingest.
func TestTheDoorsWireEveryFieldOfEveryOptionStructTheyBuild(t *testing.T) {
	testsupport.Wiring{
		AlsoWired:        alsoWired,
		MustBeWired:      mustBeWired,
		DeliberatelyZero: deliberatelyZero,
	}.Check(t)
}
