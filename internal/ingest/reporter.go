package ingest

import (
	"time"

	"github.com/Eyevinn/open-origin/pkg/api"
)

// Reporter is the slice of monitoring this package needs: how much was dropped on
// an edge, and how deep that edge is.
//
// It is declared here rather than imported from internal/monitor, and that is now
// the convention rather than an accident. internal/monitor reads internal/hub's
// channel snapshots and internal/hub builds this package's stages, so importing
// monitor from here would close a cycle. Declaring the consumer's half of the
// interface also keeps the dependency honest: this interface *is* the documentation
// of what ingest reports, and it grows only when ingest reports something new.
//
// The edge is a plain string, and the string itself comes from the caller rather
// than from a constant in this package. internal/channel is the one package that
// imports both this one and internal/monitor, so it is the one place that can hand
// down a label both agree on — which is one vocabulary instead of two that have to
// be kept equal by eye. It also asserts, with a var _, that monitor.Reporter
// satisfies this interface, so drift fails by name.
type Reporter interface {
	// Dropped reports units lost on an edge. This is the only edge in the
	// pipeline where loss is permitted: the ingest-to-demux edge has a bounded
	// window and drops with gap accounting rather than blocking the read
	// (ING-11, NFR-3). Its units belong to no track.
	Dropped(edge string, n int)

	// DroppedOn reports units of one track lost on an edge that counts per
	// track: CMAFIngestEdge, whose units are access units of a declared track
	// (dev-768).
	DroppedOn(edge string, track api.TrackID, n int)

	// QueueDepth reports how much an edge is currently holding.
	QueueDepth(edge string, depth int)

	// Reordered reports RTP datagrams held and later released when their gap closed.
	Reordered(input string, n int)

	// IngestJitter reports an RTP input's RFC 3550 interarrival estimate.
	IngestJitter(input string, jitter time.Duration)

	// MuxDelay reports one mux delay a transport-stream input's demux measured:
	// a video frame's PTS less the PCR last read before its PES start (MON-17).
	MuxDelay(input string, delay time.Duration)

	// InputActive reports which leg of a redundant group is carrying the
	// channel: true for the input being forwarded, false for a standby whose
	// units the arbiter is discarding (ING-13). It is called once per declared
	// input when the group is built and once per input on a switch, so the
	// series is bounded by the input count (MON-12).
	InputActive(input string, active bool)

	// DTSRecurred reports one reading that the key a redundant group's merge
	// continues a switch by, DTS equality inside its window, was not unique on
	// a track: a DTS the trunk carried twice inside the window, switch or not,
	// or a leg taking over with two copies of the trunk's last unit
	// (continuity, dev-1096). input is the leg that forwarded
	// the unit, or the leg taking over. It is an assumption under stress, not
	// a loss.
	DTSRecurred(input string, track api.TrackID)

	// IngestRate reports what is arriving on one input, measured over the
	// meter's own window: bits per second and datagrams per second, with the
	// instant the window closed.
	//
	// The instant is a parameter for the reason ServiceObserved's is. An input
	// that goes silent publishes no further reading, so the last one stands —
	// and how long ago it was taken is the whole of what separates "arriving at
	// zero" from "not arriving". The consumer decides how old is too old; this
	// side only says when.
	//
	// Only a datagram transport calls this, and that is deliberate. The meter
	// lives on the socket (datagramSocket), counts what the kernel handed over
	// before an RTP header is stripped or a reorder window holds anything
	// back, and an access-unit producer has no datagrams to count at all — its
	// wire format frames access units and never datagrams of transport
	// stream. So on such an input open_origin_ingest_datagrams_per_second is
	// **absent** rather than zero, which is the same rule the series already
	// follows before an input has delivered a full window: a reading nobody
	// took is an absence, and a zero would read as "no datagrams arriving" on
	// a transport that is delivering media perfectly well. The bitrate half is
	// absent with it, for the same reason and from the same meter.
	IngestRate(input string, bits, packets float64, at time.Time)

	// DialRejected reports one dial this input made that the peer answered
	// with a rejection, under one of the DialRejected* reasons (dev-272). Only an
	// SRT caller dials a peer that can reject it.
	DialRejected(input, reason string)

	// FetchFailed reports one request an hls-pull input made that the origin
	// did not serve (ADR-0015): object is FetchedPlaylist or FetchedSegment,
	// reason one of the Fetch* reasons. It is not a refusal, as a dial
	// rejection is not (dev-272).
	FetchFailed(input, object, reason string)

	// Hedged reports one hls-pull request with no headers after T/2 that was
	// sent again on a new connection (ADR-0015): object is FetchedPlaylist or
	// FetchedSegment, outcome one of the Hedge* words.
	Hedged(input, object, outcome string)

	// SRTLatency reports the TSBPD delay an SRT connection negotiated, once
	// per connection and in either mode (dev-272).
	SRTLatency(input string, latency time.Duration)

	// UDPReceiveBuffer reports the receive buffer one UDP or RTP input's
	// socket holds, as the kernel reads it back (Linux's figure is double what
	// it took, socket(7)), at each bind (dev-2266).
	UDPReceiveBuffer(input string, granted int)

	// SRTConnection hands over how to read one SRT input's live connection's
	// own statistics (MON-17), once when the connection opens, and returns
	// what the connection's close calls to take back that read and no other.
	// The consumer calls read when it is asked, at scrape time, and a read
	// handed over is safe to call after the connection closed.
	SRTConnection(input string, read func() SRTStats) (closed func())

	// OneWayLatency reports one arrival less the sender's wall clock the
	// packet carried (MON-17): source is OneWayRTCPSR or OneWayPRFT. Only a
	// reading a sender can give is reported; see oneWayLatency.
	OneWayLatency(input, source string, latency time.Duration)

	// FormatChanged reports parameter-set changes after a track's opening epoch.
	FormatChanged(track api.TrackID, n int)

	// ServiceObserved reports what the multiplex published about this input's
	// service: the service_id, and the two names beside it (DEMUX-6, MON-5).
	//
	// The instant is a parameter and not a clock read on the far side, for the
	// reason psi.SDT carries one: a stream that stops carrying an SDT leaves its
	// last section behind, and how long ago the multiplex said it is the only
	// thing that separates "the service is called this" from "the service was
	// called this". The consumer decides how much staleness is too much; this
	// side only says when.
	//
	// The names are free text off the network. They are body and page content
	// and never a metric label (MON-12) — internal/monitor holds that line, and
	// the primitives here are what keep this package from having an opinion
	// about a screen.
	ServiceObserved(id uint16, name, provider string, at time.Time)

	// TrackOffset reports, on the hls-program-date-time anchor, how far the
	// node moved a track off its own PDT less how far it moved the timing
	// reference track off its, later positive, so the reference reads 0
	// (dev-2356). An hls-pull input that carries the channel reports it.
	TrackOffset(track api.TrackID, offset time.Duration)
}

