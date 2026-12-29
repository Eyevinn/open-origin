package ingest

import "time"

// MON-3 asks the operator page for an input rate, and until this file nothing in
// the tree measured one: the ingest reported loss, reordering, jitter and queue
// depth — every one of them a fact about how badly datagrams were arriving, and
// none of them a fact about how many. An operator looking at a channel on slate
// asks "is anything arriving at all", and a page that could only answer "nothing
// has been dropped recently" was answering a different question.

// RateWindow is how long the meter accumulates before it publishes. It is
// exported for the one reader that judges a reading's age by it: the monitor's
// stale bound on an input's arrival reading, two windows (dev-2677).
//
// One second is chosen so the published number is a rate an operator recognises
// — megabits per second, packets per second — computed over a window long
// enough that a multiplex's own burstiness averages out and short enough that a
// dead input's reading stops being refreshed within one page refresh. It is not
// a knob: a window an operator can lengthen is a window that can be made to hide
// exactly the stall it exists to reveal, which is the argument serviceStaleAfter
// is under for the same reason.
const RateWindow = time.Second

// rateMeter accumulates one input's arrivals and turns them into a rate once a
// window has closed.
//
// It is a plain struct with no lock and no clock of its own. A branch's read
// loop is a single goroutine and it already holds the arrival instant it read
// from the injected clock, so the meter is handed both — which is what keeps the
// reading on the same time source everything else about the channel is measured
// on (NFR-5), and what lets a test drive it without sleeping.
//
// The window is closed by an arrival and not by a timer, which is the one
// property worth stating plainly: an input that goes silent publishes nothing
// further, so its last reading stands with the instant it was taken and the
// surface reading it decides how old is too old. A meter that zeroed itself on a
// timer would report a confident zero for an input whose socket had gone away
// entirely, and "arriving at zero bits per second" and "not arriving" are the
// two things an operator most needs to tell apart.
type rateMeter struct {
	since   time.Time
	bytes   int
	packets int
}

// observe records one datagram and reports the rates when the window has closed:
// bits per second and datagrams per second over the window just ended, and
// whether there is anything to report at all.
//
// The datagram that closes a window is counted in it rather than in the next
// one, so no arrival is ever counted twice or dropped between windows.
func (m *rateMeter) observe(read int, arrival time.Time) (bits, packets float64, ready bool) {
	if m.since.IsZero() {
		m.since = arrival
	}
	m.bytes += read
	m.packets++

	elapsed := arrival.Sub(m.since)
	if elapsed < RateWindow {
		return 0, 0, false
	}
	seconds := elapsed.Seconds()
	bits = float64(m.bytes) * 8 / seconds
	packets = float64(m.packets) / seconds

	*m = rateMeter{since: arrival}
	return bits, packets, true
}
