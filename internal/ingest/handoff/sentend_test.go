package handoff

import (
	"os"
	"testing"
)

// TestTheTakerKnowsWhetherTheRunningNodeSentItsEnd is D-2516-9 (the user,
// 2026-12-03) at the hand-off: after the answer, an 'E' and a connection that
// ends with none both close Ended, and only SentEnd tells them apart, so a
// taker waits to be caught up with only a running node that said what it had.
func TestTheTakerKnowsWhetherTheRunningNodeSentItsEnd(t *testing.T) {
	for _, tc := range []struct {
		name string
		sent bool
	}{
		{"an end ('E')", true},
		{"the connection's end with none", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, taking := takingOver(t, func() map[string]*os.File { return nil })
			if err := h.Seal(nil); err != nil {
				t.Fatal(err)
			}
			waitFor(t, taking.Sealed(), "the taker reading the seal")
			taking.Answer()
			waitFor(t, h.Answered(), "the running node reading the answer")
			if tc.sent {
				if err := h.End(h.Newest()); err != nil {
					t.Fatalf("End: %v", err)
				}
			} else {
				h.Close() // as a running node's process ends with no 'E'
			}
			waitFor(t, taking.Ended(), "the taker reading the running node's end")
			if got := taking.SentEnd(); got != tc.sent {
				t.Errorf("SentEnd is %v, want %v", got, tc.sent)
			}
		})
	}
}
