package ingest

// StallForwarding stalls the hand-off this process forwards to as a frame its
// connection could not take whole before the seal does (send): the forwarding
// ends, the same-cut gate is decided against the takeover unless it is decided
// already, and every later send, the seal's included, returns ErrTakerStalled.
// It reports whether there was such a hand-off, not yet sealed, to stall.
//
// A test's way to a stall at the seal with no flood and no wait (#2717), as
// Stalls is a test's read (#2386). The node itself calls it nowhere.
func StallForwarding() bool {
	h := forwardingTo.Load()
	if h == nil {
		return false
	}
	h.write.Lock()
	defer h.write.Unlock()
	if h.sealed || !forwardingTo.CompareAndSwap(h, nil) {
		return false
	}
	h.stallBeforeSeal()
	return true
}
