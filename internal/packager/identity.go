package packager

import (
	"github.com/Eyevinn/fluxpackr/internal/timing"
	"github.com/Eyevinn/fluxpackr/pkg/api"
)

// The output's two identities, checked at runtime as each position completes
// (task #1259; laws 7 and 8 of the timing study; Apple HLS authoring 7.3 and
// 8.1). A position that breaks one with no timeline row recording why is a WARN
// and an increment of fluxpackr_output_identity_violations_total; nothing is
// changed, since the bytes are already in the store.
//
// Only what no row records is counted (decisions 4 and 5 on #1259). The chain
// is read within one anchor, from one position to the next, as decision 4 words
// it: the previous tfdt plus its duration plus the shortfall the rows record.
// With no row on either side the chain is exact. With one, a position GEN-8
// completed short, padded or spliced breaks it by design (a lost tail is not
// decoded; a policy's run ends past the boundary by up to a frame), and so does
// one that opened late, whose row states the head; the break is held to within
// a frame of the two rows' shortfalls. A re-anchor or a track's own re-map
// restarts the chain at d·N. A padded or spliced position is listed at nominal
// (internal/hls's mediaRuns), and is short by a head it opened late on (an
// accepted departure), which its row's shortfall records, so it is not counted.
// A tail its generator returned nothing for is recorded short, and is held to
// nominal less the shortfall like any short position (#1412). A packager with
// no row recorder has nothing that could record a break, so it checks nothing.
const (
	// IdentityTFDTChain is a position's tfdt not being the previous position's
	// plus that position's duration, inside one Interval (TIME-3).
	IdentityTFDTChain = "tfdt-chain"

	// IdentityEXTINFSum is a position's media more than one frame off the
	// EXTINF its row states (RFC 8216 §4.3.2.1).
	IdentityEXTINFSum = "extinf-sum"
)

// Identities is the identity label's closed value set.
func Identities() []string { return []string{IdentityTFDTChain, IdentityEXTINFSum} }

// openChain notes whether the position opening follows the last one completed,
// on the same anchor. Whether its tfdt breaks the chain is judged once this
// position's own row is known (checkCompleted).
func (f *fragmenter) openChain(gu timing.GridUnit) {
	f.chained = f.chainSeg != noSegment && gu.Segment == f.chainSeg+1 && gu.Anchor == f.chainAnchor
	f.chainFrom, f.prevShort = f.chainEnd, f.chainShort
}