// report is a Reporter that may be absent, so no call site needs a nil check.
type report struct{ to Reporter }

func (r report) Dropped(edge string, n int) {
	if r.to != nil && n > 0 {
		r.to.Dropped(edge, n)
	}
}

func (r report) DroppedOn(edge string, track api.TrackID, n int) {
	if r.to != nil && n > 0 {
		r.to.DroppedOn(edge, track, n)
	}
}

// droppedUnits counts units on an edge that counts per track, each on its own.
func (r report) droppedUnits(edge string, units []api.MediaUnit) {
	counts := map[api.TrackID]int{}
	for _, unit := range units {
		counts[unit.TrackID]++
	}
	for track, n := range counts {
		r.DroppedOn(edge, track, n)
	}
}

func (r report) QueueDepth(edge string, depth int) {
	if r.to != nil {
		r.to.QueueDepth(edge, depth)
	}
}

func (r report) Reordered(input string, n int) {
	if r.to != nil && n > 0 {
		r.to.Reordered(input, n)
	}
}

func (r report) IngestJitter(input string, jitter time.Duration) {
	if r.to != nil {
		r.to.IngestJitter(input, jitter)
	}
}

func (r report) MuxDelay(input string, delay time.Duration) {
	if r.to != nil {
		r.to.MuxDelay(input, delay)
	}
}

func (r report) InputActive(input string, active bool) {
	if r.to != nil {
		r.to.InputActive(input, active)
	}
}

func (r report) DTSRecurred(input string, track api.TrackID) {
	if r.to != nil {
		r.to.DTSRecurred(input, track)
	}
}

func (r report) IngestRate(input string, bits, packets float64, at time.Time) {
	if r.to != nil {
		r.to.IngestRate(input, bits, packets, at)
	}
}

func (r report) DialRejected(input, reason string) {
	if r.to != nil {
		r.to.DialRejected(input, reason)
	}
}

func (r report) FetchFailed(input, object, reason string) {
	if r.to != nil {
		r.to.FetchFailed(input, object, reason)
	}
}

func (r report) Hedged(input, object, outcome string) {
	if r.to != nil {
		r.to.Hedged(input, object, outcome)
	}
}

func (r report) SRTLatency(input string, latency time.Duration) {
	if r.to != nil {
		r.to.SRTLatency(input, latency)
	}
}

func (r report) UDPReceiveBuffer(input string, granted int) {
	if r.to != nil {
		r.to.UDPReceiveBuffer(input, granted)
	}
}

func (r report) SRTConnection(input string, read func() SRTStats) (closed func()) {
	if r.to == nil {
		return func() {}
	}
	return r.to.SRTConnection(input, read)
}

func (r report) OneWayLatency(input, source string, latency time.Duration) {
	if r.to != nil {
		r.to.OneWayLatency(input, source, latency)
	}
}

func (r report) FormatChanged(track api.TrackID, n int) {
	if r.to != nil && n > 0 {
		r.to.FormatChanged(track, n)
	}
}

func (r report) ServiceObserved(id uint16, name, provider string, at time.Time) {
	if r.to != nil {
		r.to.ServiceObserved(id, name, provider, at)
	}
}

func (r report) TrackOffset(track api.TrackID, offset time.Duration) {
	if r.to != nil {
		r.to.TrackOffset(track, offset)
	}
}
