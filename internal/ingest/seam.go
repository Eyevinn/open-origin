package ingest

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/Eyevinn/open-origin/internal/demux"
	"github.com/Eyevinn/open-origin/pkg/api"
)

// The producer seam (m3-contribution AD-2).
//
// A branch is one input's whole lifetime, and almost none of it is about the
// transport: the guard and the redial loop, the heartbeat, the connected/lost
// edge, the arrival meter, the Reporter calls, the once-log and the merge are
// the same code whether the bytes arrived on a multicast group or over a TCP
// publish. What differs is a few lines in the middle, and this is the seam they
// live behind.
//
// It has two shapes rather than one, because the transports fall into two kinds
// and pretending otherwise would cost one of them a transport stream it does not
// have:
//
//   - A datagramReader hands over whole datagrams of MPEG-2 transport-stream
//     bytes, which the branch feeds to the demux.Session it already builds. UDP
//     and RTP are two of them and SRT is a third, which is what makes "the same
//     capture over SRT is byte-identical to the same capture over UDP" true by
//     construction rather than by measurement: one demuxer, one grid, three ways
//     in.
//   - A unitProducer hands over api.MediaUnits directly, with no transport
//     stream anywhere in the path. Enhanced RTMP and CMAF-Ingest are these: their
//     wire format already frames access units, and a receiver that muxed them
//     into a transport stream to demux them again would be inventing a PCR to
//     throw away.
//
// Both are unexported. The seam is this package's internal decomposition and not
// a second public contract beside api.IngestSource — which is the one every
// branch satisfies, whichever shape is behind it.

// datagramReader is the first producer shape: a transport that delivers whole
// datagrams of transport-stream payload.
//
// One datagram per call, which is what makes an RTP reader's reorder window its
// own business: a socket read that releases a run of held datagrams queues them
// and hands them over one at a time, and the branch above never learns that any
// reordering happened.
type datagramReader interface {
	// ReadDatagram blocks until the next datagram of transport-stream payload
	// is available and reports the instant it arrived.
	//
	// The instant is the reader's to take and it comes off
	// CompositeOptions.Clock and off nothing else (NFR-5) — it is what becomes
	// api.MediaUnit.ArrivalTS, and a reader that read time.Now() would make a
	// scripted-clock test and a live node disagree about the same code. A
	// datagram released late from a reorder window carries the instant of the
	// read that released it, which is the arrival the pre-seam branch stamped
	// it with too.
	//
	// The returned slice is the reader's until the next call: a caller that
	// keeps it copies it.
	ReadDatagram(ctx context.Context) ([]byte, time.Time, error)

	// Depth is how many datagrams the reader is holding back — a reorder
	// window's occupancy, and zero for a reader with nothing to reorder by.
	//
	// It is half of open_origin_queue_depth on the ingest-demux edge; the other
	// half is the demux session's part-built frame. The series' committed
	// description names both terms, so a reader with no window has to report
	// the zero rather than leave the term out: a gauge whose unit changes per
	// transport is the drift MON-12's naming contract exists to prevent.
	Depth() int

	// Close releases the transport. It is called exactly once per session by
	// the branch, and it is idempotent anyway — see branch.Close.
	Close() error
}

// unitProducer is the second producer shape: a transport that produces access
// units itself.
//
// It appends rather than returning a slice, for the reason the demux session's
// Feed does: a producer that allocated per call would allocate per frame on the
// media path, and the branch already owns a scratch slice it truncates and
// reuses.
type unitProducer interface {
	// Produce blocks until the transport has at least one access unit and
	// appends what it has.
	//
	// A producer that stamps api.MediaUnit.ArrivalTS itself must take the
	// instant off CompositeOptions.Clock; one that leaves it zero has it
	// stamped by the branch, off the same clock, at the instant the units
	// reached it (see unitSession.produce). There is exactly one clock in this
	// package and both paths read it, which is the whole of NFR-5 here.
	Produce(ctx context.Context, units *[]api.MediaUnit) error

	// Close releases the transport, under datagramReader.Close's rule.
	Close() error
}

// session is one open transport as the branch's read loop sees it: something
// that appends access units, says what it is holding, and can be released. Both
// producer shapes become one of these — a datagramReader by way of tsSession,
// which is the transport-stream half every datagram transport shares, and a
// unitProducer directly.
type session interface {
	produce(ctx context.Context, units *[]api.MediaUnit) error
	depth() int
	close() error
}

// dial opens one session of a transport. A branch calls it once per bind, closes
// what it returns before it dials again, and is handed itself so a transport
// reads its input, its clock, its Reporter and its logger from one place rather
// than from a constructor with six parameters.
//
// It takes the context for the reason listen does: a UDP read in flight cannot
// be cancelled, so cancellation closes the socket and lets the read fail, and a
// transport arranges that for itself at open time.
type dial func(ctx context.Context, b *branch) (session, error)

// tsSession is the transport-stream half of a datagram transport: a reader, the
// demux session its payloads go to, and nothing transport-specific at all.
//
// This is the type that makes the SRT byte-identity claim structural. Every
// datagram transport shares this code, so the only thing that can differ between
// two of them is which bytes arrive — and on the same capture, the same bytes do.
type tsSession struct {
	branch *branch
	reader datagramReader
	demux  *demux.Session

	// torn is every declared track whose first unit in this session is still
	// owed a discontinuity, because the session follows a lost one (#471). The
	// demux session is built fresh per bind, so its first packet "is not a gap"
	// and the silence between two connections reaches the timing stage as
	// nothing at all: a source that came back late with its timeline intact
	// stepped one frame, inside the tolerance, and was never judged on the
	// anchor. The flag is the one the arrival-gap rule raises inside a session,
	// and Resumptions is what tells the stage this one apart; it costs a
	// continuing source nothing — a flagged unit the anchor still places is
	// placed. Nil on a branch's first bind, which follows no loss.
	torn map[api.TrackID]bool
}

