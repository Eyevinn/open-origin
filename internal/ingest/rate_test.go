package ingest

import (
	"testing"
	"time"
)

var rateEpoch = time.Date(2026, time.September, 3, 12, 0, 0, 0, time.UTC)

// TestTheMeterPublishesOnceAWindowAndCountsEveryDatagram is the whole of what
// the meter promises: nothing is published before a window has closed, the
// datagram that closes it is counted in it, and the numbers are the window's own
// arithmetic rather than a running total.
func TestTheMeterPublishesOnceAWindowAndCountsEveryDatagram(t *testing.T) {
	var meter rateMeter

	// Nine datagrams of 1316 bytes each, a tenth of a second apart. The tenth
	// closes the window at exactly one second and is counted in it.
	for i := range 9 {
		if _, _, ready := meter.observe(1316, rateEpoch.Add(time.Duration(i)*100*time.Millisecond)); ready {
			t.Fatalf("the meter published after %d datagrams, inside its window", i+1)
		}
	}
	bits, packets, ready := meter.observe(1316, rateEpoch.Add(time.Second))
	if !ready {
		t.Fatal("the meter did not publish when its window closed")
	}
	if want := float64(10 * 1316 * 8); bits != want {
		t.Errorf("bits per second = %v, want %v — the closing datagram is counted in the window it closes", bits, want)
	}
	if packets != 10 {
		t.Errorf("datagrams per second = %v, want 10", packets)
	}
}

// TestTheMeterStartsTheNextWindowWhereTheLastEnded: no arrival may be counted
// twice, and none may fall between two windows.
func TestTheMeterStartsTheNextWindowWhereTheLastEnded(t *testing.T) {
	var meter rateMeter

	meter.observe(1000, rateEpoch)
	if _, _, ready := meter.observe(1000, rateEpoch.Add(time.Second)); !ready {
		t.Fatal("the first window did not close")
	}

	// One datagram, one second after the boundary: 8000 bits over one second.
	// A meter that had carried the previous window's bytes forward would report
	// twice that, and one that had reset its instant to zero would divide by an
	// epoch.
	bits, packets, ready := meter.observe(1000, rateEpoch.Add(2*time.Second))
	if !ready {
		t.Fatal("the second window did not close")
	}
	if bits != 8000 || packets != 1 {
		t.Errorf("second window = %v bits/s, %v datagrams/s; want 8000 and 1 — the windows overlap or leak", bits, packets)
	}
}

// TestASilentInputPublishesNothingRatherThanZero is the reading the surfaces
// above depend on. A meter that zeroed itself when nothing arrived would report
// a confident "0 bits per second" for an input whose socket had gone away, and
// arriving at zero and not arriving are the two things an operator most needs to
// tell apart (MON-3).
func TestASilentInputPublishesNothingRatherThanZero(t *testing.T) {
	var meter rateMeter
	meter.observe(1316, rateEpoch)

	// An hour of silence is an hour of no calls at all: the meter is driven by
	// arrivals, so there is nothing to assert but that the next arrival's window
	// is measured from the first one and not from a phantom tick.
	bits, _, ready := meter.observe(1316, rateEpoch.Add(time.Hour))
	if !ready {
		t.Fatal("the window did not close after an hour")
	}
	if want := float64(2*1316*8) / 3600; bits != want {
		t.Errorf("bits per second across the silence = %v, want %v — the meter invented a tick", bits, want)
	}
}
