package handoff

import "testing"

// TestAReadIsUnderWayFromStartReadToEndReadAndNoneBeginsWhileHalted is the
// contract a socket's reader reads under (dev-2264, dev-2314). End sends 'E' only once
// it holds reading, so a read holds it from StartRead to EndRead, with what it
// forwards between; a read refused holds nothing, or End would wait for it for
// good; and none begins while a stall pauses the reads, nor once End stopped
// them.
func TestAReadIsUnderWayFromStartReadToEndReadAndNoneBeginsWhileHalted(t *testing.T) {
	t.Cleanup(ReadAgain)
	underWay := func() bool {
		if reading.TryLock() {
			reading.Unlock()
			return false
		}
		return true
	}

	if wait := StartRead(); wait != nil {
		t.Fatal("a node with no takeover was told to wait before it reads")
	}
	if !underWay() {
		t.Error("End could send its 'E' between a read and what it forwards")
	}
	EndRead()
	if underWay() {
		t.Error("a read that ended still holds End back")
	}

	pauseReading()
	wait := StartRead()
	if wait == nil {
		t.Fatal("a read began while the reads were paused")
	}
	if underWay() {
		t.Error("a read refused while the reads were paused holds End back")
	}
	resumeReading()
	select {
	case <-wait:
	default:
		t.Error("the refused read's wait did not end as the reads resumed")
	}
	if StartRead() != nil {
		t.Fatal("no read began once the reads resumed")
	}
	EndRead()

	ceasedReading.Store(true) // as End does
	if StartRead() == nil {
		t.Fatal("a read began after End stopped them")
	}
	if underWay() {
		t.Error("a read refused after End stopped them holds the lock")
	}
}