func (s *tsSession) produce(ctx context.Context, units *[]api.MediaUnit) error {
	payload, arrival, err := s.reader.ReadDatagram(ctx)
	if err != nil {
		return err
	}
	if payload == nil {
		// The cancelled read: the transport was released by the context and
		// there is nothing to demux. The branch's loop sees the same
		// cancellation and returns without reporting a loss.
		return nil
	}
	first := len(*units)
	s.branch.demuxDatagram(s.demux, payload, arrival, units)
	for i := first; i < len(*units) && len(s.torn) > 0; i++ {
		if unit := &(*units)[i]; s.torn[unit.TrackID] {
			unit.Discontinuity = true
			delete(s.torn, unit.TrackID)
			s.branch.options.Resumptions.mark(*unit)
		}
	}
	return nil
}

// Resumptions carries, beside the media and not in it, which discontinuities
// a datagram session stamped on its first unit after a lost one (#471).
//
// The flag on api.MediaUnit has several sources — a continuity-counter break,
// a signalled PCR discontinuity, an arrival gap inside one session (#252) —
// and only this one is the user's decision to judge on the anchor to the end
// of the run it opens: a burst-delivered feed with a torn datagram, or a
// receiver catching up after a stall, must not re-anchor for a flag. The type
// that would carry the difference, api.MediaUnit, is frozen, so the fact
// travels here, keyed by the three fields no stage between a branch and the
// timing stage rewrites.
//
// It holds the latest stamp per track and nothing more. A standby leg's units
// are discarded at the merge, so a stamp is not always taken, and keeping one
// per track bounds what is left behind; the cost is that an active and a
// standby rebinding in the same instant leave one of them judged as any other
// flag.
type Resumptions struct {
	mu      sync.Mutex
	stamped map[api.TrackID]resumption
}

type resumption struct {
	dts     int64
	arrival time.Time
}

// mark records unit as the first of its track in a session that followed a
// lost one.
func (r *Resumptions) mark(unit api.MediaUnit) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stamped == nil {
		r.stamped = map[api.TrackID]resumption{}
	}
	r.stamped[unit.TrackID] = resumption{dts: unit.DTS, arrival: unit.ArrivalTS}
}

// Resumed reports whether unit is one mark recorded, and forgets it: it is
// timing.StageOptions.Resumed's answer, asked once per flagged unit.
func (r *Resumptions) Resumed(unit api.MediaUnit) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	stamped, known := r.stamped[unit.TrackID]
	if !known || stamped.dts != unit.DTS || !stamped.arrival.Equal(unit.ArrivalTS) {
		return false
	}
	delete(r.stamped, unit.TrackID)
	return true
}

// depth is open_origin_queue_depth's two terms on this edge: what the reader holds
// back and what the demuxer holds part-built.
func (s *tsSession) depth() int { return s.reader.Depth() + s.demux.Buffered() }

func (s *tsSession) close() error { return s.reader.Close() }

// unitSession is the access-unit half: a producer, and the one thing the branch
// owes every unit that leaves it.
type unitSession struct {
	branch   *branch
	producer unitProducer
}

// produce appends the producer's units and guarantees the arrival stamp.
//
// A unit whose ArrivalTS the producer set keeps it — a CMAF-Ingest receiver
// stamps the instant the fragment is complete, one for every sample in it, and
// that is a better instant than when the parse reached this unit (DS1). A unit
// the producer left unstamped is stamped here, off the same injected clock,
// because api.MediaUnit.ArrivalTS is what the timing stage snaps an anchor from
// (TIME-8) and a zero would place the channel at the Unix epoch.
func (s *unitSession) produce(ctx context.Context, units *[]api.MediaUnit) error {
	before := len(*units)
	if err := s.producer.Produce(ctx, units); err != nil {
		return err
	}
	for i := before; i < len(*units); i++ {
		if (*units)[i].ArrivalTS.IsZero() {
			(*units)[i].ArrivalTS = s.branch.options.Clock.Now()
		}
	}
	return nil
}

// depth is zero and says so deliberately.
//
// open_origin_queue_depth's unit on this edge is "datagrams in the reorder window
// plus bytes held by a frame in progress on ingest-demux", and an access-unit
// producer has neither term: there is no window because its transport is ordered
// by TCP, and there is no part-built frame because the unit is what the producer
// delivers. Reporting nothing would leave the series absent on some transports
// and present on others; reporting the zero says "this edge is holding nothing",
// which is true.
func (s *unitSession) depth() int { return 0 }

func (s *unitSession) close() error { return s.producer.Close() }

// constructor is what a transport's own file registers: the one function that
// turns an input into a source.
//
// It returns api.IngestSource and not *branch, so a transport that ever needs a
// lifetime this package's branch does not have can provide its own without the
// registry or the loader changing. Every transport this build has is a branch.
type constructor func(o CompositeOptions, input InputSpec, log *slog.Logger) api.IngestSource

// branchSource is the constructor every datagram and access-unit transport in
// this build shares: the branch lifecycle around one dial.
func branchSource(open dial) constructor {
	return func(o CompositeOptions, input InputSpec, log *slog.Logger) api.IngestSource {
		return newBranch(o, input, log, open)
	}
}