// checkCompleted holds the position just completed to the chain and to the
// EXTINF its row states, and starts the chain from it. It runs before the row
// is appended, since recordConcealed consumes it.
func (f *fragmenter) checkCompleted() {
	row := f.concealed
	chained := f.chained
	f.chainSeg, f.chained = noSegment, false
	if f.spec.DerivedFrom != "" || f.packager.concealed == nil {
		// An I-frame track's EXTINF and gaps are its parent's (internal/hls).
		return
	}
	end := int64(f.tfdt)
	short := int64(0)
	if row != nil {
		short = timing.TicksIn(row.Shortfall, f.spec.Timescale)
	}
	f.chainSeg, f.chainEnd, f.chainShort, f.chainAnchor = f.openSeg, end, short, f.segAnchor
	// The chain starts from every completed position, a one-sample position
	// with no frame measured yet among them (decision 4); only the checks
	// below need a frame.
	trackGrid, err := f.grid.Track(f.spec.Timescale)
	if err != nil || f.frameDuration <= 0 {
		return
	}

	// A frame is the measured cadence, or longer where a step straddling one of
	// the position's boundaries was: a track whose frames do not divide d, as
	// audio's do not, opens each position on its first frame at or after d·N
	// (TIME-4) and ends it on the step into the next, so its media runs up to
	// such a step either side of d. A step is under two frames: one that long
	// is a hole, and the held sample keeps its nominal duration (lostFrames).
	// Sources: the one-frame slack is the grid's quantum, since a position
	// holds whole frames (TIME-4); the widening to at most two frames is
	// lostFrames' truncation at a forward decode step of two frames or more,
	// the bound behind ADR-0008's cost of up to two video positions for a step
	// of a frame or more (its correction of 2026-10-19, #1156).
	frame := max(f.frameDuration, min(max(f.lastDur, f.enteredBy), 2*f.frameDuration))

	if chained {
		gap := f.segTFDT - f.chainFrom
		if f.prevShort == 0 && short == 0 && gap != 0 || gap < -frame || gap > f.prevShort+short+frame {
			f.violated(IdentityTFDTChain, f.openSeg,
				"packager: a position's tfdt is not the previous one's plus its duration, and no row says why",
				"tfdt", f.segTFDT, "previous_end", f.chainFrom, "recorded_ticks", f.prevShort+short)
		}
	}

	if f.segReanchored {
		// A position that took units on an anchor an Interval opened on after
		// its opener's holds that re-anchor's seam, which its interval.opened
		// row records: audio of the new run after the closed run's in one
		// position is laid as it decodes (#264 drops only what decodes before
		// it), so the position holds more than its span. A track's own re-map
		// writes no row and is held to the EXTINF like any position.
		return
	}
	// The media the row accounts for, as a range: the EXTINF itself, but for a
	// padded or spliced position, listed at nominal, anything from nominal less
	// the row's shortfall up, since the head it opened late on is in that
	// shortfall (a tail its generator returned nothing for is a short row).
	extinf := trackGrid.SegmentDuration
	least := extinf
	if row != nil {
		switch {
		case row.Policy != api.ConcealPolicy(PolicyShort):
			least = extinf - short
		case short > 0 && short < extinf:
			extinf -= short
			least = extinf
		}
	}
	if media := end - f.segTFDT; media-extinf > frame || least-media > frame {
		f.violated(IdentityEXTINFSum, f.openSeg,
			"packager: a position's media is more than a frame off the EXTINF its row states",
			"media_ticks", media, "extinf_ticks", extinf, "frame_ticks", frame)
	}
}

// intervalAnchors are the anchors the latest Intervals opened on, as the
// packager saw their boundary units: enough to tell a re-anchor's seam inside a
// position from a track's own re-map, which opens no Interval. The stage
// releases a re-anchor's boundary unit before anything else it places on the
// new anchor, so the anchor is noted before a unit on it reaches a position,
// and a few are kept for positions still open across consecutive re-anchors.
// Four is not derived from what one check window can hold: an Interval opens
// on a keyframe, so one position can see as many re-anchors as it holds
// keyframes (d over the GOP, every frame on an all-intra feed), and no source
// bounds that at four. It was chosen in #1259's review (r1, N2). A track
// whose first unit on an Interval's anchor reaches its open position after
// four more Intervals have opened reads that anchor as its own re-map, so the
// position's EXTINF is checked and may be counted; no byte changes.
type intervalAnchors struct {
	recent [4]timing.Anchor
	next   int
}

// note keeps each anchor once: every track's first unit on a new anchor
// carries its boundary, and on a ladder of four tracks or more, one slot per
// track evicted the anchors a position still open across re-anchors needs.
func (a *intervalAnchors) note(anchor timing.Anchor) {
	if a.opened(anchor) {
		return
	}
	a.recent[a.next%len(a.recent)] = anchor
	a.next++
}

func (a *intervalAnchors) opened(anchor timing.Anchor) bool {
	for i := range min(a.next, len(a.recent)) {
		if a.recent[i] == anchor {
			return true
		}
	}
	return false
}

// violated states one identity broken by one position.
func (f *fragmenter) violated(identity string, position int64, message string, args ...any) {
	f.packager.log.Warn(message, append([]any{"track", f.spec.ID, "position", position}, args...)...)
	if report := f.reporter(); report != nil {
		report.OutputIdentityViolated(f.spec.ID, identity)
	}
}
